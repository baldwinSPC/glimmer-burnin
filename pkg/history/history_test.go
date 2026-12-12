package history

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/baldwinSPC/glimmer-burnin/pkg/contract"
)

func ts(s string) time.Time {
	t, err := time.Parse(time.RFC3339, s)
	if err != nil {
		panic(err)
	}
	return t
}

// verdict builds a terminal envelope for one run over the given nodes. outcome
// maps node to the phase of its one test; metrics are attached to every node.
func verdict(uid, phase, sent string, outcome map[string]string, metric string, vals map[string]string) *contract.Envelope {
	at := ts(sent)
	e := &contract.Envelope{
		Version:     contract.Version,
		DeliveryID:  contract.NewDeliveryID(uid, contract.ReasonPhaseChanged, phase),
		Reason:      contract.ReasonPhaseChanged,
		SentAt:      at,
		Run:         contract.RunRef{Namespace: "ns", Name: "run-" + uid, UID: uid},
		Phase:       phase,
		Fingerprint: map[string]string{},
	}
	for n, ph := range outcome {
		start := at.Add(-time.Hour)
		r := contract.TestResult{Name: "gemm", Kind: "Gemm", Scope: "Node", Phase: ph, Nodes: []string{n}, StartedAt: &start, FinishedAt: &at}
		if v, ok := vals[n]; ok {
			r.Metrics = map[string]string{metric: v, "driverVersion": "abc"}
		}
		if ph == "Failed" {
			r.Violations = []contract.Violation{{Metric: metric, Cause: "Measurement", Kind: "Below"}}
		}
		e.Results = append(e.Results, r)
		model := "h100"
		if strings.HasPrefix(n, "b") {
			model = "mi300"
		}
		e.Fingerprint[n] = "kernel=6.1 model=" + model
	}
	return e
}

func TestAppendDedupesAndPartitionsByMonth(t *testing.T) {
	s := Open(t.TempDir())
	jan := verdict("a", "Passed", "2026-01-15T10:00:00Z", map[string]string{"n1": "Passed"}, "tflops", nil)
	feb := verdict("b", "Passed", "2026-02-03T10:00:00Z", map[string]string{"n1": "Passed"}, "tflops", nil)

	res, err := s.Append([]*contract.Envelope{jan, feb})
	if err != nil || res.Added != 2 {
		t.Fatalf("Append = %+v, %v", res, err)
	}
	res, err = s.Append([]*contract.Envelope{jan})
	if err != nil || res.Added != 0 || res.Duplicates != 1 {
		t.Fatalf("re-append = %+v, %v; want one duplicate", res, err)
	}
	for _, m := range []string{"2026-01", "2026-02"} {
		if _, err := os.Stat(filepath.Join(s.dir, "data", m+".jsonl")); err != nil {
			t.Errorf("partition %s missing: %v", m, err)
		}
	}

	// Range reads skip partitions outside the range entirely.
	var got []string
	_ = s.Scan(ts("2026-02-01T00:00:00Z"), time.Time{}, func(e *contract.Envelope) error { got = append(got, e.Run.UID); return nil })
	if fmt.Sprint(got) != "[b]" {
		t.Errorf("Scan since Feb = %v, want [b]", got)
	}
}

func TestScanDeduplicatesWhenIndexWasLost(t *testing.T) {
	s := Open(t.TempDir())
	e := verdict("a", "Passed", "2026-01-15T10:00:00Z", map[string]string{"n1": "Passed"}, "tflops", nil)
	if _, err := s.Append([]*contract.Envelope{e}); err != nil {
		t.Fatal(err)
	}
	// A crash between the data write and the index write leaves data the index
	// does not know; the next ingest stores it again.
	if err := os.Remove(filepath.Join(s.dir, indexFile)); err != nil {
		t.Fatal(err)
	}
	if res, _ := s.Append([]*contract.Envelope{e}); res.Added != 1 {
		t.Fatalf("expected the lost-index envelope to be stored again, got %+v", res)
	}
	n := 0
	_ = s.Scan(time.Time{}, time.Time{}, func(*contract.Envelope) error { n++; return nil })
	if n != 1 {
		t.Errorf("Scan returned %d copies, want 1", n)
	}
}

func TestScanOfMissingStoreIsAnError(t *testing.T) {
	err := Open(filepath.Join(t.TempDir(), "typo")).Scan(time.Time{}, time.Time{}, func(*contract.Envelope) error { return nil })
	if err == nil {
		t.Fatal("a missing store must not read as empty history")
	}
}

func TestAppendStoresNothingWhenAnyEnvelopeIsInvalid(t *testing.T) {
	s := Open(t.TempDir())
	good := verdict("a", "Passed", "2026-01-15T10:00:00Z", map[string]string{"n1": "Passed"}, "tflops", nil)
	bad := verdict("b", "Passed", "2026-01-15T10:00:00Z", map[string]string{"n1": "Passed"}, "tflops", nil)
	bad.Version = "other"
	if _, err := s.Append([]*contract.Envelope{good, bad}); err == nil {
		t.Fatal("want an error")
	}
	if _, err := os.Stat(filepath.Join(s.dir, "data")); err == nil {
		t.Error("a partial ingest left data behind")
	}
}

func TestDecodeRefusesUnknownFieldsAndAcceptsAllShapes(t *testing.T) {
	e := verdict("a", "Passed", "2026-01-15T10:00:00Z", map[string]string{"n1": "Passed"}, "tflops", nil)
	one, _ := json.Marshal(e)
	for name, doc := range map[string]string{
		"single": string(one),
		"array":  "[" + string(one) + "]",
		"lines":  string(one) + "\n" + string(one) + "\n",
	} {
		got, err := Decode([]byte(doc))
		if err != nil || len(got) == 0 {
			t.Errorf("%s: %v (%d)", name, err, len(got))
		}
	}
	if _, err := Decode([]byte(`{"version":"` + contract.Version + `","somethingNew":1}`)); err == nil {
		t.Error("an unknown field must be refused, not dropped")
	}
	if _, err := Decode([]byte(`{"hello":"world"}`)); err == nil {
		t.Error("JSON that is not an envelope must be refused")
	}
}

func TestDeriveReadsOnlyTerminalVerdicts(t *testing.T) {
	final := verdict("a", "Passed", "2026-01-15T10:00:00Z", map[string]string{"n1": "Passed"}, "tflops", map[string]string{"n1": "900"})
	checkpoint := verdict("a", "Running", "2026-01-15T09:00:00Z", map[string]string{"n1": "Passed"}, "tflops", map[string]string{"n1": "100"})
	checkpoint.Reason = contract.ReasonCheckpoint

	points, runs := Derive([]*contract.Envelope{checkpoint, final})
	if len(points) != 1 || points[0].Value != 900 || points[0].Model != "h100" {
		t.Fatalf("points = %+v; want the one terminal reading", points)
	}
	if len(runs) != 1 || runs[0].Outcome != OutcomePassed || runs[0].Seconds != 3600 {
		t.Fatalf("runs = %+v", runs)
	}
}

func TestDeriveOutcomesNeverInventAPass(t *testing.T) {
	cases := []struct {
		name, runPhase, testPhase, want string
	}{
		{"passed", "Passed", "Passed", OutcomePassed},
		{"failed", "Failed", "Failed", OutcomeFailed},
		{"errored", "Failed", "Error", OutcomeError},
		{"skipped only", "Skipped", "Skipped", OutcomeUnjudged},
		{"cancelled after a pass", "Cancelled", "Passed", OutcomeUnjudged},
		{"error run after a pass", "Error", "Passed", OutcomeUnjudged},
		{"cancelled after a fail", "Cancelled", "Failed", OutcomeFailed},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			e := verdict("u", c.runPhase, "2026-01-15T10:00:00Z", map[string]string{"n1": c.testPhase}, "tflops", nil)
			_, runs := Derive([]*contract.Envelope{e})
			if len(runs) != 1 || runs[0].Outcome != c.want {
				t.Fatalf("got %+v, want %s", runs, c.want)
			}
		})
	}
}

func TestDeriveAttributesGroupMetricsToEveryNodeAndSkipsLabels(t *testing.T) {
	e := verdict("g", "Passed", "2026-01-15T10:00:00Z", nil, "", nil)
	e.Results = []contract.TestResult{{Name: "nccl", Kind: "Nccl", Scope: "Group", Phase: "Passed", Nodes: []string{"n1", "n2"},
		Metrics: map[string]string{"allReduceBusBandwidthGBs": "350.5", "driverVersion": "r550-beta"}}}
	points, runs := Derive([]*contract.Envelope{e})
	nodes := map[string]bool{}
	for _, p := range points {
		nodes[p.Node] = true
		if p.Metric == "driverVersion" {
			t.Errorf("label-valued metric was plotted: %+v", p)
		}
	}
	if !nodes["n1"] || !nodes["n2"] || len(runs) != 2 {
		t.Errorf("nodes = %v, runs = %d", nodes, len(runs))
	}
}

func TestSummariseRates(t *testing.T) {
	var envs []*contract.Envelope
	add := func(uid, phase, when string, o map[string]string) {
		envs = append(envs, verdict(uid, phase, when, o, "tflops", nil))
	}
	// h100 nodes a1,a2: a1 fails twice then passes; a2 passes.
	add("1", "Failed", "2026-01-10T00:00:00Z", map[string]string{"a1": "Failed", "a2": "Passed"})
	add("2", "Failed", "2026-01-12T00:00:00Z", map[string]string{"a1": "Failed"})
	add("3", "Passed", "2026-02-01T00:00:00Z", map[string]string{"a1": "Passed"})
	// mi300 node b1 errored, which is not a failure.
	add("4", "Error", "2026-02-02T00:00:00Z", map[string]string{"b1": "Error"})
	// A baseline pass certifies nothing.
	base := verdict("5", "Passed", "2026-02-03T00:00:00Z", map[string]string{"a2": "Passed"}, "tflops", nil)
	base.Baseline = true
	envs = append(envs, base)

	points, runs := Derive(envs)
	f := Summarise(points, runs)

	got := map[string]ModelStat{}
	for _, m := range f.Models {
		got[m.Model] = m
	}
	h := got["h100"]
	if h.Passed != 2 || h.Failed != 2 || h.PassRate != 0.5 {
		t.Errorf("h100 = %+v, want 2 passed 2 failed rate 0.5", h)
	}
	if f.BaselineRuns != 1 {
		t.Errorf("BaselineRuns = %d, want 1", f.BaselineRuns)
	}
	m := got["mi300"]
	if m.Errored != 1 || m.PassRate != -1 {
		t.Errorf("mi300 = %+v, want an errored run and no rate", m)
	}
	// a1 first seen 01-10, first passed 02-01; a2 passed at first sight.
	if want := (22 * 24 * time.Hour).Seconds() / 2; h.MedianAcceptSeconds != want {
		t.Errorf("median accept = %v, want %v", h.MedianAcceptSeconds, want)
	}
	if len(f.Offenders) != 1 || f.Offenders[0].Node != "a1" || f.Offenders[0].Failures != 2 || f.Offenders[0].Metrics[0] != "tflops" {
		t.Errorf("offenders = %+v", f.Offenders)
	}
	if len(f.Monthly["h100"]) != 2 {
		t.Errorf("monthly = %+v", f.Monthly)
	}
}

func TestOutliersNeedASpreadAndEnoughNodes(t *testing.T) {
	mk := func(vals map[string]float64) []Point {
		var ps []Point
		for n, v := range vals {
			ps = append(ps, Point{Time: ts("2026-01-01T00:00:00Z"), Node: n, Model: "h100", Metric: "tflops", Value: v})
		}
		return ps
	}
	got := outliers(mk(map[string]float64{"a": 100, "b": 101, "c": 99, "d": 100.5, "e": 60}))
	if len(got) != 1 || got[0].Node != "e" || got[0].Score >= 0 {
		t.Errorf("outliers = %+v, want only e, low", got)
	}
	if got := outliers(mk(map[string]float64{"a": 100, "b": 100, "c": 100, "d": 100, "e": 60})); len(got) != 0 {
		t.Errorf("zero MAD flagged %+v; there is no spread to measure against", got)
	}
	if got := outliers(mk(map[string]float64{"a": 100, "b": 101, "e": 60})); len(got) != 0 {
		t.Errorf("3 nodes flagged %+v", got)
	}
}

func TestFilter(t *testing.T) {
	ps := []Point{
		{Time: ts("2026-01-01T00:00:00Z"), Node: "a", Model: "h100", Metric: "x"},
		{Time: ts("2026-02-01T00:00:00Z"), Node: "b", Model: "", Metric: "y"},
	}
	if got := (Filter{Model: UnknownModel}).Points(ps); len(got) != 1 || got[0].Node != "b" {
		t.Errorf("unknown model filter = %+v", got)
	}
	if got := (Filter{Since: ts("2026-01-15T00:00:00Z")}).Points(ps); len(got) != 1 || got[0].Node != "b" {
		t.Errorf("since filter = %+v", got)
	}
	if got := (Filter{Node: "a", Metric: "x"}).Points(ps); len(got) != 1 {
		t.Errorf("node+metric filter = %+v", got)
	}
}

func TestDashboardIsSelfContainedAndEscapes(t *testing.T) {
	envs := []*contract.Envelope{
		verdict("1", "Passed", "2026-01-10T00:00:00Z", map[string]string{"a1": "Passed"}, "tflops", nil),
		verdict("2", "Failed", "2026-02-10T00:00:00Z", map[string]string{"a1": "Failed"}, "tflops", nil),
	}
	envs[0].Fingerprint["a1"] = "model=<script>alert(1)</script>"
	p, r := Derive(envs)
	var buf bytes.Buffer
	if err := Dashboard(&buf, Summarise(p, r), ts("2026-03-01T00:00:00Z")); err != nil {
		t.Fatal(err)
	}
	out := buf.String()
	for _, want := range []string{"<svg", "Pass rate by model", "Repeat offenders", "&lt;script&gt;"} {
		if !strings.Contains(out, want) {
			t.Errorf("dashboard lacks %q", want)
		}
	}
	if strings.Contains(out, "<script") || strings.Contains(out, "http://") || strings.Contains(out, "https://") {
		t.Error("dashboard must carry no scripts and fetch nothing")
	}
}

func TestDashboardOfEmptyFleetRenders(t *testing.T) {
	var buf bytes.Buffer
	if err := Dashboard(&buf, Summarise(nil, nil), time.Now()); err != nil || !strings.Contains(buf.String(), "No finished runs") {
		t.Fatalf("err=%v", err)
	}
}

func TestModelPrefersProbedAcceleratorModels(t *testing.T) {
	probe := func(models string) *contract.Envelope {
		e := verdict("p", "Passed", "2026-01-15T10:00:00Z", map[string]string{"a1": "Passed"}, "tflops", map[string]string{"a1": "1"})
		e.Results = append(e.Results, contract.TestResult{Name: "fp", Kind: "Probe", Scope: "Node", Phase: "Passed",
			Nodes: []string{"a1"}, Metrics: map[string]string{"acceleratorModels": models}})
		return e
	}
	cases := map[string]string{
		"H100-SXM5,H100-SXM5": "H100-SXM5",
		"MI300X,H100,MI300X":  "H100+MI300X",
		"unknown,H100":        "H100",
		"unknown,unknown":     "h100", // nothing probed: fall back to model= in the fingerprint
	}
	for in, want := range cases {
		p, r := Derive([]*contract.Envelope{probe(in)})
		if r[0].Model != want || p[0].Model != want {
			t.Errorf("%q: run model %q point model %q, want %q", in, r[0].Model, p[0].Model, want)
		}
	}
	// No probe at all: the fingerprint token.
	if _, r := Derive([]*contract.Envelope{verdict("q", "Passed", "2026-01-15T10:00:00Z", map[string]string{"a1": "Passed"}, "tflops", nil)}); r[0].Model != "h100" {
		t.Errorf("fallback model = %q", r[0].Model)
	}
}
