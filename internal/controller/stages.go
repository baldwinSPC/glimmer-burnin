package controller

import (
	"fmt"
	"sort"
	"time"

	burninv1alpha1 "github.com/baldwinSPC/glimmer-burnin/api/v1alpha1"
	burninplan "github.com/baldwinSPC/glimmer-burnin/pkg/plan"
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

	// The stage rules and the combined window are pkg/plan's, the one copy
	// `burnin run` applies too.
	if err := burninplan.PlanStages(p.Tests); err != nil {
		return err
	}
	for _, st := range burninplan.StageSpans(p.Tests) {
		members := p.Tests[st.First : st.Last+1]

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
	for _, st := range burninplan.StageSpans(p.Tests) {
		members := p.Tests[st.First : st.Last+1]
		for _, node := range p.Targets {
			if stageResultFor(run, st.Name, node) != nil {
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
			run.Status.Stages = append(run.Status.Stages, foldStage(st.Name, node, members, results, now))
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

// foldStage is the verdict of one stage on one node: pkg/plan's fold, the one
// copy `burnin run` applies too, over the members' settled results. Pure.
func foldStage(
	name, node string,
	members []plannedTest,
	results []*burninv1alpha1.TestResult,
	now time.Time,
) burninv1alpha1.StageResult {
	folded := make([]burninplan.StageMember, 0, len(results))
	for _, res := range results {
		m := burninplan.StageMember{Name: res.Name, Phase: res.Phase, Message: res.Message}
		if res.FinishedAt != nil {
			m.FinishedAt = res.FinishedAt.Time
		}
		if start, end, ok := finalWindow(res); ok {
			m.FinalStart, m.FinalEnd = start, end
		}
		folded = append(folded, m)
	}
	return burninplan.FoldStage(name, node, burninplan.StageWindow(members), folded, now)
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
