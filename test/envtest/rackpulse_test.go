package envtest

import (
	"context"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	burninv1alpha1 "github.com/baldwinSPC/glimmer-burnin/api/v1alpha1"
)

// Rack-synchronised power steps (power-swing pulse mode at Group scope),
// driven through the operator's own service account against a real apiserver:
// the budget guard's node reads go through the shipped RBAC, a refusal must be
// durable status with nothing held, and a budgeted run must reach every rank
// with the rendezvous contract the runner's start barrier is built on.

const (
	rackBudgetAnnotation = "burnin.glimmer.ai/rack-power-budget-watts"
	nodeWattsAnnotation  = "burnin.glimmer.ai/power-watts"
)

func annotateNode(t *testing.T, name, watts string) {
	t.Helper()
	node := getNode(t, name)
	if node.Annotations == nil {
		node.Annotations = map[string]string{}
	}
	node.Annotations[nodeWattsAnnotation] = watts
	if err := admin.Update(context.Background(), node); err != nil {
		t.Fatalf("annotate node %s: %v", name, err)
	}
}

func rackPulseObjects(ns string, nodes []string, budget string) []client.Object {
	return []client.Object{
		customTest(ns, "rack-step", func(bt *burninv1alpha1.BurnInTest) {
			bt.Spec.Kind = burninv1alpha1.KindPowerSwing
			bt.Spec.Scope = burninv1alpha1.ScopeGroup
			bt.Spec.DurationSeconds = 60
			bt.Spec.Runner.Command = nil
			bt.Spec.Runner.Env = []corev1.EnvVar{{Name: "BURNIN_POWER_SWING_MODE", Value: "pulse"}}
		}),
		profile(ns, "rack", nil, burninv1alpha1.ProfileTest{TestRef: "rack-step"}),
		runFor(ns, "run", "rack", nodes, func(r *burninv1alpha1.BurnInRun) {
			r.Spec.MaxConcurrentNodes = int32p(int32(len(nodes)))
			if budget != "" {
				r.Annotations = map[string]string{rackBudgetAnnotation: budget}
			}
		}),
	}
}

func TestRackPulseIsRefusedWithoutAPowerBudget(t *testing.T) {
	for _, c := range []struct {
		name   string
		budget string
		watts  []string
		want   string
	}{
		{"no budget", "", []string{"1400", "1400", "1400"}, rackBudgetAnnotation},
		{"a node with no draw", "10000", []string{"1400", "", "1400"}, "no annotation"},
		{"over budget", "4000", []string{"1400", "1400", "1400"}, "over this run's power budget"},
	} {
		t.Run(c.name, func(t *testing.T) {
			ns := newNamespace(t)
			nodes := []string{nodeName(t, "tray-a"), nodeName(t, "tray-b"), nodeName(t, "tray-c")}
			for i, n := range nodes {
				newNode(t, n)
				if c.watts[i] != "" {
					annotateNode(t, n, c.watts[i])
				}
			}
			create(t, rackPulseObjects(ns, nodes, c.budget)...)

			d := newDriver(t, ns)
			d.reconcilerOver(asShippedServiceAccount(t))
			run := d.run("run", 10)

			if run.Status.Phase != burninv1alpha1.RunError {
				t.Fatalf("phase = %q, want Error: %s", run.Status.Phase, summarise(run))
			}
			if len(run.Status.Results) == 0 || !strings.Contains(run.Status.Results[0].Message, c.want) {
				t.Errorf("refusal does not say %q: %s", c.want, summarise(run))
			}
			if pods := d.pods("run"); len(pods) != 0 {
				t.Errorf("%d pod(s) exist for a refused rack step", len(pods))
			}
			for _, n := range nodes {
				if getNode(t, n).Spec.Unschedulable {
					t.Errorf("node %s was cordoned for a refused rack step", n)
				}
			}
		})
	}
}

func TestBudgetedRackPulseReachesEveryRankAndFoldsTheRack(t *testing.T) {
	ns := newNamespace(t)
	nodes := []string{nodeName(t, "tray-a"), nodeName(t, "tray-b"), nodeName(t, "tray-c")}
	for _, n := range nodes {
		newNode(t, n)
		annotateNode(t, n, "1400")
	}
	create(t, rackPulseObjects(ns, nodes, "4200")...)

	sa := asShippedServiceAccount(t)
	d := newDriver(t, ns)
	d.script("", script{exitCode: 0, stdout: "power_swing_mode=pulse\npulse_sync=group-barrier\n" +
		"sync_barrier_ranks=3\nsync_barrier_skew_bound_ms=0.250\nsync_barrier_wait_ms=900.000\n" +
		"pulse_steps=500\npulse_power_delta_w=3000\npulse_lost_devices=0\nPOWER_SWING_PASS\n"})
	d.reconcilerOver(sa)

	// Every rank's pod, captured as the run goes, so the contract can be read
	// after the controller has cleaned up.
	ranks := map[string]map[string]string{}
	d.onPodDelete = func(pod *corev1.Pod) {
		env := map[string]string{}
		for _, e := range pod.Spec.Containers[0].Env {
			env[e.Name] = e.Value
		}
		ranks[pod.Labels["burnin.glimmer.ai/rank"]] = env
	}
	run := d.run("run", 60)
	for _, pod := range d.pods("run") {
		d.onPodDelete(&pod)
	}

	if run.Status.Phase != burninv1alpha1.RunPassed {
		t.Fatalf("phase = %q, want Passed: %s", run.Status.Phase, summarise(run))
	}
	if len(run.Status.Results) != 1 || len(run.Status.Results[0].Nodes) != len(nodes) {
		t.Fatalf("want one rack result naming every node: %s", summarise(run))
	}
	res := run.Status.Results[0]
	if res.Metrics["pulsePowerDeltaW"] != "9000" {
		t.Errorf("pulsePowerDeltaW = %q, want the rack's 9000 (the sum over nodes): %v", res.Metrics["pulsePowerDeltaW"], res.Metrics)
	}
	if res.Metrics["syncBarrierSkewBoundMs"] != "0.250" {
		t.Errorf("syncBarrierSkewBoundMs = %q, want the root's 0.250", res.Metrics["syncBarrierSkewBoundMs"])
	}

	if len(ranks) != len(nodes) {
		t.Fatalf("saw pods for ranks %v, want %d", ranks, len(nodes))
	}
	for rank, env := range ranks {
		if env["BURNIN_NRANKS"] != "3" || env["BURNIN_RANK"] != rank || env["BURNIN_ROOT_HOST"] == "" {
			t.Errorf("rank %s lacks the barrier's rendezvous contract: %v", rank, env)
		}
		if env["BURNIN_POWER_SWING_MODE"] != "pulse" {
			t.Errorf("rank %s is not in pulse mode: %v", rank, env)
		}
	}
	for _, n := range nodes {
		if getNode(t, n).Spec.Unschedulable {
			t.Errorf("node %s still cordoned after the rack step", n)
		}
	}
}
