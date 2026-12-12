package otlpreport

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/baldwinSPC/glimmer-burnin/pkg/contract"
	"github.com/baldwinSPC/glimmer-burnin/pkg/report"
)

type logRecord struct {
	TimeUnixNano   string `json:"timeUnixNano"`
	SeverityNumber int    `json:"severityNumber"`
	SeverityText   string `json:"severityText"`
	Body           strVal `json:"body"`
	Attributes     []kv   `json:"attributes"`
}

type scopeLogs struct {
	Scope      scope       `json:"scope"`
	LogRecords []logRecord `json:"logRecords"`
}

type resourceLogs struct {
	Resource  resource    `json:"resource"`
	ScopeLogs []scopeLogs `json:"scopeLogs"`
}

// Logs is the OTLP/JSON ExportLogsServiceRequest body for the verdict events
// the last envelope announces, or nil when it announces none. The OTLP sink
// posts it to /v1/logs.
//
//	TestCompleted      -> one record, "test.settled", per result that settled
//	                      most recently (the envelope is cumulative, so only the
//	                      latest FinishedAt is the one that just settled)
//	terminal RunPhase  -> one record, "run.settled"
//
// Anything else (checkpoints, non-terminal phases) is progress, not a verdict,
// and produces no log. Severity: Failed ERROR, Error WARN, otherwise INFO. An
// unrecognised phase is WARN, never INFO.
func Logs(in report.Input) ([]byte, error) {
	env, final := in.Verdict()
	if env == nil || env.Run.UID == "" {
		return nil, fmt.Errorf("no run to render")
	}
	var recs []logRecord
	switch {
	case env.Reason == contract.ReasonTestCompleted:
		var latest *time.Time
		for i := range env.Results {
			if f := env.Results[i].FinishedAt; f != nil && (latest == nil || f.After(*latest)) {
				latest = f
			}
		}
		for _, r := range env.Results {
			if latest == nil || r.FinishedAt == nil || !r.FinishedAt.Equal(*latest) {
				continue
			}
			attrs := []kv{
				str("event.name", "burnin.test.settled"),
				str("burnin.test.name", r.Name),
				str("burnin.test.kind", r.Kind),
				str("burnin.test.phase", r.Phase),
			}
			if len(r.Nodes) > 0 {
				attrs = append(attrs, str("burnin.nodes", strings.Join(r.Nodes, ",")))
			}
			body := fmt.Sprintf("test %s %s", r.Name, r.Phase)
			if r.Message != "" {
				body += ": " + r.Message
			}
			recs = append(recs, record(*latest, r.Phase, body, attrs))
		}
	case final:
		attrs := []kv{
			str("event.name", "burnin.run.settled"),
			str("burnin.run.phase", env.Phase),
			{"burnin.run.baseline", boolVal{env.Baseline}},
			{"burnin.summary.passed", intVal(env.Summary.Passed)},
			{"burnin.summary.failed", intVal(env.Summary.Failed)},
			{"burnin.summary.errored", intVal(env.Summary.Errored)},
			{"burnin.summary.skipped", intVal(env.Summary.Skipped)},
		}
		body := fmt.Sprintf("run %s/%s %s", env.Run.Namespace, env.Run.Name, env.Phase)
		if env.Baseline {
			body += " (baseline: measurement only, no thresholds applied)"
		}
		recs = append(recs, record(env.SentAt, env.Phase, body, attrs))
	}
	if len(recs) == 0 {
		return nil, nil
	}

	req := struct {
		ResourceLogs []resourceLogs `json:"resourceLogs"`
	}{[]resourceLogs{{
		Resource: resource{Attributes: resourceAttrs(env, final, in.Meta.Version)},
		ScopeLogs: []scopeLogs{{
			Scope:      scope{Name: "glimmer-burnin/report", Version: in.Meta.Version},
			LogRecords: recs,
		}},
	}}}
	b, err := json.MarshalIndent(req, "", "  ")
	if err != nil {
		return nil, err
	}
	return append(b, '\n'), nil
}

type intVal int32

func (i intVal) MarshalJSON() ([]byte, error) {
	return []byte(fmt.Sprintf(`{"intValue":"%d"}`, int32(i))), nil
}

func record(at time.Time, phase, body string, attrs []kv) logRecord {
	num, text := 9, "INFO"
	switch phase {
	case "Failed":
		num, text = 17, "ERROR"
	case "Passed", "Skipped", "Cancelled":
	default: // Error and anything unrecognised
		num, text = 13, "WARN"
	}
	return logRecord{TimeUnixNano: nano(at), SeverityNumber: num, SeverityText: text,
		Body: strVal{body}, Attributes: attrs}
}
