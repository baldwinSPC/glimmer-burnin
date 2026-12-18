// Package compare turns repeated burn-in runs into a baseline and judges a
// later run, or another node, against it (#536).
//
// A comparison is NOT a verdict. REGRESSION says a number moved against a
// baseline beyond noise; it does not say the hardware failed, because the
// baseline can itself be wrong. Thresholds decide Pass and Fail; this package
// decides whether something changed. The outcome vocabulary and its
// precedence are ported from an independent GB10 acceptance toolkit:
//
//	MISSING                 one side has the metric and the other does not
//	NOT_COMPARABLE(cause)   the two numbers cannot be placed side by side
//	UNUSABLE_INPUT          one side's number is not a clean measurement
//	INSUFFICIENT_PRECISION  too few replicates to tell a change from noise
//	MATCH / NO_SIGNIFICANT_DIFFERENCE / REGRESSION / IMPROVEMENT
//
// First match wins. NOT_COMPARABLE and INSUFFICIENT_PRECISION are statements
// about the setup, never about the part.
package compare

import (
	"fmt"
	"math"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/baldwinSPC/glimmer-burnin/pkg/contract"
	"github.com/baldwinSPC/glimmer-burnin/pkg/stats"
)

type Outcome string

const (
	Match                   Outcome = "MATCH"
	Improvement             Outcome = "IMPROVEMENT"
	Regression              Outcome = "REGRESSION"
	NoSignificantDifference Outcome = "NO_SIGNIFICANT_DIFFERENCE"
	NotComparable           Outcome = "NOT_COMPARABLE"
	InsufficientPrecision   Outcome = "INSUFFICIENT_PRECISION"
	UnusableInput           Outcome = "UNUSABLE_INPUT"
	Missing                 Outcome = "MISSING"
)

// Direction says which way is worse, read off the registry's Aggregation:
// a metric whose windows combine by Min is a floor (higher is better), by Max
// or Sum a ceiling or a fault count (lower is better). Last and unregistered
// names are neutral: nothing is inferred about somebody else's measurement.
type Direction int

const (
	Neutral Direction = iota
	HigherIsBetter
	LowerIsBetter
)

func DirectionOf(metric string) Direction {
	m, ok := contract.Lookup(metric)
	if !ok {
		return Neutral
	}
	switch m.Aggregation {
	case contract.AggMin:
		return HigherIsBetter
	case contract.AggMax, contract.AggSum:
		return LowerIsBetter
	}
	return Neutral
}

// Key identifies one measurement across runs: the test, its variant cell, and
// the metric. Two runs of the same profile produce the same keys.
func Key(r contract.TestResult, metric string) string {
	k := r.Name + "/" + metric
	if len(r.VariantAxes) > 0 {
		axes := make([]string, 0, len(r.VariantAxes))
		for a, v := range r.VariantAxes {
			axes = append(axes, a+"="+v)
		}
		sort.Strings(axes)
		k += "[" + strings.Join(axes, ",") + "]"
	}
	return k
}

// Observation is one metric's values across the runs on one side.
type Observation struct {
	Kind     string
	Values   []float64
	Unusable string // why the latest run's value is not a clean measurement
}

// Side is what a set of runs of one node measured.
type Side struct {
	Node        string
	Fingerprint string
	Runs        []string // run UIDs, in the order given
	// RunFingerprints is each run's fingerprint of Node, in run order. They
	// must agree for the runs to be replicates of one configuration.
	RunFingerprints []string
	Metrics         map[string]*Observation
	// Identity holds label-valued identity evidence the latest run reported,
	// such as nvmeSerialDigests (#540). Never compared as a quantity.
	Identity map[string]string
}

// Collect reads the terminal verdict envelopes of runs on ONE node. Metric
// values that are not finite numbers are skipped: labels and identity strings
// are evidence, not quantities. The runs are taken in the order their terminal
// envelopes were sent, so each Observation's Values are oldest first and the
// last is the latest run (envelopes with equal or absent send times keep the
// order given).
func Collect(envs []*contract.Envelope) (*Side, error) {
	envs = append([]*contract.Envelope(nil), envs...)
	sort.SliceStable(envs, func(i, j int) bool { return envs[i].SentAt.Before(envs[j].SentAt) })
	s := &Side{Metrics: map[string]*Observation{}, Identity: map[string]string{}}
	for _, e := range envs {
		if e.Reason != contract.ReasonPhaseChanged || !terminal(e.Phase) {
			continue
		}
		for node, fp := range e.Fingerprint {
			if s.Node == "" {
				s.Node, s.Fingerprint = node, fp
			} else if node != s.Node {
				return nil, fmt.Errorf("runs from more than one node (%s and %s); a side is one node", s.Node, node)
			}
			s.RunFingerprints = append(s.RunFingerprints, fp)
		}
		s.Runs = append(s.Runs, e.Run.UID)
		for _, r := range e.Results {
			for metric, raw := range r.Metrics {
				if identityMetrics[metric] {
					if v := strings.TrimSpace(raw); v != "" {
						s.Identity[metric] = v
					}
					continue
				}
				v, err := strconv.ParseFloat(strings.TrimSpace(raw), 64)
				if err != nil || math.IsNaN(v) || math.IsInf(v, 0) {
					continue
				}
				k := Key(r, metric)
				o := s.Metrics[k]
				if o == nil {
					o = &Observation{Kind: r.Kind}
					s.Metrics[k] = o
				}
				if r.Phase == "Error" || r.Phase == "Skipped" {
					// An Error run measured nothing trustworthy, and a Skip
					// measured nothing at all. Neither may enter a baseline.
					o.Unusable = "the test ended " + r.Phase
					continue
				}
				o.Unusable = ""
				o.Values = append(o.Values, v)
			}
		}
	}
	if len(s.Runs) == 0 {
		return nil, fmt.Errorf("no finished runs: a comparison needs a terminal RunPhaseChanged envelope")
	}
	return s, nil
}

// identityMetrics are the label metrics that say WHICH hardware a result came
// from. Two nodes sharing a value are one piece of hardware seen twice.
var identityMetrics = map[string]bool{"nvmeSerialDigests": true}

// sharedIdentity names the identity values two sides have in common.
func sharedIdentity(a, b *Side) []string {
	var out []string
	for metric := range identityMetrics {
		av, bv := a.Identity[metric], b.Identity[metric]
		if av == "" || bv == "" {
			continue
		}
		seen := map[string]bool{}
		for _, x := range strings.Split(av, ",") {
			seen[strings.TrimSpace(x)] = true
		}
		for _, y := range strings.Split(bv, ",") {
			if y = strings.TrimSpace(y); y != "" && seen[y] {
				out = append(out, metric+" "+y)
			}
		}
	}
	sort.Strings(out)
	return out
}

func terminal(phase string) bool {
	switch phase {
	case "Passed", "Failed", "Error", "Cancelled", "Skipped":
		return true
	}
	return false
}

var fpKey = regexp.MustCompile(`(?:^|\s)([A-Za-z][\w./-]*)=`)

// FingerprintFields splits "kernel=6.11 os=Ubuntu 24.04 LTS arch=arm64" into
// its fields; a value runs to the next "key=".
func FingerprintFields(fp string) map[string]string {
	out := map[string]string{}
	idx := fpKey.FindAllStringSubmatchIndex(fp, -1)
	for i, m := range idx {
		end := len(fp)
		if i+1 < len(idx) {
			end = idx[i+1][0]
		}
		out[fp[m[2]:m[3]]] = strings.TrimSpace(fp[m[1]:end])
	}
	return out
}

// DifferingFields names the fingerprint fields two nodes disagree on. This is
// also the version-symmetry check (#540): two nodes of one fleet on different
// kernels or drivers are not comparable, and that is worth saying first.
func DifferingFields(a, b string) []string {
	fa, fb := FingerprintFields(a), FingerprintFields(b)
	var out []string
	for k, v := range fa {
		if fb[k] != v {
			out = append(out, k)
		}
	}
	for k := range fb {
		if _, ok := fa[k]; !ok {
			out = append(out, k)
		}
	}
	sort.Strings(out)
	return out
}

// Result is one metric's comparison.
type Result struct {
	Key       string    `json:"key"`
	Outcome   Outcome   `json:"outcome"`
	Cause     string    `json:"cause,omitempty"`
	Current   *float64  `json:"current,omitempty"`
	Reference *float64  `json:"reference,omitempty"`
	RelDelta  *float64  `json:"relDelta,omitempty"`
	Method    string    `json:"method,omitempty"`
	Interval  []float64 `json:"interval,omitempty"`
	// Interval is at the unadjusted level 1-Alpha. The decision rests on
	// AdjustedP, which is P corrected across every metric tested in the same
	// comparison (Holm); an interval can exclude zero while AdjustedP does not.
	P         *float64 `json:"p,omitempty"`
	AdjustedP *float64 `json:"adjustedP,omitempty"`
	Enforced  bool     `json:"enforced,omitempty"`
	// Slope, Step and Points are set by Drift only: the Theil-Sen slope per
	// Step ("run" or "window") over Points points. Interval is then the
	// slope's Sen interval.
	Slope  *float64 `json:"slope,omitempty"`
	Step   string   `json:"step,omitempty"`
	Points int      `json:"points,omitempty"`
}

// Options tune a comparison.
type Options struct {
	// Tolerance is the relative change below which two numbers MATCH whatever
	// the statistics say, per metric name; Default applies otherwise.
	Tolerance        map[string]float64
	DefaultTolerance float64
	Alpha            float64 // family-wise significance after the Holm correction, 0.05
	Enforce          bool
	// Seed is ignored. It seeded the node-versus-node bootstrap, which no
	// longer decides anything; every method now in use is deterministic.
	Seed uint64
}

func (o Options) tolFor(key string) float64 {
	metric := metricOf(key)
	if t, ok := o.Tolerance[metric]; ok {
		return t
	}
	return o.DefaultTolerance
}

func fp(v float64) *float64 { return &v }

// decide is the shared final step: a change within tolerance is a MATCH
// however significant; beyond it, a neutral metric is only different, and a
// directional one is a REGRESSION or IMPROVEMENT only if the interval test is
// conclusive.
func decide(r *Result, x, ref, tol float64, dir Direction, conclusive bool) {
	d := x - ref
	rel := d / math.Abs(ref)
	r.RelDelta = fp(rel)
	switch {
	case math.Abs(rel) <= tol:
		r.Outcome = Match
	case dir == Neutral || d == 0 || !conclusive:
		r.Outcome = NoSignificantDifference
	case (d < 0) == (dir == HigherIsBetter):
		r.Outcome = Regression
	default:
		r.Outcome = Improvement
	}
}

// isCounter reports whether a metric is a registry-marked fault counter, whose
// healthy value is zero.
func isCounter(metric string) bool { return contract.IsFaultCounter(metric) }

// counterFromZero is the absolute rule for a fault counter whose reference is
// zero, where a relative change is undefined: any rise is a REGRESSION, staying
// at zero is a MATCH. It is exact, not a hypothesis test, so it takes no part
// in the multiple-comparison family.
func counterFromZero(r *Result, x float64) {
	r.Method = "zero_baseline_counter"
	switch {
	case x < 0:
		r.Outcome, r.Cause = UnusableInput, "a fault counter reported a negative count"
	case x > 0:
		r.Outcome, r.Cause = Regression, "a fault counter rose above a zero reference"
	default:
		r.Outcome = Match
	}
}

// family is the set of significance tests in one comparison. Every metric that
// is judged by a p-value joins it, whether or not it ends inside tolerance, so
// the family does not depend on the outcome it is meant to protect. Holm's
// step-down correction then bounds the chance of ANY false regression or
// improvement across the comparison at Alpha.
//
// Holm rather than Benjamini-Hochberg: BH bounds the expected FRACTION of
// flagged metrics that are false, which still lets a clean comparison of many
// metrics flag one by chance, and with --enforce a single false REGRESSION
// fails the gate. Holm bounds the chance of even one, under any dependence
// between metrics (and the metrics of one run are far from independent).
type family struct{ tests []familyTest }

type familyTest struct {
	idx      int
	p        float64
	x, ref   float64
	tol      float64
	dir      Direction
	enforcer bool // may enforce when it regresses
}

func (f *family) add(t familyTest) { f.tests = append(f.tests, t) }

// settle corrects the p-values and makes every pending decision.
func (f *family) settle(out []Result, alpha float64, enforce bool) {
	ps := make([]float64, len(f.tests))
	for i, t := range f.tests {
		ps[i] = t.p
	}
	adj := stats.HolmAdjust(ps)
	for i, t := range f.tests {
		r := &out[t.idx]
		r.P, r.AdjustedP = fp(t.p), fp(adj[i])
		decide(r, t.x, t.ref, t.tol, t.dir, adj[i] <= alpha)
		r.Enforced = r.Outcome == Regression && t.enforcer && enforce
	}
}

func sortResults(rs []Result) []Result {
	sort.Slice(rs, func(i, j int) bool { return rs[i].Key < rs[j].Key })
	return rs
}

// AgainstBaseline judges ONE run against a promoted baseline.
func AgainstBaseline(cur *Side, b *Baseline, o Options) ([]Result, error) {
	if len(cur.Runs) != 1 {
		return nil, fmt.Errorf("compare one run against a baseline; got %d", len(cur.Runs))
	}
	var fpDiff []string
	if cur.Fingerprint == "" || b.Fingerprint == "" {
		fpDiff = []string{"(fingerprint absent)"}
	} else {
		fpDiff = DifferingFields(cur.Fingerprint, b.Fingerprint)
	}
	var out []Result
	var fam family
	seen := map[string]bool{}
	for key, bm := range b.Metrics {
		seen[key] = true
		r := Result{Key: key, Reference: fp(bm.Mean), Method: "prediction_interval"}
		c := cur.Metrics[key]
		switch {
		case c == nil || (len(c.Values) == 0 && c.Unusable == ""):
			r.Outcome, r.Cause = Missing, "present only in the baseline"
		case len(fpDiff) > 0:
			r.Outcome, r.Cause = NotComparable, "fingerprint differs: "+strings.Join(fpDiff, ", ")
		case c.Unusable != "":
			r.Outcome, r.Cause = UnusableInput, c.Unusable
		case bm.Mean == 0 && isCounter(bm.Metric):
			// A fault counter is zero on healthy hardware, so a zero baseline is
			// the normal case and any rise is the signal. It needs no spread, only
			// enough replicates for the zero to be a habit rather than a single
			// reading, which is what makes it enforceable.
			x := c.Values[len(c.Values)-1]
			r.Current = fp(x)
			counterFromZero(&r, x)
			r.Enforced = r.Outcome == Regression && bm.N >= MinReplicates && o.Enforce
		case bm.Mean == 0:
			r.Current = fp(c.Values[len(c.Values)-1])
			r.Outcome, r.Cause = NotComparable, "zero reference: a relative change from 0 is undefined"
		case bm.N < 2 || bm.SD == nil:
			r.Current = fp(c.Values[len(c.Values)-1])
			r.Outcome, r.Cause = InsufficientPrecision, fmt.Sprintf("baseline has %d replicate(s)", bm.N)
		default:
			x := c.Values[len(c.Values)-1]
			r.Current = fp(x)
			lo, hi, err := stats.PredictionInterval(bm.Mean, *bm.SD, bm.N, o.Alpha)
			if err != nil {
				return nil, err
			}
			p, err := stats.PredictionPValue(x, bm.Mean, *bm.SD, bm.N)
			if err != nil {
				return nil, err
			}
			r.Interval = []float64{lo, hi}
			fam.add(familyTest{idx: len(out), p: p, x: x, ref: bm.Mean, tol: o.tolFor(key),
				dir: DirectionOf(bm.Metric), enforcer: bm.Enforceable})
		}
		out = append(out, r)
	}
	fam.settle(out, o.Alpha, o.Enforce)
	for key, c := range cur.Metrics {
		if !seen[key] && len(c.Values) > 0 {
			out = append(out, Result{Key: key, Outcome: Missing, Cause: "present only in this run", Current: fp(c.Values[len(c.Values)-1])})
		}
	}
	return sortResults(out), nil
}

// MinRunsPerSide is the fewest runs each node needs before a node-versus-node
// comparison says anything about a metric. One run has no run-to-run spread,
// so a difference of any size cannot be told from noise: below this the
// outcome is INSUFFICIENT_PRECISION, never a MATCH or a REGRESSION. (A fault
// counter against a zero reference is exact and is judged from one run.)
const MinRunsPerSide = 2

// Symmetry compares two nodes' runs of one profile. Every metric with at least
// MinRunsPerSide runs on each node is tested with a Welch t interval and
// p-value for the difference of the means, whatever the number of runs. The
// Welch test makes no equal-spread assumption; simulated on normal, skewed and
// heavy-tailed noise with equal runs per node its false-positive rate stays at
// or near alpha (see the property tests). Strongly skewed noise with very
// unequal run counts (3 against 9) runs somewhat above it, about 0.07. It
// replaced the percentile bootstrap, which flags about one null comparison in
// ten even at five runs a side, and was chosen over an exact permutation test
// because five against five has only 252 relabellings: the smallest possible
// p is 2/252, and after a Holm correction over a few dozen metrics nothing
// could ever be flagged. Fewer than MinRunsPerSide is INSUFFICIENT_PRECISION.
// The p-values of the tested metrics are Holm-corrected together. A fault
// counter against a zero reference is judged absolutely instead. There is no
// randomness: the same runs always give the same results. It is never
// enforced: two nodes disagreeing does not say which one is wrong.
func Symmetry(left, right *Side, o Options) []Result {
	var out []Result
	var fam family
	fpDiff := DifferingFields(left.Fingerprint, right.Fingerprint)
	keys := map[string]bool{}
	for k := range left.Metrics {
		keys[k] = true
	}
	for k := range right.Metrics {
		keys[k] = true
	}
	for key := range keys {
		l, r := left.Metrics[key], right.Metrics[key]
		res := Result{Key: key}
		switch {
		case l == nil || r == nil || (len(l.Values) == 0 && l.Unusable == "") || (len(r.Values) == 0 && r.Unusable == ""):
			res.Outcome, res.Cause = Missing, "present on one node only"
		case len(fpDiff) > 0:
			res.Outcome, res.Cause = NotComparable, "fingerprint differs: "+strings.Join(fpDiff, ", ")
		case l.Unusable != "" || r.Unusable != "":
			res.Outcome, res.Cause = UnusableInput, strings.TrimSpace(l.Unusable+" "+r.Unusable)
		default:
			x, ref := stats.Mean(l.Values), stats.Mean(r.Values)
			res.Current, res.Reference = fp(x), fp(ref)
			if ref == 0 && isCounter(metricOf(key)) {
				counterFromZero(&res, x)
				break
			}
			if ref == 0 {
				res.Outcome, res.Cause = NotComparable, "zero reference"
				break
			}
			tol, dir := o.tolFor(key), DirectionOf(metricOf(key))
			nl, nr := len(l.Values), len(r.Values)
			if min(nl, nr) < MinRunsPerSide {
				res.Outcome, res.Cause = InsufficientPrecision, fmt.Sprintf(
					"%d and %d run(s): a difference needs at least %d runs per node to be told from run-to-run noise",
					nl, nr, MinRunsPerSide)
				break
			}
			res.Method = "welch_diff"
			lo, hi, p, err := stats.WelchDiff(l.Values, r.Values, 1-o.Alpha)
			if err != nil {
				res.Outcome, res.Cause = UnusableInput, err.Error()
				break
			}
			res.Interval = []float64{lo, hi}
			fam.add(familyTest{idx: len(out), p: p, x: x, ref: ref, tol: tol, dir: dir})
		}
		out = append(out, res)
	}
	fam.settle(out, o.Alpha, false)
	// #540: the same drive on two nodes is a cloned image or one machine
	// reached under two names, which makes every other row meaningless.
	if shared := sharedIdentity(left, right); len(shared) > 0 && left.Node != right.Node {
		out = append(out, Result{Key: "identity", Outcome: NotComparable,
			Cause: "the same hardware appears on both nodes (" + strings.Join(shared, "; ") +
				"): a cloned image, or one machine reached under two names"})
	}
	return sortResults(out)
}

// metricOf is the metric a key names: the last path element before any
// variant suffix, so test/metric, test/metric[axes] and a telemetry key such
// as test/attempt-3/smMHz[device=0] all name their metric.
func metricOf(key string) string {
	m := key
	if i := strings.Index(m, "["); i >= 0 {
		m = m[:i]
	}
	return m[strings.LastIndex(m, "/")+1:]
}
