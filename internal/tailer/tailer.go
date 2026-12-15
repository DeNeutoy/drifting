package tailer

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/DeNeutoy/drifting/internal/store"
)

// Options configures a live terminal tailer over a sessions directory.
type Options struct {
	Dir           string
	SessionFilter string // optional: only tail runs in this session
	RunFilter     string // optional: only tail this run ID
	Only          string // "all" | "spans" | "logs"
	PollInterval  time.Duration
	Color         bool
	Out           io.Writer
}

type cursor struct {
	dbPath        string
	sessionID     string
	runID         string
	label         string
	lastSpanRowID int64
	lastLogID     int64
	announced     bool
	finished      bool
}

type streamEvent struct {
	tsNS int64
	line string
}

// Tailer polls trace.db files under Dir and streams new spans and logs to Out.
type Tailer struct {
	opts    Options
	cursors map[string]*cursor // dbPath -> cursor
}

// New creates a Tailer.
func New(opts Options) *Tailer {
	if opts.PollInterval <= 0 {
		opts.PollInterval = 500 * time.Millisecond
	}
	if opts.Only == "" {
		opts.Only = "all"
	}
	if opts.Out == nil {
		opts.Out = os.Stdout
	}
	return &Tailer{
		opts:    opts,
		cursors: make(map[string]*cursor),
	}
}

// Run polls continuously until ctx is cancelled.
func (t *Tailer) Run(ctx context.Context) error {
	t.PollOnce()

	ticker := time.NewTicker(t.opts.PollInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
			t.PollOnce()
		}
	}
}

// PollOnce scans the directory and emits any newly arrived spans and logs.
func (t *Tailer) PollOnce() {
	dbPaths := t.discoverDBs()
	var events []streamEvent
	var finishedBanners []string

	for _, dbPath := range dbPaths {
		runDir := filepath.Dir(dbPath)
		runID := filepath.Base(runDir)
		sessionID := filepath.Base(filepath.Dir(runDir))

		if t.opts.RunFilter != "" && runID != t.opts.RunFilter {
			continue
		}
		if t.opts.SessionFilter != "" && sessionID != t.opts.SessionFilter {
			continue
		}

		cur := t.cursors[dbPath]
		if cur == nil {
			cur = &cursor{dbPath: dbPath, sessionID: sessionID, runID: runID, label: sessionID}
			t.cursors[dbPath] = cur
		}

		db, err := store.OpenRead(dbPath)
		if err != nil {
			continue
		}

		if !cur.announced {
			meta, err := db.ReadRunInfo()
			if err != nil {
				if m, merr := store.ReadMeta(runDir); merr == nil {
					meta = *m
				}
			}
			if meta.SessionID != "" {
				cur.sessionID = meta.SessionID
				cur.label = meta.SessionID
			}
			if meta.Name != "" {
				cur.label = meta.Name
			}
			status := meta.Status
			if status == "" {
				status = "active"
			}
			if status == "finished" {
				cur.finished = true
			}
			fmt.Fprintf(t.opts.Out, "%s\n", t.formatBanner(cur.sessionID, cur.runID, meta.ParentRunID, status))
			cur.announced = true
		} else if !cur.finished {
			if _, err := os.Stat(filepath.Join(runDir, ".done")); err == nil {
				cur.finished = true
				finishedBanners = append(finishedBanners, t.formatBanner(cur.sessionID, cur.runID, "", "finished"))
			}
		}

		if t.opts.Only == "all" || t.opts.Only == "spans" {
			spans, err := db.QuerySpansAfter(cur.lastSpanRowID, 500)
			if err == nil {
				for _, s := range spans {
					if s.RowID > cur.lastSpanRowID {
						cur.lastSpanRowID = s.RowID
					}
					events = append(events, streamEvent{
						tsNS: s.EndTimeNS,
						line: t.formatSpan(cur.label, s),
					})
				}
			}
		}

		if t.opts.Only == "all" || t.opts.Only == "logs" || t.opts.Only == "events" {
			logs, err := db.QueryLogsAfter(cur.lastLogID, 500)
			if err == nil {
				for _, r := range logs {
					if r.ID > cur.lastLogID {
						cur.lastLogID = r.ID
					}
					if t.opts.Only == "events" && r.EventName == "" {
						continue
					}
					events = append(events, streamEvent{
						tsNS: r.TimestampNS,
						line: t.formatLog(cur.label, r),
					})
				}
			}
		}

		_ = db.Close()
	}

	sort.SliceStable(events, func(i, j int) bool {
		return events[i].tsNS < events[j].tsNS
	})
	for _, ev := range events {
		fmt.Fprintln(t.opts.Out, ev.line)
	}
	for _, b := range finishedBanners {
		fmt.Fprintln(t.opts.Out, b)
	}
}

func (t *Tailer) discoverDBs() []string {
	var paths []string
	if _, err := os.Stat(t.opts.Dir); os.IsNotExist(err) {
		return paths
	}
	_ = filepath.WalkDir(t.opts.Dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || d.Name() != "trace.db" {
			return nil
		}
		paths = append(paths, p)
		return nil
	})
	sort.Strings(paths)
	return paths
}

func (t *Tailer) formatBanner(sessionID, runID, parentRunID, status string) string {
	parentPart := ""
	if parentRunID != "" {
		parentPart = fmt.Sprintf(" (parent=%s)", parentRunID)
	}
	text := fmt.Sprintf("── %s / %s%s [%s] ──", sessionID, runID, parentPart, status)
	return t.colorize("36", text)
}

func (t *Tailer) formatSpan(label string, s store.Span) string {
	ts := formatTimeNS(s.EndTimeNS)
	if s.EndTimeNS == 0 {
		ts = formatTimeNS(s.StartTimeNS)
	}
	dur := formatDurationNS(s.DurationNS)
	tag := t.colorize("34;1", "SPAN")
	status := "OK"
	statusColor := "32"
	if s.StatusCode == 2 {
		status = "ERROR"
		statusColor = "31;1"
	} else if s.StatusCode == 0 {
		status = "UNSET"
		statusColor = "90"
	}

	attrs := formatBriefAttrs(s.Attributes, 4)
	extra := ""
	if attrs != "" {
		extra = "  " + t.colorize("90", attrs)
	}
	if s.StatusMessage != "" {
		extra += "  " + t.colorize("31", fmt.Sprintf("msg=%q", s.StatusMessage))
	}

	return fmt.Sprintf("%s %s %s %-7s %-24s %s%s",
		t.colorize("90", ts),
		t.colorize("35", "["+label+"]"),
		tag,
		dur,
		s.Name,
		t.colorize(statusColor, status),
		extra,
	)
}

func (t *Tailer) formatLog(label string, r store.LogRecord) string {
	ts := formatTimeNS(r.TimestampNS)

	spanRef := ""
	if r.SpanID != "" {
		short := r.SpanID
		if len(short) > 8 {
			short = short[:8]
		}
		spanRef = " " + t.colorize("90", "(span="+short+")")
	}

	if r.EventName != "" {
		tag := t.colorize("36;1", "EVT ")
		payload := r.Body
		if payload == "" {
			payload = formatBriefAttrs(r.Attributes, 4)
		}
		if payload != "" {
			return fmt.Sprintf("%s %s %s %s  %s%s",
				t.colorize("90", ts),
				t.colorize("35", "["+label+"]"),
				tag,
				t.colorize("36", r.EventName),
				payload,
				spanRef,
			)
		}
		return fmt.Sprintf("%s %s %s %s%s",
			t.colorize("90", ts),
			t.colorize("35", "["+label+"]"),
			tag,
			t.colorize("36", r.EventName),
			spanRef,
		)
	}

	tag := t.colorize("33;1", "LOG ")
	switch r.Source {
	case "stdout":
		tag = t.colorize("32;1", "OUT ")
	case "stderr":
		tag = t.colorize("31;1", "ERR ")
	}
	sev := strings.ToUpper(r.Severity)
	if sev == "" {
		sev = "INFO"
	}
	sevColor := "37"
	switch {
	case strings.Contains(sev, "ERR") || strings.Contains(sev, "FATAL"):
		sevColor = "31;1"
	case strings.Contains(sev, "WARN"):
		sevColor = "33"
	case strings.Contains(sev, "DEBUG"):
		sevColor = "90"
	}

	return fmt.Sprintf("%s %s %s %-5s %s%s",
		t.colorize("90", ts),
		t.colorize("35", "["+label+"]"),
		tag,
		t.colorize(sevColor, sev),
		r.Body,
		spanRef,
	)
}

func (t *Tailer) colorize(code, s string) string {
	if !t.opts.Color {
		return s
	}
	return "\x1b[" + code + "m" + s + "\x1b[0m"
}

func formatTimeNS(ns int64) string {
	if ns <= 0 {
		return "00:00:00.000"
	}
	return time.Unix(0, ns).Format("15:04:05.000")
}

func formatDurationNS(ns int64) string {
	d := time.Duration(ns)
	switch {
	case d < time.Millisecond:
		return fmt.Sprintf("%dµs", d.Microseconds())
	case d < time.Second:
		return fmt.Sprintf("%dms", d.Milliseconds())
	default:
		return fmt.Sprintf("%.2fs", d.Seconds())
	}
}

func formatBriefAttrs(raw string, maxKeys int) string {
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
