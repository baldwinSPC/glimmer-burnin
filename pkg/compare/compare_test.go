package compare

import (
	"math"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/baldwinSPC/glimmer-burnin/pkg/contract"
)

const gb10 = "kernel=6.11.0-1014-nvidia os=Ubuntu 24.04.3 LTS arch=arm64 accelerator=nvidia:0x2e12"

func run(node, fp, uid, phase string, metrics map[string]float64) *contract.Envelope {
	m := map[string]string{"gpuName": "NVIDIA GB10"}
	for k, v := range metrics {
		m[k] = strconv.FormatFloat(v, 'f', -1, 64)
	}
	return &contract.Envelope{
		Reason: contract.ReasonPhaseChanged, Phase: "Passed",
		Run:         contract.RunRef{Namespace: "local", Name: node, UID: uid},
		Fingerprint: map[string]string{node: fp},
		Results:     []contract.TestResult{{Name: "fabric", Kind: "ib-write-bw", Phase: phase, Metrics: m}},
	}
}

func side(t *testing.T, envs ...*contract.Envelope) *Side {
	t.Helper()
	s, err := Collect(envs)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// Five replicates at 97.50 ± 0.01 — the fabric-soak spread measured on the
// Sparks — promote to an enforceable baseline.
func baseline(t *testing.T) *Baseline {
	t.Helper()
	var envs []*contract.Envelope
	for i, v := range []float64{97.49, 97.50, 97.51, 97.50, 97.50} {
		envs = append(envs, run("spark-043a", gb10, "r"+strconv.Itoa(i), "Passed",
			map[string]float64{"bandwidthGbps": v, "xidEvents": 0}))
	}
	b, err := Promote("gb10-fabric", side(t, envs...), nil, time.Unix(0, 0))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

var opts = Options{DefaultTolerance: 0.02, Alpha: 0.05, Enforce: true}

func outcomeOf(rs []Result, key string) Result {
	for _, r := range rs {
		if r.Key == key {
			return r
		}
	}
	return Result{}
}

func TestPromotionRecordsTheReplicateSpread(t *testing.T) {
	b := baseline(t)
	m := b.Metrics["fabric/bandwidthGbps"]
	if m.N != 5 || !m.Enforceable || m.SD == nil || m.Mean != 97.5 {
		t.Errorf("baseline metric = %+v", m)
	}
	if _, ok := b.Metrics["fabric/gpuName"]; ok {
		t.Error("a label was promoted as a quantity")
	}
}

func TestAHalvedLinkIsARegressionAndANormalRunMatches(t *testing.T) {
	b := baseline(t)
	bad := side(t, run("spark-043a", gb10, "now", "Passed", map[string]float64{"bandwidthGbps": 48.9, "xidEvents": 0}))
	rs, err := AgainstBaseline(bad, b, opts)
	if err != nil {
		t.Fatal(err)
	}
	if r := outcomeOf(rs, "fabric/bandwidthGbps"); r.Outcome != Regression || !r.Enforced {
		t.Errorf("48.9 against 97.5: %+v", r)
	}
	if r := outcomeOf(rs, "fabric/xidEvents"); r.Outcome != Match {
		t.Errorf("a counter that stayed at zero should MATCH, got %+v", r)
	}

	ok := side(t, run("spark-043a", gb10, "now", "Passed", map[string]float64{"bandwidthGbps": 97.49}))
	rs, _ = AgainstBaseline(ok, b, opts)
	if r := outcomeOf(rs, "fabric/bandwidthGbps"); r.Outcome != Match {
		t.Errorf("97.49: %+v", r)
	}
}

// Beyond the tolerance but inside the prediction interval is not a
// regression: the baseline's own spread says it could be noise.
func TestBeyondToleranceButInsideTheIntervalIsNotSignificant(t *testing.T) {
	var envs []*contract.Envelope
	for i, v := range []float64{90, 100, 110, 95, 105} {
		envs = append(envs, run("n", gb10, "r"+strconv.Itoa(i), "Passed", map[string]float64{"bandwidthGbps": v}))
	}
	b, _ := Promote("wide", side(t, envs...), nil, time.Unix(0, 0))
	rs, _ := AgainstBaseline(side(t, run("n", gb10, "now", "Passed", map[string]float64{"bandwidthGbps": 92})), b, opts)
	if r := outcomeOf(rs, "fabric/bandwidthGbps"); r.Outcome != NoSignificantDifference {
		t.Errorf("92 against 100±7.9: %+v", r)
	}
}

func TestSetupProblemsAreNeverVerdictsAboutThePart(t *testing.T) {
	b := baseline(t)
	newKernel := "kernel=6.14.0 os=Ubuntu 24.04.3 LTS arch=arm64 accelerator=nvidia:0x2e12"
	rs, _ := AgainstBaseline(side(t, run("spark-043a", newKernel, "now", "Passed", map[string]float64{"bandwidthGbps": 40})), b, opts)
	if r := outcomeOf(rs, "fabric/bandwidthGbps"); r.Outcome != NotComparable || r.Cause != "fingerprint differs: kernel" {
		t.Errorf("kernel change: %+v", r)
	}
	rs, _ = AgainstBaseline(side(t, run("spark-043a", gb10, "now", "Error", map[string]float64{"bandwidthGbps": 1})), b, opts)
	if r := outcomeOf(rs, "fabric/bandwidthGbps"); r.Outcome != UnusableInput {
		t.Errorf("errored run: %+v", r)
	}
	b1, _ := Promote("one", side(t, run("spark-043a", gb10, "a", "Passed", map[string]float64{"bandwidthGbps": 97.5})), nil, time.Unix(0, 0))
	rs, _ = AgainstBaseline(side(t, run("spark-043a", gb10, "now", "Passed", map[string]float64{"bandwidthGbps": 40})), b1, opts)
	if r := outcomeOf(rs, "fabric/bandwidthGbps"); r.Outcome != InsufficientPrecision {
		t.Errorf("one-replicate baseline: %+v", r)
	}
}

func TestPromotionRefusesMixedConfigurations(t *testing.T) {
	s := side(t,
		run("n", gb10, "a", "Passed", map[string]float64{"bandwidthGbps": 97.5}),
		run("n", "kernel=6.14.0 os=Ubuntu 24.04.3 LTS arch=arm64 accelerator=nvidia:0x2e12", "b", "Passed", map[string]float64{"bandwidthGbps": 97.4}))
	if _, err := Promote("mixed", s, nil, time.Unix(0, 0)); err == nil {
		t.Error("promoted runs on two kernels as one baseline")
	}
}

func TestSymmetryBetweenTwoNodes(t *testing.T) {
	var a, b []*contract.Envelope
	for i := 0; i < 5; i++ {
		v := 97.5 + float64(i%2)*0.01
		a = append(a, run("spark-043a", gb10, "a"+strconv.Itoa(i), "Passed", map[string]float64{"bandwidthGbps": v}))
		b = append(b, run("spark-85a9", gb10, "b"+strconv.Itoa(i), "Passed", map[string]float64{"bandwidthGbps": v - 12}))
	}
	rs := Symmetry(side(t, b...), side(t, a...), Options{DefaultTolerance: 0.02, Alpha: 0.05})
	if r := outcomeOf(rs, "fabric/bandwidthGbps"); r.Outcome != Regression || r.Method != "welch_diff" {
		t.Errorf("a node 12 Gb/s slower: %+v", r)
	}
	rs = Symmetry(side(t, a...), side(t, a...), Options{DefaultTolerance: 0.02, Alpha: 0.05})
	if r := outcomeOf(rs, "fabric/bandwidthGbps"); r.Outcome != Match {
		t.Errorf("identical nodes: %+v", r)
	}
}

func TestFingerprintFieldsKeepSpacesInValues(t *testing.T) {
	f := FingerprintFields(gb10)
	if f["os"] != "Ubuntu 24.04.3 LTS" || f["kernel"] != "6.11.0-1014-nvidia" || f["accelerator"] != "nvidia:0x2e12" {
		t.Errorf("fields = %v", f)
	}
	op := FingerprintFields("kernel=6.11 nvidia.com/gpu.product=NVIDIA GB10")
	if op["nvidia.com/gpu.product"] != "NVIDIA GB10" {
		t.Errorf("operator-style key: %v", op)
	}
}

func withIdentity(e *contract.Envelope, digests string) *contract.Envelope {
	e.Results = append(e.Results, contract.TestResult{Name: "identity", Kind: "fingerprint-probe", Phase: "Passed",
		Metrics: map[string]string{"nvmeSerialDigests": digests, "nvmeCount": "1"}})
	return e
}

// #540: the same drive reported by two nodes is one machine seen twice, or a
// cloned image, and is said before anything else.
func TestTwoNodesSharingADriveAreFlagged(t *testing.T) {
	a := side(t, withIdentity(run("spark-043a", gb10, "a", "Passed", map[string]float64{"bandwidthGbps": 97.5}), "aaaa1111bbbb2222"))
	b := side(t, withIdentity(run("spark-85a9", gb10, "b", "Passed", map[string]float64{"bandwidthGbps": 97.5}), "cccc3333dddd4444,aaaa1111bbbb2222"))
	r := outcomeOf(Symmetry(a, b, opts), "identity")
	if r.Outcome != NotComparable || !strings.Contains(r.Cause, "aaaa1111bbbb2222") {
		t.Errorf("shared drive: %+v", r)
	}
	c := side(t, withIdentity(run("spark-85a9", gb10, "c", "Passed", map[string]float64{"bandwidthGbps": 97.5}), "cccc3333dddd4444"))
	if r := outcomeOf(Symmetry(a, c, opts), "identity"); r.Outcome != "" {
		t.Errorf("distinct drives flagged: %+v", r)
	}
	if _, ok := a.Metrics["identity/nvmeSerialDigests"]; ok {
		t.Error("an identity label was collected as a quantity")
	}
}

// counterRun builds a run with one result per test, each reporting the same
// metric at its own value.
func counterRun(uid string, metric string, vals map[string]float64) *contract.Envelope {
	e := &contract.Envelope{
		Reason: contract.ReasonPhaseChanged, Phase: "Passed",
		Run:         contract.RunRef{Namespace: "local", Name: "n", UID: uid},
		Fingerprint: map[string]string{"n": gb10},
	}
	for test, v := range vals {
		e.Results = append(e.Results, contract.TestResult{Name: test, Kind: "k", Phase: "Passed",
			Metrics: map[string]string{metric: strconv.FormatFloat(v, 'f', -1, 64)}})
	}
	return e
}

func zeroBaseline(t *testing.T, metric string, replicates int) *Baseline {
	t.Helper()
	var envs []*contract.Envelope
	for i := 0; i < replicates; i++ {
		envs = append(envs, counterRun("r"+strconv.Itoa(i), metric, map[string]float64{"soak": 0}))
	}
	b, err := Promote("zero", side(t, envs...), nil, time.Unix(0, 0))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// A fault counter reads zero on healthy hardware, so 0 -> 5 is the signal the
// comparison exists to catch, and 0 -> 0 is not a change.
func TestAFaultCounterRisingFromZeroIsAnEnforceableRegression(t *testing.T) {
	for _, metric := range []string{"xidEvents", "eccErrors", "miscompares", "remappedRows"} {
		b := zeroBaseline(t, metric, 5)
		if m := b.Metrics["soak/"+metric]; !m.Enforceable || m.CV != nil {
			t.Errorf("%s: a five-run zero baseline should be enforceable without a CV: %+v", metric, m)
		}
		key := "soak/" + metric
		rs, err := AgainstBaseline(side(t, counterRun("now", metric, map[string]float64{"soak": 5})), b, opts)
		if err != nil {
			t.Fatal(err)
		}
		if r := outcomeOf(rs, key); r.Outcome != Regression || !r.Enforced || r.Method != "zero_baseline_counter" || r.RelDelta != nil {
			t.Errorf("%s 0 -> 5: %+v", metric, r)
		}
		rs, _ = AgainstBaseline(side(t, counterRun("now", metric, map[string]float64{"soak": 0})), b, opts)
		if r := outcomeOf(rs, key); r.Outcome != Match || r.Enforced {
			t.Errorf("%s 0 -> 0: %+v", metric, r)
		}
	}
}

// One clean run is not enough to enforce on, and enforcement is also off
// unless asked for; the regression is still reported.
func TestAZeroCounterBaselineFromFewRunsReportsButDoesNotEnforce(t *testing.T) {
	b := zeroBaseline(t, "xidEvents", 1)
	cur := side(t, counterRun("now", "xidEvents", map[string]float64{"soak": 2}))
	rs, _ := AgainstBaseline(cur, b, opts)
	if r := outcomeOf(rs, "soak/xidEvents"); r.Outcome != Regression || r.Enforced {
		t.Errorf("one-run zero baseline: %+v", r)
	}
	b5 := zeroBaseline(t, "xidEvents", 5)
	rs, _ = AgainstBaseline(cur, b5, Options{DefaultTolerance: 0.02, Alpha: 0.05})
	if r := outcomeOf(rs, "soak/xidEvents"); r.Outcome != Regression || r.Enforced {
		t.Errorf("--enforce off: %+v", r)
	}
	// A baseline file promoted before this rule has no enforceable flag on a
	// zero counter; the replicate count still decides.
	m := b5.Metrics["soak/xidEvents"]
	m.Enforceable = false
	b5.Metrics["soak/xidEvents"] = m
	rs, _ = AgainstBaseline(cur, b5, opts)
	if r := outcomeOf(rs, "soak/xidEvents"); !r.Enforced {
		t.Errorf("a five-run zero baseline saved as unenforceable: %+v", r)
	}
}

// The absolute rule is for registry-marked fault counters only. A count whose
// rising is normal, and a name nobody registered, keep the old answer.
func TestOnlyRegistryMarkedCountersGetTheAbsoluteRule(t *testing.T) {
	for _, metric := range []string{"iterationsCompleted", "someVendorErrorCount"} {
		b := zeroBaseline(t, metric, 5)
		rs, _ := AgainstBaseline(side(t, counterRun("now", metric, map[string]float64{"soak": 5})), b, opts)
		if r := outcomeOf(rs, "soak/"+metric); r.Outcome != NotComparable {
			t.Errorf("%s: %+v", metric, r)
		}
	}
	b := zeroBaseline(t, "xidEvents", 5)
	rs, _ := AgainstBaseline(side(t, counterRun("now", "xidEvents", map[string]float64{"soak": -1})), b, opts)
	if r := outcomeOf(rs, "soak/xidEvents"); r.Outcome != UnusableInput {
		t.Errorf("negative count: %+v", r)
	}
}

func TestFaultCounterRegistryMarks(t *testing.T) {
	for _, m := range []string{"xidEvents", "eccErrors", "miscompares", "remappedRows", "pcieReplayErrors"} {
		if !contract.IsFaultCounter(m) {
			t.Errorf("%s should be a fault counter", m)
		}
	}
	for _, m := range []string{"iterationsCompleted", "samplesTaken", "throttleEvents", "bandwidthGbps", "unregistered"} {
		if contract.IsFaultCounter(m) {
			t.Errorf("%s should not be a fault counter", m)
		}
	}
}

func TestSymmetryJudgesACounterAgainstZeroAbsolutely(t *testing.T) {
	zero := func(uid string) *contract.Envelope {
		return counterRun(uid, "xidEvents", map[string]float64{"soak": 0})
	}
	bad := counterRun("b", "xidEvents", map[string]float64{"soak": 3})
	rs := Symmetry(side(t, bad), side(t, zero("a")), opts)
	if r := outcomeOf(rs, "soak/xidEvents"); r.Outcome != Regression || r.Enforced {
		t.Errorf("3 against 0 between nodes: %+v", r)
	}
	rs = Symmetry(side(t, zero("b")), side(t, zero("a")), opts)
	if r := outcomeOf(rs, "soak/xidEvents"); r.Outcome != Match {
		t.Errorf("0 against 0: %+v", r)
	}
}

func bwRun(node, uid string, v float64) *contract.Envelope {
	return run(node, gb10, uid, "Passed", map[string]float64{"bandwidthGbps": v})
}

// Two runs a side, 10.0/10.5 against 11.0/11.5. A bootstrap of two values per
// side can only draw differences between -1.5 and -0.5, so it ALWAYS excludes
// zero; the Welch interval (se = 0.3536, t = 2.828 on 2 df, so
// p = 1 - sqrt(0.8) = 0.1056) says
// two runs cannot establish this.
func TestTwoRunsPerNodeAreNotAConclusiveRegression(t *testing.T) {
	cur := side(t, bwRun("a", "1", 10), bwRun("a", "2", 10.5))
	peer := side(t, bwRun("b", "1", 11), bwRun("b", "2", 11.5))
	r := outcomeOf(Symmetry(cur, peer, Options{DefaultTolerance: 0.01, Alpha: 0.05, Seed: 1}), "fabric/bandwidthGbps")
	if r.Method != "welch_diff" || r.Outcome != NoSignificantDifference || r.P == nil || math.Abs(*r.P-(1-math.Sqrt(0.8))) > 1e-6 {
		t.Errorf("2 v 2: %+v", r)
	}
}

func TestNodeComparisonNeedsTwoRunsPerSideAndIsDeterministic(t *testing.T) {
	mk := func(node string, n int, base float64) *Side {
		var es []*contract.Envelope
		for i := 0; i < n; i++ {
			es = append(es, bwRun(node, node+strconv.Itoa(i), base+0.1*float64(i)))
		}
		return side(t, es...)
	}
	o := Options{DefaultTolerance: 0.01, Alpha: 0.05}
	// One run on a side is not a verdict, however large the difference: 80
	// against 97 with no spread on the left could be one unlucky run.
	if r := outcomeOf(Symmetry(mk("a", 1, 80), mk("b", 9, 97), o), "fabric/bandwidthGbps"); r.Outcome != InsufficientPrecision || r.Interval != nil || r.P != nil {
		t.Errorf("1 v 9 should be INSUFFICIENT_PRECISION, got %+v", r)
	}
	if r := outcomeOf(Symmetry(mk("a", 1, 97), mk("b", 1, 97), o), "fabric/bandwidthGbps"); r.Outcome != InsufficientPrecision {
		t.Errorf("1 v 1, equal, is still not a MATCH: %+v", r)
	}
	for _, n := range []int{2, 4, 5, 12} {
		r1 := outcomeOf(Symmetry(mk("a", n, 80), mk("b", n, 97), o), "fabric/bandwidthGbps")
		r2 := outcomeOf(Symmetry(mk("a", n, 80), mk("b", n, 97), o), "fabric/bandwidthGbps")
		if r1.Method != "welch_diff" || r1.Outcome != Regression || r1.P == nil || *r1.P != *r2.P ||
			r1.Interval[0] != r2.Interval[0] || r1.Interval[1] != r2.Interval[1] {
			t.Errorf("%d v %d: %+v / %+v", n, n, r1, r2)
		}
	}
}

// Ten metrics each just past the 5% line (|t| = 3 on 4 df, p = 0.040): alone,
// each is a regression; as a family of ten, Holm multiplies p by 10 and none
// is. A metric that is overwhelming still survives the correction.
func TestMultipleComparisonsAreCorrectedAcrossMetrics(t *testing.T) {
	var base []*contract.Envelope
	for i, v := range []float64{99, 100, 101, 100, 100} {
		vals := map[string]float64{}
		for k := 0; k < 10; k++ {
			vals["t"+strconv.Itoa(k)] = v
		}
		base = append(base, counterRun("r"+strconv.Itoa(i), "bandwidthGbps", vals))
	}
	b, err := Promote("many", side(t, base...), nil, time.Unix(0, 0))
	if err != nil {
		t.Fatal(err)
	}
	// sd = sqrt(0.5), prediction se = sd*sqrt(1.2): |t| = 3 at 100 - 2.3238.
	marginal := 100 - 3*math.Sqrt(0.5)*math.Sqrt(1.2)
	o := Options{DefaultTolerance: 0.01, Alpha: 0.05, Enforce: true}

	vals := map[string]float64{}
	for k := 0; k < 10; k++ {
		vals["t"+strconv.Itoa(k)] = marginal
	}
	rs, err := AgainstBaseline(side(t, counterRun("now", "bandwidthGbps", vals)), b, o)
	if err != nil {
		t.Fatal(err)
	}
	for k := 0; k < 10; k++ {
		r := outcomeOf(rs, "t"+strconv.Itoa(k)+"/bandwidthGbps")
		if r.Outcome != NoSignificantDifference || r.Enforced || r.P == nil || r.AdjustedP == nil ||
			math.Abs(*r.P-0.0399) > 5e-4 || math.Abs(*r.AdjustedP-10**r.P) > 1e-12 {
			t.Fatalf("t%d in a family of ten: %+v", k, r)
		}
	}

	// The same value as the only metric is a regression.
	b1 := &Baseline{Schema: b.Schema, Fingerprint: b.Fingerprint, Metrics: map[string]BaselineMetric{"t0/bandwidthGbps": b.Metrics["t0/bandwidthGbps"]}}
	rs, _ = AgainstBaseline(side(t, counterRun("now", "bandwidthGbps", map[string]float64{"t0": marginal})), b1, o)
	if r := outcomeOf(rs, "t0/bandwidthGbps"); r.Outcome != Regression || !r.Enforced || math.Abs(*r.AdjustedP-*r.P) > 1e-12 {
		t.Errorf("alone: %+v", r)
	}

	// One collapsed metric among the ten is still found.
	vals["t3"] = 60
	rs, _ = AgainstBaseline(side(t, counterRun("now", "bandwidthGbps", vals)), b, o)
	if r := outcomeOf(rs, "t3/bandwidthGbps"); r.Outcome != Regression || !r.Enforced {
		t.Errorf("collapsed metric: %+v", r)
	}
	if r := outcomeOf(rs, "t4/bandwidthGbps"); r.Outcome != NoSignificantDifference {
		t.Errorf("a marginal neighbour of a real regression: %+v", r)
	}
}
