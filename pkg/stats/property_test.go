package stats

import (
	"math"
	"math/rand/v2"
	"testing"
)

// Property tests: each test is run on many simulated comparisons drawn from a
// fixed seed, so the rates below are reproducible, not flaky. The bounds are
// alpha plus three binomial standard errors of the simulated rate.

const alpha = 0.05

func upper(trials int) float64 {
	return alpha + 3*math.Sqrt(alpha*(1-alpha)/float64(trials))
}

func normals(r *rand.Rand, n int, shift float64) []float64 {
	x := make([]float64, n)
	for i := range x {
		x[i] = r.NormFloat64() + shift
	}
	return x
}

// Skewed: a unit exponential.
// Heavy-tailed: Student t on 3 degrees of freedom.
func studentT3(r *rand.Rand, n int) []float64 {
	x := make([]float64, n)
	for i := range x {
		var c float64
		for k := 0; k < 3; k++ {
			g := r.NormFloat64()
			c += g * g
		}
		x[i] = r.NormFloat64() / math.Sqrt(c/3)
	}
	return x
}

func exponentials(r *rand.Rand, n int) []float64 {
	x := make([]float64, n)
	for i := range x {
		x[i] = r.ExpFloat64()
	}
	return x
}

type twoSample func(x, y []float64, seed uint64) float64

func welch(x, y []float64, _ uint64) float64 {
	_, _, p, err := WelchDiff(x, y, 1-alpha)
	if err != nil {
		panic(err)
	}
	return p
}

func bootstrap(x, y []float64, seed uint64) float64 {
	_, _, p, err := BootstrapDiffTest(x, y, 2000, 1-alpha, seed)
	if err != nil {
		panic(err)
	}
	return p
}

func rejectionRate(trials int, seed uint64, draw func(r *rand.Rand) (x, y []float64), test twoSample) float64 {
	r := rand.New(rand.NewPCG(seed, 1))
	hits := 0
	for i := 0; i < trials; i++ {
		x, y := draw(r)
		if test(x, y, uint64(i)) <= alpha {
			hits++
		}
	}
	return float64(hits) / float64(trials)
}

// Under the null, the Welch test compare uses holds the false-positive rate at
// or near alpha at every sample size, on normal, skewed and heavy-tailed noise.
// It errs conservative at two or three runs a side (about 0.02).
func TestFalsePositiveRateUnderTheNullStaysNearAlpha(t *testing.T) {
	const trials = 2000
	cases := []struct {
		name string
		n    int
		test twoSample
		draw func(r *rand.Rand, n int) []float64
	}{
		{"welch", 2, welch, func(r *rand.Rand, n int) []float64 { return normals(r, n, 0) }},
		{"welch", 3, welch, func(r *rand.Rand, n int) []float64 { return normals(r, n, 0) }},
		{"welch", 4, welch, func(r *rand.Rand, n int) []float64 { return normals(r, n, 0) }},
		{"welch", 5, welch, func(r *rand.Rand, n int) []float64 { return normals(r, n, 0) }},
		{"welch", 10, welch, func(r *rand.Rand, n int) []float64 { return normals(r, n, 0) }},
		{"welch, skewed", 5, welch, exponentials},
		{"welch, skewed", 10, welch, exponentials},
		{"welch, heavy-tailed", 5, welch, studentT3},
		{"welch, heavy-tailed", 10, welch, studentT3},
	}
	for _, c := range cases {
		rate := rejectionRate(trials, uint64(c.n), func(r *rand.Rand) ([]float64, []float64) {
			return c.draw(r, c.n), c.draw(r, c.n)
		}, c.test)
		// The lower bound says the test is not trivially conservative; Welch
		// on two runs a side genuinely is (about 0.02).
		if rate > upper(trials) || rate < 0.01 {
			t.Errorf("%s, n=%d: null rejection rate %.3f, want about %.2f (at most %.3f)", c.name, c.n, rate, alpha, upper(trials))
		} else {
			t.Logf("%s, n=%d: null rejection rate %.3f", c.name, c.n, rate)
		}
	}
}

// The reason compare does not decide on the bootstrap's own p-value: on five
// runs a side it flags about one null comparison in ten.
func TestThePercentileBootstrapIsAnticonservativeAtFive(t *testing.T) {
	const trials = 2000
	rate := rejectionRate(trials, 5, func(r *rand.Rand) ([]float64, []float64) {
		return normals(r, 5, 0), normals(r, 5, 0)
	}, bootstrap)
	if rate <= upper(trials) {
		t.Errorf("bootstrap null rate at n=5 is %.3f; if it is now within alpha, compare could use it again", rate)
	}
}

// A prediction p-value for one new run against an n-run baseline, under the
// null, rejects at about alpha.
func TestPredictionPValueFalsePositiveRate(t *testing.T) {
	const trials = 4000
	for _, n := range []int{2, 5, 10} {
		r := rand.New(rand.NewPCG(uint64(n), 2))
		hits := 0
		for i := 0; i < trials; i++ {
			base := normals(r, n, 0)
			sd, _ := SampleSD(base)
			p, err := PredictionPValue(r.NormFloat64(), Mean(base), sd, n)
			if err != nil {
				t.Fatal(err)
			}
			if p <= alpha {
				hits++
			}
		}
		if rate := float64(hits) / trials; rate > upper(trials) || rate < alpha-3*math.Sqrt(alpha*(1-alpha)/trials) {
			t.Errorf("baseline of %d: null rejection rate %.3f", n, rate)
		}
	}
}

// Power on a known shift: a difference of 2.5 run-to-run SDs is found nearly
// every time on five runs a side, and 3 SDs on four.
func TestPowerOnAKnownShift(t *testing.T) {
	const trials = 1000
	for _, c := range []struct {
		name     string
		n        int
		shift    float64
		test     twoSample
		minPower float64
	}{
		{"welch", 5, 2.5, welch, 0.85},
		{"welch", 4, 3, welch, 0.80},
	} {
		power := rejectionRate(trials, 99, func(r *rand.Rand) ([]float64, []float64) {
			return normals(r, c.n, c.shift), normals(r, c.n, 0)
		}, c.test)
		if power < c.minPower {
			t.Errorf("%s, n=%d, shift %.1f SD: power %.3f, want at least %.2f", c.name, c.n, c.shift, power, c.minPower)
		} else {
			t.Logf("%s, n=%d, shift %.1f SD: power %.3f", c.name, c.n, c.shift, power)
		}
	}
}

// Holm across a family of m null tests keeps the chance of ANY rejection at or
// below alpha; uncorrected, it is 1-(1-alpha)^m.
func TestHolmControlsTheFamilyWiseRate(t *testing.T) {
	const trials, m = 4000, 20
	r := rand.New(rand.NewPCG(20, 3))
	anyRaw, anyHolm := 0, 0
	ps := make([]float64, m)
	for i := 0; i < trials; i++ {
		for k := range ps {
			ps[k] = r.Float64() // a valid p-value is uniform under the null
		}
		raw, holm := false, false
		for k, a := range HolmAdjust(ps) {
			raw = raw || ps[k] <= alpha
			holm = holm || a <= alpha
		}
		if raw {
			anyRaw++
		}
		if holm {
			anyHolm++
		}
	}
	if rate := float64(anyHolm) / trials; rate > upper(trials) {
		t.Errorf("Holm family-wise rate %.3f over %d tests", rate, m)
	}
	if rate := float64(anyRaw) / trials; rate < 0.5 {
		t.Errorf("uncorrected family-wise rate %.3f; expected about %.2f", rate, 1-math.Pow(1-alpha, m))
	}
}
