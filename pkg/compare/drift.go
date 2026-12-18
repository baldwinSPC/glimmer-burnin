package compare

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"sort"
	"strconv"
	"strings"

	"github.com/baldwinSPC/glimmer-burnin/pkg/contract"
	"github.com/baldwinSPC/glimmer-burnin/pkg/stats"
)

// Drift outcomes. A drift result says whether a metric is trending, not
// whether it differs from a reference, so it has its own two words; MISSING,
// NOT_COMPARABLE and INSUFFICIENT_PRECISION keep their meanings.
const (
	// Drifting: the Theil-Sen slope's interval excludes zero, the Mann-Kendall
	// p-value survives the Holm correction, and the change across the series
	// is beyond the tolerance.
	Drifting Outcome = "DRIFT"
	// Steady: no trend that clears all three.
	Steady Outcome = "STEADY"
)

// MinDriftPoints is the fewest points a series needs before its trend is
// tested. stats.TheilSen's interval and p-value come from the normal
// approximation to Kendall's S, which is poor below about eight points.
const MinDriftPoints = 8

// DriftWindows is how many windows a sampled series is cut into before the
// slope is fitted (see WindowMeans).
const DriftWindows = 16

// Series is one metric's values in time order, the input to Drift.
type Series struct {
	Key    string
	Metric string    // the registry name, for the direction of "worse"
	Step   string    // what one step of the slope is: "run", "segment", "window"
	Values []float64 // in time order, equally spaced in steps
	// NotComparable, when set, is why the points are not one population's
	// trend (the runs were on different configurations).
	NotComparable string
}

// RunSeries is each metric's values across a node's successive runs, in the
// order Collect put them (the terminal envelopes' send times). A metric the
// latest run could not measure cleanly keeps its earlier clean values: a drift
// is about the values, and an errored run contributes none. If the runs'
// fingerprints differ, every series is NOT_COMPARABLE: a trend across a
// kernel or driver change is the change, not the part.
func RunSeries(s *Side) []Series {
	var why string
	for _, f := range s.RunFingerprints {
		if d := DifferingFields(s.RunFingerprints[0], f); len(d) > 0 {
			why = "the runs' fingerprints differ: " + strings.Join(d, ", ")
			break
		}
	}
	out := make([]Series, 0, len(s.Metrics))
	for key, o := range s.Metrics {
		out = append(out, Series{Key: key, Metric: metricOf(key), Step: "run",
			Values: append([]float64(nil), o.Values...), NotComparable: why})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Key < out[j].Key })
	return out
}

// SegmentAttempt is one attempt of a segmented soak, as burnin run's journal
// records it (DIR/journal.json, settled[].Attempts): its number, its phase and
// the metrics that attempt's runner printed for its own window.
type SegmentAttempt struct {
	Attempt int32
	Phase   string
	Metrics map[string]string
}

// SegmentedTest is one segmented soak of a single run: the test, its variant
// cell, and every attempt it made, interruptions included.
type SegmentedTest struct {
	Name        string
	VariantAxes map[string]string
	Attempts    []SegmentAttempt
}

// SegmentSeries is each metric's values across the segments of one run's
// segmented soaks, one point per segment in attempt order, keyed exactly as
// RunSeries keys the run's metrics (test/metric, with the variant suffix). A
// run's envelope carries only the fold over its segments, so across runs a
// 48 h soak is one point; its segments are the series a slope over the soak
// needs.
//
// Only an attempt that measured contributes: Passed or Failed. An attempt
// that ended in Error (an interruption among them) measured nothing
// trustworthy and re-ran the same segment index, and a Skipped one measured
// nothing, so neither is a point and neither leaves a gap. Values that are not
// finite numbers, and identity labels, are skipped as Collect skips them.
func SegmentSeries(tests []SegmentedTest) []Series {
	var out []Series
	for _, t := range tests {
		atts := append([]SegmentAttempt(nil), t.Attempts...)
		sort.SliceStable(atts, func(i, j int) bool { return atts[i].Attempt < atts[j].Attempt })
		vals := map[string][]float64{}
		for _, a := range atts {
			if a.Phase != "Passed" && a.Phase != "Failed" {
				continue
			}
			for metric, raw := range a.Metrics {
				if identityMetrics[metric] {
					continue
				}
				v, err := strconv.ParseFloat(strings.TrimSpace(raw), 64)
				if err != nil || math.IsNaN(v) || math.IsInf(v, 0) {
					continue
				}
				k := Key(contract.TestResult{Name: t.Name, VariantAxes: t.VariantAxes}, metric)
				vals[k] = append(vals[k], v)
			}
		}
		for k, v := range vals {
			out = append(out, Series{Key: k, Metric: metricOf(k), Step: "segment", Values: v})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Key < out[j].Key })
	return out
}

// WindowMeans cuts a sampled series into k consecutive windows of (as nearly
// as possible) equal size and returns each window's mean. Neighbouring samples
// of a soak are strongly correlated, and a trend test on raw samples treats
// them as independent and flags noise; window means are much closer to
// independent, which is what the issue asked for: a slope over windows. With
// fewer than k samples, each sample is its own window.
func WindowMeans(x []float64, k int) []float64 {
	n := len(x)
	if n <= k {
		return append([]float64(nil), x...)
	}
	out := make([]float64, k)
	for w := 0; w < k; w++ {
		lo, hi := w*n/k, (w+1)*n/k
		out[w] = stats.Mean(x[lo:hi])
	}
	return out
}

// telemetryPoint is one line of a soak runner's telemetry.jsonl artifact: the
// GPU soak family's (runners/*/soak_series.h renderArtifact), fabric-soak's
// (runners/fabric-soak/telemetry.go), which share the header line and the
// device/t/warmup fields and differ in the quantity each point carries, or
// p2p-link-soak's, whose lines name a directed link and its window bandwidth
// instead of a device (runners/common/p2p_soak.h renderTelemetry).
type telemetryPoint struct {
	Device        *int     `json:"device"`
	T             float64  `json:"t"`
	Warmup        bool     `json:"warmup"`
	SmMHz         *float64 `json:"smMHz"`
	BandwidthGbps *float64 `json:"bandwidthGbps"`
	Link          *string  `json:"link"`
	BwGBs         *float64 `json:"bwGBs"`
}

// telemetryField is one quantity a telemetry point can carry, and the registry
// metric whose direction says which way is worse.
type telemetryField struct {
	name   string
	metric string
	get    func(*telemetryPoint) *float64
}

var telemetryFields = []telemetryField{
	{"smMHz", "smClockMHz", func(p *telemetryPoint) *float64 { return p.SmMHz }},
	{"bandwidthGbps", "minBandwidthGbps", func(p *telemetryPoint) *float64 { return p.BandwidthGbps }},
}

const (
	telemetryBegin = "-----BEGIN BURNIN ARTIFACT telemetry.jsonl"
	artifactEnd    = "-----END BURNIN ARTIFACT-----"
)

// TelemetrySeries reads a soak runner's telemetry.jsonl artifact (thermal-soak,
// gpu-burn, power-swing and clockprobe, their ROCm forms, fabric-soak and
// p2p-link-soak) and returns, per device and per quantity (the SM clock, or a
// link's per-window bandwidth), the post-warm-up values cut into DriftWindows
// window means, keyed name/smMHz[device=N] or name/bandwidthGbps[device=N].
// p2p-link-soak's artifact yields, per directed link, its window bandwidths,
// keyed name/bwGBs[link=S->D], judged in the direction of
// p2pLinkMinBandwidthGBs (falling is worse). This is the within-soak drift
// test: a slope over windows with an interval, which replaced the runners'
// split-half smClockSteadyStateDeltaPct and bandwidthSteadyStateDeltaPct.
//
// The input may be the artifact itself (one JSON object per line, the first a
// header) or a runner log holding the fenced block, from which only the block
// is read. Any line inside that is not a JSON object, or a point that carries
// no finite quantity, is an error: a series with silently missing points would
// bias the slope it is read for.
func TelemetrySeries(name string, r io.Reader) ([]Series, error) {
	var lines []string
	fenced, inBlock := false, false
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 64*1024), 1024*1024)
	for sc.Scan() {
		l := strings.TrimSpace(sc.Text())
		switch {
		case strings.HasPrefix(l, telemetryBegin):
			fenced, inBlock = true, true
			lines = lines[:0]
		case inBlock && l == artifactEnd:
			inBlock = false
		case inBlock || !fenced:
			lines = append(lines, l)
		}
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}
	if fenced && inBlock {
		return nil, fmt.Errorf("%s: the telemetry.jsonl block is not terminated", name)
	}
	byDev := map[int][]telemetryPoint{}
	byLink := map[string][]telemetryPoint{}
	for i, l := range lines {
		if l == "" {
			continue
		}
		var p telemetryPoint
		dec := json.NewDecoder(strings.NewReader(l))
		if err := dec.Decode(&p); err != nil {
			return nil, fmt.Errorf("%s: telemetry line %d is not a JSON object: %w", name, i+1, err)
		}
		if p.Link != nil {
			if p.BwGBs == nil || math.IsNaN(*p.BwGBs) || math.IsInf(*p.BwGBs, 0) {
				return nil, fmt.Errorf("%s: telemetry line %d has no finite bwGBs", name, i+1)
			}
			if !p.Warmup {
				byLink[*p.Link] = append(byLink[*p.Link], p)
			}
			continue
		}
		if p.Device == nil {
			continue // the header line
		}
		has := false
		for _, f := range telemetryFields {
			if v := f.get(&p); v != nil {
				if math.IsNaN(*v) || math.IsInf(*v, 0) {
					return nil, fmt.Errorf("%s: telemetry line %d has a non-finite %s", name, i+1, f.name)
				}
				has = true
			}
		}
		if !has {
			return nil, fmt.Errorf("%s: telemetry line %d has no smMHz or bandwidthGbps", name, i+1)
		}
		if !p.Warmup {
			byDev[*p.Device] = append(byDev[*p.Device], p)
		}
	}
	if len(byDev) == 0 && len(byLink) == 0 {
		return nil, fmt.Errorf("%s: no post-warm-up telemetry points", name)
	}
	devs := make([]int, 0, len(byDev))
	for d := range byDev {
		devs = append(devs, d)
	}
	sort.Ints(devs)
	var out []Series
	for _, d := range devs {
		pts := byDev[d]
		sort.SliceStable(pts, func(i, j int) bool { return pts[i].T < pts[j].T })
		for _, f := range telemetryFields {
			var x []float64
			for i := range pts {
				if v := f.get(&pts[i]); v != nil {
					x = append(x, *v)
				}
			}
			if len(x) == 0 {
				continue
			}
			means := WindowMeans(x, DriftWindows)
			for w, m := range means {
				// Every point is finite, but a window's sum can still overflow
				// (values near MaxFloat64): an Inf mean is a missing point too.
				if math.IsNaN(m) || math.IsInf(m, 0) {
					return nil, fmt.Errorf("%s: device %d window %d's mean %s is not finite", name, d, w, f.name)
				}
			}
			out = append(out, Series{
				Key:    name + "/" + f.name + "[device=" + strconv.Itoa(d) + "]",
				Metric: f.metric,
				Step:   "window",
				Values: means,
			})
		}
	}
	links := make([]string, 0, len(byLink))
	for l := range byLink {
		links = append(links, l)
	}
	sort.Strings(links)
	for _, l := range links {
		pts := byLink[l]
		sort.SliceStable(pts, func(i, j int) bool { return pts[i].T < pts[j].T })
		x := make([]float64, len(pts))
		for i, p := range pts {
			x[i] = *p.BwGBs
		}
		out = append(out, Series{
			Key:    name + "/bwGBs[link=" + l + "]",
			Metric: "p2pLinkMinBandwidthGBs",
			Step:   "window",
			Values: WindowMeans(x, DriftWindows),
		})
	}
	return out, nil
}

// Drift tests every series for a monotone trend and reports the Theil-Sen
// slope with its Sen interval at 1-Alpha. All the series tested in one call are
// one family, Holm-corrected together exactly as a comparison's metrics are, so
// a call over many metrics does not flag one by chance. A series is DRIFT only
// if all three hold: its Holm-adjusted Mann-Kendall p is at most Alpha, its
// slope interval excludes zero, and the change across the series
// (slope x (points-1), relative to the series' median) is beyond the metric's
// tolerance. Otherwise it is STEADY. Fewer than MinDriftPoints points is
// INSUFFICIENT_PRECISION.
//
// RelDelta is that change across the series; Reference is the median and
// Current the last point. A DRIFT's Cause says which way it went and, for a
// metric with a direction, whether that is the worse way. Drift is evidence,
// never enforced: a soak can settle, and a fleet's runs can trend for reasons
// a single node does not explain.
func Drift(series []Series, o Options) []Result {
	out := make([]Result, 0, len(series))
	type pending struct {
		idx    int
		p      float64
		excl0  bool
		change float64 // relative, NaN when the median is zero
		slope  float64
		tol    float64
		dir    Direction
	}
	var fam []pending
	for _, s := range series {
		r := Result{Key: s.Key, Method: "theil_sen"}
		n := len(s.Values)
		if n > 0 {
			r.Current = fp(s.Values[n-1])
		}
		switch {
		case n == 0:
			r.Outcome, r.Cause = Missing, "no clean values"
		case s.NotComparable != "":
			r.Outcome, r.Cause = NotComparable, s.NotComparable
		case n < MinDriftPoints:
			r.Outcome, r.Cause = InsufficientPrecision, fmt.Sprintf(
				"%d point(s): a trend needs at least %d", n, MinDriftPoints)
		default:
			slope, lo, hi, p, ok := stats.TheilSen(s.Values, 1-o.Alpha)
			if !ok {
				r.Outcome, r.Cause = UnusableInput, "the series is not finite"
				break
			}
			med := stats.Median(s.Values)
			r.Reference = fp(med)
			r.Slope = fp(slope)
			r.Points = n
			r.Step = s.Step
			r.Interval = []float64{lo, hi}
			change := math.NaN()
			if med != 0 {
				change = slope * float64(n-1) / math.Abs(med)
				r.RelDelta = fp(change)
			}
			fam = append(fam, pending{idx: len(out), p: p, excl0: lo > 0 || hi < 0, change: change,
				slope: slope, tol: o.tolFor(s.Key), dir: DirectionOf(s.Metric)})
		}
		out = append(out, r)
	}
	ps := make([]float64, len(fam))
	for i, f := range fam {
		ps[i] = f.p
	}
	adj := stats.HolmAdjust(ps)
	for i, f := range fam {
		r := &out[f.idx]
		r.P, r.AdjustedP = fp(f.p), fp(adj[i])
		withinTol := !math.IsNaN(f.change) && math.Abs(f.change) <= f.tol
		if adj[i] > o.Alpha || !f.excl0 || withinTol || f.slope == 0 {
			r.Outcome = Steady
			continue
		}
		r.Outcome = Drifting
		way := "rising"
		if f.slope < 0 {
			way = "falling"
		}
		switch {
		case f.dir == Neutral:
			r.Cause = way
		case (f.slope < 0) == (f.dir == HigherIsBetter):
			r.Cause = way + ", the worse direction"
		default:
			r.Cause = way + ", the better direction"
		}
	}
	return sortResults(out)
}
