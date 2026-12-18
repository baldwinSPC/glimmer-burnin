package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/baldwinSPC/glimmer-burnin/pkg/compare"
	"github.com/baldwinSPC/glimmer-burnin/pkg/contract"
	"github.com/baldwinSPC/glimmer-burnin/pkg/localrun"
)

const baselineUsage = `burnin baseline — turn replicate runs into a baseline

USAGE
  burnin baseline promote --results-dir DIR [--results-dir DIR]... --as NAME --out FILE

  Reads the finished runs in each DIR (one node, one configuration) and writes
  each numeric metric's replicate distribution: the values, mean, sample SD
  and CV. A metric is ENFORCEABLE only from at least 5 clean runs, because
  fewer says nothing reliable about run-to-run variation. A run that errored
  on a test contributes nothing to that test's metrics.

  Runs whose fingerprints differ (another kernel, OS or accelerator) are
  refused: their spread would be partly configuration drift.
`

const compareUsage = `burnin compare — has anything changed?

USAGE
  burnin compare --baseline FILE --results-dir DIR [flags]
      one run against a promoted baseline
  burnin compare --results-dir DIR... --peer-results-dir DIR... [flags]
      two nodes' runs of one profile against each other
  burnin compare --drift [--results-dir DIR...] [--telemetry FILE...] [flags]
      is anything trending: across one node's successive runs, across the
      segments of one run's segmented soak, or within a soak (a soak runner's
      telemetry.jsonl artifact, or a log holding it; burnin run files it as
      DIR/artifacts/<test>/attempt-<N>/telemetry.jsonl)

  A comparison is NOT a verdict. REGRESSION says a number moved against its
  reference by more than the tolerance and more than the reference's own
  spread allows; it does not say the hardware failed, because a baseline can
  be wrong. Thresholds decide Pass and Fail.

  Outcomes, first match wins: MISSING, NOT_COMPARABLE (with the cause, such as
  differing kernel or driver), UNUSABLE_INPUT (the run errored),
  INSUFFICIENT_PRECISION (too few replicates), then MATCH,
  NO_SIGNIFICANT_DIFFERENCE, REGRESSION or IMPROVEMENT.

  Significance is Holm-corrected across the metrics in one comparison, so a
  comparison of many metrics does not flag one by chance. Between nodes, each
  metric needs at least 2 runs per node and gets a Welch t test; with 1 it is
  INSUFFICIENT_PRECISION. The same runs always give the same results. A fault
  counter (ECC, Xid, miscompares) against a zero reference is a REGRESSION on
  any rise, with no spread needed.

  burnin compare --firmware --results-dir DIR... [--enforce] [--json]
      firmware across many nodes: for every model (systemProductName and
      boardName), each component (biosVersion, bmcFirmwareVersion,
      gpuVbiosVersions, gpuInforomVersions, nicFirmwareVersions,
      nvmeFirmwareRevisions) whose version differs between nodes, and which
      nodes run which. Pass a rack's results to find mixed firmware in it.
      Nodes that could not read a component are listed, never counted as
      agreeing. A difference is not a verdict either: a manifest says which
      version is right.

  --drift fits a Theil-Sen slope to each metric across the runs (oldest
  first, one step per run) and to each device's post-warm-up SM clock (or a
  fabric soak's per-window bandwidth) within a soak (cut into 16 window
  means, one step per window), and reports the slope with its interval. A
  --results-dir holding one run whose soak burnin run segmented into more
  than 2 segments is fitted across those segments instead (one step per
  segment, each clean attempt's own metrics from DIR/journal.json). Each
  --telemetry artifact burnin run filed is keyed <test>/attempt-<N>, so the
  segments of one soak can be given together. DRIFT needs at least 8 points, an interval that
  excludes zero, a Mann-Kendall p that survives the same Holm correction
  across everything in the invocation, and a change across the series beyond
  the tolerance; anything else is STEADY. Drift is never enforced.

FLAGS
  --tolerance       relative change that always counts as a MATCH (default 0.05)
  --tolerance-for   per metric, e.g. bandwidthGbps=0.02 (repeatable)
  --enforce         exit 1 on a REGRESSION in an enforceable baseline metric,
                    or with --firmware on any firmware drift
  --json            print the results as JSON

EXIT
  0  compared (including regressions, unless --enforce)
  1  --enforce and an enforceable metric regressed
  3  could not compare
`

func runBaseline(args []string) error {
	if len(args) == 0 || args[0] != "promote" {
		fmt.Fprint(os.Stderr, baselineUsage)
		return exitWith(exitError, fmt.Errorf("baseline: the only subcommand is promote"))
	}
	fs := flag.NewFlagSet("baseline promote", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	fs.Usage = func() { fmt.Fprint(os.Stderr, baselineUsage) }
	var dirs multiFlag
	var name, out string
	fs.Var(&dirs, "results-dir", "a run's results directory (repeatable)")
	fs.StringVar(&name, "as", "", "the baseline's name")
	fs.StringVar(&out, "out", "", "where to write the baseline file")
	if err := fs.Parse(args[1:]); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return exitWith(exitError, err)
	}
	if len(dirs) == 0 || name == "" || out == "" {
		fs.Usage()
		return exitWith(exitError, fmt.Errorf("--results-dir, --as and --out are required"))
	}
	side, err := loadSide(dirs)
	if err != nil {
		return exitWith(exitError, err)
	}
	b, err := compare.Promote(name, side, cliProducer(), time.Now())
	if err != nil {
		return exitWith(exitError, err)
	}
	if _, err := os.Stat(out); err == nil {
		return exitWith(exitError, fmt.Errorf("%s exists; a baseline is not overwritten in place", out))
	}
	if err := writeJSON(out, b); err != nil {
		return exitWith(exitError, err)
	}
	enforceable := 0
	for _, m := range b.Metrics {
		if m.Enforceable {
			enforceable++
		}
	}
	fmt.Printf("baseline %q: %d run(s) of %s, %d metric(s), %d enforceable (need %d clean runs each)\n",
		name, b.Replicates, b.Node, len(b.Metrics), enforceable, compare.MinReplicates)
	return nil
}

func runCompare(args []string) error {
	fs := flag.NewFlagSet("compare", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	fs.Usage = func() { fmt.Fprint(os.Stderr, compareUsage) }
	var dirs, peers, tolFor, telemetry multiFlag
	var baselineFile string
	var tol float64
	var enforce, asJSON, firmware, drift bool
	fs.Var(&dirs, "results-dir", "the run(s) being compared (repeatable)")
	fs.BoolVar(&firmware, "firmware", false, "compare firmware across the nodes of every --results-dir")
	fs.Var(&peers, "peer-results-dir", "the other node's run(s) (repeatable)")
	fs.StringVar(&baselineFile, "baseline", "", "a promoted baseline file")
	fs.Float64Var(&tol, "tolerance", 0.05, "relative change that always counts as a MATCH")
	fs.Var(&tolFor, "tolerance-for", "metric=fraction (repeatable)")
	fs.BoolVar(&enforce, "enforce", false, "exit 1 on an enforceable regression")
	fs.BoolVar(&asJSON, "json", false, "print JSON")
	fs.BoolVar(&drift, "drift", false, "report trends across runs and within soaks")
	fs.Var(&telemetry, "telemetry", "a soak's telemetry.jsonl or runner log, with --drift (repeatable)")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return exitWith(exitError, err)
	}
	if firmware {
		if len(dirs) == 0 || baselineFile != "" || len(peers) > 0 || drift || len(telemetry) > 0 {
			fs.Usage()
			return exitWith(exitError, fmt.Errorf("--firmware takes --results-dir only (one per node, or a directory of several)"))
		}
		return compareFirmware(dirs, enforce, asJSON)
	}
	switch {
	case drift && (baselineFile != "" || len(peers) > 0 || enforce):
		fs.Usage()
		return exitWith(exitError, fmt.Errorf("--drift takes no --baseline, --peer-results-dir or --enforce"))
	case drift && len(dirs) == 0 && len(telemetry) == 0:
		fs.Usage()
		return exitWith(exitError, fmt.Errorf("--drift needs --results-dir or --telemetry"))
	case !drift && len(telemetry) > 0:
		fs.Usage()
		return exitWith(exitError, fmt.Errorf("--telemetry is read only with --drift"))
	case !drift && (len(dirs) == 0 || (baselineFile == "") == (len(peers) == 0)):
		fs.Usage()
		return exitWith(exitError, fmt.Errorf("give --results-dir and exactly one of --baseline or --peer-results-dir"))
	}
	o := compare.Options{DefaultTolerance: tol, Alpha: 0.05, Enforce: enforce, Tolerance: map[string]float64{}}
	for _, kv := range tolFor {
		k, v, ok := strings.Cut(kv, "=")
		f, err := strconv.ParseFloat(v, 64)
		if !ok || err != nil || f < 0 {
			return exitWith(exitError, fmt.Errorf("--tolerance-for %q: want metric=fraction", kv))
		}
		o.Tolerance[k] = f
	}

	if drift {
		series, err := driftSeries(dirs, telemetry)
		if err != nil {
			return exitWith(exitError, err)
		}
		return emit(compare.Drift(series, o), asJSON)
	}

	cur, err := loadSide(dirs)
	if err != nil {
		return exitWith(exitError, err)
	}
	var results []compare.Result
	if baselineFile != "" {
		data, err := os.ReadFile(baselineFile)
		if err != nil {
			return exitWith(exitError, err)
		}
		var b compare.Baseline
		if err := json.Unmarshal(data, &b); err != nil || b.Schema != compare.BaselineSchema {
			return exitWith(exitError, fmt.Errorf("%s is not a %s file", baselineFile, compare.BaselineSchema))
		}
		if results, err = compare.AgainstBaseline(cur, &b, o); err != nil {
			return exitWith(exitError, err)
		}
	} else {
		peer, err := loadSide(peers)
		if err != nil {
			return exitWith(exitError, err)
		}
		results = compare.Symmetry(cur, peer, o)
	}

	if err := emit(results, asJSON); err != nil {
		return err
	}
	for _, r := range results {
		if r.Enforced {
			return exitWith(exitFail, fmt.Errorf("an enforceable metric regressed: %s", r.Key))
		}
	}
	return nil
}

func emit(results []compare.Result, asJSON bool) error {
	if asJSON {
		b, _ := json.MarshalIndent(results, "", "  ")
		fmt.Println(string(b))
		return nil
	}
	if err := printResults(results); err != nil {
		return fmt.Errorf("writing the comparison table: %w", err)
	}
	return nil
}

// driftSeries is everything one --drift invocation tests, so that it is one
// Holm family: each metric across the runs in dirs, and each device's clock
// within each telemetry file, keyed by the file's base name (or, for an
// artifact burnin run filed, by its test and attempt).
//
// A results directory holding ONE run whose soak was segmented into more than
// two segments has nothing to fit across runs: its envelope carries one fold.
// Its segments do: each metric of such a soak is fitted across them instead,
// one point per segment, from the attempts its journal recorded.
func driftSeries(dirs, telemetry []string) ([]compare.Series, error) {
	var out []compare.Series
	if len(dirs) > 0 {
		side, err := loadSide(dirs)
		if err != nil {
			return nil, err
		}
		runs := compare.RunSeries(side)
		if len(dirs) == 1 && len(side.Runs) == 1 {
			soaks, err := segmentedSoaks(dirs[0], side.Runs[0])
			if err != nil {
				return nil, err
			}
			runs = overlaySeries(runs, compare.SegmentSeries(soaks))
		}
		out = append(out, runs...)
	}
	names := map[string]string{}
	for _, p := range telemetry {
		if sanitizedAncestor(p) {
			return nil, fmt.Errorf("%s is in a sanitised result, and a sanitised result is never compared", p)
		}
		name := telemetryName(p)
		if prev, ok := names[name]; ok {
			return nil, fmt.Errorf("%s and %s would both report as %q; compare them in separate invocations", prev, p, name)
		}
		names[name] = p
		f, err := os.Open(p)
		if err != nil {
			return nil, err
		}
		s, err := compare.TelemetrySeries(name, f)
		_ = f.Close() // read-only; the parse error is the one that matters
		if err != nil {
			return nil, err
		}
		out = append(out, s...)
	}
	return out, nil
}

// telemetryName is what a telemetry file's series are keyed by: the test's name
// and attempt for an artifact burnin run filed (DIR/artifacts/<test>/
// attempt-<N>/telemetry.jsonl gives <test>/attempt-<N>), since every soak's
// artifact has the same file name, and otherwise the file's base name without
// its extension. Each segment of a segmented soak is its own attempt, so the
// segments of one soak can be given together; two inputs that would still
// share a key (the same attempt of two runs' copies of one test) are refused
// rather than silently merged.
func telemetryName(p string) string {
	attempt := filepath.Dir(filepath.Clean(p))
	test := filepath.Dir(attempt)
	if isAttemptDir(filepath.Base(attempt)) && filepath.Base(filepath.Dir(test)) == "artifacts" {
		return filepath.Base(test) + "/" + filepath.Base(attempt)
	}
	return strings.TrimSuffix(filepath.Base(p), filepath.Ext(p))
}

// segmentedSoaks reads the journal burnin run keeps in a results directory
// (DIR/journal.json) and returns the settled soaks it segmented into more than
// two segments, with every attempt each made. A directory without a journal (a
// run without --results-dir journalling, an operator envelope) has none. A
// journal of another run than the directory's envelope is refused: the
// segments would not be that run's.
func segmentedSoaks(dir, runUID string) ([]compare.SegmentedTest, error) {
	if fi, err := os.Stat(dir); err != nil || !fi.IsDir() {
		return nil, nil
	}
	r, err := os.OpenRoot(dir)
	if err != nil {
		return nil, err
	}
	defer func() { _ = r.Close() }()
	data, err := r.ReadFile(journalName)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("%s: %w", filepath.Join(dir, journalName), err)
	}
	var j struct {
		RunUID  string                `json:"runUID"`
		Settled []localrun.TestResult `json:"settled"`
	}
	if err := json.Unmarshal(data, &j); err != nil {
		return nil, fmt.Errorf("%s is not a run journal: %w", filepath.Join(dir, journalName), err)
	}
	if j.RunUID != runUID {
		return nil, fmt.Errorf("%s is the journal of run %q, but the envelope is of run %q",
			filepath.Join(dir, journalName), j.RunUID, runUID)
	}
	var out []compare.SegmentedTest
	for _, t := range j.Settled {
		if t.Segments == nil || t.Segments.Completed <= 2 {
			continue
		}
		st := compare.SegmentedTest{Name: t.Name, VariantAxes: t.VariantAxes}
		for _, a := range t.Attempts {
			st.Attempts = append(st.Attempts, compare.SegmentAttempt{
				Attempt: a.Attempt, Phase: string(a.Phase), Metrics: a.Metrics})
		}
		out = append(out, st)
	}
	return out, nil
}

// overlaySeries replaces each series in base with the one in over under the
// same key, and adds over's others, in key order.
func overlaySeries(base, over []compare.Series) []compare.Series {
	if len(over) == 0 {
		return base
	}
	byKey := make(map[string]compare.Series, len(base)+len(over))
	for _, s := range base {
		byKey[s.Key] = s
	}
	for _, s := range over {
		byKey[s.Key] = s
	}
	out := make([]compare.Series, 0, len(byKey))
	for _, s := range byKey {
		out = append(out, s)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Key < out[j].Key })
	return out
}

// isAttemptDir reports whether name is one writeAttemptArtifacts makes:
// attempt-<N>.
func isAttemptDir(name string) bool {
	n, ok := strings.CutPrefix(name, "attempt-")
	if !ok || n == "" {
		return false
	}
	for _, c := range n {
		if c < '0' || c > '9' {
			return false
		}
	}
	return true
}

// sanitizedAncestor reports whether any directory holding p is a sanitised
// result. burnin run files a telemetry artifact three levels below the results
// directory, which is where the marker is.
func sanitizedAncestor(p string) bool {
	abs, err := filepath.Abs(p)
	if err != nil {
		abs = p
	}
	for d := filepath.Dir(abs); ; d = filepath.Dir(d) {
		if isSanitized(d) {
			return true
		}
		if parent := filepath.Dir(d); parent == d {
			return false
		}
	}
}

func printResults(rs []compare.Result) error {
	w := tabwriter.NewWriter(os.Stdout, 0, 2, 2, ' ', 0)
	fmt.Fprintln(w, "METRIC\tOUTCOME\tCURRENT\tREFERENCE\tCHANGE\tDETAIL")
	num := func(p *float64) string {
		if p == nil {
			return "-"
		}
		return strconv.FormatFloat(*p, 'g', 6, 64)
	}
	for _, r := range rs {
		change := "-"
		if r.RelDelta != nil {
			change = fmt.Sprintf("%+.1f%%", 100**r.RelDelta)
		}
		detail := r.Cause
		switch {
		case r.Slope != nil && len(r.Interval) == 2:
			// A drift row: the slope is the finding, and the cause (which
			// way, and whether that is worse) follows it.
			detail = fmt.Sprintf("%s slope %.4g/%s [%.4g, %.4g] over %d", r.Method, *r.Slope, r.Step,
				r.Interval[0], r.Interval[1], r.Points)
			if r.AdjustedP != nil {
				detail += fmt.Sprintf(" adjusted p=%.3g", *r.AdjustedP)
			}
			if r.Cause != "" {
				detail += "; " + r.Cause
			}
		case detail == "" && len(r.Interval) == 2:
			detail = fmt.Sprintf("%s [%.4g, %.4g]", r.Method, r.Interval[0], r.Interval[1])
			if r.AdjustedP != nil {
				detail += fmt.Sprintf(" adjusted p=%.3g", *r.AdjustedP)
			}
		case detail == "" && r.Method != "":
			detail = r.Method
		}
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%s\n", r.Key, r.Outcome, num(r.Current), num(r.Reference), change, detail)
	}
	return w.Flush()
}

// loadSide reads every envelope in each results directory (or its envelopes/
// subdirectory). A sanitised directory is refused: its identity is a
// pseudonym, so "same hardware?" cannot be answered honestly (#548).
func loadSide(dirs []string) (*compare.Side, error) {
	set, err := readEnvelopes(dirs)
	if err != nil {
		return nil, err
	}
	return compare.Collect(set.Envs)
}

// envelopeSet is what readEnvelopes read: the envelopes, the files they came
// from, and a digest of those files' bytes.
type envelopeSet struct {
	Envs []*contract.Envelope
	// Files are the envelope files read, in the order read. Input is the index
	// of the argument they came under and Rel their path below it.
	Files []envelopeFile
	// Digest is the SHA-256 of the sorted per-file SHA-256s, so it does not
	// depend on directory order or on what the files are called. A calibrated
	// profile records it, which makes "which runs was this measured from?" a
	// question with an answer.
	Digest string
}

type envelopeFile struct {
	Input  int
	Path   string
	Rel    string
	SHA256 string
}

// readEnvelopes does loadSide's reading and keeps what it read.
func readEnvelopes(dirs []string) (*envelopeSet, error) {
	set := &envelopeSet{}
	var sums []string
	for i, d := range dirs {
		if isSanitized(d) || isSanitized(filepath.Dir(d)) {
			return nil, fmt.Errorf("%s is a sanitised result, and a sanitised result is never compared", d)
		}
		root := d
		if fi, err := os.Stat(filepath.Join(d, "envelopes")); err == nil && fi.IsDir() {
			root = filepath.Join(d, "envelopes")
		}
		found, err := walkEnvelopes(root)
		if err != nil {
			return nil, err
		}
		for _, f := range found {
			set.Envs = append(set.Envs, f.env)
			sum := sha256.Sum256(f.data)
			hexsum := hex.EncodeToString(sum[:])
			sums = append(sums, hexsum)
			rel, rerr := filepath.Rel(filepath.Dir(root), f.path)
			if rerr != nil || root == f.path {
				rel = filepath.Base(f.path)
			}
			set.Files = append(set.Files, envelopeFile{Input: i, Path: f.path, Rel: filepath.ToSlash(rel), SHA256: hexsum})
		}
	}
	sort.Strings(sums)
	h := sha256.Sum256([]byte(strings.Join(sums, "\n")))
	set.Digest = "sha256:" + hex.EncodeToString(h[:])
	return set, nil
}

// walkedEnvelope is one envelope file walkEnvelopes read: the envelope, the
// bytes it was parsed from, and its path under the walked root.
type walkedEnvelope struct {
	env  *contract.Envelope
	data []byte
	path string
}

// walkEnvelopes reads every envelope under root, in path order.
//
// The walk and every read go through an os.Root opened on root, so a file in
// the tree that is a symlink out of it — or a directory swapped for one while
// the walk is under way — is refused rather than followed: a comparison reads
// what is in the results directory it was pointed at, and nothing else.
//
// A root that is one file, not a directory, is read through a Root opened on
// its parent, by its own name.
func walkEnvelopes(root string) ([]walkedEnvelope, error) {
	if fi, err := os.Stat(root); err == nil && !fi.IsDir() {
		return walkEnvelopeFile(root)
	}
	r, err := os.OpenRoot(root)
	if err != nil {
		return nil, err
	}
	defer func() { _ = r.Close() }()

	var out []walkedEnvelope
	err = fs.WalkDir(r.FS(), ".", func(rel string, e fs.DirEntry, err error) error {
		if err != nil || e.IsDir() || filepath.Ext(rel) != ".json" {
			return err
		}
		p := filepath.Join(root, filepath.FromSlash(rel))
		data, err := r.ReadFile(filepath.FromSlash(rel))
		if err != nil {
			return fmt.Errorf("%s: %w", p, err)
		}
		var env contract.Envelope
		// Unknown fields are ignored; a newer schema major is refused.
		if err := json.Unmarshal(data, &env); err != nil {
			return fmt.Errorf("%s is not an envelope: %w", p, err)
		}
		if err := env.CheckReadable(); err != nil {
			return fmt.Errorf("%s: %w", p, err)
		}
		out = append(out, walkedEnvelope{env: &env, data: data, path: p})
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// walkEnvelopeFile is walkEnvelopes for a root that is a single file.
func walkEnvelopeFile(path string) ([]walkedEnvelope, error) {
	if filepath.Ext(path) != ".json" {
		return nil, nil
	}
	r, err := os.OpenRoot(filepath.Dir(path))
	if err != nil {
		return nil, err
	}
	defer func() { _ = r.Close() }()
	data, err := r.ReadFile(filepath.Base(path))
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	var env contract.Envelope
	if err := json.Unmarshal(data, &env); err != nil {
		return nil, fmt.Errorf("%s is not an envelope: %w", path, err)
	}
	if err := env.CheckReadable(); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return []walkedEnvelope{{env: &env, data: data, path: path}}, nil
}

// loadEnvelopes is readEnvelopes without the record of what was read.
func loadEnvelopes(dirs []string) ([]*contract.Envelope, error) {
	set, err := readEnvelopes(dirs)
	if err != nil {
		return nil, err
	}
	return set.Envs, nil
}

// compareFirmware is `burnin compare --firmware`.
func compareFirmware(dirs []string, enforce, asJSON bool) error {
	envs, err := loadEnvelopes(dirs)
	if err != nil {
		return exitWith(exitError, err)
	}
	invs := compare.FirmwareInventories(envs)
	if len(invs) == 0 {
		return exitWith(exitError, fmt.Errorf("no finished run reports firmware; run fingerprint-probe first"))
	}
	drift := compare.FirmwareDriftAcross(invs)
	if asJSON {
		b, _ := json.MarshalIndent(drift, "", "  ")
		fmt.Println(string(b))
	} else {
		w := tabwriter.NewWriter(os.Stdout, 0, 2, 2, ' ', 0)
		fmt.Fprintln(w, "MODEL\tCOMPONENT\tVERSION\tNODES")
		for _, d := range drift {
			versions := make([]string, 0, len(d.Values))
			for v := range d.Values {
				versions = append(versions, v)
			}
			sort.Strings(versions)
			for _, v := range versions {
				fmt.Fprintf(w, "%s\t%s\t%s\t%s\n", d.Model, d.Component, v, strings.Join(d.Values[v], ","))
			}
			if len(d.Unknown) > 0 {
				fmt.Fprintf(w, "%s\t%s\t(unknown)\t%s\n", d.Model, d.Component, strings.Join(d.Unknown, ","))
			}
		}
		if err := w.Flush(); err != nil {
			return fmt.Errorf("writing the firmware drift table: %w", err)
		}
		fmt.Printf("%d node(s), %d component(s) differ across nodes of one model\n", len(invs), len(drift))
	}
	if enforce && len(drift) > 0 {
		return exitWith(exitFail, fmt.Errorf("firmware differs across nodes of one model"))
	}
	return nil
}
