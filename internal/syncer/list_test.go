package syncer

import (
	"testing"
	"time"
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
