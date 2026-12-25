package controller

import (
	"context"
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	burninv1alpha1 "github.com/baldwinSPC/glimmer-burnin/api/v1alpha1"
	"github.com/baldwinSPC/glimmer-burnin/pkg/identity"
	"github.com/baldwinSPC/glimmer-burnin/pkg/runner"
	"github.com/baldwinSPC/glimmer-burnin/pkg/verdict"
)

// Node cycling (#764): the node-cycle kind power-cycles a node through its
// BMC, reboots it in-band, or flaps one of its links. Cold boots and retrains
// are where a marginal DIMM, riser or accelerator fails to enumerate, and no
// soak finds those. It lives here, behind one hook in the sweep and one in
// start, so the ordinary path reads exactly as it did.
//
// THREE HARD BOUNDS, each enforced where the action is taken and not only at
// plan time:
//
//  1. OPT-IN. The operator must have been started with the method in
//     --allow-node-cycling. A profile alone can never reboot a fleet.
//     Checked at run start (the run is refused while it holds nothing) and
//     again before every action pod, so a manager restarted without the flag
//     stops a loop in flight.
//  2. CORDONED. Every action is taken only on a node whose spec.unschedulable
//     is true at that moment, read uncached. The run cordons a node before it
//     uses it; if anything uncordoned it since, the cycle is refused.
//  3. BOUNDED. spec.cycle.cycles is at most MaxCycles, enforced by the CRD and
//     again by pkg/plan.RefuseMisplacedCycle for every path that skips an
//     apiserver. Repeats and segments are refused for the same reason.
//
// PowerCycle and Reboot are a LOOP THE OPERATOR DRIVES, because the machine is
// gone for part of every cycle and nothing on it can drive its own reboot.
// One attempt is the whole loop, persisted on TestResult.Cycle:
//
//	Baseline       the profile's fingerprint-probe test, run once on the node
//	Action         one action pod: an off-node Redfish reset (egress pinned to
//	               the BMC, as for redfish-oob) or a privileged on-node reboot.
//	               The node's boot ID is persisted BEFORE the pod exists.
//	AwaitingReady  until the node reports a NEW boot ID and Ready. Not within
//	               readyTimeoutSeconds: Fail if it did reboot (the hardware did
//	               not come back), Error if the boot ID never changed (the
//	               action was not carried out; nothing about the part is known).
//	Probe          the probe again. Anything in the baseline that is now
//	               missing — a device, a slot, a drive, a CPU, a DIMM, memory —
//	               or worse — a narrower PCIe link, new AER errors, a port
//	               down or slower, a manifest component off the manifest —
//	               is a failed cycle (missingInventory). Then the next cycle,
//	               or the verdict.
//
// LinkFlap does not reboot anything, so its loop runs inside one runner pod on
// the host network, through the ordinary per-node path, with the gate above in
// front of it. The runner refuses the interface carrying the default route or
// any address in the Node's status, which the operator hands it.

const (
	defaultReadyTimeoutSeconds = 1800
	// memoryLossFraction is how far memoryTotalGB may fall across a cycle
	// before it is a lost DIMM rather than boot-to-boot kernel reservation
	// noise (megabytes on a host of hundreds of gigabytes). One DIMM of
	// sixty-four is 1.6%.
	memoryLossFraction = 0.01
	// maxCycleFindings bounds TestResult.Cycle.Findings.
	maxCycleFindings = 8
)

func labelCycleStep() string { return identity.Key("cycle-step") }

// CycleMethodFlagValues maps --allow-node-cycling's values to methods.
var CycleMethodFlagValues = map[string]burninv1alpha1.CycleMethod{
	"power-cycle": burninv1alpha1.CycleMethodPowerCycle,
	"reboot":      burninv1alpha1.CycleMethodReboot,
	"link-flap":   burninv1alpha1.CycleMethodLinkFlap,
}

// ParseAllowedCycleMethods reads --allow-node-cycling: a comma-separated list
// of power-cycle, reboot and link-flap. Empty allows none.
func ParseAllowedCycleMethods(s string) (map[burninv1alpha1.CycleMethod]bool, error) {
	out := map[burninv1alpha1.CycleMethod]bool{}
	for _, f := range strings.Split(s, ",") {
		f = strings.TrimSpace(f)
		if f == "" {
			continue
		}
		m, ok := CycleMethodFlagValues[f]
		if !ok {
			return nil, fmt.Errorf("--allow-node-cycling: %q is not power-cycle, reboot or link-flap", f)
		}
		out[m] = true
	}
	return out, nil
}

func cycleFlagValue(m burninv1alpha1.CycleMethod) string {
	for k, v := range CycleMethodFlagValues {
		if v == m {
			return k
		}
	}
	return string(m)
}

func isNodeCycle(spec *burninv1alpha1.BurnInTestSpec) bool {
	return spec.Kind == burninv1alpha1.KindNodeCycle && spec.Cycle != nil
}

// ─── Run start and plan time ─────────────────────────────────────────────────

// refuseUnauthorisedCycles refuses a run whose profile cycles nodes by a
// method this operator was not started to allow. It runs in start, beside the
// BMC credential check, while the run still holds nothing.
func (r *BurnInRunReconciler) refuseUnauthorisedCycles(tests []plannedTest) error {
	var bad []string
	for _, t := range tests {
		if c := t.Spec.Cycle; c != nil && !r.AllowedCycleMethods[c.Method] {
			bad = append(bad, fmt.Sprintf("test %q cycles nodes by %s, and this operator was not started with --allow-node-cycling=%s",
				t.Name, c.Method, cycleFlagValue(c.Method)))
		}
	}
	if len(bad) == 0 {
		return nil
	}
	return fmt.Errorf("%s; node cycling is disruptive and is enabled by whoever runs the operator, never by a profile alone", strings.Join(bad, "; "))
}

// refuseUnresolvableCycleProbe holds spec.cycle.probeTest to exactly one
// planned Node-scope fingerprint-probe execution.
func refuseUnresolvableCycleProbe(tests []plannedTest) error {
	var bad []string
	for _, t := range tests {
		c := t.Spec.Cycle
		if c == nil || c.ProbeTest == "" {
			continue
		}
		var found []plannedTest
		for _, o := range tests {
			if o.Name == c.ProbeTest {
				found = append(found, o)
			}
		}
		switch {
		case len(found) != 1:
			bad = append(bad, fmt.Sprintf("test %q: spec.cycle.probeTest %q matches %d planned executions, want exactly one", t.Name, c.ProbeTest, len(found)))
		case found[0].Spec.Kind != burninv1alpha1.KindFingerprintProbe:
			bad = append(bad, fmt.Sprintf("test %q: spec.cycle.probeTest %q is kind %s, not %s", t.Name, c.ProbeTest, found[0].Spec.Kind, burninv1alpha1.KindFingerprintProbe))
		case found[0].Spec.Scope != "" && found[0].Spec.Scope != burninv1alpha1.ScopeNode:
			bad = append(bad, fmt.Sprintf("test %q: spec.cycle.probeTest %q is not Node scope", t.Name, c.ProbeTest))
		}
	}
	if len(bad) == 0 {
		return nil
	}
	return fmt.Errorf("%d node-cycle test(s) cannot be run as written, so the run is refused before any node is touched: %s",
		len(bad), strings.Join(bad, "; "))
}

func probeTestFor(p *plan, t plannedTest) (plannedTest, bool) {
	for _, o := range p.Tests {
		if o.Name == t.Spec.Cycle.ProbeTest {
			return o, true
		}
	}
	return plannedTest{}, false
}

// ─── The gate ────────────────────────────────────────────────────────────────

// cycleRefusal checks bounds 1 and 2 immediately before an action pod is
// created, and returns the node as read for that check.
func (r *BurnInRunReconciler) cycleRefusal(ctx context.Context, method burninv1alpha1.CycleMethod, nodeName string) (*corev1.Node, string, error) {
	if !r.AllowedCycleMethods[method] {
		return nil, fmt.Sprintf("this operator is not running with --allow-node-cycling=%s, so no %s was taken on %s — no verdict",
			cycleFlagValue(method), method, nodeName), nil
	}
	var node corev1.Node
	if err := r.uncached().Get(ctx, types.NamespacedName{Name: nodeName}, &node); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, fmt.Sprintf("node %s does not exist; nothing was cycled — no verdict", nodeName), nil
		}
		return nil, "", err
	}
	if !node.Spec.Unschedulable {
		return nil, fmt.Sprintf("node %s is not cordoned, and a %s is only ever taken on a cordoned node; nothing was cycled — no verdict", nodeName, method), nil
	}
	return &node, "", nil
}

// ─── The sweep ───────────────────────────────────────────────────────────────

// advanceCycle is the sweep's hook for a node-cycle test on one node.
func (r *BurnInRunReconciler) advanceCycle(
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
	if t.Spec.Cycle.Method == burninv1alpha1.CycleMethodLinkFlap {
		return r.advanceLinkFlap(ctx, run, p, index, t, node, launch, busy, w)
	}
	return r.advanceCycleLoop(ctx, run, p, index, t, node, launch, busy, w)
}

// advanceLinkFlap gates, then runs the flap loop as one ordinary execution.
func (r *BurnInRunReconciler) advanceLinkFlap(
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
	res := resultFor(run, t.Name, node)
	if res != nil && res.Phase.IsTerminal() {
		return advanceDone, advanceEffect{}, nil
	}
	attempt, _ := nextAttempt(res)
	var existing corev1.Pod
	err := r.Get(ctx, types.NamespacedName{Namespace: run.Namespace, Name: podName(run, index, node, attempt)}, &existing)
	switch {
	case apierrors.IsNotFound(err):
		if !launch || (!w.admits(busy, []string{node})) {
			return advancePending, advanceEffect{}, nil
		}
		// Hold the node first, so the gate below sees the cordon this run
		// put on; advance re-asserts it, idempotently.
		cordoned, err := r.cordonNode(ctx, run, node, &t.Spec)
		if err != nil {
			return advancePending, advanceEffect{dirty: cordoned}, err
		}
		n, refusal, err := r.cycleRefusal(ctx, burninv1alpha1.CycleMethodLinkFlap, node)
		if err != nil {
			return advancePending, advanceEffect{dirty: cordoned}, err
		}
		if refusal != "" {
			r.completeAttempt(ctx, run, p, t, []string{node}, attempt, "", nil,
				runner.Result{Verdict: runner.VerdictError, ExitCode: 3, Message: refusal})
			return advanceHarvested, advanceEffect{dirty: true}, nil
		}
		state, effect, err := r.advance(ctx, run, p, index, linkFlapExecution(t, nodeAddresses(n)), node, launch, busy, w)
		effect.dirty = effect.dirty || cordoned
		return state, effect, err
	case err != nil:
		return advancePending, advanceEffect{}, err
	}
	// In flight or finished: the pod already carries what it was given.
	return r.advance(ctx, run, p, index, linkFlapExecution(t, nil), node, launch, busy, w)
}

// linkFlapExecution is the planned test as its one pod needs it: on the host
// network, uid 0 with CAP_NET_ADMIN and nothing more, and the cycle contract
// in its environment.
func linkFlapExecution(t plannedTest, protected []string) plannedTest {
	c := t.Spec.Cycle
	spec := t.Spec.DeepCopy()
	spec.HostNetwork = true
	if spec.Runner == nil {
		spec.Runner = &burninv1alpha1.RunnerSpec{}
	}
	root := int64(0)
	spec.Runner.RunAsUser = &root
	spec.Runner.Privileged = false
	spec.Runner.Capabilities = []burninv1alpha1.Capability{"NET_ADMIN"}
	spec.Runner.Env = append(spec.Runner.Env,
		corev1.EnvVar{Name: "BURNIN_CYCLE_ACTION", Value: "link-flap"},
		corev1.EnvVar{Name: "BURNIN_CYCLE_COUNT", Value: strconv.Itoa(int(c.Cycles))},
		corev1.EnvVar{Name: "BURNIN_CYCLE_INTERFACE", Value: c.Interface},
		corev1.EnvVar{Name: "BURNIN_CYCLE_PROTECTED_IPS", Value: strings.Join(protected, ",")},
		corev1.EnvVar{Name: "BURNIN_CYCLE_HOLD_DOWN_SECONDS", Value: strconv.Itoa(int(int32Or(c.HoldDownSeconds, 5)))},
		corev1.EnvVar{Name: "BURNIN_CYCLE_LINK_TIMEOUT_SECONDS", Value: strconv.Itoa(int(int32Or(c.LinkTimeoutSeconds, 60)))},
	)
	// The pod's window has to hold every flap at its worst.
	worst := c.Cycles * (int32Or(c.HoldDownSeconds, 5) + int32Or(c.LinkTimeoutSeconds, 60))
	if spec.DurationSeconds < worst {
		spec.DurationSeconds = worst
	}
	out := t
	out.Spec = *spec
	return out
}

// nodeAddresses is every address Kubernetes knows the node by. The runner
// refuses to flap an interface holding any of them.
func nodeAddresses(n *corev1.Node) []string {
	if n == nil {
		return nil
	}
	var out []string
	for _, a := range n.Status.Addresses {
		if a.Type == corev1.NodeInternalIP || a.Type == corev1.NodeExternalIP {
			out = append(out, a.Address)
		}
	}
	return out
}

func int32Or(v *int32, def int32) int32 {
	if v == nil || *v <= 0 {
		return def
	}
	return *v
}

// cycleProgressFor is this attempt's progress, fresh when there is none or it
// belongs to an earlier attempt (a retry starts the loop from its baseline).
func cycleProgressFor(res *burninv1alpha1.TestResult, attempt int32) *burninv1alpha1.CycleProgress {
	if res != nil && res.Cycle != nil && res.Cycle.Attempt == attempt {
		return res.Cycle.DeepCopy()
	}
	return &burninv1alpha1.CycleProgress{Attempt: attempt, Stage: burninv1alpha1.CycleStageBaseline}
}

func cycleRole(prog *burninv1alpha1.CycleProgress) string {
	switch prog.Stage {
	case burninv1alpha1.CycleStageBaseline:
		return "base"
	case burninv1alpha1.CycleStageProbe:
		return fmt.Sprintf("c%d-probe", prog.Cycle)
	default:
		return fmt.Sprintf("c%d-act", prog.Cycle)
	}
}

// advanceCycleLoop moves a PowerCycle or Reboot loop on one node by one step.
func (r *BurnInRunReconciler) advanceCycleLoop(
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
	c := t.Spec.Cycle
	res := resultFor(run, t.Name, node)
	if res != nil && res.Phase.IsTerminal() {
		return advanceDone, none, nil
	}
	attempt, _ := nextAttempt(res)
	prog := cycleProgressFor(res, attempt)
	now := r.now()

	// store persists progress onto the (open) result; the caller's status
	// write makes it durable.
	store := func(msg string) {
		res := ensureResult(run, t, nodes)
		res.Cycle = prog
		res.Message = msg
		if m := cycleMetrics(prog); len(m) > 0 {
			res.Metrics = m
		}
	}
	settle := func(v runner.Verdict, msg string, pod *corev1.Pod, kill bool) (advanceState, advanceEffect, error) {
		exit := map[runner.Verdict]int{runner.VerdictPass: 0, runner.VerdictFail: 1}[v]
		if v == runner.VerdictError {
			exit = 3
		}
		r.completeAttempt(ctx, run, p, t, nodes, attempt, podNameOf(pod), pod,
			runner.Result{Verdict: v, ExitCode: exit, Message: msg, Metrics: cycleMetrics(prog)})
		if res := resultFor(run, t.Name, node); res != nil {
			res.Cycle = prog
		}
		effect := advanceEffect{dirty: true}
		if kill && pod != nil {
			effect.kill = []*corev1.Pod{pod}
		}
		return advanceHarvested, effect, nil
	}

	role := cycleRole(prog)
	name := podNameForRole(run, index, node, attempt, role)
	var pod *corev1.Pod
	var got corev1.Pod
	switch err := r.Get(ctx, types.NamespacedName{Namespace: run.Namespace, Name: name}, &got); {
	case err == nil:
		pod = &got
	case !apierrors.IsNotFound(err):
		return advancePending, none, err
	}
	if pod != nil || res != nil {
		// The loop HOLDS the node from its first pod to its verdict, through
		// every gap between pods — including the minutes the node spends
		// rebooting with no pod of ours on it, and while an off-node reset pod
		// is the only one alive.
		busy[node] = true
	}

	switch prog.Stage {
	case burninv1alpha1.CycleStageBaseline, burninv1alpha1.CycleStageProbe:
		probe, ok := probeTestFor(p, t)
		if !ok {
			return settle(runner.VerdictError, fmt.Sprintf("spec.cycle.probeTest %q is not in the pinned plan — no verdict", c.ProbeTest), nil, false)
		}
		if pod == nil {
			if !launch {
				return advancePending, none, nil
			}
			cordoned := false
			if prog.Stage == burninv1alpha1.CycleStageBaseline {
				// The first pod of the loop: the interlock and the cordon,
				// exactly as advance takes them for any other test.
				if !w.admits(busy, []string{node}) {
					return advancePending, none, nil
				}
				var err error
				if cordoned, err = r.cordonNode(ctx, run, node, &t.Spec); err != nil {
					return advancePending, none, err
				}
			}
			newPod, err := podForTest(run, index, attempt, t.Name, &probe.Spec, nil, node, r.vendorFor(ctx, node), run.Spec.Target, nil)
			if err != nil {
				return settle(runner.VerdictError, fmt.Sprintf("the fingerprint probe pod could not be built: %v", err), nil, false)
			}
			if err := r.createCyclePod(ctx, run, newPod, name, role); err != nil {
				return advancePending, advanceEffect{dirty: cordoned}, err
			}
			busy[node] = true
			return advanceRunning, advanceEffect{dirty: cordoned}, nil
		}
		if _, terminated, _, _ := podOutcome(pod); !terminated {
			if effect, settled := r.cancelUnstarted(run, t, nodes, pod); settled {
				return advancePending, effect, nil // a cancel before the baseline probe started (#1281)
			}
			if r.podOverdue(pod, &probe.Spec) {
				return settle(runner.VerdictError, fmt.Sprintf("the fingerprint probe (%s) never completed within its window (last phase %q)%s — no verdict",
					role, pod.Status.Phase, pendingDetail(pod)), pod, true)
			}
			if podStarted(pod) {
				_, opened := r.beginAttempt(run, t, nodes, attempt, pod)
				return advanceRunning, advanceEffect{dirty: opened}, nil
			}
			return advanceRunning, none, nil
		}
		parsed, logErr := r.harvestPod(ctx, probe, pod)
		inv := inventoryOf(parsed.Metrics)
		if parsed.Verdict != runner.VerdictPass || logErr != nil || len(inv) == 0 {
			why := parsed.Message
			if logErr != nil {
				why = logErr.Error()
			}
			return settle(runner.VerdictError, fmt.Sprintf("the fingerprint probe (%s) gave no inventory to compare (%s, %s) — no verdict",
				role, parsed.Verdict, strings.TrimSpace(why)), pod, false)
		}
		r.beginAttempt(run, t, nodes, attempt, pod)
		if prog.Stage == burninv1alpha1.CycleStageBaseline {
			prog.Baseline = inv
			prog.Stage, prog.Cycle = burninv1alpha1.CycleStageAction, 1
			store(fmt.Sprintf("baseline inventory captured; cycle 1/%d next", c.Cycles))
			return advanceHarvested, advanceEffect{dirty: true}, nil
		}
		prog.CyclesCompleted++
		if lost := missingInventory(prog.Baseline, inv); len(lost) > 0 {
			prog.CycleFailures++
			prog.Findings = append(prog.Findings, fmt.Sprintf("cycle %d: %s", prog.Cycle, strings.Join(lost, "; ")))
			if len(prog.Findings) > maxCycleFindings {
				prog.Findings = prog.Findings[len(prog.Findings)-maxCycleFindings:]
			}
		}
		if prog.CyclesCompleted >= c.Cycles {
			if prog.CycleFailures > 0 {
				return settle(runner.VerdictFail, fmt.Sprintf("inventory was missing or regressed after %d of %d %s cycles: %s",
					prog.CycleFailures, prog.CyclesCompleted, c.Method, strings.Join(prog.Findings, " | ")), pod, false)
			}
			return settle(runner.VerdictPass, fmt.Sprintf("%d %s cycles; the node came back with its full baseline inventory, links and conformance every time (slowest return %ds)",
				prog.CyclesCompleted, c.Method, prog.ReadyMaxSeconds), pod, false)
		}
		prog.Cycle++
		prog.Stage, prog.BootID, prog.ActionAt = burninv1alpha1.CycleStageAction, "", nil
		store(fmt.Sprintf("cycle %d/%d complete (%d with inventory missing or regressed)", prog.CyclesCompleted, c.Cycles, prog.CycleFailures))
		return advanceHarvested, advanceEffect{dirty: true}, nil

	case burninv1alpha1.CycleStageAction:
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
				// The boot this cycle must leave is DURABLE before the action
				// pod exists; a crash between the two must not let the next
				// pass read the post-reboot boot ID as the pre-reboot one.
				if n.Status.NodeInfo.BootID == "" {
					return settle(runner.VerdictError, fmt.Sprintf("node %s reports no boot ID, so a reboot could not be confirmed; nothing was cycled — no verdict", node), nil, false)
				}
				prog.BootID = n.Status.NodeInfo.BootID
				store(fmt.Sprintf("cycle %d/%d: %s about to be taken", prog.Cycle, c.Cycles, c.Method))
				return advanceRunning, advanceEffect{dirty: true, rendezvous: true}, nil
			}
			newPod, refusal, err := r.cycleActionPod(ctx, run, p, index, attempt, t, node, name, role)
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
			// The BMC accepted the reset.
		case terminated && (c.Method == burninv1alpha1.CycleMethodPowerCycle || (runnerChoseExitCode(exitCode) && exitCode != 0)):
			parsed, _ := r.harvestPod(ctx, t, pod)
			return settle(runner.VerdictError, fmt.Sprintf("cycle %d: the %s was not taken (exit %d: %s) — no verdict",
				prog.Cycle, c.Method, exitCode, strings.TrimSpace(parsed.Message)), pod, false)
		case terminated:
			// A reboot pod ended by its node's reboot, not by its runner.
		case c.Method == burninv1alpha1.CycleMethodReboot && podStarted(pod):
			// The reboot was asked for; from here the node, not the pod, says
			// whether it happened.
		case r.podOverdue(pod, &t.Spec):
			return settle(runner.VerdictError, fmt.Sprintf("cycle %d: the %s pod never completed within its window (last phase %q)%s — no verdict",
				prog.Cycle, c.Method, pod.Status.Phase, pendingDetail(pod)), pod, true)
		default:
			return advanceRunning, advanceEffect{rendezvous: true}, nil
		}
		at := metav1.NewTime(now)
		prog.Stage, prog.ActionAt = burninv1alpha1.CycleStageAwaitingReady, &at
		store(fmt.Sprintf("cycle %d/%d: %s taken; waiting for %s to come back", prog.Cycle, c.Cycles, c.Method, node))
		return advanceRunning, advanceEffect{dirty: true, rendezvous: true}, nil

	case burninv1alpha1.CycleStageAwaitingReady:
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
			secs := int32(math.Ceil(since.Seconds()))
			prog.ReadyMaxSeconds = max(prog.ReadyMaxSeconds, secs)
			prog.Stage = burninv1alpha1.CycleStageProbe
			store(fmt.Sprintf("cycle %d/%d: %s back in %ds; re-probing", prog.Cycle, c.Cycles, node, secs))
			return advanceHarvested, advanceEffect{dirty: true}, nil
		}
		// A reboot pod whose RUNNER refused (no systemd, say) has said so;
		// do not wait out the timeout for a reboot that is not coming.
		actName := podNameForRole(run, index, node, attempt, fmt.Sprintf("c%d-act", prog.Cycle))
		var act corev1.Pod
		if !rebooted && r.Get(ctx, types.NamespacedName{Namespace: run.Namespace, Name: actName}, &act) == nil {
			if exitCode, terminated, _, _ := podOutcome(&act); terminated && runnerChoseExitCode(exitCode) && exitCode != 0 {
				parsed, _ := r.harvestPod(ctx, t, &act)
				return settle(runner.VerdictError, fmt.Sprintf("cycle %d: the %s was refused (exit %d: %s) — no verdict",
					prog.Cycle, c.Method, exitCode, strings.TrimSpace(parsed.Message)), &act, false)
			}
		}
		timeout := time.Duration(int32Or(c.ReadyTimeoutSeconds, defaultReadyTimeoutSeconds)) * time.Second
		if since > timeout {
			if !rebooted {
				return settle(runner.VerdictError, fmt.Sprintf("cycle %d: node %s's boot ID did not change within %s of the %s, so it was never carried out — no verdict about the hardware",
					prog.Cycle, node, timeout, c.Method), nil, false)
			}
			return settle(runner.VerdictFail, fmt.Sprintf("cycle %d: node %s rebooted but did not report Ready within %s of the %s",
				prog.Cycle, node, timeout, c.Method), nil, false)
		}
		return advanceRunning, advanceEffect{rendezvous: true}, nil
	}
	return settle(runner.VerdictError, fmt.Sprintf("unknown cycle stage %q — no verdict", prog.Stage), nil, false)
}

// cycleActionPod builds the pod that takes one cycle's action.
func (r *BurnInRunReconciler) cycleActionPod(
	ctx context.Context,
	run *burninv1alpha1.BurnInRun,
	p *plan,
	index int,
	attempt int32,
	t plannedTest,
	node, name, role string,
) (*corev1.Pod, string, error) {
	c := t.Spec.Cycle
	spec := t.Spec.DeepCopy()
	if spec.Runner == nil {
		spec.Runner = &burninv1alpha1.RunnerSpec{}
	}
	var env []corev1.EnvVar
	switch c.Method {
	case burninv1alpha1.CycleMethodPowerCycle:
		resetType := c.ResetType
		if resetType == "" {
			resetType = "PowerCycle"
		}
		env = []corev1.EnvVar{{Name: "BURNIN_CYCLE_ACTION", Value: "power-cycle"}, {Name: "BURNIN_CYCLE_RESET_TYPE", Value: resetType}}
	case burninv1alpha1.CycleMethodReboot:
		// Privileged in the host PID namespace: it signals the host's PID 1.
		root := int64(0)
		spec.Runner.Privileged = true
		spec.Runner.RunAsUser = &root
		env = []corev1.EnvVar{{Name: "BURNIN_CYCLE_ACTION", Value: "reboot"}}
	}
	spec.Runner.Env = append(spec.Runner.Env, env...)
	pod, err := podForTest(run, index, attempt, t.Name, spec, t.Axes, node, r.vendorFor(ctx, node), run.Spec.Target, nil)
	if err != nil {
		return nil, fmt.Sprintf("the %s pod could not be built: %v — no verdict", c.Method, err), nil
	}
	withNodeAgent(pod, p.NodeAgent, t.Name, attempt, run.Status.StartedAt)
	// Named before prepareOutOfBand, which names the egress policy after it.
	pod.Name = name
	pod.Labels[labelCycleStep()] = role
	switch c.Method {
	case burninv1alpha1.CycleMethodReboot:
		pod.Spec.HostPID = true
	case burninv1alpha1.CycleMethodPowerCycle:
		// Off the node it resets, egress pinned to its BMC (oob.go).
		refusal, err := r.prepareOutOfBand(ctx, run, p, t, pod)
		if err != nil || refusal != "" {
			return nil, refusal, err
		}
	}
	return pod, "", nil
}

// createCyclePod names, labels, owns and creates one pod of the loop.
func (r *BurnInRunReconciler) createCyclePod(ctx context.Context, run *burninv1alpha1.BurnInRun, pod *corev1.Pod, name, role string) error {
	pod.Name = name
	pod.Labels[labelCycleStep()] = role
	if err := controllerutil.SetControllerReference(run, pod, r.Scheme); err != nil {
		return err
	}
	if err := r.Create(ctx, pod); err != nil && !apierrors.IsAlreadyExists(err) {
		return err
	}
	return nil
}

// cycleMetrics are the loop's metrics, written by the operator because the
// operator ran the loop.
func cycleMetrics(prog *burninv1alpha1.CycleProgress) map[string]string {
	if prog == nil || prog.Cycle == 0 {
		return nil
	}
	m := map[string]string{
		"cyclesCompleted": strconv.Itoa(int(prog.CyclesCompleted)),
		"cycleFailures":   strconv.Itoa(int(prog.CycleFailures)),
	}
	if prog.CyclesCompleted > 0 {
		m["cycleReadyMaxS"] = strconv.Itoa(int(prog.ReadyMaxSeconds))
	}
	return m
}

// ─── Inventory ───────────────────────────────────────────────────────────────

// The fingerprint-probe readings a cycle can lose (#764) or regress (#955).
// The post-cycle probe is compared with the baseline, and anything that came
// back WORSE is a failed cycle:
//
//   - inventoryCounts may not fall: an accelerator, CPU, drive or DIMM that
//     did not enumerate;
//   - inventoryLists may not lose a member: a slot that is now empty;
//   - inventoryMemory may not fall by more than memoryLossFraction;
//   - inventoryFaults may not rise: a PCIe link that retrained narrower than
//     the device or its bridge advertises, a device with new fatal or
//     non-fatal AER errors, a fabric (InfiniBand) or Ethernet port that did not
//     come back up, a manifest component that is now off the manifest;
//   - inventoryRates may not fall: a port that came up at a lower rate or
//     narrower width;
//   - a manifest component that conformed (<metric>Conformant=1) must still.
//
// A reading may APPEAR, grow or improve without failing anything: "worse
// after a cycle" is the claim, and a better one is a different question
// (NodeFingerprint drift answers it). A reading present in the baseline and
// absent or n/a after is a regression too: fail closed. One the baseline
// could not read (n/a) has nothing to lose.
//
// PCIe link SPEED is deliberately not compared: an idle GPU lowers its link
// generation to save power (NVIDIA's nvidia-smi query reference: the current
// generation and width "may be reduced when the GPU is not in use",
// https://nvidia.custhelp.com/app/answers/detail/a_id/3751/~/useful-nvidia-smi-queries;
// Dell, https://www.dell.com/support/kbdoc/en-uk/000235789/nvidia-smi-output),
// so the speed at the moment of a probe is not a property of the boot. Width
// is compared, as fingerprint-probe's pcieLinksDegraded already gates it
// (current_link_width against max_link_width,
// drivers/pci/pci-sysfs.c, https://github.com/torvalds/linux/blob/master/drivers/pci/pci-sysfs.c). The
// same NVIDIA sentence covers width too; both probes run on an idle node, and
// whether an idle datacenter GPU ever narrows its link is a hardware
// calibration point, not a published figure.
var (
	inventoryCounts = []string{"acceleratorCount", "cpuCount", "nvmeCount", "dimmCount"}
	inventoryLists  = []string{"pciAddresses", "nvmePciAddresses"}
	inventoryMemory = "memoryTotalGB"
	inventoryFaults = []string{
		"pcieLinksDegraded", "pcieUpstreamLinksDegraded",
		"pcieDevicesAerFatal", "pcieDevicesAerNonfatal",
		"fabricLinkPortsNotActive", "ethPortsDown",
		"manifestNonConformant",
	}
	inventoryRates = []string{"fabricLinkRateMinGbps", "fabricLinkWidthMin", "ethPortSpeedMinGbps"}
	// inventoryDetail is evidence kept beside a regression, so a finding names
	// the link or component rather than only a count.
	inventoryDetail = map[string]string{
		"pcieLinksDegraded":         "pcieLinkDetail",
		"pcieUpstreamLinksDegraded": "pcieLinkDetail",
		"pcieDevicesAerFatal":       "pcieAerDetail",
		"pcieDevicesAerNonfatal":    "pcieAerDetail",
		"manifestNonConformant":     verdict.ManifestDetail,
	}
)

// maxFindingDetail bounds the evidence quoted in one finding.
const maxFindingDetail = 160

func inventoryOf(metrics map[string]string) map[string]string {
	out := map[string]string{}
	keys := append(append(append(append([]string{}, inventoryCounts...), inventoryLists...), inventoryFaults...), inventoryRates...)
	keys = append(keys, inventoryMemory)
	for _, d := range inventoryDetail {
		keys = append(keys, d)
	}
	for _, k := range keys {
		if v, ok := metrics[k]; ok {
			out[k] = v
		}
	}
	for k, v := range metrics {
		if isComponentConformance(k) {
			out[k] = v
		}
	}
	return out
}

// conformantSuffix is how pkg/verdict names a manifest component's figure.
// manifestNonConformant ends the same way and is a count, not a component.
var conformantSuffix = verdict.ConformanceMetric("")

func isComponentConformance(k string) bool {
	return strings.HasSuffix(k, conformantSuffix) && k != verdict.ManifestNonConformant
}

// missingInventory says what came back worse after a cycle than in the
// baseline. The name is historical: it covers regressions as well as losses.
func missingInventory(base, after map[string]string) []string {
	var lost []string
	// compare reads one numeric reading in both maps. worse says whether the
	// after value is a regression from the before value.
	compare := func(k string, worse func(b, a float64) bool, arrow string) {
		b, ok := base[k]
		if !ok {
			return
		}
		bn, berr := strconv.ParseFloat(b, 64)
		if berr != nil {
			return // n/a in the baseline: nothing to lose
		}
		a, present := after[k]
		an, aerr := strconv.ParseFloat(a, 64)
		switch {
		case !present || aerr != nil:
			lost = append(lost, fmt.Sprintf("%s was %s and is now %q", k, b, a))
		case worse(bn, an):
			f := fmt.Sprintf("%s %s %s %s", k, b, arrow, a)
			if d := strings.TrimSpace(after[inventoryDetail[k]]); inventoryDetail[k] != "" && d != "" {
				if len(d) > maxFindingDetail {
					d = d[:maxFindingDetail] + "…"
				}
				f += " (" + d + ")"
			}
			lost = append(lost, f)
		}
	}
	fell := func(b, a float64) bool { return a < b }
	rose := func(b, a float64) bool { return a > b }

	for _, k := range inventoryCounts {
		compare(k, fell, "->")
	}
	for _, k := range inventoryLists {
		b, ok := base[k]
		if !ok || b == "" {
			continue
		}
		have := map[string]bool{}
		for _, s := range strings.Split(after[k], ",") {
			have[strings.TrimSpace(s)] = true
		}
		var gone []string
		for _, s := range strings.Split(b, ",") {
			if s = strings.TrimSpace(s); s != "" && !have[s] {
				gone = append(gone, s)
			}
		}
		if len(gone) > 0 {
			sort.Strings(gone)
			lost = append(lost, fmt.Sprintf("%s lost %s", k, strings.Join(gone, ",")))
		}
	}
	compare(inventoryMemory, func(b, a float64) bool { return a < b*(1-memoryLossFraction) }, "->")
	for _, k := range inventoryFaults {
		compare(k, rose, "->")
	}
	for _, k := range inventoryRates {
		compare(k, fell, "->")
	}
	var conformant []string
	for k := range base {
		if isComponentConformance(k) {
			conformant = append(conformant, k)
		}
	}
	sort.Strings(conformant)
	for _, k := range conformant {
		if base[k] == "1" && after[k] != "1" {
			lost = append(lost, fmt.Sprintf("%s was 1 and is now %q", k, after[k]))
		}
	}
	return lost
}
