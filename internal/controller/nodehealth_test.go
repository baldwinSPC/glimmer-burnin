package controller

import (
	"context"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	burninv1alpha1 "github.com/baldwinSPC/glimmer-burnin/api/v1alpha1"
)

// setNode rewrites a node in the fake cluster.
func (h *harness) setNode(name string, mutate func(*corev1.Node)) {
	h.t.Helper()
	var node corev1.Node
	if err := h.c.Get(context.Background(), types.NamespacedName{Name: name}, &node); err != nil {
		h.t.Fatal(err)
	}
	mutate(&node)
	if err := h.c.Update(context.Background(), &node); err != nil {
		h.t.Fatal(err)
	}
}

// nodeGoes sets a node's Ready condition, transitioning now. Through the
// status subresource, which is where a node's conditions live.
func (h *harness) nodeGoes(name string, status corev1.ConditionStatus, reason string) {
	h.t.Helper()
	var node corev1.Node
	if err := h.c.Get(context.Background(), types.NamespacedName{Name: name}, &node); err != nil {
		h.t.Fatal(err)
	}
	node.Status.Conditions = []corev1.NodeCondition{{
		Type: corev1.NodeReady, Status: status, Reason: reason,
		LastTransitionTime: metav1.NewTime(h.nowVal),
	}}
	if err := h.c.Status().Update(context.Background(), &node); err != nil {
		h.t.Fatal(err)
	}
}

func newLongSoakHarness(t *testing.T) *harness {
	return newHarness(t,
		gb10Node("spark-a"),
		longSoak("soak"),
		profile("acceptance", nil, false, testRef("soak")),
		newRun("run1", "acceptance", "spark-a"),
	)
}

// The node reported ITSELF unhealthy while it was being loaded: that is the
// finding a burn-in exists to provoke, and it is a Fail.
func TestNodeLost_ANodeThatGoesNotReadyUnderLoadFails(t *testing.T) {
	h := newLongSoakHarness(t)
	pod := h.startedSoakPod("")
	h.advance(10 * time.Minute)
	h.nodeGoes("spark-a", corev1.ConditionFalse, "KubeletNotReady")

	h.advance(time.Minute)
	h.reconcile("run1")
	if res := singleResult(t, h); res.Phase.IsTerminal() {
		t.Fatalf("judged a node one minute into a NotReady, inside the grace: %s", res.Message)
	}

	h.advance(3 * time.Minute)
	h.reconcile("run1")
	res := singleResult(t, h)
	if res.Phase != burninv1alpha1.RunFailed || !strings.HasPrefix(res.Message, "NodeLostUnderLoad:") {
		t.Fatalf("phase = %q, message %q — want a NodeLostUnderLoad Fail", res.Phase, res.Message)
	}
	if !h.podGone(pod) {
		t.Error("the pod on the lost node was not stopped")
	}
}

// The control plane lost CONTACT: that is the network as much as the node, so
// it is an Error and an interruption, never a Fail.
func TestNodeLost_AnUnreachableNodeIsAnInterruptionNotAFail(t *testing.T) {
	h := newHarness(t,
		gb10Node("spark-a"),
		interruptibleSoak(int32p(1)),
		profile("acceptance", nil, false, testRef("soak")),
		newRun("run1", "acceptance", "spark-a"),
	)
	h.burnSegment("run1", 1, 0, cleanSegment())
	pod := h.awaitSegmentPod("run1", 2)
	h.startPod(pod)
	h.reconcile("run1")
	h.advance(time.Minute)
	h.nodeGoes("spark-a", corev1.ConditionUnknown, "NodeStatusUnknown")
	h.advance(4 * time.Minute)
	h.reconcile("run1")

	res := singleResult(t, h)
	if res.Phase.IsTerminal() {
		t.Fatalf("an unreachable node settled the soak %q: %s", res.Phase, res.Message)
	}
	if res.Continuity == nil || res.Continuity.Interruptions != 1 ||
		!strings.HasPrefix(res.Continuity.LastInterruption, "NodeUnreachable:") {
		t.Fatalf("continuity = %+v, want one NodeUnreachable interruption", res.Continuity)
	}
	if run := h.run("run1"); run.Status.Failed != 0 {
		t.Error("a lost contact was counted as a hardware failure")
	}
}

// A node that was already NotReady before the load started is a placement
// problem, not a finding.
func TestNodeLost_ANodeAlreadyNotReadyBeforeTheLoadIsNotJudged(t *testing.T) {
	h := newLongSoakHarness(t)
	h.nodeGoes("spark-a", corev1.ConditionFalse, "KubeletNotReady")
	h.advance(time.Minute)
	h.startedSoakPod("")
	h.advance(10 * time.Minute)
	h.reconcile("run1")
	if res := singleResult(t, h); res.Phase.IsTerminal() {
		t.Fatalf("judged %q for a NotReady that predates the load: %s", res.Phase, res.Message)
	}
}

// The runner is not evicted five minutes into a NotReady; the operator judges
// the loss instead.
func TestRunnerPodsTolerateNotReadyAndUnreachableWithoutATimeout(t *testing.T) {
	h := newLongSoakHarness(t)
	pod := h.awaitSegmentPod("run1", 1)
	for _, key := range []string{corev1.TaintNodeNotReady, corev1.TaintNodeUnreachable} {
		found := false
		for _, tol := range pod.Spec.Tolerations {
			if tol.Key == key && tol.Effect == corev1.TaintEffectNoExecute {
				found = true
				if tol.TolerationSeconds != nil {
					t.Errorf("%s is tolerated for only %ds; the taint manager would still evict", key, *tol.TolerationSeconds)
				}
			}
		}
		if !found {
			t.Errorf("the runner pod does not tolerate %s:NoExecute", key)
		}
	}
	if !tolerates(pod, corev1.TaintNodeUnschedulable, corev1.TaintEffectNoSchedule) {
		t.Error("the cordon toleration was dropped")
	}
}

// A drained node does not get the next segment launched into an eviction: the
// soak waits, holding the node, and resumes when the node is fit.
func TestPause_TheNextSegmentWaitsForADrainingNode(t *testing.T) {
	h := newHarness(t,
		gb10Node("spark-a"),
		soakTest("soak", 2700, 900),
		profile("acceptance", nil, false, testRef("soak")),
		newRun("run1", "acceptance", "spark-a"),
	)
	h.burnSegment("run1", 1, 0, cleanSegment())
	// burnSegment's last pass may already have launched segment 2; drain from
	// the moment segment 1's harvest is durable instead.
	if h.attemptPod("run1", 2) != nil {
		t.Skip("harness launched segment 2 in the harvesting pass; nothing to pause")
	}
	h.setNode("spark-a", func(n *corev1.Node) {
		n.Spec.Taints = append(n.Spec.Taints, corev1.Taint{
			Key: "example.com/maintenance", Effect: corev1.TaintEffectNoSchedule,
		})
	})
	for i := 0; i < 3; i++ {
		h.reconcile("run1")
	}
	if h.attemptPod("run1", 2) != nil {
		t.Fatal("segment 2 was launched onto a node being drained")
	}
	res := singleResult(t, h)
	if res.Phase.IsTerminal() || !strings.Contains(res.Message, "paused") {
		t.Fatalf("phase %q message %q, want an open soak saying it is paused", res.Phase, res.Message)
	}
	if res.ErrorRetries != 0 || res.Continuity.Interruptions != 0 {
		t.Error("a pause was charged to a budget")
	}

	h.setNode("spark-a", func(n *corev1.Node) { n.Spec.Taints = nil })
	h.awaitSegmentPod("run1", 2)
}
