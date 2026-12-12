package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"syscall"
	"time"

	api "github.com/baldwinSPC/glimmer-burnin/api/v1alpha1"
	"github.com/baldwinSPC/glimmer-burnin/pkg/group"
	"github.com/baldwinSPC/glimmer-burnin/pkg/localrun"
	"github.com/baldwinSPC/glimmer-burnin/pkg/runner"
	"github.com/baldwinSPC/glimmer-burnin/pkg/verdict"
)

// `burnin merge` is the half of Group scope that no rank can do for itself.
//
// A GROUP VERDICT IS ABOUT THE COLLECTIVE. Rank 0 holds the bandwidth figure,
// but whether every rank took part is a fact invisible from inside any one of
// them — and it is the fact that decides whether there is a verdict at all. So
// each rank writes a record and this reads all N.
//
// The fold is pkg/group's, the operator's own, so a bare-metal collective and
// an in-cluster one elect the same verdict and the same metric values from the
// same rank reports.

const mergeUsage = `burnin merge — fold every rank's record into the collective's verdict

USAGE
  burnin merge --results-dir DIR [flags]

  Each DIR is one rank's own sealed results directory, as written by
  ` + "`burnin run --rank i --collective-id ID`" + `: copy each machine's whole
  directory (one --results-dir per rank), or point --results-dir at a shared
  filesystem. A directory that fails ` + "`burnin verify`" + ` is refused, and so are
  records whose collective ids are missing or differ.

FLAGS
  --results-dir   directory holding ranks/rank-NN.json (repeatable)
  --nranks        how many ranks the collective had. Defaults to what the
                  records themselves claim; pass it to be certain
  --allow-unsealed  merge directories that fail seal verification (hand-copied
                  rank files). By default every --results-dir must verify as
                  the rank sealed it; with this, each failure is warned about
                  and recorded in merge-inputs.json beside the merged envelope
  --out           where to write the merged envelope (default: --results-dir)
  --sink-url      POST the merged envelope here
  --sink-token-file  file holding the bearer token
  --sink-hmac-key-file  file holding a shared key (32+ bytes) for the
                  Burnin-Signature-256 header (HMAC-SHA256 of the body)

A PARTIAL COLLECTIVE HAS NO VERDICT. If fewer than --nranks records are found,
this refuses and names the missing ranks. A collective is only measured if every
rank took part, and rendering a verdict from the ranks that happened to report
would certify machines nobody looked at.

EXIT CODES
  0  the collective passed
  1  the collective FAILED — measured, and fell short
  2  nothing was judged
  3  machinery: a missing rank, an unreadable record, a partial collective
`

// rankRecord is what one rank writes and this reads.
//
// Its own struct, with explicit JSON tags, rather than a map: this file is the
// boundary between N machines and one verdict, and a typo in a key name would
// silently drop a rank — which the refusal below would then report as a machine
// that never ran.
type rankRecord struct {
	Rank int `json:"rank"`
	// CollectiveID is shared by every rank of one collective (`--collective-id`).
	CollectiveID string                `json:"collectiveId,omitempty"`
	NRanks       int                   `json:"nranks"`
	Node         string                `json:"node"`
	Phase        string                `json:"phase"`
	StartedAt    time.Time             `json:"startedAt"`
	FinishedAt   time.Time             `json:"finishedAt"`
	Results      []localrun.TestResult `json:"results"`
	// Fingerprint is THIS RANK'S hardware, keyed by its node name — the same
	// shape the envelope carries.
	//
	// Recorded per rank because the merge runs somewhere else. The machine
	// folding the records is often a laptop, and probing IT would attribute a
	// laptop's kernel and PCI devices to a collective of eight accelerator
	// nodes: a fingerprint is "the hardware this verdict applies to", and that
	// would make it a statement about hardware that took no part in the test.
	Fingerprint map[string]string `json:"fingerprint,omitempty"`
	// Required names the tests that decide the run's exit code.
	//
	// Recorded rather than assumed, because a merge has no plan to read it
	// from — and assuming every merged test is required would make a failing
	// OPTIONAL collective exit 1, which is a hardware verdict the profile
	// deliberately did not ask for. Assuming none is required is the mistake
	// this field was added to fix: a passing collective exited 2, "nothing was
	// judged", which a CI job reads as hardware nobody measured.
	Required map[string]bool `json:"required,omitempty"`
	// Thresholds is each test's acceptance gates, keyed by test name.
	//
	// Recorded because the merged metrics are the only ones a collective's gate
	// may judge, and a merge has no profile to read the gates from. A record
	// without it (written by an older `burnin run`) gates nothing, exactly as
	// before.
	Thresholds map[string][]api.Threshold `json:"thresholds,omitempty"`
	// MinimumEvidence is the profile's spec.minimumEvidence, recorded for the
	// same reason as Required: the merge has no profile to read it from. Zero
	// (unset, or a record from an older `burnin run`) means the default of one.
	MinimumEvidence int32  `json:"minimumEvidence,omitempty"`
	Note            string `json:"note,omitempty"`
}

type mergeFlags struct {
	dirs          multiFlag
	nranks        int
	allowUnsealed bool
	out           string
	sink          sinkFlags
}

func runMerge(args []string) error {
	var f mergeFlags
	fs := flag.NewFlagSet("merge", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	fs.Usage = func() { fmt.Fprint(os.Stderr, mergeUsage) }

	fs.Var(&f.dirs, "results-dir", "directory holding ranks/rank-NN.json (repeatable)")
	fs.IntVar(&f.nranks, "nranks", 0, "how many ranks the collective had")
	fs.BoolVar(&f.allowUnsealed, "allow-unsealed", false, "accept results directories with no SHA256SUMS (hand-copied rank files)")
	fs.StringVar(&f.out, "out", "", "where to write the merged envelope")
	fs.StringVar(&f.sink.url, "sink-url", "", "POST the merged envelope here")
	fs.StringVar(&f.sink.tokenFile, "sink-token-file", "", "file holding the bearer token")
	fs.StringVar(&f.sink.hmacKeyFile, "sink-hmac-key-file", "", "file holding a shared key (32+ bytes) for the Burnin-Signature-256 header")
	fs.BoolVar(&f.sink.insecure, "sink-insecure-skip-tls-verify", false, "development only")
	fs.DurationVar(&f.sink.timeout, "sink-timeout", 30*time.Second, "per-attempt timeout")

	if err := fs.Parse(args); err != nil {
		return err
	}
	if len(f.dirs) == 0 {
		fs.Usage()
		return exitWith(exitError, fmt.Errorf("no --results-dir: where are the rank records?"))
	}

	inputs, err := checkSeals(f.dirs, f.allowUnsealed)
	if err != nil {
		return exitWith(exitError, err)
	}

	records, err := loadRankRecords(f.dirs)
	if err != nil {
		return exitWith(exitError, err)
	}
	if len(records) == 0 {
		return exitWith(exitError, fmt.Errorf(
			"no rank records under %s — a rank writes ranks/rank-NN.json only when `burnin run` was given --rank",
			strings.Join(f.dirs, ", ")))
	}

	nranks, err := expectedRanks(f.nranks, records)
	if err != nil {
		return exitWith(exitError, err)
	}

	report, fingerprint, err := mergeRanks(records, nranks)
	if err != nil {
		return exitWith(exitError, err)
	}

	// The fingerprint comes from the RECORDS, never from this machine. A merge
	// usually runs on a laptop, and probing it would attribute that laptop's
	// kernel and PCI devices to a collective of accelerator nodes.
	collective, err := collectiveIDOf(records)
	if err != nil {
		return exitWith(exitError, err)
	}
	id, err := NewCollectiveIdentity(report.Node, fingerprint, collective)
	if err != nil {
		return exitWith(exitError, err)
	}
	env, err := id.Final(report)
	if err != nil {
		return exitWith(exitError, err)
	}

	out := f.out
	if out == "" {
		out = f.dirs[0]
	}
	if err := writeJSON(filepath.Join(out, "envelopes", "001-RunPhaseChanged.json"), env); err != nil {
		warn("the merged envelope was not written: %v", err)
	} else if err := writeJSON(filepath.Join(out, mergeInputsFile), inputs); err != nil {
		warn("the merge's input record was not written: %v", err)
	} else if err := sealDir(out); err != nil {
		// Merge adds a file to a directory the run already sealed, so it must
		// re-seal or `burnin verify` would report its own envelope as foreign.
		warn("the merged envelope was written but the directory was not sealed: %v", err)
	}

	sender, err := f.sink.deliverer()
	if err != nil {
		return exitWith(exitError, err)
	}
	if sender != nil {
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer stop()
		deliver(ctx, os.Stderr, sender, env)
	}

	printSummary(report)
	if len(inputs.Unsealed) > 0 {
		fmt.Printf("\nMERGED FROM UNSEALED INPUTS (--allow-unsealed): %s — see %s\n",
			strings.Join(inputs.dirs(), ", "), filepath.Join(out, mergeInputsFile))
	}
	return exitWith(codeFor(report, requiredPlan(records)), nil)
}

// mergeInputsFile records, beside the merged envelope and under its seal, how
// the inputs were checked. It is how --allow-unsealed stays visible after the
// fact: a verdict folded from records nobody can verify says so in the
// directory that carries it, not only in a terminal that has since closed.
const mergeInputsFile = "merge-inputs.json"

// mergeInputs is what mergeInputsFile holds.
type mergeInputs struct {
	// AllowUnsealed is whether --allow-unsealed was given.
	AllowUnsealed bool `json:"allowUnsealed"`
	// Unsealed lists every input that failed seal verification and was merged
	// anyway. Empty unless AllowUnsealed.
	Unsealed []unsealedInput `json:"unsealed,omitempty"`
	Note     string          `json:"note,omitempty"`
}

type unsealedInput struct {
	Dir      string   `json:"dir"`
	Problems []string `json:"problems"`
}

func (m mergeInputs) dirs() []string {
	var out []string
	for _, u := range m.Unsealed {
		out = append(out, u.Dir)
	}
	return out
}

// checkSeals verifies every results directory against its SHA256SUMS. A
// record edited after the rank sealed it is not evidence, so by default any
// failure refuses the merge. --allow-unsealed is the explicit opt-out for
// hand-copied record files: the failures are still found, warned about and
// returned, so the merge can record them next to its verdict.
func checkSeals(dirs []string, allowUnsealed bool) (mergeInputs, error) {
	in := mergeInputs{AllowUnsealed: allowUnsealed}
	for _, dir := range dirs {
		problems, err := verifyDir(dir)
		if err != nil {
			return in, fmt.Errorf("verifying %s: %w", dir, err)
		}
		if len(problems) == 0 {
			continue
		}
		if !allowUnsealed {
			return in, fmt.Errorf("%s fails `burnin verify`, so its records are not trusted: %s. Merge the "+
				"directories exactly as the ranks wrote them, or pass --allow-unsealed for hand-copied record files",
				dir, strings.Join(problems, "; "))
		}
		warn("merging %s although it fails seal verification (--allow-unsealed): %s", dir, strings.Join(problems, "; "))
		in.Unsealed = append(in.Unsealed, unsealedInput{Dir: dir, Problems: problems})
	}
	if len(in.Unsealed) > 0 {
		in.Note = "Merged with --allow-unsealed. The listed inputs could not be verified against the " +
			"seal their rank wrote, so this verdict rests on records that may have been edited."
	}
	return in, nil
}

// collectiveIDOf returns the one collective id the records share. Records that
// name different collectives, or that name none, are refused: without one
// shared id nothing ties a record to this run rather than an earlier or a
// different one, and a verdict over them would describe a group that may never
// have run together. `burnin run --rank` requires --collective-id for this.
func collectiveIDOf(records []rankRecord) (string, error) {
	ids := map[string][]int{}
	for _, r := range records {
		ids[r.CollectiveID] = append(ids[r.CollectiveID], r.Rank)
	}
	if len(ids) > 1 {
		var parts []string
		for id, ranks := range ids {
			sort.Ints(ranks)
			if id == "" {
				id = "(none)"
			}
			parts = append(parts, fmt.Sprintf("ranks %v carry collective id %s", ranks, id))
		}
		sort.Strings(parts)
		return "", fmt.Errorf("the records come from different collectives (%s) — a verdict over them "+
			"would describe a group that never ran together", strings.Join(parts, "; "))
	}
	if missing, ok := ids[""]; ok {
		sort.Ints(missing)
		return "", fmt.Errorf("rank(s) %v carry no collective id; start every rank with the same "+
			"--collective-id so a record from another run cannot be folded into this verdict", missing)
	}
	for id := range ids {
		return id, nil
	}
	return "", fmt.Errorf("no rank records")
}

// requiredPlan rebuilds just enough plan for the merged verdict and codeFor to
// read which tests decide the run, and how much evidence it needs.
//
// A test is required if ANY rank recorded it as required. Ranks running one
// profile agree; a disagreement means they ran different profiles, and treating
// the test as required is the conservative half — it lets a failure reach the
// exit code rather than being silently discarded as optional.
//
// Records that carry no Required map at all were written before the field
// existed. Every test in them is treated as required, which is how the merged
// phase always read them; reading them as all-optional would make every such
// collective "nothing judged" under the evidence rule.
//
// MinimumEvidence is the highest any rank recorded, for the same conservative
// reason.
func requiredPlan(records []rankRecord) localrun.Plan {
	required := map[string]bool{}
	legacy := true
	var p localrun.Plan
	for _, rec := range records {
		if rec.Required != nil {
			legacy = false
		}
		for name, req := range rec.Required {
			if req {
				required[name] = true
			}
		}
		if rec.MinimumEvidence > p.MinimumEvidence {
			p.MinimumEvidence = rec.MinimumEvidence
		}
	}
	for _, r := range records[0].Results {
		p.Tests = append(p.Tests, localrun.PlannedTest{Name: r.Name, Required: legacy || required[r.Name]})
	}
	return p
}

// expectedRanks decides how many ranks the collective HAD, which is the number
// the turnout is judged against.
//
// --nranks wins when given, because the records are exactly what a missing rank
// cannot contribute to: if rank 7's machine never ran, nothing in the directory
// knows rank 7 was expected. The records' own claim is the fallback and is
// checked for agreement — two ranks that disagree about the size of their own
// collective did not run the same collective, and merging them would produce a
// verdict about a group that never existed.
func expectedRanks(want int, records []rankRecord) (int, error) {
	if want > 0 {
		return want, nil
	}
	claimed := map[int][]int{}
	for _, r := range records {
		claimed[r.NRanks] = append(claimed[r.NRanks], r.Rank)
	}
	if len(claimed) != 1 {
		var parts []string
		for n, ranks := range claimed {
			sort.Ints(ranks)
			parts = append(parts, fmt.Sprintf("%v say %d", ranks, n))
		}
		sort.Strings(parts)
		return 0, fmt.Errorf(
			"the records disagree about how many ranks the collective had (%s) — they did not run the "+
				"same collective, and one verdict over them would describe a group that never existed",
			strings.Join(parts, "; "))
	}
	for n := range claimed {
		if n < 2 {
			return 0, fmt.Errorf("the records claim %d rank(s); a collective needs at least 2", n)
		}
		return n, nil
	}
	return 0, fmt.Errorf("no rank count could be established; pass --nranks")
}

// loadRankRecords reads every rank-NN.json under the given directories.
//
// A DUPLICATE RANK IS REFUSED rather than resolved. Two files claiming rank 3
// are two different machines that both believed they were rank 3, or one
// machine's record copied twice — and either way the collective did not run the
// way the merge is about to describe it.
func loadRankRecords(dirs []string) ([]rankRecord, error) {
	byRank := map[int]string{}
	var out []rankRecord

	for _, dir := range dirs {
		for _, pattern := range []string{
			filepath.Join(dir, "ranks", "rank-*.json"),
			filepath.Join(dir, "rank-*.json"),
		} {
			paths, err := filepath.Glob(pattern)
			if err != nil {
				return nil, err
			}
			for _, p := range paths {
				raw, err := os.ReadFile(p)
				if err != nil {
					return nil, fmt.Errorf("reading %s: %w", p, err)
				}
				var rec rankRecord
				if err := json.Unmarshal(raw, &rec); err != nil {
					return nil, fmt.Errorf("parsing %s: %w", p, err)
				}
				if prev, dup := byRank[rec.Rank]; dup {
					return nil, fmt.Errorf(
						"rank %d appears twice: %s and %s. Two machines that both believed they were "+
							"rank %d did not run the collective this merge would describe",
						rec.Rank, prev, p, rec.Rank)
				}
				byRank[rec.Rank] = p
				out = append(out, rec)
			}
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Rank < out[j].Rank })
	return out, nil
}

// mergeRanks folds N records into the one report a collective is judged on.
func mergeRanks(records []rankRecord, nranks int) (localrun.Report, map[string]string, error) {
	// THE REFUSAL. Checked before anything is folded, because a fold over a
	// partial turnout produces a plausible-looking verdict and the whole point
	// is that there is not one.
	present := map[int]bool{}
	for _, r := range records {
		if r.Rank < 0 || r.Rank >= nranks {
			return localrun.Report{}, nil, fmt.Errorf(
				"a record claims rank %d, which is not a rank of %d", r.Rank, nranks)
		}
		present[r.Rank] = true
	}
	var missing []int
	for i := 0; i < nranks; i++ {
		if !present[i] {
			missing = append(missing, i)
		}
	}
	if len(missing) > 0 {
		return localrun.Report{}, nil, fmt.Errorf(
			"only %d of %d ranks reported — %s never did. A collective is only MEASURED if every rank "+
				"took part, so there is no verdict here: a fold over the ranks that happened to report "+
				"would certify machines nobody looked at. Collect the missing record(s), or re-run",
			len(records), nranks, describeMissing(missing))
	}

	nodes := make([]string, 0, len(records))
	fingerprint := map[string]string{}
	for _, r := range records {
		nodes = append(nodes, r.Node)
		// Keyed by node, so the union describes every machine that took part —
		// exactly what the operator delivers for a Group run.
		for node, desc := range r.Fingerprint {
			fingerprint[node] = desc
		}
	}

	// Tests are folded BY NAME, in rank 0's order. A rank that ran a different
	// profile contributes nothing to a test the others ran, which the turnout
	// check below catches per test rather than assuming.
	rep := localrun.Report{
		Node:       strings.Join(nodes, ","),
		StartedAt:  records[0].StartedAt,
		FinishedAt: records[0].FinishedAt,
	}
	for _, seed := range records[0].Results {
		merged, err := mergeOneTest(seed, records, nodes)
		if err != nil {
			return localrun.Report{}, nil, err
		}
		rep.Results = append(rep.Results, merged)
		switch merged.Phase {
		case api.RunPassed:
			rep.Summary.Passed++
		case api.RunFailed:
			rep.Summary.Failed++
		case api.RunSkipped:
			rep.Summary.Skipped++
		default:
			rep.Summary.Errored++
		}
	}
	rep.Phase = mergedPhase(rep.Results, requiredPlan(records), nodes)
	return rep, fingerprint, nil
}

// mergeOneTest folds one test across every rank.
func mergeOneTest(seed localrun.TestResult, records []rankRecord, nodes []string) (localrun.TestResult, error) {
	ranks := make([]group.Rank, 0, len(records))
	for _, rec := range records {
		r := group.Rank{Rank: rec.Rank, Node: rec.Node}
		// A rank that has no result for this test contributes a NIL result, not
		// an absent entry — which is the difference pkg/group.Verdict turns into
		// a refusal rather than a pass.
		if res, ok := resultNamed(rec.Results, seed.Name); ok {
			r.Result = toRunnerResult(res)
		}
		ranks = append(ranks, r)
	}

	c := group.Combine(ranks)

	out := seed
	out.Nodes = append([]string(nil), nodes...)
	out.Metrics = c.Metrics
	out.Unmeasurable = sortedKeys(c.Unmeasurable)
	out.Phase = phaseOf(c.Verdict)
	out.Message = mergeMessage(ranks, c)
	// EVERYTHING BELOW IS RANK 0'S OWN, and rank 0 is not the collective.
	//
	// `out` starts as rank 0's result because that is where the name, kind and
	// scope come from — but every field that describes a MEASUREMENT or a
	// JUDGEMENT has to be replaced or dropped, or the merged result quietly
	// reports one rank's evidence under all N nodes' names.
	//
	// Violations and NotEvaluated are one rank's evaluation of its OWN metrics.
	// They do not describe the collective, so they are dropped and the gates are
	// re-run below over the MERGED metrics.
	out.Violations = nil
	out.NotEvaluated = nil
	out.Applied = nil
	applyThresholds(&out, thresholdsFor(seed.Name, records))

	// ONE attempt, describing the collective — not rank 0's list.
	//
	// Left as it was, a merged result could say Failed because rank 1 failed
	// while its only attempt showed rank 0's exit 0. A reader checking the exit
	// code against the phase would find them contradicting each other, and the
	// exit code is the more concrete of the two, so it is the one they would
	// believe.
	//
	// The per-rank detail is not lost: it is in each rank's own record, which is
	// where a reader who wants it should look.
	started, finished := out.StartedAt, out.FinishedAt
	out.Attempts = []localrun.Attempt{{
		Attempt:    1,
		Trigger:    api.AttemptInitial,
		Phase:      out.Phase,
		ExitCode:   c.ExitCode,
		StartedAt:  started,
		FinishedAt: finished,
		Metrics:    c.Metrics,
		Message:    out.Message,
	}}
	return out, nil
}

// thresholdsFor is the union of the gates any rank recorded for a test.
//
// Ranks running one profile agree, so this is normally rank 0's list. If they
// differ, every distinct gate applies: the stricter reading is the one that
// cannot certify hardware a profile meant to reject.
func thresholdsFor(name string, records []rankRecord) []api.Threshold {
	var out []api.Threshold
	for _, rec := range records {
		for _, th := range rec.Thresholds[name] {
			if !slices.Contains(out, th) {
				out = append(out, th)
			}
		}
	}
	return out
}

// applyThresholds gates a merged result with pkg/verdict, the same evaluation
// the operator and a single-node run use. Only a collective that otherwise
// passed is gated: a failed, errored or skipped one already has its verdict,
// and an empty harvest under thresholds is Error, as in localrun.
func applyThresholds(out *localrun.TestResult, thresholds []api.Threshold) {
	if len(thresholds) == 0 || out.Phase != api.RunPassed {
		return
	}
	if len(out.Metrics) == 0 && len(out.Unmeasurable) == 0 {
		out.Phase = api.RunError
		out.Message = fmt.Sprintf("%s; the ranks reported nothing, with %d threshold(s) to evaluate — "+
			"the collective was not measured and is UNJUDGED", out.Message, len(thresholds))
		return
	}
	unmeasurable := map[string]bool{}
	for _, k := range out.Unmeasurable {
		unmeasurable[k] = true
	}
	o := verdict.Evaluate(out.Metrics, unmeasurable, thresholds)
	for _, n := range o.NotEvaluated {
		out.NotEvaluated = append(out.NotEvaluated, api.NotEvaluated{Metric: n.Metric, Reason: n.Reason})
	}
	if why := o.NotEvaluatedMessage(); why != "" {
		out.Message += " [" + why + "]"
	}
	out.Applied = localrun.AppliedFor(o)
	if o.Passed {
		return
	}
	out.Phase = api.RunFailed
	out.Violations = localrun.ViolationsFor(o)
	out.Message = o.Message + " [" + out.Message + "]"
	if more := o.ViolationSummary(); more != "" {
		out.Message += " [" + more + "]"
	}
}

func resultNamed(in []localrun.TestResult, name string) (localrun.TestResult, bool) {
	for _, r := range in {
		if r.Name == name {
			return r, true
		}
	}
	return localrun.TestResult{}, false
}

// toRunnerResult reconstructs what the fold needs from a stored result.
func toRunnerResult(r localrun.TestResult) *runner.Result {
	out := &runner.Result{
		Metrics:      r.Metrics,
		Unmeasurable: map[string]bool{},
		Verdict:      verdictOf(r.Phase),
		Message:      r.Message,
		ExitCode:     -1,
	}
	for _, k := range r.Unmeasurable {
		out.Unmeasurable[k] = true
	}
	if n := len(r.Attempts); n > 0 {
		out.ExitCode = r.Attempts[n-1].ExitCode
	}
	return out
}

func verdictOf(p api.RunPhase) runner.Verdict {
	switch p {
	case api.RunPassed:
		return runner.VerdictPass
	case api.RunFailed:
		return runner.VerdictFail
	case api.RunSkipped:
		return runner.VerdictSkip
	default:
		return runner.VerdictError
	}
}

func phaseOf(v runner.Verdict) api.RunPhase {
	switch v {
	case runner.VerdictPass:
		return api.RunPassed
	case runner.VerdictFail:
		return api.RunFailed
	case runner.VerdictSkip:
		return api.RunSkipped
	default:
		return api.RunError
	}
}

// mergeMessage states the verdict's SUBJECT before its evidence.
//
// The lead clause is not decoration: a reader who sees a failure next to eleven
// node names will pick one of them, and on a collective that is nearly always
// the wrong one — every rank except the faulty one reports a timeout waiting
// for it.
func mergeMessage(ranks []group.Rank, c group.Combined) string {
	parts := []string{fmt.Sprintf(
		"group of %d (this verdict is about the COLLECTIVE, not about any one rank)", len(ranks))}

	// Ranks that DISSENT from the verdict are named in full; those that agree
	// are counted. Those are the ones worth walking to a rack for.
	var dissent []string
	agreed := 0
	for _, m := range ranks {
		if m.Result == nil {
			dissent = append(dissent, fmt.Sprintf("rank %d (%s) did not report", m.Rank, m.Node))
			continue
		}
		if m.Result.Verdict == c.Verdict {
			agreed++
			continue
		}
		dissent = append(dissent, fmt.Sprintf("rank %d (%s) %s (exit %d)",
			m.Rank, m.Node, strings.ToLower(string(m.Result.Verdict)), m.Result.ExitCode))
	}
	if agreed > 0 {
		parts = append(parts, fmt.Sprintf("%d rank(s) %s", agreed, strings.ToLower(string(c.Verdict))))
	}
	parts = append(parts, dissent...)

	if note := disagreementSummary(c); note != "" {
		parts = append(parts, note)
	}
	return strings.Join(parts, "; ")
}

// disagreementSummary names the keys the ranks answered differently.
//
// Recorded rather than resolved. A stored result saying "ranks disagreed about
// gpuTempC" is one an engineer can act on, where a silent 70 next to eight node
// names is one they cannot — and it changes no verdict, which is the point.
func disagreementSummary(c group.Combined) string {
	var keys []string
	for k, vals := range c.Readings {
		for _, rv := range vals {
			if rv.Value != c.Metrics[k] {
				keys = append(keys, k)
				break
			}
		}
	}
	if len(keys) == 0 {
		return ""
	}
	sort.Strings(keys)
	return "ranks disagreed about " + strings.Join(keys, ", ")
}

func sortedKeys(m map[string]bool) []string {
	if len(m) == 0 {
		return nil
	}
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// mergedPhase is the run's own phase, by the rule the operator's finalize
// uses: a REQUIRED failure decides, then a required error, and otherwise the
// run is Passed only if verdict.NodesWithoutEvidence finds every node with at
// least p.MinimumEvidence required passes. Short of that it is Skipped — this
// CLI's "nothing judged", exit 2 — where the operator says Error/NoEvidence.
//
// An optional test is recorded and decides nothing, in either direction.
func mergedPhase(results []localrun.TestResult, p localrun.Plan, nodes []string) api.RunPhase {
	required := map[string]bool{}
	for _, t := range p.Tests {
		required[t.Name] = t.Required
	}
	phase := api.RunPassed
	ev := make([]verdict.Evidence, 0, len(results))
	for _, r := range results {
		if required[r.Name] {
			switch r.Phase {
			case api.RunFailed:
				return api.RunFailed
			case api.RunError:
				phase = api.RunError
			}
		}
		ev = append(ev, verdict.Evidence{
			Required: required[r.Name],
			Passed:   r.Phase == api.RunPassed,
			Nodes:    r.Nodes,
		})
	}
	if phase == api.RunPassed && len(verdict.NodesWithoutEvidence(nodes, ev, int(p.MinimumEvidence))) > 0 {
		return api.RunSkipped
	}
	return phase
}
