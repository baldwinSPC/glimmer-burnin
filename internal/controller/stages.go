package controller

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/types"

	burninv1alpha1 "github.com/baldwinSPC/glimmer-burnin/api/v1alpha1"
	burninplan "github.com/baldwinSPC/glimmer-burnin/pkg/plan"
	"github.com/baldwinSPC/glimmer-burnin/pkg/runnerimages"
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
// Everything here is either a plan-time decision (planStages), an admission
// read made at start while the run holds nothing (checkStageFit), or a pure
// read of the plan and status. The sweep calls in at four one-line hooks —
// sweepOn, nodeMajorHolding, reachable and foldStages — the run verdict at one,
// hasRequiredStageError, load shaping at one, stageMembers (one start-jitter
// draw per stage), and the retry budget at one, retryLimitFor. No pod is
// created, no attempt is completed and no TestResult is written from this file:
// completeAttempt remains the one place a test's verdict is decided.
//
// A stage is ONE unit of load on its node. Every member launches through
// advance, the single place load is added: the first member takes the slot and
// the node, and the rest find the node already busy and already loaded, so the
// concurrency cap, the rack gate and budget, the facility ceiling and the
// BurnInPolicy all count the node once, at its declared full-load draw
// (power-watts / nodeWatts), scaled by the run's power share: the sum of the
// members' spec.powerPercent, capped at 100, and 100 when any member sets none
// (powershare.go).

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

// stageMembers is the set of test names in one stage.
func stageMembers(p *plan, stage string) map[string]bool {
	out := map[string]bool{}
	for _, t := range p.Tests {
		if t.Stage == stage {
			out[t.Name] = true
		}
	}
	return out
}

// stageJitterExempt says whether a stage skips the start jitter. It is
// decided for the stage as a whole, never per member, or a member that skipped
// it would start its load up to startJitterSeconds ahead of the rest.
//
// A power-swing test is exempt on its own because a rack-synchronised swing
// shares one wall-clock schedule (powersync.go). In a stage that exemption
// holds only while the run actually pins that schedule; then the whole stage
// is exempt with it. Otherwise the power-swing member jitters with the stage.
func stageJitterExempt(run *burninv1alpha1.BurnInRun, p *plan, stage string) bool {
	if _, synced, err := pinnedPowerSync(run); err != nil || !synced {
		return false
	}
	for _, t := range p.Tests {
		if t.Stage == stage && syncedTest(t) {
			return true
		}
	}
	return false
}

// retryLimitFor is retryOnErrorLimit for one planned test. A stage member is
// never retried: its partners have usually finished by the time its Error is
// seen, so the retry would run it ALONE, and a pass from that window would be
// counted toward a stage about a combined load the node never carried. Its
// Error stands, and the stage folds to Error with it.
func retryLimitFor(run *burninv1alpha1.BurnInRun, t plannedTest) int32 {
	if t.Stage != "" {
		return 0
	}
	return retryOnErrorLimit(run)
}

// checkStageFit refuses a stage whose members cannot all be placed on a target
// at once: for every resource the members request, their summed request must
// fit the node's allocatable. The kubelet gives each pod its own devices, so a
// sum past the board is never double-booked; it is a member that sits Pending
// beside its partners for the whole window, and a "combined" load that was one
// runner. Each member's requests are resolved for the node's own vendor, as
// its pod's will be.
//
// A device (an extended resource) the node does not advertise at all is
// refused, since it is a property of the hardware; cpu and memory are compared
// only where the node advertises them. A target that cannot be read is refused,
// never assumed to fit.
//
// It needs a cluster read, so it runs at start beside the other admission
// checks, before the plan is pinned and while the run holds nothing.
func (r *BurnInRunReconciler) checkStageFit(ctx context.Context, p *plan) error {
	spans := burninplan.StageSpans(p.Tests)
	if len(spans) == 0 {
		return nil
	}
	var bad []string
	for _, name := range p.Targets {
		vendors := r.vendorFor(ctx, name)
		var node *corev1.Node
		for _, st := range spans {
			need := summedRequests(p.Tests[st.First:st.Last+1], vendors)
			if len(need) == 0 {
				continue
			}
			if node == nil {
				node = &corev1.Node{}
				if err := r.Get(ctx, types.NamespacedName{Name: name}, node); err != nil {
					return fmt.Errorf("read target node %s to fit its mixed-load stages: %w", name, err)
				}
			}
			if why := fitsAllocatable(need, node.Status.Allocatable); why != "" {
				bad = append(bad, fmt.Sprintf("stage %q does not fit node %s: %s", st.Name, name, why))
			}
		}
	}
	if len(bad) == 0 {
		return nil
	}
	return fmt.Errorf("InfeasibleStage: %s — its members could not all run at once, so no combined load "+
		"could be applied; no verdict", strings.Join(bad, "; "))
}

// summedRequests is what the members ask of one node together: each runner's
// request, or its limit where it set no request (the apiserver defaults the
// one from the other, and an extended resource must have both equal), summed
// per resource. A member whose runner does not resolve for these vendors adds
// its spec's own resources; its pod fails to build on its own account.
func summedRequests(members []plannedTest, vendors []string) corev1.ResourceList {
	out := corev1.ResourceList{}
	for i := range members {
		m := &members[i]
		res := m.Spec.Resources
		if sel, err := runnerimages.ResolveTest(&m.Spec, vendors); err == nil {
			res = sel.Resources
		}
		res = kindDefaultResources(m.Spec.Kind, res)
		for name, q := range res.Requests {
			addQuantity(out, name, q)
		}
		for name, q := range res.Limits {
			if _, ok := res.Requests[name]; !ok {
				addQuantity(out, name, q)
			}
		}
	}
	for name, q := range out {
		if q.IsZero() {
			delete(out, name)
		}
	}
	return out
}

func addQuantity(list corev1.ResourceList, name corev1.ResourceName, q resource.Quantity) {
	sum := list[name]
	sum.Add(q)
	list[name] = sum
}

// fitsAllocatable names every resource need exceeds, or "".
func fitsAllocatable(need, allocatable corev1.ResourceList) string {
	names := make([]string, 0, len(need))
	for name := range need {
		names = append(names, string(name))
	}
	sort.Strings(names)
	var over []string
	for _, n := range names {
		q := need[corev1.ResourceName(n)]
		have, ok := allocatable[corev1.ResourceName(n)]
		switch {
		case !ok && isDeviceResource(corev1.ResourceName(n)):
			over = append(over, fmt.Sprintf("%s %s requested, the node advertises none", n, q.String()))
		case ok && q.Cmp(have) > 0:
			over = append(over, fmt.Sprintf("%s %s requested together, %s allocatable", n, q.String(), have.String()))
		}
	}
	return strings.Join(over, ", ")
}
