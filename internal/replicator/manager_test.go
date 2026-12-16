package replicator

import (
	"context"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/DeNeutoy/drifting/internal/store"
)

type fakeUploader struct {
	mu          sync.Mutex
	uploads     map[string][]byte
	ifNotExists map[string]bool
}

func (f *fakeUploader) UploadFile(_ context.Context, key string, localPath string, _ string, opts ...UploadOptions) error {
	data, err := os.ReadFile(localPath)
	if err != nil {
		return err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.uploads == nil {
		f.uploads = make(map[string][]byte)
		f.ifNotExists = make(map[string]bool)
	}
	var cond bool
	for _, o := range opts {
		if o.IfNotExists {
			cond = true
		}
	}
	if cond {
		if _, exists := f.uploads[key]; exists {
			return os.ErrExist
		}
	}
	f.uploads[key] = data
	f.ifNotExists[key] = cond
	return nil
}

func TestStopCheckpointsAndUploadsFinalDB(t *testing.T) {
	dir := t.TempDir()
	sessDir := filepath.Join(dir, "sess-42")
	dbPath := filepath.Join(sessDir, "trace.db")

	db, err := store.Open(dbPath)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	if err := db.InsertLogs([]store.LogRecord{{TimestampNS: 100, Body: "hello"}}); err != nil {
		t.Fatalf("insert log: %v", err)
	}
	if err := store.WriteMeta(sessDir, store.RunMeta{SessionID: "s1", RunID: "sess-42", Status: "finished"}); err != nil {
		t.Fatalf("write meta: %v", err)
	}
	db.Close()

	mgr := NewManager("", "", "", "")
	up := &fakeUploader{}
	mgr.SetUploader(up)

	if err := mgr.Start("sess-42", dbPath, "traces/sess-42"); err != nil {
		t.Fatalf("Start: %v", err)
	}
	if mgr.ActiveCount() != 1 {
		t.Fatalf("expected ActiveCount=1, got %d", mgr.ActiveCount())
	}

	if err := mgr.Stop("sess-42"); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	if mgr.ActiveCount() != 0 {
		t.Fatalf("expected ActiveCount=0, got %d", mgr.ActiveCount())
	}

	if _, ok := up.uploads["traces/sess-42/trace.db"]; !ok {
		t.Fatalf("expected finalized trace.db upload, got keys: %v", up.uploads)
	}
	if !up.ifNotExists["traces/sess-42/trace.db"] {
		t.Fatalf("expected finalized trace.db to use conditional IfNotExists upload")
	}
	if _, ok := up.uploads["traces/sess-42/meta.json"]; !ok {
		t.Fatalf("expected finalized meta.json upload")
	}
	if up.ifNotExists["traces/sess-42/meta.json"] {
		t.Fatalf("expected meta.json upload to allow overwrite (IfNotExists=false)")
	}
	if _, err := os.Stat(filepath.Join(sessDir, ".done")); err != nil {
		t.Fatalf("expected .done sentinel to exist: %v", err)
	}
}

type failingUploader struct{ err error }

func (f *failingUploader) UploadFile(_ context.Context, _ string, _ string, _ string, _ ...UploadOptions) error {
	return f.err
}

func TestStopReturnsUploadErrorAndSkipsDoneSentinel(t *testing.T) {
	dir := t.TempDir()
	sessDir := filepath.Join(dir, "sess-fail")
	dbPath := filepath.Join(sessDir, "trace.db")

	db, err := store.Open(dbPath)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	db.Close()

	mgr := NewManager("", "", "", "")
	mgr.SetUploader(&failingUploader{err: os.ErrPermission})

	if err := mgr.Start("sess-fail", dbPath, "traces/sess-fail"); err != nil {
		t.Fatalf("Start: %v", err)
	}
	if err := mgr.Stop("sess-fail"); err == nil {
		t.Fatalf("expected Stop to return upload error")
	}
	if _, err := os.Stat(filepath.Join(sessDir, ".done")); !os.IsNotExist(err) {
		t.Fatalf("expected .done sentinel NOT to exist on upload failure")
	}
}
