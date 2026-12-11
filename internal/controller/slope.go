package controller

import (
	"fmt"
	"math"
	"strconv"
	"strings"
)

// ─── Trends across segments ───────────────────────────────────────────────────
//
// A soak that holds its clock and throughput for hours and then slides is a part
// that is degrading, and a floor on the WORST window fires only once it has slid
// far enough. These slopes say it is sliding while the floor still passes.
//
// Each clean segment contributes one point per series: x is the segment's
// midpoint in hours of soak, y is that segment's folded value (already the worst
// device's, because the runner folds devices before it prints). The fit is
// ordinary least squares, kept as running sums in the persisted aggregate so it
// survives attempt truncation (the history keeps only the first and last
// segments) and a controller restart; the sums are the registered
// <name>SlopeState metric. The gateable result is the slope as a percentage of
// the series mean per hour, so one threshold means the same thing on a 300 W
// part and a 700 W one.

// slopeMinPoints is the fewest segments a slope is reported from. Two points
// always fit a line perfectly and say nothing about a trend.
const slopeMinPoints = 3

type slopeSeries struct {
	// sources are the segment metrics the series reads, first present wins:
	// thermal-soak and power-swing report sustainedThroughputTflops, gpu-burn
	// throughputTflops.
	sources []string
	slope   string
	state   string
}

var slopeSeriesList = []slopeSeries{
	{[]string{"sustainedThroughputTflops", "throughputTflops"}, "throughputSlopePctPerHour", "throughputSlopeState"},
	{[]string{"gpuTempC"}, "tempSlopePctPerHour", "tempSlopeState"},
	{[]string{"sustainedClockPct"}, "clockSlopePctPerHour", "clockSlopeState"},
}

// foldSlopes adds one clean segment's points to the running regressions and
// refreshes the slope metrics. index is the segment's zero-based position and
// segSeconds its length. A series the segment did not report is left untouched,
// never filled with a zero: a segment that measured nothing contributes no
// point.
func foldSlopes(agg, segment map[string]string, index, segSeconds int32) map[string]string {
	if segSeconds <= 0 || index < 0 {
		return agg
	}
	x := (float64(index) + 0.5) * float64(segSeconds) / 3600
	var out map[string]string
	for _, s := range slopeSeriesList {
		y, ok := firstFinite(segment, s.sources)
		if !ok {
			continue
		}
		st, _ := parseSlopeState(agg[s.state])
		st.n++
		st.sx += x
		st.sy += y
		st.sxx += x * x
		st.sxy += x * y
		if out == nil {
			out = make(map[string]string, len(agg)+6)
			for k, v := range agg {
				out[k] = v
			}
		}
		out[s.state] = st.String()
		if pct, ok := st.slopePctPerHour(); ok {
			out[s.slope] = strconv.FormatFloat(pct, 'f', -1, 64)
		}
	}
	if out == nil {
		return agg
	}
	return out
}

func firstFinite(m map[string]string, names []string) (float64, bool) {
	for _, n := range names {
		if raw, ok := m[n]; ok {
			if v, ok := finiteValue(raw); ok {
				return v, true
			}
		}
	}
	return 0, false
}

type slopeState struct {
	n                int
	sx, sy, sxx, sxy float64
}

func (s slopeState) String() string {
	f := func(v float64) string { return strconv.FormatFloat(v, 'g', -1, 64) }
	return fmt.Sprintf("%d,%s,%s,%s,%s", s.n, f(s.sx), f(s.sy), f(s.sxx), f(s.sxy))
}

func parseSlopeState(raw string) (slopeState, bool) {
	parts := strings.Split(raw, ",")
	if len(parts) != 5 {
		return slopeState{}, false
	}
	n, err := strconv.Atoi(parts[0])
	if err != nil || n < 0 {
		return slopeState{}, false
	}
	st := slopeState{n: n}
	for i, dst := range []*float64{&st.sx, &st.sy, &st.sxx, &st.sxy} {
		v, ok := finiteValue(parts[i+1])
		if !ok {
			return slopeState{}, false
		}
		*dst = v
	}
	return st, true
}

// slopePctPerHour is the fitted slope over the series mean, in percent per
// hour. It reports false below slopeMinPoints, for a degenerate x spread and
// for a zero mean, so a gate on it fails closed instead of reading a number
// nothing established.
func (s slopeState) slopePctPerHour() (float64, bool) {
	if s.n < slopeMinPoints {
		return 0, false
	}
	n := float64(s.n)
	den := n*s.sxx - s.sx*s.sx
	mean := s.sy / n
	if den <= 0 || mean == 0 {
		return 0, false
	}
	slope := (n*s.sxy - s.sx*s.sy) / den
	pct := 100 * slope / math.Abs(mean)
	if math.IsNaN(pct) || math.IsInf(pct, 0) {
		return 0, false
	}
	return pct, true
}
