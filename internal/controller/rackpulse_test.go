package controller

import (
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	burninv1alpha1 "github.com/baldwinSPC/glimmer-burnin/api/v1alpha1"
)

// Rack-synchronised power steps: a Group-scope power-swing in pulse mode. The
// operator adds one thing to Group scope for it, the power-budget guard, and
// these tests hold it to failing closed.

func rackPulseTest(name, mode string) *burninv1alpha1.BurnInTest {
	r := &burninv1alpha1.RunnerSpec{Image: "example.invalid/power-swing:v1"}
	if mode != "" {
		r.Env = []corev1.EnvVar{{Name: rackPulseModeEnv, Value: mode}}
	}
	return &burninv1alpha1.BurnInTest{
		ObjectMeta: metav1.ObjectMeta{Namespace: "burnin", Name: name},
		Spec: burninv1alpha1.BurnInTestSpec{
			Kind:            burninv1alpha1.KindPowerSwing,
			Scope:           burninv1alpha1.ScopeGroup,
			DurationSeconds: 60,
			Runner:          r,
		},
	}
}

func wattsNode(name, watts string) *corev1.Node {
	n := gb10Node(name)
	if watts != "" {
		n.Annotations = map[string]string{rackPulseNodeWattsAnnotation(): watts}
	}
	return n
}

func budgeted(run *burninv1alpha1.BurnInRun, watts string) *burninv1alpha1.BurnInRun {
	if run.Annotations == nil {
		run.Annotations = map[string]string{}
	}
	run.Annotations[rackPulseBudgetAnnotation()] = watts
	return run
}

// Every gap in the power accounting refuses the run before it holds anything.
func TestRackPulse_RefusedWithoutAPowerBudget(t *testing.T) {
	nodes := []string{"tray-a", "tray-b", "tray-c"}
	for _, c := range []struct {
		name   string
		mode   string
		watts  [3]string
		budget string // "" = no annotation
		want   []string
	}{
		{"no budget", "pulse", [3]string{"1400", "1400", "1400"}, "",
			[]string{rackPulseBudgetAnnotation(), "no power budget", "3 target nodes"}},
		{"budget not a number", "pulse", [3]string{"1400", "1400", "1400"}, "4.2kW",
			[]string{rackPulseBudgetAnnotation(), `"4.2kW"`}},
		{"zero budget", "pulse", [3]string{"1400", "1400", "1400"}, "0",
			[]string{"positive whole number"}},
		{"a target with no draw", "pulse", [3]string{"1400", "", "1400"}, "10000",
			[]string{rackPulseNodeWattsAnnotation(), "tray-b (no annotation)"}},
		{"a draw that does not parse", "pulse", [3]string{"1400", "1400", "1.4kW"}, "10000",
			[]string{"tray-c (\"1.4kW\")"}},
		{"over budget", "pulse", [3]string{"1400", "1400", "1400"}, "4000",
			[]string{"4200 W", "4000 W", "target fewer nodes"}},
		{"a mode no image has", "burst", [3]string{"1400", "1400", "1400"}, "10000",
			[]string{`"burst"`, rackPulseModeEnv + " to soak or pulse"}},
		// The soak swing meets at the barrier too, so it needs the same budget.
		{"soak mode, no budget", "", [3]string{"1400", "1400", "1400"}, "",
			[]string{rackPulseBudgetAnnotation(), "no power budget"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			run := groupRun("run1", "rack", nodes...)
			if c.budget != "" {
				budgeted(run, c.budget)
			}
			h := newHarness(t,
				wattsNode(nodes[0], c.watts[0]), wattsNode(nodes[1], c.watts[1]), wattsNode(nodes[2], c.watts[2]),
				rackPulseTest("rack-step", c.mode),
				profile("rack", nil, false, testRef("rack-step")),
				run,
			)
			h.reconcile("run1")
			h.reconcileUntilSettled("run1")

			got := h.run("run1")
			if got.Status.Phase != burninv1alpha1.RunError {
				t.Fatalf("phase = %q, want Error", got.Status.Phase)
			}
			if len(got.Status.Results) == 0 {
				t.Fatalf("refused with no result explaining why")
			}
			msg := got.Status.Results[0].Message
			for _, w := range c.want {
				if !strings.Contains(msg, w) {
					t.Errorf("refusal does not mention %q: %q", w, msg)
				}
			}
			if n := len(h.allPods("run1")); n != 0 {
				t.Errorf("%d pod(s) created for a rack step with no budget", n)
			}
			if c := h.cordonedNodes(); len(c) != 0 {
				t.Errorf("nodes cordoned for a refused rack step: %v", c)
			}
			h.assertNoStrandedCordons()
		})
	}
}

// Pulse stdout for one rank; the root also prints the barrier's group figures.
func pulseStdout(root bool, deltaW, lagMs, lost, verdict string) string {
	s := "power_swing_mode=pulse\npulse_sync=group-barrier\npulse_period_ms=100\npulse_duty_pct=50\n" +
		"sync_barrier_wait_ms=850.000\n"
	if root {
		s += "sync_barrier_ranks=3\nsync_barrier_skew_bound_ms=0.180\nsync_barrier_clock_offset_max_ms=4.700\n"
	}
	s += "pulse_steps=500\npulse_power_delta_w=" + deltaW + "\npulse_step_lag_max_ms=" + lagMs +
		"\npulse_lost_devices=" + lost + "\npulse_power_cap_drops=0\nmiscompares=0\n" + verdict + "\n"
	return s
}

// Within budget the run goes ahead as an ordinary Group: every rank gets the
// rendezvous contract the barrier needs, the node that faulted is named, and
// the stored result is the rack aggregate.
func TestRackPulse_BudgetedRunJudgesEachNodeAndTheRack(t *testing.T) {
	nodes := []string{"tray-a", "tray-b", "tray-c"}
	h := newHarness(t,
		wattsNode(nodes[0], "1400"), wattsNode(nodes[1], "1400"), wattsNode(nodes[2], "1400"),
		rackPulseTest("rack-step", "pulse"),
		profile("rack", nil, false, testRef("rack-step")),
		budgeted(groupRun("run1", "rack", nodes...), "4200"),
	)
	h.startGroup("run1", len(nodes))

	for rank := range nodes {
		env := map[string]string{}
		for _, e := range h.rankPod("run1", rank).Spec.Containers[0].Env {
			env[e.Name] = e.Value
		}
		if env["BURNIN_NRANKS"] != "3" || env["BURNIN_ROOT_HOST"] == "" || env[rackPulseModeEnv] != "pulse" {
			t.Errorf("rank %d lacks what the start barrier needs: %v", rank, env)
		}
		if _, stamped := env["BURNIN_SYNC_START_UNIX_NS"]; stamped {
			t.Errorf("rank %d was stamped a start; at Group scope the barrier picks it", rank)
		}
	}

	h.finishPod(h.rankPod("run1", 0), 0, pulseStdout(true, "3000", "0.2", "0", "POWER_SWING_PASS"), "Completed")
	h.finishPod(h.rankPod("run1", 1), 1, pulseStdout(false, "2900", "0.4", "1", "POWER_SWING_FAIL: device 3 lost"), "Error")
	h.finishPod(h.rankPod("run1", 2), 0, pulseStdout(false, "3100", "0.3", "0", "POWER_SWING_PASS"), "Completed")
	h.reconcileUntilSettled("run1")

	run := h.run("run1")
	if len(run.Status.Results) != 1 {
		t.Fatalf("%d results, want the one rack result: %+v", len(run.Status.Results), run.Status.Results)
	}
	res := run.Status.Results[0]
	if res.Phase != burninv1alpha1.RunFailed {
		t.Fatalf("phase = %q, want Failed: %s", res.Phase, res.Message)
	}
	// Per node: the message says which tray saw the fault and that the others passed.
	for _, want := range []string{"rank 1 (tray-b) fail", "rank 0 (tray-a) pass", "rank 2 (tray-c) pass"} {
		if !strings.Contains(res.Message, want) {
			t.Errorf("message does not say %q: %q", want, res.Message)
		}
	}
	// The rack: the sum of the steps, the worst lateness, every node's faults,
	// and the barrier's own bound from the root.
	for k, v := range map[string]string{
		"pulsePowerDeltaW":       "9000",
		"pulseStepLagMaxMs":      "0.4",
		"pulseLostDevices":       "1",
		"syncBarrierRanks":       "3",
		"syncBarrierSkewBoundMs": "0.180",
		"syncBarrierWaitMs":      "850",
	} {
		if got := res.Metrics[k]; got != v {
			t.Errorf("%s = %q, want %q (metrics %v)", k, got, v, res.Metrics)
		}
	}
	h.assertNoStrandedCordons()
}

// The soak swing at Group scope meets at the same barrier (both power-swing
// images carry rack_barrier.h), so a budgeted one is dispatched like pulse
// mode: every rank gets the rendezvous contract and none is stamped a start.
func TestRackPulse_SoakModeIsDispatchedToTheBarrier(t *testing.T) {
	nodes := []string{"tray-a", "tray-b"}
	h := newHarness(t,
		wattsNode(nodes[0], "1400"), wattsNode(nodes[1], "1400"),
		rackPulseTest("rack-swing", "soak"),
		profile("rack", nil, false, testRef("rack-swing")),
		budgeted(groupRun("run1", "rack", nodes...), "2800"),
	)
	h.startGroup("run1", len(nodes))
	for rank := range nodes {
		env := map[string]string{}
		for _, e := range h.rankPod("run1", rank).Spec.Containers[0].Env {
			env[e.Name] = e.Value
		}
		if env["BURNIN_NRANKS"] != "2" || env["BURNIN_ROOT_HOST"] == "" || env[rackPulseModeEnv] != "soak" {
			t.Errorf("rank %d lacks what the start barrier needs: %v", rank, env)
		}
		if _, stamped := env["BURNIN_SYNC_START_UNIX_NS"]; stamped {
			t.Errorf("rank %d was stamped a start; at Group scope the barrier picks it", rank)
		}
	}
}
