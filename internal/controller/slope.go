package controller

import (
	"encoding/json"
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"

	"github.com/baldwinSPC/glimmer-burnin/pkg/runner"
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
	// sources are the segment metrics the node-level series reads, first present
	// wins: thermal-soak and power-swing report sustainedThroughputTflops,
	// gpu-burn throughputTflops.
	sources []string
	// deviceKeys are the raw keys the same quantity has in per-device.json.
	deviceKeys []string
	slope      string
	state      string
	worstIdx   string
	// risingIsWorse is true for temperature, where the worst device is the one
	// whose slope is most positive; for throughput and clock it is the most
	// negative.
	risingIsWorse bool
}

var slopeSeriesList = []slopeSeries{
	{[]string{"sustainedThroughputTflops", "throughputTflops"}, []string{"sustained_throughput_tflops", "tflops"},
		"throughputSlopePctPerHour", "throughputSlopeState", "throughputSlopeWorstDeviceIndex", false},
	{[]string{"gpuTempC"}, []string{"peak_temp_c", "gpu_temp_c"},
		"tempSlopePctPerHour", "tempSlopeState", "tempSlopeWorstDeviceIndex", true},
	{[]string{"sustainedClockPct"}, []string{"sustained_clock_pct"},
		"clockSlopePctPerHour", "clockSlopeState", "clockSlopeWorstDeviceIndex", false},
}

// nodeSeries is the state entry for the node-level (already device-folded)
// series, used when a segment carried no per-device table. Real devices are >= 0.
const nodeSeries = -1

// deviceReadings is device index -> raw key -> value, read from a segment's
// per-device.json artifact.
type deviceReadings map[int]map[string]float64

// deviceSeries extracts per-device.json from a segment's artifacts. Absent,
// dropped (oversized) or unparseable yields nil: the segment then feeds only
// the node-level series, never a guess about which device did what.
func deviceSeries(arts []runner.Artifact) deviceReadings {
	for _, a := range arts {
		if a.Name != "per-device.json" || a.Dropped != "" || a.Payload == "" {
			continue
		}
		var rows []struct {
			Index  int                 `json:"index"`
			Values map[string]*float64 `json:"values"`
		}
		if err := json.Unmarshal([]byte(a.Payload), &rows); err != nil {
			return nil
		}
		out := deviceReadings{}
		for _, r := range rows {
			vals := map[string]float64{}
			for k, v := range r.Values {
				if v != nil && !math.IsNaN(*v) && !math.IsInf(*v, 0) {
					vals[k] = *v
				}
			}
			out[r.Index] = vals
		}
		return out
	}
	return nil
}

// foldSlopes adds one clean segment's points to the running regressions and
// refreshes the slope metrics. index is the segment's zero-based position and
// segSeconds its length. A series the segment did not report is left untouched,
// never filled with a zero: a segment that measured nothing contributes no
// point, and a device missing from a segment's table contributes none to its
// own fit.
//
// Per-device points are used when the segment carried them, and the slope
// reported is the WORST device's, with its index beside it. A segment with no
// per-device table feeds the node-level (device-folded) fit instead, which is
// reported only while no device has three points of its own.
func foldSlopes(agg, segment map[string]string, devs deviceReadings, index, segSeconds int32) map[string]string {
	if segSeconds <= 0 || index < 0 {
		return agg
	}
	x := (float64(index) + 0.5) * float64(segSeconds) / 3600
	var out map[string]string
	for _, s := range slopeSeriesList {
		points := map[int]float64{}
		for idx, vals := range devs {
			if idx < 0 {
				continue
			}
			if y, ok := firstFiniteKey(vals, s.deviceKeys); ok {
				points[idx] = y
			}
		}
		if len(points) == 0 {
			if y, ok := firstFinite(segment, s.sources); ok {
				points[nodeSeries] = y
			}
		}
		if len(points) == 0 {
			continue
		}
		states := parseSlopeStates(agg[s.state])
		for idx, y := range points {
			st := states[idx]
			st.n++
			st.sx += x
			st.sy += y
			st.sxx += x * x
			st.sxy += x * y
			states[idx] = st
		}
		if out == nil {
			out = make(map[string]string, len(agg)+6)
			for k, v := range agg {
				out[k] = v
			}
		}
		out[s.state] = formatSlopeStates(states)
		delete(out, s.slope)
		delete(out, s.worstIdx)
		if pct, idx, ok := worstSlope(states, s.risingIsWorse); ok {
			out[s.slope] = strconv.FormatFloat(pct, 'f', -1, 64)
			if idx != nodeSeries {
				out[s.worstIdx] = strconv.Itoa(idx)
			}
		}
	}
	if out == nil {
		return agg
	}
	return out
}

// worstSlope picks the worst device's slope (ties go to the lowest index, so
// the answer is stable), or the node-level fit when no device has enough
// points.
func worstSlope(states map[int]slopeState, risingIsWorse bool) (float64, int, bool) {
	idxs := make([]int, 0, len(states))
	for idx := range states {
		if idx != nodeSeries {
			idxs = append(idxs, idx)
		}
	}
	sort.Ints(idxs)
	best, bestIdx, found := 0.0, 0, false
	for _, idx := range idxs {
		pct, ok := states[idx].slopePctPerHour()
		if !ok {
			continue
		}
		if !found || (risingIsWorse && pct > best) || (!risingIsWorse && pct < best) {
			best, bestIdx, found = pct, idx, true
		}
	}
	if found {
		return best, bestIdx, true
	}
	if st, ok := states[nodeSeries]; ok {
		if pct, ok := st.slopePctPerHour(); ok {
			return pct, nodeSeries, true
		}
	}
	return 0, 0, false
}

func firstFiniteKey(m map[string]float64, names []string) (float64, bool) {
	for _, n := range names {
		if v, ok := m[n]; ok {
			return v, true
		}
	}
	return 0, false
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

// formatSlopeStates renders "idx:n,sx,sy,sxx,sxy" entries joined by ";", in
// index order so the stored string is deterministic.
func formatSlopeStates(states map[int]slopeState) string {
	idxs := make([]int, 0, len(states))
	for idx := range states {
		idxs = append(idxs, idx)
	}
	sort.Ints(idxs)
	parts := make([]string, 0, len(idxs))
	for _, idx := range idxs {
		parts = append(parts, strconv.Itoa(idx)+":"+states[idx].String())
	}
	return strings.Join(parts, ";")
}

func parseSlopeStates(raw string) map[int]slopeState {
	out := map[int]slopeState{}
	for _, part := range strings.Split(raw, ";") {
		k, v, ok := strings.Cut(part, ":")
		if !ok {
			continue
		}
		idx, err := strconv.Atoi(k)
		if err != nil {
			continue
		}
		if st, ok := parseSlopeState(v); ok {
			out[idx] = st
		}
	}
	return out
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
