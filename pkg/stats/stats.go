// Package stats is the arithmetic behind baselines and comparison (#536):
// location and spread, the type-7 quantile, a percentile bootstrap, the
// normal-theory prediction interval with a stdlib-only Student-t quantile, a
// Theil-Sen trend, and a deprecated split-half steady-state test.
//
// It has no dependency outside the standard library, so the same numbers come
// out of the operator, the bare-metal CLI and any consumer that imports it.
// The methods are ported from an independent GB10 acceptance toolkit, which
// cites its sources: Efron (the bootstrap), Hyndman & Fan (type-7 quantiles),
// Kalibera & Jones (replicates as the unit of run-to-run variation).
package stats

import (
	"errors"
	"math"
	"math/rand/v2"
	"sort"
)

// ErrNonFinite is returned for a NaN or infinite sample. A non-finite
// measurement is not data, and letting one through silently poisons every
// statistic downstream (NaN compares false against everything).
var ErrNonFinite = errors.New("non-finite sample")

func checkFinite(x []float64) error {
	for _, v := range x {
		if math.IsNaN(v) || math.IsInf(v, 0) {
			return ErrNonFinite
		}
	}
	return nil
}

// Mean is the arithmetic mean. It returns NaN for an empty slice.
func Mean(x []float64) float64 {
	if len(x) == 0 {
		return math.NaN()
	}
	var s float64
	for _, v := range x {
		s += v
	}
	return s / float64(len(x))
}

// SampleSD is the sample standard deviation (n-1). ok is false below two
// samples: one run says nothing about run-to-run variation.
func SampleSD(x []float64) (sd float64, ok bool) {
	if len(x) < 2 {
		return 0, false
	}
	m := Mean(x)
	var ss float64
	for _, v := range x {
		ss += (v - m) * (v - m)
	}
	return math.Sqrt(ss / float64(len(x)-1)), true
}

// CV is SD / |mean|. ok is false below two samples or at a zero mean, where a
// relative spread is undefined rather than infinite.
func CV(x []float64) (cv float64, ok bool) {
	sd, ok := SampleSD(x)
	m := Mean(x)
	if !ok || m == 0 {
		return 0, false
	}
	return sd / math.Abs(m), true
}

// Quantile7 is the Hyndman & Fan type-7 quantile of a SORTED slice:
// h = p·(n-1), linear interpolation between the neighbouring order statistics.
func Quantile7(sorted []float64, p float64) float64 {
	n := len(sorted)
	if n == 0 {
		return math.NaN()
	}
	h := p * float64(n-1)
	lo := int(math.Floor(h))
	if lo >= n-1 {
		return sorted[n-1]
	}
	return sorted[lo] + (h-float64(lo))*(sorted[lo+1]-sorted[lo])
}

// Median is Quantile7 at 0.5.
func Median(x []float64) float64 {
	s := append([]float64(nil), x...)
	sort.Float64s(s)
	return Quantile7(s, 0.5)
}

// TrimmedMean drops floor(trim·n) samples from each end, then averages.
func TrimmedMean(x []float64, trim float64) float64 {
	s := append([]float64(nil), x...)
	sort.Float64s(s)
	k := int(math.Floor(trim * float64(len(s))))
	if 2*k >= len(s) {
		return Median(s)
	}
	return Mean(s[k : len(s)-k])
}

// BootstrapDiffCI is a percentile bootstrap interval for mean(x) - mean(y):
// each resample draws x and then y independently, with replacement, from one
// seeded stream, so the interval is reproducible from the two vectors and the
// seed alone. conclusive is whether the interval excludes zero.
//
// A percentile bootstrap is anticonservative on few samples: the resamples
// cannot spread wider than the handful of values drawn from. Under the null
// its test flags about 0.33 of comparisons at two runs a side, 0.10 at five
// and still about 0.07 at ten (alpha 0.05), so compare decides on WelchDiff
// instead; see TestThePercentileBootstrapIsAnticonservativeAtFive.
func BootstrapDiffCI(x, y []float64, resamples int, level float64, seed uint64) (lo, hi float64, conclusive bool, err error) {
	lo, hi, _, err = BootstrapDiffTest(x, y, resamples, level, seed)
	return lo, hi, lo > 0 || hi < 0, err
}

// BootstrapDiffTest is BootstrapDiffCI plus a two-sided p-value for "the
// difference is zero", read off the same resamples: twice the smaller tail of
// the resampled differences on either side of zero, counting the observed
// difference as one more resample so p is never exactly 0.
func BootstrapDiffTest(x, y []float64, resamples int, level float64, seed uint64) (lo, hi, p float64, err error) {
	if len(x) == 0 || len(y) == 0 {
		return 0, 0, 0, errors.New("bootstrap needs samples on both sides")
	}
	if resamples < 1 {
		return 0, 0, 0, errors.New("bootstrap needs at least one resample")
	}
	if err := checkFinite(x); err != nil {
		return 0, 0, 0, err
	}
	if err := checkFinite(y); err != nil {
		return 0, 0, 0, err
	}
	//nolint:gosec // bootstrap resampling needs a seeded, reproducible stream, not unpredictability
	r := rand.New(rand.NewPCG(seed, 0x9e3779b97f4a7c15))
	stats := make([]float64, resamples)
	draw := func(v []float64) float64 {
		var s float64
		for range v {
			s += v[r.IntN(len(v))]
		}
		return s / float64(len(v))
	}
	for i := range stats {
		a := draw(x)
		b := draw(y)
		stats[i] = a - b
	}
	sort.Float64s(stats)
	lo = Quantile7(stats, (1-level)/2)
	hi = Quantile7(stats, (1+level)/2)
	var le, ge int
	for _, d := range stats {
		if d <= 0 {
			le++
		}
		if d >= 0 {
			ge++
		}
	}
	tail := float64(min(le, ge)+1) / float64(resamples+1)
	return lo, hi, math.Min(1, 2*tail), nil
}

// WelchDiff is the Welch t interval for mean(x) - mean(y) at the given level,
// with the two-sided p-value for a zero difference. It needs two samples per
// side, makes no equal-variance assumption, and is the small-sample counterpart
// to the bootstrap: the t quantile carries the uncertainty of an SD estimated
// from two to four runs. With no spread on either side the interval is the
// point difference and p is 0 or 1.
func WelchDiff(x, y []float64, level float64) (lo, hi, p float64, err error) {
	if len(x) < 2 || len(y) < 2 {
		return 0, 0, 0, errors.New("a Welch interval needs at least two samples per side")
	}
	if err := checkFinite(x); err != nil {
		return 0, 0, 0, err
	}
	if err := checkFinite(y); err != nil {
		return 0, 0, 0, err
	}
	if !(level > 0 && level < 1) {
		return 0, 0, 0, errors.New("level must be in (0,1)")
	}
	sx, _ := SampleSD(x)
	sy, _ := SampleSD(y)
	nx, ny := float64(len(x)), float64(len(y))
	a, b := sx*sx/nx, sy*sy/ny
	d := Mean(x) - Mean(y)
	if a+b == 0 {
		if d == 0 {
			return d, d, 1, nil
		}
		return d, d, 0, nil
	}
	se := math.Sqrt(a + b)
	df := (a + b) * (a + b) / (a*a/(nx-1) + b*b/(ny-1))
	q, err := StudentTQuantile(1-(1-level)/2, df)
	if err != nil {
		return 0, 0, 0, err
	}
	return d - q*se, d + q*se, tTwoSidedP(d/se, df), nil
}

func tTwoSidedP(t, df float64) float64 {
	return math.Min(1, 2*(1-studentTCDF(math.Abs(t), df)))
}

// PredictionPValue is the two-sided p-value that one new observation x came
// from the population a replicate baseline was drawn from: the same Student t
// statistic PredictionInterval inverts. It needs n >= 2. With sd == 0 the
// baseline has no spread, so any x other than the mean has p == 0.
func PredictionPValue(x, mean, sd float64, n int) (float64, error) {
	if n < 2 {
		return 0, errors.New("a prediction p-value needs at least two replicates")
	}
	if sd == 0 {
		if x == mean {
			return 1, nil
		}
		return 0, nil
	}
	return tTwoSidedP((x-mean)/(sd*math.Sqrt(1+1/float64(n))), float64(n-1)), nil
}

// HolmAdjust returns Holm's step-down adjusted p-values, in the order given.
// Rejecting every hypothesis whose adjusted p is at most alpha controls the
// probability of ANY false rejection across the family at alpha, with no
// independence assumption.
func HolmAdjust(p []float64) []float64 {
	m := len(p)
	idx := make([]int, m)
	for i := range idx {
		idx[i] = i
	}
	sort.SliceStable(idx, func(a, b int) bool { return p[idx[a]] < p[idx[b]] })
	out := make([]float64, m)
	run := 0.0
	for rank, i := range idx {
		run = math.Max(run, math.Min(1, float64(m-rank)*p[i]))
		out[i] = run
	}
	return out
}

// TheilSen is the Theil-Sen trend of a series sampled at equal steps: the
// median of the slopes between every pair of points, per step. It is robust to
// a few wild windows where a least-squares slope or a split-half difference is
// not. [lo, hi] is the Sen confidence interval at the given level and p the
// two-sided Mann-Kendall p-value for "no trend", both from the normal
// approximation to Kendall's S with the tie correction; the approximation is
// poor below about eight points, so ok is false below four. A flat series
// has slope 0 and p 1.
func TheilSen(y []float64, level float64) (slope, lo, hi, p float64, ok bool) {
	n := len(y)
	if n < 4 || checkFinite(y) != nil || !(level > 0 && level < 1) {
		return 0, 0, 0, 0, false
	}
	slopes := make([]float64, 0, n*(n-1)/2)
	var s float64
	for i := 0; i < n; i++ {
		for j := i + 1; j < n; j++ {
			slopes = append(slopes, (y[j]-y[i])/float64(j-i))
			switch {
			case y[j] > y[i]:
				s++
			case y[j] < y[i]:
				s--
			}
		}
	}
	sort.Float64s(slopes)
	slope = Quantile7(slopes, 0.5)

	// Var(S) = [n(n-1)(2n+5) - sum_t t(t-1)(2t+5)] / 18 over tie groups of y.
	nf := float64(n)
	v := nf * (nf - 1) * (2*nf + 5)
	sorted := append([]float64(nil), y...)
	sort.Float64s(sorted)
	for i := 0; i < n; {
		j := i
		for j < n && sorted[j] == sorted[i] {
			j++
		}
		t := float64(j - i)
		v -= t * (t - 1) * (2*t + 5)
		i = j
	}
	v /= 18
	if v <= 0 {
		return slope, slope, slope, 1, true
	}
	sd := math.Sqrt(v)
	switch {
	case s > 0:
		p = 2 * (1 - normalCDF((s-1)/sd))
	case s < 0:
		p = 2 * (1 - normalCDF((-s-1)/sd))
	default:
		p = 1
	}
	z := normalQuantile(1 - (1-level)/2)
	nn := float64(len(slopes))
	c := z * sd
	// Ranks (1-based) of the interval's ends among the sorted slopes.
	lowRank := math.Max(1, math.Floor((nn-c)/2))
	highRank := math.Min(nn, math.Ceil((nn+c)/2)+1)
	return slope, slopes[int(lowRank)-1], slopes[int(highRank)-1], math.Min(1, p), true
}

func normalCDF(z float64) float64 { return 0.5 * math.Erfc(-z/math.Sqrt2) }

func normalQuantile(p float64) float64 { return math.Sqrt2 * math.Erfinv(2*p-1) }

// PredictionInterval is the normal-theory interval for ONE new observation
// from the population a replicate baseline was drawn from:
// mean ± t(1-α/2, n-1) · sd · sqrt(1 + 1/n). It needs n ≥ 2.
func PredictionInterval(mean, sd float64, n int, alpha float64) (lo, hi float64, err error) {
	if n < 2 {
		return 0, 0, errors.New("a prediction interval needs at least two replicates")
	}
	t, err := StudentTQuantile(1-alpha/2, float64(n-1))
	if err != nil {
		return 0, 0, err
	}
	w := t * sd * math.Sqrt(1+1/float64(n))
	return mean - w, mean + w, nil
}

// StudentTQuantile inverts the Student-t CDF by bisection. The CDF comes from
// the regularised incomplete beta function, evaluated by Lentz's continued
// fraction — no dependency beyond the standard library.
func StudentTQuantile(p, df float64) (float64, error) {
	if !(p > 0 && p < 1) || !(df > 0) {
		return 0, errors.New("StudentTQuantile: p must be in (0,1) and df > 0")
	}
	lo, hi := -1e4, 1e4
	for i := 0; i < 200; i++ {
		mid := (lo + hi) / 2
		if studentTCDF(mid, df) < p {
			lo = mid
		} else {
			hi = mid
		}
		if hi-lo < 1e-13 {
			break
		}
	}
	return (lo + hi) / 2, nil
}

func studentTCDF(t, df float64) float64 {
	x := df / (df + t*t)
	tail := 0.5 * regIncBeta(df/2, 0.5, x)
	if t >= 0 {
		return 1 - tail
	}
	return tail
}

func regIncBeta(a, b, x float64) float64 {
	if x <= 0 {
		return 0
	}
	if x >= 1 {
		return 1
	}
	lga, _ := math.Lgamma(a)
	lgb, _ := math.Lgamma(b)
	lgab, _ := math.Lgamma(a + b)
	front := math.Exp(lgab - lga - lgb + a*math.Log(x) + b*math.Log(1-x))
	if x < (a+1)/(a+b+2) {
		return front * betaCF(a, b, x) / a
	}
	return 1 - front*betaCF(b, a, 1-x)/b
}

func betaCF(a, b, x float64) float64 {
	const eps, tiny = 1e-14, 1e-300
	c, d := 1.0, 1-(a+b)*x/(a+1)
	if math.Abs(d) < tiny {
		d = tiny
	}
	d = 1 / d
	h := d
	for m := 1; m <= 300; m++ {
		fm := float64(m)
		num := fm * (b - fm) * x / ((a + 2*fm - 1) * (a + 2*fm))
		d = 1 + num*d
		if math.Abs(d) < tiny {
			d = tiny
		}
		c = 1 + num/c
		if math.Abs(c) < tiny {
			c = tiny
		}
		d = 1 / d
		h *= d * c
		num = -(a + fm) * (a + b + fm) * x / ((a + 2*fm) * (a + 2*fm + 1))
		d = 1 + num*d
		if math.Abs(d) < tiny {
			d = tiny
		}
		c = 1 + num/c
		if math.Abs(c) < tiny {
			c = tiny
		}
		d = 1 / d
		del := d * c
		h *= del
		if math.Abs(del-1) < eps {
			break
		}
	}
	return h
}

// SplitHalfRelDelta is the steady-state test: the relative difference between
// the mean of the first half of a series and the mean of the second (the
// middle sample of an odd count in neither). ok is false below four samples.
// A value above a few percent says the measurement was still moving.
//
// Deprecated: nothing in this module uses it since the runners' split-half
// drift metrics were retired. Fit TheilSen over window means instead (as
// pkg/compare.Drift does), which gives a slope with an interval and a p-value
// rather than one difference with no sense of its noise.
func SplitHalfRelDelta(x []float64) (relDelta float64, ok bool) {
	k := len(x)
	if k < 4 {
		return 0, false
	}
	m1 := Mean(x[:k/2])
	m2 := Mean(x[k-k/2:])
	den := math.Max(math.Max(math.Abs(m1), math.Abs(m2)), 1e-9)
	return math.Abs(m2-m1) / den, true
}
