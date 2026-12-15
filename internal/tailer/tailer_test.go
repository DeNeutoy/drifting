package tailer

import (
	"bytes"
	"path/filepath"
	"strings"
	"testing"

	"github.com/DeNeutoy/drifting/internal/store"
)

func TestTailerIncrementalStreaming(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "fix-auth", "run-1", "trace.db")

	db, err := store.Open(dbPath)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer db.Close()

	_ = db.SetRunInfo(store.RunMeta{
		SessionID:   "fix-auth",
		RunID:       "run-1",
		Status:      "active",
		StartTimeNS: 1_000_000_000,
	})

	var buf bytes.Buffer
	tl := New(Options{Dir: dir, SessionFilter: "fix-auth", Color: false, Out: &buf})

	_ = db.InsertLogs([]store.LogRecord{{
		TimestampNS: 1_100_000_000,
		Severity:    "INFO",
		Body:        "starting task",
	}})
	tl.PollOnce()

	out1 := buf.String()
	if !strings.Contains(out1, "starting task") || !strings.Contains(out1, "fix-auth") {
		t.Fatalf("expected first log in output, got:\n%s", out1)
	}

	buf.Reset()
	_ = db.InsertSpans([]store.Span{{
		TraceID:     "t1",
		SpanID:      "s1",
		Name:        "tool.bash",
		StartTimeNS: 1_200_000_000,
		EndTimeNS:   1_500_000_000,
		StatusCode:  2,
		Attributes:  `{"cmd":"pytest"}`,
	}})
	tl.PollOnce()

	out2 := buf.String()
	if strings.Contains(out2, "starting task") {
		t.Fatalf("should not re-emit already seen log, got:\n%s", out2)
	}
	if !strings.Contains(out2, "tool.bash") || !strings.Contains(out2, "ERROR") {
		t.Fatalf("expected new span in output, got:\n%s", out2)
	}

	// Verify Only="events" emits only log records with EventName set.
	var evtBuf bytes.Buffer
	evtTailer := New(Options{Dir: dir, SessionFilter: "fix-auth", Only: "events", Color: false, Out: &evtBuf})
	_ = db.InsertLogs([]store.LogRecord{{
		TimestampNS: 1_600_000_000,
		EventName:   "agent.plan",
		Body:        `{"steps":["run pytest"]}`,
		SpanID:      "s1",
	}})
	evtTailer.PollOnce()

	evtOut := evtBuf.String()
	if !strings.Contains(evtOut, "EVT") || !strings.Contains(evtOut, "agent.plan") || !strings.Contains(evtOut, `{"steps":["run pytest"]}`) {
		t.Fatalf("expected event in events-only output, got:\n%s", evtOut)
	}
	if strings.Contains(evtOut, "starting task") || strings.Contains(evtOut, "tool.bash") {
		t.Fatalf("events-only mode should exclude plain logs and spans, got:\n%s", evtOut)
	}
}
