package otlp

import (
	"bytes"
	"compress/gzip"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	collectorlogspb "go.opentelemetry.io/proto/otlp/collector/logs/v1"
	collectortracepb "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	commonpb "go.opentelemetry.io/proto/otlp/common/v1"
	logspb "go.opentelemetry.io/proto/otlp/logs/v1"
	resourcepb "go.opentelemetry.io/proto/otlp/resource/v1"
	tracepb "go.opentelemetry.io/proto/otlp/trace/v1"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"

	"github.com/DeNeutoy/drifting/internal/store"
)

func makeTraceBytes(t *testing.T, svc, convID string, spanByte byte) []byte {
	t.Helper()
	resAttrs := []*commonpb.KeyValue{
		{Key: "service.name", Value: &commonpb.AnyValue{Value: &commonpb.AnyValue_StringValue{StringValue: svc}}},
	}
	if convID != "" {
		resAttrs = append(resAttrs, &commonpb.KeyValue{
			Key:   "gen_ai.conversation.id",
			Value: &commonpb.AnyValue{Value: &commonpb.AnyValue_StringValue{StringValue: convID}},
		})
	}
	req := &collectortracepb.ExportTraceServiceRequest{
		ResourceSpans: []*tracepb.ResourceSpans{
			{
				Resource: &resourcepb.Resource{Attributes: resAttrs},
				ScopeSpans: []*tracepb.ScopeSpans{
					{
						Scope: &commonpb.InstrumentationScope{Name: "demo.tracer"},
						Spans: []*tracepb.Span{
							{
								TraceId:           []byte{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, spanByte},
								SpanId:            []byte{1, 2, 3, 4, 5, 6, 7, spanByte},
								Name:              "llm.completion",
								StartTimeUnixNano: 1000,
								EndTimeUnixNano:   5000,
								Status:            &tracepb.Status{Code: tracepb.Status_STATUS_CODE_OK},
							},
						},
					},
				},
			},
		},
	}
	b, err := proto.Marshal(req)
	if err != nil {
		t.Fatalf("marshal proto: %v", err)
	}
	return b
}

func TestOTLPSessionRolloverAndLineage(t *testing.T) {
	sessionsDir := t.TempDir()

	var clockMu sync.Mutex
	curTime := time.Date(2026, 12, 14, 8, 0, 0, 0, time.UTC)
	nowFn := func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return curTime
	}
	advance := func(d time.Duration) {
		clockMu.Lock()
		curTime = curTime.Add(d)
		clockMu.Unlock()
	}

	rec := NewReceiver(Options{
		SessionsDir:    sessionsDir,
		SessionTimeout: 60 * time.Second,
		NowFunc:        nowFn,
	})
	defer rec.FinishAll()

	srv := httptest.NewServer(rec.Handler())
	defer srv.Close()

	// 1) First trace arrives with gen_ai.conversation.id="fix-auth" -> creates run 1
	resp, err := http.Post(srv.URL+"/v1/traces", "application/x-protobuf", bytes.NewReader(makeTraceBytes(t, "coding-agent", "fix-auth", 1)))
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("POST trace 1 failed: err=%v resp=%v", err, resp)
	}
	resp.Body.Close()

	// 2) Within session timeout (30s later), send gzipped JSON log on same session -> stays in run 1
	advance(30 * time.Second)
	logReq := &collectorlogspb.ExportLogsServiceRequest{
		ResourceLogs: []*logspb.ResourceLogs{
			{
				Resource: &resourcepb.Resource{
					Attributes: []*commonpb.KeyValue{
						{Key: "service.name", Value: &commonpb.AnyValue{Value: &commonpb.AnyValue_StringValue{StringValue: "coding-agent"}}},
						{Key: "gen_ai.conversation.id", Value: &commonpb.AnyValue{Value: &commonpb.AnyValue_StringValue{StringValue: "fix-auth"}}},
					},
				},
				ScopeLogs: []*logspb.ScopeLogs{
					{
						LogRecords: []*logspb.LogRecord{
							{
								TimeUnixNano: 2500,
								SeverityText: "INFO",
								Body:         &commonpb.AnyValue{Value: &commonpb.AnyValue_StringValue{StringValue: "calling tool bash"}},
							},
						},
					},
				},
			},
		},
	}
	jsonBytes, _ := protojson.Marshal(logReq)
	var gzBuf bytes.Buffer
	gz := gzip.NewWriter(&gzBuf)
	_, _ = gz.Write(jsonBytes)
	_ = gz.Close()

	httpReq, _ := http.NewRequest(http.MethodPost, srv.URL+"/v1/logs", &gzBuf)
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Content-Encoding", "gzip")
	resp, err = http.DefaultClient.Do(httpReq)
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("POST gzip logs failed: err=%v resp=%v", err, resp)
	}
	resp.Body.Close()

	// 3) Advance past session timeout (90s idle) -> returning on "fix-auth" rolls over to run 2 linked to run 1!
	advance(90 * time.Second)
	resp, err = http.Post(srv.URL+"/v1/traces", "application/x-protobuf", bytes.NewReader(makeTraceBytes(t, "coding-agent", "fix-auth", 2)))
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("POST trace 2 failed: err=%v resp=%v", err, resp)
	}
	resp.Body.Close()

	// Verify 2 runs exist under session "fix-auth", with run 2 pointing to run 1 via ParentRunID
	runs, err := store.DiscoverRuns(sessionsDir)
	if err != nil {
		t.Fatalf("DiscoverRuns: %v", err)
	}
	if len(runs) != 2 {
		t.Fatalf("expected 2 runs after session timeout rollover, got %d", len(runs))
	}
	// DiscoverRuns sorts newest-first: runs[0] is run 2 (active), runs[1] is run 1 (finished)
	run2, run1 := runs[0], runs[1]
	if run1.Meta.SessionID != "fix-auth" || run2.Meta.SessionID != "fix-auth" {
		t.Fatalf("expected both runs in session fix-auth, got %q and %q", run1.Meta.SessionID, run2.Meta.SessionID)
	}
	if run1.Meta.Status != "finished" || run2.Meta.Status != "active" {
		t.Fatalf("unexpected statuses: run1=%s run2=%s", run1.Meta.Status, run2.Meta.Status)
	}
	if run2.Meta.ParentRunID != run1.Meta.RunID {
		t.Fatalf("expected run2.ParentRunID=%q, got %q", run1.Meta.RunID, run2.Meta.ParentRunID)
	}
	if run1.SpanCount != 1 || run1.LogCount != 1 || run2.SpanCount != 1 {
		t.Fatalf("unexpected counts: run1=(%d,%d) run2=(%d,%d)", run1.SpanCount, run1.LogCount, run2.SpanCount, run2.LogCount)
	}
}

func TestOTLPLogBasedEvents(t *testing.T) {
	sessionsDir := t.TempDir()
	rec := NewReceiver(Options{
		SessionsDir:    sessionsDir,
		SessionTimeout: 60 * time.Second,
	})
	defer rec.FinishAll()

	srv := httptest.NewServer(rec.Handler())
	defer srv.Close()

	logReq := &collectorlogspb.ExportLogsServiceRequest{
		ResourceLogs: []*logspb.ResourceLogs{
			{
				Resource: &resourcepb.Resource{
					Attributes: []*commonpb.KeyValue{
						{Key: "service.name", Value: &commonpb.AnyValue{Value: &commonpb.AnyValue_StringValue{StringValue: "coding-agent"}}},
						{Key: "session.id", Value: &commonpb.AnyValue{Value: &commonpb.AnyValue_StringValue{StringValue: "evt-session"}}},
					},
				},
				ScopeLogs: []*logspb.ScopeLogs{
					{
						LogRecords: []*logspb.LogRecord{
							{
								TimeUnixNano: 1000,
								EventName:    "gen_ai.user.message",
								SeverityText: "INFO",
								Body: &commonpb.AnyValue{
									Value: &commonpb.AnyValue_KvlistValue{
										KvlistValue: &commonpb.KeyValueList{
											Values: []*commonpb.KeyValue{
												{Key: "content", Value: &commonpb.AnyValue{Value: &commonpb.AnyValue_StringValue{StringValue: "fix the JWT bug"}}},
											},
										},
									},
								},
							},
							{
								TimeUnixNano: 2000,
								SeverityText: "INFO",
								Body:         &commonpb.AnyValue{Value: &commonpb.AnyValue_StringValue{StringValue: "edited auth/tokens.py"}},
								Attributes: []*commonpb.KeyValue{
									{Key: "event.name", Value: &commonpb.AnyValue{Value: &commonpb.AnyValue_StringValue{StringValue: "agent.file.edited"}}},
									{Key: "file.path", Value: &commonpb.AnyValue{Value: &commonpb.AnyValue_StringValue{StringValue: "auth/tokens.py"}}},
								},
							},
						},
					},
				},
			},
		},
	}

	bodyBytes, err := proto.Marshal(logReq)
	if err != nil {
		t.Fatalf("marshal logs: %v", err)
	}
	resp, err := http.Post(srv.URL+"/v1/logs", "application/x-protobuf", bytes.NewReader(bodyBytes))
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("POST /v1/logs failed: err=%v resp=%v", err, resp)
	}
	resp.Body.Close()

	runs, err := store.DiscoverRuns(sessionsDir)
	if err != nil || len(runs) != 1 {
		t.Fatalf("DiscoverRuns: got %d, err=%v", len(runs), err)
	}

	db, err := store.OpenRead(runs[0].DBPath)
	if err != nil {
		t.Fatalf("OpenRead: %v", err)
	}
	defer db.Close()

	got, err := db.QueryLogsAfter(0, 10)
	if err != nil || len(got) != 2 {
		t.Fatalf("QueryLogsAfter: got %d (%+v), err=%v", len(got), got, err)
	}
	if got[0].EventName != "gen_ai.user.message" {
		t.Fatalf("expected EventName=gen_ai.user.message, got %q", got[0].EventName)
	}
	if got[0].Body != `{"content":"fix the JWT bug"}` {
		t.Fatalf("expected JSON body from KvlistValue, got %q", got[0].Body)
	}
	if got[1].EventName != "agent.file.edited" {
		t.Fatalf("expected fallback EventName=agent.file.edited from event.name attr, got %q", got[1].EventName)
	}
}
