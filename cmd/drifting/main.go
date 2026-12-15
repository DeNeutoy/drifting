package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"log"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"syscall"
	"text/tabwriter"
	"time"

	"github.com/DeNeutoy/drifting/internal/config"
	"github.com/DeNeutoy/drifting/internal/daemon"
	"github.com/DeNeutoy/drifting/internal/daemonclient"
	"github.com/DeNeutoy/drifting/internal/runner"
	"github.com/DeNeutoy/drifting/internal/store"
	"github.com/DeNeutoy/drifting/internal/syncer"
	"github.com/DeNeutoy/drifting/internal/tailer"
)

// Overridden at build time via -ldflags="-X main.version=..."
var version = "dev"

func main() {
	if len(os.Args) < 2 {
		printUsage()
		os.Exit(1)
	}

	cmd := os.Args[1]
	args := os.Args[2:]

	var err error
	switch cmd {
	case "run":
		code, rerr := runCommand(args)
		if rerr != nil {
			fmt.Fprintf(os.Stderr, "error: %v\n", rerr)
			os.Exit(1)
		}
		os.Exit(code)
	case "daemon":
		err = daemon.Run(args, version)
	case "tail":
		err = runTail(args)
	case "ls":
		err = runLS(args)
	case "show":
		err = runShow(args)
	case "export":
		err = runExport(args)
	case "start":
		err = runStart(args)
	case "finish":
		err = runFinish(args)
	case "session":
		err = runSessionCompat(args)
	case "ping":
		err = runPing(args)
	case "version", "-v", "--version":
		fmt.Printf("drifting %s\n", version)
		return
	case "-h", "--help", "help":
		printUsage()
		return
	default:
		fmt.Fprintf(os.Stderr, "Unknown command: %s\n\n", cmd)
		printUsage()
		os.Exit(1)
	}

	if err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		os.Exit(1)
	}
}

func printUsage() {
	fmt.Fprintln(os.Stderr, `drifting — local-first, S3-streamed OTLP trace & log flight recorder

Usage:
  drifting run     [--thread ID] [--parent RUN_ID] [--prefix PFX] [--no-git] [--quiet] -- <cmd...>
  drifting daemon  [--otlp-addr 127.0.0.1:4318] [--session-timeout 2m] [--config PATH]
  drifting tail    [--dir DIR] [--bucket BKT --prefix PFX] [--thread ID] [--run ID] [--only all|spans|logs]
  drifting ls      [--dir DIR] [--thread ID]
  drifting show    <run_id|thread/run|path|s3://...> | --thread ID [--only all|spans|logs] [--artifact KEY]
  drifting export  <run_id|thread/run|path|s3://...> [--format perfetto] [-o trace.json]
  drifting start   [--thread ID] [--parent RUN_ID] [--name NAME] [--prefix PFX]
  drifting finish  <run_id|thread_id>
  drifting ping    [--socket PATH]
  drifting version`)
}

func runCommand(args []string) (int, error) {
	fs := flag.NewFlagSet("run", flag.ExitOnError)
	threadID := fs.String("thread", "", "logical thread / conversation ID (default: command basename)")
	runID := fs.String("id", "", "optional explicit run ID")
	parentID := fs.String("parent", "", "optional parent run ID (for explicit forking)")
	name := fs.String("name", "", "optional display name")
	prefix := fs.String("prefix", "", "optional S3 prefix override")
	dir := fs.String("dir", store.DefaultSessionsDir(), "local sessions directory")
	cfgPath := fs.String("config", config.DefaultConfigPath(), "path to config.yaml")
	noGit := fs.Bool("no-git", false, "skip capturing git metadata and diffs")
	quiet := fs.Bool("quiet", false, "suppress drifting summary line on stderr")
	verbose := fs.Bool("verbose", false, "show internal drifting replicator/OTLP logs on stderr")
	_ = fs.Parse(args)

	cmdArgs := fs.Args()
	if len(cmdArgs) == 0 {
		return 1, fmt.Errorf("usage: drifting run [flags] -- <command...>")
	}

	if !*verbose {
		log.SetOutput(io.Discard)
	}

	res, err := runner.Execute(runner.Options{
		Command:     cmdArgs,
		ThreadID:    *threadID,
		RunID:       *runID,
		ParentRunID: *parentID,
		Name:        *name,
		Prefix:      *prefix,
		SessionsDir: *dir,
		ConfigPath:  *cfgPath,
		NoGit:       *noGit,
	})
	if err != nil {
		return 1, err
	}

	if !*quiet {
		if res.RemoteURL != "" {
			fmt.Fprintf(os.Stderr, "[drifting] saved %s/%s (exit=%d) -> %s\n",
				res.ThreadID, res.RunID, res.ExitCode, res.RemoteURL)
			fmt.Fprintf(os.Stderr, "[drifting] inspect with: drifting show %s\n", res.RunID)
		} else {
			fmt.Fprintf(os.Stderr, "[drifting] saved %s/%s (exit=%d, local-only) — inspect with: drifting show %s\n",
				res.ThreadID, res.RunID, res.ExitCode, res.RunID)
		}
	}
	return res.ExitCode, nil
}

func runTail(args []string) error {
	fs := flag.NewFlagSet("tail", flag.ExitOnError)
	dir := fs.String("dir", "", "local sessions directory (default ~/.drifting/sessions, or cache dir with --bucket)")
	bucket := fs.String("bucket", "", "S3 bucket to live-sync from")
	region := fs.String("region", "", "AWS region for S3 bucket")
	prefix := fs.String("prefix", "", "S3 prefix (default from config or 'sessions')")
	endpoint := fs.String("endpoint", "", "custom S3 endpoint URL (for R2/MinIO)")
	threadID := fs.String("thread", "", "only tail runs in this thread ID")
	runID := fs.String("run", "", "only tail this specific run ID")
	only := fs.String("only", "all", "filter stream: all | spans | logs")
	interval := fs.Duration("interval", 500*time.Millisecond, "SQLite poll interval")
	noColor := fs.Bool("no-color", false, "disable ANSI colors")
	_ = fs.Parse(args)

	cfg, _ := config.Load(config.DefaultConfigPath())
	if *prefix == "" {
		*prefix = cfg.Prefix
	}
	if *region == "" {
		*region = cfg.Region
	}
	if *endpoint == "" {
		*endpoint = cfg.Endpoint
	}

	watchDir := *dir
	if watchDir == "" {
		if *bucket != "" {
			watchDir = filepath.Join(store.DefaultBaseDir(), "sync-cache", *bucket, *prefix)
		} else {
			watchDir = store.DefaultSessionsDir()
		}
	}

	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer cancel()

	if *bucket != "" {
		s, err := syncer.New(syncer.Options{
			Bucket:       *bucket,
			Region:       *region,
			Prefix:       *prefix,
			Endpoint:     *endpoint,
			LocalDir:     watchDir,
			ThreadFilter: *threadID,
			RunFilter:    *runID,
		})
		if err != nil {
			return err
		}
		go s.Run(ctx)
		log.Printf("tailing s3://%s/%s/ (cache: %s)", *bucket, *prefix, watchDir)
	} else {
		log.Printf("tailing local runs in %s", watchDir)
	}

	tl := tailer.New(tailer.Options{
		Dir:          watchDir,
		ThreadFilter: *threadID,
		RunFilter:    *runID,
		Only:         *only,
		PollInterval: *interval,
		Color:        !*noColor,
		Out:          os.Stdout,
	})
	return tl.Run(ctx)
}

func runLS(args []string) error {
	fs := flag.NewFlagSet("ls", flag.ExitOnError)
	dir := fs.String("dir", store.DefaultSessionsDir(), "sessions directory")
	threadFilter := fs.String("thread", "", "filter by thread ID")
	_ = fs.Parse(args)

	summaries, err := store.DiscoverRuns(*dir)
	if err != nil {
		return err
	}

	var filtered []store.RunSummary
	for _, s := range summaries {
		if *threadFilter != "" && s.Meta.ThreadID != *threadFilter {
			continue
		}
		filtered = append(filtered, s)
	}
	if len(filtered) == 0 {
		fmt.Printf("No runs found in %s\n", *dir)
		return nil
	}

	w := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
	fmt.Fprintln(w, "THREAD\tRUN_ID\tSTATUS\tEXIT\tSPANS\tERRORS\tLOGS\tDURATION\tPARENT\tSTARTED")
	for _, s := range filtered {
		started := "-"
		if s.Meta.StartTimeNS > 0 {
			started = time.Unix(0, s.Meta.StartTimeNS).Format("2006-01-02 15:04:05")
		}
		dur := "-"
		if s.Meta.StartTimeNS > 0 && s.Meta.EndTimeNS >= s.Meta.StartTimeNS {
			dur = time.Duration(s.Meta.EndTimeNS - s.Meta.StartTimeNS).Round(time.Millisecond).String()
		} else if s.Meta.Status == "active" && s.Meta.StartTimeNS > 0 {
			dur = time.Since(time.Unix(0, s.Meta.StartTimeNS)).Round(time.Second).String() + "*"
		}
		exitStr := "-"
		if s.Meta.ExitCode != nil {
			exitStr = strconv.Itoa(*s.Meta.ExitCode)
		}
		parent := s.Meta.ParentRunID
		if parent == "" {
			parent = "-"
		}
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%d\t%d\t%d\t%s\t%s\t%s\n",
			s.Meta.ThreadID, s.Meta.RunID, s.Meta.Status, exitStr, s.SpanCount, s.ErrorCount, s.LogCount, dur, parent, started)
	}
	return w.Flush()
}

func runExport(args []string) error {
	fs := flag.NewFlagSet("export", flag.ExitOnError)
	dir := fs.String("dir", store.DefaultSessionsDir(), "sessions directory")
	region := fs.String("region", "", "AWS region for s3:// URIs (default from config)")
	endpoint := fs.String("endpoint", "", "custom S3 endpoint URL for s3:// URIs (R2/MinIO)")
	format := fs.String("format", "perfetto", "export format (perfetto)")
	outPath := fs.String("o", "", "output file path (default stdout)")
	pos, err := parseFlagsAnywhere(fs, args)
	if err != nil {
		return err
	}

	if len(pos) < 1 {
		return fmt.Errorf("usage: drifting export <run_id|thread/run|path|s3://...> [--format perfetto] [-o trace.json]")
	}
	if *format != "perfetto" && *format != "chrome" {
		return fmt.Errorf("unsupported format %q (supported: perfetto)", *format)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	dbPath, displayPath, cleanup, err := resolveRunDB(ctx, *dir, pos[0], *region, *endpoint)
	if err != nil {
		return err
	}
	defer cleanup()

	db, err := store.OpenRead(dbPath)
	if err != nil {
		return err
	}
	defer db.Close()

	var out = os.Stdout
	if *outPath != "" && *outPath != "-" {
		f, err := os.Create(*outPath)
		if err != nil {
			return err
		}
		defer f.Close()
		out = f
	}

	if err := store.ExportPerfetto(db, out); err != nil {
		return err
	}
	if *outPath != "" && *outPath != "-" {
		fmt.Fprintf(os.Stderr, "Exported %s -> %s (load at https://ui.perfetto.dev)\n", displayPath, *outPath)
	}
	return nil
}

func runStart(args []string) error {
	fs := flag.NewFlagSet("start", flag.ExitOnError)
	threadID := fs.String("thread", "default", "logical thread / conversation ID")
	runID := fs.String("id", "", "optional explicit run ID")
	parentID := fs.String("parent", "", "optional parent run ID (for explicit forking)")
	name := fs.String("name", "", "optional display name")
	prefix := fs.String("prefix", "", "optional S3 prefix override")
	sock := fs.String("socket", daemonclient.DefaultSocketPath(), "drifting daemon socket path")
	_ = fs.Parse(args)

	resp, err := daemonclient.Send(*sock, daemonclient.Request{
		Action:      "start_run",
		ThreadID:    *threadID,
		RunID:       *runID,
		ParentRunID: *parentID,
		Name:        *name,
		S3Prefix:    *prefix,
	})
	if err != nil {
		return fmt.Errorf("could not reach drifting daemon at %s: %w", *sock, err)
	}
	if !resp.OK {
		return fmt.Errorf("daemon error: %s", resp.Error)
	}
	fmt.Println(resp.RunID)
	if resp.OTLPAddr != "" {
		fmt.Fprintf(os.Stderr, "thread=%s run=%s parent=%s\n", resp.ThreadID, resp.RunID, resp.ParentRunID)
		fmt.Fprintf(os.Stderr, "OTEL_EXPORTER_OTLP_ENDPOINT=http://%s/s/%s\n", resp.OTLPAddr, resp.RunID)
	}
	return nil
}

func runFinish(args []string) error {
	fs := flag.NewFlagSet("finish", flag.ExitOnError)
	sock := fs.String("socket", daemonclient.DefaultSocketPath(), "drifting daemon socket path")
	pos, err := parseFlagsAnywhere(fs, args)
	if err != nil {
		return err
	}
	if len(pos) < 1 {
		return fmt.Errorf("usage: drifting finish <run_id|thread_id>")
	}

	resp, err := daemonclient.Send(*sock, daemonclient.Request{
		Action: "finish",
		RunID:  pos[0],
	})
	if err != nil {
		return fmt.Errorf("could not reach drifting daemon at %s: %w", *sock, err)
	}
	if !resp.OK {
		return fmt.Errorf("daemon error: %s", resp.Error)
	}
	fmt.Fprintf(os.Stderr, "Finished %s\n", resp.RunID)
	return nil
}

func runSessionCompat(args []string) error {
	if len(args) < 1 {
		return fmt.Errorf("usage: drifting start|finish [flags]")
	}
	switch args[0] {
	case "start":
		return runStart(args[1:])
	case "finish":
		return runFinish(args[1:])
	default:
		return fmt.Errorf("unknown session subcommand %q (use 'drifting start' or 'drifting finish')", args[0])
	}
}

func runPing(args []string) error {
	fs := flag.NewFlagSet("ping", flag.ExitOnError)
	sock := fs.String("socket", daemonclient.DefaultSocketPath(), "drifting daemon socket path")
	_ = fs.Parse(args)

	resp, err := daemonclient.Send(*sock, daemonclient.Request{Action: "ping"})
	if err != nil {
		return fmt.Errorf("drifting daemon not reachable at %s: %w", *sock, err)
	}
	if !resp.OK {
		return fmt.Errorf("daemon error: %s", resp.Error)
	}
	fmt.Printf("drifting daemon %s ok (otlp=http://%s session_timeout=%s active_runs=%d)\n",
		resp.Version, resp.OTLPAddr, resp.SessionTimeout, resp.ActiveRuns)
	return nil
}

// parseFlagsAnywhere lets users place flags before or after positional arguments.
func parseFlagsAnywhere(fs *flag.FlagSet, args []string) ([]string, error) {
	var pos []string
	for len(args) > 0 {
		if err := fs.Parse(args); err != nil {
			return nil, err
		}
		rest := fs.Args()
		if len(rest) == 0 {
			break
		}
		pos = append(pos, rest[0])
		args = rest[1:]
	}
	return pos, nil
}
