package controller

import (
	"context"
	"errors"
	"fmt"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	burninv1alpha1 "github.com/baldwinSPC/glimmer-burnin/api/v1alpha1"
	"github.com/baldwinSPC/glimmer-burnin/pkg/engine"
	"github.com/baldwinSPC/glimmer-burnin/pkg/runner"
)

// podLauncher is pkg/engine's Launcher, and its Ledger, for one Node-scope
// (test, node) execution: an attempt is one pod, named for its attempt number.
// advance builds one per pass and calls Driver.Step on it, so everything it
// holds is this pass's — the operator keeps no state between reconciles, and
// the pod and the result in status are the whole of the attempt's.
//
// Pair, Group and the reboot and thermal cycles drive several pods, or several
// phases, per attempt and close their attempts through completeAttempt, which
// is the same engine.Complete this driver calls.
type podLauncher struct {
	r      *BurnInRunReconciler
	run    *burninv1alpha1.BurnInRun
	p      *plan
	index  int
	t      plannedTest
	node   string
	launch bool
	busy   map[string]bool
	w      *wave

	// effect is what this pass owes the run: a status write, pods to kill or
	// reap once the write is durable.
	effect advanceEffect

	// pod is the attempt's pod as Observe found it.
	pod corev1.Pod
	// ended is set when the launcher closed the attempt itself — a vanished,
	// interrupted, colliding, overdue or stalled pod, a refused launch —
	// and is what Harvest records. Nil for a pod that terminated.
	ended *podEnd
	// For Cleanup, after a terminated pod is recorded.
	parsed runner.Result
	kept   map[int32]bool
}

// podEnd is a completeAttempt call's pod arguments and runner result.
type podEnd struct {
	podName string
	pod     *corev1.Pod
	parsed  runner.Result
}

func (l *podLauncher) nodes() []string { return []string{l.node} }

// end closes the attempt without a runner result of its own.
func (l *podLauncher) end(podName string, pod *corev1.Pod, parsed runner.Result, effect advanceEffect) engine.Status {
	l.ended = &podEnd{podName: podName, pod: pod, parsed: parsed}
	l.effect = effect
	return engine.Finished
}

func machineryError(msg string) runner.Result {
	return runner.Result{Verdict: runner.VerdictError, Message: msg}
}

// Attempt is the attempt the (test, node) execution is on.
func (l *podLauncher) Attempt() (int32, bool) {
	res := resultFor(l.run, l.t.Name, l.node)
	if res != nil && res.Phase.IsTerminal() {
		return 0, true
	}
	n, _ := nextAttempt(res)
	return n, false
}

// Observe reads the attempt's pod.
func (l *podLauncher) Observe(ctx context.Context, attempt int32) (engine.Status, error) {
	r, run, t, node := l.r, l.run, l.t, l.node
	_, opened := nextAttempt(resultFor(run, t.Name, node))
	name := podName(run, l.index, node, attempt)

	key := types.NamespacedName{Namespace: run.Namespace, Name: name}
	err := r.Get(ctx, key, &l.pod)
	if apierrors.IsNotFound(err) && opened {
		// THE ATTEMPT IS OPEN, so this run has seen its pod start, and the pod
		// is gone — issue #617. A drain, a taint eviction or the pod GC took it.
		// Launching again here re-created the same pod under the same attempt:
		// the soak restarted from zero with no Error, no retry budget spent and
		// the original StartedAt. The informer is asked a second time through
		// the uncached reader first, so a cache that merely lags is not mistaken
		// for a deletion.
		err = r.uncached().Get(ctx, key, &l.pod)
		if apierrors.IsNotFound(err) {
			return l.end(name, nil, machineryError(podVanishedMessage), advanceEffect{dirty: true}), nil
		}
	}
	switch {
	case apierrors.IsNotFound(err):
		return engine.NotLaunched, nil
	case err != nil:
		return engine.Held, err
	}
	pod := &l.pod

	if podLive(pod) && !isOutOfBand(&t.Spec) {
		l.busy[node] = true
	}

	// An out-of-band pod runs OFF its node by design (oob.go), so only its
	// label can say which node it is about.
	if !podOnNode(pod, node) && !(isOutOfBand(&t.Spec) && pod.Labels[labelNode()] == node) {
		// Issue #627: the name resolved to some OTHER execution's pod. Nothing
		// it reports is about this node, so it is neither harvested nor killed;
		// this attempt is closed as an Error and the next one gets a new name.
		return l.end("", nil, machineryError(collisionMessage(pod, node)), advanceEffect{dirty: true}), nil
	}

	if effect, settled := r.cancelUnstarted(run, t, l.nodes(), pod); settled {
		// A cancel, and the pod never started: nothing to wait for (#1281).
		// Ahead of the deletion check: a pod that never ran measured nothing,
		// however it is going.
		l.effect = effect
		return engine.Held, nil
	}

	if interruptedByDeletion(pod) {
		// Deleted from outside while this attempt was running — issue #617.
		// Whatever it says next is a runner being stopped, not a measurement.
		// The Error spends retry budget, and a soak re-runs the same segment.
		msg := podInterruptedMessage
		if d := interruptionDetail(pod); d != "" {
			msg += " [" + d + "]"
		}
		return l.end(pod.Name, pod, machineryError(msg), advanceEffect{dirty: true}), nil
	}

	_, terminated, _, _ := podOutcome(pod)
	if terminated {
		return engine.Finished, nil
	}
	// activeDeadlineSeconds only starts once the pod is bound to a node;
	// an unschedulable pod (typo'd node name, missing toleration) has no
	// deadline at all and would wedge the run in Running forever.
	if r.podOverdue(pod, &t.Spec) {
		// Recorded now, destroyed by step once the record is durable.
		overdue := *pod
		return l.end(pod.Name, pod, machineryError(fmt.Sprintf(
			"pod never completed within its window (last phase %q) — unschedulable target or stuck image pull; no verdict%s",
			pod.Status.Phase, pendingDetail(pod))),
			advanceEffect{dirty: true, kill: []*corev1.Pod{&overdue}}), nil
	}
	if !podStarted(pod) {
		// Scheduled but not executing. Nothing has been tested yet, so no
		// result is opened and StartedAt stays unset.
		return engine.Running, nil
	}
	if verdict, ended := r.liveVerdict(ctx, t, l.nodes(), pod); ended {
		// Recorded now, destroyed by step once the record is durable —
		// the overdue rule, for a node lost or a runner hung under load.
		stalled := *pod
		return l.end(pod.Name, pod, verdict, advanceEffect{dirty: true, kill: []*corev1.Pod{&stalled}}), nil
	}
	res, opened := r.beginAttempt(run, t, l.nodes(), attempt, pod)
	// The devices DRA allocated, read while the claim still exists (dra.go).
	noted := r.noteClaimAllocations(ctx, res, pod)
	checkpointed := r.checkpoint(ctx, run, t, node, pod)
	l.effect = advanceEffect{dirty: opened || noted || checkpointed, checkpointed: checkpointed}
	return engine.Running, nil
}

// Start creates the attempt's pod, once every gate in front of the node lets
// it.
func (l *podLauncher) Start(ctx context.Context, attempt int32) (engine.Status, error) {
	r, run, p, t, node := l.r, l.run, l.p, l.t, l.node
	nodes := l.nodes()
	if !l.launch {
		return engine.Held, nil
	}
	res := resultFor(run, t.Name, node)
	if paused, changed := r.pauseSegment(ctx, run, res, nodes); paused {
		l.effect = advanceEffect{dirty: changed}
		return engine.Held, nil
	}
	// The facility interlock. This is the single place a run can add load
	// to the room, and the cap is enforced here rather than by slicing the
	// target list up front so that it is honoured across tests, across
	// repeats, and across a controller restart — the count comes from the
	// pods that actually exist, not from a wave index nobody persisted.
	oob := isOutOfBand(&t.Spec) // off-node, no cordon, no slot: see oob.go
	if !oob && !l.w.admits(l.busy, nodes) {
		return engine.Held, nil
	}
	// Admitted: a soak resumed from an earlier run opens its result now.
	r.resumeSoak(ctx, run, t, nodes)
	newPod, buildErr := podForTest(run, l.index, attempt, t.Name, &t.Spec, t.Axes, node, r.vendorFor(ctx, node), run.Spec.Target, nil)
	withNodeAgent(newPod, p.NodeAgent, t.Name, attempt, run.Status.StartedAt) // see nodeagent.go
	withNodeAgentSocket(newPod, p.NodeAgent, t.Spec.Kind)                     // host-health: the agent's socket
	withHostPathProbe(newPod, r.HostPathProbeImage, &t.Spec)                  // see hostpathprobe.go
	r.expectAccelerators(ctx, node, newPod)
	setRunNodeCount(newPod, len(p.Targets))
	if buildErr == nil {
		// DRA claims (#675): the runner's budget for them; see dra.go. A
		// transient read failure is retried with backoff, not recorded.
		if buildErr = r.withClaimBudget(ctx, newPod); transientClaimRead(buildErr) {
			return engine.Held, buildErr
		}
	}
	if buildErr != nil {
		// Unbuildable pod (no image for the kind): machinery error, and
		// asking again cannot fix it.
		return l.end("", nil, machineryError(buildErr.Error()), advanceEffect{dirty: true}), nil
	}
	// Segment N runs on its own operands and compares its reference against the
	// last segment that used the same ones. Prepended so
	// an explicit spec.runner.env still wins.
	if carry := segmentRunnerEnv(string(run.UID), &t.Spec, res); len(carry) > 0 && len(newPod.Spec.Containers) > 0 {
		c := &newPod.Spec.Containers[0]
		c.Env = append(carry, c.Env...)
	}
	if oob {
		refusal, oobErr := r.prepareOutOfBand(ctx, run, p, t, newPod)
		if oobErr != nil {
			return engine.Held, oobErr
		}
		if refusal != "" {
			return l.end("", nil, machineryError(refusal), advanceEffect{dirty: true}), nil
		}
	}
	// #686: the shared wall-clock schedule, for a synchronised power-swing
	// test only. See powersync.go.
	if syncErr := r.stampPowerSync(ctx, run, p, t, node, newPod); syncErr != nil {
		return engine.Held, syncErr
	}
	// #761: start jitter, the facility ceiling and the load ramp. See
	// loadshaping.go. An out-of-band test loads no node, so it is not
	// gated or counted against the ceiling.
	var gate launchGate
	if !oob {
		var gateErr error
		gate, gateErr = r.gateLaunch(ctx, run, t, nodes, attempt, newPod)
		if gateErr != nil || gate.wait > 0 {
			l.effect = gate.effect()
			return engine.Held, gateErr
		}
	}
	// Hold the node BEFORE the pod exists, so nothing else can be scheduled
	// beside a burn-in that is about to saturate it.
	cordoned := false
	if !oob {
		var cordonErr error
		if cordoned, cordonErr = r.cordonNode(ctx, run, node, &t.Spec); cordonErr != nil {
			return engine.Held, cordonErr
		}
	}
	// Cordoned, so nothing new lands; now what was already there. See
	// drain.go.
	proceed, state, effect, refusal, drainErr := r.drainOrRefuse(ctx, run, nodes, l.busy, cordoned)
	if !proceed {
		if refusal != "" {
			return l.end("", nil, machineryError(refusal), effect), nil
		}
		l.effect = effect
		if state == advanceRunning {
			return engine.Running, drainErr
		}
		return engine.Held, drainErr
	}
	cordoned = effect.dirty
	l.effect = advanceEffect{dirty: cordoned}
	if ownErr := controllerutil.SetControllerReference(run, newPod, r.Scheme); ownErr != nil {
		return engine.Held, ownErr
	}
	if createErr := r.Create(ctx, newPod); createErr != nil && !apierrors.IsAlreadyExists(createErr) {
		return engine.Held, createErr
	}
	if !oob {
		l.busy[node] = true
	}
	l.effect = advanceEffect{dirty: cordoned || gate.dirty}
	return engine.Running, nil
}

// errReconcileDriven is Wait's answer: the operator never blocks on a pod, it
// comes back on the next pass.
var errReconcileDriven = errors.New("the pod launcher is reconcile-driven: the next pass observes the pod")

// Wait is never called: advance only ever steps.
func (l *podLauncher) Wait(context.Context, int32) error { return errReconcileDriven }

// Harvest reads a terminated pod, or hands over what the launcher closed the
// attempt with.
func (l *podLauncher) Harvest(ctx context.Context, attempt int32) (engine.Recorder, error) {
	r, run, t := l.r, l.run, l.t
	book := &attemptBook{r: r, run: run, p: l.p, t: t, nodes: l.nodes(), attempt: attempt}
	if l.ended != nil {
		book.podName, book.pod, book.parsed = l.ended.podName, l.ended.pod, l.ended.parsed
		return book, nil
	}
	pod := &l.pod
	// Terminated. Open the result if we never observed the pod running — the
	// execution plainly happened and must not be recorded as having no start.
	res, _ := r.beginAttempt(run, t, l.nodes(), attempt, pod)
	r.noteClaimAllocations(ctx, res, pod) // a pod seen only terminated: its claim may survive

	parsed, logErr := r.harvestPod(ctx, t, pod)
	if logErr != nil && parsed.Verdict == runner.VerdictPass && len(t.Spec.Thresholds) > 0 &&
		missingThresholdMetric(parsed, t.Spec.Thresholds) {
		// The exit code says pass but the metrics are gone and thresholds
		// exist. Fail-closed evaluation would blame the hardware for a log
		// fetch failure; the honest verdict is Error, machinery's fault.
		parsed.Verdict = runner.VerdictError
		parsed.Message = fmt.Sprintf("runner logs unavailable (%v) — thresholds cannot be evaluated; no verdict", logErr)
	}
	l.kept = passedAttempts(resultFor(run, t.Name, l.node))
	l.parsed = parsed
	book.podName, book.pod, book.parsed = pod.Name, pod, parsed
	return book, nil
}

// Cleanup collects a terminated pod's artifacts and names the passing
// segments' pods to reap. Pods the launcher closed an attempt on are killed
// through the effect it already set; nothing is deleted before the pass's
// status write is durable.
func (l *podLauncher) Cleanup(ctx context.Context, _ int32) error {
	if l.ended != nil {
		return nil
	}
	run, node, index := l.run, l.node, l.index
	// After the record, which is what guarantees the result exists — and
	// before the pod is deleted, because a container's log is the only copy of
	// its stdout and the kubelet reclaims it with the pod.
	l.r.harvestArtifacts(ctx, run, l.t.Name, l.nodes(), l.pod.Name, l.parsed.Artifacts)
	l.effect = advanceEffect{
		dirty: true,
		reap: segmentPodsToReap(run.Namespace, l.kept, resultFor(run, l.t.Name, node), func(a int32) []string {
			return []string{podName(run, index, node, a)}
		}),
	}
	return nil
}
