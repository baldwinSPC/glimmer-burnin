package controller

import (
	"strings"
	"testing"

	"k8s.io/client-go/tools/record"
	ctrlmetrics "sigs.k8s.io/controller-runtime/pkg/metrics"

	burninv1alpha1 "github.com/baldwinSPC/glimmer-burnin/api/v1alpha1"
)

// drain returns every Event recorded so far as "Type Reason message" lines.
func drain(rec *record.FakeRecorder) []string {
	var out []string
	for {
		select {
		case e := <-rec.Events:
			out = append(out, e)
		default:
			return out
		}
	}
}

func reasons(events []string) []string {
	var out []string
	for _, e := range events {
		if f := strings.Fields(e); len(f) >= 2 {
			out = append(out, f[0]+" "+f[1])
		}
	}
	return out
}

func indexOf(xs []string, want string) int {
	for i, x := range xs {
		if x == want {
			return i
		}
	}
	return -1
}

func TestEvents_APassingRunNarratesItself(t *testing.T) {
	h := newHarness(t,
		gb10Node("spark-a"), smokeTest("fp4"),
		profile("acceptance", nil, false, testRef("fp4")),
		newRun("run1", "acceptance", "spark-a"),
	)
	rec := record.NewFakeRecorder(100)
	h.r.Events = rec

	h.reconcile("run1")
	h.reconcile("run1")
	h.finishPod(h.pods("run1")["spark-a"], 0, fp4Stdout, "Completed")
	h.reconcileUntilSettled("run1")
	got := reasons(drain(rec))

	order := []string{
		"Normal TargetsAvailable", "Normal RunStarted", "Normal NodeCordoned",
		"Normal TestPassed", "Normal NodeReleased", "Normal RunPassed",
	}
	last := -1
	for _, want := range order {
		i := indexOf(got, want)
		if i < 0 {
			t.Fatalf("no %q Event; got %v", want, got)
		}
		if i < last {
			t.Errorf("%q came before an Event it should follow; got %v", want, got)
		}
		last = i
	}

	// Terminal reconciles repeat (TTL, delivery retry). The transition happened
	// once and must be announced once.
	h.reconcile("run1")
	h.reconcile("run1")
	for _, e := range reasons(drain(rec)) {
		if strings.Contains(e, "RunPassed") {
			t.Errorf("a terminal pass re-announced the transition: %s", e)
		}
	}
}

func TestEvents_AFailingRunWarns(t *testing.T) {
	h := newHarness(t,
		gb10Node("spark-a"), smokeTest("fp4"),
		profile("acceptance", nil, false, testRef("fp4")),
		newRun("run1", "acceptance", "spark-a"),
	)
	rec := record.NewFakeRecorder(100)
	h.r.Events = rec
	before := attemptsCount(t, "Failed")

	h.reconcile("run1")
	h.reconcile("run1")
	h.finishPod(h.pods("run1")["spark-a"], 1, "FP4_GEMM_FAIL\n", "Error")
	h.reconcileUntilSettled("run1")
	got := reasons(drain(rec))

	for _, want := range []string{"Warning TestFailed", "Warning RunFailed"} {
		if indexOf(got, want) < 0 {
			t.Errorf("no %q Event; got %v", want, got)
		}
	}
	if d := attemptsCount(t, "Failed") - before; d != 1 {
		t.Errorf("burnin_operator_attempts_total{outcome=Failed} rose by %v, want 1", d)
	}
}

func TestEvents_ANilRecorderIsHarmless(t *testing.T) {
	h := newHarness(t,
		gb10Node("spark-a"), smokeTest("fp4"),
		profile("acceptance", nil, false, testRef("fp4")),
		newRun("run1", "acceptance", "spark-a"),
	)
	h.r.Events = nil
	h.reconcile("run1")
	h.reconcile("run1")
	h.finishPod(h.pods("run1")["spark-a"], 0, fp4Stdout, "Completed")
	h.reconcileUntilSettled("run1")
	if h.run("run1").Status.Phase != burninv1alpha1.RunPassed {
		t.Fatal("a run without a recorder did not pass")
	}
}

func attemptsCount(t *testing.T, outcome string) float64 {
	t.Helper()
	return counterValue(t, "burnin_operator_attempts_total", map[string]string{"outcome": outcome})
}

func counterValue(t *testing.T, name string, labels map[string]string) float64 {
	t.Helper()
	mfs, err := ctrlmetrics.Registry.Gather()
	if err != nil {
		t.Fatal(err)
	}
	for _, mf := range mfs {
		if mf.GetName() != name {
			continue
		}
	next:
		for _, m := range mf.GetMetric() {
			for _, l := range m.GetLabel() {
				if want, ok := labels[l.GetName()]; ok && want != l.GetValue() {
					continue next
				}
			}
			return m.GetCounter().GetValue()
		}
	}
	return 0
}
