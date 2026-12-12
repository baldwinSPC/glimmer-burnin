package stats

import (
	"math"
	"testing"
)

func near(a, b, tol float64) bool { return math.Abs(a-b) <= tol }

// Published values, the vectors the source toolkit pins.
func TestStudentTQuantileMatchesTables(t *testing.T) {
	for _, c := range []struct{ p, df, want float64 }{
		{0.975, 10, 2.2281}, {0.975, 2, 4.3027}, {0.975, 1, 12.7062}, {0.95, 30, 1.6973},
		{0.975, 1e6, 1.9600},
	} {
		got, err := StudentTQuantile(c.p, c.df)
		if err != nil || !near(got, c.want, 5e-4) {
			t.Errorf("t(%v, %v) = %v, %v; want %v", c.p, c.df, got, err, c.want)
		}
	}
}

func TestLocationAndSpread(t *testing.T) {
	x := []float64{10, 12, 11.5, 9.5, 13}
	if m := Mean(x); !near(m, 11.2, 1e-12) {
		t.Errorf("mean %v", m)
	}
	sd, ok := SampleSD(x)
	if !ok || !near(sd, 1.4405, 1e-4) {
		t.Errorf("sd %v %v", sd, ok)
	}
	if _, ok := SampleSD([]float64{5}); ok {
		t.Error("one sample produced a spread")
	}
	if _, ok := CV([]float64{-1, 1}); ok {
		t.Error("a zero mean produced a CV")
	}
	if q := Quantile7([]float64{1, 2, 3, 4}, 0.25); !near(q, 1.75, 1e-12) {
		t.Errorf("type-7 q25 = %v, want 1.75", q)
	}
	if m := TrimmedMean([]float64{1, 2, 3, 4, 100}, 0.2); !near(m, 3, 1e-12) {
		t.Errorf("trimmed mean %v", m)
	}
}

func TestPredictionInterval(t *testing.T) {
	lo, hi, err := PredictionInterval(100, 2, 11, 0.05)
	w := 2.2281 * 2 * math.Sqrt(1+1.0/11)
	if err != nil || !near(lo, 100-w, 1e-3) || !near(hi, 100+w, 1e-3) {
		t.Errorf("PI = [%v, %v] %v", lo, hi, err)
	}
	if _, _, err := PredictionInterval(100, 2, 1, 0.05); err == nil {
		t.Error("one replicate produced an interval")
	}
}

func TestBootstrapIsReproducibleAndDetectsAShift(t *testing.T) {
	a := []float64{97.5, 97.6, 97.4, 97.5, 97.55}
	b := []float64{90.1, 90.3, 90.0, 90.2, 90.15}
	lo1, hi1, c1, err := BootstrapDiffCI(a, b, 2000, 0.95, 7)
	lo2, hi2, _, _ := BootstrapDiffCI(a, b, 2000, 0.95, 7)
	if err != nil || lo1 != lo2 || hi1 != hi2 {
		t.Fatalf("not reproducible: [%v,%v] vs [%v,%v] %v", lo1, hi1, lo2, hi2, err)
	}
	if !c1 || lo1 < 7 || hi1 > 7.7 {
		t.Errorf("a 7.3-unit shift gave [%v, %v] conclusive=%v", lo1, hi1, c1)
	}
	_, _, c, _ := BootstrapDiffCI(a, a, 2000, 0.95, 7)
	if c {
		t.Error("identical samples were called different")
	}
	if _, _, _, err := BootstrapDiffCI([]float64{math.NaN()}, a, 10, 0.95, 1); err == nil {
		t.Error("a NaN sample was accepted")
	}
}

func TestSplitHalf(t *testing.T) {
	if d, ok := SplitHalfRelDelta([]float64{80, 80, 80, 80, 80}); !ok || d != 0 {
		t.Errorf("flat series: %v %v", d, ok)
	}
	if d, _ := SplitHalfRelDelta([]float64{100, 100, 90, 80}); !near(d, 0.15, 1e-12) {
		t.Errorf("declining series: %v, want 0.15", d)
	}
	if _, ok := SplitHalfRelDelta([]float64{1, 2, 3}); ok {
		t.Error("three samples judged")
	}
}

func TestMADIgnoresOneWildValue(t *testing.T) {
	// median 101, deviations 1,0,1,2,91 -> median deviation 1.
	if got := MAD([]float64{100, 101, 102, 103, 10}); got != 1 {
		t.Errorf("MAD = %v, want 1", got)
	}
	if got := MAD([]float64{5, 5, 5}); got != 0 {
		t.Errorf("MAD of a constant = %v, want 0", got)
	}
	if got := MAD(nil); !math.IsNaN(got) {
		t.Errorf("MAD(nil) = %v, want NaN", got)
	}
}

// Welch on [1,2,3] against [4,5,6]: both variances are 1, so se = sqrt(2/3),
// df = 4, t = -3.674 and the 95% half-width is 2.7764 * 0.8165 = 2.2672. The
// two-sided p for t = 3.674 on 4 df is 0.0213 (published t tables).
func TestWelchDiffKnownAnswer(t *testing.T) {
	lo, hi, p, err := WelchDiff([]float64{1, 2, 3}, []float64{4, 5, 6}, 0.95)
	if err != nil || !near(lo, -5.2672, 2e-3) || !near(hi, -0.7328, 2e-3) || !near(p, 0.0213, 5e-4) {
		t.Errorf("WelchDiff = [%v, %v] p=%v, %v", lo, hi, p, err)
	}
	if _, _, _, err := WelchDiff([]float64{1}, []float64{4, 5}, 0.95); err == nil {
		t.Error("one sample on a side was accepted")
	}
	// No spread anywhere: the point difference, decided exactly.
	lo, hi, p, _ = WelchDiff([]float64{5, 5}, []float64{4, 4}, 0.95)
	if lo != 1 || hi != 1 || p != 0 {
		t.Errorf("constant samples: [%v, %v] p=%v", lo, hi, p)
	}
	if _, _, p, _ = WelchDiff([]float64{5, 5}, []float64{5, 5}, 0.95); p != 1 {
		t.Errorf("identical constants p=%v", p)
	}
}

// At n = 3 per side the t interval must be wider than the bootstrap's: that is
// the anticonservatism the fallback exists to remove.
func TestWelchIsWiderThanTheBootstrapAtSmallN(t *testing.T) {
	x, y := []float64{10, 11, 12}, []float64{10.5, 11.5, 12.5}
	wl, wh, _, _ := WelchDiff(x, y, 0.95)
	bl, bh, _, err := BootstrapDiffTest(x, y, 10000, 0.95, 3)
	if err != nil || wh-wl <= bh-bl {
		t.Errorf("welch width %v, bootstrap width %v, %v", wh-wl, bh-bl, err)
	}
}

func TestBootstrapPValueAgreesWithTheInterval(t *testing.T) {
	a := []float64{10, 10.1, 9.9, 10.05, 9.95, 10.02}
	b := []float64{12, 12.1, 11.9, 12.05, 11.95, 12.02}
	lo, hi, p, err := BootstrapDiffTest(a, b, 4000, 0.95, 11)
	if err != nil || !(hi < 0) || p > 0.01 {
		t.Errorf("a clear shift: [%v, %v] p=%v %v", lo, hi, p, err)
	}
	lo2, hi2, p2, _ := BootstrapDiffTest(a, b, 4000, 0.95, 11)
	if lo != lo2 || hi != hi2 || p != p2 {
		t.Error("the bootstrap p-value is not reproducible from the seed")
	}
	if _, _, p, _ = BootstrapDiffTest(a, a, 4000, 0.95, 11); p < 0.5 {
		t.Errorf("one sample against itself: p=%v", p)
	}
}

// Prediction interval and p-value are one statistic: a point exactly on the
// interval's edge has p == alpha.
func TestPredictionPValueInvertsThePredictionInterval(t *testing.T) {
	lo, hi, _ := PredictionInterval(100, 5, 6, 0.05)
	for _, x := range []float64{lo, hi} {
		p, err := PredictionPValue(x, 100, 5, 6)
		if err != nil || !near(p, 0.05, 1e-6) {
			t.Errorf("p at %v = %v, %v", x, p, err)
		}
	}
	if p, _ := PredictionPValue(100, 100, 5, 6); !near(p, 1, 1e-12) {
		t.Errorf("p at the mean = %v", p)
	}
	if p, _ := PredictionPValue(101, 100, 0, 6); p != 0 {
		t.Errorf("no spread, off the mean: p = %v", p)
	}
	if _, err := PredictionPValue(1, 1, 1, 1); err == nil {
		t.Error("n = 1 accepted")
	}
}

// Worked by hand: sorted p = .005 .01 .03 .04 with m = 4 gives
// 4*.005 = .02, 3*.01 = .03, 2*.03 = .06, max(.06, 1*.04) = .06.
func TestHolmAdjust(t *testing.T) {
	got := HolmAdjust([]float64{0.01, 0.04, 0.03, 0.005})
	want := []float64{0.03, 0.06, 0.06, 0.02}
	for i := range want {
		if !near(got[i], want[i], 1e-12) {
			t.Fatalf("HolmAdjust = %v, want %v", got, want)
		}
	}
	if got := HolmAdjust([]float64{0.6, 0.9}); got[0] != 1 || got[1] != 1 {
		t.Errorf("capped values = %v", got)
	}
	if got := HolmAdjust(nil); len(got) != 0 {
		t.Errorf("empty family = %v", got)
	}
}

func TestTheilSenKnownAnswers(t *testing.T) {
	// A perfect line: every pairwise slope is 1, so the interval collapses.
	s, lo, hi, p, ok := TheilSen([]float64{1, 2, 3, 4, 5, 6, 7, 8}, 0.95)
	if !ok || s != 1 || lo != 1 || hi != 1 || p > 0.001 {
		t.Errorf("line: %v [%v, %v] p=%v ok=%v", s, lo, hi, p, ok)
	}
	// One wild window moves a least-squares slope; the median of 28 pairwise
	// slopes stays at 1 (computed independently).
	s, lo, hi, _, ok = TheilSen([]float64{0, 1, 2, 3, 100, 5, 6, 7}, 0.95)
	if !ok || s != 1 || lo > 1 || hi < 1 {
		t.Errorf("outlier: %v [%v, %v]", s, lo, hi)
	}
	// Alternating up/down noise on a unit trend.
	s, _, _, p, _ = TheilSen([]float64{1, 3, 2, 5, 4, 7, 6, 9}, 0.95)
	if s != 1 || p > 0.05 {
		t.Errorf("noisy trend: slope %v p %v", s, p)
	}
	// Flat: slope 0, no evidence of a trend.
	s, lo, hi, p, ok = TheilSen([]float64{10, 10, 10, 10, 10}, 0.95)
	if !ok || s != 0 || lo != 0 || hi != 0 || p != 1 {
		t.Errorf("flat: %v [%v, %v] p=%v", s, lo, hi, p)
	}
	// A falling series has a negative slope whose interval stays below zero.
	s, _, hi, _, _ = TheilSen([]float64{9, 8, 7, 6, 5, 4, 3, 2, 1, 0}, 0.95)
	if s != -1 || hi >= 0 {
		t.Errorf("falling: %v hi=%v", s, hi)
	}
	if _, _, _, _, ok = TheilSen([]float64{1, 2, 3}, 0.95); ok {
		t.Error("three points accepted")
	}
}
