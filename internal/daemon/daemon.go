package daemon

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io/fs"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/DeNeutoy/drifting/internal/config"
	"github.com/DeNeutoy/drifting/internal/daemonclient"
	"github.com/DeNeutoy/drifting/internal/otlp"
	"github.com/DeNeutoy/drifting/internal/replicator"
	"github.com/DeNeutoy/drifting/internal/store"
)

// Run starts the drifting background daemon (OTLP/HTTP receiver + Unix control socket + Litestream replicator).
func Run(args []string, version string) error {
	fs := flag.NewFlagSet("daemon", flag.ExitOnError)
	fs.Usage = func() {
		w := fs.Output()
		fmt.Fprintln(w, "\nUsage:  drifting daemon [OPTIONS]\n\nStart the background OTLP/HTTP + Litestream collector daemon\n\nOptions:")
		type row struct{ left, right string }
		var rows []row
		maxLeft := 0
		fs.VisitAll(func(f *flag.Flag) {
			typeName, desc := flag.UnquoteUsage(f)
			left := "      --" + f.Name
			if typeName != "" {
				left += " " + typeName
			}
			if len(left) > maxLeft {
				maxLeft = len(left)
			}
			if desc != "" {
				desc = strings.ToUpper(desc[:1]) + desc[1:]
			}
			if f.DefValue != "" && f.DefValue != "false" && f.DefValue != "0" && f.DefValue != "0s" {
				if typeName == "string" {
					desc += fmt.Sprintf(" (default %q)", f.DefValue)
				} else {
					desc += fmt.Sprintf(" (default %s)", f.DefValue)
				}
			}
			rows = append(rows, row{left, desc})
		})
		for _, r := range rows {
			fmt.Fprintf(w, "%s%s%s\n", r.left, strings.Repeat(" ", maxLeft-len(r.left)+3), r.right)
		}
	}
	configPath := fs.String("config", config.DefaultConfigPath(), "path to config.yaml")
	socketPath := fs.String("socket", daemonclient.DefaultSocketPath(), "path to unix control socket")
	sessionsDir := fs.String("sessions-dir", store.DefaultSessionsDir(), "directory for session SQLite databases")
	otlpAddr := fs.String("otlp-addr", "", "OTLP/HTTP listen address (default from config or 127.0.0.1:4318)")
	sessionTimeout := fs.Duration("session-timeout", 0, "inactivity timeout before finalizing a run and rolling over (default from config or 2m)")
	logPath := fs.String("log", "", "optional log file path (defaults to stderr)")
	_ = fs.Parse(args)

	if *logPath != "" {
		setupLogFile(*logPath)
	}
	log.SetFlags(log.Ldate | log.Ltime | log.Lmicroseconds)

	cfg, err := config.Load(*configPath)
	if err != nil {
		log.Printf("Warning: could not load config (%v), using defaults", err)
		cfg = config.DefaultConfig()
	}
	if *otlpAddr != "" {
		cfg.OTLPAddr = *otlpAddr
	}
	if *sessionTimeout > 0 {
		cfg.SessionTimeout = *sessionTimeout
	}

	if err := os.MkdirAll(*sessionsDir, 0755); err != nil {
		return fmt.Errorf("create sessions dir %s: %w", *sessionsDir, err)
	}

	if cfg.Bucket != "" {
		log.Printf("drifting daemon %s starting (s3://%s/%s, region=%q, session_timeout=%s)", version, cfg.Bucket, cfg.Prefix, cfg.Region, cfg.SessionTimeout)
	} else {
		log.Printf("drifting daemon %s starting (local-only, sessions=%s, session_timeout=%s)", version, *sessionsDir, cfg.SessionTimeout)
	}

	mgr := replicator.NewManager(cfg.StorageType, cfg.Bucket, cfg.Region, cfg.Endpoint)
	recoverRuns(*sessionsDir, cfg.Prefix, mgr)

	rec := otlp.NewReceiver(otlp.Options{
		SessionsDir:    *sessionsDir,
		DefaultPrefix:  cfg.Prefix,
		Replicator:     mgr,
		SessionTimeout: cfg.SessionTimeout,
	})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go rec.RunReaper(ctx)

	sockListener, err := listenSocket(*socketPath)
	if err != nil {
		return fmt.Errorf("listen on socket %s: %w", *socketPath, err)
	}
	defer sockListener.Close()
	defer os.Remove(*socketPath)
	log.Printf("Control socket listening on %s", *socketPath)
	go acceptConnections(sockListener, mgr, rec, cfg, version)

	httpSrv := &http.Server{
		Addr:              cfg.OTLPAddr,
		Handler:           rec.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
	}
	errCh := make(chan error, 1)
	go func() {
		log.Printf("OTLP/HTTP listening on http://%s (POST /v1/traces, /v1/logs, /s/{session}/v1/...)", cfg.OTLPAddr)
		if err := httpSrv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			errCh <- err
		}
	}()

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)

	select {
	case err := <-errCh:
		return fmt.Errorf("OTLP HTTP server failed: %w", err)
	case <-sigCh:
	}

	log.Println("Shutting down drifting daemon...")
	cancel()

	shutCtx, shutCancel := context.WithTimeout(context.Background(), 5*time.Second)
	_ = httpSrv.Shutdown(shutCtx)
	shutCancel()

	rec.FinishAll()
	mgr.StopAll()
	log.Println("Shutdown complete.")
	return nil
}

func setupLogFile(logPath string) {
	_ = os.MkdirAll(filepath.Dir(logPath), 0755)
	f, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0644)
	if err != nil {
		log.Printf("Warning: could not open log file %s: %v", logPath, err)
		return
	}
	log.SetOutput(f)
}

func listenSocket(p string) (net.Listener, error) {
	if err := os.MkdirAll(filepath.Dir(p), 0755); err != nil {
		return nil, err
	}
	_ = os.Remove(p)
	return net.Listen("unix", p)
}

// recoverRuns recursively scans sessionsDir for SQLite DBs without a .done marker and resumes replication.
func recoverRuns(sessionsDir, defaultPrefix string, mgr *replicator.Manager) {
	_ = filepath.WalkDir(sessionsDir, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || !strings.HasSuffix(d.Name(), ".db") {
			return nil
		}
		runDir := filepath.Dir(p)
		if _, err := os.Stat(filepath.Join(runDir, ".done")); err == nil {
			return nil
		}

		runID := filepath.Base(runDir)
		sessionID := filepath.Base(filepath.Dir(runDir))
		s3Prefix := path.Join(defaultPrefix, sessionID, runID)
		if meta, err := store.ReadMeta(runDir); err == nil {
			if meta.RunID != "" {
				runID = meta.RunID
			}
			if meta.S3Prefix != "" {
				s3Prefix = meta.S3Prefix
			}
		}

		log.Printf("Recovering unfinished run %s/%s (%s -> %s)", sessionID, runID, p, s3Prefix)
		if err := mgr.Start(runID, p, s3Prefix); err != nil {
			log.Printf("Failed to recover run %s: %v", runID, err)
		}
		return nil
	})
}

func acceptConnections(listener net.Listener, mgr *replicator.Manager, rec *otlp.Receiver, cfg *config.Config, version string) {
	for {
		conn, err := listener.Accept()
		if err != nil {
			return
		}
		go handleConnection(conn, mgr, rec, cfg, version)
	}
}

func handleConnection(conn net.Conn, mgr *replicator.Manager, rec *otlp.Receiver, cfg *config.Config, version string) {
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(30 * time.Second))

	var req daemonclient.Request
	if err := json.NewDecoder(conn).Decode(&req); err != nil {
		_ = json.NewEncoder(conn).Encode(daemonclient.Response{OK: false, Error: "invalid request"})
		return
	}

	var resp daemonclient.Response
	switch req.Action {
	case "ping":
		resp = daemonclient.Response{
			OK:             true,
			Version:        version,
			OTLPAddr:       cfg.OTLPAddr,
			SessionTimeout: cfg.SessionTimeout.String(),
			ActiveRuns:     mgr.ActiveCount(),
		}

	default:
		resp = daemonclient.Response{OK: false, Error: fmt.Sprintf("unknown action: %s", req.Action)}
	}

	_ = json.NewEncoder(conn).Encode(resp)
}
