package runner

import (
	"bytes"
	"path/filepath"
	"strings"
	"testing"

	"github.com/DeNeutoy/drifting/internal/store"
)

func TestExecuteCapturesStdoutStderrEnvAndExitCode(t *testing.T) {
	sessionsDir := t.TempDir()
	var stdout, stderr bytes.Buffer

	res, err := Execute(Options{
		Command: []string{
			"sh", "-c",
			`echo "hello stdout"; echo "oops stderr" >&2; echo "OTLP=$OTEL_EXPORTER_OTLP_ENDPOINT"`,
		},
		SessionID:   "wrap-test",
		SessionsDir: sessionsDir,
		ConfigPath:  filepath.Join(sessionsDir, "nonexistent.yaml"),
		NoGit:       true,
		Stdout:      &stdout,
		Stderr:      &stderr,
	})
	if err != nil {
		t.Fatalf("Execute failed: %v", err)
	}
	if res.ExitCode != 0 {
		t.Fatalf("expected exit 0, got %d", res.ExitCode)
	}
	if !strings.Contains(stdout.String(), "hello stdout") {
		t.Fatalf("expected stdout tee to receive output, got %q", stdout.String())
	}
	if !strings.Contains(stdout.String(), "OTLP=http://127.0.0.1:") {
		t.Fatalf("expected OTLP env var injected, got %q", stdout.String())
	}
	if !strings.Contains(stderr.String(), "oops stderr") {
		t.Fatalf("expected stderr tee to receive output, got %q", stderr.String())
	}

	db, err := store.OpenRead(res.DBPath)
	if err != nil {
		t.Fatalf("OpenRead: %v", err)
	}
	defer db.Close()

	meta, err := db.ReadRunInfo()
	if err != nil {
		t.Fatalf("ReadRunInfo: %v", err)
	}
	if meta.Status != "finished" || meta.ExitCode == nil || *meta.ExitCode != 0 {
		t.Fatalf("unexpected run meta: %+v", meta)
	}
	if len(meta.Command) == 0 || meta.Command[0] != "sh" {
		t.Fatalf("expected command recorded, got %+v", meta.Command)
	}

	logs, err := db.QueryLogsAfter(0, 100)
	if err != nil {
		t.Fatalf("QueryLogsAfter: %v", err)
	}
	var sawOut, sawErr bool
	for _, l := range logs {
		if l.Source == "stdout" && l.Body == "hello stdout" {
			sawOut = true
		}
		if l.Source == "stderr" && l.Body == "oops stderr" {
			sawErr = true
		}
	}
	if !sawOut || !sawErr {
		t.Fatalf("expected both stdout and stderr in logs table, got %+v", logs)
	}
}

func TestExecutePropagatesNonZeroExitAndFailedStatus(t *testing.T) {
	sessionsDir := t.TempDir()
	var stdout, stderr bytes.Buffer

	res, err := Execute(Options{
		Command:     []string{"sh", "-c", "exit 42"},
		SessionID:   "fail-test",
		SessionsDir: sessionsDir,
		ConfigPath:  filepath.Join(sessionsDir, "nonexistent.yaml"),
		NoGit:       true,
		Stdout:      &stdout,
		Stderr:      &stderr,
	})
	if err != nil {
		t.Fatalf("Execute returned unexpected error: %v", err)
	}
	if res.ExitCode != 42 {
		t.Fatalf("expected exit 42, got %d", res.ExitCode)
	}

	db, err := store.OpenRead(res.DBPath)
	if err != nil {
		t.Fatalf("OpenRead: %v", err)
	}
	defer db.Close()

	meta, err := db.ReadRunInfo()
	if err != nil {
		t.Fatalf("ReadRunInfo: %v", err)
	}
	if meta.Status != "failed" || meta.ExitCode == nil || *meta.ExitCode != 42 {
		t.Fatalf("expected failed status and exit_code=42, got %+v", meta)
	}
}

func TestParseGitStatusV2(t *testing.T) {
	dirty := parseGitStatusV2(`# branch.oid 94557b53944a327cb9145629c3fb1fd4da2f4efb
# branch.head main
# branch.upstream origin/main
1 M. N... 100644 100644 100644 abc def README.md
`)
	if dirty.SHA != "94557b53944a" || dirty.Branch != "main" || !dirty.Dirty {
		t.Fatalf("unexpected dirty parse: %+v", dirty)
	}

	clean := parseGitStatusV2(`# branch.oid 1234567890abcdef1234567890abcdef12345678
# branch.head (detached)
`)
	if clean.SHA != "1234567890ab" || clean.Branch != "HEAD" || clean.Dirty {
		t.Fatalf("unexpected clean detached parse: %+v", clean)
	}

	unborn := parseGitStatusV2(`# branch.oid (initial)
# branch.head main
? newfile.txt
`)
	if unborn.SHA != "" || unborn.Branch != "main" || !unborn.Dirty {
		t.Fatalf("unexpected unborn parse: %+v", unborn)
	}
}
