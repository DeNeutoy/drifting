package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/DeNeutoy/drifting/internal/config"
	"github.com/DeNeutoy/drifting/internal/store"
	"github.com/DeNeutoy/drifting/internal/syncer"
)

// resolveRunDB resolves a run ID, <session>/<run>, local .db/directory path, or s3://... URI
// to a readable local SQLite path, along with a display label and cleanup function.
func resolveRunDB(ctx context.Context, sessionsDir, target, region, endpoint string) (localPath, displayPath string, cleanup func(), err error) {
	cleanup = func() {}
	if _, _, isS3 := syncer.ParseS3URI(target); isS3 {
		cfg, _ := config.Load(config.DefaultConfigPath())
		if region == "" {
			region = cfg.Region
		}
		if endpoint == "" {
			endpoint = cfg.Endpoint
		}
		p, clean, ferr := syncer.FetchS3DB(ctx, target, syncer.FetchOptions{
			Region:   region,
			Endpoint: endpoint,
		})
		if ferr != nil {
			return "", "", cleanup, ferr
		}
		return p, target, clean, nil
	}

	p, err := store.FindRunDB(sessionsDir, target)
	if err != nil {
		return "", "", cleanup, err
	}
	return p, p, cleanup, nil
}

func runShow(args []string) error {
	fs := flag.NewFlagSet("show", flag.ExitOnError)
	setSubcommandUsage(fs,
		"drifting show [OPTIONS] [RUN_ID|SESSION/RUN|PATH|s3://...]",
		"Inspect a run's metadata, span tree, logs, events, sub-agents, and artifacts",
	)
	dir := fs.String("dir", store.DefaultSessionsDir(), "sessions directory")
	sessionFilter := fs.String("session", "", "select latest run in this session when no target is given")
	region := fs.String("region", "", "AWS region for s3:// URIs (default from config)")
	endpoint := fs.String("endpoint", "", "custom S3 endpoint URL for s3:// URIs (R2/MinIO)")
	only := fs.String("only", "all", "sections to show: all | spans | logs | events")
	artifactKey := fs.String("artifact", "", "print raw contents of an artifact by key (e.g. git.diff.end)")
	pos, err := parseFlagsAnywhere(fs, args)
	if err != nil {
		return err
	}

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	var dbPath, displayPath string
	cleanup := func() {}
	if len(pos) > 0 {
		dbPath, displayPath, cleanup, err = resolveRunDB(ctx, *dir, pos[0], *region, *endpoint)
		if err != nil {
			return err
		}
	} else if *sessionFilter != "" {
		summaries, err := store.DiscoverRuns(*dir)
		if err != nil {
			return err
		}
		var fallbackPath string
		for _, s := range summaries {
			if s.Meta.SessionID != *sessionFilter {
				continue
			}
			if fallbackPath == "" {
				fallbackPath = s.DBPath
			}
			if s.Meta.Relation != "subagent" {
				dbPath = s.DBPath
				displayPath = s.DBPath
				break
			}
		}
		if dbPath == "" && fallbackPath != "" {
			dbPath = fallbackPath
			displayPath = fallbackPath
		}
		if dbPath == "" {
			return fmt.Errorf("no runs found for session %q in %s", *sessionFilter, *dir)
		}
	} else {
		return fmt.Errorf("usage: drifting show <run_id|session/run|path|s3://...> (or --session <id>)")
	}
	defer cleanup()

	db, err := store.OpenRead(dbPath)
	if err != nil {
		return err
	}
	defer db.Close()

	if *artifactKey != "" {
		art, err := db.ReadArtifact(*artifactKey)
		if err != nil {
			return fmt.Errorf("artifact %q not found in %s: %w", *artifactKey, displayPath, err)
		}
		_, err = os.Stdout.Write(art.Data)
		if err == nil && len(art.Data) > 0 && art.Data[len(art.Data)-1] != '\n' {
			_, err = os.Stdout.Write([]byte("\n"))
		}
		return err
	}

	return renderRunShow(ctx, os.Stdout, db, displayPath, *only, *region, *endpoint)
}

func renderRunShow(ctx context.Context, w io.Writer, db *store.DB, displayPath, only, region, endpoint string) error {
	meta, err := db.ReadRunInfo()
	if err != nil {
		return err
	}
	spans, err := db.QueryAllSpans()
	if err != nil {
		return err
	}
	logs, err := db.QueryLogsAfter(0, 0)
	if err != nil {
		return err
	}
	procEvents, err := db.QueryProcessEvents()
	if err != nil {
		return err
	}
	artifacts, err := db.QueryArtifacts()
	if err != nil {
		return err
	}

	// Header summary
	fmt.Fprintf(w, "Run:      %s/%s\n", meta.SessionID, meta.RunID)
	statusLine := meta.Status
	if meta.ExitCode != nil {
		statusLine = fmt.Sprintf("%s (exit=%d)", statusLine, *meta.ExitCode)
	}
	if meta.StartTimeNS > 0 && meta.EndTimeNS >= meta.StartTimeNS {
		dur := time.Duration(meta.EndTimeNS - meta.StartTimeNS).Round(time.Millisecond)
		statusLine += fmt.Sprintf("  duration=%s", dur)
	}
	fmt.Fprintf(w, "Status:   %s\n", statusLine)
	if meta.StartTimeNS > 0 {
		fmt.Fprintf(w, "Started:  %s\n", time.Unix(0, meta.StartTimeNS).Format("2006-01-02 15:04:05 MST"))
	}
	if meta.ParentRunID != "" {
		parentInfo := meta.ParentRunID
		var details []string
		if meta.Relation != "" {
			details = append(details, meta.Relation)
		}
		if meta.Depth > 0 {
			details = append(details, fmt.Sprintf("depth=%d", meta.Depth))
		}
		if meta.ParentSpanID != "" {
			sid := meta.ParentSpanID
			if len(sid) > 8 {
				sid = sid[:8]
			}
			details = append(details, "span="+sid)
		}
		if len(details) > 0 {
			parentInfo += " (" + strings.Join(details, ", ") + ")"
		}
		fmt.Fprintf(w, "Parent:   %s\n", parentInfo)
	}
	if len(meta.Command) > 0 {
		fmt.Fprintf(w, "Command:  %s\n", strings.Join(meta.Command, " "))
	}
	if meta.Cwd != "" {
		fmt.Fprintf(w, "Cwd:      %s\n", meta.Cwd)
	}
	if meta.Hostname != "" || meta.OS != "" {
		fmt.Fprintf(w, "Host:     %s (%s/%s)\n", meta.Hostname, meta.OS, meta.Arch)
	}
	if meta.GitBranch != "" || meta.GitSHA != "" {
		dirty := ""
		if meta.GitDirty {
			dirty = " (dirty)"
		}
		fmt.Fprintf(w, "Git:      %s @ %s%s\n", meta.GitBranch, meta.GitSHA, dirty)
	}
	if peakRSSKB, peakCPU, samples := summarizeProcessStats(procEvents); samples > 0 {
		fmt.Fprintf(w, "Process:  peak_rss=%.1fMB  peak_cpu=%.1f%%  samples=%d\n", float64(peakRSSKB)/1024.0, peakCPU, samples)
	}
	fmt.Fprintf(w, "DB:       %s\n", displayPath)
	if remote := meta.RemoteURL(); remote != "" {
		endpointSuffix := ""
		if meta.S3Endpoint != "" {
			endpointSuffix = fmt.Sprintf("  (endpoint=%s)", meta.S3Endpoint)
		}
		fmt.Fprintf(w, "Remote:   %s%s\n", remote, endpointSuffix)
		fmt.Fprintf(w, "Live:     %s\n", meta.LiveRemoteURL())
	} else if !strings.HasPrefix(displayPath, "s3://") {
		fmt.Fprintln(w, "Remote:   local-only")
	}

	if only == "all" || only == "spans" {
		fmt.Fprintf(w, "\nSpans (%d):\n", len(spans))
		if len(spans) == 0 {
			fmt.Fprintln(w, "  (none)")
		} else {
			printSpanTree(w, spans)
		}
	}

	if only == "all" || only == "logs" || only == "events" {
		filtered := logs
		heading := "Logs"
		if only == "events" {
			heading = "Events"
			filtered = nil
			for _, rec := range logs {
				if rec.EventName != "" {
					filtered = append(filtered, rec)
				}
			}
		}
		sort.Slice(filtered, func(i, j int) bool {
			if filtered[i].TimestampNS != filtered[j].TimestampNS {
				return filtered[i].TimestampNS < filtered[j].TimestampNS
			}
			return filtered[i].ID < filtered[j].ID
		})
		fmt.Fprintf(w, "\n%s (%d):\n", heading, len(filtered))
		if len(filtered) == 0 {
			fmt.Fprintln(w, "  (none)")
		} else {
			for _, rec := range filtered {
				ts := time.Unix(0, rec.TimestampNS).Format("15:04:05.000")
				tag := formatLogTag(rec)
				spanTag := ""
				if rec.SpanID != "" {
					sid := rec.SpanID
					if len(sid) > 8 {
						sid = sid[:8]
					}
					spanTag = fmt.Sprintf(" [span=%s]", sid)
				}
				if rec.EventName != "" {
					payload := rec.Body
					if payload == "" {
						payload = compactAttributes(rec.Attributes, 4)
					}
					if payload != "" {
						fmt.Fprintf(w, "  %s  %-5s%s  %s  %s\n", ts, tag, spanTag, rec.EventName, payload)
					} else {
						fmt.Fprintf(w, "  %s  %-5s%s  %s\n", ts, tag, spanTag, rec.EventName)
					}
				} else {
					fmt.Fprintf(w, "  %s  %-5s%s  %s\n", ts, tag, spanTag, rec.Body)
				}
			}
		}
	}

	if only == "all" {
		var children []store.RunSummary
		isRemote := strings.HasPrefix(displayPath, "s3://")
		if isRemote {
			if bkt, basePfx, sessID, ok := syncer.ParseS3SessionBase(displayPath); ok {
				if meta.SessionID != "" {
					sessID = meta.SessionID
				}
				cfg, _ := config.Load(config.DefaultConfigPath())
				rgn := region
				if rgn == "" {
					rgn = cfg.Region
				}
				ep := endpoint
				if ep == "" {
					ep = cfg.Endpoint
				}
				listCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
				children, _ = syncer.ListRemoteChildRuns(listCtx, syncer.ListOptions{
					Bucket:        bkt,
					Region:        rgn,
					Prefix:        basePfx,
					Endpoint:      ep,
					SessionFilter: sessID,
				}, meta.RunID)
				cancel()
			}
		} else {
			sessionDir := filepath.Dir(filepath.Dir(displayPath))
			children = store.ChildRuns(sessionDir, meta.RunID)
		}

		if len(children) > 0 {
			fmt.Fprintf(w, "\nSub-agents (%d):\n", len(children))
			for _, ch := range children {
				st := ch.Meta.Status
				if st == "failed" && ch.Meta.ExitCode != nil {
					st = fmt.Sprintf("failed(%d)", *ch.Meta.ExitCode)
				}
				dur := "-"
				if ch.Meta.StartTimeNS > 0 && ch.Meta.EndTimeNS >= ch.Meta.StartTimeNS {
					dur = time.Duration(ch.Meta.EndTimeNS - ch.Meta.StartTimeNS).Round(time.Millisecond).String()
				}
				label := ch.Meta.Name
				if label == "" {
					label = strings.Join(ch.Meta.Command, " ")
				}
				if len(label) > 50 {
					label = label[:47] + "..."
				}
				if isRemote {
					fmt.Fprintf(w, "  %-24s  %-10s  %8s  %-9s  %s\n", ch.Meta.RunID, st, dur, formatBytes(ch.SizeBytes), label)
				} else {
					fmt.Fprintf(w, "  %-24s  %-10s  %8s  spans=%-3d  %s\n", ch.Meta.RunID, st, dur, ch.SpanCount, label)
				}
			}
		}
	}

	if len(artifacts) > 0 && only == "all" {
		fmt.Fprintf(w, "\nArtifacts (%d):\n", len(artifacts))
		for _, a := range artifacts {
			fmt.Fprintf(w, "  %-20s  %-16s  %s\n", a.Key, a.MediaType, formatBytes(a.SizeBytes))
		}
		targetHint := meta.RunID
		if strings.HasPrefix(displayPath, "s3://") {
			targetHint = displayPath
		}
		fmt.Fprintf(w, "  (inspect with: drifting show %s --artifact <key>)\n", targetHint)
	}

	return nil
}

func printSpanTree(w io.Writer, spans []store.Span) {
	byID := make(map[string]store.Span, len(spans))
	children := make(map[string][]store.Span, len(spans))
	for _, s := range spans {
		byID[s.SpanID] = s
	}
	var roots []store.Span
	for _, s := range spans {
		if s.ParentSpanID != "" {
			if _, ok := byID[s.ParentSpanID]; ok {
				children[s.ParentSpanID] = append(children[s.ParentSpanID], s)
				continue
			}
		}
		roots = append(roots, s)
	}

	var walk func(s store.Span, depth int)
	walk = func(s store.Span, depth int) {
		indent := strings.Repeat("  ", depth)
		marker := "OK "
		if s.StatusCode == 2 {
			marker = "ERR"
		}
		dur := time.Duration(s.DurationNS).Round(time.Millisecond)
		if dur == 0 && s.DurationNS > 0 {
			dur = time.Duration(s.DurationNS).Round(time.Microsecond)
		}
		attrs := compactAttributes(s.Attributes, 4)
		extra := ""
		if s.StatusMessage != "" {
			extra += fmt.Sprintf("  msg=%q", s.StatusMessage)
		}
		if attrs != "" {
			extra += "  " + attrs
		}
		fmt.Fprintf(w, "  %s%s  %-32s  %8s%s\n", indent, marker, s.Name, dur, extra)
		for _, ch := range children[s.SpanID] {
			walk(ch, depth+1)
		}
	}

	for _, r := range roots {
		walk(r, 0)
	}
}

func compactAttributes(raw string, maxKeys int) string {
	if raw == "" || raw == "{}" {
		return ""
	}
	var m map[string]any
	if err := json.Unmarshal([]byte(raw), &m); err != nil || len(m) == 0 {
		return ""
	}
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	if len(keys) > maxKeys {
		keys = keys[:maxKeys]
	}
	parts := make([]string, 0, len(keys))
	for _, k := range keys {
		val := fmt.Sprintf("%v", m[k])
		if len(val) > 40 {
			val = val[:37] + "..."
		}
		parts = append(parts, fmt.Sprintf("%s=%s", k, val))
	}
	return strings.Join(parts, " ")
}

func formatLogTag(rec store.LogRecord) string {
	if rec.EventName != "" {
		return "EVT"
	}
	switch rec.Source {
	case "stdout":
		return "OUT"
	case "stderr":
		return "ERR"
	}
	if rec.Severity != "" {
		return strings.ToUpper(rec.Severity)
	}
	return "LOG"
}

func summarizeProcessStats(events []store.ProcessEvent) (peakRSSKB int64, peakCPU float64, samples int) {
	for _, ev := range events {
		if ev.Kind != "process.stats" {
			continue
		}
		var payload struct {
			RSSKB  int64   `json:"rss_kb"`
			CPUPct float64 `json:"cpu_pct"`
		}
		if err := json.Unmarshal([]byte(ev.Data), &payload); err != nil {
			continue
		}
		samples++
		if payload.RSSKB > peakRSSKB {
			peakRSSKB = payload.RSSKB
		}
		if payload.CPUPct > peakCPU {
			peakCPU = payload.CPUPct
		}
	}
	return peakRSSKB, peakCPU, samples
}

func formatBytes(n int64) string {
	switch {
	case n >= 1024*1024:
		return fmt.Sprintf("%.1f MB", float64(n)/(1024*1024))
	case n >= 1024:
		return fmt.Sprintf("%.1f KB", float64(n)/1024)
	default:
		return fmt.Sprintf("%d B", n)
	}
}
