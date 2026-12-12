package controller

import (
	"fmt"
	"sort"
	"strings"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	burninv1alpha1 "github.com/baldwinSPC/glimmer-burnin/api/v1alpha1"
)

// ─── Mixed-load stages and node-major ordering ────────────────────────────────
//
// Two things the sweep in execute could not express:
//
//   - A STAGE: profile entries sharing a `stage` name are launched together on
//     a node and held under load at the same time, so GPU, host memory, storage
//     and fabric are stressed together the way service will stress them, rather
//     than one at a time on an otherwise idle node. Each member is judged on its
//     own thresholds and keeps its own TestResult; status.stages folds them into
//     one verdict per (stage, node).
//
//   - NODE-MAJOR order: each node walks its whole profile before its
//     concurrency slot is offered to the next target, and stays cordoned
//     between its tests. Test-major (the default) finishes each test on every
//     target before the next test starts anywhere.
//
// Everything here is either a plan-time decision (planStages) or a pure read of
// the plan and status. The sweep calls in at four one-line hooks — sweepOn,
// nodeMajorHolding, reachable and foldStages — and the run verdict at one,
// hasRequiredStageError. No pod is created, no attempt is completed and no
// TestResult is written from this file: completeAttempt remains the one place a
// test's verdict is decided.

// inStage stamps a profile entry's stage onto every cell it expanded to.
func inStage(stage string, cells []plannedTest) []plannedTest {
	for i := range cells {
		cells[i].Stage = stage
	}
	return cells
}

// resolveOrder is the run's order: its own, else the profile's, else TestMajor.
func resolveOrder(profileOrder, runOrder burninv1alpha1.ExecutionOrder) (burninv1alpha1.ExecutionOrder, error) {
	order := runOrder
	if order == "" {
		order = profileOrder
	}
	switch order {
	case "", burninv1alpha1.OrderTestMajor:
		return burninv1alpha1.OrderTestMajor, nil
	case burninv1alpha1.OrderNodeMajor:
		return order, nil
	}
	return "", fmt.Errorf("order %q is neither %s nor %s", order, burninv1alpha1.OrderTestMajor, burninv1alpha1.OrderNodeMajor)
}

// planStages resolves the order, validates every stage, pins each stage's
// combined window onto its members and settles their launch order. It runs on
// the plan buildPlan produced, before the plan is pinned, so a refusal costs the
// fleet nothing: no cordon, no pod.
//
// Every refusal names the test and the reason, for the reason buildPlan's do: a
// stage that silently degraded to sequential execution would still report a
// verdict, and it would be a verdict about a load the node was never under.
func planStages(p *plan, profileOrder, runOrder burninv1alpha1.ExecutionOrder) error {
	order, err := resolveOrder(profileOrder, runOrder)
	if err != nil {
		return err
	}
	if order == burninv1alpha1.OrderNodeMajor {
		// Pinned only when it differs from the default, so a plan for a profile
		// that never asked for an order is byte-identical to one pinned before
		// the field existed.
		p.Order = order
		for _, t := range p.Tests {
			if t.Spec.Scope != "" && t.Spec.Scope != burninv1alpha1.ScopeNode {
				return fmt.Errorf(
					"order NodeMajor walks each node's profile on its own, but test %q is %s scope: it needs nodes "+
						"that are not admitted until the nodes ahead of them finish, so it could never start — "+
						"run this profile TestMajor, or move the %s test to a profile of its own",
					t.Name, t.Spec.Scope, t.Spec.Scope)
			}
		}
	}

	for _, st := range stageSpans(p) {
		members := p.Tests[st.first : st.last+1]
		for j := st.first; j <= st.last; j++ {
			if p.Tests[j].Stage != st.name {
				return fmt.Errorf(
					"the members of stage %q must be adjacent in the profile, but test %q sits between them — "+
						"a stage runs as one step, so a test in the middle of it could not run in order",
					st.name, p.Tests[j].Name)
			}
		}
		if len(members) < 2 {
			return fmt.Errorf(
				"stage %q has one member (%q) — a stage is tests run TOGETHER, and one test alone is not a mixed load; "+
					"add the tests it should run beside, or drop the stage", st.name, members[0].Name)
		}
		for _, t := range members {
			if segmentSeconds(&t.Spec) > 0 {
				return fmt.Errorf(
					"test %q in stage %q is a segmented soak (spec.soak): its segments are separate pods over time, "+
						"so it cannot share one combined window with the rest of the stage", t.Name, st.name)
			}
			if repeatsRequired(&t.Spec) > 1 {
				return fmt.Errorf(
					"test %q in stage %q repeats (repeatCount %d): its repeats run one after another, so only the "+
						"first could share the stage's combined window", t.Name, st.name, repeatsRequired(&t.Spec))
			}
		}

		// THE COMBINED WINDOW. Every member that honours a duration runs for the
		// longest one, so the node is under every load for the whole stage
		// rather than under a shrinking subset of them. A burst-only kind is
		// left alone: it does not read the duration, and giving it one would
		// state a deadline and nothing else.
		window := stageWindow(members)
		for j := range members {
			if !members[j].Spec.Kind.BurstOnly() {
				members[j].Spec.DurationSeconds = window
			}
		}

		// LAUNCH ORDER WITHIN THE STAGE: the members that hold a sustained load
		// are swept LAST. They launch in the same pass, one cordon call each,
		// and the last call is the one the node's heat declaration is left
		// with. A non-sustained member cordoned after a soak would otherwise
		// withdraw the declaration the soak just made.
		sort.SliceStable(members, func(a, b int) bool {
			return !members[a].Spec.Kind.DrivesSustainedLoad() && members[b].Spec.Kind.DrivesSustainedLoad()
		})
	}
	return nil
}

// stageSpan is one stage's extent in plan order.
type stageSpan struct {
	name        string
	first, last int
}

// stageSpans lists the plan's stages in order of first appearance.
func stageSpans(p *plan) []stageSpan {
	var out []stageSpan
	at := map[string]int{}
	for i, t := range p.Tests {
		if t.Stage == "" {
			continue
		}
		k, seen := at[t.Stage]
		if !seen {
			at[t.Stage] = len(out)
			out = append(out, stageSpan{name: t.Stage, first: i, last: i})
			continue
		}
		out[k].last = i
	}
	return out
}

// stageWindow is the longest duration among the members that honour one, or 0
// when every member is burst-only.
func stageWindow(members []plannedTest) int32 {
	var window int32
	for i := range members {
		if members[i].Spec.Kind.BurstOnly() {
			continue
		}
		if d := executionDurationSeconds(&members[i].Spec); d > window {
			window = d
		}
	}
	return window
}

// sweepOn reports whether the sweep should go on to the test after p.Tests[i]
// even though p.Tests[i] still owes work. That is the whole of how a stage runs
// concurrently under test-major order: its members are swept in the same pass,
// so each node admits all of them together. Node-major never stops early,
// because reachable decides per node instead.
func sweepOn(p *plan, i int) bool {
	if p.Order == burninv1alpha1.OrderNodeMajor {
		return true
	}
	return i+1 < len(p.Tests) && p.Tests[i].Stage != "" && p.Tests[i+1].Stage == p.Tests[i].Stage
}

// reachable reports whether p.Tests[i] may advance on node: under node-major,
// only once every EARLIER step has settled on that node. Members of the same
// stage do not wait for each other. Under test-major it is always true — the
// sweep's own break is what orders tests there.
func reachable(run *burninv1alpha1.BurnInRun, p *plan, i int, node string) bool {
	if p.Order != burninv1alpha1.OrderNodeMajor {
		return true
	}
	stage := p.Tests[i].Stage
	for j := 0; j < i; j++ {
		if stage != "" && p.Tests[j].Stage == stage {
			continue
		}
		res := resultFor(run, p.Tests[j].Name, node)
		if res == nil || !res.Phase.IsTerminal() {
			return false
		}
	}
	return true
}

// nodeMajorHolding are the nodes a node-major run has started its profile on
// and not yet finished. They are held — kept in the busy set, so the concurrency
// cap counts them and the cordon is not given back — across the gap between one
// test's last pod and the next test's first. Without this the gap reads as
// released capacity, the next target takes the slot, and the node's profile is
// interleaved with another's: test-major by accident.
func nodeMajorHolding(run *burninv1alpha1.BurnInRun, p *plan) map[string]bool {
	if p.Order != burninv1alpha1.OrderNodeMajor {
		return nil
	}
	held := map[string]bool{}
	for _, node := range p.Targets {
		started, done := false, true
		for _, t := range p.Tests {
			res := resultFor(run, t.Name, node)
			switch {
			case res == nil:
				done = false
			case res.Phase.IsTerminal():
				started = true
			default:
				started, done = true, false
			}
		}
		if started && !done {
			held[node] = true
		}
	}
	return held
}

// sustainedLoadOpenOn reports whether this run has an open result on node for a
// kind that holds a sustained load. cordonNode reads it before withdrawing the
// node's heat declaration: a stage member that does not heat the part may be
// launched, or retried, beside one that does, and withdrawing the declaration
// then would leave a soak in progress with the node's thermal watchdog primed
// to drain it.
//
// Outside a stage it changes nothing: under either order a node carries one
// test at a time, and a test's own open result is of its own kind.
func sustainedLoadOpenOn(run *burninv1alpha1.BurnInRun, node string) bool {
	for i := range run.Status.Results {
		res := &run.Status.Results[i]
		if res.Phase.IsTerminal() || !res.Kind.DrivesSustainedLoad() {
			continue
		}
		for _, n := range res.Nodes {
			if n == node {
				return true
			}
		}
	}
	return false
}

// foldStages records the verdict of every (stage, node) whose members have all
// settled and that has no record yet. It reports whether status changed.
//
// A record, once written, is not revisited: every input to it is a terminal
// result, and a terminal result does not change.
func foldStages(run *burninv1alpha1.BurnInRun, p *plan, now time.Time) bool {
	changed := false
	for _, st := range stageSpans(p) {
		members := p.Tests[st.first : st.last+1]
		for _, node := range p.Targets {
			if stageResultFor(run, st.name, node) != nil {
				continue
			}
			results := make([]*burninv1alpha1.TestResult, 0, len(members))
			for _, t := range members {
				res := resultFor(run, t.Name, node)
				if res == nil || !res.Phase.IsTerminal() {
					results = nil
					break
				}
				results = append(results, res)
			}
			if results == nil {
				continue
			}
			run.Status.Stages = append(run.Status.Stages, foldStage(st.name, node, members, results, now))
			changed = true
		}
	}
	return changed
}

func stageResultFor(run *burninv1alpha1.BurnInRun, name, node string) *burninv1alpha1.StageResult {
	for i := range run.Status.Stages {
		if run.Status.Stages[i].Name == name && run.Status.Stages[i].Node == node {
			return &run.Status.Stages[i]
		}
	}
	return nil
}

// stagePhaseRank is the fold's precedence: Error > Failed > Cancelled >
// Skipped > Passed. It is the Pair and Group precedence with Cancelled placed
// where it belongs — not a verdict, so below a real Fail, but never a Pass.
func stagePhaseRank(p burninv1alpha1.RunPhase) int {
	switch p {
	case burninv1alpha1.RunPassed:
		return 0
	case burninv1alpha1.RunSkipped:
		return 1
	case burninv1alpha1.RunCancelled:
		return 2
	case burninv1alpha1.RunFailed:
		return 3
	}
	return 4
}

// finalWindow is when a result's final attempt ran, or false if either end is
// unknown.
func finalWindow(res *burninv1alpha1.TestResult) (time.Time, time.Time, bool) {
	start, end := res.StartedAt, res.FinishedAt
	if n := len(res.Attempts); n > 0 {
		start, end = res.Attempts[n-1].StartedAt, res.Attempts[n-1].FinishedAt
	}
	if start == nil || end == nil {
		return time.Time{}, time.Time{}, false
	}
	return start.Time, end.Time, true
}

// foldStage is the verdict of one stage on one node. Pure.
func foldStage(
	name, node string,
	members []plannedTest,
	results []*burninv1alpha1.TestResult,
	now time.Time,
) burninv1alpha1.StageResult {
	out := burninv1alpha1.StageResult{
		Name:          name,
		Node:          node,
		Phase:         burninv1alpha1.RunPassed,
		WindowSeconds: stageWindow(members),
	}
	var worst *burninv1alpha1.TestResult
	var finished time.Time
	var loaded []*burninv1alpha1.TestResult
	for _, res := range results {
		out.Tests = append(out.Tests, res.Name)
		if stagePhaseRank(res.Phase) > stagePhaseRank(out.Phase) {
			out.Phase, worst = res.Phase, res
		}
		if res.FinishedAt != nil && res.FinishedAt.After(finished) {
			finished = res.FinishedAt.Time
		}
		if res.Phase != burninv1alpha1.RunSkipped {
			loaded = append(loaded, res)
		}
	}
	if finished.IsZero() {
		finished = now
	}
	fin := metav1.NewTime(finished)
	out.FinishedAt = &fin

	// THE OVERLAP: the interval in which every member that applied load was
	// running its final attempt. This is what the stage actually measured, and
	// it can be shorter than the planned window — a member retried after an
	// Error runs its retry beside whichever siblings are still going, and alone
	// if none are.
	var lo, hi time.Time
	overlapKnown := len(loaded) > 0
	for i, res := range loaded {
		s, e, ok := finalWindow(res)
		if !ok {
			overlapKnown = false
			break
		}
		if i == 0 || s.After(lo) {
			lo = s
		}
		if i == 0 || e.Before(hi) {
			hi = e
		}
	}
	if overlapKnown && hi.After(lo) {
		a, b := metav1.NewTime(lo), metav1.NewTime(hi)
		out.OverlapStartedAt, out.OverlapEndedAt = &a, &b
		out.OverlapSeconds = int64(hi.Sub(lo) / time.Second)
	}

	switch {
	case stagePhaseRank(out.Phase) > stagePhaseRank(burninv1alpha1.RunSkipped):
		out.Message = fmt.Sprintf("member %q is %s: %s", worst.Name, worst.Phase, worst.Message)
	case len(loaded) >= 2 && out.OverlapStartedAt == nil:
		// FAIL CLOSED. Every member passed, but not together: the stage's whole
		// claim — this node holds up under these loads AT ONCE — was never put
		// to the hardware. Passing it would certify a combination nobody ran.
		out.Phase = burninv1alpha1.RunError
		out.Message = fmt.Sprintf(
			"members %s passed but their final attempts never ran at the same time on %s — the stage's "+
				"combined load was not applied; no verdict for the stage", strings.Join(names(loaded), ", "), node)
	case len(loaded) < 2:
		out.Message = fmt.Sprintf("%d of %d members applied load on %s; the rest skipped, so the stage was not a mixed load here",
			len(loaded), len(results), node)
	case worst != nil:
		out.Message = fmt.Sprintf("member %q is %s: %s", worst.Name, worst.Phase, worst.Message)
	}
	return out
}

func names(results []*burninv1alpha1.TestResult) []string {
	out := make([]string, 0, len(results))
	for _, r := range results {
		out = append(out, r.Name)
	}
	return out
}

// hasRequiredStageError reports whether a stage with a required member folded
// to Error. A member's own Error already counts through its result; what this
// adds is the stage that passed member by member but never ran together.
func hasRequiredStageError(run *burninv1alpha1.BurnInRun, p *plan) bool {
	if len(run.Status.Stages) == 0 {
		return false
	}
	req := p.requiredByName()
	for _, st := range run.Status.Stages {
		if st.Phase != burninv1alpha1.RunError {
			continue
		}
		for _, name := range st.Tests {
			if req[name] {
				return true
			}
		}
	}
	return false
}
