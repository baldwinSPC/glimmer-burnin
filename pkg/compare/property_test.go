package compare

import (
	"math"
	"math/rand/v2"
	"strconv"
	"testing"

	"github.com/baldwinSPC/glimmer-burnin/pkg/stats"
)

// Whole-comparison property tests. A fleet-wide compare is many metrics (one
// per test, variant cell and device) in one family. Under the null, no metric
// differs, and the chance that the comparison flags ANY of them must stay near
// alpha, not grow with the number of metrics. The draws are seeded, so the
// rates are reproducible.

const (
	pAlpha   = 0.05
	pMetrics = 24 // e.g. three tests on eight devices
)

func pUpper(trials int) float64 { return pAlpha + 3*math.Sqrt(pAlpha*(1-pAlpha)/float64(trials)) }

// simSide is one node's runs: every metric is a floor (bandwidthGbps, higher
// is better) around 100 with a run-to-run SD of 1, plus shift[k] on metric k.
func simSide(r *rand.Rand, node string, runs int, shift map[int]float64) *Side {
	s := &Side{Node: node, Fingerprint: gb10, Metrics: map[string]*Observation{}}
	for k := 0; k < pMetrics; k++ {
		o := &Observation{Kind: "k"}
		for i := 0; i < runs; i++ {
			o.Values = append(o.Values, 100+shift[k]+r.NormFloat64())
		}
		s.Metrics["t"+strconv.Itoa(k)+"/bandwidthGbps"] = o
	}
	return s
}

func flagged(rs []Result) (n int) {
	for _, r := range rs {
		if r.Outcome == Regression || r.Outcome == Improvement {
			n++
		}
	}
	return n
}

// Tolerance 0 so that the statistics alone decide; any tolerance only makes a
// flag rarer.
var pOpts = Options{DefaultTolerance: 0, Alpha: pAlpha}

func TestNodeComparisonFamilyWiseFalsePositiveRate(t *testing.T) {
	for _, c := range []struct {
		runs, trials int
	}{{2, 1000}, {3, 1000}, {5, 1000}, {10, 500}} {
		r := rand.New(rand.NewPCG(uint64(c.runs), 10))
		any, metricFlags := 0, 0
		for i := 0; i < c.trials; i++ {
			n := flagged(Symmetry(simSide(r, "a", c.runs, nil), simSide(r, "b", c.runs, nil), pOpts))
			metricFlags += n
			if n > 0 {
				any++
			}
		}
		rate := float64(any) / float64(c.trials)
		if rate > pUpper(c.trials) {
			t.Errorf("%d runs a side, %d metrics: %.3f of null comparisons flagged something, want at most about %.2f",
				c.runs, pMetrics, rate, pAlpha)
		} else {
			t.Logf("%d runs a side: family-wise null rate %.3f (%d metric flags in %d comparisons)", c.runs, rate, metricFlags, c.trials)
		}
	}
}

// One metric of the 24 drops by 5 run-to-run SDs on one node, which is past
// the 1 % tolerance a fleet would typically set; five runs a side find it
// almost every time even after the correction, and nothing else is flagged.
func TestNodeComparisonPowerOnAKnownShift(t *testing.T) {
	const trials = 200
	r := rand.New(rand.NewPCG(4, 11))
	found, other := 0, 0
	for i := 0; i < trials; i++ {
		o := Options{DefaultTolerance: 0.01, Alpha: pAlpha}
		rs := Symmetry(simSide(r, "a", 5, map[int]float64{7: -5}), simSide(r, "b", 5, nil), o)
		if outcomeOf(rs, "t7/bandwidthGbps").Outcome == Regression {
			found++
		}
		other += flagged(rs) - btoi(outcomeOf(rs, "t7/bandwidthGbps").Outcome == Regression)
	}
	if power := float64(found) / trials; power < 0.9 {
		t.Errorf("power on a 5-SD drop at five runs a side among %d metrics: %.3f", pMetrics, power)
	} else {
		t.Logf("power %.3f, %d other metric(s) flagged in %d comparisons", power, other, trials)
	}
	if float64(other)/trials > pUpper(trials) {
		t.Errorf("%d null metrics flagged alongside the real drop in %d comparisons", other, trials)
	}
}

func btoi(b bool) int {
	if b {
		return 1
	}
	return 0
}

// The same for one run against a baseline: an enforceable baseline of five
// runs, 24 metrics, one new run from the same population.
func TestBaselineComparisonFamilyWiseFalsePositiveRate(t *testing.T) {
	const trials = 2000
	r := rand.New(rand.NewPCG(5, 12))
	any := 0
	for i := 0; i < trials; i++ {
		ref := simSide(r, "n", 5, nil)
		b := &Baseline{Schema: BaselineSchema, Fingerprint: gb10, Metrics: map[string]BaselineMetric{}}
		for key, o := range ref.Metrics {
			sd, _ := stats.SampleSD(o.Values)
			b.Metrics[key] = BaselineMetric{Metric: "bandwidthGbps", Values: o.Values, N: len(o.Values),
				Mean: stats.Mean(o.Values), SD: &sd, Enforceable: true}
		}
		cur := simSide(r, "n", 1, nil)
		cur.Runs = []string{"now"}
		rs, err := AgainstBaseline(cur, b, Options{DefaultTolerance: 0, Alpha: pAlpha, Enforce: true})
		if err != nil {
			t.Fatal(err)
		}
		if flagged(rs) > 0 {
			any++
		}
	}
	if rate := float64(any) / trials; rate > pUpper(trials) {
		t.Errorf("%.3f of null baseline comparisons over %d metrics flagged something", rate, pMetrics)
	} else {
		t.Logf("baseline family-wise null rate %.3f", rate)
	}
}
