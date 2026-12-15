package otlp

import (
	"compress/gzip"
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"path"
	"path/filepath"
	"strings"
	"sync"
	"time"

	collectorlogspb "go.opentelemetry.io/proto/otlp/collector/logs/v1"
	collectortracepb "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	commonpb "go.opentelemetry.io/proto/otlp/common/v1"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"

	"github.com/DeNeutoy/drifting/internal/replicator"
	"github.com/DeNeutoy/drifting/internal/store"
)

type activeRun struct {
	sessionID string
	runID     string
	meta      store.RunMeta
	db        *store.DB
	lastWrite time.Time
}

// Receiver implements an OTLP/HTTP endpoint (/v1/traces, /v1/logs) using a session/run model:
//   - session_id groups a logical conversation or task (folder/S3 prefix)
//   - run_id is a single continuous execution window (one immutable trace.db once finished)
//   - after SessionTimeout of inactivity on a session, the run finalizes and subsequent traffic
//     starts a new run_id linked via parent_run_id.
type Receiver struct {
	sessionsDir    string
	defaultPrefix  string
	replicator     *replicator.Manager
	sessionTimeout time.Duration
	nowFunc        func() time.Time

	mu        sync.Mutex
	byRun     map[string]*activeRun // runID -> activeRun
	bySession map[string]*activeRun // sessionID -> current activeRun
}

// Options configures a Receiver.
type Options struct {
	SessionsDir    string
	DefaultPrefix  string
	Replicator     *replicator.Manager
	SessionTimeout time.Duration
	NowFunc        func() time.Time // optional clock override for tests
}

// NewReceiver creates an OTLP/HTTP receiver.
func NewReceiver(opts Options) *Receiver {
	if opts.SessionsDir == "" {
		opts.SessionsDir = store.DefaultSessionsDir()
	}
	if opts.DefaultPrefix == "" {
		opts.DefaultPrefix = "sessions"
	}
	if opts.SessionTimeout <= 0 {
		opts.SessionTimeout = 2 * time.Minute
	}
	if opts.NowFunc == nil {
		opts.NowFunc = time.Now
	}
	return &Receiver{
		sessionsDir:    opts.SessionsDir,
		defaultPrefix:  strings.Trim(opts.DefaultPrefix, "/"),
		replicator:     opts.Replicator,
		sessionTimeout: opts.SessionTimeout,
		nowFunc:        opts.NowFunc,
		byRun:          make(map[string]*activeRun),
		bySession:      make(map[string]*activeRun),
	}
}

// StartRunOptions configures opening a new run via Receiver.StartRun.
type StartRunOptions struct {
	SessionID     string
	RunID         string
	ParentRunID   string
	NoAutoParent  bool
	Relation      string // "" | "continuation" | "subagent"
	Depth         int
	ParentTraceID string
	ParentSpanID  string
	Name          string
	ServiceName   string
	S3Prefix      string
}

// StartRun explicitly starts a new run inside opts.SessionID (or "default"), optionally linking to a parent run.
func (r *Receiver) StartRun(opts StartRunOptions) (store.RunMeta, string, error) {
	opts.SessionID = store.SanitizeID(opts.SessionID)
	if opts.RunID == "" {
		opts.RunID = store.NewRunID()
	} else {
		opts.RunID = store.SanitizeID(opts.RunID)
	}

	r.mu.Lock()
	// If another root run is currently active on this session (and this isn't a parallel subagent), finalize it first.
	var prevToFinish *activeRun
	if opts.Relation != "subagent" {
		if existing, ok := r.bySession[opts.SessionID]; ok && existing.runID != opts.RunID {
			prevToFinish = existing
			delete(r.bySession, opts.SessionID)
			delete(r.byRun, existing.runID)
			if !opts.NoAutoParent && opts.ParentRunID == "" {
				opts.ParentRunID = existing.runID
			}
		}
	}
	r.mu.Unlock()

	if prevToFinish != nil {
		r.finalizeRun(prevToFinish, "finished")
	}

	r.mu.Lock()
	defer r.mu.Unlock()

	if existing, ok := r.byRun[opts.RunID]; ok {
		return existing.meta, existing.db.Path(), nil
	}
	if !opts.NoAutoParent && opts.ParentRunID == "" {
		opts.ParentRunID = store.LatestRunInSession(r.sessionsDir, opts.SessionID)
	}
	if opts.ParentRunID != "" && opts.Relation == "" {
		opts.Relation = "continuation"
	}

	run, err := r.openNewRunLocked(opts)
	if err != nil {
		return store.RunMeta{}, "", err
	}
	return run.meta, run.db.Path(), nil
}

// DBForRun returns the active store.DB handle for a currently open run, if any.
func (r *Receiver) DBForRun(runID string) (*store.DB, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	run, ok := r.byRun[runID]
	if !ok {
		return nil, false
	}
	return run.db, true
}

// UpdateRunMeta merges updated metadata fields (command, git info, exit code, etc.) into an active run.
func (r *Receiver) UpdateRunMeta(runID string, fn func(*store.RunMeta)) error {
	r.mu.Lock()
	run, ok := r.byRun[runID]
	if !ok {
		r.mu.Unlock()
		return fmt.Errorf("run %s not active", runID)
	}
	fn(&run.meta)
	metaCopy := run.meta
	db := run.db
	r.mu.Unlock()

	if err := db.SetRunInfo(metaCopy); err != nil {
		return err
	}
	return store.WriteMeta(filepath.Dir(db.Path()), metaCopy)
}

// FinishRun finalizes a run by run_id (or by session_id if no active run matches run_id directly).
func (r *Receiver) FinishRun(runOrSessionID string) error {
	return r.FinishRunWithStatus(runOrSessionID, "finished")
}

// FinishRunWithStatus finalizes a run with an explicit final status ("finished" or "failed").
func (r *Receiver) FinishRunWithStatus(runOrSessionID, status string) error {
	if status == "" {
		status = "finished"
	}
	r.mu.Lock()
	run, ok := r.byRun[runOrSessionID]
	if !ok {
		run, ok = r.bySession[store.SanitizeID(runOrSessionID)]
	}
	if ok {
		delete(r.byRun, run.runID)
		if cur := r.bySession[run.sessionID]; cur == run {
			delete(r.bySession, run.sessionID)
		}
	}
	r.mu.Unlock()

	if ok {
		return r.finalizeRun(run, status)
	}

	// Fall back to stopping a standalone externally registered DB in replicator.
	if r.replicator != nil {
		return r.replicator.Stop(runOrSessionID)
	}
	return fmt.Errorf("run %s not found", runOrSessionID)
}

// FinishAll finalizes all active runs cleanly (called on daemon shutdown).
func (r *Receiver) FinishAll() {
	r.mu.Lock()
	runs := make([]*activeRun, 0, len(r.byRun))
	for _, run := range r.byRun {
		runs = append(runs, run)
	}
	r.byRun = make(map[string]*activeRun)
	r.bySession = make(map[string]*activeRun)
	r.mu.Unlock()

	for _, run := range runs {
		r.finalizeRun(run, "finished")
	}
}

// RunReaper periodically finalizes runs that have been idle for >= SessionTimeout.
func (r *Receiver) RunReaper(ctx context.Context) {
	interval := r.sessionTimeout / 4
	if interval > 10*time.Second {
		interval = 10 * time.Second
	}
	if interval < 200*time.Millisecond {
		interval = 200 * time.Millisecond
	}

	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			r.ReapIdleOnce()
		}
	}
}

// ReapIdleOnce checks all active runs and finalizes any that have exceeded SessionTimeout.
func (r *Receiver) ReapIdleOnce() {
	now := r.nowFunc()

	r.mu.Lock()
	var expired []*activeRun
	for _, run := range r.byRun {
		if now.Sub(run.lastWrite) >= r.sessionTimeout {
			expired = append(expired, run)
			delete(r.byRun, run.runID)
			if cur := r.bySession[run.sessionID]; cur == run {
				delete(r.bySession, run.sessionID)
			}
		}
	}
	r.mu.Unlock()

	for _, run := range expired {
		log.Printf("otlp: session timeout (%s) reached for %s/%s, finalizing", r.sessionTimeout, run.sessionID, run.runID)
		r.finalizeRun(run, "finished")
	}
}

func (r *Receiver) finalizeRun(run *activeRun, status string) error {
	if status == "" {
		status = "finished"
	}
	now := r.nowFunc().UnixNano()
	run.meta.Status = status
	run.meta.EndTimeNS = now
	_ = run.db.UpdateStatus(status, now)
	_ = store.WriteMeta(filepath.Dir(run.db.Path()), run.meta)
	_ = run.db.Close()

	if r.replicator != nil {
		if err := r.replicator.Stop(run.runID); err != nil {
			log.Printf("otlp: replicator stop warning for %s/%s: %v", run.sessionID, run.runID, err)
			return err
		}
	}
	return nil
}

// Handler returns the http.Handler serving OTLP/HTTP trace and log routes.
func (r *Receiver) Handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.Method == http.MethodGet && req.URL.Path == "/healthz" {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("ok\n"))
			return
		}
		if req.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}

		routeKind, routeID, signal, ok := parseOTLPPath(req.URL.Path)
		if !ok {
			http.NotFound(w, req)
			return
		}

		var hintSession, hintRun string
		switch routeKind {
		case "session":
			hintSession = routeID
		case "run":
			hintRun = routeID
		}
		if hintSession == "" {
			hintSession = strings.TrimSpace(req.Header.Get("X-Drifting-Session"))
		}
		if hintRun == "" {
			hintRun = strings.TrimSpace(req.Header.Get("X-Drifting-Run"))
		}
		parentHint := strings.TrimSpace(req.Header.Get("X-Drifting-Parent-Run"))
		relationHint := strings.TrimSpace(req.Header.Get("X-Drifting-Relation"))
		prefixOverride := strings.TrimSpace(req.Header.Get("X-Drifting-Prefix"))

		switch signal {
		case "traces":
			r.handleTraces(w, req, hintSession, hintRun, parentHint, relationHint, prefixOverride)
		case "logs":
			r.handleLogs(w, req, hintSession, hintRun, parentHint, relationHint, prefixOverride)
		default:
			http.NotFound(w, req)
		}
	})
}

// parseOTLPPath supports:
//   - /v1/traces, /v1/logs
//   - /s/<session_id>/v1/traces, /s/<session_id>/v1/logs
//   - /r/<run_id>/v1/traces, /r/<run_id>/v1/logs
func parseOTLPPath(p string) (kind, id, signal string, ok bool) {
	p = path.Clean(p)
	switch p {
	case "/v1/traces":
		return "", "", "traces", true
	case "/v1/logs":
		return "", "", "logs", true
	}
	parts := strings.Split(strings.TrimPrefix(p, "/"), "/")
	if len(parts) == 4 && parts[1] != "" && parts[2] == "v1" && (parts[3] == "traces" || parts[3] == "logs") {
		switch parts[0] {
		case "s":
			return "session", parts[1], parts[3], true
		case "r":
			return "run", parts[1], parts[3], true
		}
	}
	return "", "", "", false
}

func (r *Receiver) handleTraces(w http.ResponseWriter, req *http.Request, hintSession, hintRun, parentHint, relationHint, prefixOverride string) {
	body, err := readBody(req)
	if err != nil {
		http.Error(w, fmt.Sprintf("read body: %v", err), http.StatusBadRequest)
		return
	}

	isJSON := isJSONContentType(req.Header.Get("Content-Type"))
	var payload collectortracepb.ExportTraceServiceRequest
	if isJSON {
		if err := (protojson.UnmarshalOptions{DiscardUnknown: true}).Unmarshal(body, &payload); err != nil {
			http.Error(w, fmt.Sprintf("decode otlp json traces: %v", err), http.StatusBadRequest)
			return
		}
	} else {
		if err := proto.Unmarshal(body, &payload); err != nil {
			http.Error(w, fmt.Sprintf("decode otlp proto traces: %v", err), http.StatusBadRequest)
			return
		}
	}

	spans, svcName, attrSession := extractSpans(&payload)
	if len(spans) > 0 {
		sessionID := firstNonEmpty(hintSession, attrSession, svcName, "default")
		run, err := r.resolveRun(sessionID, hintRun, parentHint, relationHint, svcName, prefixOverride)
		if err != nil {
			http.Error(w, fmt.Sprintf("resolve run: %v", err), http.StatusInternalServerError)
			return
		}
		if err := run.db.InsertSpans(spans); err != nil {
			http.Error(w, fmt.Sprintf("write spans: %v", err), http.StatusInternalServerError)
			return
		}
		r.touchRun(run, svcName)
	}

	writeOTLPResponse(w, isJSON, &collectortracepb.ExportTraceServiceResponse{})
}

func (r *Receiver) handleLogs(w http.ResponseWriter, req *http.Request, hintSession, hintRun, parentHint, relationHint, prefixOverride string) {
	body, err := readBody(req)
	if err != nil {
		http.Error(w, fmt.Sprintf("read body: %v", err), http.StatusBadRequest)
		return
	}

	isJSON := isJSONContentType(req.Header.Get("Content-Type"))
	var payload collectorlogspb.ExportLogsServiceRequest
	if isJSON {
		if err := (protojson.UnmarshalOptions{DiscardUnknown: true}).Unmarshal(body, &payload); err != nil {
			http.Error(w, fmt.Sprintf("decode otlp json logs: %v", err), http.StatusBadRequest)
			return
		}
	} else {
		if err := proto.Unmarshal(body, &payload); err != nil {
			http.Error(w, fmt.Sprintf("decode otlp proto logs: %v", err), http.StatusBadRequest)
			return
		}
	}

	records, svcName, attrSession := extractLogs(&payload)
	if len(records) > 0 {
		sessionID := firstNonEmpty(hintSession, attrSession, svcName, "default")
		run, err := r.resolveRun(sessionID, hintRun, parentHint, relationHint, svcName, prefixOverride)
		if err != nil {
			http.Error(w, fmt.Sprintf("resolve run: %v", err), http.StatusInternalServerError)
			return
		}
		if err := run.db.InsertLogs(records); err != nil {
			http.Error(w, fmt.Sprintf("write logs: %v", err), http.StatusInternalServerError)
			return
		}
		r.touchRun(run, svcName)
	}

	writeOTLPResponse(w, isJSON, &collectorlogspb.ExportLogsServiceResponse{})
}

func (r *Receiver) resolveRun(sessionID, explicitRunID, parentHint, relationHint, serviceName, prefixOverride string) (*activeRun, error) {
	sessionID = store.SanitizeID(sessionID)
	now := r.nowFunc()

	r.mu.Lock()

	// 1) Explicit run_id route (/r/<run_id> or X-Drifting-Run)
	if explicitRunID != "" {
		explicitRunID = store.SanitizeID(explicitRunID)
		if run, ok := r.byRun[explicitRunID]; ok {
			r.mu.Unlock()
			return run, nil
		}
		parentID := parentHint
		if parentID == "" {
			parentID = store.LatestRunInSession(r.sessionsDir, sessionID)
		}
		rel := relationHint
		if parentID != "" && rel == "" {
			rel = "continuation"
		}
		run, err := r.openNewRunLocked(StartRunOptions{
			SessionID:   sessionID,
			RunID:       explicitRunID,
			ParentRunID: parentID,
			Relation:    rel,
			ServiceName: serviceName,
			S3Prefix:    prefixOverride,
		})
		r.mu.Unlock()
		return run, err
	}

	// 2) Browser-style session inactivity window
	var expired *activeRun
	if existing, ok := r.bySession[sessionID]; ok {
		if now.Sub(existing.lastWrite) < r.sessionTimeout {
			r.mu.Unlock()
			return existing, nil
		}
		// Existing run timed out -> roll over to a new linked run!
		expired = existing
		delete(r.bySession, sessionID)
		delete(r.byRun, existing.runID)
	}
	r.mu.Unlock()

	if expired != nil {
		log.Printf("otlp: rolling over idle session %s (previous run %s)", sessionID, expired.runID)
		r.finalizeRun(expired, "finished")
	}

	r.mu.Lock()
	defer r.mu.Unlock()

	// Re-check in case another goroutine opened a run while we finalized.
	if existing, ok := r.bySession[sessionID]; ok {
		return existing, nil
	}

	parentID := parentHint
	if parentID == "" && expired != nil {
		parentID = expired.runID
	}
	if parentID == "" {
		parentID = store.LatestRunInSession(r.sessionsDir, sessionID)
	}
	rel := relationHint
	if parentID != "" && rel == "" {
		rel = "continuation"
	}

	newRunID := store.NewRunID()
	return r.openNewRunLocked(StartRunOptions{
		SessionID:   sessionID,
		RunID:       newRunID,
		ParentRunID: parentID,
		Relation:    rel,
		ServiceName: serviceName,
		S3Prefix:    prefixOverride,
	})
}

func (r *Receiver) openNewRunLocked(opts StartRunOptions) (*activeRun, error) {
	runDir := filepath.Join(r.sessionsDir, opts.SessionID, opts.RunID)
	dbPath := filepath.Join(runDir, "trace.db")

	db, err := store.Open(dbPath)
	if err != nil {
		return nil, err
	}

	basePrefix := strings.Trim(opts.S3Prefix, "/")
	if basePrefix == "" {
		basePrefix = r.defaultPrefix
	}
	s3Prefix := path.Join(basePrefix, opts.SessionID, opts.RunID)

	var s3Bucket, s3Endpoint string
	if r.replicator != nil {
		s3Bucket = r.replicator.Bucket()
		s3Endpoint = r.replicator.Endpoint()
	}

	now := r.nowFunc()
	meta := store.RunMeta{
		SessionID:     opts.SessionID,
		RunID:         opts.RunID,
		ParentRunID:   opts.ParentRunID,
		Relation:      opts.Relation,
		Depth:         opts.Depth,
		ParentTraceID: opts.ParentTraceID,
		ParentSpanID:  opts.ParentSpanID,
		Name:          opts.Name,
		ServiceName:   opts.ServiceName,
		Status:        "active",
		S3Bucket:      s3Bucket,
		S3Prefix:      s3Prefix,
		S3Endpoint:    s3Endpoint,
		StartTimeNS:   now.UnixNano(),
	}
	if err := db.SetRunInfo(meta); err != nil {
		db.Close()
		return nil, err
	}
	if err := store.WriteMeta(runDir, meta); err != nil {
		db.Close()
		return nil, err
	}

	if r.replicator != nil {
		if err := r.replicator.Start(opts.RunID, dbPath, s3Prefix); err != nil {
			log.Printf("otlp: warning: replicator.Start(%s/%s) failed: %v", opts.SessionID, opts.RunID, err)
		}
	}

	run := &activeRun{
		sessionID: opts.SessionID,
		runID:     opts.RunID,
		meta:      meta,
		db:        db,
		lastWrite: now,
	}
	r.byRun[opts.RunID] = run
	if opts.Relation != "subagent" {
		r.bySession[opts.SessionID] = run
	}
	log.Printf("otlp: opened run %s/%s (parent=%q relation=%q db=%s)", opts.SessionID, opts.RunID, opts.ParentRunID, opts.Relation, dbPath)
	return run, nil
}

func (r *Receiver) touchRun(run *activeRun, serviceName string) {
	r.mu.Lock()
	run.lastWrite = r.nowFunc()
	updateService := serviceName != "" && run.meta.ServiceName == ""
	if updateService {
		run.meta.ServiceName = serviceName
	}
	metaCopy := run.meta
	r.mu.Unlock()

	if updateService {
		_ = run.db.SetRunInfo(metaCopy)
		_ = store.WriteMeta(filepath.Dir(run.db.Path()), metaCopy)
	}
}

func readBody(req *http.Request) ([]byte, error) {
	var reader io.Reader = req.Body
	if strings.EqualFold(req.Header.Get("Content-Encoding"), "gzip") {
		gz, err := gzip.NewReader(req.Body)
		if err != nil {
			return nil, err
		}
		defer gz.Close()
		reader = gz
	}
	return io.ReadAll(io.LimitReader(reader, 32<<20))
}

func isJSONContentType(ct string) bool {
	return strings.Contains(strings.ToLower(ct), "application/json")
}

func writeOTLPResponse(w http.ResponseWriter, isJSON bool, msg proto.Message) {
	if isJSON {
		b, _ := protojson.Marshal(msg)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(b)
		return
	}
	b, _ := proto.Marshal(msg)
	w.Header().Set("Content-Type", "application/x-protobuf")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(b)
}

func extractSessionFromMap(m map[string]any) string {
	for _, k := range []string{"session.id", "gen_ai.conversation.id"} {
		if v, ok := m[k].(string); ok && strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

func extractSpans(req *collectortracepb.ExportTraceServiceRequest) ([]store.Span, string, string) {
	var out []store.Span
	var firstService, firstSession string

	for _, rs := range req.GetResourceSpans() {
		resMap := kvListToMap(rs.GetResource().GetAttributes())
		svc, _ := resMap["service.name"].(string)
		if firstService == "" && svc != "" {
			firstService = svc
		}
		if firstSession == "" {
			firstSession = extractSessionFromMap(resMap)
		}
		resJSON := mustJSON(resMap, "{}")

		for _, ss := range rs.GetScopeSpans() {
			scopeName := ss.GetScope().GetName()
			for _, sp := range ss.GetSpans() {
				attrMap := kvListToMap(sp.GetAttributes())
				if firstSession == "" {
					firstSession = extractSessionFromMap(attrMap)
				}

				startNS := int64(sp.GetStartTimeUnixNano())
				endNS := int64(sp.GetEndTimeUnixNano())
				durNS := int64(0)
				if endNS >= startNS {
					durNS = endNS - startNS
				}

				var statusCode int32
				var statusMsg string
				if st := sp.GetStatus(); st != nil {
					statusCode = int32(st.GetCode())
					statusMsg = st.GetMessage()
				}

				events := make([]store.SpanEvent, 0, len(sp.GetEvents()))
				for _, ev := range sp.GetEvents() {
					events = append(events, store.SpanEvent{
						TimeNS:     int64(ev.GetTimeUnixNano()),
						Name:       ev.GetName(),
						Attributes: kvListToMap(ev.GetAttributes()),
					})
				}

				links := make([]map[string]any, 0, len(sp.GetLinks()))
				for _, lk := range sp.GetLinks() {
					links = append(links, map[string]any{
						"trace_id":   hex.EncodeToString(lk.GetTraceId()),
						"span_id":    hex.EncodeToString(lk.GetSpanId()),
						"attributes": kvListToMap(lk.GetAttributes()),
					})
				}

				out = append(out, store.Span{
					TraceID:            hex.EncodeToString(sp.GetTraceId()),
					SpanID:             hex.EncodeToString(sp.GetSpanId()),
					ParentSpanID:       hex.EncodeToString(sp.GetParentSpanId()),
					Name:               sp.GetName(),
					Kind:               int32(sp.GetKind()),
					StartTimeNS:        startNS,
					EndTimeNS:          endNS,
					DurationNS:         durNS,
					StatusCode:         statusCode,
					StatusMessage:      statusMsg,
					ServiceName:        svc,
					ScopeName:          scopeName,
					Attributes:         mustJSON(attrMap, "{}"),
					ResourceAttributes: resJSON,
					Events:             mustJSON(events, "[]"),
					Links:              mustJSON(links, "[]"),
				})
			}
		}
	}
	return out, firstService, firstSession
}

func extractLogs(req *collectorlogspb.ExportLogsServiceRequest) ([]store.LogRecord, string, string) {
	var out []store.LogRecord
	var firstService, firstSession string

	for _, rl := range req.GetResourceLogs() {
		resMap := kvListToMap(rl.GetResource().GetAttributes())
		svc, _ := resMap["service.name"].(string)
		if firstService == "" && svc != "" {
			firstService = svc
		}
		if firstSession == "" {
			firstSession = extractSessionFromMap(resMap)
		}

		for _, sl := range rl.GetScopeLogs() {
			for _, lr := range sl.GetLogRecords() {
				ts := int64(lr.GetTimeUnixNano())
				if ts == 0 {
					ts = int64(lr.GetObservedTimeUnixNano())
				}
				if ts == 0 {
					ts = time.Now().UnixNano()
				}

				sev := lr.GetSeverityText()
				if sev == "" && lr.GetSeverityNumber() != 0 {
					sev = lr.GetSeverityNumber().String()
				}

				body := ""
				if b := lr.GetBody(); b != nil {
					v := anyValueToGo(b)
					if s, ok := v.(string); ok {
						body = s
					} else {
						raw, _ := json.Marshal(v)
						body = string(raw)
					}
				}

				attrs := kvListToMap(lr.GetAttributes())
				if firstSession == "" {
					firstSession = extractSessionFromMap(attrs)
				}
				if svc != "" {
					if _, exists := attrs["service.name"]; !exists {
						attrs["service.name"] = svc
					}
				}

				eventName := strings.TrimSpace(lr.GetEventName())
				if eventName == "" {
					if s, ok := attrs["event.name"].(string); ok {
						eventName = strings.TrimSpace(s)
					}
				}

				out = append(out, store.LogRecord{
					TimestampNS: ts,
					Source:      "otlp",
					EventName:   eventName,
					Severity:    sev,
					Body:        body,
					TraceID:     hex.EncodeToString(lr.GetTraceId()),
					SpanID:      hex.EncodeToString(lr.GetSpanId()),
					Attributes:  mustJSON(attrs, "{}"),
				})
			}
		}
	}
	return out, firstService, firstSession
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}

func kvListToMap(kvs []*commonpb.KeyValue) map[string]any {
	if len(kvs) == 0 {
		return map[string]any{}
	}
	m := make(map[string]any, len(kvs))
	for _, kv := range kvs {
		m[kv.GetKey()] = anyValueToGo(kv.GetValue())
	}
	return m
}

func anyValueToGo(v *commonpb.AnyValue) any {
	if v == nil {
		return nil
	}
	switch val := v.Value.(type) {
	case *commonpb.AnyValue_StringValue:
		return val.StringValue
	case *commonpb.AnyValue_BoolValue:
		return val.BoolValue
	case *commonpb.AnyValue_IntValue:
		return val.IntValue
	case *commonpb.AnyValue_DoubleValue:
		return val.DoubleValue
	case *commonpb.AnyValue_BytesValue:
		return hex.EncodeToString(val.BytesValue)
	case *commonpb.AnyValue_ArrayValue:
		arr := make([]any, 0, len(val.ArrayValue.GetValues()))
		for _, elem := range val.ArrayValue.GetValues() {
			arr = append(arr, anyValueToGo(elem))
		}
		return arr
	case *commonpb.AnyValue_KvlistValue:
		return kvListToMap(val.KvlistValue.GetValues())
	default:
		return nil
	}
}

func mustJSON(v any, fallback string) string {
	b, err := json.Marshal(v)
	if err != nil {
		return fallback
	}
	return string(b)
}
