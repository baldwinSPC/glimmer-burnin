package nodetelemetry

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/baldwinSPC/glimmer-burnin/pkg/contract"
)

// Every field that publishes a window aggregate names a registered contract
// metric whose Aggregation folds windows the same way the sampler folds
// samples. A field whose metric is missing would publish a name a segmented
// soak refuses to gate; one whose aggregation disagrees would sum a peak.
func TestFieldMetricsAreRegistered(t *testing.T) {
	want := map[Fold]contract.Aggregation{FoldMax: contract.AggMax, FoldMin: contract.AggMin, FoldIncrease: contract.AggSum}
	metrics := map[string]string{}
	for _, f := range Fields() {
		if f.Fold == FoldNone {
			continue
		}
		m, ok := contract.Lookup(f.Metric)
		if !ok {
			t.Errorf("field %s publishes %s, which pkg/contract does not register", f.Name, f.Metric)
			continue
		}
		if m.Aggregation != want[f.Fold] {
			t.Errorf("field %s folds %s but %s aggregates %s", f.Name, f.Fold, f.Metric, m.Aggregation)
		}
		if prev, dup := metrics[f.Metric]; dup {
			t.Errorf("fields %s and %s both publish %s", prev, f.Name, f.Metric)
		}
		metrics[f.Metric] = f.Name
	}
	for _, name := range contract.NodeTelemetryMetrics() {
		if name == "nodeTelemetrySamples" || name == "nodeTelemetryUnreadable" || name == "nodeTelemetryAbsent" {
			continue // the window's own heartbeat, failed-read count and absent-field count
		}
		if name == "nodeUncleanStops" {
			continue // the node agent's boot record, not a sampler field (pkg/nodeagent/boots.go)
		}
		if _, ok := metrics[name]; !ok {
			t.Errorf("contract registers %s but no node-telemetry field publishes it", name)
		}
	}
}

func TestEveryFieldHasACollector(t *testing.T) {
	have := map[string]bool{}
	for _, c := range Collectors() {
		have[c.Name()] = true
	}
	for _, f := range Fields() {
		if !have[f.Source] {
			t.Errorf("field %s: no collector named %q is registered", f.Name, f.Source)
		}
	}
}

func TestFieldValidation(t *testing.T) {
	bad := []Field{
		{Name: "nodot", Source: "nodot", Kind: Gauge, Help: "x"},
		{Name: "cpu.x", Source: "edac", Kind: Gauge, Help: "x"},
		{Name: "cpu.x", Source: "cpu", Kind: Gauge, Fold: FoldIncrease, Metric: "m", Help: "x"},
		{Name: "cpu.x", Source: "cpu", Kind: Counter, Fold: FoldMax, Metric: "m", Help: "x"},
		{Name: "cpu.x", Source: "cpu", Kind: Gauge, Fold: FoldMax, Help: "x"},
		{Name: "cpu.x", Source: "cpu", Kind: Gauge, Metric: "m", Help: "x"},
		{Name: "cpu.x", Source: "cpu", Kind: Gauge},
		{Name: "averyverylongsource.x", Source: "averyverylongsource.x.y", Kind: Gauge, Help: "x"},
	}
	for _, f := range bad {
		if f.validate() == nil {
			t.Errorf("%+v validated", f)
		}
	}
}

// fakeCollector reads nothing; it replays a script, one step per sample.
type fakeCollector struct {
	name  string
	steps []func(*Sample)
	i     int
}

func (f *fakeCollector) Name() string { return f.name }
func (f *fakeCollector) Collect(_ context.Context, _ Env, s *Sample) {
	if f.i < len(f.steps) {
		f.steps[f.i](s)
	}
	f.i++
}

func TestWindowFoldsAndNeverZeroFills(t *testing.T) {
	clock := time.Unix(1000, 0)
	fc := &fakeCollector{name: "edac", steps: []func(*Sample){
		func(s *Sample) {
			s.Set("edac.correctedErrors", "0", 10)
			s.Set("cpu.packageTempC", "0", 50)
			s.Absent("nvme.compositeTempC", "", "no NVMe controller has an nvme hwmon device")
		},
		func(s *Sample) {
			s.Set("edac.correctedErrors", "0", 12)
			s.Set("cpu.packageTempC", "0", 71.5)
			s.Absent("nvme.compositeTempC", "", "no NVMe controller has an nvme hwmon device")
		},
		func(s *Sample) {
			s.Set("edac.correctedErrors", "0", 1) // reset: 1 new since
			s.Set("cpu.packageTempC", "0", 60)
			s.Absent("nvme.compositeTempC", "", "no NVMe controller has an nvme hwmon device")
		},
	}}
	s := New(Options{Interval: time.Second, Collectors: []Collector{fc}, Now: func() time.Time { clock = clock.Add(time.Second); return clock }})
	var buf bytes.Buffer
	w := s.Open("thermal-soak", 1, &buf)
	for i := 0; i < 3; i++ {
		s.Sample(context.Background())
	}
	agg := s.Close(w)
	if got := agg.Metrics["nodeEdacCorrectedErrors"]; got != "3" {
		t.Errorf("nodeEdacCorrectedErrors = %q, want 3 (2, then 1 after the reset)", got)
	}
	if got := agg.Metrics["nodeCpuPackageTempC"]; got != "71.5" {
		t.Errorf("nodeCpuPackageTempC = %q, want 71.5", got)
	}
	if got := agg.Metrics["nodeNvmeTempC"]; got != NotAvailable {
		t.Errorf("nodeNvmeTempC = %q, want n/a", got)
	}
	if r := agg.Reasons["nodeNvmeTempC"]; !strings.Contains(r, "no NVMe controller") {
		t.Errorf("nodeNvmeTempC reason = %q", r)
	}
	if agg.Samples != 3 || agg.Unreadable != 0 || agg.Absent != 1 {
		t.Errorf("samples=%d unreadable=%d absent=%d, want 3, 0 failed reads and 1 absent field", agg.Samples, agg.Unreadable, agg.Absent)
	}
	lines := strings.Split(strings.TrimSpace(buf.String()), "\n")
	if len(lines) != 5 {
		t.Fatalf("want header + 3 samples + summary, got %d lines:\n%s", len(lines), buf.String())
	}
	var h header
	if err := json.Unmarshal([]byte(lines[0]), &h); err != nil || h.Schema != SchemaName || h.Version != SchemaVersion {
		t.Errorf("header %s: %v", lines[0], err)
	}
	for _, l := range lines[1:4] {
		if strings.Contains(l, "nvme") {
			t.Errorf("an unreadable field was written into a record: %s", l)
		}
		if !strings.Contains(l, `"omitted":`) {
			t.Errorf("record does not count its omitted fields: %s", l)
		}
	}
	if !strings.Contains(lines[4], `"summary"`) {
		t.Errorf("last line is not the summary: %s", lines[4])
	}
	if again := s.Close(w); again.Metrics["nodeEdacCorrectedErrors"] != "3" {
		t.Error("a second Close changed the aggregates")
	}
}

func TestPanickingCollectorIsUnreadableNotFatal(t *testing.T) {
	s := New(Options{Collectors: []Collector{panicky{}}})
	w := s.Open("x", 1, nil)
	s.Sample(context.Background())
	agg := s.Close(w)
	// A panic is a failed read, not a source the node lacks: the metric is
	// omitted, so no gate can set it aside as n/a.
	if v, ok := agg.Metrics["nodeEdacCorrectedErrors"]; ok || !strings.Contains(agg.Reasons["nodeEdacCorrectedErrors"], "panicked") {
		t.Errorf("got %q (present %v) / %q", v, ok, agg.Reasons["nodeEdacCorrectedErrors"])
	}
}

type panicky struct{}

func (panicky) Name() string                          { return "edac" }
func (panicky) Collect(context.Context, Env, *Sample) { panic("boom") }
