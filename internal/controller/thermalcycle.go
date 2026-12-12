package controller

import (
	"context"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	burninv1alpha1 "github.com/baldwinSPC/glimmer-burnin/api/v1alpha1"
	burninplan "github.com/baldwinSPC/glimmer-burnin/pkg/plan"
	"github.com/baldwinSPC/glimmer-burnin/pkg/runner"
)

// Thermal cycling (#943): a steady-state soak holds a part at one temperature,
// and the faults it cannot find are the ones thermal expansion finds — solder
// joints, connectors, cold-plate contact — which open and close as the part
// heats and cools. spec.soak.thermalCycle makes every soak segment one LOAD
// phase and follows it with a COOL-DOWN and a HEALTH CHECK, so a run of N
// segments is N thermal cycles:
//
//	Baseline       the health test once, before any load: the device count and
//	               lifetime ECC counters every later check is compared with
//	Load           one ordinary soak segment, through advance — the fold, the
//	               interruption rules and the end-of-soak gate are the soak's
//	Action /       with powerCycleTest, the node-cycle test's PowerCycle or
//	AwaitingReady  Reboot, taken under cycle.go's gates (--allow-node-cycling,
//	               cordoned, boot ID persisted first), then a new boot ID + Ready
//	Idle           the rest of idleSeconds since the load ended, node held
//	Health         the health test again; then the next Load, or the verdict
//
// FAIL CLOSED, at every check: a device count below the baseline, a baseline
// device or ECC reading that is no longer reported, lifetime ECC growth past
// maxEccGrowth, a health test that fails, and a health test that SKIPS after
// it measured at baseline (its devices are gone) each fail the soak at once.
// A machinery failure of a health or power-cycle pod is an Error and takes the
// soak's retry budget, exactly as an errored segment does.
//
// The loop's progress is TestResult.ThermalCycle, so a manager restart — or the
// node's own reboot under powerCycleTest — resumes it where it stood. The last
// window's pass is DEFERRED by completeAttempt until its cool-down and health
// check are done; concludeThermalCycle then renders it through segmentVerdict.

const (
	// maxThermalRecords bounds ThermalCycleProgress.Cycles (the CRD's MaxItems).
	maxThermalRecords = 64
	// thermalSettleWake is how soon a stage that has just moved on is looked
	// at again, so a cool-down that has elapsed does not wait for the backstop.
	thermalSettleWake = time.Second
)

// The health test's readings the loop compares against its baseline.
var (
	thermalDeviceKeys = []string{"deviceCount", "devicesVisible", "acceleratorCount"}
	thermalEccKeys    = []string{"eccUncorrectedLifetime", "remappedRows"}
	// Peak under load (the soak window) and idle (the health test), first
	// reported wins: the edge sensor, then the junction sensor.
	thermalTempKeys = []string{"gpuTempC", "tempJunctionMaxC"}
)

func isThermalCycle(spec *burninv1alpha1.BurnInTestSpec) bool {
	return spec.Soak != nil && spec.Soak.ThermalCycle != nil
}

func thermalProgressFor(res *burninv1alpha1.TestResult) *burninv1alpha1.ThermalCycleProgress {
	if res != nil && res.ThermalCycle != nil {
		return res.ThermalCycle.DeepCopy()
	}
	return &burninv1alpha1.ThermalCycleProgress{Stage: burninv1alpha1.ThermalStageBaseline}
}

func plannedByName(p *plan, name string) (plannedTest, bool) {
	for _, o := range p.Tests {
		if o.Name == name {
			return o, true
		}
	}
	return plannedTest{}, false
}

// advanceThermalCycle is the sweep's hook for a thermal cycling soak on one
// node. It moves the loop by one stage, or hands a Load stage to advance.
func (r *BurnInRunReconciler) advanceThermalCycle(
	ctx context.Context,
	run *burninv1alpha1.BurnInRun,
	p *plan,
	index int,
	t plannedTest,
	node string,
	launch bool,
	busy map[string]bool,
	w *wave,
) (advanceState, advanceEffect, error) {
	var none advanceEffect
	nodes := []string{node}
	tc := t.Spec.Soak.ThermalCycle
	cycles := burninplan.ThermalCycles(t.Spec)
	res := resultFor(run, t.Name, node)
	if res != nil && res.Phase.IsTerminal() {
		return advanceDone, none, nil
	}
	prog := thermalProgressFor(res)
	now := r.now()
	if res != nil {
		// The loop HOLDS the node from its first pod to its verdict, through
		// every cool-down and every reboot with no pod of ours on it.
		busy[node] = true
	}

	store := func(msg string) {
		res := ensureResult(run, t, nodes)
		res.ThermalCycle = prog
		if msg != "" {
			res.Message = msg
		}
	}
	// settle ends the soak through completeAttempt, the one place a verdict is
	// decided, with the aggregate and the loop's own metrics as its evidence.
	settle := func(v runner.Verdict, msg string, pod *corev1.Pod, kill bool) (advanceState, advanceEffect, error) {
		exit := 1
		var metrics map[string]string
		if v == runner.VerdictError {
			// An Error measured nothing: no metrics, so nothing of the health
			// pod is folded into the soak's interrupted faults.
			exit = 3
		} else {
			metrics = withThermalMetrics(resultFor(run, t.Name, node), prog)
		}
		attempt, _ := nextAttempt(resultFor(run, t.Name, node))
		store("")
		r.completeAttempt(ctx, run, p, t, nodes, attempt, podNameOf(pod), pod,
			runner.Result{Verdict: v, ExitCode: exit, Message: msg, Metrics: metrics})
		effect := advanceEffect{dirty: true}
		if kill && pod != nil {
			effect.kill = []*corev1.Pod{pod}
		}
		return advanceHarvested, effect, nil
	}

	switch prog.Stage {
	case burninv1alpha1.ThermalStageLoad:
		before := int32(0)
		if res != nil {
			before = res.SegmentsCompleted
		}
		state, effect, err := r.advance(ctx, run, p, index, t, node, launch, busy, w)
		if err != nil {
			return state, effect, err
		}
		after := resultFor(run, t.Name, node)
		if after == nil {
			return state, effect, nil
		}
		after.ThermalCycle = prog
		if after.Phase.IsTerminal() || after.SegmentsCompleted <= before {
			// Still loading, retrying the same window, or settled by the
			// soak's own rules (a window that failed, AbortEarly, an Error
			// past the retry budget).
			return state, effect, nil
		}
		// The window is done: record its peak and start the cool-down.
		rec := burninv1alpha1.ThermalCycleRecord{Cycle: prog.Cycle}
		if n := len(after.Attempts); n > 0 {
			rec.PeakC = firstReading(after.Attempts[n-1].Metrics, thermalTempKeys)
		}
		prog.Cycles = append(prog.Cycles, rec)
		if len(prog.Cycles) > maxThermalRecords {
			prog.Cycles = prog.Cycles[len(prog.Cycles)-maxThermalRecords:]
		}
		at := metav1.NewTime(now)
		prog.IdleSince = &at
		prog.Stage = burninv1alpha1.ThermalStageIdle
		msg := fmt.Sprintf("cycle %d/%d: load window done; cooling down for %ds", prog.Cycle, cycles, tc.IdleSeconds)
		if tc.PowerCycleTest != "" {
			prog.Stage, prog.BootID, prog.ActionAt = burninv1alpha1.ThermalStageAction, "", nil
			msg = fmt.Sprintf("cycle %d/%d: load window done; power cycling for the cool-down", prog.Cycle, cycles)
		}
		store(msg)
		effect.dirty = true
		effect.wake = minWake(effect.wake, thermalSettleWake)
		return advanceHarvested, effect, nil

	case burninv1alpha1.ThermalStageIdle:
		if prog.IdleSince != nil {
			if left := prog.IdleSince.Add(time.Duration(tc.IdleSeconds) * time.Second).Sub(now); left > 0 {
				return advancePending, advanceEffect{wake: left}, nil
			}
		}
		prog.Stage = burninv1alpha1.ThermalStageHealth
		store(fmt.Sprintf("cycle %d/%d: cooled down; post-cycle health check next", prog.Cycle, cycles))
		return advancePending, advanceEffect{dirty: true, wake: thermalSettleWake}, nil

	case burninv1alpha1.ThermalStageAction, burninv1alpha1.ThermalStageAwaitingReady:
		return r.thermalPowerCycle(ctx, run, p, index, t, node, launch, prog, store, settle)

	case burninv1alpha1.ThermalStageBaseline, burninv1alpha1.ThermalStageHealth:
		return r.thermalHealth(ctx, run, p, index, t, node, launch, busy, w, prog, cycles, store, settle)
	}
	return settle(runner.VerdictError, fmt.Sprintf("unknown thermal cycle stage %q — no verdict", prog.Stage), nil, false)
}

type (
	thermalStore  func(msg string)
	thermalSettle func(v runner.Verdict, msg string, pod *corev1.Pod, kill bool) (advanceState, advanceEffect, error)
)

// thermalHealth runs the health test for the baseline or a cycle's check.
func (r *BurnInRunReconciler) thermalHealth(
	ctx context.Context,
	run *burninv1alpha1.BurnInRun,
	p *plan,
	index int,
	t plannedTest,
	node string,
	launch bool,
	busy map[string]bool,
	w *wave,
	prog *burninv1alpha1.ThermalCycleProgress,
	cycles int32,
	store thermalStore,
	settle thermalSettle,
) (advanceState, advanceEffect, error) {
	var none advanceEffect
	tc := t.Spec.Soak.ThermalCycle
	baseline := prog.Stage == burninv1alpha1.ThermalStageBaseline
	health, ok := plannedByName(p, tc.HealthTest)
	if !ok {
		return settle(runner.VerdictError, fmt.Sprintf("spec.soak.thermalCycle.healthTest %q is not in the pinned plan — no verdict", tc.HealthTest), nil, false)
	}
	attempt, _ := nextAttempt(resultFor(run, t.Name, node))
	role := fmt.Sprintf("tc%d-health", prog.Cycle)
	name := podNameForRole(run, index, node, attempt, role)
	var got corev1.Pod
	var pod *corev1.Pod
	switch err := r.Get(ctx, types.NamespacedName{Namespace: run.Namespace, Name: name}, &got); {
	case err == nil:
		pod = &got
		busy[node] = true
	case !apierrors.IsNotFound(err):
		return advancePending, none, err
	}

	if pod == nil {
		if !launch {
			return advancePending, none, nil
		}
		cordoned := false
		if baseline {
			// The loop's first pod: the interlock and the cordon, exactly as
			// advance takes them for any other test.
			if !w.admits(busy, []string{node}) {
				return advancePending, none, nil
			}
			var err error
			if cordoned, err = r.cordonNode(ctx, run, node, &t.Spec); err != nil {
				return advancePending, none, err
			}
			// spec.resumeFrom (resume.go) opens the result when a unit's first
			// pod is admitted. For this loop that pod is the baseline, so
			// advance's own call would only ever find the result open and
			// import nothing. The earlier run's completed windows carry over;
			// the baseline is always this run's own, because it is what every
			// later check in THIS run is compared with.
			r.resumeSoak(ctx, run, t, []string{node})
			first := int32(1)
			if rs := resultFor(run, t.Name, node); rs != nil && rs.SegmentsCompleted > 0 {
				first = rs.SegmentsCompleted + 1
				if carried := rs.ThermalCycle; carried != nil {
					prog.Cycles = append([]burninv1alpha1.ThermalCycleRecord(nil), carried.Cycles...)
					prog.CyclesCompleted, prog.SwingMinC = carried.CyclesCompleted, carried.SwingMinC
				}
			}
			store(fmt.Sprintf("baseline health check (%s) before cycle %d/%d", tc.HealthTest, min(first, cycles), cycles))
		}
		newPod, err := podForTest(run, index, attempt, t.Name, &health.Spec, health.Axes, node, r.vendorFor(ctx, node), run.Spec.Target, nil)
		if err != nil {
			return settle(runner.VerdictError, fmt.Sprintf("the health test pod could not be built: %v — no verdict", err), nil, false)
		}
		if err := r.createCyclePod(ctx, run, newPod, name, role); err != nil {
			return advancePending, advanceEffect{dirty: true}, err
		}
		busy[node] = true
		return advanceRunning, advanceEffect{dirty: cordoned || baseline}, nil
	}

	if _, terminated, _, _ := podOutcome(pod); !terminated {
		if r.podOverdue(pod, &health.Spec) {
			return settle(runner.VerdictError, fmt.Sprintf("the health check (%s) never completed within its window (last phase %q)%s — no verdict",
				role, pod.Status.Phase, pendingDetail(pod)), pod, true)
		}
		return advanceRunning, none, nil
	}
	parsed, logErr := r.harvestPod(ctx, health, pod)
	if logErr != nil {
		return settle(runner.VerdictError, fmt.Sprintf("the health check (%s) could not be read: %v — no verdict", role, logErr), pod, false)
	}
	phase, why, _ := attemptOutcome(health, parsed)
	label := "the baseline health check"
	if !baseline {
		label = fmt.Sprintf("cycle %d/%d: the post-cycle health check", prog.Cycle, cycles)
	}
	switch phase {
	case burninv1alpha1.RunPassed:
	case burninv1alpha1.RunFailed:
		return settle(runner.VerdictFail, fmt.Sprintf("%s (%s) failed: %s", label, tc.HealthTest, strings.TrimSpace(why)), pod, false)
	case burninv1alpha1.RunSkipped:
		if baseline {
			return settle(runner.VerdictError, fmt.Sprintf("%s (%s) does not apply to this node (%s), so there is nothing to compare a cycle with — no verdict",
				label, tc.HealthTest, strings.TrimSpace(why)), pod, false)
		}
		// It measured this node at baseline; skipping now means what it
		// measured is gone.
		return settle(runner.VerdictFail, fmt.Sprintf("%s (%s) now skips — what it measured at baseline is gone: %s",
			label, tc.HealthTest, strings.TrimSpace(why)), pod, false)
	default:
		return settle(runner.VerdictError, fmt.Sprintf("%s (%s) errored: %s — no verdict", label, tc.HealthTest, strings.TrimSpace(why)), pod, false)
	}

	readings := healthReadings(parsed.Metrics)
	if baseline {
		prog.Baseline = readings
		// Windows a resumed soak already completed (spec.resumeFrom) are not
		// loaded again: the loop picks up at the first window still owed.
		done := int32(0)
		if rs := resultFor(run, t.Name, node); rs != nil {
			done = rs.SegmentsCompleted
		}
		if done >= cycles {
			// Every window was loaded before the earlier run stopped; this
			// baseline is the check its last cool-down never got.
			prog.Cycle = cycles
			return r.concludeThermalCycle(ctx, run, p, t, []string{node}, prog)
		}
		prog.Stage, prog.Cycle = burninv1alpha1.ThermalStageLoad, done+1
		store(fmt.Sprintf("baseline health captured; cycle %d/%d load window next", prog.Cycle, cycles))
		return advanceHarvested, advanceEffect{dirty: true, wake: thermalSettleWake}, nil
	}

	lost, growth := compareHealth(prog.Baseline, readings)
	if n := len(prog.Cycles); n > 0 && prog.Cycles[n-1].Cycle == prog.Cycle {
		rec := &prog.Cycles[n-1]
		rec.IdleC = firstReading(parsed.Metrics, thermalTempKeys)
		rec.SwingC = swing(rec.PeakC, rec.IdleC)
		rec.EccGrowth = growth
		prog.SwingMinC = minReading(prog.SwingMinC, rec.SwingC)
	}
	if len(lost) > 0 {
		return settle(runner.VerdictFail, fmt.Sprintf("%s: %s", label, strings.Join(lost, "; ")), pod, false)
	}
	prog.EccGrowth = growth
	limit := int64(0)
	if tc.MaxEccGrowth != nil {
		limit = int64(*tc.MaxEccGrowth)
	}
	if growth > limit {
		return settle(runner.VerdictFail, fmt.Sprintf("%s: lifetime ECC counters grew by %d over the baseline, past the %d spec.soak.thermalCycle.maxEccGrowth allows",
			label, growth, limit), pod, false)
	}
	prog.CyclesCompleted++
	if prog.Cycle >= cycles {
		return r.concludeThermalCycle(ctx, run, p, t, []string{node}, prog)
	}
	prog.Cycle++
	prog.Stage, prog.IdleSince = burninv1alpha1.ThermalStageLoad, nil
	store(fmt.Sprintf("cycle %d/%d complete; load window %d next", prog.Cycle-1, cycles, prog.Cycle))
	return advanceHarvested, advanceEffect{dirty: true, wake: thermalSettleWake}, nil
}

// thermalPowerCycle takes a cool-down's power cycle and waits for the node to
// come back. The gates and the boot-ID rule are cycle.go's, applied the same
// way: the action is refused unless the method is allowed and the node is
// cordoned at that moment, and the boot it must leave is durable first.
func (r *BurnInRunReconciler) thermalPowerCycle(
	ctx context.Context,
	run *burninv1alpha1.BurnInRun,
	p *plan,
	index int,
	t plannedTest,
	node string,
	launch bool,
	prog *burninv1alpha1.ThermalCycleProgress,
	store thermalStore,
	settle thermalSettle,
) (advanceState, advanceEffect, error) {
	var none advanceEffect
	tc := t.Spec.Soak.ThermalCycle
	pc, ok := plannedByName(p, tc.PowerCycleTest)
	if !ok || pc.Spec.Cycle == nil {
		return settle(runner.VerdictError, fmt.Sprintf("spec.soak.thermalCycle.powerCycleTest %q is not a node-cycle test in the pinned plan — no verdict", tc.PowerCycleTest), nil, false)
	}
	c := pc.Spec.Cycle
	// The action pod is the node-cycle test's, attributed to this soak.
	act := plannedTest{Name: t.Name, Required: t.Required, Spec: pc.Spec}
	attempt, _ := nextAttempt(resultFor(run, t.Name, node))
	role := fmt.Sprintf("tc%d-act", prog.Cycle)
	now := r.now()

	if prog.Stage == burninv1alpha1.ThermalStageAction {
		name := podNameForRole(run, index, node, attempt, role)
		var got corev1.Pod
		var pod *corev1.Pod
		switch err := r.Get(ctx, types.NamespacedName{Namespace: run.Namespace, Name: name}, &got); {
		case err == nil:
			pod = &got
		case !apierrors.IsNotFound(err):
			return advancePending, none, err
		}
		if pod == nil {
			if !launch {
				return advancePending, none, nil
			}
			n, refusal, err := r.cycleRefusal(ctx, c.Method, node)
			if err != nil {
				return advancePending, none, err
			}
			if refusal != "" {
				return settle(runner.VerdictError, refusal, nil, false)
			}
			if prog.BootID == "" {
				if n.Status.NodeInfo.BootID == "" {
					return settle(runner.VerdictError, fmt.Sprintf("node %s reports no boot ID, so a power cycle could not be confirmed; nothing was cycled — no verdict", node), nil, false)
				}
				prog.BootID = n.Status.NodeInfo.BootID
				store(fmt.Sprintf("cycle %d: %s about to be taken for the cool-down", prog.Cycle, c.Method))
				return advanceRunning, advanceEffect{dirty: true, rendezvous: true}, nil
			}
			newPod, refusal, err := r.cycleActionPod(ctx, run, p, index, attempt, act, node, name, role)
			if err != nil {
				return advancePending, none, err
			}
			if refusal != "" {
				return settle(runner.VerdictError, refusal, nil, false)
			}
			if err := r.createCyclePod(ctx, run, newPod, name, role); err != nil {
				return advancePending, none, err
			}
			return advanceRunning, advanceEffect{rendezvous: true}, nil
		}
		exitCode, terminated, _, _ := podOutcome(pod)
		switch {
		case terminated && exitCode == 0 && c.Method == burninv1alpha1.CycleMethodPowerCycle:
		case terminated && (c.Method == burninv1alpha1.CycleMethodPowerCycle || (runnerChoseExitCode(exitCode) && exitCode != 0)):
			parsed, _ := r.harvestPod(ctx, act, pod)
			return settle(runner.VerdictError, fmt.Sprintf("cycle %d: the %s was not taken (exit %d: %s) — no verdict",
				prog.Cycle, c.Method, exitCode, strings.TrimSpace(parsed.Message)), pod, false)
		case terminated:
		case c.Method == burninv1alpha1.CycleMethodReboot && podStarted(pod):
		case r.podOverdue(pod, &pc.Spec):
			return settle(runner.VerdictError, fmt.Sprintf("cycle %d: the %s pod never completed within its window (last phase %q)%s — no verdict",
				prog.Cycle, c.Method, pod.Status.Phase, pendingDetail(pod)), pod, true)
		default:
			return advanceRunning, advanceEffect{rendezvous: true}, nil
		}
		at := metav1.NewTime(now)
		prog.Stage, prog.ActionAt = burninv1alpha1.ThermalStageAwaitingReady, &at
		store(fmt.Sprintf("cycle %d: %s taken; waiting for %s to come back", prog.Cycle, c.Method, node))
		return advanceRunning, advanceEffect{dirty: true, rendezvous: true}, nil
	}

	var n corev1.Node
	if err := r.uncached().Get(ctx, types.NamespacedName{Name: node}, &n); err != nil && !apierrors.IsNotFound(err) {
		return advancePending, none, err
	}
	rebooted := n.Status.NodeInfo.BootID != "" && n.Status.NodeInfo.BootID != prog.BootID
	since := time.Duration(0)
	if prog.ActionAt != nil {
		since = now.Sub(prog.ActionAt.Time)
	}
	if rebooted && nodeReady(&n) {
		prog.Stage = burninv1alpha1.ThermalStageIdle
		store(fmt.Sprintf("cycle %d: %s back in %ds under a new boot; finishing the cool-down", prog.Cycle, node, int(math.Ceil(since.Seconds()))))
		return advanceHarvested, advanceEffect{dirty: true, wake: thermalSettleWake}, nil
	}
	actName := podNameForRole(run, index, node, attempt, role)
	var pod corev1.Pod
	if !rebooted && r.Get(ctx, types.NamespacedName{Namespace: run.Namespace, Name: actName}, &pod) == nil {
		if exitCode, terminated, _, _ := podOutcome(&pod); terminated && runnerChoseExitCode(exitCode) && exitCode != 0 {
			parsed, _ := r.harvestPod(ctx, act, &pod)
			return settle(runner.VerdictError, fmt.Sprintf("cycle %d: the %s was refused (exit %d: %s) — no verdict",
				prog.Cycle, c.Method, exitCode, strings.TrimSpace(parsed.Message)), &pod, false)
		}
	}
	timeout := time.Duration(int32Or(c.ReadyTimeoutSeconds, defaultReadyTimeoutSeconds)) * time.Second
	if since > timeout {
		if !rebooted {
			return settle(runner.VerdictError, fmt.Sprintf("cycle %d: node %s's boot ID did not change within %s of the %s, so it was never carried out — no verdict about the hardware",
				prog.Cycle, node, timeout, c.Method), nil, false)
		}
		return settle(runner.VerdictFail, fmt.Sprintf("cycle %d: node %s was power cycled but did not report Ready within %s",
			prog.Cycle, node, timeout), nil, false)
	}
	return advanceRunning, advanceEffect{rendezvous: true}, nil
}

// concludeThermalCycle renders the verdict completeAttempt deferred: the same
// segmentVerdict over the aggregate, with the loop's metrics added to it so a
// profile can gate on them (thermalSwingMinC >= 20, say).
func (r *BurnInRunReconciler) concludeThermalCycle(
	ctx context.Context,
	run *burninv1alpha1.BurnInRun,
	p *plan,
	t plannedTest,
	nodes []string,
	prog *burninv1alpha1.ThermalCycleProgress,
) (advanceState, advanceEffect, error) {
	res := ensureResult(run, t, nodes)
	res.ThermalCycle = prog
	res.AggregatedMetrics = withThermalMetrics(res, prog)
	summary := fmt.Sprintf("%d thermal cycle(s) of %ds load and %ds cool-down; every post-cycle health check passed",
		prog.CyclesCompleted, segmentSeconds(&t.Spec), t.Spec.Soak.ThermalCycle.IdleSeconds)
	if prog.SwingMinC != "" {
		summary += fmt.Sprintf(" (smallest swing %s C)", prog.SwingMinC)
	}
	done, final, msg, ev := segmentVerdict(t, res, runner.Result{Message: summary})
	if !done {
		// Unreachable: Health follows the last window only once it folded.
		return advancePending, advanceEffect{}, fmt.Errorf("thermal cycle %q on %s concluded with %d of %d segments", t.Name, nodes[0], res.SegmentsCompleted, res.SegmentsRequired)
	}
	if final == burninv1alpha1.RunPassed {
		res.RepeatsCompleted = res.RepeatsRequired
	}
	r.settleResult(ctx, run, p, res, nodes, metav1.NewTime(r.now()), final, msg, res.AggregatedMetrics, ev, nil)
	return advanceHarvested, advanceEffect{dirty: true}, nil
}

// withThermalMetrics is the soak's evidence plus the loop's own metrics.
func withThermalMetrics(res *burninv1alpha1.TestResult, prog *burninv1alpha1.ThermalCycleProgress) map[string]string {
	out := map[string]string{}
	if res != nil {
		for k, v := range res.AggregatedMetrics {
			out[k] = v
		}
	}
	out["thermalCyclesCompleted"] = strconv.Itoa(int(prog.CyclesCompleted))
	out["thermalEccGrowth"] = strconv.FormatInt(prog.EccGrowth, 10)
	if prog.SwingMinC != "" {
		out["thermalSwingMinC"] = prog.SwingMinC
	}
	return out
}

// healthReadings is what of the health test's report the loop compares.
func healthReadings(metrics map[string]string) map[string]string {
	out := map[string]string{}
	for _, k := range append(append([]string{}, thermalDeviceKeys...), thermalEccKeys...) {
		if v, ok := metrics[k]; ok {
			out[k] = v
		}
	}
	return out
}

// compareHealth says what the baseline had that after has lost, and how far
// the lifetime ECC counters grew. A device count may not fall; a reading
// present and numeric at baseline must still be present and numeric (fail
// closed: an ECC counter that can no longer be read is not zero growth). A
// counter that went DOWN was reset, and is read as no growth.
func compareHealth(base, after map[string]string) ([]string, int64) {
	var lost []string
	var growth int64
	for _, k := range append(append([]string{}, thermalDeviceKeys...), thermalEccKeys...) {
		b, ok := base[k]
		if !ok {
			continue
		}
		bn, berr := strconv.ParseInt(strings.TrimSpace(b), 10, 64)
		if berr != nil {
			continue // n/a at baseline: nothing to lose
		}
		a, present := after[k]
		an, aerr := strconv.ParseInt(strings.TrimSpace(a), 10, 64)
		switch {
		case !present || aerr != nil:
			lost = append(lost, fmt.Sprintf("%s was %d at baseline and is now %q", k, bn, a))
		case isDeviceKey(k) && an < bn:
			lost = append(lost, fmt.Sprintf("%s %d -> %d: a device present at baseline is missing", k, bn, an))
		case !isDeviceKey(k) && an > bn:
			growth += an - bn
		}
	}
	return lost, growth
}

func isDeviceKey(k string) bool {
	for _, d := range thermalDeviceKeys {
		if d == k {
			return true
		}
	}
	return false
}

func firstReading(metrics map[string]string, keys []string) string {
	for _, k := range keys {
		if v, ok := metrics[k]; ok {
			if _, err := strconv.ParseFloat(v, 64); err == nil {
				return v
			}
		}
	}
	return ""
}

// swing is peak minus idle, or "" when either is missing: a swing that was not
// measured is not reported as one.
func swing(peak, idle string) string {
	p, perr := strconv.ParseFloat(peak, 64)
	i, ierr := strconv.ParseFloat(idle, 64)
	if peak == "" || idle == "" || perr != nil || ierr != nil {
		return ""
	}
	return strconv.FormatFloat(p-i, 'f', 1, 64)
}

func minReading(cur, next string) string {
	if next == "" {
		return cur
	}
	if cur == "" {
		return next
	}
	c, _ := strconv.ParseFloat(cur, 64)
	n, _ := strconv.ParseFloat(next, 64)
	if n < c {
		return next
	}
	return cur
}
