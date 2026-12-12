package envtest

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"

	burninv1alpha1 "github.com/baldwinSPC/glimmer-burnin/api/v1alpha1"
	"github.com/baldwinSPC/glimmer-burnin/internal/controller"
)

// Queueing and rack limits, against a real apiserver.
//
// Both read OTHER runs' state to decide what this run may do — the admission
// list for the queue, other runs' cordon stamps on Nodes for a rack — and both
// therefore depend on reads that bypass the cache and on what is durable,
// which is the tier this package exists for.

// rackKey is a label key no real cluster uses, so the rack gate in these tests
// can never count a node another test created.
const rackKey = "envtest.burnin.glimmer.ai/rack"

// newRackNode creates a node in a rack, optionally declaring its draw.
func newRackNode(t *testing.T, name, rack string, watts int64) {
	t.Helper()
	newNode(t, name)
	node := getNode(t, name)
	node.Labels[rackKey] = rack
	if watts > 0 {
		node.Annotations = map[string]string{burninv1alpha1.AnnotationNodePowerWattsKey(): fmt.Sprint(watts)}
	}
	if err := admin.Update(context.Background(), node); err != nil {
		t.Fatalf("label node %s: %v", name, err)
	}
}

func uniqueRack(t *testing.T) string {
	t.Helper()
	return fmt.Sprintf("rack-%d", uniq.Add(1))
}

func admitted(run *burninv1alpha1.BurnInRun) *metav1.Condition {
	return apimeta.FindStatusCondition(run.Status.Conditions, burninv1alpha1.ConditionRunAdmitted)
}

// holdNode drives a run until it is Running with a lingering pod on its node.
func holdNode(t *testing.T, d *driver, name string) {
	t.Helper()
	for i := 0; i < 6; i++ {
		if _, err := d.reconcile(name); err != nil {
			t.Fatalf("reconcile %s %d: %v", name, i, err)
		}
		d.playKubelet(name)
	}
	if got := getRun(t, d.ns, name).Status.Phase; got != burninv1alpha1.RunRunning {
		t.Fatalf("%s phase = %q, want Running", name, got)
	}
	if n := len(d.pods(name)); n != 1 {
		t.Fatalf("%s has %d pods, want 1", name, n)
	}
}

func reconcileN(t *testing.T, d *driver, name string, n int) {
	t.Helper()
	for i := 0; i < n; i++ {
		if _, err := d.reconcile(name); err != nil {
			t.Fatalf("reconcile %s %d: %v", name, i, err)
		}
	}
}

func assertQueued(t *testing.T, ns, name string, position int32, blocker string) {
	t.Helper()
	run := getRun(t, ns, name)
	if run.Status.Phase != burninv1alpha1.RunPending {
		t.Fatalf("%s phase = %q, want Pending while queued: %s", name, run.Status.Phase, summarise(run))
	}
	if run.Status.QueuePosition != position {
		t.Errorf("%s queuePosition = %d, want %d", name, run.Status.QueuePosition, position)
	}
	c := admitted(run)
	if c == nil || c.Status != metav1.ConditionFalse || c.Reason != burninv1alpha1.ReasonQueued {
		t.Fatalf("%s Admitted = %+v, want False/Queued", name, c)
	}
	if !strings.Contains(c.Message, blocker) {
		t.Errorf("%s Admitted message %q does not name %s", name, c.Message, blocker)
	}
	if run.Status.StartedAt != nil || len(run.Status.CordonedNodes) != 0 || len(run.Status.Results) != 0 {
		t.Errorf("%s holds something while queued: startedAt=%v cordoned=%v results=%s",
			name, run.Status.StartedAt, run.Status.CordonedNodes, summarise(run))
	}
}

// A run with admission Queue that finds its node held waits, visibly, and is
// admitted first-come first-served once the holder finishes: the older of two
// queued runs goes first however the reconciles happen to be ordered.
func TestAQueuedRunWaitsItsTurnAndIsAdmittedInOrder(t *testing.T) {
	ns := newNamespace(t)
	node := nodeName(t, "queue")
	newNode(t, node)

	queue := func(r *burninv1alpha1.BurnInRun) { r.Spec.Admission = burninv1alpha1.AdmissionQueue }
	create(t,
		customTest(ns, "hold", func(bt *burninv1alpha1.BurnInTest) { bt.Spec.DurationSeconds = 3600 }),
		customTest(ns, "smoke", nil),
		profile(ns, "holding", nil, burninv1alpha1.ProfileTest{TestRef: "hold"}),
		profile(ns, "quick", nil, burninv1alpha1.ProfileTest{TestRef: "smoke"}),
		runFor(ns, "first", "holding", []string{node}, nil),
	)
	d := newDriver(t, ns)
	d.reconcilerOver(admin)
	d.script("hold", script{linger: true})
	d.script("smoke", script{stdout: "miscompares=0\n"})
	holdNode(t, d, "first")

	create(t, runFor(ns, "second", "quick", []string{node}, queue))
	res, err := d.reconcile("second")
	if err != nil {
		t.Fatalf("reconcile second: %v", err)
	}
	if res.RequeueAfter <= 0 {
		t.Error("a queued run did not ask to be woken again; nothing else will move the queue")
	}
	reconcileN(t, d, "second", 2)
	assertQueued(t, ns, "second", 1, ns+"/first")

	// Creation timestamps have one-second granularity and UID breaks a tie,
	// so the third run is created in a later second to make its place in the
	// queue a fact about arrival rather than about UIDs.
	time.Sleep(1100 * time.Millisecond)
	create(t, runFor(ns, "third", "quick", []string{node}, queue))
	reconcileN(t, d, "third", 2)
	assertQueued(t, ns, "third", 2, ns+"/first")
	if n := len(d.pods("second")) + len(d.pods("third")); n != 0 {
		t.Fatalf("queued runs created %d pod(s)", n)
	}

	// The holder finishes.
	d.script("hold", script{stdout: "miscompares=0\n"})
	if first := d.run("first", 10); !isTerminalPhase(first.Status.Phase) {
		t.Fatalf("first did not finish: %s", summarise(first))
	}

	// The YOUNGER run is reconciled first and must still wait: the queue is
	// arrival order, not whoever the work queue happens to hand out next.
	reconcileN(t, d, "third", 2)
	assertQueued(t, ns, "third", 1, ns+"/second")

	second := d.run("second", 20)
	if second.Status.Phase != burninv1alpha1.RunPassed {
		t.Fatalf("second phase = %q, want Passed: %s", second.Status.Phase, summarise(second))
	}
	if c := admitted(second); c == nil || c.Status != metav1.ConditionTrue {
		t.Errorf("second Admitted = %+v, want True once admitted", c)
	}
	if second.Status.QueuePosition != 0 {
		t.Errorf("second queuePosition = %d after admission, want 0", second.Status.QueuePosition)
	}

	third := d.run("third", 20)
	if third.Status.Phase != burninv1alpha1.RunPassed {
		t.Fatalf("third phase = %q, want Passed: %s", third.Status.Phase, summarise(third))
	}
	assertFullyReleased(t, third, node)
}

// A queue is bounded: past startingDeadlineSeconds a queued run is refused
// exactly as Refuse would have refused it, and a queued run can be cancelled
// without ever being admitted.
func TestAQueuedRunIsRefusedAtItsDeadlineAndCanBeCancelled(t *testing.T) {
	ns := newNamespace(t)
	node := nodeName(t, "deadline")
	newNode(t, node)

	create(t,
		customTest(ns, "hold", func(bt *burninv1alpha1.BurnInTest) { bt.Spec.DurationSeconds = 3600 }),
		profile(ns, "holding", nil, burninv1alpha1.ProfileTest{TestRef: "hold"}),
		runFor(ns, "first", "holding", []string{node}, nil),
	)
	d := newDriver(t, ns)
	d.reconcilerOver(admin)
	d.script("", script{linger: true})
	holdNode(t, d, "first")

	create(t,
		runFor(ns, "patient", "holding", []string{node}, func(r *burninv1alpha1.BurnInRun) {
			r.Spec.Admission = burninv1alpha1.AdmissionQueue
			r.Spec.StartingDeadlineSeconds = int32p(60)
		}),
	)
	res, err := d.reconcile("patient")
	if err != nil {
		t.Fatalf("reconcile patient: %v", err)
	}
	if res.RequeueAfter <= 0 || res.RequeueAfter > 60*time.Second {
		t.Errorf("RequeueAfter = %v, want a wake no later than the 60s deadline", res.RequeueAfter)
	}
	assertQueued(t, ns, "patient", 1, ns+"/first")

	d.advanceClock(2 * time.Minute)
	patient := d.run("patient", 4)
	if patient.Status.Phase != burninv1alpha1.RunError {
		t.Fatalf("patient phase = %q, want Error past its starting deadline", patient.Status.Phase)
	}
	if c := admitted(patient); c == nil || c.Reason != burninv1alpha1.ReasonStartingDeadlineExceeded {
		t.Errorf("Admitted = %+v, want reason %s", c, burninv1alpha1.ReasonStartingDeadlineExceeded)
	}
	if len(patient.Status.Results) != 1 || patient.Status.Results[0].Name != burninv1alpha1.SyntheticResultAdmission ||
		!strings.Contains(patient.Status.Results[0].Message, "startingDeadlineSeconds") {
		t.Errorf("results = %s, want the synthetic admission result naming the deadline", summarise(patient))
	}

	create(t, runFor(ns, "cancelled", "holding", []string{node}, func(r *burninv1alpha1.BurnInRun) {
		r.Spec.Admission = burninv1alpha1.AdmissionQueue
	}))
	reconcileN(t, d, "cancelled", 1)
	assertQueued(t, ns, "cancelled", 1, ns+"/first")
	run := getRun(t, ns, "cancelled")
	run.Spec.Cancel = boolp(true)
	if err := admin.Update(context.Background(), run); err != nil {
		t.Fatalf("cancel: %v", err)
	}
	cancelled := d.run("cancelled", 4)
	if cancelled.Status.Phase != burninv1alpha1.RunCancelled {
		t.Fatalf("cancelled phase = %q, want Cancelled", cancelled.Status.Phase)
	}
	if n := len(d.pods("patient")) + len(d.pods("cancelled")); n != 0 {
		t.Errorf("runs that never left the queue created %d pod(s)", n)
	}
	if got := getRun(t, ns, "first").Status.Phase; got != burninv1alpha1.RunRunning {
		t.Errorf("the holder's phase is %q; leaving the queue must not touch it", got)
	}
}

// The per-rack cap is counted across RUNS. Two runs on different nodes never
// conflict at admission, so before rack limits both would be at full power in
// one rack at once; with the operator's --max-concurrent-nodes-per-rack 1 the
// second waits — Running, holding nothing, saying which rack — until the first
// lets go.
func TestTheRackCapIsCountedAcrossRuns(t *testing.T) {
	ns := newNamespace(t)
	rack := uniqueRack(t)
	a, b := nodeName(t, "rack-a"), nodeName(t, "rack-b")
	newRackNode(t, a, rack, 0)
	newRackNode(t, b, rack, 0)

	create(t,
		customTest(ns, "hold", func(bt *burninv1alpha1.BurnInTest) { bt.Spec.DurationSeconds = 3600 }),
		customTest(ns, "smoke", nil),
		profile(ns, "holding", nil, burninv1alpha1.ProfileTest{TestRef: "hold"}),
		profile(ns, "quick", nil, burninv1alpha1.ProfileTest{TestRef: "smoke"}),
		runFor(ns, "first", "holding", []string{a}, nil),
		runFor(ns, "second", "quick", []string{b}, nil),
	)
	d := newDriver(t, ns)
	d.reconcilerOver(admin)
	d.r.Racks = controller.RackDefaults{TopologyKey: rackKey, MaxConcurrentNodesPerRack: 1}
	d.script("hold", script{linger: true})
	d.script("smoke", script{stdout: "miscompares=0\n"})
	holdNode(t, d, "first")

	var res ctrl.Result
	for i := 0; i < 5; i++ {
		var err error
		if res, err = d.reconcile("second"); err != nil {
			t.Fatalf("reconcile second %d: %v", i, err)
		}
		d.playKubelet("second")
	}
	second := getRun(t, ns, "second")
	if second.Status.Phase != burninv1alpha1.RunRunning {
		t.Fatalf("second phase = %q, want Running (admitted: no node overlap)", second.Status.Phase)
	}
	if n := len(d.pods("second")); n != 0 {
		t.Fatalf("second created %d pod(s) in a rack already at its 1-node limit", n)
	}
	if getNode(t, b).Spec.Unschedulable {
		t.Error("second cordoned a node it may not load yet")
	}
	c := apimeta.FindStatusCondition(second.Status.Conditions, burninv1alpha1.ConditionRackCapacity)
	if c == nil || c.Status != metav1.ConditionFalse || c.Reason != burninv1alpha1.ReasonRackSaturated ||
		!strings.Contains(c.Message, rackKey+"="+rack) {
		t.Errorf("RackCapacity = %+v, want False/RackSaturated naming %s=%s", c, rackKey, rack)
	}
	if res.RequeueAfter <= 0 || res.RequeueAfter > time.Minute {
		t.Errorf("RequeueAfter = %v while waiting on another run's rack load, want the short poll", res.RequeueAfter)
	}

	d.script("hold", script{stdout: "miscompares=0\n"})
	d.run("first", 10)

	second = d.run("second", 20)
	if second.Status.Phase != burninv1alpha1.RunPassed {
		t.Fatalf("second phase = %q, want Passed once the rack freed: %s", second.Status.Phase, summarise(second))
	}
	if c := apimeta.FindStatusCondition(second.Status.Conditions, burninv1alpha1.ConditionRackCapacity); c == nil ||
		c.Status != metav1.ConditionTrue {
		t.Errorf("RackCapacity = %+v after the rack freed, want True", c)
	}
	assertFullyReleased(t, second, b)
}

// A power budget holds a run below its own maxConcurrentNodes when the rack
// cannot carry the draw, and a target whose draw nobody has stated is refused
// at start rather than guessed at.
func TestARackPowerBudgetBoundsTheWaveAndFailsClosed(t *testing.T) {
	ns := newNamespace(t)
	rack := uniqueRack(t)
	a, b, c := nodeName(t, "pw-a"), nodeName(t, "pw-b"), nodeName(t, "pw-c")
	newRackNode(t, a, rack, 600)
	newRackNode(t, b, rack, 600)
	newRackNode(t, c, rack, 0)

	budget := func(r *burninv1alpha1.BurnInRun) {
		r.Spec.MaxConcurrentNodes = int32p(2)
		w := int64(1000)
		r.Spec.Racks = &burninv1alpha1.RackPolicy{TopologyKey: rackKey, PowerBudgetWatts: &w}
	}
	create(t,
		customTest(ns, "smoke", nil),
		profile(ns, "quick", nil, burninv1alpha1.ProfileTest{TestRef: "smoke"}),
		runFor(ns, "budgeted", "quick", []string{a, b}, budget),
		runFor(ns, "unknown", "quick", []string{c}, budget),
	)
	d := newDriver(t, ns)
	d.reconcilerOver(admin)
	d.script("", script{stdout: "miscompares=0\n"})

	most := 0
	for i := 0; i < 40; i++ {
		if _, err := d.reconcile("budgeted"); err != nil {
			t.Fatalf("reconcile %d: %v", i, err)
		}
		if n := countCordoned(t, a, b); n > most {
			most = n
		}
		if isTerminalPhase(getRun(t, ns, "budgeted").Status.Phase) {
			break
		}
		d.playKubelet("budgeted")
	}
	if most != 1 {
		t.Errorf("%d nodes were loaded at once; two 600W nodes do not fit a 1000W rack budget", most)
	}
	run := d.run("budgeted", 10)
	if run.Status.Phase != burninv1alpha1.RunPassed {
		t.Fatalf("budgeted phase = %q, want Passed: %s", run.Status.Phase, summarise(run))
	}
	assertFullyReleased(t, run, a, b)

	unknown := d.run("unknown", 4)
	if unknown.Status.Phase != burninv1alpha1.RunError {
		t.Fatalf("unknown phase = %q, want Error for a node with no stated draw", unknown.Status.Phase)
	}
	if !strings.Contains(resultMessages(unknown), burninv1alpha1.AnnotationNodePowerWattsKey()) {
		t.Errorf("results = %s, want the refusal to name the missing annotation", summarise(unknown))
	}
	if len(d.pods("unknown")) != 0 || getNode(t, c).Spec.Unschedulable {
		t.Error("a run refused at start touched its node")
	}
}

// target.rack selects every node in the rack, and nothing outside it.
func TestTargetRackSelectsTheRacksNodes(t *testing.T) {
	ns := newNamespace(t)
	rack, other := uniqueRack(t), uniqueRack(t)
	a, b, c := nodeName(t, "in-a"), nodeName(t, "in-b"), nodeName(t, "out-c")
	newRackNode(t, a, rack, 0)
	newRackNode(t, b, rack, 0)
	newRackNode(t, c, other, 0)

	create(t,
		customTest(ns, "smoke", nil),
		profile(ns, "quick", nil, burninv1alpha1.ProfileTest{TestRef: "smoke"}),
		runFor(ns, "rack", "quick", nil, func(r *burninv1alpha1.BurnInRun) {
			r.Spec.Target = burninv1alpha1.TargetSelector{Rack: rack}
			r.Spec.Racks = &burninv1alpha1.RackPolicy{TopologyKey: rackKey}
			r.Spec.MaxConcurrentNodes = int32p(2)
		}),
	)
	d := newDriver(t, ns)
	d.reconcilerOver(admin)
	d.script("", script{stdout: "miscompares=0\n"})

	run := d.run("rack", 20)
	if run.Status.Phase != burninv1alpha1.RunPassed {
		t.Fatalf("phase = %q, want Passed: %s", run.Status.Phase, summarise(run))
	}
	var tested []string
	for _, res := range run.Status.Results {
		tested = append(tested, res.Nodes...)
	}
	sort.Strings(tested)
	want := []string{a, b}
	sort.Strings(want)
	if strings.Join(tested, ",") != strings.Join(want, ",") {
		t.Errorf("tested %v, want exactly the rack's nodes %v", tested, want)
	}
}

// A Pair whose two nodes share a rack with a 1-node limit could never start;
// it is refused at start instead of waiting forever with a condition that
// looks like patience.
func TestAPairThatCanNeverFitItsRackIsRefusedAtStart(t *testing.T) {
	ns := newNamespace(t)
	rack := uniqueRack(t)
	a, b := nodeName(t, "pair-a"), nodeName(t, "pair-b")
	newRackNode(t, a, rack, 0)
	newRackNode(t, b, rack, 0)

	create(t,
		customTest(ns, "link", func(bt *burninv1alpha1.BurnInTest) { bt.Spec.Scope = burninv1alpha1.ScopePair }),
		profile(ns, "pair", nil, burninv1alpha1.ProfileTest{TestRef: "link"}),
		runFor(ns, "pair", "pair", []string{a, b}, func(r *burninv1alpha1.BurnInRun) {
			r.Spec.MaxConcurrentNodes = int32p(2)
			one := int32(1)
			r.Spec.Racks = &burninv1alpha1.RackPolicy{TopologyKey: rackKey, MaxConcurrentNodesPerRack: &one}
		}),
	)
	d := newDriver(t, ns)
	d.reconcilerOver(admin)

	run := d.run("pair", 4)
	if run.Status.Phase != burninv1alpha1.RunError {
		t.Fatalf("phase = %q, want Error", run.Status.Phase)
	}
	if !strings.Contains(resultMessages(run), "could never start") {
		t.Errorf("results = %s, want the refusal to say why", summarise(run))
	}
	if len(d.pods("pair")) != 0 {
		t.Error("a refused pair created pods")
	}
}

// Every launch site asks the run's own wave (its cap and spec.racks) and then
// the facility ceilings, and launches only when BOTH allow it. Each case fills
// one gate and leaves the other free, and the lower of the two node caps is
// the most that are ever loaded at once.
func TestARunIsAdmittedOnlyWhenBothTheCeilingAndItsRackLimitsAllow(t *testing.T) {
	cases := []struct {
		name          string
		ceiling       int32 // BurnInFacilityCeiling maxLoadedNodes on the rack
		rack          int32 // spec.racks.maxConcurrentNodesPerRack
		wantWaitOn    string
		wantMaxAtOnce int
	}{
		{"the ceiling full, rack limits free", 1, 3, "FacilityCeiling", 1},
		{"rack limits full, the ceiling free", 3, 1, burninv1alpha1.ConditionRackCapacity, 1},
		{"the lower of the two caps wins", 2, 1, burninv1alpha1.ConditionRackCapacity, 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ns := newNamespace(t)
			rack := uniqueRack(t)
			nodes := []string{nodeName(t, "both-a"), nodeName(t, "both-b"), nodeName(t, "both-c")}
			for _, n := range nodes {
				newRackNode(t, n, rack, 0)
			}
			ceiling := tc.ceiling
			newCeiling(t, rack, burninv1alpha1.BurnInFacilityCeilingSpec{
				NodeSelector:   map[string]string{rackKey: rack},
				TopologyKey:    rackKey,
				MaxLoadedNodes: &ceiling,
			})
			perRack := tc.rack
			create(t,
				customTest(ns, "smoke", nil),
				profile(ns, "quick", nil, burninv1alpha1.ProfileTest{TestRef: "smoke"}),
				runFor(ns, "run", "quick", nodes, func(r *burninv1alpha1.BurnInRun) {
					r.Spec.MaxConcurrentNodes = int32p(3)
					r.Spec.Racks = &burninv1alpha1.RackPolicy{TopologyKey: rackKey, MaxConcurrentNodesPerRack: &perRack}
				}),
			)
			d := newDriver(t, ns)
			d.reconcilerOver(admin)
			d.script("smoke", script{stdout: "miscompares=0\n"})

			maxAtOnce, waited := 0, false
			var run *burninv1alpha1.BurnInRun
			for i := 0; i < 60; i++ {
				if _, err := d.reconcile("run"); err != nil {
					t.Fatalf("reconcile %d: %v", i, err)
				}
				loaded := 0
				for _, p := range d.pods("run") {
					if p.DeletionTimestamp == nil && p.Status.Phase != corev1.PodSucceeded && p.Status.Phase != corev1.PodFailed {
						loaded++
					}
				}
				if loaded > maxAtOnce {
					maxAtOnce = loaded
				}
				run = getRun(t, ns, "run")
				if c := apimeta.FindStatusCondition(run.Status.Conditions, tc.wantWaitOn); c != nil && c.Status == metav1.ConditionFalse {
					waited = true
				}
				if run.Status.Phase == burninv1alpha1.RunPassed {
					break
				}
				d.playKubelet("run")
			}
			if run.Status.Phase != burninv1alpha1.RunPassed {
				t.Fatalf("phase = %q, want Passed once every node had its turn: %s", run.Status.Phase, summarise(run))
			}
			if maxAtOnce > tc.wantMaxAtOnce {
				t.Errorf("%d nodes loaded at once, want at most %d (ceiling %d, rack limit %d)",
					maxAtOnce, tc.wantMaxAtOnce, tc.ceiling, tc.rack)
			}
			if !waited {
				t.Errorf("the %s condition never went False; the gate that was full did not hold a launch", tc.wantWaitOn)
			}
		})
	}
}
