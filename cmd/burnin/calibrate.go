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
	"github.com/baldwinSPC/glimmer-burnin/pkg/identity"
	"github.com/baldwinSPC/glimmer-burnin/pkg/plan"
	"github.com/baldwinSPC/glimmer-burnin/pkg/stats"
)

const calibrateUsage = `burnin calibrate — turn a predicted profile into a measured one

USAGE
  burnin calibrate -f PROFILE.yaml --results-dir DIR [--results-dir DIR]... --out FILE [flags]
  burnin calibrate -f PROFILE.yaml --repeat 5 --work-dir DIR --out FILE [flags]

  PROFILE is a profile whose provenance annotation is "predicted" or
  "generated" (a datasheet-derived guess). Each DIR is a thresholdless run of
  that profile: a results directory, or a single envelope file.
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
  --model        hardware model to calibrate, when the inputs hold several
  --repeat N     run the profile N times first (needs --work-dir)
  --work-dir     where --repeat writes run-NN
  --node         node name for --repeat runs; --runtime auto|docker|podman|nerdctl
  --shuffle SEED permute the cell order of each --repeat run from SEED (0: off)
  --settle-seconds N
                 wait N seconds between --repeat runs (0: none)

VARIANTS
  A variant cell is calibrated from the results tagged with that cell's name
  and axes. Every cell of a calibrated entry gets its own thresholds (a cell's
  thresholds replace its parent's, so none are inherited), and a test used only
  through variants has its own thresholds cleared, because none would apply.

SEVERAL NODES
  Runs of many nodes pool into one band per hardware model (the fingerprint's
  accelerator). With more than one model present, pick one with --model. A node
  whose median for a metric is more than K scaled MADs (and more than --margin)
  from its peers' medians is reported as an outlier and left out of that
  metric's band, so one flaky node cannot widen the gate it would then pass.
  That needs three nodes; fewer pool whole. Fault counters see every node.

RUNNING THE REPEATS
  --repeat N runs the profile N times on this machine through "burnin run",
  with every threshold removed, into --work-dir/run-NN, then calibrates from
  them (plus any --results-dir given). --node and --runtime pass through. The
  provenance is checked before anything runs.

  --shuffle SEED runs each repeat in its own order, so a drift over the session
  (heat, clocks) is spread across the cells rather than landing on whichever
  ran last. The entries are permuted, and so are the variants within each
  entry; entries sharing a stage move together, as a stage must be adjacent.
  Run NN's order comes from SEED and NN alone, so the same seed gives the same
  orders again. Each run gets its own suite, run-NN/thresholdless.yaml, and
  run-NN/order.txt records the seed and the cells in the order they ran. A
  profile with an inline entry is refused, because its name is its position.
  --settle-seconds N waits N seconds before every run after the first, for the
  part to cool back to idle. Both need --repeat; 0 (the default) is off.

ALSO WRITTEN (each only when its flag is given)
  --fixtures-dir DIR   copies every envelope used (and any raw/ files beside
                       them) under DIR/run-NN, with MANIFEST.json holding each
                       file's SHA-256 and the inputs digest. raw/<test>/ holds
                       each attempt's stdout and stderr and the test's
                       node-telemetry.jsonl, each copied where it exists.
  --catalog-file FILE  a pkg/hwcatalog source file; with it, --catalog-patch
  --catalog-patch OUT  writes a unified diff proposing "measured" facts for the
                       part's entry where the catalog leaves them unknown
                       (memory size, default power limit, GPUs per node). It is
                       a proposal; nothing is applied. --catalog-key VENDOR:DEVICE
                       (hex) overrides the ID read from the fingerprint.
  --report FILE        a first-contact report in Markdown: predictions against
                       measurements, outliers, unmeasured gates, ungated metrics,
                       catalog proposals and the input digest.
`

const (
	provPredicted      = "predicted"
	provGenerated      = "generated"
	provCalibrated     = "calibrated"
	calibrationRuleDoc = "floor=p5-max(k*1.4826*MAD,margin*|median|); ceiling=p95+max(k*1.4826*MAD,margin*|median|); counters stay Equal 0"
)

func annProvenance() string { return identity.Key("provenance") }

func annBasis() string { return identity.Key("basis") }

func annPredictedBasis() string { return identity.Key("predicted-basis") }

func annCalibration() string { return identity.Key("calibration") }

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
	Nodes        int      `json:"nodes"`
	Model        string   `json:"model,omitempty"`
	Date         string   `json:"date"`
	InputsDigest string   `json:"inputsDigest"`
	From         string   `json:"from"`
	K            float64  `json:"k"`
	Margin       float64  `json:"margin"`
	Rule         string   `json:"rule"`
	Unmeasured   []string `json:"unmeasured,omitempty"`
	OutlierNodes []string `json:"outlierNodes,omitempty"`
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
	Outliers   []nodeOutlier
	From       string
	stamped    []*metav1.ObjectMeta
}

// calibFlags is everything the command line sets.
type calibFlags struct {
	files, dirs                            multiFlag
	profile, out, model                    string
	repeat, settleSeconds                  int
	shuffle                                int64
	workDir, node, runtime                 string
	fixturesDir, catalogFile, catalogPatch string
	catalogKey, report                     string
	opts                                   calibrateOptions
}

func runCalibrate(args []string) error {
	var f calibFlags
	fs := flag.NewFlagSet("calibrate", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	fs.Usage = func() { fmt.Fprint(os.Stderr, calibrateUsage) }
	fs.Var(&f.files, "f", "the predicted or generated profile (repeatable)")
	fs.StringVar(&f.profile, "profile", "", "which profile, when the file holds several")
	fs.Var(&f.dirs, "results-dir", "a thresholdless run's results directory or envelope file (repeatable)")
	fs.StringVar(&f.out, "out", "", "where to write the calibrated profile")
	fs.StringVar(&f.model, "model", "", "hardware model to calibrate, when the inputs hold several")
	fs.IntVar(&f.repeat, "repeat", 0, "run the profile this many times first")
	fs.StringVar(&f.workDir, "work-dir", "", "where --repeat writes run-NN")
	fs.StringVar(&f.node, "node", "", "node name for --repeat runs")
	fs.StringVar(&f.runtime, "runtime", "auto", "container runtime for --repeat runs")
	fs.Int64Var(&f.shuffle, "shuffle", 0, "permute each --repeat run's cell order from this seed (0: off)")
	fs.IntVar(&f.settleSeconds, "settle-seconds", 0, "seconds to wait between --repeat runs")
	fs.StringVar(&f.fixturesDir, "fixtures-dir", "", "copy the envelopes used here, with digests")
	fs.StringVar(&f.catalogFile, "catalog-file", "", "a pkg/hwcatalog source file to propose measured facts for")
	fs.StringVar(&f.catalogPatch, "catalog-patch", "", "where to write the catalog diff")
	fs.StringVar(&f.catalogKey, "catalog-key", "", "VENDOR:DEVICE (hex) of the catalog entry")
	fs.StringVar(&f.report, "report", "", "where to write the first-contact report (Markdown)")
	o := &f.opts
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
	if err := f.validate(); err != nil {
		fs.Usage()
		return exitWith(exitError, err)
	}
	if err := f.calibrate(); err != nil {
		return exitWith(exitError, err)
	}
	return nil
}

func (f *calibFlags) validate() error {
	o := f.opts
	switch {
	case len(f.files) == 0 || f.out == "":
		return fmt.Errorf("-f and --out are required")
	case len(f.dirs) == 0 && f.repeat == 0:
		return fmt.Errorf("give --results-dir, or --repeat N with --work-dir")
	case f.repeat < 0:
		return fmt.Errorf("--repeat %d: want a positive count", f.repeat)
	case f.repeat > 0 && f.workDir == "":
		return fmt.Errorf("--repeat needs --work-dir, where the runs are kept")
	case f.shuffle < 0:
		return fmt.Errorf("--shuffle %d: want a positive seed, or 0 for the profile's own order", f.shuffle)
	case f.settleSeconds < 0:
		return fmt.Errorf("--settle-seconds %d: want a non-negative count", f.settleSeconds)
	case (f.shuffle != 0 || f.settleSeconds != 0) && f.repeat == 0:
		return fmt.Errorf("--shuffle and --settle-seconds order and space --repeat runs; give --repeat N")
	case o.MinRuns < 3:
		return fmt.Errorf("--min-runs %d: a spread from fewer than 3 runs says nothing", o.MinRuns)
	case o.K < 0 || o.Margin < 0 || o.Tolerance < 0 || math.IsNaN(o.K+o.Margin+o.Tolerance):
		return fmt.Errorf("--k, --margin and --tolerance must be non-negative numbers")
	case (f.catalogFile == "") != (f.catalogPatch == ""):
		return fmt.Errorf("--catalog-file and --catalog-patch go together")
	}
	// Nothing is written over anything: the outputs are checked before the
	// first run starts, not after hours of them.
	for _, p := range []string{f.out, f.catalogPatch, f.report} {
		if p != "" {
			if _, err := os.Stat(p); err == nil {
				return fmt.Errorf("%s exists; calibrate does not overwrite", p)
			}
		}
	}
	if f.fixturesDir != "" {
		if ents, err := os.ReadDir(f.fixturesDir); err == nil && len(ents) > 0 {
			return fmt.Errorf("%s is not empty; fixtures go in a fresh directory", f.fixturesDir)
		}
	}
	return nil
}

func (f *calibFlags) calibrate() error {
	s, err := loadSuite(f.files)
	if err != nil {
		return err
	}
	// Checked before any run starts: hours of repeats are no use to a profile
	// that will be refused afterwards.
	src, err := s.profile(f.profile)
	if err != nil {
		return err
	}
	if p := src.Annotations[annProvenance()]; p != provPredicted && p != provGenerated {
		return fmt.Errorf("profile %s has provenance %q; only a %q or %q profile is calibrated (a measured profile has nothing to correct)",
			src.Name, p, provPredicted, provGenerated)
	}

	dirs := append(multiFlag(nil), f.dirs...)
	if f.repeat > 0 {
		ran, err := repeatRuns(s, src.Name, f)
		if err != nil {
			return err
		}
		dirs = append(dirs, ran...)
	}

	set, err := readEnvelopes(dirs)
	if err != nil {
		return err
	}
	data, err := newCalibData(set, f.model)
	if err != nil {
		return err
	}
	o := f.opts
	o.Date, o.InputsDigest = calibrateNow().UTC(), set.Digest

	res, err := calibrate(s, src.Name, data, o)
	if err != nil {
		return err
	}
	doc, err := renderCalibrated(res, data, o)
	if err != nil {
		return err
	}
	var proposals []catalogFact
	var patch string
	if f.catalogFile != "" || f.report != "" {
		proposals = catalogProposals(data, o)
	}
	// Everything that can refuse does so before anything is written.
	if f.catalogFile != "" {
		if patch, err = catalogDiff(f.catalogFile, f.catalogKey, data, proposals); err != nil {
			return err
		}
	}
	var extra []string
	if f.fixturesDir != "" {
		if err := writeFixtures(f.fixturesDir, dirs, set); err != nil {
			return err
		}
		extra = append(extra, "fixtures in "+f.fixturesDir)
	}
	if f.catalogFile != "" {
		if err := writeNew(f.catalogPatch, []byte(patch)); err != nil {
			return err
		}
		extra = append(extra, "catalog patch "+f.catalogPatch)
	}
	if f.report != "" {
		if err := writeNew(f.report, []byte(firstContactReport(res, data, o, proposals, f))); err != nil {
			return err
		}
		extra = append(extra, "report "+f.report)
	}
	if err := writeNew(f.out, doc); err != nil {
		return err
	}
	printCalibration(os.Stdout, res, data, o)
	for _, n := range data.Notes {
		fmt.Fprintf(os.Stdout, "note: %s\n", n)
	}
	fmt.Fprintf(os.Stdout, "\nwrote %s (provenance: %s, from %d run(s) of %s)\n", f.out, provCalibrated, data.Runs, strings.Join(data.nodeNames(), ", "))
	for _, e := range extra {
		fmt.Fprintf(os.Stdout, "wrote %s\n", e)
	}
	return nil
}

func writeNew(path string, b []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	return os.WriteFile(path, b, 0o644)
}

// calibrate proposes thresholds for every gate in the profile. It returns an
// error, listing every problem it found, rather than a profile that is only
// partly measured.
func calibrate(s *suite, profileName string, data *calibData, o calibrateOptions) (*calibrated, error) {
	src, err := s.profile(profileName)
	if err != nil {
		return nil, err
	}
	prof := src.DeepCopy()
	prof.TypeMeta = metaOf("BurnInProfile")
	from := prof.Annotations[annProvenance()]
	if from != provPredicted && from != provGenerated {
		return nil, fmt.Errorf("profile %s has provenance %q; only a %q or %q profile is calibrated (a measured profile has nothing to correct)",
			prof.Name, from, provPredicted, provGenerated)
	}
	res := &calibrated{From: from}
	var problems []string
	seen := map[string]bool{}
	docs := map[string]*api.BurnInTest{}
	var docOrder []string
	plainUse := map[string]bool{} // tests some non-variant entry applies thresholds from

	getDoc := func(ref string) (*api.BurnInTest, error) {
		if t, ok := docs[ref]; ok {
			return t, nil
		}
		t := s.Tests[ref].DeepCopy()
		t.TypeMeta = metaOf("BurnInTest")
		if p := t.Annotations[annProvenance()]; p != "" && p != provPredicted && p != provGenerated {
			return nil, fmt.Errorf("test %s has provenance %q, not %q or %q", t.Name, p, provPredicted, provGenerated)
		}
		docs[ref] = t
		docOrder = append(docOrder, ref)
		return t, nil
	}

	for i := range prof.Spec.Tests {
		pt := &prof.Spec.Tests[i]
		spec, name, err := s.resolveTest(prof.Name, i, *pt)
		if err != nil {
			return nil, err
		}
		var parent *[]contract.Threshold
		if pt.Inline != nil {
			parent = &pt.Inline.Thresholds
		} else {
			t, err := getDoc(pt.TestRef)
			if err != nil {
				return nil, err
			}
			parent = &t.Spec.Thresholds
		}

		if len(pt.Variants) == 0 {
			if seen[name] {
				return nil, fmt.Errorf("profile %s names the test %q twice", prof.Name, name)
			}
			seen[name] = true
			if pt.TestRef != "" {
				plainUse[pt.TestRef] = true
			}
			problems = append(problems, res.gates(name, "", parent, data, o)...)
			continue
		}

		required := pt.Required == nil || *pt.Required
		cells := plan.ExpandVariants(name, spec, required, pt.Variants)
		for vi := range pt.Variants {
			v := &pt.Variants[vi]
			cell := cells[vi]
			if seen[cell.Name] {
				return nil, fmt.Errorf("profile %s names the test %q twice", prof.Name, cell.Name)
			}
			seen[cell.Name] = true
			eff := append([]contract.Threshold(nil), cell.Spec.Thresholds...)
			if v.Thresholds != nil {
				eff = append([]contract.Threshold(nil), v.Thresholds...)
			}
			problems = append(problems, res.gates(cell.Name, axesSuffix(v.Axes), &eff, data, o)...)
			if eff == nil {
				eff = []contract.Threshold{}
			}
			v.Thresholds = eff
		}
		if pt.Inline != nil {
			pt.Inline.Thresholds = nil
		}
	}
	if len(problems) > 0 {
		return nil, fmt.Errorf("cannot calibrate %s:\n  %s", prof.Name, strings.Join(problems, "\n  "))
	}
	for _, ref := range docOrder {
		t := docs[ref]
		if !plainUse[ref] {
			// Every cell that uses it carries its own thresholds now; what is
			// left here would never be applied, and would still read as measured.
			t.Spec.Thresholds = nil
		}
		stamp(&t.ObjectMeta, res)
		res.Docs = append(res.Docs, t)
	}
	sort.Strings(res.Unmeasured)
	stamp(&prof.ObjectMeta, res)
	// The profile document leads, the tests it references follow.
	res.Docs = append([]any{prof}, res.Docs...)
	return res, nil
}

// gates calibrates one execution's thresholds in place, appending diff rows.
func (res *calibrated) gates(test, suffix string, ths *[]contract.Threshold, data *calibData, o calibrateOptions) []string {
	var problems []string
	gated := map[string]bool{}
	for j := range *ths {
		th := &(*ths)[j]
		gated[th.Metric] = true
		key := test + "/" + th.Metric + suffix
		pooled, all, outs := data.observe(key, o.K, o.Margin)
		row, errs := calibrateGate(test, key, th, pooled, all, o)
		for _, ou := range outs {
			if th.Comparison == contract.GTE || th.Comparison == contract.LTE {
				res.Outliers = append(res.Outliers, ou)
				row.Note = strings.TrimSpace(row.Note + fmt.Sprintf(" [left out: %s]", ou.Node))
			}
		}
		problems = append(problems, errs...)
		if row.Flag == "UNMEASURED" {
			res.Unmeasured = append(res.Unmeasured, key)
		}
		if len(errs) == 0 {
			th.Value = row.Proposed
			// A value the runs measured is no longer a prediction. Leaving the
			// mark would report every pass against a calibrated floor as
			// provisional; an UNMEASURED gate keeps its predicted value and mark.
			if row.Flag != "UNMEASURED" {
				th.Provenance = ""
			}
		}
		res.Rows = append(res.Rows, row)
	}
	res.Rows = append(res.Rows, ungatedRows(test, suffix, gated, data)...)
	return problems
}

func axesSuffix(axes map[string]string) string {
	if len(axes) == 0 {
		return ""
	}
	parts := make([]string, 0, len(axes))
	for a, v := range axes {
		parts = append(parts, a+"="+v)
	}
	sort.Strings(parts)
	return "[" + strings.Join(parts, ",") + "]"
}

func metaOf(kind string) metav1.TypeMeta {
	return metav1.TypeMeta{APIVersion: api.GroupVersion.String(), Kind: kind}
}

// calibrateGate decides one threshold. pooled are the values allowed to shape
// a band, all every run's value (a fault counter sees every one). The returned
// row's Proposed is the new value; problems are reasons the whole calibration
// must be refused.
func calibrateGate(test, where string, th *contract.Threshold, pooled, all []float64, o calibrateOptions) (calibRow, []string) {
	row := calibRow{Test: test, Metric: th.Metric, Comparison: string(th.Comparison), Predicted: th.Value, Proposed: th.Value}
	pv, perr := strconv.ParseFloat(strings.TrimSpace(th.Value), 64)
	if perr != nil {
		return row, []string{where + ": threshold value " + strconv.Quote(th.Value) + " is not a number"}
	}
	vals := pooled
	if th.Comparison == contract.EQ || th.Comparison == contract.NEQ {
		vals = all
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
func ungatedRows(test, suffix string, gated map[string]bool, data *calibData) []calibRow {
	var rows []calibRow
	prefix := test + "/"
	for _, k := range data.keys() {
		if !strings.HasPrefix(k, prefix) {
			continue
		}
		metric, sfx, _ := strings.Cut(strings.TrimPrefix(k, prefix), "[")
		if sfx != "" {
			sfx = "[" + sfx
		}
		if sfx != suffix {
			continue
		}
		m, ok := contract.Lookup(metric)
		if gated[metric] || !ok || m.ThresholdUse != contract.ThresholdUseAcceptance || compare.DirectionOf(metric) == compare.Neutral {
			continue
		}
		_, vals, _ := data.observe(k, 0, 0)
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

// stamp marks an object calibrated. The calibration note itself is added by
// renderCalibrated, once every gate is decided.
func stamp(m *metav1.ObjectMeta, res *calibrated) {
	ann := map[string]string{}
	for k, v := range m.Annotations {
		ann[k] = v
	}
	if b, ok := ann[annBasis()]; ok {
		ann[annPredictedBasis()] = b
		delete(ann, annBasis())
	}
	ann[annProvenance()] = provCalibrated
	m.Annotations = ann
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

func printCalibration(w io.Writer, res *calibrated, data *calibData, o calibrateOptions) {
	fmt.Fprintf(w, "calibrated from %d run(s) on %d node(s) of %s (inputs %s)\n", data.Runs, len(data.Nodes), strings.Join(data.nodeNames(), ", "), o.InputsDigest)
	fmt.Fprintf(w, "rule: %s (k=%g, margin=%g), prediction tolerance %g\n\n", calibrationRuleDoc, o.K, o.Margin, o.Tolerance)
	tw := tabwriter.NewWriter(w, 0, 2, 2, ' ', 0)
	fmt.Fprintln(tw, "TEST\tMETRIC\tGATE\tPREDICTED\tP5\tMEDIAN\tP95\tPROPOSED\tN\tFLAG\tNOTE")
	for _, r := range res.Rows {
		n := "-"
		if r.N > 0 {
			n = strconv.Itoa(r.N)
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n", r.Test, r.Metric, dash(shortCmp(r.Comparison)),
			dash(r.Predicted), dash(r.P5), dash(r.Median), dash(r.P95), dash(r.Proposed), n, r.Flag, r.Note)
	}
	_ = tw.Flush() // a printed report, as fmt.Fprint* to it is
	if len(res.Outliers) > 0 {
		fmt.Fprintln(w, "\nOUTLIER NODES (left out of the band for that metric; they will not pass the gate it sets)")
		for _, ou := range res.Outliers {
			fmt.Fprintf(w, "  %s  %s  median %s against the pool's %s\n", ou.Node, ou.Key, fmtNum(ou.Median), fmtNum(ou.PoolMedian))
		}
	}
	fmt.Fprintf(w, "\n%d prediction(s) flagged (WRONG, OFF or UNSTABLE)\n", res.flagged())
}

func (res *calibrated) flagged() int {
	n := 0
	for _, r := range res.Rows {
		if r.Flag == "WRONG" || r.Flag == "OFF" || r.Flag == "UNSTABLE" {
			n++
		}
	}
	return n
}

func dash(s string) string {
	if s == "" {
		return "-"
	}
	return s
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
func renderCalibrated(res *calibrated, data *calibData, o calibrateOptions) ([]byte, error) {
	var outNodes []string
	seen := map[string]bool{}
	for _, ou := range res.Outliers {
		if !seen[ou.Node] {
			seen[ou.Node] = true
			outNodes = append(outNodes, ou.Node)
		}
	}
	sort.Strings(outNodes)
	note, err := json.Marshal(calibrationNote{
		N: data.Runs, Nodes: len(data.Nodes), Model: data.Model, Date: o.Date.Format("2006-01-02"), InputsDigest: o.InputsDigest,
		From: res.From, K: o.K, Margin: o.Margin, Rule: calibrationRuleDoc, Unmeasured: res.Unmeasured, OutlierNodes: outNodes,
	})
	if err != nil {
		return nil, err
	}
	for _, m := range res.stamped {
		m.Annotations[annCalibration()] = string(note)
	}
	var b strings.Builder
	fmt.Fprintf(&b, "# CALIBRATED from %d run(s) on %d node(s) (%s) on %s, replacing a %s profile.\n",
		data.Runs, len(data.Nodes), strings.Join(data.nodeNames(), ", "), o.Date.Format("2006-01-02"), res.From)
	fmt.Fprintf(&b, "# Every threshold below was derived from those measurements by this rule:\n#   %s\n", calibrationRuleDoc)
	fmt.Fprintf(&b, "# Inputs: %s\n# Comments in the predicted file are not carried over; its basis is in the %s annotation.\n", o.InputsDigest, annPredictedBasis())
	for i, d := range res.Docs {
		y, err := marshalObject(d)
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

// marshalObject renders an API object as YAML without the empty status and
// null creationTimestamp the Go types would otherwise print.
func marshalObject(d any) ([]byte, error) {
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
	return yaml.Marshal(m)
}

// calibrateGateOf is calibrateGate for a metric whose values are all pooled,
// as a single node's are.
func calibrateGateOf(test string, th *contract.Threshold, vals []float64, o calibrateOptions) (calibRow, []string) {
	return calibrateGate(test, test+"/"+th.Metric, th, vals, vals, o)
}
