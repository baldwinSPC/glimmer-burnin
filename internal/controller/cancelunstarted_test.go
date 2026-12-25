package controller

import (
	"context"
	"testing"

	burninv1alpha1 "github.com/baldwinSPC/glimmer-burnin/api/v1alpha1"
)

// A cancel settles an attempt whose pods never started at once, under every
// policy: nothing was measured, so a Graceful drain has nothing to wait for.
// Waiting held the run Running, and its nodes cordoned, until podOverdue gave
// up on the pod — for a long soak, hours.

// cancelRun sets spec.cancel on run1 with the given policy.
func (h *harness) cancelRun(policy burninv1alpha1.CancelPolicy) {
	h.t.Helper()
	run := h.run("run1")
	run.Spec.Cancel = boolp(true)
	run.Spec.CancelPolicy = policy
	run.Spec.CancelReason = "operator stopped the run"
	if err := h.c.Update(context.Background(), run); err != nil {
		h.t.Fatal(err)
	}
}

// passes reconciles run1 a few times WITHOUT moving the clock, so no pod
// window can run out, and returns the phase it is left in.
func (h *harness) passes(n int) burninv1alpha1.RunPhase {
	h.t.Helper()
	for i := 0; i < n; i++ {
		h.reconcile("run1")
		if h.run("run1").Status.Phase.IsTerminal() {
			break
		}
	}
	return h.run("run1").Status.Phase
}

// assertCancelledUnmeasured checks the run settled Cancelled with every result
// Cancelled and never started, no pod left alive and no node left cordoned.
func (h *harness) assertCancelledUnmeasured(phase burninv1alpha1.RunPhase) {
	h.t.Helper()
	if phase != burninv1alpha1.RunCancelled {
		h.t.Fatalf("phase = %q with the clock not moved, want Cancelled — a pod that never started holds the run", phase)
	}
	got := h.run("run1")
	if len(got.Status.Results) == 0 {
		h.t.Fatal("no result: the cancelled execution must be settled, not dropped")
	}
	for _, res := range got.Status.Results {
		if res.Phase != burninv1alpha1.RunCancelled {
			h.t.Errorf("result %q = %q, want Cancelled", res.Name, res.Phase)
		}
		if res.StartedAt != nil {
			h.t.Errorf("result %q has StartedAt %v, but its pod never started", res.Name, res.StartedAt)
		}
	}
	if n := len(h.livePods("run1")); n != 0 {
		h.t.Errorf("%d pod(s) left alive behind the cancelled run", n)
	}
	h.assertNoStrandedCordons()
}

func TestCancel_NodePodNeverStartedSettlesAtOnce(t *testing.T) {
	for name, policy := range map[string]burninv1alpha1.CancelPolicy{
		"default":   "",
		"Graceful":  burninv1alpha1.CancelGraceful,
		"Immediate": burninv1alpha1.CancelImmediate,
	} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t,
				gb10Node("spark-a"),
				smokeTest("fp4"),
				profile("acceptance", nil, false, testRef("fp4")),
				newRun("run1", "acceptance", "spark-a"),
			)
			h.reconcile("run1")
			h.reconcile("run1")
			if h.pods("run1")["spark-a"] == nil {
				t.Fatal("no pod was created")
			}
			// The pod stays Pending: never placed on a node.
			h.cancelRun(policy)
			h.assertCancelledUnmeasured(h.passes(5))
		})
	}
}

// The same run with the pod started is a measurement in flight: a Graceful
// cancel still lets it finish and keeps its result.
func TestCancel_NodePodStartedStillDrains(t *testing.T) {
	h := newHarness(t,
		gb10Node("spark-a"),
		smokeTest("fp4"),
		profile("acceptance", nil, false, testRef("fp4")),
		newRun("run1", "acceptance", "spark-a"),
	)
	h.reconcile("run1")
	h.reconcile("run1")
	pod := h.pods("run1")["spark-a"]
	h.startPod(pod)
	h.cancelRun("")

	if phase := h.passes(5); phase != burninv1alpha1.RunRunning {
		t.Fatalf("phase = %q, want Running while the started pod drains", phase)
	}
	if len(h.livePods("run1")) != 1 {
		t.Fatal("a graceful cancel killed a started execution")
	}
	h.finishPod(pod, 0, fp4Stdout, "Completed")
	h.reconcileUntilSettled("run1")
	got := h.run("run1")
	if got.Status.Phase != burninv1alpha1.RunCancelled {
		t.Fatalf("phase = %q, want Cancelled", got.Status.Phase)
	}
	if res := resultFor(got, "fp4", "spark-a"); res == nil || res.Phase != burninv1alpha1.RunPassed {
		t.Fatalf("the drained execution's result was not kept: %+v", got.Status.Results)
	}
}

// Two executions, one started and one not: the started one drains, and the
// other is settled Cancelled and its pod deleted without waiting for it.
func TestCancel_UnstartedExecutionSettlesWhileAnotherDrains(t *testing.T) {
	h := newHarness(t,
		gb10Node("spark-a"), gb10Node("spark-b"),
		smokeTest("fp4"),
		profile("acceptance", nil, false, testRef("fp4")),
		withNodeCap(newRun("run1", "acceptance", "spark-a", "spark-b"), 2),
	)
	h.reconcile("run1")
	h.reconcile("run1")
	pods := h.pods("run1")
	if pods["spark-a"] == nil || pods["spark-b"] == nil {
		t.Fatalf("want a pod on each node, got %v", pods)
	}
	h.startPod(pods["spark-a"])
	h.cancelRun("")

	if phase := h.passes(5); phase != burninv1alpha1.RunRunning {
		t.Fatalf("phase = %q, want Running while spark-a drains", phase)
	}
	got := h.run("run1")
	if res := resultFor(got, "fp4", "spark-b"); res == nil || res.Phase != burninv1alpha1.RunCancelled {
		t.Fatalf("spark-b's never-started execution = %+v, want Cancelled at once", res)
	}
	live := h.livePods("run1")
	if len(live) != 1 || live[0].Name != pods["spark-a"].Name {
		t.Fatalf("live pods = %d, want only spark-a's draining pod", len(live))
	}
	h.finishPod(pods["spark-a"], 0, fp4Stdout, "Completed")
	h.reconcileUntilSettled("run1")
	got = h.run("run1")
	if got.Status.Phase != burninv1alpha1.RunCancelled {
		t.Fatalf("phase = %q, want Cancelled", got.Status.Phase)
	}
	if res := resultFor(got, "fp4", "spark-a"); res == nil || res.Phase != burninv1alpha1.RunPassed {
		t.Fatalf("spark-a's drained result was not kept: %+v", got.Status.Results)
	}
	h.assertNoStrandedCordons()
}

// A Pair whose server never started has measured nothing either.
func TestCancel_PairServerNeverStartedSettlesAtOnce(t *testing.T) {
	h := newPairHarness(t)
	h.reconcile("run1")
	h.reconcile("run1")
	if h.pairPod("run1", pairRoleServer) == nil {
		t.Fatal("no server pod")
	}
	h.cancelRun("")
	h.assertCancelledUnmeasured(h.passes(5))
}

// One end started and one not: a member has started, so the attempt drains.
func TestCancel_PairWithOneEndStartedDrains(t *testing.T) {
	h := newPairHarness(t)
	server, client := runPairToStart(h) // the client stays Pending
	h.cancelRun("")

	if phase := h.passes(5); phase != burninv1alpha1.RunRunning {
		t.Fatalf("phase = %q, want Running — the server started, so the pair drains", phase)
	}
	if n := len(h.livePods("run1")); n != 2 {
		t.Fatalf("%d live pods, want both ends left to drain", n)
	}
	h.finishPod(client, 0, ibClientStdout, "Completed")
	h.finishPod(server, 0, ibServerStdout, "Completed")
	h.reconcileUntilSettled("run1")
	got := h.run("run1")
	if got.Status.Phase != burninv1alpha1.RunCancelled {
		t.Fatalf("phase = %q, want Cancelled", got.Status.Phase)
	}
	if res := resultFor(got, "ib", "spark-a"); res == nil || res.Phase != burninv1alpha1.RunPassed {
		t.Fatalf("the drained pair's result was not kept: %+v", got.Status.Results)
	}
}

// A Group whose root never started settles at once.
func TestCancel_GroupRootNeverStartedSettlesAtOnce(t *testing.T) {
	h := newHarness(t,
		gb10Node("spark-a"), gb10Node("spark-b"),
		groupTest("nccl"),
		profile("fabric", nil, false, testRef("nccl")),
		groupRun("run1", "fabric", "spark-a", "spark-b"),
	)
	h.reconcile("run1")
	h.reconcile("run1")
	if h.rankPod("run1", groupRootRank) == nil {
		t.Fatal("rank 0 was never created")
	}
	h.cancelRun("")
	h.assertCancelledUnmeasured(h.passes(5))
}

// The root started and a worker did not: the collective drains.
func TestCancel_GroupWithRootStartedDrains(t *testing.T) {
	h := newHarness(t,
		gb10Node("spark-a"), gb10Node("spark-b"),
		groupTest("nccl"),
		profile("fabric", nil, false, testRef("nccl")),
		groupRun("run1", "fabric", "spark-a", "spark-b"),
	)
	h.reconcile("run1")
	h.reconcile("run1")
	h.readyPod(h.rankPod("run1", groupRootRank))
	h.reconcile("run1")
	if h.rankPod("run1", 1) == nil {
		t.Fatal("rank 1 was never created after the root went Ready")
	}
	// Rank 1 stays Pending.
	h.cancelRun("")
	if phase := h.passes(5); phase != burninv1alpha1.RunRunning {
		t.Fatalf("phase = %q, want Running — the root started, so the collective drains", phase)
	}
	if n := len(h.livePods("run1")); n != 2 {
		t.Fatalf("%d live pods, want every rank left to drain", n)
	}
}

// A node-cycle loop whose baseline probe never started has measured nothing.
func TestCancel_CycleBaselineNeverStartedSettlesAtOnce(t *testing.T) {
	h := cycleHarness(t, burninv1alpha1.CycleMethodReboot, 2)
	h.cyclePod("run1", "base") // stays Pending
	h.cancelRun("")
	h.assertCancelledUnmeasured(h.passes(5))
}
