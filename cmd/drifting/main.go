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
	"strings"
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
		printRootUsage(os.Stdout)
		return
	}

	cmd := os.Args[1]
	args := os.Args[2:]

	// Support `drifting help <command>` just like `docker help <command>`.
	if cmd == "help" && len(args) > 0 {
		cmd = args[0]
		args = []string{"--help"}
	}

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
	case "configure":
		err = runConfigure(args)
	case "ping":
		err = runPing(args)
	case "version", "-v", "--version":
		fmt.Printf("drifting %s\n", version)
		return
	case "-h", "--help", "help":
		printRootUsage(os.Stdout)
		return
	default:
		fmt.Fprintf(os.Stderr, "drifting: '%s' is not a drifting command.\nSee 'drifting --help'\n", cmd)
		os.Exit(1)
	}

	if err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		os.Exit(1)
	}
}

func runCommand(args []string) (int, error) {
	fs := flag.NewFlagSet("run", flag.ExitOnError)
	setSubcommandUsage(fs,
		"drifting run [OPTIONS] -- COMMAND [ARG...]",
		"Run a command wrapped with ephemeral OTLP, stdout/stderr, git diffs, and CPU/RSS capture",
	)
	sessionID := fs.String("session", "", "logical session ID (default: inherited or command basename)")
	runID := fs.String("id", "", "optional explicit run ID")
	parentID := fs.String("parent", "", "optional parent run ID (or 'none' to disable auto-linking)")
	standalone := fs.Bool("standalone", false, "do not inherit DRIFTING_CONTEXT or auto-link to a parent run")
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
		SessionID:   *sessionID,
		RunID:       *runID,
		ParentRunID: *parentID,
		Standalone:  *standalone,
		Name:        *name,
		Prefix:      *prefix,
		SessionsDir: *dir,
		ConfigPath:  *cfgPath,
		NoGit:       *noGit,
	})
	if err != nil {
		return 1, err
	}

	if res.UploadErr != nil {
		fmt.Fprintf(os.Stderr, "[drifting] warning: S3 upload failed (%v) — saved locally at %s\n", res.UploadErr, res.DBPath)
		if !*quiet {
			fmt.Fprintf(os.Stderr, "[drifting] inspect with: drifting show %s\n", res.RunID)
		}
	} else if !*quiet {
		if res.RemoteURL != "" {
			fmt.Fprintf(os.Stderr, "[drifting] saved %s/%s (exit=%d) -> %s\n",
				res.SessionID, res.RunID, res.ExitCode, res.RemoteURL)
			fmt.Fprintf(os.Stderr, "[drifting] inspect with: drifting show %s\n", res.RunID)
		} else {
			fmt.Fprintf(os.Stderr, "[drifting] saved %s/%s (exit=%d, local-only) — inspect with: drifting show %s\n",
				res.SessionID, res.RunID, res.ExitCode, res.RunID)
		}
	}
	return res.ExitCode, nil
}

func runTail(args []string) error {
	fs := flag.NewFlagSet("tail", flag.ExitOnError)
	setSubcommandUsage(fs,
		"drifting tail [OPTIONS]",
		"Live-stream spans, logs, and events (local or streaming live from S3)",
	)
	dir := fs.String("dir", "", "local sessions directory (default ~/.drifting/sessions, or cache dir with --bucket)")
	bucket := fs.String("bucket", "", "S3 bucket to live-sync from")
	region := fs.String("region", "", "AWS region for S3 bucket")
	prefix := fs.String("prefix", "", "S3 prefix (default from config or 'sessions')")
	endpoint := fs.String("endpoint", "", "custom S3 endpoint URL (for R2/MinIO)")
	sessionID := fs.String("session", "", "only tail runs in this session ID")
	runID := fs.String("run", "", "only tail this specific run ID")
	only := fs.String("only", "all", "filter stream: all | spans | logs | events")
	interval := fs.Duration("interval", 500*time.Millisecond, "SQLite poll interval")
	noColor := fs.Bool("no-color", false, "disable ANSI colors")
	_ = fs.Parse(args)

	cfg, _ := config.Load(config.DefaultConfigPath())
	normBucket, normPrefix := syncer.NormalizeBucketAndPrefix(*bucket, *prefix)
	*bucket = normBucket
	*prefix = normPrefix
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
			Bucket:        *bucket,
			Region:        *region,
			Prefix:        *prefix,
			Endpoint:      *endpoint,
			LocalDir:      watchDir,
			SessionFilter: *sessionID,
			RunFilter:     *runID,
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
		Dir:           watchDir,
		SessionFilter: *sessionID,
		RunFilter:     *runID,
		Only:          *only,
		PollInterval:  *interval,
		Color:         !*noColor,
		Out:           os.Stdout,
	})
	return tl.Run(ctx)
}

func runLS(args []string) error {
	fs := flag.NewFlagSet("ls", flag.ExitOnError)
	setSubcommandUsage(fs,
		"drifting ls [OPTIONS] [DIR|s3://BUCKET/PREFIX]",
		"List local or remote S3 runs",
	)
	dir := fs.String("dir", store.DefaultSessionsDir(), "local sessions directory or s3://bucket/prefix URI")
	sessionFilter := fs.String("session", "", "filter by session ID")
	remote := fs.Bool("remote", false, "list runs from configured S3 bucket")
	region := fs.String("region", "", "AWS region override for s3:// URIs")
	endpoint := fs.String("endpoint", "", "custom S3 endpoint URL for s3:// URIs (R2/MinIO)")
	pos, err := parseFlagsAnywhere(fs, args)
	if err != nil {
		return err
	}

	target := *dir
	if len(pos) > 0 {
		target = pos[0]
	}

	if strings.HasPrefix(target, "s3://") {
		bucket, prefix := syncer.NormalizeBucketAndPrefix(target, "")
		return runLSRemote(bucket, prefix, *region, *endpoint, *sessionFilter)
	}
	if *remote {
		return runLSRemote("", "", *region, *endpoint, *sessionFilter)
	}

	summaries, err := store.DiscoverRuns(target)
	if err != nil {
		return err
	}

	var filtered []store.RunSummary
	for _, s := range summaries {
		if *sessionFilter != "" && s.Meta.SessionID != *sessionFilter {
			continue
		}
		filtered = append(filtered, s)
	}
	if len(filtered) == 0 {
		fmt.Printf("No runs found in %s\n", target)
		return nil
	}

	return renderLSTable(filtered)
}

func runLSRemote(bucket, prefix, region, endpoint, sessionFilter string) error {
	cfg, _ := config.Load(config.DefaultConfigPath())
	bucket, prefix = syncer.NormalizeBucketAndPrefix(bucket, prefix)
	if bucket == "" {
		bucket = cfg.Bucket
	}
	if bucket == "" {
		return fmt.Errorf("no S3 bucket configured (run 'drifting configure' or pass an s3:// URI)")
	}
	if prefix == "" {
		prefix = cfg.Prefix
	}
	if region == "" {
		region = cfg.Region
	}
	if endpoint == "" {
		endpoint = cfg.Endpoint
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	runs, err := syncer.ListRemoteRuns(ctx, syncer.ListOptions{
		Bucket:        bucket,
		Region:        region,
		Prefix:        prefix,
		Endpoint:      endpoint,
		SessionFilter: sessionFilter,
	})
	if err != nil {
		return err
	}
	if len(runs) == 0 {
		fmt.Printf("No runs found in s3://%s/%s\n", bucket, prefix)
		return nil
	}

	summaries := make([]store.RunSummary, 0, len(runs))
	for _, r := range runs {
		meta := r.Meta
		if meta.StartTimeNS == 0 && !r.LastModified.IsZero() {
			meta.StartTimeNS = r.LastModified.UnixNano()
		}
		summaries = append(summaries, store.RunSummary{
			Meta:      meta,
			SizeBytes: r.SizeBytes,
		})
	}
	return renderLSTable(summaries)
}

func renderLSTable(summaries []store.RunSummary) error {
	w := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
	fmt.Fprintln(w, "SESSION\tRUN_ID\tSTATUS\tDURATION\tPARENT\tSTARTED\tSIZE\tREMOTE")
	for _, s := range summaries {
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
		status := s.Meta.Status
		if s.Meta.ExitCode != nil && *s.Meta.ExitCode != 0 {
			status = fmt.Sprintf("%s(%d)", status, *s.Meta.ExitCode)
		}
		parent := s.Meta.ParentRunID
		if parent == "" {
			parent = "-"
		}
		remote := "-"
		if s.Meta.S3Bucket != "" {
			remote = "s3://" + s.Meta.S3Bucket
		}
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n",
			s.Meta.SessionID, s.Meta.RunID, status, dur, parent, started, formatBytes(s.SizeBytes), remote)
	}
	return w.Flush()
}

func runExport(args []string) error {
	fs := flag.NewFlagSet("export", flag.ExitOnError)
	setSubcommandUsage(fs,
		"drifting export [OPTIONS] RUN_ID|SESSION/RUN|PATH|s3://...",
		"Export a run to Chrome Trace / Perfetto JSON",
	)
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
		return fmt.Errorf("usage: drifting export <run_id|session/run|path|s3://...> [--format perfetto] [-o trace.json]")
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

func runPing(args []string) error {
	fs := flag.NewFlagSet("ping", flag.ExitOnError)
	setSubcommandUsage(fs,
		"drifting ping [OPTIONS]",
		"Check running daemon status and active run count",
	)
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
