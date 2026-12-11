// Package otlpreport renders a burn-in run as an OTLP/JSON metrics export
// (an ExportMetricsServiceRequest, the body of POST /v1/metrics), so a
// collector can ingest it with no translation.
//
// It uses the OTLP JSON encoding directly and depends on no OpenTelemetry
// library: the shape is small, stable, and a dependency would drag a large
// module graph into pkg/report for the sake of a few structs.
//
// # Metrics
//
//	burnin.test.result    gauge, 1 per test result; attribute burnin.test.phase
//	                      carries the verdict (Passed, Failed, Error, Skipped,
//	                      or the unrecognised phase verbatim)
//	burnin.test.duration  gauge, seconds; only when both timestamps were recorded
//	burnin.test.metric    gauge, one point per numeric runner metric; the metric's
//	                      own name is the attribute burnin.metric.name
//	burnin.run.tests      gauge, count of results per phase, from the summary
//
// Verdict events are available as OTLP logs through Logs.
//
// Error and Failed are different attribute values and are never merged. A metric
// that is not a number, or was never captured, produces NO point: absence is not
// zero. The JSON-encoded int64 values are strings, per the proto3 JSON mapping.
package otlpreport

import (
	"encoding/json"
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/baldwinSPC/glimmer-burnin/pkg/contract"
	"github.com/baldwinSPC/glimmer-burnin/pkg/report"
)

// Renderer renders OTLP/JSON metrics.
type Renderer struct{}

func (Renderer) Name() string        { return "otlp-json" }
func (Renderer) ContentType() string { return "application/json" }

type kv struct {
	Key   string `json:"key"`
	Value any    `json:"value"`
}

type strVal struct {
	S string `json:"stringValue"`
}
type boolVal struct {
	B bool `json:"boolValue"`
}

type point struct {
	Attributes   []kv     `json:"attributes,omitempty"`
	TimeUnixNano string   `json:"timeUnixNano"`
	AsInt        *string  `json:"asInt,omitempty"`
	AsDouble     *float64 `json:"asDouble,omitempty"`
}

type metric struct {
	Name  string `json:"name"`
	Unit  string `json:"unit,omitempty"`
	Gauge struct {
		DataPoints []point `json:"dataPoints"`
	} `json:"gauge"`
}

type scope struct {
	Name    string `json:"name"`
	Version string `json:"version,omitempty"`
}

type scopeMetrics struct {
	Scope   scope    `json:"scope"`
	Metrics []metric `json:"metrics"`
}

type resource struct {
	Attributes []kv `json:"attributes"`
}

type resourceMetrics struct {
	Resource     resource       `json:"resource"`
	ScopeMetrics []scopeMetrics `json:"scopeMetrics"`
}

type request struct {
	ResourceMetrics []resourceMetrics `json:"resourceMetrics"`
}

func nano(t time.Time) string { return strconv.FormatInt(t.UTC().UnixNano(), 10) }

func str(k, v string) kv { return kv{k, strVal{v}} }

func one() *string { s := "1"; return &s }

// Render produces one OTLP/JSON document for the whole run.
func (Renderer) Render(in report.Input) ([]report.Output, error) {
	b, err := Metrics(in)
	if err != nil {
		return nil, err
	}
	return []report.Output{{Filename: "otlp-metrics.json", Data: b}}, nil
}

// Metrics is the OTLP/JSON ExportMetricsServiceRequest body for the run. The
// OTLP sink posts it to /v1/metrics.
func Metrics(in report.Input) ([]byte, error) {
	verdict, final := in.Verdict()
	if verdict == nil || verdict.Run.UID == "" {
		return nil, fmt.Errorf("no run to render")
	}
	sent := verdict.SentAt

	var result, duration, values, summary metric
	result.Name, duration.Name, values.Name, summary.Name =
		"burnin.test.result", "burnin.test.duration", "burnin.test.metric", "burnin.run.tests"
	duration.Unit = "s"

	for _, r := range verdict.Results {
		at := sent
		if r.FinishedAt != nil {
			at = *r.FinishedAt
		}
		attrs := []kv{
			str("burnin.test.name", r.Name),
			str("burnin.test.kind", r.Kind),
			str("burnin.test.phase", r.Phase),
		}
		if r.Scope != "" {
			attrs = append(attrs, str("burnin.test.scope", r.Scope))
		}
		if len(r.Nodes) > 0 {
			attrs = append(attrs, str("burnin.nodes", strings.Join(r.Nodes, ",")))
		}
		result.Gauge.DataPoints = append(result.Gauge.DataPoints,
			point{Attributes: attrs, TimeUnixNano: nano(at), AsInt: one()})

		if r.StartedAt != nil && r.FinishedAt != nil && !r.FinishedAt.Before(*r.StartedAt) {
			d := r.FinishedAt.Sub(*r.StartedAt).Seconds()
			duration.Gauge.DataPoints = append(duration.Gauge.DataPoints,
				point{Attributes: attrs, TimeUnixNano: nano(at), AsDouble: &d})
		}
		for _, name := range sortedKeys(r.Metrics) {
			f, err := strconv.ParseFloat(r.Metrics[name], 64)
			if err != nil || math.IsNaN(f) || math.IsInf(f, 0) { // not a finite number
				continue
			}
			a := append(append([]kv(nil), attrs...), str("burnin.metric.name", name))
			values.Gauge.DataPoints = append(values.Gauge.DataPoints,
				point{Attributes: a, TimeUnixNano: nano(at), AsDouble: &f})
		}
	}
	for _, p := range []struct {
		phase string
		n     int32
	}{
		{"Passed", verdict.Summary.Passed}, {"Failed", verdict.Summary.Failed},
		{"Error", verdict.Summary.Errored}, {"Skipped", verdict.Summary.Skipped},
	} {
		n := strconv.Itoa(int(p.n))
		summary.Gauge.DataPoints = append(summary.Gauge.DataPoints, point{
			Attributes: []kv{str("burnin.test.phase", p.phase)}, TimeUnixNano: nano(sent), AsInt: &n})
	}

	attrs := resourceAttrs(verdict, final, in.Meta.Version)
	metrics := []metric{}
	for _, m := range []metric{result, duration, values, summary} {
		if len(m.Gauge.DataPoints) > 0 {
			metrics = append(metrics, m)
		}
	}
	req := request{ResourceMetrics: []resourceMetrics{{
		Resource: resource{Attributes: attrs},
		ScopeMetrics: []scopeMetrics{{
			Scope:   scope{Name: "glimmer-burnin/report", Version: in.Meta.Version},
			Metrics: metrics,
		}},
	}}}

	b, err := json.MarshalIndent(req, "", "  ")
	if err != nil {
		return nil, err
	}
	return append(b, '\n'), nil
}

func sortedKeys(m map[string]string) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	// insertion via sort would add an import; use the standard one.
	sort.Strings(out)
	return out
}

func resourceAttrs(verdict *contract.Envelope, final bool, version string) []kv {
	attrs := []kv{
		str("service.name", "glimmer-burnin"),
		str("burnin.run.namespace", verdict.Run.Namespace),
		str("burnin.run.name", verdict.Run.Name),
		str("burnin.run.uid", verdict.Run.UID),
		str("burnin.run.phase", verdict.Phase),
		{"burnin.run.final", boolVal{final}},
		{"burnin.run.baseline", boolVal{verdict.Baseline}},
	}
	if version != "" {
		attrs = append(attrs, str("service.version", version))
	}
	if verdict.Run.Profile != "" {
		attrs = append(attrs, str("burnin.run.profile", verdict.Run.Profile))
	}
	return attrs
}
