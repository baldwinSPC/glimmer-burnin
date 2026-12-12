package envtest

import (
	"context"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"

	burninv1alpha1 "github.com/baldwinSPC/glimmer-burnin/api/v1alpha1"
)

// The schema half of mixed-load stages and execution order: a stage name the
// pattern forbids, and an order the enum does not list, are refused by the
// apiserver rather than reaching planStages at run start.
func TestApiserverRejectsBadStagesAndOrders(t *testing.T) {
	ns := newNamespace(t)
	ctx := context.Background()

	badStage := profile(ns, "bad-stage", nil, burninv1alpha1.ProfileTest{TestRef: "x", Stage: "Mixed_Load"})
	if err := admin.Create(ctx, badStage); err == nil || !strings.Contains(err.Error(), "stage") {
		t.Errorf("a stage name that is not a DNS label was accepted (err=%v)", err)
	}

	badOrder := profile(ns, "bad-order", nil, burninv1alpha1.ProfileTest{TestRef: "x"})
	badOrder.Spec.Order = "Sideways"
	if err := admin.Create(ctx, badOrder); err == nil || !strings.Contains(err.Error(), "order") {
		t.Errorf("a profile order outside the enum was accepted (err=%v)", err)
	}

	badRun := runFor(ns, "bad-order", "x", []string{"node-a"}, func(r *burninv1alpha1.BurnInRun) { r.Spec.Order = "Sideways" })
	if err := admin.Create(ctx, badRun); err == nil || !strings.Contains(err.Error(), "order") {
		t.Errorf("a run order outside the enum was accepted (err=%v)", err)
	}
}

// A stage driven end to end against a real apiserver: both members' pods exist
// at the same time, and the folded stage record survives the status
// subresource with its overlap.
func TestStageRunsItsMembersTogether(t *testing.T) {
	ns := newNamespace(t)
	node := nodeName(t, "stage")
	newNode(t, node)

	create(t,
		customTest(ns, "load-a", nil),
		customTest(ns, "load-b", nil),
		profile(ns, "mixed", nil,
			burninv1alpha1.ProfileTest{TestRef: "load-a", Stage: "mix"},
			burninv1alpha1.ProfileTest{TestRef: "load-b", Stage: "mix"}),
		runFor(ns, "run", "mixed", []string{node}, nil),
	)

	d := newDriver(t, ns)
	d.script("", script{stdout: "miscompares=0\n"})
	d.reconcilerOver(admin)

	most := 0
	var run *burninv1alpha1.BurnInRun
	for i := 0; i < 40; i++ {
		if _, err := d.reconcile("run"); err != nil {
			t.Fatalf("reconcile %d: %v%s", i, err, forbiddenHint(err))
		}
		live := 0
		for _, pod := range d.pods("run") {
			if pod.Status.Phase != corev1.PodSucceeded && pod.Status.Phase != corev1.PodFailed {
				live++
			}
		}
		if live > most {
			most = live
		}
		run = getRun(t, ns, "run")
		if isTerminalPhase(run.Status.Phase) {
			break
		}
		d.playKubelet("run")
		d.advanceClock(30 * time.Second)
	}
	if !isTerminalPhase(run.Status.Phase) {
		t.Fatalf("run did not settle: %s", summarise(run))
	}
	if most != 2 {
		t.Errorf("at most %d pods were live at once, want both stage members together", most)
	}
	if run.Status.Phase != burninv1alpha1.RunPassed {
		t.Fatalf("phase = %s: %s", run.Status.Phase, summarise(run))
	}
	if len(run.Status.Stages) != 1 {
		t.Fatalf("stages = %+v, want one record", run.Status.Stages)
	}
	st := run.Status.Stages[0]
	if st.Phase != burninv1alpha1.RunPassed || st.Node != node || st.OverlapSeconds <= 0 || st.OverlapStartedAt == nil {
		t.Errorf("stage = %+v, want Passed on %s with a positive overlap", st, node)
	}
	if len(st.Tests) != 2 {
		t.Errorf("stage tests = %v, want both members", st.Tests)
	}
}
