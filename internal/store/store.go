package store

import (
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	_ "modernc.org/sqlite"
)

const Schema = `
CREATE TABLE IF NOT EXISTS session_info (
	key   TEXT PRIMARY KEY,
	value TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS spans (
	trace_id            TEXT NOT NULL,
	span_id             TEXT NOT NULL PRIMARY KEY,
	parent_span_id      TEXT NOT NULL DEFAULT '',
	name                TEXT NOT NULL,
	kind                INTEGER NOT NULL DEFAULT 0,
	start_time_ns       INTEGER NOT NULL,
	end_time_ns         INTEGER NOT NULL,
	duration_ns         INTEGER NOT NULL,
	status_code         INTEGER NOT NULL DEFAULT 0,
	status_message      TEXT NOT NULL DEFAULT '',
	service_name        TEXT NOT NULL DEFAULT '',
	scope_name          TEXT NOT NULL DEFAULT '',
	attributes          TEXT NOT NULL DEFAULT '{}',
	resource_attributes TEXT NOT NULL DEFAULT '{}',
	events              TEXT NOT NULL DEFAULT '[]',
	links               TEXT NOT NULL DEFAULT '[]'
);
CREATE INDEX IF NOT EXISTS idx_spans_start  ON spans(start_time_ns);
CREATE INDEX IF NOT EXISTS idx_spans_trace  ON spans(trace_id);
CREATE INDEX IF NOT EXISTS idx_spans_parent ON spans(parent_span_id);

CREATE TABLE IF NOT EXISTS logs (
	id           INTEGER PRIMARY KEY AUTOINCREMENT,
	timestamp_ns INTEGER NOT NULL,
	source       TEXT NOT NULL DEFAULT 'otlp',
	event_name   TEXT NOT NULL DEFAULT '',
	severity     TEXT NOT NULL DEFAULT '',
	body         TEXT NOT NULL,
	trace_id     TEXT NOT NULL DEFAULT '',
	span_id      TEXT NOT NULL DEFAULT '',
	attributes   TEXT NOT NULL DEFAULT '{}'
);
CREATE INDEX IF NOT EXISTS idx_logs_ts         ON logs(timestamp_ns);
CREATE INDEX IF NOT EXISTS idx_logs_span       ON logs(trace_id, span_id);
CREATE INDEX IF NOT EXISTS idx_logs_event_name ON logs(event_name);

CREATE TABLE IF NOT EXISTS process_events (
	id           INTEGER PRIMARY KEY AUTOINCREMENT,
	timestamp_ns INTEGER NOT NULL,
	kind         TEXT NOT NULL,
	data         TEXT NOT NULL DEFAULT '{}'
);
CREATE INDEX IF NOT EXISTS idx_proc_events_ts ON process_events(timestamp_ns);

CREATE TABLE IF NOT EXISTS artifacts (
	id           INTEGER PRIMARY KEY AUTOINCREMENT,
	timestamp_ns INTEGER NOT NULL,
	span_id      TEXT NOT NULL DEFAULT '',
	key          TEXT NOT NULL,
	media_type   TEXT NOT NULL,
	data         BLOB NOT NULL,
	metadata     TEXT NOT NULL DEFAULT '{}'
);
CREATE INDEX IF NOT EXISTS idx_artifacts_key ON artifacts(key);
`

// RunMeta holds metadata for a single execution run within a logical session.
// Layout: <sessions_dir>/<session_id>/<run_id>/trace.db
type RunMeta struct {
	SessionID     string   `json:"session_id"`
	RunID         string   `json:"run_id"`
	ParentRunID   string   `json:"parent_run_id,omitempty"`
	Relation      string   `json:"relation,omitempty"` // "" | "continuation" | "subagent"
	Depth         int      `json:"depth,omitempty"`    // 0 for root runs, 1+ for nested sub-agents
	ParentTraceID string   `json:"parent_trace_id,omitempty"`
	ParentSpanID  string   `json:"parent_span_id,omitempty"`
	Name          string   `json:"name,omitempty"`
	ServiceName   string   `json:"service_name,omitempty"`
	Status        string   `json:"status"` // "active" | "finished" | "failed"
	S3Bucket      string   `json:"s3_bucket,omitempty"`
	S3Prefix      string   `json:"s3_prefix,omitempty"`
	S3Endpoint    string   `json:"s3_endpoint,omitempty"`
	Command       []string `json:"command,omitempty"`
	Cwd           string   `json:"cwd,omitempty"`
	Hostname      string   `json:"hostname,omitempty"`
	OS            string   `json:"os,omitempty"`
	Arch          string   `json:"arch,omitempty"`
	ExitCode      *int     `json:"exit_code,omitempty"`
	GitBranch     string   `json:"git_branch,omitempty"`
	GitSHA        string   `json:"git_sha,omitempty"`
	GitDirty      bool     `json:"git_dirty,omitempty"`
	StartTimeNS   int64    `json:"start_time_ns"`
	EndTimeNS     int64    `json:"end_time_ns,omitempty"`
}

// RemoteURL returns the finalized S3 object URI for trace.db, or empty if local-only.
func (m RunMeta) RemoteURL() string {
	if m.S3Bucket == "" {
		return ""
	}
	prefix := strings.Trim(m.S3Prefix, "/")
	if prefix == "" {
		return fmt.Sprintf("s3://%s/trace.db", m.S3Bucket)
	}
	return fmt.Sprintf("s3://%s/%s/trace.db", m.S3Bucket, prefix)
}

// LiveRemoteURL returns the live Litestream WAL replica URI, or empty if local-only.
func (m RunMeta) LiveRemoteURL() string {
	if m.S3Bucket == "" {
		return ""
	}
	prefix := strings.Trim(m.S3Prefix, "/")
	if prefix == "" {
		return fmt.Sprintf("s3://%s/live/trace.db", m.S3Bucket)
	}
	return fmt.Sprintf("s3://%s/%s/live/trace.db", m.S3Bucket, prefix)
}

// ProcessEvent records process lifecycle and resource samples (CPU/RSS).
type ProcessEvent struct {
	ID          int64  `json:"id"`
	TimestampNS int64  `json:"timestamp_ns"`
	Kind        string `json:"kind"` // "process.start" | "process.stats" | "process.exit"
	Data        string `json:"data"` // JSON object
}

// Artifact records a binary or text payload attached to a run (e.g. git diffs).
type Artifact struct {
	ID          int64  `json:"id"`
	TimestampNS int64  `json:"timestamp_ns"`
	SpanID      string `json:"span_id,omitempty"`
	Key         string `json:"key"`
	MediaType   string `json:"media_type"`
	Data        []byte `json:"data,omitempty"`
	Metadata    string `json:"metadata"`
}

// Span represents a single OpenTelemetry span stored in SQLite.
type Span struct {
	RowID              int64  `json:"rowid,omitempty"`
	TraceID            string `json:"trace_id"`
	SpanID             string `json:"span_id"`
	ParentSpanID       string `json:"parent_span_id,omitempty"`
	Name               string `json:"name"`
	Kind               int32  `json:"kind"`
	StartTimeNS        int64  `json:"start_time_ns"`
	EndTimeNS          int64  `json:"end_time_ns"`
	DurationNS         int64  `json:"duration_ns"`
	StatusCode         int32  `json:"status_code"` // 0=UNSET, 1=OK, 2=ERROR
	StatusMessage      string `json:"status_message,omitempty"`
	ServiceName        string `json:"service_name,omitempty"`
	ScopeName          string `json:"scope_name,omitempty"`
	Attributes         string `json:"attributes"`          // JSON object
	ResourceAttributes string `json:"resource_attributes"` // JSON object
	Events             string `json:"events"`              // JSON array
	Links              string `json:"links"`               // JSON array
}

// SpanEvent represents an OTLP span event encoded inside Span.Events JSON.
type SpanEvent struct {
	TimeNS     int64          `json:"time_ns"`
	Name       string         `json:"name"`
	Attributes map[string]any `json:"attributes,omitempty"`
}

// LogRecord represents a single log entry or OpenTelemetry log-based event stored in SQLite.
type LogRecord struct {
	ID          int64  `json:"id"`
	TimestampNS int64  `json:"timestamp_ns"`
	Source      string `json:"source"`
	EventName   string `json:"event_name,omitempty"`
	Severity    string `json:"severity,omitempty"`
	Body        string `json:"body"`
	TraceID     string `json:"trace_id,omitempty"`
	SpanID      string `json:"span_id,omitempty"`
	Attributes  string `json:"attributes"` // JSON object
}

// RunSummary aggregates run metadata and row counts for listing.
type RunSummary struct {
	Meta       RunMeta `json:"meta"`
	DBPath     string  `json:"db_path"`
	SizeBytes  int64   `json:"size_bytes"`
	SpanCount  int     `json:"span_count"`
	LogCount   int     `json:"log_count"`
	ErrorCount int     `json:"error_count"`
}

// DB wraps a SQLite trace database with serialized writes.
type DB struct {
	path     string
	mu       sync.Mutex
	sql      *sql.DB
	lockFile *os.File
}

// NewRunID returns a chronologically sortable, unique run ID like 20261214-003001-a1b2c3d4.
func NewRunID() string {
	var b [4]byte
	_, _ = rand.Read(b[:])
	return fmt.Sprintf("%s-%s", time.Now().UTC().Format("20060102-150405"), hex.EncodeToString(b[:]))
}

// SanitizeID normalizes a session_id or run_id into a safe single path segment.
func SanitizeID(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "default"
	}
	var b strings.Builder
	b.Grow(len(raw))
	for _, r := range raw {
		switch {
		case (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' || r == '.':
			b.WriteRune(r)
		default:
			b.WriteByte('-')
		}
	}
	out := strings.Trim(b.String(), ".-")
	if out == "" {
		return "default"
	}
	return out
}

// DefaultBaseDir returns ~/.drifting (or DRIFTING_DIR if set).
func DefaultBaseDir() string {
	if d := os.Getenv("DRIFTING_DIR"); d != "" {
		return d
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return ".drifting"
	}
	return filepath.Join(home, ".drifting")
}

// DefaultSessionsDir returns ~/.drifting/sessions (or DRIFTING_SESSIONS_DIR if set).
func DefaultSessionsDir() string {
	if d := os.Getenv("DRIFTING_SESSIONS_DIR"); d != "" {
		return d
	}
	return filepath.Join(DefaultBaseDir(), "sessions")
}

// Open creates or opens a trace SQLite database in WAL mode and ensures the schema exists.
// It acquires an exclusive non-blocking flock on <runDir>/.lock to prevent concurrent writers.
func Open(dbPath string) (*DB, error) {
	if err := os.MkdirAll(filepath.Dir(dbPath), 0755); err != nil {
		return nil, fmt.Errorf("mkdir db dir: %w", err)
	}
	lockFile, err := acquireRunLock(filepath.Join(filepath.Dir(dbPath), ".lock"))
	if err != nil {
		return nil, err
	}
	dsn := fmt.Sprintf("file:%s?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)&_pragma=synchronous(NORMAL)", dbPath)
	sqlDB, err := sql.Open("sqlite", dsn)
	if err != nil {
		releaseRunLock(lockFile)
		return nil, fmt.Errorf("open sqlite: %w", err)
	}
	sqlDB.SetMaxOpenConns(1)

	if _, err := sqlDB.Exec(Schema); err != nil {
		sqlDB.Close()
		releaseRunLock(lockFile)
		return nil, fmt.Errorf("init schema: %w", err)
	}
	return &DB{path: dbPath, sql: sqlDB, lockFile: lockFile}, nil
}

// OpenRead opens an existing trace SQLite database for reading without modifying the schema.
func OpenRead(dbPath string) (*DB, error) {
	dsn := fmt.Sprintf("file:%s?_pragma=busy_timeout(5000)", dbPath)
	sqlDB, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("open sqlite read: %w", err)
	}
	sqlDB.SetMaxOpenConns(1)
	return &DB{path: dbPath, sql: sqlDB}, nil
}

// Path returns the filesystem path of the database.
func (d *DB) Path() string {
	return d.path
}

// Close closes the underlying database handle.
func (d *DB) Close() error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.sql == nil {
		releaseRunLock(d.lockFile)
		d.lockFile = nil
		return nil
	}
	err := d.sql.Close()
	d.sql = nil
	releaseRunLock(d.lockFile)
	d.lockFile = nil
	return err
}

// Checkpoint flushes the WAL into the main database file so it can be uploaded as a standalone file.
func (d *DB) Checkpoint() error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.sql == nil {
		return nil
	}
	_, err := d.sql.Exec("PRAGMA wal_checkpoint(TRUNCATE)")
	return err
}

// CheckpointFile opens a SQLite database path and checkpoints its WAL into the main file.
func CheckpointFile(dbPath string) error {
	dsn := fmt.Sprintf("file:%s?_pragma=busy_timeout(5000)", dbPath)
	sqlDB, err := sql.Open("sqlite", dsn)
	if err != nil {
		return err
	}
	defer sqlDB.Close()
	_, err = sqlDB.Exec("PRAGMA wal_checkpoint(TRUNCATE)")
	return err
}

// SetRunInfo writes run metadata into the session_info table.
func (d *DB) SetRunInfo(meta RunMeta) error {
	d.mu.Lock()
	defer d.mu.Unlock()

	kv := map[string]string{
		"session_id":      meta.SessionID,
		"run_id":          meta.RunID,
		"parent_run_id":   meta.ParentRunID,
		"relation":        meta.Relation,
		"parent_trace_id": meta.ParentTraceID,
		"parent_span_id":  meta.ParentSpanID,
		"name":            meta.Name,
		"service_name":    meta.ServiceName,
		"status":          meta.Status,
		"s3_bucket":       meta.S3Bucket,
		"s3_prefix":       meta.S3Prefix,
		"s3_endpoint":     meta.S3Endpoint,
		"cwd":             meta.Cwd,
		"hostname":        meta.Hostname,
		"os":              meta.OS,
		"arch":            meta.Arch,
		"git_branch":      meta.GitBranch,
		"git_sha":         meta.GitSHA,
		"start_time_ns":   strconv.FormatInt(meta.StartTimeNS, 10),
	}
	if meta.Depth > 0 {
		kv["depth"] = strconv.Itoa(meta.Depth)
	}
	if len(meta.Command) > 0 {
		if b, err := json.Marshal(meta.Command); err == nil {
			kv["command"] = string(b)
		}
	}
	if meta.ExitCode != nil {
		kv["exit_code"] = strconv.Itoa(*meta.ExitCode)
	}
	if meta.GitDirty {
		kv["git_dirty"] = "true"
	}
	if meta.EndTimeNS > 0 {
		kv["end_time_ns"] = strconv.FormatInt(meta.EndTimeNS, 10)
	}

	tx, err := d.sql.Begin()
	if err != nil {
		return err
	}
	stmt, err := tx.Prepare("INSERT OR REPLACE INTO session_info (key, value) VALUES (?, ?)")
	if err != nil {
		tx.Rollback()
		return err
	}
	defer stmt.Close()

	for k, v := range kv {
		if v == "" && k != "status" && k != "session_id" && k != "run_id" {
			continue
		}
		if _, err := stmt.Exec(k, v); err != nil {
			tx.Rollback()
			return err
		}
	}
	return tx.Commit()
}

// InsertProcessEvent inserts a process lifecycle or resource sample event.
func (d *DB) InsertProcessEvent(ev ProcessEvent) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	_, err := d.sql.Exec(
		"INSERT INTO process_events (timestamp_ns, kind, data) VALUES (?, ?, ?)",
		ev.TimestampNS, ev.Kind, defaultJSON(ev.Data, "{}"),
	)
	return err
}

// InsertArtifact stores a binary or text artifact in the run database.
func (d *DB) InsertArtifact(a Artifact) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	_, err := d.sql.Exec(
		"INSERT INTO artifacts (timestamp_ns, span_id, key, media_type, data, metadata) VALUES (?, ?, ?, ?, ?, ?)",
		a.TimestampNS, a.SpanID, a.Key, a.MediaType, a.Data, defaultJSON(a.Metadata, "{}"),
	)
	return err
}

// UpdateStatus updates status and end_time_ns in session_info.
func (d *DB) UpdateStatus(status string, endTimeNS int64) error {
	d.mu.Lock()
	defer d.mu.Unlock()

	tx, err := d.sql.Begin()
	if err != nil {
		return err
	}
	if _, err := tx.Exec("INSERT OR REPLACE INTO session_info (key, value) VALUES ('status', ?)", status); err != nil {
		tx.Rollback()
		return err
	}
	if endTimeNS > 0 {
		if _, err := tx.Exec("INSERT OR REPLACE INTO session_info (key, value) VALUES ('end_time_ns', ?)", strconv.FormatInt(endTimeNS, 10)); err != nil {
			tx.Rollback()
			return err
		}
	}
	return tx.Commit()
}

// InsertSpans inserts a batch of spans inside a single transaction.
func (d *DB) InsertSpans(spans []Span) error {
	if len(spans) == 0 {
		return nil
	}
	d.mu.Lock()
	defer d.mu.Unlock()

	tx, err := d.sql.Begin()
	if err != nil {
		return err
	}
	stmt, err := tx.Prepare(`
		INSERT OR REPLACE INTO spans (
			trace_id, span_id, parent_span_id, name, kind,
			start_time_ns, end_time_ns, duration_ns,
			status_code, status_message, service_name, scope_name,
			attributes, resource_attributes, events, links
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	`)
	if err != nil {
		tx.Rollback()
		return err
	}
	defer stmt.Close()

	for _, s := range spans {
		attrs := defaultJSON(s.Attributes, "{}")
		resAttrs := defaultJSON(s.ResourceAttributes, "{}")
		events := defaultJSON(s.Events, "[]")
		links := defaultJSON(s.Links, "[]")
		dur := s.DurationNS
		if dur == 0 && s.EndTimeNS >= s.StartTimeNS {
			dur = s.EndTimeNS - s.StartTimeNS
		}
		if _, err := stmt.Exec(
			s.TraceID, s.SpanID, s.ParentSpanID, s.Name, s.Kind,
			s.StartTimeNS, s.EndTimeNS, dur,
			s.StatusCode, s.StatusMessage, s.ServiceName, s.ScopeName,
			attrs, resAttrs, events, links,
		); err != nil {
			tx.Rollback()
			return err
		}
	}
	return tx.Commit()
}

// InsertLogs inserts a batch of log records inside a single transaction.
func (d *DB) InsertLogs(records []LogRecord) error {
	if len(records) == 0 {
		return nil
	}
	d.mu.Lock()
	defer d.mu.Unlock()

	tx, err := d.sql.Begin()
	if err != nil {
		return err
	}
	stmt, err := tx.Prepare(`
		INSERT INTO logs (timestamp_ns, source, event_name, severity, body, trace_id, span_id, attributes)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?)
	`)
	if err != nil {
		tx.Rollback()
		return err
	}
	defer stmt.Close()

	for _, r := range records {
		src := r.Source
		if src == "" {
			src = "otlp"
		}
		attrs := defaultJSON(r.Attributes, "{}")
		if _, err := stmt.Exec(r.TimestampNS, src, r.EventName, r.Severity, r.Body, r.TraceID, r.SpanID, attrs); err != nil {
			tx.Rollback()
			return err
		}
	}
	return tx.Commit()
}

// QuerySpansAfter returns spans with rowid > afterRowID ordered by rowid ascending.
func (d *DB) QuerySpansAfter(afterRowID int64, limit int) ([]Span, error) {
	d.mu.Lock()
	defer d.mu.Unlock()

	query := `
		SELECT rowid, trace_id, span_id, parent_span_id, name, kind,
		       start_time_ns, end_time_ns, duration_ns,
		       status_code, status_message, service_name, scope_name,
		       attributes, resource_attributes, events, links
		FROM spans
		WHERE rowid > ?
		ORDER BY rowid ASC`
	var rows *sql.Rows
	var err error
	if limit > 0 {
		rows, err = d.sql.Query(query+" LIMIT ?", afterRowID, limit)
	} else {
		rows, err = d.sql.Query(query, afterRowID)
	}
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []Span
	for rows.Next() {
		var s Span
		if err := rows.Scan(
			&s.RowID, &s.TraceID, &s.SpanID, &s.ParentSpanID, &s.Name, &s.Kind,
			&s.StartTimeNS, &s.EndTimeNS, &s.DurationNS,
			&s.StatusCode, &s.StatusMessage, &s.ServiceName, &s.ScopeName,
			&s.Attributes, &s.ResourceAttributes, &s.Events, &s.Links,
		); err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

// QueryAllSpans returns all spans ordered by start_time_ns ascending.
func (d *DB) QueryAllSpans() ([]Span, error) {
	d.mu.Lock()
	defer d.mu.Unlock()

	rows, err := d.sql.Query(`
		SELECT rowid, trace_id, span_id, parent_span_id, name, kind,
		       start_time_ns, end_time_ns, duration_ns,
		       status_code, status_message, service_name, scope_name,
		       attributes, resource_attributes, events, links
		FROM spans
		ORDER BY start_time_ns ASC, rowid ASC
	`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []Span
	for rows.Next() {
		var s Span
		if err := rows.Scan(
			&s.RowID, &s.TraceID, &s.SpanID, &s.ParentSpanID, &s.Name, &s.Kind,
			&s.StartTimeNS, &s.EndTimeNS, &s.DurationNS,
			&s.StatusCode, &s.StatusMessage, &s.ServiceName, &s.ScopeName,
			&s.Attributes, &s.ResourceAttributes, &s.Events, &s.Links,
		); err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

// QueryLogsAfter returns log records with id > afterID ordered by id ascending.
func (d *DB) QueryLogsAfter(afterID int64, limit int) ([]LogRecord, error) {
	d.mu.Lock()
	defer d.mu.Unlock()

	query := `
		SELECT id, timestamp_ns, source, event_name, severity, body, trace_id, span_id, attributes
		FROM logs
		WHERE id > ?
		ORDER BY id ASC`
	var rows *sql.Rows
	var err error
	if limit > 0 {
		rows, err = d.sql.Query(query+" LIMIT ?", afterID, limit)
	} else {
		rows, err = d.sql.Query(query, afterID)
	}
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []LogRecord
	for rows.Next() {
		var r LogRecord
		if err := rows.Scan(
			&r.ID, &r.TimestampNS, &r.Source, &r.EventName, &r.Severity, &r.Body, &r.TraceID, &r.SpanID, &r.Attributes,
		); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// QueryProcessEvents returns all process lifecycle/resource events ordered by timestamp ascending.
func (d *DB) QueryProcessEvents() ([]ProcessEvent, error) {
	d.mu.Lock()
	defer d.mu.Unlock()

	rows, err := d.sql.Query(`
		SELECT id, timestamp_ns, kind, data
		FROM process_events
		ORDER BY timestamp_ns ASC, id ASC
	`)
	if err != nil {
		if strings.Contains(err.Error(), "no such table") {
			return nil, nil
		}
		return nil, err
	}
	defer rows.Close()

	var out []ProcessEvent
	for rows.Next() {
		var ev ProcessEvent
		if err := rows.Scan(&ev.ID, &ev.TimestampNS, &ev.Kind, &ev.Data); err != nil {
			return nil, err
		}
		out = append(out, ev)
	}
	return out, rows.Err()
}

// ArtifactInfo summarizes an artifact without loading its full binary payload.
type ArtifactInfo struct {
	ID          int64  `json:"id"`
	TimestampNS int64  `json:"timestamp_ns"`
	SpanID      string `json:"span_id,omitempty"`
	Key         string `json:"key"`
	MediaType   string `json:"media_type"`
	SizeBytes   int64  `json:"size_bytes"`
	Metadata    string `json:"metadata"`
}

// QueryArtifacts returns metadata and sizes for all artifacts ordered by timestamp ascending.
func (d *DB) QueryArtifacts() ([]ArtifactInfo, error) {
	d.mu.Lock()
	defer d.mu.Unlock()

	rows, err := d.sql.Query(`
		SELECT id, timestamp_ns, span_id, key, media_type, LENGTH(data), metadata
		FROM artifacts
		ORDER BY timestamp_ns ASC, id ASC
	`)
	if err != nil {
		if strings.Contains(err.Error(), "no such table") {
			return nil, nil
		}
		return nil, err
	}
	defer rows.Close()

	var out []ArtifactInfo
	for rows.Next() {
		var a ArtifactInfo
		if err := rows.Scan(&a.ID, &a.TimestampNS, &a.SpanID, &a.Key, &a.MediaType, &a.SizeBytes, &a.Metadata); err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

// ReadArtifact fetches the latest artifact matching key.
func (d *DB) ReadArtifact(key string) (*Artifact, error) {
	d.mu.Lock()
	defer d.mu.Unlock()

	var a Artifact
	err := d.sql.QueryRow(`
		SELECT id, timestamp_ns, span_id, key, media_type, data, metadata
		FROM artifacts
		WHERE key = ?
		ORDER BY id DESC
		LIMIT 1
	`, key).Scan(&a.ID, &a.TimestampNS, &a.SpanID, &a.Key, &a.MediaType, &a.Data, &a.Metadata)
	if err != nil {
		return nil, err
	}
	return &a, nil
}

// ReadRunInfo loads RunMeta from the session_info table.
func (d *DB) ReadRunInfo() (RunMeta, error) {
	d.mu.Lock()
	defer d.mu.Unlock()

	rows, err := d.sql.Query("SELECT key, value FROM session_info")
	if err != nil {
		return RunMeta{}, err
	}
	defer rows.Close()

	info := make(map[string]string)
	for rows.Next() {
		var k, v string
		if err := rows.Scan(&k, &v); err != nil {
			return RunMeta{}, err
		}
		info[k] = v
	}

	meta := RunMeta{
		SessionID:     info["session_id"],
		RunID:         info["run_id"],
		ParentRunID:   info["parent_run_id"],
		Relation:      info["relation"],
		ParentTraceID: info["parent_trace_id"],
		ParentSpanID:  info["parent_span_id"],
		Name:          info["name"],
		ServiceName:   info["service_name"],
		Status:        info["status"],
		S3Bucket:      info["s3_bucket"],
		S3Prefix:      info["s3_prefix"],
		S3Endpoint:    info["s3_endpoint"],
		Cwd:           info["cwd"],
		Hostname:      info["hostname"],
		OS:            info["os"],
		Arch:          info["arch"],
		GitBranch:     info["git_branch"],
		GitSHA:        info["git_sha"],
		GitDirty:      info["git_dirty"] == "true",
	}
	if depthStr := info["depth"]; depthStr != "" {
		if v, err := strconv.Atoi(depthStr); err == nil {
			meta.Depth = v
		}
	}
	if cmdJSON := info["command"]; cmdJSON != "" {
		_ = json.Unmarshal([]byte(cmdJSON), &meta.Command)
	}
	if codeStr, ok := info["exit_code"]; ok && codeStr != "" {
		if v, err := strconv.Atoi(codeStr); err == nil {
			meta.ExitCode = &v
		}
	}
	if v, err := strconv.ParseInt(info["start_time_ns"], 10, 64); err == nil {
		meta.StartTimeNS = v
	}
	if v, err := strconv.ParseInt(info["end_time_ns"], 10, 64); err == nil {
		meta.EndTimeNS = v
	}
	return meta, rows.Err()
}

// ReadSummary opens a trace.db file and returns its metadata and row counts.
func ReadSummary(dbPath string) (*RunSummary, error) {
	db, err := OpenRead(dbPath)
	if err != nil {
		return nil, err
	}
	defer db.Close()

	runDir := filepath.Dir(dbPath)
	meta, err := db.ReadRunInfo()
	if err != nil {
		if m, merr := ReadMeta(runDir); merr == nil {
			meta = *m
		}
	}
	if meta.RunID == "" {
		meta.RunID = filepath.Base(runDir)
	}
	if meta.SessionID == "" {
		meta.SessionID = filepath.Base(filepath.Dir(runDir))
	}

	var sizeBytes int64
	if fi, serr := os.Stat(dbPath); serr == nil {
		sizeBytes = fi.Size()
	}

	summary := &RunSummary{
		Meta:      meta,
		DBPath:    dbPath,
		SizeBytes: sizeBytes,
	}

	_ = db.sql.QueryRow("SELECT COUNT(*) FROM spans").Scan(&summary.SpanCount)
	_ = db.sql.QueryRow("SELECT COUNT(*) FROM spans WHERE status_code = 2").Scan(&summary.ErrorCount)
	_ = db.sql.QueryRow("SELECT COUNT(*) FROM logs").Scan(&summary.LogCount)

	if summary.Meta.StartTimeNS == 0 {
		var minNS sql.NullInt64
		_ = db.sql.QueryRow("SELECT MIN(start_time_ns) FROM spans").Scan(&minNS)
		if minNS.Valid {
			summary.Meta.StartTimeNS = minNS.Int64
		}
	}
	if summary.Meta.EndTimeNS == 0 && summary.Meta.Status == "finished" {
		var maxNS sql.NullInt64
		_ = db.sql.QueryRow("SELECT MAX(end_time_ns) FROM spans").Scan(&maxNS)
		if maxNS.Valid {
			summary.Meta.EndTimeNS = maxNS.Int64
		}
	}
	if summary.Meta.Status == "" {
		if _, err := os.Stat(filepath.Join(runDir, ".done")); err == nil {
			summary.Meta.Status = "finished"
		} else {
			summary.Meta.Status = "active"
		}
	}

	return summary, nil
}

// DiscoverRuns walks rootDir for trace.db files and returns summaries sorted newest-first.
func DiscoverRuns(rootDir string) ([]RunSummary, error) {
	var results []RunSummary
	if _, err := os.Stat(rootDir); os.IsNotExist(err) {
		return results, nil
	}

	err := filepath.WalkDir(rootDir, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || d.Name() != "trace.db" {
			return nil
		}
		summary, serr := ReadSummary(path)
		if serr != nil {
			return nil
		}
		results = append(results, *summary)
		return nil
	})

	sort.Slice(results, func(i, j int) bool {
		if results[i].Meta.StartTimeNS != results[j].Meta.StartTimeNS {
			return results[i].Meta.StartTimeNS > results[j].Meta.StartTimeNS
		}
		return results[i].Meta.RunID > results[j].Meta.RunID
	})

	return results, err
}

// LatestRunInSession returns the most recent non-subagent run_id found on disk under
// <rootDir>/<sessionID>/. Sub-agent runs (relation == "subagent") are skipped so that
// top-level continuations link to the previous root run rather than a spawned worker.
func LatestRunInSession(rootDir, sessionID string) string {
	sessionDir := filepath.Join(rootDir, sessionID)
	entries, err := os.ReadDir(sessionDir)
	if err != nil {
		return ""
	}
	var runIDs []string
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		if _, err := os.Stat(filepath.Join(sessionDir, e.Name(), "trace.db")); err == nil {
			runIDs = append(runIDs, e.Name())
		}
	}
	if len(runIDs) == 0 {
		return ""
	}
	sort.Strings(runIDs)
	for i := len(runIDs) - 1; i >= 0; i-- {
		runDir := filepath.Join(sessionDir, runIDs[i])
		if isSubagentRun(runDir) {
			continue
		}
		return runIDs[i]
	}
	return ""
}

func isSubagentRun(runDir string) bool {
	if meta, err := ReadMeta(runDir); err == nil {
		return meta.Relation == "subagent"
	}
	db, err := OpenRead(filepath.Join(runDir, "trace.db"))
	if err != nil {
		return false
	}
	defer db.Close()
	meta, err := db.ReadRunInfo()
	if err != nil {
		return false
	}
	return meta.Relation == "subagent"
}

// ChildRuns returns direct child sub-agent runs under <sessionDir> whose ParentRunID matches parentRunID,
// sorted chronologically by StartTimeNS / RunID.
func ChildRuns(sessionDir, parentRunID string) []RunSummary {
	if parentRunID == "" {
		return nil
	}
	entries, err := os.ReadDir(sessionDir)
	if err != nil {
		return nil
	}
	var children []RunSummary
	for _, e := range entries {
		if !e.IsDir() || e.Name() == parentRunID {
			continue
		}
		dbPath := filepath.Join(sessionDir, e.Name(), "trace.db")
		if _, err := os.Stat(dbPath); err != nil {
			continue
		}
		summary, err := ReadSummary(dbPath)
		if err != nil {
			continue
		}
		if summary.Meta.ParentRunID == parentRunID && summary.Meta.Relation == "subagent" {
			children = append(children, *summary)
		}
	}
	sort.Slice(children, func(i, j int) bool {
		if children[i].Meta.StartTimeNS != children[j].Meta.StartTimeNS {
			return children[i].Meta.StartTimeNS < children[j].Meta.StartTimeNS
		}
		return children[i].Meta.RunID < children[j].Meta.RunID
	})
	return children
}

// FindRunDB locates trace.db for a run ID, <session>/<run>, or direct path under rootDir.
func FindRunDB(rootDir, idOrPath string) (string, error) {
	if fi, err := os.Stat(idOrPath); err == nil {
		if fi.IsDir() {
			p := filepath.Join(idOrPath, "trace.db")
			if _, err := os.Stat(p); err == nil {
				return p, nil
			}
		} else {
			return idOrPath, nil
		}
	}

	// Direct <session>/<run> match under rootDir
	candidate := filepath.Join(rootDir, idOrPath, "trace.db")
	if _, err := os.Stat(candidate); err == nil {
		return candidate, nil
	}

	var found string
	_ = filepath.WalkDir(rootDir, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || d.Name() != "trace.db" {
			return nil
		}
		if filepath.Base(filepath.Dir(path)) == idOrPath {
			found = path
			return filepath.SkipAll
		}
		return nil
	})
	if found == "" {
		return "", fmt.Errorf("run %q not found in %s", idOrPath, rootDir)
	}
	return found, nil
}

// WriteMeta writes meta.json atomically into runDir.
func WriteMeta(runDir string, meta RunMeta) error {
	if err := os.MkdirAll(runDir, 0755); err != nil {
		return err
	}
	data, err := json.MarshalIndent(meta, "", "  ")
	if err != nil {
		return err
	}
	tmp := filepath.Join(runDir, "meta.json.tmp")
	dst := filepath.Join(runDir, "meta.json")
	if err := os.WriteFile(tmp, data, 0644); err != nil {
		return err
	}
	return os.Rename(tmp, dst)
}

// ReadMeta reads meta.json from runDir.
func ReadMeta(runDir string) (*RunMeta, error) {
	data, err := os.ReadFile(filepath.Join(runDir, "meta.json"))
	if err != nil {
		return nil, err
	}
	var meta RunMeta
	if err := json.Unmarshal(data, &meta); err != nil {
		return nil, err
	}
	return &meta, nil
}

func defaultJSON(val, fallback string) string {
	if val == "" {
		return fallback
	}
	return val
}
