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

func TestParseContextAndTraceparent(t *testing.T) {
	raw := FormatContext("fix-auth", "20261215-073000-abcd1234", 1)
	ctx, ok := ParseContext(raw)
	if !ok || ctx.SessionID != "fix-auth" || ctx.RunID != "20261215-073000-abcd1234" || ctx.Depth != 1 {
		t.Fatalf("ParseContext(%q) = %+v, %v", raw, ctx, ok)
	}
	if _, ok := ParseContext("session=only"); ok {
		t.Fatalf("expected incomplete context to fail parse")
	}

	tid, sid, ok := ParseTraceparent("00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01")
	if !ok || tid != "4bf92f3577b34da6a3ce929d0e0e4736" || sid != "00f067aa0ba902b7" {
		t.Fatalf("ParseTraceparent failed: tid=%q sid=%q ok=%v", tid, sid, ok)
	}
}

func TestAutoNestingViaDriftingContext(t *testing.T) {
	sessionsDir := t.TempDir()
	cfgPath := filepath.Join(sessionsDir, "nonexistent.yaml")

	// Clear any ambient DRIFTING_* env vars for a clean test baseline.
	t.Setenv("DRIFTING_CONTEXT", "")
	t.Setenv("DRIFTING_SESSION_ID", "")
	t.Setenv("TRACEPARENT", "")

	// 1) Run a top-level root run and verify it injects DRIFTING_CONTEXT with depth=0.
	var out1, err1 bytes.Buffer
	rootRes, err := Execute(Options{
		Command:     []string{"sh", "-c", `echo "CTX=$DRIFTING_CONTEXT"`},
		SessionID:   "nested-sess",
		SessionsDir: sessionsDir,
		ConfigPath:  cfgPath,
		NoGit:       true,
		Stdout:      &out1,
		Stderr:      &err1,
	})
	if err != nil {
		t.Fatalf("root Execute: %v", err)
	}
	wantRootCtx := FormatContext("nested-sess", rootRes.RunID, 0)
	if !strings.Contains(out1.String(), "CTX="+wantRootCtx) {
		t.Fatalf("expected injected %s, got %q", wantRootCtx, out1.String())
	}

	// 2) Simulate a nested sub-agent inheriting DRIFTING_CONTEXT + TRACEPARENT.
	t.Setenv("DRIFTING_CONTEXT", wantRootCtx)
	t.Setenv("TRACEPARENT", "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01")
	var out2, err2 bytes.Buffer
	subRes, err := Execute(Options{
		Command:     []string{"sh", "-c", `echo "SUBCTX=$DRIFTING_CONTEXT"`},
		SessionsDir: sessionsDir,
		ConfigPath:  cfgPath,
		NoGit:       true,
		Stdout:      &out2,
		Stderr:      &err2,
	})
	if err != nil {
		t.Fatalf("subagent Execute: %v", err)
	}
	if subRes.SessionID != "nested-sess" || subRes.ParentRunID != rootRes.RunID || subRes.Relation != "subagent" || subRes.Depth != 1 {
		t.Fatalf("unexpected subagent result: %+v", subRes)
	}
	wantSubCtx := FormatContext("nested-sess", subRes.RunID, 1)
	if !strings.Contains(out2.String(), "SUBCTX="+wantSubCtx) {
		t.Fatalf("expected child depth=1 context %s, got %q", wantSubCtx, out2.String())
	}

	subDB, err := store.OpenRead(subRes.DBPath)
	if err != nil {
		t.Fatalf("OpenRead subagent: %v", err)
	}
	subMeta, err := subDB.ReadRunInfo()
	subDB.Close()
	if err != nil {
		t.Fatalf("ReadRunInfo subagent: %v", err)
	}
	if subMeta.ParentTraceID != "4bf92f3577b34da6a3ce929d0e0e4736" || subMeta.ParentSpanID != "00f067aa0ba902b7" {
		t.Fatalf("expected TRACEPARENT recorded on subagent, got %+v", subMeta)
	}

	// 3) Standalone flag opts out of DRIFTING_CONTEXT inheritance.
	var out3, err3 bytes.Buffer
	soloRes, err := Execute(Options{
		Command:     []string{"sh", "-c", "true"},
		SessionID:   "nested-sess",
		Standalone:  true,
		SessionsDir: sessionsDir,
		ConfigPath:  cfgPath,
		NoGit:       true,
		Stdout:      &out3,
		Stderr:      &err3,
	})
	if err != nil {
		t.Fatalf("standalone Execute: %v", err)
	}
	if soloRes.ParentRunID != "" || soloRes.Relation != "" || soloRes.Depth != 0 {
		t.Fatalf("expected standalone run to have no parent/relation, got %+v", soloRes)
	}

	// 4) Manual DRIFTING_SESSION_ID (without DRIFTING_CONTEXT) creates a sequential continuation
	// linked to the latest non-subagent run (soloRes, NOT subRes).
	t.Setenv("DRIFTING_CONTEXT", "")
	t.Setenv("TRACEPARENT", "")
	t.Setenv("DRIFTING_SESSION_ID", "nested-sess")
	var out4, err4 bytes.Buffer
	contRes, err := Execute(Options{
		Command:     []string{"sh", "-c", "true"},
		SessionsDir: sessionsDir,
		ConfigPath:  cfgPath,
		NoGit:       true,
		Stdout:      &out4,
		Stderr:      &err4,
	})
	if err != nil {
		t.Fatalf("continuation Execute: %v", err)
	}
	if contRes.SessionID != "nested-sess" || contRes.Relation != "continuation" || contRes.Depth != 0 {
		t.Fatalf("expected manual DRIFTING_SESSION_ID to produce continuation depth=0, got %+v", contRes)
	}
	if contRes.ParentRunID == subRes.RunID {
		t.Fatalf("continuation should skip subagent run %s, got parent=%s", subRes.RunID, contRes.ParentRunID)
	}
}
