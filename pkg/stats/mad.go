package stats

import (
	"math"
	"sort"
)

// MADToSigma scales a median absolute deviation to the standard deviation of a
// normal distribution (1 / Phi^-1(3/4)), so "k MADs" reads as "k sigmas" on
// well-behaved data while a single wild run cannot move it.
const MADToSigma = 1.4826

// MAD is the median absolute deviation from the median, unscaled. It is the
// spread a calibration should trust: one bad run among five moves the sample SD
// a great deal and the MAD not at all. Empty input gives NaN.
func MAD(x []float64) float64 {
	if len(x) == 0 {
		return math.NaN()
	}
	m := Median(x)
	d := make([]float64, len(x))
	for i, v := range x {
		d[i] = math.Abs(v - m)
	}
	sort.Float64s(d)
	return Quantile7(d, 0.5)
}
