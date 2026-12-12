package localrun

import (
	"bytes"
	"context"
	"io"
	"strings"
	"testing"
	"time"

	api "github.com/baldwinSPC/glimmer-burnin/api/v1alpha1"
	"github.com/baldwinSPC/glimmer-burnin/pkg/nodetelemetry"
)

// edacScript is a node whose corrected-error counter rises by one per sample.
type edacScript struct{ n float64 }

func (*edacScript) Name() string { return "edac" }
func (e *edacScript) Collect(_ context.Context, _ nodetelemetry.Env, s *nodetelemetry.Sample) {
	e.n++
	s.Set("edac.correctedErrors", "0", e.n)
	s.Unread("nvme.compositeTempC", "", "no NVMe controller on this node")
}

// samplingRuntime takes node samples while "the container runs", as the
// sampler's own goroutine would.
type samplingRuntime struct {
	fakeRuntime
	s       *nodetelemetry.Sampler
	samples int
}

func (r *samplingRuntime) Run(ctx context.Context, spec RunSpec) (Execution, error) {
	for i := 0; i < r.samples; i++ {
		r.s.Sample(ctx)
	}
	return r.fakeRuntime.Run(ctx, spec)
}

type bufCloser struct{ *bytes.Buffer }

func (bufCloser) Close() error { return nil }

func runWithNode(t *testing.T, th []api.Threshold, stdout string, samples int) (TestResult, string) {
	t.Helper()
	s := nodetelemetry.New(nodetelemetry.Options{Collectors: []nodetelemetry.Collector{&edacScript{}}})
	var buf bytes.Buffer
	rt := &samplingRuntime{fakeRuntime: fakeRuntime{steps: []Execution{exits(0, stdout)}}, s: s, samples: samples}
	nt := &NodeTelemetry{Sampler: s, Open: func(test string, attempt int32) (io.WriteCloser, error) {
		return bufCloser{&buf}, nil
	}}
	clock := time.Date(2026, 12, 11, 0, 0, 0, 0, time.UTC)
	rep, err := RunWithOptions(context.Background(), onePlan(PlannedTest{Name: "mem", Required: true, Spec: testSpec(th...)}, 0),
		rt, Hooks{}, Options{NodeTelemetry: nt, Clock: func() time.Time { clock = clock.Add(time.Second); return clock }})
	if err != nil {
		t.Fatal(err)
	}
	return rep.Results[0], buf.String()
}

// The verdict reads the node's window: corrected DRAM errors that rose while
// the test ran fail a gate on them, attributed to the test whose window they
// fell in, and the series is filed.
func TestNodeTelemetryGatesTheTestWhoseWindowItFellIn(t *testing.T) {
	th := []api.Threshold{{Metric: "nodeEdacCorrectedErrors", Comparison: api.EQ, Value: "0"}}
	res, series := runWithNode(t, th, "tflops=100\n", 3)
	if res.Phase != api.RunFailed {
		t.Fatalf("phase = %s (%s), want Failed on 2 corrected errors in the window", res.Phase, res.Message)
	}
	if got := res.Metrics["nodeEdacCorrectedErrors"]; got != "2" {
		t.Errorf("nodeEdacCorrectedErrors = %q, want 2", got)
	}
	if res.Metrics["tflops"] != "100" {
		t.Error("the runner's own metrics were lost")
	}
	if _, ok := res.Metrics["nodeNvmeTempC"]; ok {
		t.Error("an unreadable node field reached the metrics as a value")
	}
	found := false
	for _, u := range res.Unmeasurable {
		found = found || u == "nodeNvmeTempC"
	}
	if !found {
		t.Errorf("nodeNvmeTempC not unmeasurable: %v", res.Unmeasurable)
	}
	if !strings.HasPrefix(series, `{"schema":"glimmer.node-telemetry"`) || !strings.Contains(series, `"summary"`) {
		t.Errorf("series not filed:\n%s", series)
	}
}

// A runner that reported nothing is unmeasured; node readings must not make
// it look as if it said something.
func TestNodeTelemetryDoesNotSpeakForASilentRunner(t *testing.T) {
	th := []api.Threshold{{Metric: "tflops", Comparison: api.GTE, Value: "1"}}
	res, _ := runWithNode(t, th, "", 3)
	if res.Phase != api.RunError {
		t.Errorf("phase = %s, want Error for a runner that reported nothing", res.Phase)
	}
	if _, ok := res.Metrics["nodeEdacCorrectedErrors"]; ok {
		t.Error("node metrics were merged into a silent runner's result")
	}
}

// One sample in a window has no increase to measure.
func TestNodeTelemetryOneSampleIsUnmeasurable(t *testing.T) {
	th := []api.Threshold{{Metric: "nodeEdacCorrectedErrors", Comparison: api.EQ, Value: "0"}}
	res, _ := runWithNode(t, th, "tflops=100\n", 1)
	// One sample is no increase to measure: the gate's metric is n/a, and a
	// Required gate fails closed on it.
	if res.Phase != api.RunFailed {
		t.Errorf("one sample: phase = %s, want Failed (fail-closed on n/a)", res.Phase)
	}
	th[0].Applicability = api.RequiredIfMeasurable
	res, _ = runWithNode(t, th, "tflops=100\n", 1)
	if res.Phase != api.RunPassed {
		t.Errorf("one sample, RequiredIfMeasurable: phase = %s (%s), want Passed", res.Phase, res.Message)
	}
}
