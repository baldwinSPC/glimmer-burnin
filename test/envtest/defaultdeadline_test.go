package envtest

import (
	"context"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	"sigs.k8s.io/controller-runtime/pkg/client"

	burninv1alpha1 "github.com/baldwinSPC/glimmer-burnin/api/v1alpha1"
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
