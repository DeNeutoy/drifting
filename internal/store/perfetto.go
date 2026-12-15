package store

import (
	"encoding/json"
	"io"
	"sort"
)

type chromeTraceFile struct {
	DisplayTimeUnit string             `json:"displayTimeUnit"`
	TraceEvents     []chromeTraceEvent `json:"traceEvents"`
}

type chromeTraceEvent struct {
	Name string         `json:"name"`
	Cat  string         `json:"cat,omitempty"`
	Ph   string         `json:"ph"`
	Ts   float64        `json:"ts,omitempty"`
	Dur  float64        `json:"dur,omitempty"`
	Pid  int            `json:"pid"`
	Tid  int            `json:"tid"`
	S    string         `json:"s,omitempty"`
	Args map[string]any `json:"args,omitempty"`
}

// ExportPerfetto writes spans, span events, and logs in Chrome Trace Event JSON format,
// which can be loaded directly into https://ui.perfetto.dev.
func ExportPerfetto(db *DB, w io.Writer) error {
	spans, err := db.QueryAllSpans()
	if err != nil {
		return err
	}
	logs, err := db.QueryLogsAfter(0, 0)
	if err != nil {
		return err
	}

	// Assign a stable numeric PID per service_name.
	pidMap := make(map[string]int)
	nextPID := 1
	getPID := func(svc string) int {
		if svc == "" {
			svc = "default"
		}
		if id, ok := pidMap[svc]; ok {
			return id
		}
		id := nextPID
		nextPID++
		pidMap[svc] = id
		return id
	}

	// Assign a numeric TID per trace_id so traces stack cleanly.
	tidMap := make(map[string]int)
	nextTID := 1
	getTID := func(traceID string) int {
		if traceID == "" {
			traceID = "logs"
		}
		if id, ok := tidMap[traceID]; ok {
			return id
		}
		id := nextTID
		nextTID++
		tidMap[traceID] = id
		return id
	}

	// Map span_id -> service_name for log correlation.
	spanSvc := make(map[string]string, len(spans))
	for _, s := range spans {
		spanSvc[s.SpanID] = s.ServiceName
		getPID(s.ServiceName)
		getTID(s.TraceID)
	}

	var events []chromeTraceEvent

	// Process name metadata events (sorted for deterministic output).
	svcNames := make([]string, 0, len(pidMap))
	for svc := range pidMap {
		svcNames = append(svcNames, svc)
	}
	sort.Strings(svcNames)
	for _, svc := range svcNames {
		events = append(events, chromeTraceEvent{
			Name: "process_name",
			Ph:   "M",
			Pid:  pidMap[svc],
			Tid:  0,
			Args: map[string]any{"name": svc},
		})
	}

	// Emit spans as Complete ("X") events + span events as Instant ("i") events.
	for _, s := range spans {
		pid := getPID(s.ServiceName)
		tid := getTID(s.TraceID)

		args := map[string]any{
			"trace_id": s.TraceID,
			"span_id":  s.SpanID,
		}
		if s.ParentSpanID != "" {
			args["parent_span_id"] = s.ParentSpanID
		}
		if s.StatusCode != 0 {
			args["status_code"] = statusCodeLabel(s.StatusCode)
		}
		if s.StatusMessage != "" {
			args["status_message"] = s.StatusMessage
		}
		var attrs map[string]any
		if s.Attributes != "" && s.Attributes != "{}" {
			if err := json.Unmarshal([]byte(s.Attributes), &attrs); err == nil {
				for k, v := range attrs {
					args[k] = v
				}
			}
		}

		cat := s.ScopeName
		if cat == "" {
			cat = "span"
		}

		events = append(events, chromeTraceEvent{
			Name: s.Name,
			Cat:  cat,
			Ph:   "X",
			Ts:   float64(s.StartTimeNS) / 1000.0,
			Dur:  float64(s.DurationNS) / 1000.0,
			Pid:  pid,
			Tid:  tid,
			Args: args,
		})

		if s.Events != "" && s.Events != "[]" {
			var spanEvents []SpanEvent
			if err := json.Unmarshal([]byte(s.Events), &spanEvents); err == nil {
				for _, ev := range spanEvents {
					evArgs := map[string]any{
						"span_id": s.SpanID,
					}
					for k, v := range ev.Attributes {
						evArgs[k] = v
					}
					events = append(events, chromeTraceEvent{
						Name: ev.Name,
						Cat:  "event",
						Ph:   "i",
						S:    "t",
						Ts:   float64(ev.TimeNS) / 1000.0,
						Pid:  pid,
						Tid:  tid,
						Args: evArgs,
					})
				}
			}
		}
	}

	// Emit logs as Instant ("i") events.
	for _, r := range logs {
		svc := spanSvc[r.SpanID]
		pid := getPID(svc)
		tid := getTID(r.TraceID)
		args := map[string]any{
			"body":     r.Body,
			"severity": r.Severity,
			"source":   r.Source,
		}
		if r.TraceID != "" {
			args["trace_id"] = r.TraceID
		}
		if r.SpanID != "" {
			args["span_id"] = r.SpanID
		}
		var attrs map[string]any
		if r.Attributes != "" && r.Attributes != "{}" {
			if err := json.Unmarshal([]byte(r.Attributes), &attrs); err == nil {
				for k, v := range attrs {
					args[k] = v
				}
			}
		}

		label := "log"
		cat := "log"
		if r.EventName != "" {
			label = r.EventName
			cat = "event"
			args["event_name"] = r.EventName
		} else if r.Severity != "" {
			label = "log:" + r.Severity
		}
		events = append(events, chromeTraceEvent{
			Name: label,
			Cat:  cat,
			Ph:   "i",
			S:    "t",
			Ts:   float64(r.TimestampNS) / 1000.0,
			Pid:  pid,
			Tid:  tid,
			Args: args,
		})
	}

	out := chromeTraceFile{
		DisplayTimeUnit: "ms",
		TraceEvents:     events,
	}
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	return enc.Encode(out)
}

func statusCodeLabel(code int32) string {
	switch code {
	case 1:
		return "OK"
	case 2:
		return "ERROR"
	default:
		return "UNSET"
	}
}
