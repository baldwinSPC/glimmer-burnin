package envtest

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	burninv1alpha1 "github.com/baldwinSPC/glimmer-burnin/api/v1alpha1"
)

// Waiting for facility headroom, and a ramp counted over a whole power domain,
// against a real apiserver. Both decide from OTHER runs' durable state — the
// uncached run list for the BurnInPolicy queue, other runs' loaded-since stamps
// on Nodes for the ramp — which is what this tier can see and a fake client
// cannot.

// facilityPolicy creates the cluster's one BurnInPolicy for the length of a
// test: ns may target the nodes carrying label=value, each drawing 1000W, and
// the room's budget is budget plus slack for whatever runs earlier tests in
// this package left behind (every other node is counted at 1W). The slack is
// under one node's draw, so "fits" and "does not fit" are decided by this
// test's own runs alone.
func facilityPolicy(t *testing.T, ns, label, value string, budget int64) {
	t.Helper()
	const slack = 400
	p := &burninv1alpha1.BurnInPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: burninv1alpha1.BurnInPolicyName},
		Spec: burninv1alpha1.BurnInPolicySpec{
			Namespaces: []burninv1alpha1.NamespacePolicy{{
				Namespace:    ns,
				NodeSelector: metav1.LabelSelector{MatchLabels: map[string]string{label: value}},
			}},
			Facility: &burninv1alpha1.FacilityPolicy{
				MaxPowerWatts:  int64p(budget + slack),
				NodePowerWatts: int64p(1),
				NodePower: []burninv1alpha1.NodePowerRule{{
					NodeSelector: metav1.LabelSelector{MatchLabels: map[string]string{label: value}},
					Watts:        1000,
				}},
			},
		},
	}
	if err := admin.Create(context.Background(), p); err != nil {
		t.Fatalf("create BurnInPolicy: %v", err)
	}
	t.Cleanup(func() { _ = admin.Delete(context.Background(), p) })
}

func assertWaitingForHeadroom(t *testing.T, d *driver, name string) {
	t.Helper()
	run := getRun(t, d.ns, name)
	if run.Status.Phase != burninv1alpha1.RunPending {
		t.Fatalf("%s phase = %q, want Pending while waiting for headroom: %s", name, run.Status.Phase, summarise(run))
	}
	c := admitted(run)
	if c == nil || c.Status != metav1.ConditionFalse || c.Reason != burninv1alpha1.ReasonQueued ||
		!strings.Contains(c.Message, "facility headroom") {
		t.Fatalf("%s Admitted = %+v, want False/Queued for facility headroom", name, c)
	}
	if n := len(d.pods(name)); n != 0 || run.Status.StartedAt != nil || len(run.Status.CordonedNodes) != 0 {
		t.Fatalf("%s holds something while queued: pods=%d startedAt=%v cordoned=%v",
			name, n, run.Status.StartedAt, run.Status.CordonedNodes)
	}
}

// Under spec.admission Queue a run over the BurnInPolicy facility budget waits
// rather than being refused, a later run that would fit on its own waits
// behind it rather than overtaking it, and both are admitted in arrival order
// as load comes down.
func TestAFacilityBreachQueuesAndIsAdmittedInOrder(t *testing.T) {
	ns := newNamespace(t)
	pool := fmt.Sprintf("pool-%d", uniq.Add(1))
	const poolKey = "envtest.burnin.glimmer.ai/pool"
	var nodes []string
	for _, s := range []string{"fq-a", "fq-b", "fq-c", "fq-d"} {
		n := nodeName(t, s)
		newNode(t, n)
		node := getNode(t, n)
		node.Labels[poolKey] = pool
		if err := admin.Update(context.Background(), node); err != nil {
			t.Fatalf("label node %s: %v", n, err)
		}
		nodes = append(nodes, n)
	}
	// Room for 2500W of this test's nodes: the holder (1000W) plus the wide
	// run (2000W) does not fit, and neither does the holder, the wide run and
	// the narrow one; the holder plus the narrow run alone would.
	facilityPolicy(t, ns, poolKey, pool, 2500)

	queue := func(r *burninv1alpha1.BurnInRun) { r.Spec.Admission = burninv1alpha1.AdmissionQueue }
	create(t,
		customTest(ns, "hold", func(bt *burninv1alpha1.BurnInTest) { bt.Spec.DurationSeconds = 3600 }),
		customTest(ns, "smoke", nil),
		profile(ns, "holding", nil, burninv1alpha1.ProfileTest{TestRef: "hold"}),
		profile(ns, "quick", nil, burninv1alpha1.ProfileTest{TestRef: "smoke"}),
		runFor(ns, "first", "holding", nodes[:1], nil),
	)
	d := newDriver(t, ns)
	d.reconcilerOver(admin)
	d.script("hold", script{linger: true})
	d.script("smoke", script{stdout: "miscompares=0\n"})
	holdNode(t, d, "first")

	create(t, runFor(ns, "wide", "quick", nodes[1:3], func(r *burninv1alpha1.BurnInRun) {
		queue(r)
		r.Spec.MaxConcurrentNodes = int32p(2)
	}))
	res, err := d.reconcile("wide")
	if err != nil {
		t.Fatalf("reconcile wide: %v", err)
	}
	if res.RequeueAfter <= 0 {
		t.Error("a run waiting for headroom did not ask to be woken again; nothing else will move it")
	}
	reconcileN(t, d, "wide", 2)
	assertWaitingForHeadroom(t, d, "wide")

	// Creation timestamps have one-second granularity: a later second makes the
	// narrow run's place a fact about arrival.
	time.Sleep(1100 * time.Millisecond)
	create(t, runFor(ns, "narrow", "quick", nodes[3:], queue))
	reconcileN(t, d, "narrow", 3)
	assertWaitingForHeadroom(t, d, "narrow")
	if w, n := getRun(t, ns, "wide").Status.QueuePosition, getRun(t, ns, "narrow").Status.QueuePosition; n <= w {
		t.Errorf("narrow queuePosition %d is not behind wide's %d", n, w)
	}

	// The holder finishes. The later run, reconciled first, still waits.
	d.script("hold", script{stdout: "miscompares=0\n"})
	if first := d.run("first", 10); !isTerminalPhase(first.Status.Phase) {
		t.Fatalf("first did not finish: %s", summarise(first))
	}
	reconcileN(t, d, "narrow", 2)
	assertWaitingForHeadroom(t, d, "narrow")

	wide := d.run("wide", 20)
	if wide.Status.Phase != burninv1alpha1.RunPassed {
		t.Fatalf("wide phase = %q, want Passed once headroom freed: %s", wide.Status.Phase, summarise(wide))
	}
	if c := admitted(wide); c == nil || c.Status != metav1.ConditionTrue {
		t.Errorf("wide Admitted = %+v, want True", c)
	}
	narrow := d.run("narrow", 20)
	if narrow.Status.Phase != burninv1alpha1.RunPassed {
		t.Fatalf("narrow phase = %q, want Passed after wide: %s", narrow.Status.Phase, summarise(narrow))
	}
	assertFullyReleased(t, narrow, nodes[3])
}

// Without Queue the same breach is still refused, as it always was.
func TestAFacilityBreachIsRefusedWithoutQueue(t *testing.T) {
	ns := newNamespace(t)
	pool := fmt.Sprintf("pool-%d", uniq.Add(1))
	const poolKey = "envtest.burnin.glimmer.ai/pool"
	a, b := nodeName(t, "fr-a"), nodeName(t, "fr-b")
	for _, n := range []string{a, b} {
		newNode(t, n)
		node := getNode(t, n)
		node.Labels[poolKey] = pool
		if err := admin.Update(context.Background(), node); err != nil {
			t.Fatalf("label node %s: %v", n, err)
		}
	}
	facilityPolicy(t, ns, poolKey, pool, 1000)
	create(t,
		customTest(ns, "hold", func(bt *burninv1alpha1.BurnInTest) { bt.Spec.DurationSeconds = 3600 }),
		profile(ns, "holding", nil, burninv1alpha1.ProfileTest{TestRef: "hold"}),
		runFor(ns, "first", "holding", []string{a}, nil),
	)
	d := newDriver(t, ns)
	d.reconcilerOver(admin)
	d.script("", script{linger: true})
	holdNode(t, d, "first")
	create(t, runFor(ns, "second", "holding", []string{b}, nil))
	reconcileN(t, d, "second", 2)
	run := getRun(t, ns, "second")
	if c := admitted(run); run.Status.Phase != burninv1alpha1.RunError || c == nil ||
		c.Reason != burninv1alpha1.ReasonFacilityCeiling {
		t.Fatalf("second = %q, Admitted %+v; want Error/FacilityCeilingReached", run.Status.Phase, c)
	}
}

// Two racks in one row, each ramping one node per five minutes on its own: the
// row's ceiling ramp of one node per five minutes holds the second rack's step
// until the first rack's has aged out, though neither rack's own ramp would.
func TestRackRampsAreCountedTogetherAgainstTheCeilingRamp(t *testing.T) {
	ns := newNamespace(t)
	row := fmt.Sprintf("row-%d", uniq.Add(1))
	const rowKey = "envtest.burnin.glimmer.ai/row"
	a, b := nodeName(t, "jr-a"), nodeName(t, "jr-b")
	for n, rack := range map[string]string{a: uniqueRack(t), b: uniqueRack(t)} {
		newRackNode(t, n, rack, 0)
		node := getNode(t, n)
		node.Labels[rowKey] = row
		if err := admin.Update(context.Background(), node); err != nil {
			t.Fatalf("label node %s: %v", n, err)
		}
	}
	newCeiling(t, row, burninv1alpha1.BurnInFacilityCeilingSpec{
		NodeSelector:        map[string]string{rowKey: row},
		TopologyKey:         rowKey,
		RampNodesPer:        int32p(1),
		RampIntervalSeconds: int32p(300),
	})

	rackRamp := func(r *burninv1alpha1.BurnInRun) {
		r.Spec.Racks = &burninv1alpha1.RackPolicy{
			TopologyKey: rackKey, RampNodesPer: int32p(1), RampIntervalSeconds: int32p(300),
		}
	}
	create(t,
		customTest(ns, "hold", func(bt *burninv1alpha1.BurnInTest) { bt.Spec.DurationSeconds = 3600 }),
		customTest(ns, "smoke", nil),
		profile(ns, "holding", nil, burninv1alpha1.ProfileTest{TestRef: "hold"}),
		profile(ns, "quick", nil, burninv1alpha1.ProfileTest{TestRef: "smoke"}),
		runFor(ns, "first", "holding", []string{a}, rackRamp),
		runFor(ns, "second", "quick", []string{b}, rackRamp),
	)
	d := newDriver(t, ns)
	d.reconcilerOver(admin)
	d.script("hold", script{linger: true})
	d.script("smoke", script{stdout: "miscompares=0\n"})
	holdNode(t, d, "first")
	if v := getNode(t, a).Annotations[burninv1alpha1.AnnotationLoadedSince]; v == "" {
		t.Fatalf("node %s is held with no %s stamp", a, burninv1alpha1.AnnotationLoadedSince)
	}

	for i := 0; i < 4; i++ {
		if _, err := d.reconcile("second"); err != nil {
			t.Fatalf("reconcile second %d: %v", i, err)
		}
		d.playKubelet("second")
	}
	second := getRun(t, ns, "second")
	if n := len(d.pods("second")); n != 0 || getNode(t, b).Spec.Unschedulable {
		t.Fatalf("second loaded %s inside the row's ramp interval (pods=%d)", b, n)
	}
	if c := apimeta.FindStatusCondition(second.Status.Conditions, burninv1alpha1.ConditionRackCapacity); c != nil &&
		c.Status == metav1.ConditionFalse {
		t.Errorf("RackCapacity = %+v; the second rack's own ramp had room, only the row's did not", c)
	}
	c := apimeta.FindStatusCondition(second.Status.Conditions, "FacilityCeiling")
	if c == nil || c.Status != metav1.ConditionFalse || !strings.Contains(c.Message, rowKey+"="+row) ||
		!strings.Contains(c.Message, "ramps at most 1") {
		t.Fatalf("FacilityCeiling = %+v, want False naming the row's ramp", c)
	}

	// The first run is still at load; only time lets the row's next step through.
	d.advanceClock(5*time.Minute + time.Second)
	second = d.run("second", 20)
	if second.Status.Phase != burninv1alpha1.RunPassed {
		t.Fatalf("second phase = %q, want Passed once the row's step aged out: %s", second.Status.Phase, summarise(second))
	}
	assertFullyReleased(t, second, b)
	if getRun(t, ns, "first").Status.Phase != burninv1alpha1.RunRunning {
		t.Error("the ramp touched the run already at load")
	}
}
