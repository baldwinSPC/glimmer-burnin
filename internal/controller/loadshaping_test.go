// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package controller

import (
	"context"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	burninv1alpha1 "github.com/baldwinSPC/glimmer-burnin/api/v1alpha1"
)

// thermalTest is an unsegmented thermal soak.
func thermalTest(name string, duration int32) *burninv1alpha1.BurnInTest {
	bt := soakTest(name, duration, 0)
	bt.Spec.Soak = nil
	return bt
}

func shapedRun(name, request string, cap int32, nodes ...string) *burninv1alpha1.BurnInRun {
	run := withNodeCap(newRun(name, "p", nodes...), cap)
	if request != "" {
		run.Annotations = map[string]string{loadShapingAnnotation: request}
	}
	return run
}

func shapedHarness(t *testing.T, run *burninv1alpha1.BurnInRun, test *burninv1alpha1.BurnInTest,
	extra ...client.Object) *harness {
	t.Helper()
	objs := []client.Object{run, test, profile("p", nil, false, testRef(test.Name))}
	for _, n := range run.Spec.Target.NodeNames {
		objs = append(objs, gb10Node(n))
	}
	return newHarness(t, append(objs, extra...)...)
}

// Each refusal lands before any node is cordoned or any pod exists.
func TestLoadShapingRefusalsAtStart(t *testing.T) {
	withEnv := func(name string) *burninv1alpha1.BurnInTest {
		bt := thermalTest("soak", 1200)
		bt.Spec.Runner = &burninv1alpha1.RunnerSpec{Env: []corev1.EnvVar{{Name: name, Value: "30"}}}
		return bt
	}
	cases := []struct {
		name, request string
		test          *burninv1alpha1.BurnInTest
		want          string
	}{
		{"unknown field", `{"rampSecond":60}`, thermalTest("soak", 1200), "not a valid"},
		{"asks for nothing", `{}`, thermalTest("soak", 1200), "neither a ramp nor a jitter"},
		{"no runner that ramps", `{"rampSeconds":60}`, smokeTest("smoke"), "no other runner ramps"},
		{"ramp over half the pod window", `{"rampSeconds":400}`, soakTest("soak", 1200, 600), "more than half"},
		{"too many steps", `{"rampSeconds":60,"rampSteps":50}`, thermalTest("soak", 1200), "rampSteps=50"},
		{"steps without a ramp", `{"rampSteps":4,"startJitterSeconds":10}`, thermalTest("soak", 1200), "ramps nothing"},
		{"jitter over the bound", `{"startJitterSeconds":99999}`, thermalTest("soak", 1200), "startJitterSeconds"},
		{"the test sets the ramp itself", `{"rampSeconds":60}`, withEnv(envLoadRampSeconds), envLoadRampSeconds},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			h := shapedHarness(t, shapedRun("r", c.request, 2, "a", "b"), c.test)
			h.reconcile("r")
			got := h.run("r")
			if got.Status.Phase != burninv1alpha1.RunError {
				t.Fatalf("phase = %q, want Error", got.Status.Phase)
			}
			if len(h.allPods("r")) != 0 || len(h.cordonedNodes()) != 0 {
				t.Fatal("a refused run must touch nothing")
			}
			msg := ""
			for _, res := range got.Status.Results {
				msg += res.Message
			}
			if !strings.Contains(msg, c.want) {
				t.Errorf("message %q does not mention %q", msg, c.want)
			}
		})
	}
}

// The ramp reaches a soak runner's pod as the two env vars its engine reads,
// steps defaulted, and is pinned so a mid-run edit changes nothing.
func TestLoadRampStampedOnTheSoakPod(t *testing.T) {
	h := shapedHarness(t, shapedRun("r", `{"rampSeconds":120}`, 2, "a", "b"), thermalTest("soak", 1200))
	h.reconcile("r")
	run := h.run("r")
	run.Annotations[loadShapingAnnotation] = `{"rampSeconds":10}`
	if err := h.c.Update(context.Background(), run); err != nil {
		t.Fatal(err)
	}
	h.reconcile("r")
	pods := h.pods("r")
	if len(pods) != 2 {
		t.Fatalf("got %d pods, want 2", len(pods))
	}
	for node, pod := range pods {
		if got := envOf(pod, envLoadRampSeconds); got != "120" {
			t.Errorf("%s: %s = %q, want the pinned 120", node, envLoadRampSeconds, got)
		}
		if got := envOf(pod, envLoadRampSteps); got != "4" {
			t.Errorf("%s: %s = %q, want the default 4", node, envLoadRampSteps, got)
		}
	}
}

// Only a kind whose runner ramps gets the request.
func TestLoadRampIsNotStampedOnOtherKinds(t *testing.T) {
	run := shapedRun("r", "", 1, "a")
	run.Annotations = map[string]string{loadShapingPinnedAnnotation: `{"rampSeconds":60,"rampSteps":3}`}
	h := shapedHarness(t, run, smokeTest("smoke"))
	for _, tc := range []struct {
		test plannedTest
		want bool
	}{
		{plannedTest{Name: "soak", Spec: thermalTest("soak", 1200).Spec}, true},
		{plannedTest{Name: "smoke", Spec: smokeTest("smoke").Spec}, false},
		{plannedTest{Name: "swing", Spec: swingTest("swing").Spec}, false},
	} {
		pod := &corev1.Pod{Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "runner"}}}}
		g, err := h.r.gateLaunch(context.Background(), run, tc.test, []string{"a"}, 1, pod)
		if err != nil || g.wait != 0 {
			t.Fatalf("%s: gate = %+v, %v", tc.test.Name, g, err)
		}
		if got := envOf(pod, envLoadRampSeconds) != ""; got != tc.want {
			t.Errorf("%s: ramp stamped = %v, want %v", tc.test.Name, got, tc.want)
		}
	}
}

// The jitter is a stable function of (run, test, node), inside its bound, and
// not the same for every node — otherwise it offsets nothing.
func TestStartJitterIsStableBoundedAndSpread(t *testing.T) {
	run := newRun("r", "p")
	bound := 60 * time.Second
	seen := map[time.Duration]bool{}
	for _, node := range []string{"a", "b", "c", "d", "e", "f"} {
		j := startJitter(run, "soak", node, bound)
		if j < 0 || j >= bound {
			t.Errorf("%s: jitter %s outside [0, %s)", node, j, bound)
		}
		if again := startJitter(run.DeepCopy(), "soak", node, bound); again != j {
			t.Errorf("%s: jitter %s then %s — it must not change between reconciles", node, j, again)
		}
		seen[j] = true
	}
	if len(seen) < 5 {
		t.Errorf("six nodes got only %d distinct jitters", len(seen))
	}
	if startJitter(run, "soak", "a", 0) != 0 {
		t.Error("no bound must mean no jitter")
	}
}

// An execution's first pod waits out its own jitter, measured from when it
// became eligible, and the run asks to be woken for it rather than waiting for
// the backstop poll. A soak's next segment then follows its node's previous
// one immediately: offsetting the first start offsets the whole chain.
func TestStartJitterDelaysFirstPodsOnlyAndWakesForThem(t *testing.T) {
	run := shapedRun("r", `{"startJitterSeconds":120}`, 3, "a", "b", "c")
	h := shapedHarness(t, run, soakTest("soak", 1200, 600))
	h.reconcile("r")
	started := h.nowVal

	due := map[string]time.Time{}
	soonest := time.Duration(0)
	for _, n := range []string{"a", "b", "c"} {
		j := startJitter(h.run("r"), "soak", n, 120*time.Second)
		due[n] = started.Add(j)
		soonest = minWake(soonest, j)
	}
	if soonest == 0 {
		t.Skip("a node hashed to zero jitter; the fixture needs different names")
	}

	res := h.reconcile("r")
	if n := len(h.allPods("r")); n != 0 {
		t.Fatalf("%d pods exist before any node's jitter has passed", n)
	}
	if res.RequeueAfter <= 0 || res.RequeueAfter > soonest {
		t.Errorf("RequeueAfter = %s, want at most the soonest jitter %s", res.RequeueAfter, soonest)
	}

	// Step through time; each node launches once its own instant has come and
	// not before.
	for step := 0; step < 13; step++ {
		h.nowVal = started.Add(time.Duration(step*10) * time.Second)
		h.reconcile("r")
		pods := h.pods("r")
		for n, at := range due {
			_, launched := pods[n]
			if launched != !h.nowVal.Before(at) {
				t.Fatalf("t+%ds: node %s launched=%v, but its jitter ends at t+%s", step*10, n, launched,
					at.Sub(started))
			}
		}
	}

	// The next segment is not jittered again.
	pod := h.pods("r")["a"]
	h.startPod(pod)
	h.reconcile("r")
	h.finishPod(pod, 0, thermalSegmentStdout("600", "70", "99", "0"), "Completed")
	h.reconcile("r")
	h.reconcile("r")
	next := h.pods("r")["a"]
	if next == nil || next.Name == pod.Name {
		t.Fatal("segment 2 was held back: only an execution's FIRST pod is jittered")
	}
}

// ─── the facility ceiling ─────────────────────────────────────────────────────

func rackNode(name, rack string, kw string) *corev1.Node {
	n := gb10Node(name)
	n.Labels["rack"] = rack
	if kw != "" {
		n.Annotations = map[string]string{loadKilowattsAnnotation: kw}
	}
	return n
}

func ceiling(name string, mutate func(*burninv1alpha1.BurnInFacilityCeilingSpec)) *burninv1alpha1.BurnInFacilityCeiling {
	c := &burninv1alpha1.BurnInFacilityCeiling{ObjectMeta: metav1.ObjectMeta{Name: name}}
	mutate(&c.Spec)
	return c
}

func qty(s string) *resource.Quantity { q := resource.MustParse(s); return &q }

func TestCeilingAdmits(t *testing.T) {
	nodes := map[string]*corev1.Node{}
	for _, n := range []*corev1.Node{
		rackNode("a1", "r1", ""), rackNode("a2", "r1", ""), rackNode("a3", "r1", "2.5"),
		rackNode("b1", "r2", ""), gb10Node("bare"), rackNode("bad", "r1", "lots"),
	} {
		nodes[n.Name] = n
	}
	perRack := func(max int32) *burninv1alpha1.BurnInFacilityCeiling {
		return ceiling("c", func(s *burninv1alpha1.BurnInFacilityCeilingSpec) {
			s.TopologyKey = "rack"
			s.MaxLoadedNodes = &max
		})
	}
	kw := ceiling("kw", func(s *burninv1alpha1.BurnInFacilityCeilingSpec) {
		s.TopologyKey = "rack"
		s.MaxKilowatts = qty("3.5")
		s.NodeKilowatts = qty("1.5")
	})
	set := func(names ...string) map[string]bool {
		m := map[string]bool{}
		for _, n := range names {
			m[n] = true
		}
		return m
	}
	cases := []struct {
		name       string
		c          *burninv1alpha1.BurnInFacilityCeiling
		loaded     map[string]bool
		candidates []string
		admit      bool
		why        string
	}{
		{"room in the rack", perRack(2), set("a1"), []string{"a2"}, true, ""},
		{"rack full", perRack(1), set("a1"), []string{"a2"}, false, "rack=r1 has 1 node(s)"},
		{"another rack is another domain", perRack(1), set("a1"), []string{"b1"}, true, ""},
		{"a node already loaded adds nothing", perRack(1), set("a1"), []string{"a1"}, true, ""},
		{"a unit that does not fit as a whole", perRack(2), set("a1"), []string{"a2", "a3"}, false, "take it to 3"},
		{"no topology label", perRack(5), set(), []string{"bare"}, false, "no rack label"},
		{"default draw fits", kw, set("a1"), []string{"a2"}, true, ""},
		{"annotated draw does not", kw, set("a1"), []string{"a3"}, false, "4 kW of burn-in load with a3, over its 3.5 kW"},
		{"an unreadable draw admits nothing", kw, set("bad"), []string{"a1"}, false, "not a non-negative number"},
		{"ungoverned node", ceiling("sel", func(s *burninv1alpha1.BurnInFacilityCeilingSpec) {
			s.NodeSelector = map[string]string{"rack": "r2"}
			s.MaxLoadedNodes = new(int32)
		}), set(), []string{"a1"}, true, ""},
		{"zero means nothing", ceiling("zero", func(s *burninv1alpha1.BurnInFacilityCeilingSpec) {
			s.MaxLoadedNodes = new(int32)
		}), set(), []string{"a1"}, false, "at most 0"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			ok, why := ceilingAdmits(c.c, nodes, c.loaded, c.candidates)
			if ok != c.admit {
				t.Fatalf("admitted = %v (%s), want %v", ok, why, c.admit)
			}
			if !strings.Contains(why, c.why) {
				t.Errorf("reason %q does not mention %q", why, c.why)
			}
		})
	}
}

// A ceiling holds a launch while ANOTHER run is loading the same rack, says why
// on the run, and admits it once that load is gone.
func TestFacilityCeilingHoldsALaunchAcrossRuns(t *testing.T) {
	max := int32(1)
	c := ceiling("rack-feed", func(s *burninv1alpha1.BurnInFacilityCeilingSpec) {
		s.TopologyKey = "rack"
		s.MaxLoadedNodes = &max
	})
	other := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Namespace: "other", Name: "other-pod",
			Labels: map[string]string{labelRun: "other", labelNode: "a"}},
		Spec:   corev1.PodSpec{NodeName: "a"},
		Status: corev1.PodStatus{Phase: corev1.PodRunning},
	}
	run := withNodeCap(newRun("r", "p", "b"), 1)
	h := newHarness(t, run, smokeTest("smoke"), profile("p", nil, false, testRef("smoke")),
		rackNode("a", "r1", ""), rackNode("b", "r1", ""), c, other)

	h.reconcile("r")
	res := h.reconcile("r")
	if n := len(h.allPods("r")); n != 0 {
		t.Fatalf("%d pods created on a rack already at its ceiling", n)
	}
	if len(h.cordonedNodes()) != 0 {
		t.Error("a held launch must not cordon anything")
	}
	if res.RequeueAfter <= 0 || res.RequeueAfter > waitingPollInterval {
		t.Errorf("RequeueAfter = %s, want at most %s while held", res.RequeueAfter, waitingPollInterval)
	}
	cond := apimeta.FindStatusCondition(h.run("r").Status.Conditions, conditionFacilityCeiling)
	if cond == nil || cond.Status != metav1.ConditionFalse || !strings.Contains(cond.Message, "rack-feed") {
		t.Fatalf("FacilityCeiling condition = %+v, want False naming the ceiling", cond)
	}

	other.Status.Phase = corev1.PodSucceeded
	if err := h.c.Status().Update(context.Background(), other); err != nil {
		t.Fatal(err)
	}
	h.reconcile("r")
	if _, ok := h.pods("r")["b"]; !ok {
		t.Fatal("the launch was not admitted once the rack had room")
	}
	cond = apimeta.FindStatusCondition(h.run("r").Status.Conditions, conditionFacilityCeiling)
	if cond == nil || cond.Status != metav1.ConditionTrue {
		t.Errorf("FacilityCeiling condition = %+v, want True once admitted", cond)
	}
}

// A node another run still HOLDS between two segments counts against the
// ceiling even though no pod is alive on it: the pause is not capacity.
func TestFacilityCeilingCountsANodeHeldBetweenSegments(t *testing.T) {
	max := int32(1)
	c := ceiling("rack-feed", func(s *burninv1alpha1.BurnInFacilityCeilingSpec) {
		s.TopologyKey = "rack"
		s.MaxLoadedNodes = &max
	})
	holder := newRun("holder", "p", "a")
	holder.Namespace = "other"
	holder.Status.Phase = burninv1alpha1.RunRunning
	holder.Status.Results = []burninv1alpha1.TestResult{{Name: "soak", Phase: burninv1alpha1.RunRunning,
		Nodes: []string{"a"}, Scope: burninv1alpha1.ScopeNode}}
	run := withNodeCap(newRun("r", "p", "b"), 1)
	h := newHarness(t, run, holder, smokeTest("smoke"), profile("p", nil, false, testRef("smoke")),
		rackNode("a", "r1", ""), rackNode("b", "r1", ""), c)
	h.reconcile("r")
	h.reconcile("r")
	if n := len(h.allPods("r")); n != 0 {
		t.Fatalf("%d pods created beside a soak paused between segments on a full rack", n)
	}
}

// A collective is admitted or held as ONE unit: a group that would take a rack
// past its ceiling creates no rank at all, not the ranks that happen to fit.
func TestFacilityCeilingHoldsAGroupAsAWhole(t *testing.T) {
	max := int32(2)
	c := ceiling("rack-feed", func(s *burninv1alpha1.BurnInFacilityCeilingSpec) {
		s.TopologyKey = "rack"
		s.MaxLoadedNodes = &max
	})
	h := newHarness(t, groupTest("nccl-group"), profile("p", nil, false, testRef("nccl-group")),
		groupRun("r", "p", "a", "b", "c"),
		rackNode("a", "r1", ""), rackNode("b", "r1", ""), rackNode("c", "r1", ""), c)
	h.reconcile("r")
	h.reconcile("r")
	if n := len(h.allPods("r")); n != 0 {
		t.Fatalf("%d rank pods created for a 3-node group under a 2-node ceiling", n)
	}
	if len(h.rendezvousServices("r")) != 0 {
		t.Error("a held group must not create its rendezvous Service either")
	}
	if cond := apimeta.FindStatusCondition(h.run("r").Status.Conditions, conditionFacilityCeiling); cond == nil ||
		cond.Status != metav1.ConditionFalse {
		t.Errorf("FacilityCeiling condition = %+v, want False", cond)
	}
}

// Held runs get room oldest first. The younger run is reconciled first once the
// rack frees up and would fit, but it waits behind the run held before it —
// otherwise whichever run happened to be reconciled next would win, and a unit
// needing more room than the next gap would lose every race forever.
func TestFacilityCeilingAdmitsHeldRunsOldestFirst(t *testing.T) {
	max := int32(1)
	c := ceiling("rack-feed", func(s *burninv1alpha1.BurnInFacilityCeilingSpec) {
		s.TopologyKey = "rack"
		s.MaxLoadedNodes = &max
	})
	other := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Namespace: "other", Name: "other-pod",
			Labels: map[string]string{labelRun: "other", labelNode: "a"}},
		Spec:   corev1.PodSpec{NodeName: "a"},
		Status: corev1.PodStatus{Phase: corev1.PodRunning},
	}
	h := newHarness(t, withNodeCap(newRun("old", "p", "b"), 1), withNodeCap(newRun("young", "p", "c"), 1),
		smokeTest("smoke"), profile("p", nil, false, testRef("smoke")),
		rackNode("a", "r1", ""), rackNode("b", "r1", ""), rackNode("c", "r1", ""), c, other)

	h.reconcile("old")
	h.reconcile("old")
	h.nowVal = h.nowVal.Add(time.Minute)
	h.reconcile("young")
	h.reconcile("young")
	for _, name := range []string{"old", "young"} {
		if since, held := waitingSince(h.run(name)); !held {
			t.Fatalf("%s is not recorded as held", name)
		} else if name == "young" && !since.After(mustSince(t, h.run("old"))) {
			t.Fatalf("young's wait start %s is not after old's", since)
		}
	}

	other.Status.Phase = corev1.PodSucceeded
	if err := h.c.Status().Update(context.Background(), other); err != nil {
		t.Fatal(err)
	}
	h.nowVal = h.nowVal.Add(time.Minute)
	h.reconcile("young")
	if n := len(h.allPods("young")); n != 0 {
		t.Fatalf("the younger held run took the room first (%d pods)", n)
	}
	cond := apimeta.FindStatusCondition(h.run("young").Status.Conditions, conditionFacilityCeiling)
	if cond == nil || !strings.Contains(cond.Message, "burnin/old") {
		t.Fatalf("young's condition = %+v, want it to name the run it waits behind", cond)
	}
	h.reconcile("old")
	if _, ok := h.pods("old")["b"]; !ok {
		t.Fatal("the oldest held run was not admitted when the rack had room")
	}
	h.reconcile("young")
	if n := len(h.allPods("young")); n != 0 {
		t.Fatalf("young launched past the ceiling (%d pods)", n)
	}
}

func mustSince(t *testing.T, run *burninv1alpha1.BurnInRun) time.Time {
	t.Helper()
	since, ok := waitingSince(run)
	if !ok {
		t.Fatalf("%s is not held", run.Name)
	}
	return since
}

// A run waiting for room in ANOTHER domain does not hold this one up, and
// neither does a run that started waiting later, nor a suspended one.
func TestOlderWaiterClaimsOnlyItsOwnDomains(t *testing.T) {
	max := int32(1)
	c := *ceiling("rack-feed", func(s *burninv1alpha1.BurnInFacilityCeilingSpec) {
		s.TopologyKey = "rack"
		s.MaxLoadedNodes = &max
	})
	nodes := map[string]*corev1.Node{"a": rackNode("a", "r1", ""), "b": rackNode("b", "r1", ""),
		"x": rackNode("x", "r2", "")}
	t0 := time.Unix(1750000000, 0).UTC()
	held := func(name string, since time.Time, targets ...string) burninv1alpha1.BurnInRun {
		r := newRun(name, "p", targets...)
		r.Status.Phase = burninv1alpha1.RunRunning
		apimeta.SetStatusCondition(&r.Status.Conditions, metav1.Condition{Type: conditionFacilityCeiling,
			Status: metav1.ConditionFalse, Reason: "Waiting", LastTransitionTime: metav1.NewTime(since)})
		p, err := buildPlan(profile("p", nil, false, testRef("smoke")),
			[]plannedTest{{Name: "smoke", Spec: smokeTest("smoke").Spec}}, targets, 1, false)
		if err != nil {
			t.Fatal(err)
		}
		if err := pinPlan(r, p); err != nil {
			t.Fatal(err)
		}
		return *r
	}
	me := held("me", t0.Add(time.Minute), "a")
	cases := []struct {
		name   string
		waiter burninv1alpha1.BurnInRun
		blocks bool
	}{
		{"older, same rack", held("w", t0, "b"), true},
		{"older, other rack", held("w", t0, "x"), false},
		{"younger, same rack", held("w", t0.Add(time.Hour), "b"), false},
		{"older, suspended", func() burninv1alpha1.BurnInRun {
			w := held("w", t0, "b")
			w.Spec.Suspend = boolp(true)
			return w
		}(), false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			why := olderWaiter(&me, []burninv1alpha1.BurnInRun{me, tc.waiter},
				[]burninv1alpha1.BurnInFacilityCeiling{c}, nodes, map[string]bool{}, []string{"a"}, t0.Add(2*time.Hour))
			if (why != "") != tc.blocks {
				t.Errorf("blocked = %q, want blocking=%v", why, tc.blocks)
			}
		})
	}
}
