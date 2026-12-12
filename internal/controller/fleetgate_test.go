package controller

import (
	"context"
	"encoding/json"
	"strconv"
	"strings"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	burninv1alpha1 "github.com/baldwinSPC/glimmer-burnin/api/v1alpha1"
	"github.com/baldwinSPC/glimmer-burnin/pkg/contract"
	"github.com/baldwinSPC/glimmer-burnin/pkg/modelbaseline"
)

// gb10Baseline builds a BurnInBaseline for test "fp4" whose maxRelError values
// are .0019 .00192 .00195 .00198 .002: type-7 p95 = .00198 + 0.8*.00002 = .001996.
func gb10Baseline(t *testing.T) *burninv1alpha1.BurnInBaseline {
	t.Helper()
	var in []modelbaseline.Input
	for i, v := range []string{"0.0019", "0.002", "0.00195", "0.00192", "0.00198"} {
		n := "ref-" + strconv.Itoa(i)
		env := contract.Envelope{
			Version: contract.Version, Reason: contract.ReasonPhaseChanged, Phase: "Passed",
			DeliveryID: "d" + n, SentAt: time.Unix(1, 0).UTC(),
			Run:         contract.RunRef{UID: "uid-" + n},
			Fingerprint: map[string]string{n: "kernel=6.11"},
			Results: []contract.TestResult{{Name: "fp4", Kind: "compute-smoke", Scope: "Node", Phase: "Passed",
				Metrics: map[string]string{"maxRelError": v, "gpuName": "NVIDIA GB10"}}},
		}
		b, _ := json.Marshal(env)
		in = append(in, modelbaseline.Input{Name: n, Data: b})
	}
	e, err := modelbaseline.Build(in, modelbaseline.Options{Now: time.Unix(1750000000, 0)})
	if err != nil {
		t.Fatal(err)
	}
	e.Revision = 1
	data, err := modelbaseline.Marshal(e)
	if err != nil {
		t.Fatal(err)
	}
	b, err := burninv1alpha1.NewBurnInBaseline("burnin", data)
	if err != nil {
		t.Fatal(err)
	}
	b.Name = "gb10"
	return b
}

func fromBaselineCeiling(name string) burninv1alpha1.Threshold {
	return burninv1alpha1.Threshold{
		Metric: "maxRelError", Comparison: burninv1alpha1.LTE,
		FromBaseline: &burninv1alpha1.BaselineRule{Baseline: name, Quantile: "0.95"},
	}
}

func TestRun_FromBaselineIsResolvedAndPinnedAtPlanTime(t *testing.T) {
	h := newHarness(t,
		gb10Node("spark-a"),
		gb10Baseline(t),
		smokeTest("fp4", fromBaselineCeiling("gb10")),
		profile("acceptance", nil, false, testRef("fp4")),
		newRun("run1", "acceptance", "spark-a"),
	)
	h.reconcile("run1")
	run := h.run("run1")
	if run.Status.Phase != burninv1alpha1.RunRunning {
		t.Fatalf("phase = %s, results %+v", run.Status.Phase, run.Status.Results)
	}
	p, ok, err := loadPlan(run)
	if err != nil || !ok {
		t.Fatalf("plan: %v %v", ok, err)
	}
	th := p.Tests[0].Spec.Thresholds[0]
	if th.Value != "0.001996" || th.FromBaseline == nil || th.FromBaseline.Resolved == nil {
		t.Fatalf("pinned threshold = %+v", th)
	}
	if r := th.FromBaseline.Resolved; r.Name != "gb10" || r.MetricKey != "fp4/maxRelError" || r.Revision != 1 || r.N != 5 || len(r.ContentDigest) != 64 {
		t.Errorf("resolution record = %+v", r)
	}

	// The BurnInTest itself is untouched: resolution writes only the plan.
	var bt burninv1alpha1.BurnInTest
	if err := h.c.Get(context.Background(), types.NamespacedName{Namespace: "burnin", Name: "fp4"}, &bt); err != nil {
		t.Fatal(err)
	}
	if bt.Spec.Thresholds[0].Value != "" || bt.Spec.Thresholds[0].FromBaseline.Resolved != nil {
		t.Errorf("the source test was written to: %+v", bt.Spec.Thresholds[0])
	}

	// A healthy node clears the derived ceiling.
	h.reconcile("run1")
	h.finishPod(h.pods("run1")["spark-a"], 0, fp4Stdout, "Completed")
	h.reconcileUntilSettled("run1")
	if got := h.run("run1").Status.Phase; got != burninv1alpha1.RunPassed {
		t.Errorf("phase = %s, want Passed (0.00195695 <= 0.001996)", got)
	}
}

func TestRun_FromBaselineRefusals(t *testing.T) {
	tampered := gb10Baseline(t)
	// Any edit to the bytes, however small, breaks the digest.
	tampered.Spec.Entry = strings.Replace(tampered.Spec.Entry, `"enforceable": true`, `"enforceable": false`, 1)
	if tampered.Spec.Entry == gb10Baseline(t).Spec.Entry {
		t.Fatal("the tamper did not change the entry")
	}
	for name, objs := range map[string][]client.Object{
		"missing baseline": {},
		"tampered entry":   {tampered},
	} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t, gb10Node("spark-a"),
				smokeTest("fp4", fromBaselineCeiling("gb10")),
				profile("acceptance", nil, false, testRef("fp4")),
				newRun("run1", "acceptance", "spark-a"))
			for _, o := range objs {
				if err := h.c.Create(context.Background(), o); err != nil {
					t.Fatal(err)
				}
			}
			h.reconcileUntilSettled("run1")
			run := h.run("run1")
			if run.Status.Phase != burninv1alpha1.RunError || len(h.pods("run1")) != 0 {
				t.Fatalf("phase = %s, pods %d: a gate that cannot be derived must refuse the run before any node is touched", run.Status.Phase, len(h.pods("run1")))
			}
			if msg := run.Status.Results[0].Message; !strings.Contains(msg, "gb10") {
				t.Errorf("refusal does not name the baseline: %q", msg)
			}
		})
	}
}

// Six identical nodes in one run; one is 20% behind the others. Each passes
// on its own, and the fleet gate at run end fails that one node, and the run.
func TestRun_FleetGateFailsTheOutlierAtRunEnd(t *testing.T) {
	test := smokeTest("fp4")
	test.Spec.FleetGates = []burninv1alpha1.FleetGate{{Metric: "throughputTflops", Tail: "Low"}}
	nodes := []string{"n0", "n1", "n2", "n3", "n4", "n5"}
	objs := []client.Object{test, profile("acceptance", nil, false, testRef("fp4")), withNodeCap(newRun("run1", "acceptance", nodes...), 6)}
	for _, n := range nodes {
		objs = append(objs, gb10Node(n))
	}
	h := newHarness(t, objs...)
	h.reconcile("run1")
	h.reconcile("run1")
	pods := h.pods("run1")
	if len(pods) != 6 {
		t.Fatalf("pods = %d, want 6", len(pods))
	}
	for i, n := range nodes {
		tflops := []string{"100", "101", "99", "100", "102", "80"}[i]
		h.finishPod(pods[n], 0, strings.Replace(fp4Stdout, "tflops=104.37", "tflops="+tflops, 1), "Completed")
	}
	h.reconcileUntilSettled("run1")
	run := h.run("run1")
	if run.Status.Phase != burninv1alpha1.RunFailed {
		t.Fatalf("phase = %s, want Failed", run.Status.Phase)
	}
	for _, res := range run.Status.Results {
		want := burninv1alpha1.RunPassed
		if res.Nodes[0] == "n5" {
			want = burninv1alpha1.RunFailed
		}
		if res.Phase != want {
			t.Errorf("%s: %s, want %s (%s)", res.Nodes[0], res.Phase, want, res.Message)
		}
		if res.Nodes[0] == "n5" {
			if len(res.Violations) != 1 || res.Violations[0].Kind != string(contract.KindFleetOutlier) ||
				res.Violations[0].Cause != string(contract.CauseMeasurement) || !strings.Contains(res.Message, "robust sigmas") {
				t.Errorf("outlier recorded as %+v / %q", res.Violations, res.Message)
			}
		}
	}
	if run.Status.Failed != 1 || run.Status.Passed != 5 {
		t.Errorf("counts = %d passed %d failed, want 5/1", run.Status.Passed, run.Status.Failed)
	}
}

// Three nodes cannot judge one another: nothing fails, and every result says
// the gate was not evaluated rather than looking satisfied.
func TestRun_FleetGateWithTooFewPeersIsNotEvaluated(t *testing.T) {
	test := smokeTest("fp4")
	test.Spec.FleetGates = []burninv1alpha1.FleetGate{{Metric: "throughputTflops", Tail: "Low"}}
	nodes := []string{"n0", "n1", "n2"}
	objs := []client.Object{test, profile("acceptance", nil, false, testRef("fp4")), withNodeCap(newRun("run1", "acceptance", nodes...), 3)}
	for _, n := range nodes {
		objs = append(objs, gb10Node(n))
	}
	h := newHarness(t, objs...)
	h.reconcile("run1")
	h.reconcile("run1")
	for _, pod := range h.pods("run1") {
		h.finishPod(pod, 0, fp4Stdout, "Completed")
	}
	h.reconcileUntilSettled("run1")
	run := h.run("run1")
	if run.Status.Phase != burninv1alpha1.RunPassed {
		t.Fatalf("phase = %s", run.Status.Phase)
	}
	for _, res := range run.Status.Results {
		if len(res.NotEvaluated) != 1 || !strings.Contains(res.NotEvaluated[0].Reason, "INSUFFICIENT_PEERS") {
			t.Errorf("%s: notEvaluated = %+v", res.Nodes[0], res.NotEvaluated)
		}
	}
}

func TestRun_FleetGateOnAPairTestIsRefused(t *testing.T) {
	test := pairTest("link")
	test.Spec.FleetGates = []burninv1alpha1.FleetGate{{Metric: "bandwidthGbps", Tail: "Low"}}
	h := newHarness(t, gb10Node("a"), gb10Node("b"), test,
		profile("acceptance", nil, false, testRef("link")), pairRun("run1", "acceptance", "a", "b"))
	h.reconcileUntilSettled("run1")
	if run := h.run("run1"); run.Status.Phase != burninv1alpha1.RunError || !strings.Contains(run.Status.Results[0].Message, "Node scope") {
		t.Errorf("phase %s, results %+v", run.Status.Phase, run.Status.Results)
	}
}
