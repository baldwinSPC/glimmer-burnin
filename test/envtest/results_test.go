package envtest

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	burninv1alpha1 "github.com/baldwinSPC/glimmer-burnin/api/v1alpha1"
)

// Issue #630 against a real apiserver: per-execution detail lives in
// BurnInResult records the run owns, the verdict stays in the run's status, and
// every object stays under the 256 KiB the status is held to.

// objectBudget is the size every object in a run must stay under. etcd's own
// limit is larger (1.5 MiB by default); this is the target the issue set, with
// room for the apiserver's own metadata on top.
const objectBudget = 256 << 10

func runRecords(t *testing.T, ns, runName string) []burninv1alpha1.BurnInResult {
	t.Helper()
	var list burninv1alpha1.BurnInResultList
	if err := admin.List(context.Background(), &list, client.InNamespace(ns),
		client.MatchingLabels{"burnin.glimmer.ai/run": runName}); err != nil {
		t.Fatalf("list records: %v", err)
	}
	return list.Items
}

func jsonSize(t *testing.T, obj any) int {
	t.Helper()
	b, err := json.Marshal(obj)
	if err != nil {
		t.Fatal(err)
	}
	return len(b)
}

// TestALargeRunStaysUnderTheObjectBudget is #630's "done when": a run of 700
// nodes and 20 tests — 14,000 settled executions, each with metrics, a gate and
// an attempt — reaches its verdict through the reconciler with the run and
// every record under 256 KiB.
//
// The executions are settled by writing them through the reconciler's own
// status writer, which is the path a harvest takes: records first, then the
// status. Driving 14,000 pods through a kubelet-less apiserver would test the
// driver, not the object sizes.
func TestALargeRunStaysUnderTheObjectBudget(t *testing.T) {
	const nodes, tests = 700, 20
	ns := newNamespace(t)
	ctx := context.Background()

	var targets []string
	for i := 0; i < nodes; i++ {
		n := nodeName(t, fmt.Sprintf("wide-%04d", i))
		newNode(t, n)
		targets = append(targets, n)
	}
	var refs []burninv1alpha1.ProfileTest
	for i := 0; i < tests; i++ {
		name := fmt.Sprintf("check-%02d", i)
		create(t, customTest(ns, name, nil))
		refs = append(refs, burninv1alpha1.ProfileTest{TestRef: name})
	}
	create(t, profile(ns, "wide", nil, refs...), runFor(ns, "wide", "wide", targets, nil))

	d := newDriver(t, ns)
	r := d.reconcilerOver(admin)
	if _, err := d.reconcile("wide"); err != nil {
		t.Fatal(err)
	}
	run := getRun(t, ns, "wide")
	if run.Status.Phase != burninv1alpha1.RunRunning {
		t.Fatalf("phase after start = %q, want Running", run.Status.Phase)
	}

	start := metav1.NewTime(time.Now().Add(-time.Hour).Truncate(time.Second))
	end := metav1.NewTime(start.Add(5 * time.Minute))
	exit := int32(0)
	for i := 0; i < tests; i++ {
		for _, n := range targets {
			run.Status.Results = append(run.Status.Results, burninv1alpha1.TestResult{
				Name: fmt.Sprintf("check-%02d", i), Kind: burninv1alpha1.KindCustom, Scope: burninv1alpha1.ScopeNode,
				Phase: burninv1alpha1.RunPassed, Nodes: []string{n}, StartedAt: &start, FinishedAt: &end,
				Message: "CHECK_PASS: every probe within bounds",
				Metrics: map[string]string{
					"throughputTflops": "104.37", "maxRelError": "0.00195695", "nonfiniteCount": "0", "gpuTempC": "71",
				},
				Applied:         []burninv1alpha1.AppliedGate{{Index: 0, Metric: "nonfiniteCount", Comparison: "Equal", Value: "0"}},
				RepeatsRequired: 1, RepeatsCompleted: 1,
				Attempts: []burninv1alpha1.TestAttempt{{
					Attempt: 1, Trigger: burninv1alpha1.AttemptInitial, Node: n, PodName: "wide-" + n,
					Phase: burninv1alpha1.RunPassed, ExitCode: &exit, StartedAt: &start, FinishedAt: &end,
					Metrics: map[string]string{"throughputTflops": "104.37", "nonfiniteCount": "0"},
				}},
			})
		}
	}
	if err := r.Status().Update(ctx, run); err != nil {
		t.Fatalf("the apiserver refused a 14,000-execution status: %v", err)
	}

	final := d.run("wide", 10)
	if final.Status.Phase != burninv1alpha1.RunPassed {
		t.Fatalf("phase = %q, want Passed", final.Status.Phase)
	}
	st := final.Status
	if st.Passed != nodes*tests {
		t.Errorf("passed = %d, want %d — every execution counts, kept in results or not", st.Passed, nodes*tests)
	}
	if st.ResultsElided == 0 || int(st.ResultsElided)+len(st.Results) != nodes*tests {
		t.Errorf("results kept %d + elided %d, want a bounded split of %d", len(st.Results), st.ResultsElided, nodes*tests)
	}
	if len(st.Settled) != tests {
		t.Fatalf("settled has %d tests, want %d", len(st.Settled), tests)
	}
	for _, s := range st.Settled {
		if s.Phases != strings.Repeat("P", nodes) {
			t.Errorf("settled %s = %q..., want %d passes", s.Test, s.Phases[:20], nodes)
		}
	}
	if size := jsonSize(t, final); size > objectBudget {
		t.Errorf("the run is %d bytes, over the %d-byte budget", size, objectBudget)
	} else {
		t.Logf("run object: %d bytes (%d results kept, %d elided)", size, len(st.Results), st.ResultsElided)
		for k, v := range map[string]any{"managedFields": final.ManagedFields, "annotations": final.Annotations, "spec": final.Spec,
			"results": st.Results, "settled": st.Settled, "prior": st.PriorUnschedulable, "summaries": st.NodeSummaries, "fingerprint": st.Fingerprint, "conditions": st.Conditions} {
			t.Logf("  %s: %d", k, jsonSize(t, v))
		}
	}

	recs := runRecords(t, ns, "wide")
	if len(recs) != nodes {
		t.Fatalf("%d records, want one per node (%d)", len(recs), nodes)
	}
	largest := 0
	for i := range recs {
		rec := &recs[i]
		if size := jsonSize(t, rec); size > largest {
			largest = size
		}
		if len(rec.Spec.Results) != tests {
			t.Errorf("record %s holds %d results, want %d", rec.Name, len(rec.Spec.Results), tests)
		}
		owner := metav1.GetControllerOf(rec)
		if owner == nil || owner.UID != final.UID || owner.BlockOwnerDeletion == nil || !*owner.BlockOwnerDeletion {
			// Garbage collection is what removes these with the run, and the
			// controller owner reference is all it reads. envtest runs no
			// garbage collector, so the reference is what can be asserted here;
			// the e2e suite sees the deletion itself.
			t.Errorf("record %s is not controller-owned by the run: %+v", rec.Name, rec.OwnerReferences)
		}
	}
	if largest > objectBudget {
		t.Errorf("largest record is %d bytes, over the %d-byte budget", largest, objectBudget)
	}
	t.Logf("largest record: %d bytes", largest)
}

// TestAMissingResultRecordDoesNotPassARun: an execution whose status holds only
// its phase, and whose record has gone, is unjudged when the verdict is
// rendered — the run settles Error, never Passed.
func TestAMissingResultRecordDoesNotPassARun(t *testing.T) {
	ns := newNamespace(t)
	a, b := nodeName(t, "rec-a"), nodeName(t, "rec-b")
	newNode(t, a)
	newNode(t, b)
	create(t,
		customTest(ns, "smoke", nil),
		profile(ns, "acceptance", nil, burninv1alpha1.ProfileTest{TestRef: "smoke"}),
		runFor(ns, "lost", "acceptance", []string{a, b}, func(r *burninv1alpha1.BurnInRun) {
			r.Spec.MaxConcurrentNodes = int32p(2)
		}),
	)
	d := newDriver(t, ns).script("smoke", script{stdout: "throughput_tflops=10\nSMOKE_PASS\n"})
	d.reconcilerOver(admin).ResultsBudgetBytes = 1

	settled := false
	for i := 0; i < 20 && !settled; i++ {
		if _, err := d.reconcile("lost"); err != nil {
			t.Fatal(err)
		}
		run := getRun(t, ns, "lost")
		if isTerminalPhase(run.Status.Phase) {
			t.Fatalf("the run reached %s before its record could be removed", run.Status.Phase)
		}
		settled = len(run.Status.Settled) == 1 && run.Status.Settled[0].Phases == "PP"
		d.playKubelet("lost")
	}
	if !settled {
		t.Fatal("the run never durably settled both executions")
	}
	for _, rec := range runRecords(t, ns, "lost") {
		if rec.Spec.Node == a {
			if err := admin.Delete(context.Background(), &rec); err != nil {
				t.Fatal(err)
			}
		}
	}

	final := d.run("lost", 10)
	if final.Status.Phase != burninv1alpha1.RunError {
		t.Fatalf("phase = %q, want Error: %s's pass cannot be shown", final.Status.Phase, a)
	}
	if got := final.Status.Settled[0].Phases; got != "EP" {
		t.Errorf("settled = %q, want EP", got)
	}
}

// TestPerNodeMetricsRoundTrip: each rank's own readings from a Group execution
// are stored on that node's record under registered names, survive the
// apiserver's schema, and never appear in the run's status (issue #121).
func TestPerNodeMetricsRoundTrip(t *testing.T) {
	ns := newNamespace(t)
	nodes := []string{nodeName(t, "g0"), nodeName(t, "g1"), nodeName(t, "g2")}
	for _, n := range nodes {
		newNode(t, n)
	}
	create(t,
		customTest(ns, "collective", func(bt *burninv1alpha1.BurnInTest) {
			bt.Spec.Scope = burninv1alpha1.ScopeGroup
		}),
		profile(ns, "acceptance", nil, burninv1alpha1.ProfileTest{TestRef: "collective"}),
		runFor(ns, "group", "acceptance", nodes, func(r *burninv1alpha1.BurnInRun) {
			r.Spec.MaxConcurrentNodes = int32p(3)
		}),
	)
	temps := []string{"70", "72", "95"}
	d := newDriver(t, ns)
	for i, n := range nodes {
		d.script("collective@"+n, script{stdout: fmt.Sprintf("gpu_temp_c=%s\nbus_bandwidth_gbs=15.97\nGROUP_PASS\n", temps[i])})
	}
	d.reconcilerOver(admin)
	final := d.run("group", 40)
	if final.Status.Phase != burninv1alpha1.RunPassed {
		t.Fatalf("phase = %q, want Passed (%s)", final.Status.Phase, summarise(final))
	}
	raw, _ := json.Marshal(final.Status)
	if strings.Contains(string(raw), "nodeMetrics") {
		t.Errorf("per-node readings leaked into the run's status")
	}

	byNode := map[string]burninv1alpha1.BurnInResult{}
	for _, rec := range runRecords(t, ns, "group") {
		byNode[rec.Spec.Node] = rec
	}
	for i, n := range nodes {
		rec, ok := byNode[n]
		if !ok || len(rec.Spec.NodeMetrics) != 1 {
			t.Fatalf("%s: record %+v, want one per-node metric set", n, rec.Spec)
		}
		if got := rec.Spec.NodeMetrics[0].Metrics["gpuTempC"]; got != temps[i] {
			t.Errorf("%s: gpuTempC = %q, want its own %s", n, got, temps[i])
		}
	}
	if len(byNode[nodes[0]].Spec.Results) != 1 {
		t.Errorf("rank 0's record should hold the collective's one result")
	}
}
