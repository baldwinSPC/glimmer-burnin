package history

import (
	"math"
	"sort"
	"strings"
	"time"
)

// Filter narrows points and node runs. Empty fields match everything.
type Filter struct {
	Node, Model, Metric, Test string
	Since, Until              time.Time
}

func (f Filter) time(t time.Time) bool {
	return (f.Since.IsZero() || !t.Before(f.Since)) && (f.Until.IsZero() || t.Before(f.Until))
}

func (f Filter) matchModel(m string) bool {
	return f.Model == "" || m == f.Model || (m == "" && f.Model == UnknownModel)
}

// UnknownModel is how a node with no recorded model is labelled, and what
// --model must be given to select those nodes.
const UnknownModel = "unknown"

// Points returns the points matching f, in time order.
func (f Filter) Points(in []Point) []Point {
	var out []Point
	for _, p := range in {
		if f.time(p.Time) && f.matchModel(p.Model) &&
			(f.Node == "" || p.Node == f.Node) &&
			(f.Metric == "" || p.Metric == f.Metric) &&
			(f.Test == "" || p.Test == f.Test) {
			out = append(out, p)
		}
	}
	return out
}

// NodeRuns returns the node runs matching f.
func (f Filter) NodeRuns(in []NodeRun) []NodeRun {
	var out []NodeRun
	for _, r := range in {
		if f.time(r.Time) && f.matchModel(r.Model) && (f.Node == "" || r.Node == f.Node) {
			out = append(out, r)
		}
	}
	return out
}

// ModelStat is one model's acceptance record.
type ModelStat struct {
	Model                             string
	Passed, Failed, Errored, Unjudged int
	// PassRate is Passed/(Passed+Failed), or -1 when neither happened. Errored
	// and Unjudged runs measured nothing about the hardware, so they stay out of
	// the rate and are reported beside it instead.
	PassRate float64
	// MedianAcceptSeconds is the median time from a node's first run to its
	// first Passed, over nodes that were accepted; -1 when none was.
	MedianAcceptSeconds float64
	Nodes               int
}

// Offender is a node that keeps failing.
type Offender struct {
	Node, Model string
	Failures    int
	LastFailed  time.Time
	Metrics     []string
}

// Outlier is a node whose latest reading sits far from its model's.
type Outlier struct {
	Model, Metric, Node, Unit string
	Value, Median             float64
	Score                     float64
}

// MonthRate is one month's pass rate for one model.
type MonthRate struct {
	Month  time.Time
	Passed int
	Failed int
}

// Fleet is everything the dashboard shows.
type Fleet struct {
	From, To     time.Time
	Models       []ModelStat
	Offenders    []Offender
	Outliers     []Outlier
	Monthly      map[string][]MonthRate
	BaselineRuns int
	Nodes        int
}

// MinRepeatFailures is how many failed runs make a node a repeat offender.
const MinRepeatFailures = 2

// minOutlierNodes is the fewest nodes a model needs before "far from the rest"
// means anything.
const minOutlierNodes = 4

// outlierScore is the modified z-score above which a reading is flagged.
const outlierScore = 3.5

// Summarise builds the fleet view. Runs that gated nothing (baseline) are
// counted but never enter an acceptance rate: their Passed certifies nothing.
func Summarise(points []Point, runs []NodeRun) Fleet {
	f := Fleet{Monthly: map[string][]MonthRate{}}
	models := map[string]*ModelStat{}
	nodeSet := map[string]bool{}
	firstSeen := map[string]time.Time{}
	accepted := map[string]time.Time{}
	nodeModel := map[string]string{}
	acceptBy := map[string][]float64{}
	off := map[string]*Offender{}
	offMetrics := map[string]map[string]bool{}
	monthly := map[string]map[time.Time]*MonthRate{}

	for _, r := range runs {
		if f.From.IsZero() || r.Time.Before(f.From) {
			f.From = r.Time
		}
		if r.Time.After(f.To) {
			f.To = r.Time
		}
		nodeSet[r.Node] = true
		if r.Baseline {
			f.BaselineRuns++
			continue
		}
		model := r.Model
		if model == "" {
			model = UnknownModel
		}
		nodeModel[r.Node] = model
		ms := models[model]
		if ms == nil {
			ms = &ModelStat{Model: model}
			models[model] = ms
		}
		if t, ok := firstSeen[r.Node]; !ok || r.Time.Before(t) {
			firstSeen[r.Node] = r.Time
		}
		switch r.Outcome {
		case OutcomePassed:
			ms.Passed++
			if t, ok := accepted[r.Node]; !ok || r.Time.Before(t) {
				accepted[r.Node] = r.Time
			}
		case OutcomeFailed:
			ms.Failed++
			o := off[r.Node]
			if o == nil {
				o = &Offender{Node: r.Node, Model: model}
				off[r.Node] = o
				offMetrics[r.Node] = map[string]bool{}
			}
			o.Failures++
			if r.Time.After(o.LastFailed) {
				o.LastFailed = r.Time
			}
			for _, m := range r.FailedMetrics {
				offMetrics[r.Node][m] = true
			}
		case OutcomeError:
			ms.Errored++
		default:
			ms.Unjudged++
		}
		if r.Outcome == OutcomePassed || r.Outcome == OutcomeFailed {
			month := time.Date(r.Time.Year(), r.Time.Month(), 1, 0, 0, 0, 0, time.UTC)
			if monthly[model] == nil {
				monthly[model] = map[time.Time]*MonthRate{}
			}
			mr := monthly[model][month]
			if mr == nil {
				mr = &MonthRate{Month: month}
				monthly[model][month] = mr
			}
			if r.Outcome == OutcomePassed {
				mr.Passed++
			} else {
				mr.Failed++
			}
		}
	}
	f.Nodes = len(nodeSet)

	nodesPer := map[string]int{}
	for n, m := range nodeModel {
		nodesPer[m]++
		if t, ok := accepted[n]; ok {
			acceptBy[m] = append(acceptBy[m], t.Sub(firstSeen[n]).Seconds())
		}
	}
	for m, ms := range models {
		ms.Nodes = nodesPer[m]
		ms.PassRate = -1
		if d := ms.Passed + ms.Failed; d > 0 {
			ms.PassRate = float64(ms.Passed) / float64(d)
		}
		ms.MedianAcceptSeconds = -1
		if v := acceptBy[m]; len(v) > 0 {
			ms.MedianAcceptSeconds = median(v)
		}
		f.Models = append(f.Models, *ms)
	}
	sort.Slice(f.Models, func(i, j int) bool { return f.Models[i].Model < f.Models[j].Model })

	for n, o := range off {
		if o.Failures < MinRepeatFailures {
			continue
		}
		for m := range offMetrics[n] {
			o.Metrics = append(o.Metrics, m)
		}
		sort.Strings(o.Metrics)
		f.Offenders = append(f.Offenders, *o)
	}
	sort.Slice(f.Offenders, func(i, j int) bool {
		a, b := f.Offenders[i], f.Offenders[j]
		if a.Failures != b.Failures {
			return a.Failures > b.Failures
		}
		return a.Node < b.Node
	})

	for m, byMonth := range monthly {
		for _, mr := range byMonth {
			f.Monthly[m] = append(f.Monthly[m], *mr)
		}
		sort.Slice(f.Monthly[m], func(i, j int) bool { return f.Monthly[m][i].Month.Before(f.Monthly[m][j].Month) })
	}

	f.Outliers = outliers(points)
	return f
}

func outliers(points []Point) []Outlier {
	type key struct{ model, metric string }
	last := map[key]map[string]Point{}
	for _, p := range points {
		model := p.Model
		if model == "" {
			model = UnknownModel
		}
		k := key{model, p.Metric}
		if last[k] == nil {
			last[k] = map[string]Point{}
		}
		if cur, ok := last[k][p.Node]; !ok || !p.Time.Before(cur.Time) {
			last[k][p.Node] = p
		}
	}
	var out []Outlier
	for k, byNode := range last {
		if len(byNode) < minOutlierNodes {
			continue
		}
		vals := make([]float64, 0, len(byNode))
		for _, p := range byNode {
			vals = append(vals, p.Value)
		}
		med := median(vals)
		dev := make([]float64, len(vals))
		for i, v := range vals {
			dev[i] = math.Abs(v - med)
		}
		mad := median(dev)
		if mad == 0 {
			continue // no spread to measure distance in
		}
		for n, p := range byNode {
			z := 0.6745 * (p.Value - med) / mad
			if math.Abs(z) > outlierScore {
				out = append(out, Outlier{Model: k.model, Metric: k.metric, Node: n, Unit: p.Unit, Value: p.Value, Median: med, Score: z})
			}
		}
	}
	sort.Slice(out, func(i, j int) bool {
		a, b := out[i], out[j]
		if math.Abs(a.Score) != math.Abs(b.Score) {
			return math.Abs(a.Score) > math.Abs(b.Score)
		}
		return strings.Compare(a.Node+a.Metric, b.Node+b.Metric) < 0
	})
	return out
}

func median(v []float64) float64 {
	s := append([]float64(nil), v...)
	sort.Float64s(s)
	n := len(s)
	if n%2 == 1 {
		return s[n/2]
	}
	return (s[n/2-1] + s[n/2]) / 2
}
