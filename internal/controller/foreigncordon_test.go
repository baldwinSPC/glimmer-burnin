package controller

import (
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/client-go/tools/record"

	burninv1alpha1 "github.com/baldwinSPC/glimmer-burnin/api/v1alpha1"
)

// A cordon somebody else places on a node the run is already holding is a no-op
// on spec.unschedulable, so the release used to restore the schedulability the
// run found and put a quarantined node back in service. When the node says it
// was taken out of service — a marker that was not there when the run started —
// the release leaves it cordoned, takes only its own stamp, and says so.

// foreignMarkers are the ways a node can say it was taken out of service.
func foreignMarkers() map[string]func(*corev1.Node) {
	return map[string]func(*corev1.Node){
		"NoSchedule taint": func(n *corev1.Node) {
			n.Spec.Taints = append(n.Spec.Taints, corev1.Taint{Key: "example.com/fault", Effect: corev1.TaintEffectNoSchedule})
		},
		"NoExecute taint": func(n *corev1.Node) {
			n.Spec.Taints = append(n.Spec.Taints, corev1.Taint{Key: "example.com/fault", Effect: corev1.TaintEffectNoExecute})
		},
		"quarantine annotation": func(n *corev1.Node) {
			setAnnotation(n, "quarantineHealthEvent", "{}")
		},
		"cordon annotation": func(n *corev1.Node) {
			setAnnotation(n, "example.com/cordoned-by", "fault-controller")
		},
		"keep-cordoned annotation": func(n *corev1.Node) {
			setAnnotation(n, burninv1alpha1.AnnotationKeepCordonedKey(), "fault controller: memory errors")
		},
	}
}

func setAnnotation(n *corev1.Node, k, v string) {
	if n.Annotations == nil {
		n.Annotations = map[string]string{}
	}
	n.Annotations[k] = v
}

// assertKeptCordoned is the outcome the issue asks for: the node is still out
// of service, and none of the run's own stamps are left on it.
func (h *harness) assertKeptCordoned(name, when string) {
	h.t.Helper()
	node := h.node(name)
	if !node.Spec.Unschedulable {
		h.t.Errorf("%s: %s was returned to service although it was marked out of service during the run", when, name)
	}
	for _, k := range []string{
		burninv1alpha1.AnnotationCordonOwnerKey(),
		burninv1alpha1.AnnotationPriorUnschedulableKey(),
		burninv1alpha1.AnnotationLoadedSinceKey(),
		burninv1alpha1.AnnotationHeatExpectedKey(),
	} {
		if v, ok := node.Annotations[k]; ok {
			h.t.Errorf("%s: %s still carries the run's %s = %q", when, name, k, v)
		}
	}
}

func keptCordonedEvents(events *record.FakeRecorder) []string {
	var out []string
	for _, e := range drainEvents(events) {
		if strings.Contains(e, EventNodeKeptCordoned) {
			out = append(out, e)
		}
	}
	return out
}

// After the run: every kind of marker keeps the node cordoned, and the Event
// names the marker.
func TestRun_KeepsACordonSomebodyElseMarkedDuringTheRun(t *testing.T) {
	for name, mark := range foreignMarkers() {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t,
				gb10Node("spark-a"),
				smokeTest("fp4"),
				profile("acceptance", nil, false, testRef("fp4")),
				newRun("run1", "acceptance", "spark-a"),
			)
			events := record.NewFakeRecorder(100)
			h.r.Events = events
			h.reconcile("run1")
			h.reconcile("run1")
			if !h.node("spark-a").Spec.Unschedulable {
				t.Fatal("precondition: the run should be holding spark-a")
			}

			h.setNode("spark-a", mark)
			h.finishPod(h.pods("run1")["spark-a"], 0, fp4Stdout, "Completed")
			h.reconcileUntilSettled("run1")

			if got := h.run("run1").Status.Phase; got != burninv1alpha1.RunPassed {
				t.Fatalf("setup: phase = %q, want Passed", got)
			}
			h.assertKeptCordoned("spark-a", "after the run")
			h.assertNoStrandedCordons()
			kept := keptCordonedEvents(events)
			if len(kept) != 1 || !strings.Contains(kept[0], "spark-a") {
				t.Fatalf("NodeKeptCordoned events = %q, want one naming spark-a", kept)
			}
			found := false
			for _, m := range cordonMarkers(h.node("spark-a")) {
				found = found || strings.Contains(kept[0], m)
			}
			if !found {
				t.Errorf("the Event does not name what it found: %q", kept[0])
			}
		})
	}
}

// Between waves: a cap-1 run over two nodes releases the first once its work is
// done, while the run goes on. The marker keeps it cordoned there too, and at
// teardown, while the second node goes back as normal.
func TestRun_KeepsAForeignCordonBetweenWaves(t *testing.T) {
	h := newHarness(t,
		gb10Node("n1"), gb10Node("n2"),
		smokeTest("fp4"),
		profile("acceptance", nil, false, testRef("fp4")),
		newRun("run1", "acceptance", "n1", "n2"), // cap defaults to 1
	)
	h.reconcile("run1")
	h.reconcile("run1")
	first := h.pods("run1")["n1"]
	if first == nil || !h.node("n1").Spec.Unschedulable {
		t.Fatal("precondition: wave 1 should hold n1 with a pod on it")
	}
	h.setNode("n1", foreignMarkers()["keep-cordoned annotation"])
	h.finishPod(first, 0, fp4Stdout, "Completed")

	for i := 0; i < 10 && h.pods("run1")["n2"] == nil; i++ {
		h.reconcile("run1")
	}
	if h.pods("run1")["n2"] == nil {
		t.Fatal("setup: the run never moved to n2")
	}
	for _, n := range h.run("run1").Status.CordonedNodes {
		if n == "n1" {
			t.Fatal("setup: the run has not released n1 between waves")
		}
	}
	if got := h.run("run1").Status.Phase; got != burninv1alpha1.RunRunning {
		t.Fatalf("setup: phase = %q, want Running between waves", got)
	}
	h.assertKeptCordoned("n1", "between waves")

	h.finishPod(h.pods("run1")["n2"], 0, fp4Stdout, "Completed")
	h.reconcileUntilSettled("run1")
	h.assertKeptCordoned("n1", "after the run")
	if h.node("n2").Spec.Unschedulable {
		t.Error("n2 carried no marker and was not returned to service")
	}
	h.assertNoStrandedCordons()
}

// No marker, or one that says nothing about intent: the node goes back as it
// always has.
func TestRun_ReturnsTheNodeWhenNothingMarkedItOutOfService(t *testing.T) {
	for name, mark := range map[string]func(*corev1.Node){
		"nothing": func(*corev1.Node) {},
		"PreferNoSchedule taint": func(n *corev1.Node) {
			n.Spec.Taints = append(n.Spec.Taints, corev1.Taint{Key: "example.com/fault", Effect: corev1.TaintEffectPreferNoSchedule})
		},
		// A kubelet blip during a soak must not strand the node.
		"node condition taint": func(n *corev1.Node) {
			n.Spec.Taints = append(n.Spec.Taints, corev1.Taint{Key: corev1.TaintNodeUnreachable, Effect: corev1.TaintEffectNoExecute})
		},
		"unrelated annotation": func(n *corev1.Node) { setAnnotation(n, "example.com/owner", "team-a") },
	} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t,
				gb10Node("spark-a"),
				smokeTest("fp4"),
				profile("acceptance", nil, false, testRef("fp4")),
				newRun("run1", "acceptance", "spark-a"),
			)
			events := record.NewFakeRecorder(100)
			h.r.Events = events
			h.reconcile("run1")
			h.reconcile("run1")
			h.setNode("spark-a", mark)
			h.finishPod(h.pods("run1")["spark-a"], 0, fp4Stdout, "Completed")
			h.reconcileUntilSettled("run1")

			if h.node("spark-a").Spec.Unschedulable {
				t.Error("the node was not returned to the scheduler")
			}
			h.assertNoStrandedCordons()
			if kept := keptCordonedEvents(events); len(kept) != 0 {
				t.Errorf("NodeKeptCordoned with nothing to keep: %q", kept)
			}
		})
	}
}

// A marker the node already carried when the run found it is part of the state
// the run found, and the run restores that state as it always has: a GPU node's
// standing dedicated taint must not turn every burn-in into a permanent cordon.
func TestRun_AMarkerAlreadyThereAtStartChangesNothing(t *testing.T) {
	for name, mark := range foreignMarkers() {
		t.Run(name, func(t *testing.T) {
			node := gb10Node("spark-a")
			mark(node)
			h := newHarness(t,
				node,
				smokeTest("fp4"),
				profile("acceptance", nil, false, testRef("fp4")),
				withToleratedFault(newRun("run1", "acceptance", "spark-a")),
			)
			events := record.NewFakeRecorder(100)
			h.r.Events = events
			h.reconcile("run1")
			h.reconcile("run1")
			if h.pods("run1")["spark-a"] == nil {
				t.Fatal("precondition: the run should have a pod on spark-a")
			}
			h.finishPod(h.pods("run1")["spark-a"], 0, fp4Stdout, "Completed")
			h.reconcileUntilSettled("run1")

			if h.node("spark-a").Spec.Unschedulable {
				t.Error("a marker that was there before the run kept the node cordoned; the run must restore what it found")
			}
			h.assertNoStrandedCordons()
			if kept := keptCordonedEvents(events); len(kept) != 0 {
				t.Errorf("NodeKeptCordoned for a marker that predates the run: %q", kept)
			}
		})
	}
}

// withToleratedFault lets a run onto a node carrying the test fault taint, as a
// profile for a dedicated pool would.
func withToleratedFault(run *burninv1alpha1.BurnInRun) *burninv1alpha1.BurnInRun {
	run.Spec.Target.Tolerations = append(run.Spec.Target.Tolerations, corev1.Toleration{
		Key: "example.com/fault", Operator: corev1.TolerationOpExists,
	})
	return run
}

// Once the marker comes off again, the node is one somebody cordoned and
// nobody uncordoned: the next run finds it cordoned, records that, and leaves
// it cordoned — exactly as for any node cordoned before a run.
func TestRun_TheNextRunTreatsAKeptCordonAsFound(t *testing.T) {
	h := newHarness(t,
		gb10Node("spark-a"),
		smokeTest("fp4"),
		profile("acceptance", nil, false, testRef("fp4")),
		newRun("run1", "acceptance", "spark-a"),
	)
	h.reconcile("run1")
	h.reconcile("run1")
	h.setNode("spark-a", foreignMarkers()["keep-cordoned annotation"])
	h.finishPod(h.pods("run1")["spark-a"], 0, fp4Stdout, "Completed")
	h.reconcileUntilSettled("run1")
	h.assertKeptCordoned("spark-a", "after the first run")

	h.setNode("spark-a", func(n *corev1.Node) {
		delete(n.Annotations, burninv1alpha1.AnnotationKeepCordonedKey())
	})
	if err := h.c.Create(t.Context(), newRun("run2", "acceptance", "spark-a")); err != nil {
		t.Fatal(err)
	}
	h.reconcile("run2")
	h.reconcile("run2")
	if prior, ok := h.run("run2").Status.PriorUnschedulable["spark-a"]; !ok || !prior {
		t.Fatalf("run2 recorded priorUnschedulable[spark-a] = %t (present %t), want true: the node was cordoned when it arrived", prior, ok)
	}
	if pod := h.pods("run2")["spark-a"]; pod != nil {
		h.finishPod(pod, 0, fp4Stdout, "Completed")
	}
	h.reconcileUntilSettled("run2")
	if !h.node("spark-a").Spec.Unschedulable {
		t.Error("the next run returned to service a node that was cordoned when it found it")
	}
	h.assertNoStrandedCordons()
}

func TestCordonMarkers(t *testing.T) {
	n := gb10Node("x")
	n.Spec.Taints = []corev1.Taint{
		{Key: "b.example/fault", Effect: corev1.TaintEffectNoExecute},
		{Key: "a.example/fault", Effect: corev1.TaintEffectNoSchedule},
		{Key: "soft", Effect: corev1.TaintEffectPreferNoSchedule},
		{Key: corev1.TaintNodeNotReady, Effect: corev1.TaintEffectNoExecute},
		{Key: corev1.TaintNodeOutOfService, Effect: corev1.TaintEffectNoExecute},
		{Key: burninv1alpha1.FailureTaintKey(), Effect: corev1.TaintEffectNoSchedule},
	}
	n.Annotations = map[string]string{
		"quarantineHealthEvent":                          "{}",
		"example.com/Cordoned":                           "x",
		"example.com/owner":                              "x",
		burninv1alpha1.AnnotationKeepCordonedKey():       "",
		burninv1alpha1.AnnotationCordonOwnerKey():        "a/b/c",
		burninv1alpha1.AnnotationFailureHoldKey():        "{}",
		burninv1alpha1.AnnotationPriorUnschedulableKey(): "false",
	}
	got := strings.Join(cordonMarkers(n), " ")
	want := strings.Join([]string{
		"a.example/fault:NoSchedule",
		"b.example/fault:NoExecute",
		burninv1alpha1.AnnotationKeepCordonedKey(),
		"example.com/Cordoned",
		corev1.TaintNodeOutOfService + ":NoExecute",
		"quarantineHealthEvent",
	}, " ")
	// Sorted as a whole, so compare as sorted sets.
	if !sameWords(got, want) {
		t.Errorf("cordonMarkers = %q, want %q", got, want)
	}
}

func sameWords(a, b string) bool {
	set := map[string]int{}
	for _, w := range strings.Fields(a) {
		set[w]++
	}
	for _, w := range strings.Fields(b) {
		set[w]--
	}
	for _, v := range set {
		if v != 0 {
			return false
		}
	}
	return true
}
