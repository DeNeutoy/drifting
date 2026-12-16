package syncer

import (
	"testing"
	"time"

	"github.com/DeNeutoy/drifting/internal/store"
)

func TestGroupRemoteObjects(t *testing.T) {
	t1 := time.Date(2026, 12, 14, 21, 0, 0, 0, time.UTC)
	t2 := time.Date(2026, 12, 14, 22, 0, 0, 0, time.UTC)

	objs := []discoveredObject{
		{Key: "sessions/fix-auth/run-1/trace.db", Size: 160000, LastModified: t1},
		{Key: "sessions/fix-auth/run-1/meta.json", Size: 400, LastModified: t1},
		{Key: "sessions/fix-auth/run-1/live/trace.db/generations/abc/00000000.wal.lz4", Size: 4096, LastModified: t1},
		{Key: "sessions/live-agent/run-2/live/trace.db/generations/def/00000000.wal.lz4", Size: 8192, LastModified: t2},
		{Key: "sessions/live-agent/run-2/meta.json", Size: 300, LastModified: t2},
		{Key: "sessions/ignore-me.txt", Size: 10, LastModified: t1},
	}

	runs, metaKeys := groupRemoteObjects("my-bucket", "sessions", "", objs)
	if len(runs) != 2 {
		t.Fatalf("expected 2 runs, got %d: %+v", len(runs), runs)
	}
	if len(metaKeys) != 2 {
		t.Fatalf("expected 2 metaKeys, got %d", len(metaKeys))
	}

	sortRemoteRuns(runs)
	if runs[0].Meta.RunID != "run-2" || runs[0].Finalized || runs[0].Meta.Status != "active" || runs[0].SizeBytes != 8192 {
		t.Fatalf("unexpected first (active) run: %+v", runs[0])
	}
	if runs[1].Meta.RunID != "run-1" || !runs[1].Finalized || runs[1].Meta.Status != "finished" || runs[1].SizeBytes != 160000 {
		t.Fatalf("unexpected second (finalized) run: %+v", runs[1])
	}

	filtered, _ := groupRemoteObjects("my-bucket", "sessions", "fix-auth", objs)
	if len(filtered) != 1 || filtered[0].Meta.SessionID != "fix-auth" {
		t.Fatalf("expected 1 filtered run for fix-auth, got %+v", filtered)
	}
}

func TestParseS3SessionBase(t *testing.T) {
	cases := []struct {
		uri      string
		wantBkt  string
		wantPfx  string
		wantSess string
		wantOK   bool
	}{
		{"s3://my-bucket/sessions/refactor-auth/run-1/trace.db", "my-bucket", "sessions", "refactor-auth", true},
		{"s3://my-bucket/sessions/refactor-auth/run-1/live/trace.db", "my-bucket", "sessions", "refactor-auth", true},
		{"s3://my-bucket/sessions/refactor-auth/run-1", "my-bucket", "sessions", "refactor-auth", true},
		{"s3://my-bucket/org/team/sessions/refactor-auth/run-1/trace.db", "my-bucket", "org/team/sessions", "refactor-auth", true},
		{"s3://my-bucket/refactor-auth/run-1/trace.db", "my-bucket", "", "refactor-auth", true},
		{"s3://my-bucket/only-one", "", "", "", false},
		{"/local/path/trace.db", "", "", "", false},
	}
	for _, tc := range cases {
		bkt, pfx, sess, ok := ParseS3SessionBase(tc.uri)
		if ok != tc.wantOK || bkt != tc.wantBkt || pfx != tc.wantPfx || sess != tc.wantSess {
			t.Fatalf("ParseS3SessionBase(%q) = (%q, %q, %q, %v), want (%q, %q, %q, %v)",
				tc.uri, bkt, pfx, sess, ok, tc.wantBkt, tc.wantPfx, tc.wantSess, tc.wantOK)
		}
	}
}

func TestFilterChildRemoteRuns(t *testing.T) {
	runs := []RemoteRun{
		{Meta: store.RunMeta{SessionID: "s1", RunID: "root-1", StartTimeNS: 1000}, SizeBytes: 1000},
		{Meta: store.RunMeta{SessionID: "s1", RunID: "sub-2", ParentRunID: "root-1", Relation: "subagent", StartTimeNS: 3000}, SizeBytes: 2048},
		{Meta: store.RunMeta{SessionID: "s1", RunID: "sub-1", ParentRunID: "root-1", Relation: "subagent", StartTimeNS: 2000}, SizeBytes: 4096},
		{Meta: store.RunMeta{SessionID: "s1", RunID: "cont-1", ParentRunID: "root-1", Relation: "continuation", StartTimeNS: 4000}, SizeBytes: 1024},
		{Meta: store.RunMeta{SessionID: "s1", RunID: "other-sub", ParentRunID: "root-2", Relation: "subagent", StartTimeNS: 2500}, SizeBytes: 512},
	}
	children := filterChildRemoteRuns(runs, "root-1")
	if len(children) != 2 {
		t.Fatalf("expected 2 subagent children, got %d: %+v", len(children), children)
	}
	if children[0].Meta.RunID != "sub-1" || children[1].Meta.RunID != "sub-2" {
		t.Fatalf("expected chronological [sub-1, sub-2], got [%s, %s]", children[0].Meta.RunID, children[1].Meta.RunID)
	}
}
