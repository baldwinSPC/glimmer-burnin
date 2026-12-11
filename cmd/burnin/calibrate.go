package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/yaml"

	api "github.com/baldwinSPC/glimmer-burnin/api/v1alpha1"
	"github.com/baldwinSPC/glimmer-burnin/pkg/compare"
	"github.com/baldwinSPC/glimmer-burnin/pkg/contract"
	"github.com/baldwinSPC/glimmer-burnin/pkg/stats"
)

const calibrateUsage = `burnin calibrate — turn a predicted profile into a measured one

USAGE
  burnin calibrate -f PROFILE.yaml --results-dir DIR [--results-dir DIR]... --out FILE [flags]

  PROFILE is a profile whose provenance annotation is "predicted" or
  "generated" (a datasheet-derived guess). Each DIR is a thresholdless run of
  that profile on ONE node: a results directory, or a single envelope file.
  The command measures every gated metric across the runs, proposes thresholds
  from the measurements, writes a new profile marked provenance "calibrated",
  and prints how far each prediction was from what the hardware did.

THE RULE
  For a metric the profile gates with a floor (GreaterThanOrEqual):
      floor   = p5  - margin
  and for a ceiling (LessThanOrEqual):
      ceiling = p95 + margin
  where margin = max(K * 1.4826 * MAD, REL * |median|). p5 and p95 are the
  5th and 95th percentile across the runs, MAD is their median absolute
  deviation (so one wild run cannot widen the gate), and the REL term keeps a
  perfectly steady metric from getting a zero-width gate. A floor is never
  proposed below zero. Values are rounded to four significant figures, away
  from the measurements.

  Fault counters are never calibrated: a gate of "Equal 0" stays "Equal 0",
  and a calibration run in which one was nonzero is REFUSED, because a profile
  measured on faulty hardware would pass that fault. An Equal gate on a count
  (deviceCount) takes the measured value when every run agrees, and says so.

  A gated metric with fewer than --min-runs measurements is refused. A
  RequiredIfMeasurable gate the runner declared n/a on every run keeps its
  predicted value and is listed as unmeasured in the output's annotation.

THE DIFF
  Printed to stdout: per gate, the predicted value, the measured spread, and
  the proposed value. WRONG means the predicted gate would have failed some of
  the runs; OFF means the proposal differs from the prediction by more than
  --tolerance. UNGATED lists measured metrics the profile has no gate for.

FLAGS
  -f FILE        the predicted or generated profile (repeatable)
  --profile      which profile, when the file holds several
  --results-dir  a thresholdless run, or an envelope file (repeatable)
  --out FILE     where to write the calibrated profile (never overwritten)
  --k            MAD multiplier (default 3)
  --margin       least margin as a fraction of the median (default 0.02)
  --tolerance    relative prediction error to flag as OFF (default 0.25)
  --min-runs     fewest runs a gated metric needs (default 5, at least 3)

  Profiles with variants are refused for now: a cell's thresholds replace its
  parent's, and calibrating them per cell is a separate change.
`

const (
	annProvenance      = "burnin.glimmer.ai/provenance"
	annBasis           = "burnin.glimmer.ai/basis"
	annPredictedBasis  = "burnin.glimmer.ai/predicted-basis"
	annCalibration     = "burnin.glimmer.ai/calibration"
	provPredicted      = "predicted"
	provGenerated      = "generated"
	provCalibrated     = "calibrated"
	calibrationRuleDoc = "floor=p5-max(k*1.4826*MAD,margin*|median|); ceiling=p95+max(k*1.4826*MAD,margin*|median|); counters stay Equal 0"
)

// calibrateNow is the clock, replaceable so the golden files hold a fixed date.
var calibrateNow = time.Now

type calibrateOptions struct {
	K, Margin, Tolerance float64
	MinRuns              int
	Date                 time.Time
	InputsDigest         string
}

// calibrationNote is the JSON in the calibration annotation.
type calibrationNote struct {
	N            int      `json:"n"`
	Date         string   `json:"date"`
	InputsDigest string   `json:"inputsDigest"`
	From         string   `json:"from"`
	K            float64  `json:"k"`
	Margin       float64  `json:"margin"`
	Rule         string   `json:"rule"`
	Unmeasured   []string `json:"unmeasured,omitempty"`
}

// calibRow is one line of the diff.
type calibRow struct {
	Test, Metric, Comparison string
	Predicted, Proposed      string
	N                        int
	P5, Median, P95          string
	Flag, Note               string
}

type calibrated struct {
	Docs       []any
	Rows       []calibRow
	Unmeasured []string
	From       string
	stamped    []*metav1.ObjectMeta
}

func runCalibrate(args []string) error {
	fs := flag.NewFlagSet("calibrate", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	fs.Usage = func() { fmt.Fprint(os.Stderr, calibrateUsage) }
	var files, dirs multiFlag
	var profileName, out string
	o := calibrateOptions{}
	fs.Var(&files, "f", "the predicted or generated profile (repeatable)")
	fs.StringVar(&profileName, "profile", "", "which profile, when the file holds several")
	fs.Var(&dirs, "results-dir", "a thresholdless run's results directory or envelope file (repeatable)")
	fs.StringVar(&out, "out", "", "where to write the calibrated profile")
	fs.Float64Var(&o.K, "k", 3, "MAD multiplier")
	fs.Float64Var(&o.Margin, "margin", 0.02, "least margin as a fraction of the median")
	fs.Float64Var(&o.Tolerance, "tolerance", 0.25, "relative prediction error to flag")
	fs.IntVar(&o.MinRuns, "min-runs", compare.MinReplicates, "fewest runs a gated metric needs")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return exitWith(exitError, err)
	}
	if len(files) == 0 || len(dirs) == 0 || out == "" {
		fs.Usage()
		return exitWith(exitError, fmt.Errorf("-f, --results-dir and --out are required"))
	}
	if o.MinRuns < 3 {
		return exitWith(exitError, fmt.Errorf("--min-runs %d: a spread from fewer than 3 runs says nothing", o.MinRuns))
	}
	if o.K < 0 || o.Margin < 0 || o.Tolerance < 0 || math.IsNaN(o.K+o.Margin+o.Tolerance) {
		return exitWith(exitError, fmt.Errorf("--k, --margin and --tolerance must be non-negative numbers"))
	}
	if _, err := os.Stat(out); err == nil {
		return exitWith(exitError, fmt.Errorf("%s exists; a calibrated profile is not overwritten in place", out))
	}

	s, err := loadSuite(files)
	if err != nil {
		return exitWith(exitError, err)
	}
	envs, digest, err := readEnvelopes(dirs)
	if err != nil {
		return exitWith(exitError, err)
	}
	side, err := compare.Collect(envs)
	if err != nil {
		return exitWith(exitError, err)
	}
	o.Date, o.InputsDigest = calibrateNow().UTC(), digest

	res, err := calibrate(s, profileName, side, o)
	if err != nil {
		return exitWith(exitError, err)
	}
	doc, err := renderCalibrated(res, side, o)
	if err != nil {
		return exitWith(exitError, err)
	}
	if err := os.MkdirAll(filepath.Dir(out), 0o755); err != nil {
		return exitWith(exitError, err)
	}
	if err := os.WriteFile(out, doc, 0o644); err != nil {
		return exitWith(exitError, err)
	}
	printCalibration(os.Stdout, res, side, o)
	fmt.Fprintf(os.Stdout, "\nwrote %s (provenance: %s, from %d run(s) of %s)\n", out, provCalibrated, len(side.Runs), side.Node)
	return nil
}

// calibrate proposes thresholds for every gate in the profile. It returns an
// error, listing every problem it found, rather than a profile that is only
// partly measured.
func calibrate(s *suite, profileName string, side *compare.Side, o calibrateOptions) (*calibrated, error) {
	src, err := s.profile(profileName)
	if err != nil {
		return nil, err
	}
	prof := src.DeepCopy()
	prof.TypeMeta = metaOf("BurnInProfile")
	from := prof.Annotations[annProvenance]
	if from != provPredicted && from != provGenerated {
		return nil, fmt.Errorf("profile %s has provenance %q; only a %q or %q profile is calibrated (a measured profile has nothing to correct)",
			prof.Name, from, provPredicted, provGenerated)
	}
	res := &calibrated{From: from}
	var problems []string
	seen := map[string]bool{}

	for i := range prof.Spec.Tests {
		pt := &prof.Spec.Tests[i]
		if len(pt.Variants) > 0 {
			return nil, fmt.Errorf("profile %s test %d has variants; calibrating a cell's own thresholds is not supported yet", prof.Name, i+1)
		}
		_, name, err := s.resolveTest(prof.Name, i, *pt)
		if err != nil {
			return nil, err
		}
		if seen[name] {
			return nil, fmt.Errorf("profile %s names the test %q twice", prof.Name, name)
		}
		seen[name] = true

		var target *[]contract.Threshold
		if pt.Inline != nil {
			target = &pt.Inline.Thresholds
		} else {
			t := s.Tests[pt.TestRef].DeepCopy()
			t.TypeMeta = metaOf("BurnInTest")
			if p := t.Annotations[annProvenance]; p != "" && p != provPredicted && p != provGenerated {
				return nil, fmt.Errorf("test %s has provenance %q, not %q or %q", t.Name, p, provPredicted, provGenerated)
			}
			stamp(&t.ObjectMeta, o, side, res)
			res.Docs = append(res.Docs, t)
			target = &t.Spec.Thresholds
		}

		gated := map[string]bool{}
		for j := range *target {
			th := &(*target)[j]
			gated[th.Metric] = true
			row, errs := calibrateGate(name, th, side, o)
			problems = append(problems, errs...)
			if row.Flag == "UNMEASURED" {
				res.Unmeasured = append(res.Unmeasured, name+"/"+th.Metric)
			}
			if len(errs) == 0 {
				th.Value = row.Proposed
			}
			res.Rows = append(res.Rows, row)
		}
		res.Rows = append(res.Rows, ungatedRows(name, gated, side, o)...)
	}
	if len(problems) > 0 {
		return nil, fmt.Errorf("cannot calibrate %s:\n  %s", prof.Name, strings.Join(problems, "\n  "))
	}
	sort.Strings(res.Unmeasured)
	stamp(&prof.ObjectMeta, o, side, res)
	// The profile document leads, the tests it references follow.
	res.Docs = append([]any{prof}, res.Docs...)
	return res, nil
}

func metaOf(kind string) metav1.TypeMeta {
	return metav1.TypeMeta{APIVersion: api.GroupVersion.String(), Kind: kind}
}

// calibrateGate decides one threshold. The returned row's Proposed is the new
// value; problems are reasons the whole calibration must be refused.
func calibrateGate(test string, th *contract.Threshold, side *compare.Side, o calibrateOptions) (calibRow, []string) {
	row := calibRow{Test: test, Metric: th.Metric, Comparison: string(th.Comparison), Predicted: th.Value, Proposed: th.Value}
	where := test + "/" + th.Metric
	obs := side.Metrics[where]
	var vals []float64
	if obs != nil {
		vals = obs.Values
	}
	pv, perr := strconv.ParseFloat(strings.TrimSpace(th.Value), 64)
	if perr != nil {
		return row, []string{where + ": threshold value " + strconv.Quote(th.Value) + " is not a number"}
	}

	if len(vals) == 0 {
		if th.Applicability == contract.RequiredIfMeasurable {
			row.Flag, row.Note = "UNMEASURED", "no run measured it; predicted value kept"
			return row, nil
		}
		return row, []string{where + ": no run reported it, and the gate is Required (was the profile run thresholdless?)"}
	}
	sorted := append([]float64(nil), vals...)
	sort.Float64s(sorted)
	row.N = len(vals)
	row.P5, row.Median, row.P95 = fmtNum(stats.Quantile7(sorted, 0.05)), fmtNum(stats.Median(vals)), fmtNum(stats.Quantile7(sorted, 0.95))

	switch th.Comparison {
	case contract.EQ, contract.NEQ:
		// Exact gates are never given a spread.
		if th.Comparison == contract.EQ && pv == 0 {
			var bad []string
			for _, v := range vals {
				if v != 0 {
					bad = append(bad, fmtNum(v))
				}
			}
			if len(bad) > 0 {
				return row, []string{fmt.Sprintf("%s: a fault counter gated Equal 0 read %s in %d of %d runs; calibrate from clean runs, or fix the hardware",
					where, strings.Join(bad, ", "), len(bad), len(vals))}
			}
			row.Flag, row.Note = "kept", "fault counter stays Equal 0"
			return row, nil
		}
		if th.Comparison == contract.EQ && allSame(vals) {
			if vals[0] != pv {
				row.Proposed = fmtNum(vals[0])
				row.Flag, row.Note = "OFF", "every run measured "+row.Proposed
			} else {
				row.Flag = "ok"
			}
			return row, nil
		}
		row.Flag, row.Note = "kept", "exact gate kept as written"
		if th.Comparison == contract.EQ {
			row.Flag, row.Note = "UNSTABLE", "the runs disagree; predicted value kept"
		}
		return row, nil
	case contract.GTE, contract.LTE:
	default:
		return row, []string{where + ": unknown comparison " + string(th.Comparison)}
	}

	if len(vals) < o.MinRuns {
		return row, []string{fmt.Sprintf("%s: %d measurement(s), need %d", where, len(vals), o.MinRuns)}
	}
	med := stats.Median(vals)
	margin := math.Max(o.K*stats.MADToSigma*stats.MAD(vals), o.Margin*math.Abs(med))
	var bound float64
	failing := 0
	if th.Comparison == contract.GTE {
		bound = stats.Quantile7(sorted, 0.05) - margin
		if sorted[0] >= 0 && bound < 0 {
			bound = 0
		}
		bound = roundSig(bound, false)
		for _, v := range vals {
			if v < pv {
				failing++
			}
		}
	} else {
		bound = roundSig(stats.Quantile7(sorted, 0.95)+margin, true)
		for _, v := range vals {
			if v > pv {
				failing++
			}
		}
	}
	row.Proposed = fmtNum(bound)
	switch delta := relErr(bound, pv); {
	case failing > 0:
		row.Flag, row.Note = "WRONG", fmt.Sprintf("the predicted gate fails %d of %d runs; proposed %s (%+.0f%%)", failing, len(vals), row.Proposed, 100*delta)
	case math.Abs(delta) > o.Tolerance:
		row.Flag, row.Note = "OFF", fmt.Sprintf("proposed %s is %+.0f%% from predicted", row.Proposed, 100*delta)
	default:
		row.Flag = "ok"
	}
	return row, nil
}

// ungatedRows lists what the runs measured that the profile does not gate.
// Informational: a gate is the author's decision, not this command's.
func ungatedRows(test string, gated map[string]bool, side *compare.Side, o calibrateOptions) []calibRow {
	var rows []calibRow
	prefix := test + "/"
	keys := make([]string, 0)
	for k := range side.Metrics {
		if strings.HasPrefix(k, prefix) {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	for _, k := range keys {
		metric, _, _ := strings.Cut(strings.TrimPrefix(k, prefix), "[")
		m, ok := contract.Lookup(metric)
		if gated[metric] || !ok || m.ThresholdUse != contract.ThresholdUseAcceptance || compare.DirectionOf(metric) == compare.Neutral {
			continue
		}
		vals := side.Metrics[k].Values
		if len(vals) == 0 {
			continue
		}
		sorted := append([]float64(nil), vals...)
		sort.Float64s(sorted)
		rows = append(rows, calibRow{
			Test: test, Metric: metric, N: len(vals), Flag: "UNGATED", Proposed: "-", Predicted: "-",
			P5: fmtNum(stats.Quantile7(sorted, 0.05)), Median: fmtNum(stats.Median(vals)), P95: fmtNum(stats.Quantile7(sorted, 0.95)),
			Note: "measured, not gated by the profile",
		})
	}
	return rows
}

// stamp marks an object calibrated and records how.
func stamp(m *metav1.ObjectMeta, o calibrateOptions, side *compare.Side, res *calibrated) {
	ann := map[string]string{}
	for k, v := range m.Annotations {
		ann[k] = v
	}
	if b, ok := ann[annBasis]; ok {
		ann[annPredictedBasis] = b
		delete(ann, annBasis)
	}
	ann[annProvenance] = provCalibrated
	m.Annotations = ann
	// The note is written once every gate is decided; see renderCalibrated.
	res.stamped = append(res.stamped, m)
}

func fmtNum(v float64) string { return strconv.FormatFloat(v, 'g', 6, 64) }

func allSame(v []float64) bool {
	for _, x := range v[1:] {
		if x != v[0] {
			return false
		}
	}
	return true
}

func relErr(proposed, predicted float64) float64 {
	if predicted == 0 {
		if proposed == 0 {
			return 0
		}
		return math.Inf(1)
	}
	return proposed/predicted - 1
}

// roundSig rounds to four significant figures, up for a ceiling and down for a
// floor, so rounding never tightens a gate. The result is re-parsed from its
// decimal form so it prints without float noise.
func roundSig(x float64, up bool) float64 {
	if x == 0 || math.IsNaN(x) || math.IsInf(x, 0) {
		return x
	}
	scale := math.Pow(10, 3-math.Floor(math.Log10(math.Abs(x))))
	v := x * scale
	if up {
		v = math.Ceil(v)
	} else {
		v = math.Floor(v)
	}
	f, _ := strconv.ParseFloat(strconv.FormatFloat(v/scale, 'g', 4, 64), 64)
	return f
}

func printCalibration(w io.Writer, res *calibrated, side *compare.Side, o calibrateOptions) {
	fmt.Fprintf(w, "calibrated from %d run(s) of %s (inputs %s)\n", len(side.Runs), side.Node, o.InputsDigest)
	fmt.Fprintf(w, "rule: %s (k=%g, margin=%g), prediction tolerance %g\n\n", calibrationRuleDoc, o.K, o.Margin, o.Tolerance)
	tw := tabwriter.NewWriter(w, 0, 2, 2, ' ', 0)
	fmt.Fprintln(tw, "TEST\tMETRIC\tGATE\tPREDICTED\tP5\tMEDIAN\tP95\tPROPOSED\tN\tFLAG\tNOTE")
	flagged := 0
	for _, r := range res.Rows {
		n := "-"
		if r.N > 0 {
			n = strconv.Itoa(r.N)
		}
		dash := func(s string) string {
			if s == "" {
				return "-"
			}
			return s
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n", r.Test, r.Metric, dash(shortCmp(r.Comparison)),
			dash(r.Predicted), dash(r.P5), dash(r.Median), dash(r.P95), dash(r.Proposed), n, r.Flag, r.Note)
		if r.Flag == "WRONG" || r.Flag == "OFF" || r.Flag == "UNSTABLE" {
			flagged++
		}
	}
	tw.Flush()
	fmt.Fprintf(w, "\n%d prediction(s) flagged (WRONG, OFF or UNSTABLE)\n", flagged)
}

func shortCmp(c string) string {
	switch contract.Comparison(c) {
	case contract.GTE:
		return ">="
	case contract.LTE:
		return "<="
	case contract.EQ:
		return "=="
	case contract.NEQ:
		return "!="
	}
	return c
}

// renderCalibrated writes the profile and the tests it references as one
// multi-document YAML file.
func renderCalibrated(res *calibrated, side *compare.Side, o calibrateOptions) ([]byte, error) {
	note, err := json.Marshal(calibrationNote{
		N: len(side.Runs), Date: o.Date.Format("2006-01-02"), InputsDigest: o.InputsDigest, From: res.From,
		K: o.K, Margin: o.Margin, Rule: calibrationRuleDoc, Unmeasured: res.Unmeasured,
	})
	if err != nil {
		return nil, err
	}
	for _, m := range res.stamped {
		m.Annotations[annCalibration] = string(note)
	}
	var b strings.Builder
	fmt.Fprintf(&b, "# CALIBRATED from %d run(s) of %s on %s, replacing a %s profile.\n", len(side.Runs), side.Node, o.Date.Format("2006-01-02"), res.From)
	fmt.Fprintf(&b, "# Every threshold below was derived from those measurements by this rule:\n#   %s\n", calibrationRuleDoc)
	fmt.Fprintf(&b, "# Inputs: %s\n# Comments in the predicted file are not carried over; its basis is in the %s annotation.\n", o.InputsDigest, annPredictedBasis)
	for i, d := range res.Docs {
		raw, err := json.Marshal(d)
		if err != nil {
			return nil, err
		}
		var m map[string]any
		if err := json.Unmarshal(raw, &m); err != nil {
			return nil, err
		}
		delete(m, "status")
		if md, ok := m["metadata"].(map[string]any); ok {
			delete(md, "creationTimestamp")
		}
		y, err := yaml.Marshal(m)
		if err != nil {
			return nil, err
		}
		// The first document follows the header comment directly: a leading
		// separator would make the comment its own, empty, document.
		if i > 0 {
			b.WriteString("---\n")
		}
		b.Write(y)
	}
	return []byte(b.String()), nil
}
