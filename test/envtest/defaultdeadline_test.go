package envtest

import (
	"context"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	burninv1alpha1 "github.com/baldwinSPC/glimmer-burnin/api/v1alpha1"
	"github.com/baldwinSPC/glimmer-burnin/internal/controller"
	"github.com/baldwinSPC/glimmer-burnin/internal/metrics"
)

// A run that never sets spec.deadlineSeconds still has a bound against a real
// apiserver: the CRD accepts the new overhead field, the effective deadline is
// pinned into status, and a wedged run ends as Error with a Stuck condition and
// an Event the apiserver admits (events create is in the operator's RBAC).
func TestWedgedRunWithoutExplicitDeadlineEndsStuck(t *testing.T) {
	ns := newNamespace(t)
	node := nodeName(t, "stuck")
	newNode(t, node)

	create(t,
		customTest(ns, "soak", func(bt *burninv1alpha1.BurnInTest) { bt.Spec.DurationSeconds = 600 }),
		profile(ns, "acceptance", nil, burninv1alpha1.ProfileTest{TestRef: "soak"}),
		runFor(ns, "run", "acceptance", []string{node}, func(r *burninv1alpha1.BurnInRun) {
			r.Spec.DeadlineOverheadSeconds = int32p(0)
		}),
	)

	d := newDriver(t, ns)
	d.reconcilerOver(admin)
	d.script("", script{linger: true})
	for i := 0; i < 4; i++ {
		if _, err := d.reconcile("run"); err != nil {
			t.Fatalf("reconcile %d: %v", i, err)
		}
		d.playKubelet("run")
	}
	run := getRun(t, ns, "run")
	if run.Spec.DeadlineSeconds != nil {
		t.Fatal("setup: the run must not carry an explicit deadline")
	}
	if run.Status.EffectiveDeadlineSeconds == nil || *run.Status.EffectiveDeadlineSeconds != 720 {
		t.Fatalf("status.effectiveDeadlineSeconds = %v, want 720 (600s duration + 120s grace, no overhead)",
			run.Status.EffectiveDeadlineSeconds)
	}

	d.advanceClock(time.Hour)
	for i := 0; i < 30 && !isTerminalPhase(getRun(t, ns, "run").Status.Phase); i++ {
		if _, err := d.reconcile("run"); err != nil {
			t.Fatalf("post-deadline reconcile %d: %v", i, err)
		}
		d.playKubelet("run")
	}

	run = getRun(t, ns, "run")
	if run.Status.Phase != burninv1alpha1.RunError {
		t.Fatalf("phase = %q, want Error: %s", run.Status.Phase, summarise(run))
	}
	assertNoManufacturedVerdict(t, run)
	if c := meta.FindStatusCondition(run.Status.Conditions, burninv1alpha1.ConditionRunStuck); c == nil || c.Status != "True" {
		t.Errorf("Stuck condition = %+v, want True", c)
	}
	var events corev1.EventList
	if err := admin.List(context.Background(), &events, client.InNamespace(ns)); err != nil {
		t.Fatal(err)
	}
	found := false
	for _, e := range events.Items {
		if e.InvolvedObject.Name == "run" && e.Reason == burninv1alpha1.ReasonDeadlineExceeded {
			found = true
		}
	}
	if !found {
		t.Errorf("no DeadlineExceeded Event on the run; events: %d", len(events.Items))
	}
}

// Progress and stall signalling against a real apiserver: the new status
// fields and conditions are admitted, a quiet run is reported Stalled with one
// Warning Event and the gauge while staying Running, and a pod changing phase
// clears it.
func TestQuietRunIsReportedStalledAndRecovers(t *testing.T) {
	ns := newNamespace(t)
	node := nodeName(t, "quiet")
	newNode(t, node)

	create(t,
		customTest(ns, "soak", func(bt *burninv1alpha1.BurnInTest) { bt.Spec.DurationSeconds = 600 }),
		profile(ns, "acceptance", nil, burninv1alpha1.ProfileTest{TestRef: "soak"}),
		runFor(ns, "run", "acceptance", []string{node}, func(r *burninv1alpha1.BurnInRun) {
			r.Spec.StallSeconds = int32p(120)
		}),
	)
	d := newDriver(t, ns)
	d.reconcilerOver(admin)
	d.script("", script{linger: true})
	t.Cleanup(func() { metrics.ClearRunStalled(ns, "run") })

	for i := 0; i < 3; i++ {
		if _, err := d.reconcile("run"); err != nil {
			t.Fatalf("reconcile %d: %v", i, err)
		}
	}
	run := getRun(t, ns, "run")
	if run.Status.LastProgressTime == nil {
		t.Fatalf("lastProgressTime unset: %s", summarise(run))
	}

	d.advanceClock(5 * time.Minute)
	if _, err := d.reconcile("run"); err != nil {
		t.Fatal(err)
	}
	run = getRun(t, ns, "run")
	if !meta.IsStatusConditionTrue(run.Status.Conditions, burninv1alpha1.ConditionRunStalled) {
		t.Fatalf("not Stalled: %+v", run.Status.Conditions)
	}
	if run.Status.Phase != burninv1alpha1.RunRunning {
		t.Errorf("phase = %q, a stall must not end the run", run.Status.Phase)
	}
	if v, ok := metrics.RunStalledValue(ns, "run"); !ok || v != 1 {
		t.Errorf("burnin_run_stalled = %v present=%v", v, ok)
	}
	var events corev1.EventList
	if err := admin.List(context.Background(), &events, client.InNamespace(ns)); err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, e := range events.Items {
		if e.Reason == "Stalled" && e.Type == corev1.EventTypeWarning && e.InvolvedObject.Name == "run" {
			n++
		}
	}
	if n != 1 {
		t.Errorf("%d Stalled Warning events, want 1", n)
	}

	d.playKubelet("run") // Pending -> Running is progress
	if _, err := d.reconcile("run"); err != nil {
		t.Fatal(err)
	}
	run = getRun(t, ns, "run")
	if meta.IsStatusConditionTrue(run.Status.Conditions, burninv1alpha1.ConditionRunStalled) {
		t.Errorf("still Stalled after a pod changed phase: %+v", run.Status.Conditions)
	}
	if _, ok := metrics.RunStalledValue(ns, "run"); ok {
		t.Error("stalled series still exported after recovery")
	}
}

// A schedule's template carries deadlineOverheadSeconds and stallSeconds onto
// the runs it creates, and the apiserver applies the 600s overhead default to a
// run that sets neither.
func TestScheduleStampsDeadlineOverheadAndStallAndCRDDefaultApplies(t *testing.T) {
	ns := newNamespace(t)
	ctx := context.Background()
	create(t,
		customTest(ns, "soak", nil),
		profile(ns, "acceptance", nil, burninv1alpha1.ProfileTest{TestRef: "soak"}),
	)

	sched := &burninv1alpha1.BurnInSchedule{
		ObjectMeta: metav1.ObjectMeta{Name: "nightly", Namespace: ns},
		Spec: burninv1alpha1.BurnInScheduleSpec{
			Schedule:   "0 * * * *",
			ProfileRef: "acceptance",
			Target:     burninv1alpha1.TargetSelector{NodeNames: []string{"n1"}},
			RunTemplate: burninv1alpha1.BurnInRunTemplate{
				DeadlineOverheadSeconds: int32p(90),
				StallSeconds:            int32p(1800),
			},
		},
	}
	create(t, sched)
	r := &controller.BurnInScheduleReconciler{
		Client: admin, Scheme: scheme,
		// Past the next top of the hour: schedules may tick at most hourly.
		Now: func() time.Time { return time.Now().Add(61 * time.Minute) },
	}
	if _, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Namespace: ns, Name: "nightly"}}); err != nil {
		t.Fatalf("schedule reconcile: %v", err)
	}
	var runs burninv1alpha1.BurnInRunList
	if err := admin.List(ctx, &runs, client.InNamespace(ns)); err != nil {
		t.Fatal(err)
	}
	if len(runs.Items) != 1 {
		t.Fatalf("%d runs created, want 1", len(runs.Items))
	}
	got := runs.Items[0]
	if o := got.Spec.DeadlineOverheadSeconds; o == nil || *o != 90 {
		t.Errorf("deadlineOverheadSeconds = %v, want 90", o)
	}
	if s := got.Spec.StallSeconds; s == nil || *s != 1800 {
		t.Errorf("stallSeconds = %v, want 1800", s)
	}

	create(t, runFor(ns, "plain", "acceptance", []string{"n1"}, nil))
	var plain burninv1alpha1.BurnInRun
	if err := admin.Get(ctx, types.NamespacedName{Namespace: ns, Name: "plain"}, &plain); err != nil {
		t.Fatal(err)
	}
	if o := plain.Spec.DeadlineOverheadSeconds; o == nil || *o != 600 {
		t.Errorf("apiserver default for deadlineOverheadSeconds = %v, want 600", o)
	}
}
