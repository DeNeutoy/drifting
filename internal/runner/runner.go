package runner

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/DeNeutoy/drifting/internal/config"
	"github.com/DeNeutoy/drifting/internal/otlp"
	"github.com/DeNeutoy/drifting/internal/replicator"
	"github.com/DeNeutoy/drifting/internal/store"
)

const maxDiffBytes = 2 << 20 // 2 MiB cap for inline git diff artifacts

// RunContext is propagated via DRIFTING_CONTEXT by `drifting run` so nested
// `drifting run` invocations automatically attach as sub-agent child runs without
// conflicting with user-exported DRIFTING_SESSION_ID.
type RunContext struct {
	SessionID string
	RunID     string
	Depth     int
}

// FormatContext serializes a RunContext for the DRIFTING_CONTEXT environment variable.
func FormatContext(sessionID, runID string, depth int) string {
	return fmt.Sprintf("session=%s,run=%s,depth=%d", sessionID, runID, depth)
}

// ParseContext parses a DRIFTING_CONTEXT value ("session=<id>,run=<id>,depth=<n>").
func ParseContext(raw string) (RunContext, bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return RunContext{}, false
	}
	var ctx RunContext
	for _, part := range strings.Split(raw, ",") {
		k, v, ok := strings.Cut(strings.TrimSpace(part), "=")
		if !ok {
			continue
		}
		k = strings.TrimSpace(k)
		v = strings.TrimSpace(v)
		switch k {
		case "session":
			ctx.SessionID = v
		case "run":
			ctx.RunID = v
		case "depth":
			if n, err := strconv.Atoi(v); err == nil && n >= 0 {
				ctx.Depth = n
			}
		}
	}
	if ctx.SessionID == "" || ctx.RunID == "" {
		return RunContext{}, false
	}
	return ctx, true
}

// ParseTraceparent parses a W3C TRACEPARENT header/env value ("00-<32hex>-<16hex>-<2hex>").
func ParseTraceparent(raw string) (traceID, spanID string, ok bool) {
	parts := strings.Split(strings.TrimSpace(raw), "-")
	if len(parts) < 4 {
		return "", "", false
	}
	if len(parts[1]) != 32 || len(parts[2]) != 16 {
		return "", "", false
	}
	return strings.ToLower(parts[1]), strings.ToLower(parts[2]), true
}

// Options configures a self-contained `drifting run` execution.
type Options struct {
	Command     []string
	SessionID   string
	RunID       string
	ParentRunID string
	Standalone  bool
	Name        string
	Prefix      string
	SessionsDir string
	ConfigPath  string
	NoGit       bool
	Stdin       io.Reader
	Stdout      io.Writer
	Stderr      io.Writer
}

// Result describes the outcome of a wrapped execution.
type Result struct {
	SessionID   string
	RunID       string
	ParentRunID string
	Relation    string
	Depth       int
	DBPath      string
	RemoteURL   string
	LiveURL     string
	UploadErr   error
	ExitCode    int
}

// Execute runs opts.Command with an ephemeral in-process OTLP endpoint, live stdout/stderr capture,
// process metrics, git start/end diffs, and Litestream -> compacted S3 upload on completion.
func Execute(opts Options) (*Result, error) {
	if len(opts.Command) == 0 {
		return nil, fmt.Errorf("command is required")
	}
	if opts.SessionsDir == "" {
		opts.SessionsDir = store.DefaultSessionsDir()
	}
	if opts.ConfigPath == "" {
		opts.ConfigPath = config.DefaultConfigPath()
	}
	if opts.Stdin == nil {
		opts.Stdin = os.Stdin
	}
	if opts.Stdout == nil {
		opts.Stdout = os.Stdout
	}
	if opts.Stderr == nil {
		opts.Stderr = os.Stderr
	}

	cfg, err := config.Load(opts.ConfigPath)
	if err != nil {
		cfg = config.DefaultConfig()
	}
	if opts.Prefix != "" {
		cfg.Prefix = strings.Trim(opts.Prefix, "/")
	}

	noParent := opts.Standalone || strings.EqualFold(strings.TrimSpace(opts.ParentRunID), "none")
	var parentCtx RunContext
	var hasParentCtx bool
	if !noParent {
		parentCtx, hasParentCtx = ParseContext(os.Getenv("DRIFTING_CONTEXT"))
	}

	sessionID := strings.TrimSpace(opts.SessionID)
	if sessionID == "" && hasParentCtx {
		sessionID = parentCtx.SessionID
	}
	if sessionID == "" {
		sessionID = strings.TrimSpace(os.Getenv("DRIFTING_SESSION_ID"))
	}
	if sessionID == "" {
		sessionID = defaultSessionFromCommand(opts.Command)
	}
	sessionID = store.SanitizeID(sessionID)

	var (
		parentRunID   string
		relation      string
		depth         int
		parentTraceID string
		parentSpanID  string
	)
	if !noParent {
		if opts.ParentRunID != "" {
			parentRunID = store.SanitizeID(opts.ParentRunID)
			if hasParentCtx && sessionID == store.SanitizeID(parentCtx.SessionID) && parentRunID == store.SanitizeID(parentCtx.RunID) {
				relation = "subagent"
				depth = parentCtx.Depth + 1
			}
		} else if hasParentCtx && sessionID == store.SanitizeID(parentCtx.SessionID) {
			parentRunID = store.SanitizeID(parentCtx.RunID)
			relation = "subagent"
			depth = parentCtx.Depth + 1
		}
		if relation == "subagent" {
			if tid, sid, ok := ParseTraceparent(os.Getenv("TRACEPARENT")); ok {
				parentTraceID = tid
				parentSpanID = sid
			}
		}
	}

	cwd, _ := os.Getwd()
	hostname, _ := os.Hostname()

	// Spin up in-process replicator + OTLP receiver on an ephemeral localhost port.
	mgr := replicator.NewManager(cfg.StorageType, cfg.Bucket, cfg.Region, cfg.Endpoint)
	rec := otlp.NewReceiver(otlp.Options{
		SessionsDir:    opts.SessionsDir,
		DefaultPrefix:  cfg.Prefix,
		Replicator:     mgr,
		SessionTimeout: 24 * time.Hour, // lifecycle owned by child process exit
	})

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, fmt.Errorf("listen ephemeral otlp port: %w", err)
	}
	otlpAddr := ln.Addr().String()

	httpSrv := &http.Server{
		Handler:           rec.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
	}
	go func() {
		_ = httpSrv.Serve(ln)
	}()

	meta, dbPath, err := rec.StartRun(otlp.StartRunOptions{
		SessionID:     sessionID,
		RunID:         opts.RunID,
		ParentRunID:   parentRunID,
		NoAutoParent:  noParent,
		Relation:      relation,
		Depth:         depth,
		ParentTraceID: parentTraceID,
		ParentSpanID:  parentSpanID,
		Name:          opts.Name,
		S3Prefix:      cfg.Prefix,
	})
	if err != nil {
		_ = httpSrv.Close()
		return nil, fmt.Errorf("start run: %w", err)
	}

	db, ok := rec.DBForRun(meta.RunID)
	if !ok {
		_ = httpSrv.Close()
		return nil, fmt.Errorf("internal error: db missing for run %s", meta.RunID)
	}

	// Capture startup execution & git metadata.
	var startGit gitSnapshot
	if !opts.NoGit {
		startGit = captureGit(cwd)
	}
	_ = rec.UpdateRunMeta(meta.RunID, func(m *store.RunMeta) {
		m.Command = opts.Command
		m.Cwd = cwd
		m.Hostname = hostname
		m.OS = runtime.GOOS
		m.Arch = runtime.GOARCH
		m.GitBranch = startGit.Branch
		m.GitSHA = startGit.SHA
		m.GitDirty = startGit.Dirty
	})
	if len(startGit.Diff) > 0 {
		_ = db.InsertArtifact(store.Artifact{
			TimestampNS: time.Now().UnixNano(),
			Key:         "git.diff.start",
			MediaType:   "text/x-diff",
			Data:        startGit.Diff,
			Metadata:    mustJSON(map[string]any{"branch": startGit.Branch, "sha": startGit.SHA}),
		})
	}

	// Prepare child command with injected standard OTel env vars.
	cmd := exec.Command(opts.Command[0], opts.Command[1:]...)
	cmd.Stdin = opts.Stdin
	otlpBase := fmt.Sprintf("http://%s/r/%s", otlpAddr, meta.RunID)
	cmd.Env = mergeEnv(os.Environ(), map[string]string{
		"OTEL_EXPORTER_OTLP_ENDPOINT":        otlpBase,
		"OTEL_EXPORTER_OTLP_TRACES_ENDPOINT": otlpBase + "/v1/traces",
		"OTEL_EXPORTER_OTLP_LOGS_ENDPOINT":   otlpBase + "/v1/logs",
		"OTEL_EXPORTER_OTLP_PROTOCOL":        "http/protobuf",
		"DRIFTING_SESSION_ID":                meta.SessionID,
		"DRIFTING_RUN_ID":                    meta.RunID,
		"DRIFTING_CONTEXT":                   FormatContext(meta.SessionID, meta.RunID, meta.Depth),
		"DRIFTING_SESSIONS_DIR":              opts.SessionsDir,
	})

	stdoutPipe, err := cmd.StdoutPipe()
	if err != nil {
		_ = rec.FinishRunWithStatus(meta.RunID, "failed")
		_ = httpSrv.Close()
		return nil, fmt.Errorf("stdout pipe: %w", err)
	}
	stderrPipe, err := cmd.StderrPipe()
	if err != nil {
		_ = rec.FinishRunWithStatus(meta.RunID, "failed")
		_ = httpSrv.Close()
		return nil, fmt.Errorf("stderr pipe: %w", err)
	}

	if err := cmd.Start(); err != nil {
		code := 127
		_ = rec.UpdateRunMeta(meta.RunID, func(m *store.RunMeta) { m.ExitCode = &code })
		_ = rec.FinishRunWithStatus(meta.RunID, "failed")
		_ = httpSrv.Close()
		return nil, fmt.Errorf("start command %q: %w", opts.Command[0], err)
	}

	pid := cmd.Process.Pid
	_ = db.InsertProcessEvent(store.ProcessEvent{
		TimestampNS: time.Now().UnixNano(),
		Kind:        "process.start",
		Data: mustJSON(map[string]any{
			"pid":     pid,
			"command": opts.Command,
			"cwd":     cwd,
		}),
	})

	// Forward SIGINT/SIGTERM to child process.
	sigCh := make(chan os.Signal, 2)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
	sigDone := make(chan struct{})
	go func() {
		defer close(sigDone)
		for sig := range sigCh {
			if cmd.Process != nil {
				_ = cmd.Process.Signal(sig)
			}
		}
	}()

	// Periodic lightweight RSS/CPU sampling while child runs.
	statsCtx, cancelStats := context.WithCancel(context.Background())
	statsDone := make(chan struct{})
	go func() {
		defer close(statsDone)
		sampleProcessStats(statsCtx, pid, db, 2*time.Second)
	}()

	// Batch log writer + concurrent stdout/stderr tees.
	logCh := make(chan store.LogRecord, 1024)
	flushDone := make(chan struct{})
	go func() {
		defer close(flushDone)
		runLogFlusher(db, logCh)
	}()

	var ioWG sync.WaitGroup
	ioWG.Add(2)
	go func() {
		defer ioWG.Done()
		teeLines(stdoutPipe, opts.Stdout, "stdout", logCh)
	}()
	go func() {
		defer ioWG.Done()
		teeLines(stderrPipe, opts.Stderr, "stderr", logCh)
	}()

	// Wait for stdout/stderr pipes to close before calling cmd.Wait (per exec.Cmd contract).
	ioWG.Wait()
	waitErr := cmd.Wait()

	cancelStats()
	<-statsDone
	signal.Stop(sigCh)
	close(sigCh)
	<-sigDone

	close(logCh)
	<-flushDone

	exitCode := 0
	if waitErr != nil {
		var ee *exec.ExitError
		if errors.As(waitErr, &ee) {
			exitCode = ee.ExitCode()
		} else {
			exitCode = 1
		}
	}

	_ = db.InsertProcessEvent(store.ProcessEvent{
		TimestampNS: time.Now().UnixNano(),
		Kind:        "process.exit",
		Data:        mustJSON(map[string]any{"pid": pid, "exit_code": exitCode}),
	})

	// Capture ending git diff if repository is dirty.
	if !opts.NoGit {
		endGit := captureGit(cwd)
		if len(endGit.Diff) > 0 {
			_ = db.InsertArtifact(store.Artifact{
				TimestampNS: time.Now().UnixNano(),
				Key:         "git.diff.end",
				MediaType:   "text/x-diff",
				Data:        endGit.Diff,
				Metadata:    mustJSON(map[string]any{"branch": endGit.Branch, "sha": endGit.SHA}),
			})
		}
	}

	// Drain any final in-flight OTLP HTTP exports before closing & checkpointing SQLite.
	shutCtx, shutCancel := context.WithTimeout(context.Background(), 3*time.Second)
	_ = httpSrv.Shutdown(shutCtx)
	shutCancel()

	status := "finished"
	if exitCode != 0 {
		status = "failed"
	}
	_ = rec.UpdateRunMeta(meta.RunID, func(m *store.RunMeta) {
		m.ExitCode = &exitCode
	})
	uploadErr := rec.FinishRunWithStatus(meta.RunID, status)

	return &Result{
		SessionID:   meta.SessionID,
		RunID:       meta.RunID,
		ParentRunID: meta.ParentRunID,
		Relation:    meta.Relation,
		Depth:       meta.Depth,
		DBPath:      dbPath,
		RemoteURL:   meta.RemoteURL(),
		LiveURL:     meta.LiveRemoteURL(),
		UploadErr:   uploadErr,
		ExitCode:    exitCode,
	}, nil
}

func teeLines(src io.Reader, dst io.Writer, streamName string, out chan<- store.LogRecord) {
	sev := "INFO"
	if streamName == "stderr" {
		sev = "ERROR"
	}
	reader := bufio.NewReaderSize(io.TeeReader(src, dst), 32*1024)
	for {
		line, err := reader.ReadString('\n')
		if len(line) > 0 {
			cleaned := strings.TrimRight(line, "\r\n")
			out <- store.LogRecord{
				TimestampNS: time.Now().UnixNano(),
				Source:      streamName,
				Severity:    sev,
				Body:        cleaned,
			}
		}
		if err != nil {
			return
		}
	}
}

func runLogFlusher(db *store.DB, ch <-chan store.LogRecord) {
	const maxBatch = 50
	batch := make([]store.LogRecord, 0, maxBatch)
	ticker := time.NewTicker(250 * time.Millisecond)
	defer ticker.Stop()

	flush := func() {
		if len(batch) == 0 {
			return
		}
		_ = db.InsertLogs(batch)
		batch = batch[:0]
	}

	for {
		select {
		case rec, ok := <-ch:
			if !ok {
				flush()
				return
			}
			batch = append(batch, rec)
			if len(batch) >= maxBatch {
				flush()
			}
		case <-ticker.C:
			flush()
		}
	}
}

func sampleProcessStats(ctx context.Context, pid int, db *store.DB, interval time.Duration) {
	sample := func() {
		cctx, cancel := context.WithTimeout(ctx, time.Second)
		defer cancel()
		out, err := exec.CommandContext(cctx, "ps", "-o", "rss=,pcpu=", "-p", strconv.Itoa(pid)).Output()
		if err != nil {
			return
		}
		fields := strings.Fields(string(out))
		if len(fields) < 2 {
			return
		}
		rssKB, err1 := strconv.ParseInt(fields[0], 10, 64)
		cpuPct, err2 := strconv.ParseFloat(fields[1], 64)
		if err1 != nil || err2 != nil {
			return
		}
		_ = db.InsertProcessEvent(store.ProcessEvent{
			TimestampNS: time.Now().UnixNano(),
			Kind:        "process.stats",
			Data: mustJSON(map[string]any{
				"pid":     pid,
				"rss_kb":  rssKB,
				"cpu_pct": cpuPct,
			}),
		})
	}

	sample()
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			sample()
		}
	}
}

type gitSnapshot struct {
	Branch string
	SHA    string
	Dirty  bool
	Diff   []byte
}

func captureGit(cwd string) gitSnapshot {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	var (
		wg        sync.WaitGroup
		statusOut []byte
		statusErr error
		diffOut   []byte
		diffErr   error
	)

	wg.Add(2)
	go func() {
		defer wg.Done()
		cmd := exec.CommandContext(ctx, "git", "status", "--porcelain=v2", "--branch")
		cmd.Dir = cwd
		statusOut, statusErr = cmd.Output()
	}()
	go func() {
		defer wg.Done()
		cmd := exec.CommandContext(ctx, "git", "diff", "HEAD")
		cmd.Dir = cwd
		diffOut, diffErr = cmd.Output()
	}()
	wg.Wait()

	if statusErr != nil {
		return gitSnapshot{}
	}

	snap := parseGitStatusV2(string(statusOut))
	if snap.SHA == "" {
		return gitSnapshot{}
	}
	if diffErr == nil && len(diffOut) > 0 {
		if len(diffOut) > maxDiffBytes {
			diffOut = append(bytes.Clone(diffOut[:maxDiffBytes]), []byte("\n... [truncated at 2 MiB]\n")...)
		}
		snap.Diff = diffOut
		snap.Dirty = true
	}
	return snap
}

func parseGitStatusV2(out string) gitSnapshot {
	var snap gitSnapshot
	for _, line := range strings.Split(out, "\n") {
		if line == "" {
			continue
		}
		if strings.HasPrefix(line, "# branch.oid ") {
			oid := strings.TrimSpace(strings.TrimPrefix(line, "# branch.oid "))
			if oid != "" && oid != "(initial)" {
				if len(oid) > 12 {
					oid = oid[:12]
				}
				snap.SHA = oid
			}
			continue
		}
		if strings.HasPrefix(line, "# branch.head ") {
			head := strings.TrimSpace(strings.TrimPrefix(line, "# branch.head "))
			if head == "(detached)" {
				snap.Branch = "HEAD"
			} else {
				snap.Branch = head
			}
			continue
		}
		if !strings.HasPrefix(line, "#") {
			snap.Dirty = true
		}
	}
	return snap
}

func defaultSessionFromCommand(argv []string) string {
	if len(argv) == 0 {
		return "default"
	}
	return store.SanitizeID(filepath.Base(argv[0]))
}

func mergeEnv(base []string, overrides map[string]string) []string {
	out := make([]string, 0, len(base)+len(overrides))
	for _, kv := range base {
		k, _, ok := strings.Cut(kv, "=")
		if ok {
			if _, replaced := overrides[k]; replaced {
				continue
			}
		}
		out = append(out, kv)
	}
	for k, v := range overrides {
		out = append(out, k+"="+v)
	}
	return out
}

func mustJSON(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		return "{}"
	}
	return string(b)
}
