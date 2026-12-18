package compare

import (
	"fmt"
	"math"
	"math/rand/v2"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/baldwinSPC/glimmer-burnin/pkg/contract"
)

func driftOf(t *testing.T, rs []Result, key string) Result {
	t.Helper()
	r := outcomeOf(rs, key)
	if r.Key == "" {
		t.Fatalf("no result for %s in %+v", key, rs)
	}
	return r
}

// Runs are ordered by when their terminal envelope was sent, not by the
// order the directories were named in, so a slope's sign means "over time".
func TestRunSeriesIsInSendOrderAndADecliningFloorIsAWorseDrift(t *testing.T) {
	var envs []*contract.Envelope
	t0 := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	for i := 0; i < 10; i++ {
		e := run("spark-043a", gb10, "r"+strconv.Itoa(i), "Passed",
			map[string]float64{"bandwidthGbps": 98 - 0.2*float64(i), "xidEvents": 0})
		e.SentAt = t0.Add(time.Duration(i) * time.Hour)
		envs = append(envs, e)
	}
	// Give them newest first: the slope must still come out negative.
	for i, j := 0, len(envs)-1; i < j; i, j = i+1, j-1 {
		envs[i], envs[j] = envs[j], envs[i]
	}
	s := side(t, envs...)
	if s.Runs[0] != "r0" || s.Runs[9] != "r9" {
		t.Fatalf("runs not in send order: %v", s.Runs)
	}
	rs := Drift(RunSeries(s), Options{DefaultTolerance: 0.01, Alpha: 0.05})
	bw := driftOf(t, rs, "fabric/bandwidthGbps")
	if bw.Outcome != Drifting || bw.Cause != "falling, the worse direction" {
		t.Fatalf("bandwidth losing 0.2 Gb/s a run: %+v", bw)
	}
	if math.Abs(*bw.Slope+0.2) > 1e-9 || bw.Step != "run" || bw.Points != 10 || !(bw.Interval[1] < 0) {
		t.Errorf("slope %v per %s over %d, interval %v", *bw.Slope, bw.Step, bw.Points, bw.Interval)
	}
	if *bw.Current != 98-0.2*9 {
		t.Errorf("current = %v, want the latest run", *bw.Current)
	}
	if x := driftOf(t, rs, "fabric/xidEvents"); x.Outcome != Steady || x.Slope == nil || *x.Slope != 0 {
		t.Errorf("an all-zero counter: %+v", x)
	}
}

func TestDriftNeedsEightPointsAndOneConfiguration(t *testing.T) {
	mk := func(n int, fps ...string) *Side {
		var envs []*contract.Envelope
		for i := 0; i < n; i++ {
			fp := gb10
			if i < len(fps) {
				fp = fps[i]
			}
			envs = append(envs, run("n", fp, "r"+strconv.Itoa(i), "Passed",
				map[string]float64{"bandwidthGbps": 100 - float64(i)}))
		}
		return side(t, envs...)
	}
	o := Options{Alpha: 0.05}
	if r := driftOf(t, Drift(RunSeries(mk(7)), o), "fabric/bandwidthGbps"); r.Outcome != InsufficientPrecision {
		t.Errorf("seven runs: %+v", r)
	}
	if r := driftOf(t, Drift(RunSeries(mk(8)), o), "fabric/bandwidthGbps"); r.Outcome != Drifting {
		t.Errorf("eight runs of a straight decline: %+v", r)
	}
	other := strings.Replace(gb10, "6.11.0-1014", "6.14.0-1001", 1)
	r := driftOf(t, Drift(RunSeries(mk(10, other)), o), "fabric/bandwidthGbps")
	if r.Outcome != NotComparable || !strings.Contains(r.Cause, "kernel") {
		t.Errorf("a kernel change inside the series: %+v", r)
	}
}

// A clear trend whose total change is inside the tolerance is STEADY, as a
// significant difference inside tolerance is a MATCH.
func TestADriftInsideToleranceIsSteady(t *testing.T) {
	v := make([]float64, 12)
	for i := range v {
		v[i] = 100 + 0.01*float64(i)
	}
	s := []Series{{Key: "t/bandwidthGbps", Metric: "bandwidthGbps", Step: "run", Values: v}}
	if r := Drift(s, Options{DefaultTolerance: 0.05, Alpha: 0.05})[0]; r.Outcome != Steady {
		t.Errorf("a 0.11%% rise against 5%% tolerance: %+v", r)
	}
	if r := Drift(s, Options{DefaultTolerance: 0, Alpha: 0.05})[0]; r.Outcome != Drifting || r.Cause != "rising, the better direction" {
		t.Errorf("the same rise with no tolerance: %+v", r)
	}
}

// The family: a series that drifts on its own is STEADY among twenty flat
// ones, because Holm multiplies its p by the family size.
func TestDriftIsHolmCorrectedAcrossTheInvocation(t *testing.T) {
	// A noisy rise: Mann-Kendall p is about 0.01, significant alone and not
	// after multiplying by 21.
	marginal := []float64{1, 3, 2, 5, 4, 7, 6, 9}
	one := []Series{{Key: "a/x", Values: marginal}}
	alone := Drift(one, Options{Alpha: 0.05})[0]
	if alone.Outcome != Drifting || *alone.P > 0.05 {
		t.Fatalf("alone: %+v (p=%v)", alone, *alone.P)
	}
	many := append([]Series(nil), one...)
	for k := 0; k < 20; k++ {
		many = append(many, Series{Key: fmt.Sprintf("b%02d/x", k), Values: []float64{5, 5, 5, 5, 5, 5, 5, 5}})
	}
	r := driftOf(t, Drift(many, Options{Alpha: 0.05}), "a/x")
	if r.Outcome != Steady || *r.AdjustedP <= 0.05 || *r.P != *alone.P {
		t.Errorf("among 20 flat series: %+v (p=%v adjusted %v)", r, *r.P, *r.AdjustedP)
	}
}

// telemetry renders a soak runner's telemetry.jsonl as the runner fences it
// on stdout, inside other log lines: devices x n samples, the first warm of
// them warm-up, with clock(device, i) as the SM clock.
func telemetry(devices, n, warm int, clock func(d, i int) float64) string {
	var b strings.Builder
	b.WriteString("samples_taken=" + strconv.Itoa(n) + "\n")
	b.WriteString(telemetryBegin + " application/x-ndjson-----\n")
	fmt.Fprintf(&b, "{\"sampleIntervalS\": 1.000, \"devices\": %d, \"linesPerDeviceMax\": %d}\n", devices, n)
	for d := 0; d < devices; d++ {
		for i := 0; i < n; i++ {
			fmt.Fprintf(&b, "{\"device\": %d, \"t\": %.2f, \"warmup\": %t, \"smMHz\": %.0f, \"tempC\": 61.0}\n",
				d, float64(i), i < warm, clock(d, i))
		}
	}
	b.WriteString(artifactEnd + "\n")
	b.WriteString("sm_clock_steady_state_delta_pct=-1.20\n")
	return b.String()
}

func TestTelemetrySeriesReadsEachDevicesPostWarmupClockAsWindowMeans(t *testing.T) {
	// Device 0 holds 2400 MHz; device 1 slides 60 MHz over the soak. The
	// warm-up samples (at 1000 MHz) must not count.
	log := telemetry(2, 200, 40, func(d, i int) float64 {
		if i < 40 {
			return 1000
		}
		if d == 1 {
			return 2400 - 60*float64(i-40)/160
		}
		return 2400
	})
	ss, err := TelemetrySeries("thermal-soak", strings.NewReader(log))
	if err != nil {
		t.Fatal(err)
	}
	if len(ss) != 2 || ss[1].Key != "thermal-soak/smMHz[device=1]" || len(ss[1].Values) != DriftWindows || ss[1].Step != "window" {
		t.Fatalf("series = %+v", ss)
	}
	if ss[0].Values[0] != 2400 {
		t.Errorf("warm-up leaked into the first window: %v", ss[0].Values[0])
	}
	rs := Drift(ss, Options{DefaultTolerance: 0.01, Alpha: 0.05})
	if r := driftOf(t, rs, "thermal-soak/smMHz[device=0]"); r.Outcome != Steady {
		t.Errorf("a held clock: %+v", r)
	}
	r := driftOf(t, rs, "thermal-soak/smMHz[device=1]")
	if r.Outcome != Drifting || r.Cause != "falling, the worse direction" || *r.RelDelta > -0.02 {
		t.Errorf("a clock sliding 2.5%% across the soak: %+v rel %v", r, *r.RelDelta)
	}

	// The bare artifact, without the fence, reads the same.
	var bare strings.Builder
	for _, l := range strings.Split(log, "\n") {
		if strings.HasPrefix(l, "{") {
			bare.WriteString(l + "\n")
		}
	}
	ss2, err := TelemetrySeries("thermal-soak", strings.NewReader(bare.String()))
	if err != nil || len(ss2) != 2 || ss2[1].Values[15] != ss[1].Values[15] {
		t.Errorf("bare artifact: %+v, %v", ss2, err)
	}
}

// p2pTelemetry renders p2p-link-soak's artifact the way
// runners/common/p2p_soak.h renderTelemetry does: a header, then one
// line per (link, window).
func p2pTelemetry(windows int, bw func(link string, w int) float64) string {
	var b strings.Builder
	b.WriteString("p2p_link_count=2\n")
	b.WriteString(telemetryBegin + " application/x-ndjson-----\n")
	fmt.Fprintf(&b, "{\"windowS\": 10.000, \"links\": 2, \"windows\": %d}\n", windows)
	for _, l := range [][2]int{{0, 1}, {1, 0}} {
		name := fmt.Sprintf("%d->%d", l[0], l[1])
		for w := 0; w < windows; w++ {
			fmt.Fprintf(&b, "{\"link\": \"%s\", \"src\": %d, \"dst\": %d, \"window\": %d, \"t\": %.1f, \"bwGBs\": %.3f}\n",
				name, l[0], l[1], w, (float64(w)+0.5)*10, bw(name, w))
		}
	}
	b.WriteString(artifactEnd + "\n")
	b.WriteString("P2P_LINK_SOAK_PASS\n")
	return b.String()
}

func TestTelemetrySeriesReadsEachP2PLinkAsWindowBandwidths(t *testing.T) {
	// 0->1 holds 400 GB/s; 1->0 loses 10% across the soak.
	log := p2pTelemetry(32, func(l string, w int) float64 {
		if l == "1->0" {
			return 400 - 40*float64(w)/31
		}
		return 400
	})
	ss, err := TelemetrySeries("p2p-link-soak", strings.NewReader(log))
	if err != nil {
		t.Fatal(err)
	}
	if len(ss) != 2 || ss[0].Key != "p2p-link-soak/bwGBs[link=0->1]" || ss[1].Key != "p2p-link-soak/bwGBs[link=1->0]" ||
		len(ss[1].Values) != DriftWindows || ss[1].Metric != "p2pLinkMinBandwidthGBs" {
		t.Fatalf("series = %+v", ss)
	}
	rs := Drift(ss, Options{DefaultTolerance: 0.01, Alpha: 0.05})
	if r := driftOf(t, rs, "p2p-link-soak/bwGBs[link=0->1]"); r.Outcome != Steady {
		t.Errorf("a held link: %+v", r)
	}
	if r := driftOf(t, rs, "p2p-link-soak/bwGBs[link=1->0]"); r.Outcome != Drifting || r.Cause != "falling, the worse direction" {
		t.Errorf("a link losing 10%% over the soak: %+v", r)
	}

	broken := strings.Replace(log, "\"bwGBs\": 400.000}", "\"bwGBs\": null}", 1)
	if _, err := TelemetrySeries("x", strings.NewReader(broken)); err == nil {
		t.Error("a link line with no bandwidth was accepted")
	}
}

func TestTelemetrySeriesRefusesABrokenRecord(t *testing.T) {
	good := telemetry(1, 20, 2, func(int, int) float64 { return 2400 })
	for name, in := range map[string]string{
		"unterminated": strings.Split(good, artifactEnd)[0],
		"garbled line": strings.Replace(good, "{\"device\": 0, \"t\": 5.00", "{\"device\": 0, \"t\": oops", 1),
		"no clock":     strings.Replace(good, "\"smMHz\": 2400, ", "", 1),
		"all warm-up":  telemetry(1, 20, 20, func(int, int) float64 { return 2400 }),
	} {
		if _, err := TelemetrySeries("x", strings.NewReader(in)); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestTelemetrySeriesReadsFabricSoakBandwidth(t *testing.T) {
	// fabric-soak's form: the same header and device/t/warmup fields, with a
	// window's bandwidth where the GPU form has the clock.
	var b strings.Builder
	b.WriteString(telemetryBegin + " application/x-ndjson-----\n")
	b.WriteString("{\"sampleIntervalS\": 20.000, \"devices\": 1, \"linesPerDeviceMax\": 1599, \"windows\": 160, \"failedWindows\": 0}\n")
	for i := 0; i < 160; i++ {
		fmt.Fprintf(&b, "{\"device\": 0, \"t\": %d, \"warmup\": false, \"bandwidthGbps\": %.2f}\n", 20*(i+1), 97.5-0.02*float64(i))
	}
	b.WriteString(artifactEnd + "\n")
	ss, err := TelemetrySeries("fabric", strings.NewReader(b.String()))
	if err != nil {
		t.Fatal(err)
	}
	if len(ss) != 1 || ss[0].Key != "fabric/bandwidthGbps[device=0]" || len(ss[0].Values) != DriftWindows {
		t.Fatalf("series = %+v", ss)
	}
	r := Drift(ss, Options{DefaultTolerance: 0.01, Alpha: 0.05})[0]
	if r.Outcome != Drifting || r.Cause != "falling, the worse direction" {
		t.Errorf("a link losing 3%% across the soak: %+v", r)
	}
}

func TestWindowMeans(t *testing.T) {
	got := WindowMeans([]float64{1, 2, 3, 4, 5, 6, 7}, 3)
	if len(got) != 3 || got[0] != 1.5 || got[1] != 3.5 || got[2] != 6 {
		t.Errorf("7 into 3 = %v", got)
	}
	if got := WindowMeans([]float64{1, 2}, 16); len(got) != 2 {
		t.Errorf("fewer samples than windows = %v", got)
	}
}

// ── Property tests (seeded) ──────────────────────────────────────────────────

func flaggedDrift(rs []Result) (n int) {
	for _, r := range rs {
		if r.Outcome == Drifting {
			n++
		}
	}
	return n
}

func runSeries(r *rand.Rand, k, n int, slope float64) []Series {
	out := make([]Series, k)
	for j := range out {
		v := make([]float64, n)
		for i := range v {
			v[i] = 100 + slope*float64(i) + r.NormFloat64()
		}
		out[j] = Series{Key: "t" + strconv.Itoa(j) + "/bandwidthGbps", Metric: "bandwidthGbps", Step: "run", Values: v}
	}
	return out
}

// Null: no trend. One series alone is flagged at about alpha (Mann-Kendall
// with the continuity correction is a little conservative), and a family of
// 24 flags anything at no more than about alpha.
func TestDriftNullFalsePositiveRateIsNearAlpha(t *testing.T) {
	for _, c := range []struct{ k, n, trials int }{{1, 8, 4000}, {1, 12, 4000}, {1, 30, 2000}, {pMetrics, 10, 600}, {pMetrics, 20, 400}} {
		r := rand.New(rand.NewPCG(uint64(c.k*100+c.n), 21))
		any := 0
		for i := 0; i < c.trials; i++ {
			if flaggedDrift(Drift(runSeries(r, c.k, c.n, 0), pOpts)) > 0 {
				any++
			}
		}
		rate := float64(any) / float64(c.trials)
		if rate > pUpper(c.trials) || (c.k == 1 && c.n >= 12 && rate < 0.02) {
			t.Errorf("%d series of %d points: null flag rate %.3f, want near %.2f", c.k, c.n, rate, pAlpha)
		} else {
			t.Logf("%d series of %d points: null flag rate %.3f", c.k, c.n, rate)
		}
	}
}

// Within a soak the samples are correlated (AR(1), phi 0.9 at the sample
// rate). Mann-Kendall on the raw samples would treat 960 correlated points as
// independent and flag noise; on 16 window means the residual correlation
// between neighbouring windows is small, and the null rate stays near alpha
// (0.063 with this seed, slightly above it).
func TestSoakWindowDriftNullRateUnderCorrelatedNoise(t *testing.T) {
	const trials, n = 1000, 960
	r := rand.New(rand.NewPCG(7, 22))
	any := 0
	for i := 0; i < trials; i++ {
		x := make([]float64, n)
		e := r.NormFloat64()
		for j := range x {
			e = 0.9*e + math.Sqrt(1-0.81)*r.NormFloat64()
			x[j] = 2400 + 10*e
		}
		s := []Series{{Key: "soak/smMHz[device=0]", Metric: "smClockMHz", Step: "window", Values: WindowMeans(x, DriftWindows)}}
		if flaggedDrift(Drift(s, pOpts)) > 0 {
			any++
		}
	}
	if rate := float64(any) / trials; rate > pUpper(trials) {
		t.Errorf("windowed null drift flagged %.3f of correlated soaks", rate)
	} else {
		t.Logf("windowed null rate under AR(1) noise: %.3f", rate)
	}
}

// Power: a known slope is found, its sign is right, and the Sen interval
// covers the true slope about 1-alpha of the time.
func TestDriftFindsAKnownSlope(t *testing.T) {
	const trials = 500
	r := rand.New(rand.NewPCG(8, 23))
	found, covered := 0, 0
	for i := 0; i < trials; i++ {
		// 0.75 run-to-run SDs per run over 12 runs, among 24 metrics.
		ss := runSeries(r, pMetrics, 12, 0)
		ss[5] = runSeries(r, 1, 12, -0.75)[0]
		ss[5].Key = "t5/bandwidthGbps"
		res := driftOf(t, Drift(ss, pOpts), "t5/bandwidthGbps")
		if res.Outcome == Drifting && res.Cause == "falling, the worse direction" {
			found++
		}
		if res.Interval[0] <= -0.75 && -0.75 <= res.Interval[1] {
			covered++
		}
	}
	power, cov := float64(found)/trials, float64(covered)/trials
	if power < 0.9 {
		t.Errorf("power on -0.75 SD/run over 12 runs among %d metrics: %.3f", pMetrics, power)
	}
	if cov < 0.92 {
		t.Errorf("Sen interval covered the true slope %.3f of the time", cov)
	}
	t.Logf("power %.3f, interval coverage %.3f", power, cov)

	// Within a soak: a clock losing 1 % (24 MHz) across 960 correlated samples
	// with a 10 MHz sample-to-sample spread.
	found = 0
	for i := 0; i < trials; i++ {
		x := make([]float64, 960)
		e := r.NormFloat64()
		for j := range x {
			e = 0.9*e + math.Sqrt(1-0.81)*r.NormFloat64()
			x[j] = 2400 - 24*float64(j)/959 + 10*e
		}
		s := []Series{{Key: "soak/smMHz[device=0]", Metric: "smClockMHz", Step: "window", Values: WindowMeans(x, DriftWindows)}}
		if Drift(s, Options{DefaultTolerance: 0.005, Alpha: pAlpha})[0].Outcome == Drifting {
			found++
		}
	}
	if power := float64(found) / trials; power < 0.9 {
		t.Errorf("power on a 1%% clock slide within a soak: %.3f", power)
	} else {
		t.Logf("soak power %.3f", power)
	}
}

// A segmented soak is one run, so across runs it is one point; across its
// segments it is a series. Eight clean segments of a steadily falling clock
// are a DRIFT, in attempt order however the journal listed them, and the
// interrupted attempt that re-ran segment one is no point at all.
func TestSegmentSeriesFitsAcrossOneRunsSegments(t *testing.T) {
	soak := SegmentedTest{Name: "thermal-soak", Attempts: []SegmentAttempt{
		{Attempt: 1, Phase: "Error"},
	}}
	for seg := 0; seg < 8; seg++ {
		soak.Attempts = append(soak.Attempts, SegmentAttempt{Attempt: int32(seg + 2), Phase: "Passed",
			Metrics: map[string]string{
				"smClockMHz":        strconv.FormatFloat(2400-15*float64(seg), 'f', 1, 64),
				"xidEvents":         "0",
				"nvmeSerialDigests": "abc",
				"gpuName":           "a label",
			}})
	}
	// Newest first: the slope must still come out negative.
	for i, j := 0, len(soak.Attempts)-1; i < j; i, j = i+1, j-1 {
		soak.Attempts[i], soak.Attempts[j] = soak.Attempts[j], soak.Attempts[i]
	}
	series := SegmentSeries([]SegmentedTest{soak})
	if len(series) != 2 || series[0].Key != "thermal-soak/smClockMHz" || series[1].Key != "thermal-soak/xidEvents" {
		t.Fatalf("series = %+v; want the two numeric metrics, no label or identity", series)
	}
	rs := Drift(series, Options{DefaultTolerance: 0.01, Alpha: 0.05})
	clk := driftOf(t, rs, "thermal-soak/smClockMHz")
	if clk.Outcome != Drifting || clk.Cause != "falling, the worse direction" {
		t.Fatalf("a clock losing 15 MHz a segment: %+v", clk)
	}
	if math.Abs(*clk.Slope+15) > 1e-9 || clk.Step != "segment" || clk.Points != 8 || *clk.Current != 2400-15*7 {
		t.Errorf("slope %v per %s over %d, current %v", *clk.Slope, clk.Step, clk.Points, *clk.Current)
	}
	if x := driftOf(t, rs, "thermal-soak/xidEvents"); x.Outcome != Steady {
		t.Errorf("an all-zero counter: %+v", x)
	}
}

// A telemetry key names its test and attempt; --tolerance-for still finds the
// quantity it is about.
func TestToleranceForATelemetryAttemptKey(t *testing.T) {
	o := Options{DefaultTolerance: 0.05, Tolerance: map[string]float64{"smMHz": 0.01, "bandwidthGbps": 0.02}}
	for key, want := range map[string]float64{
		"soak/attempt-3/smMHz[device=0]": 0.01,
		"soak/smMHz[device=0]":           0.01,
		"fabric/bandwidthGbps[size=1/2]": 0.02,
		"fabric/other":                   0.05,
	} {
		if got := o.tolFor(key); got != want {
			t.Errorf("tolFor(%q) = %v, want %v", key, got, want)
		}
	}
}
