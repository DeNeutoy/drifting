package store

import (
	"bytes"
	"encoding/json"
	"path/filepath"
	"testing"
)

func TestStoreLifecycleAndExport(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "fix-auth-bug", "run-1", "trace.db")

	db, err := Open(dbPath)
	if err != nil {
		t.Fatalf("Open failed: %v", err)
	}
	defer db.Close()

	meta := RunMeta{
		SessionID:   "fix-auth-bug",
		RunID:       "run-1",
		Name:        "agent-run",
		ServiceName: "coding-agent",
		Status:      "active",
		StartTimeNS: 1_000_000_000,
	}
	if err := db.SetRunInfo(meta); err != nil {
		t.Fatalf("SetRunInfo: %v", err)
	}
	if err := WriteMeta(filepath.Dir(dbPath), meta); err != nil {
		t.Fatalf("WriteMeta: %v", err)
	}

	spans := []Span{
		{
			TraceID:     "t1",
			SpanID:      "s1",
			Name:        "agent.task",
			StartTimeNS: 1_000_000_000,
			EndTimeNS:   2_000_000_000,
			StatusCode:  1,
			ServiceName: "coding-agent",
			Attributes:  `{"task":"fix-bug"}`,
			Events:      `[{"time_ns":1500000000,"name":"checkpoint"}]`,
		},
		{
			TraceID:       "t1",
			SpanID:        "s2",
			ParentSpanID:  "s1",
			Name:          "tool.bash",
			StartTimeNS:   1_200_000_000,
			EndTimeNS:     1_400_000_000,
			StatusCode:    2,
			StatusMessage: "exit code 1",
			ServiceName:   "coding-agent",
			Attributes:    `{"cmd":"pytest"}`,
		},
	}
	if err := db.InsertSpans(spans); err != nil {
		t.Fatalf("InsertSpans: %v", err)
	}

	logs := []LogRecord{
		{
			TimestampNS: 1_250_000_000,
			Source:      "otlp",
			Severity:    "ERROR",
			Body:        "AssertionError in test_auth.py",
			TraceID:     "t1",
			SpanID:      "s2",
		},
		{
			TimestampNS: 1_300_000_000,
			Source:      "otlp",
			EventName:   "agent.plan",
			Severity:    "INFO",
			Body:        `{"steps":["inspect auth/tokens.py"]}`,
			TraceID:     "t1",
			SpanID:      "s1",
		},
	}
	if err := db.InsertLogs(logs); err != nil {
		t.Fatalf("InsertLogs: %v", err)
	}

	gotSpans, err := db.QuerySpansAfter(0, 10)
	if err != nil || len(gotSpans) != 2 {
		t.Fatalf("QuerySpansAfter(0): got %d, err=%v", len(gotSpans), err)
	}
	gotSpans2, err := db.QuerySpansAfter(gotSpans[0].RowID, 10)
	if err != nil || len(gotSpans2) != 1 || gotSpans2[0].SpanID != "s2" {
		t.Fatalf("QuerySpansAfter(first): got %+v, err=%v", gotSpans2, err)
	}

	gotLogs, err := db.QueryLogsAfter(0, 10)
	if err != nil || len(gotLogs) != 2 || gotLogs[0].Body != "AssertionError in test_auth.py" || gotLogs[1].EventName != "agent.plan" {
		t.Fatalf("QueryLogsAfter: got %+v, err=%v", gotLogs, err)
	}

	if err := db.UpdateStatus("finished", 2_000_000_000); err != nil {
		t.Fatalf("UpdateStatus: %v", err)
	}
	if err := db.Checkpoint(); err != nil {
		t.Fatalf("Checkpoint: %v", err)
	}

	summaries, err := DiscoverRuns(dir)
	if err != nil || len(summaries) != 1 {
		t.Fatalf("DiscoverRuns: got %d, err=%v", len(summaries), err)
	}
	if summaries[0].Meta.SessionID != "fix-auth-bug" || summaries[0].Meta.RunID != "run-1" {
		t.Fatalf("unexpected meta: %+v", summaries[0].Meta)
	}
	if summaries[0].SpanCount != 2 || summaries[0].ErrorCount != 1 || summaries[0].LogCount != 2 {
		t.Fatalf("unexpected counts: %+v", summaries[0])
	}

	if latest := LatestRunInSession(dir, "fix-auth-bug"); latest != "run-1" {
		t.Fatalf("expected LatestRunInSession=run-1, got %q", latest)
	}

	var buf bytes.Buffer
	if err := ExportPerfetto(db, &buf); err != nil {
		t.Fatalf("ExportPerfetto: %v", err)
	}
	var parsed chromeTraceFile
	if err := json.Unmarshal(buf.Bytes(), &parsed); err != nil {
		t.Fatalf("invalid perfetto JSON: %v", err)
	}
	if len(parsed.TraceEvents) != 6 {
		t.Fatalf("expected 6 perfetto events, got %d", len(parsed.TraceEvents))
	}
	foundPlanEvent := false
	for _, ev := range parsed.TraceEvents {
		if ev.Name == "agent.plan" && ev.Cat == "event" && ev.Ph == "i" {
			foundPlanEvent = true
		}
	}
	if !foundPlanEvent {
		t.Fatalf("expected Perfetto instant event for agent.plan, got %+v", parsed.TraceEvents)
	}
}

func TestRunLockPreventsConcurrentOpen(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "sess", "run-locked", "trace.db")

	db1, err := Open(dbPath)
	if err != nil {
		t.Fatalf("first Open failed: %v", err)
	}

	// Second writer Open on the same run must fail fast.
	if db2, err := Open(dbPath); err == nil {
		db2.Close()
		db1.Close()
		t.Fatalf("expected second concurrent Open to fail with lock error")
	}

	// Read-only OpenRead must still succeed concurrently.
	ro, err := OpenRead(dbPath)
	if err != nil {
		db1.Close()
		t.Fatalf("OpenRead while locked failed: %v", err)
	}
	ro.Close()

	// Closing db1 releases the flock so another Open succeeds.
	if err := db1.Close(); err != nil {
		t.Fatalf("db1.Close: %v", err)
	}
	db3, err := Open(dbPath)
	if err != nil {
		t.Fatalf("Open after Close failed: %v", err)
	}
	db3.Close()
}

func TestLatestRunInSessionSkipsSubagents(t *testing.T) {
	dir := t.TempDir()
	createRun := func(runID, parentID, relation string, startNS int64) {
		t.Helper()
		p := filepath.Join(dir, "agent-sess", runID, "trace.db")
		db, err := Open(p)
		if err != nil {
			t.Fatalf("Open %s: %v", runID, err)
		}
		meta := RunMeta{
			SessionID:   "agent-sess",
			RunID:       runID,
			ParentRunID: parentID,
			Relation:    relation,
			Status:      "finished",
			StartTimeNS: startNS,
		}
		if err := db.SetRunInfo(meta); err != nil {
			t.Fatalf("SetRunInfo: %v", err)
		}
		if err := WriteMeta(filepath.Dir(p), meta); err != nil {
			t.Fatalf("WriteMeta: %v", err)
		}
		db.Close()
	}

	createRun("20261215-010000-root1", "", "", 1000)
	createRun("20261215-010001-sub01", "20261215-010000-root1", "subagent", 2000)
	createRun("20261215-010002-sub02", "20261215-010000-root1", "subagent", 3000)

	got := LatestRunInSession(dir, "agent-sess")
	if got != "20261215-010000-root1" {
		t.Fatalf("expected LatestRunInSession to skip subagents and return root1, got %q", got)
	}

	children := ChildRuns(filepath.Join(dir, "agent-sess"), "20261215-010000-root1")
	if len(children) != 2 || children[0].Meta.RunID != "20261215-010001-sub01" || children[1].Meta.RunID != "20261215-010002-sub02" {
		t.Fatalf("unexpected ChildRuns: %+v", children)
	}
}
