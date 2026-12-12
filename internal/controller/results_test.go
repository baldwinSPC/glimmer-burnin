package controller

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	burninv1alpha1 "github.com/baldwinSPC/glimmer-burnin/api/v1alpha1"
	"github.com/baldwinSPC/glimmer-burnin/pkg/contract"
	"github.com/baldwinSPC/glimmer-burnin/pkg/runner"
)

// Issue #630: settled detail moves to BurnInResult records; the verdict stays
// in the run's status. These tests drive real runs through the reconciler over
// the fake client; test/envtest repeats the ones a real apiserver can see more
// of (schema, size, ownership).

// records returns the run's BurnInResult records keyed by node.
func (h *harness) records(runName string) map[string]*burninv1alpha1.BurnInResult {
	h.t.Helper()
	var list burninv1alpha1.BurnInResultList
	if err := h.c.List(context.Background(), &list, client.InNamespace("burnin")); err != nil {
		h.t.Fatalf("list records: %v", err)
	}
	out := map[string]*burninv1alpha1.BurnInResult{}
	for i := range list.Items {
		if list.Items[i].Spec.RunName == runName {
			out[list.Items[i].Spec.Node] = &list.Items[i]
		}
	}
	return out
}

// finishLivePods starts and finishes every live pod of the run with stdout.
func (h *harness) finishLivePods(runName, stdout string) int {
	h.t.Helper()
	n := 0
	for _, pod := range h.livePods(runName) {
		h.startPod(pod)
		h.finishPod(pod, 0, stdout, "Completed")
		n++
	}
	return n
}

// settleAllButTheVerdict drives a Node-scope run until every execution has
// settled in DURABLE status, and stops before the pass that renders the
// verdict. That pass is where a missing record has to be noticed.
func (h *harness) settleAllButTheVerdict(runName, stdout string) {
	h.t.Helper()
	for i := 0; i < 40; i++ {
		h.reconcile(runName)
		run := h.run(runName)
		if isTerminal(run.Status.Phase) {
			h.t.Fatalf("the run reached %s before the test could intervene", run.Status.Phase)
		}
		open := false
		for _, res := range run.Status.Results {
			if !res.Phase.IsTerminal() {
				open = true
			}
		}
		if h.finishLivePods(runName, stdout) == 0 && !open && len(run.Status.Settled) > 0 {
			return
		}
	}
	h.t.Fatal("the run never settled every execution")
}

// mustParse parses an ib-write-bw report the way the reconciler does.
func mustParse(t *testing.T, stdout string) *runner.Result {
	t.Helper()
	r := runner.Parse(string(burninv1alpha1.KindIBWriteBW), stdout, 0)
	return &r
}

// A run whose settled detail no longer fits its status still renders the same
// verdict, from status.settled, and every byte of the detail is in its records.
func TestResults_BoundedStatusKeepsTheVerdictAndTheRecordsKeepTheDetail(t *testing.T) {
	nodes := []string{"spark-a", "spark-b", "spark-c"}
	h := newHarness(t,
		gb10Node(nodes[0]), gb10Node(nodes[1]), gb10Node(nodes[2]),
		smokeTest("fp4", burninv1alpha1.Threshold{Metric: "nonfiniteCount", Comparison: burninv1alpha1.EQ, Value: "0"}),
		smokeTest("fp4-again"),
		cmSink("archive", "burnin-archive"),
		profile("acceptance", []string{"archive"}, false, testRef("fp4"), testRef("fp4-again")),
		withNodeCap(newRun("run1", "acceptance", nodes...), 3),
	)
	// One byte: nothing settled fits, so every settled execution is bounded out.
	h.r.ResultsBudgetBytes = 1

	for i := 0; i < 40 && !isTerminal(h.run("run1").Status.Phase); i++ {
		h.reconcile("run1")
		h.finishLivePods("run1", fp4Stdout)
	}
	h.reconcileUntilSettled("run1")

	run := h.run("run1")
	if run.Status.Phase != burninv1alpha1.RunPassed {
		t.Fatalf("phase = %q, want Passed (settled %+v)", run.Status.Phase, run.Status.Settled)
	}
	if len(run.Status.Results) != 0 || run.Status.ResultsElided != 6 {
		t.Errorf("status.results kept %d (elided %d), want 0 kept and 6 elided", len(run.Status.Results), run.Status.ResultsElided)
	}
	want := []burninv1alpha1.SettledTest{{Test: "fp4", Phases: "PPP"}, {Test: "fp4-again", Phases: "PPP"}}
	if got, _ := json.Marshal(run.Status.Settled); string(got) != string(must(json.Marshal(want))) {
		t.Errorf("settled = %s, want %s", got, must(json.Marshal(want)))
	}
	if run.Status.Passed != 6 || run.Status.NodeCount != 3 {
		t.Errorf("passed = %d, nodeCount = %d, want 6 and 3", run.Status.Passed, run.Status.NodeCount)
	}
	for _, s := range run.Status.NodeSummaries {
		if s.Passed != 2 {
			t.Errorf("node summary %+v, want 2 passed: the summary must count executions that left status.results", s)
		}
	}

	recs := h.records("run1")
	if len(recs) != 3 {
		t.Fatalf("%d records, want one per node", len(recs))
	}
	for _, node := range nodes {
		rec := recs[node]
		if rec == nil {
			t.Fatalf("no record for %s", node)
		}
		if len(rec.Spec.Results) != 2 {
			t.Errorf("%s record holds %d results, want 2", node, len(rec.Spec.Results))
		}
		for _, res := range rec.Spec.Results {
			if res.Phase != burninv1alpha1.RunPassed || res.Metrics["throughputTflops"] != "104.37" || len(res.Attempts) != 1 {
				t.Errorf("%s record entry %s is not the full detail: %+v", node, res.Name, res)
			}
		}
		owner := metav1.GetControllerOf(rec)
		if owner == nil || owner.UID != run.UID || owner.Kind != "BurnInRun" {
			t.Errorf("%s record is not controller-owned by the run: %+v", node, rec.OwnerReferences)
		}
		if rec.Spec.RunUID != string(run.UID) || rec.Labels[labelRun()] != "run1" {
			t.Errorf("%s record does not identify its run: uid %q labels %v", node, rec.Spec.RunUID, rec.Labels)
		}
	}

	// The terminal envelope still carries every execution in full.
	var env contract.Envelope
	for _, e := range h.envelopesWithReason("burnin-archive", contract.ReasonPhaseChanged) {
		if e.Phase == string(burninv1alpha1.RunPassed) {
			env = e
		}
	}
	if env.Phase != string(burninv1alpha1.RunPassed) || len(env.Results) != 6 {
		t.Fatalf("terminal envelope phase %s with %d results, want Passed with 6", env.Phase, len(env.Results))
	}
	for _, r := range env.Results {
		if r.Metrics["throughputTflops"] != "104.37" {
			t.Errorf("envelope result %s/%v lost its detail: %+v", r.Name, r.Nodes, r.Metrics)
		}
	}
}

func must(b []byte, err error) []byte {
	if err != nil {
		panic(err)
	}
	return b
}

// A record that is gone when the verdict is rendered, for an execution whose
// status holds only its phase, makes that execution UNJUDGED — never Passed.
// One left by an earlier run of the same name is the same as none.
func TestResults_AMissingOrStaleRecordNeverPassesARun(t *testing.T) {
	for _, tc := range []struct {
		name   string
		damage func(t *testing.T, h *harness, rec *burninv1alpha1.BurnInResult)
	}{
		{"deleted", func(t *testing.T, h *harness, rec *burninv1alpha1.BurnInResult) {
			if err := h.c.Delete(context.Background(), rec); err != nil {
				t.Fatal(err)
			}
		}},
		{"from another run", func(t *testing.T, h *harness, rec *burninv1alpha1.BurnInResult) {
			rec.Spec.RunUID = "uid-an-earlier-run1"
			if err := h.c.Update(context.Background(), rec); err != nil {
				t.Fatal(err)
			}
		}},
		{"disagreeing with status", func(t *testing.T, h *harness, rec *burninv1alpha1.BurnInResult) {
			rec.Spec.Results[0].Phase = burninv1alpha1.RunFailed
			if err := h.c.Update(context.Background(), rec); err != nil {
				t.Fatal(err)
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t,
				gb10Node("spark-a"), gb10Node("spark-b"),
				smokeTest("fp4"),
				profile("acceptance", nil, false, testRef("fp4")),
				withNodeCap(newRun("run1", "acceptance", "spark-a", "spark-b"), 2),
			)
			h.r.ResultsBudgetBytes = 1
			h.settleAllButTheVerdict("run1", fp4Stdout)

			tc.damage(t, h, h.records("run1")["spark-a"])
			h.reconcileUntilSettled("run1")

			run := h.run("run1")
			if run.Status.Phase == burninv1alpha1.RunPassed {
				t.Fatalf("the run PASSED with spark-a's evidence %s", tc.name)
			}
			if run.Status.Phase != burninv1alpha1.RunError {
				t.Errorf("phase = %q, want Error: the node is unjudged, not condemned", run.Status.Phase)
			}
			if got := run.Status.Settled[0].Phases; got != "EP" {
				t.Errorf("settled = %q, want EP", got)
			}
			// The record is rewritten to say what the status now says, so the
			// two agree again and the envelope explains itself.
			rec := h.records("run1")["spark-a"]
			if rec == nil || len(rec.Spec.Results) != 1 || rec.Spec.Results[0].Phase != burninv1alpha1.RunError ||
				!strings.Contains(rec.Spec.Results[0].Message, "UNJUDGED") {
				t.Errorf("spark-a's record was not rewritten to the unjudged verdict: %+v", rec)
			}
		})
	}
}

// When status.results still holds the execution in full, nothing was lost: a
// missing record is rewritten from it and the run passes.
func TestResults_AMissingRecordIsRepairedFromAFullStatus(t *testing.T) {
	h := newHarness(t,
		gb10Node("spark-a"), gb10Node("spark-b"),
		smokeTest("fp4"),
		profile("acceptance", nil, false, testRef("fp4")),
		withNodeCap(newRun("run1", "acceptance", "spark-a", "spark-b"), 2),
	)
	h.settleAllButTheVerdict("run1", fp4Stdout)
	if err := h.c.Delete(context.Background(), h.records("run1")["spark-a"]); err != nil {
		t.Fatal(err)
	}
	h.reconcileUntilSettled("run1")

	run := h.run("run1")
	if run.Status.Phase != burninv1alpha1.RunPassed {
		t.Fatalf("phase = %q, want Passed", run.Status.Phase)
	}
	if len(run.Status.Results) != 2 || run.Status.ResultsElided != 0 {
		t.Errorf("a small run must keep status.results whole: %d kept, %d elided", len(run.Status.Results), run.Status.ResultsElided)
	}
	rec := h.records("run1")["spark-a"]
	if rec == nil || len(rec.Spec.Results) != 1 || rec.Spec.Results[0].Metrics["throughputTflops"] != "104.37" {
		t.Errorf("spark-a's record was not rewritten from status: %+v", rec)
	}
}

// The ORDER: a record is written before the status that settles it. If the
// record cannot be written, the status is not, so the run never durably
// references detail that does not exist — and the pod is still there to be
// harvested again.
func TestResults_NoStatusSettlesAnExecutionWhoseRecordWasNotWritten(t *testing.T) {
	h := newHarness(t,
		gb10Node("spark-a"),
		smokeTest("fp4"),
		profile("acceptance", nil, false, testRef("fp4")),
		newRun("run1", "acceptance", "spark-a"),
	)
	h.reconcile("run1")
	h.reconcile("run1")
	h.finishLivePods("run1", fp4Stdout)

	refuse := errors.New("refused")
	inner := h.c
	h.r.Client = interceptor.NewClient(inner.(client.WithWatch), interceptor.Funcs{
		Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			if _, ok := obj.(*burninv1alpha1.BurnInResult); ok {
				return refuse
			}
			return c.Create(ctx, obj, opts...)
		},
	})
	_, err := h.r.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "burnin", Name: "run1"}})
	if !errors.Is(err, refuse) {
		t.Fatalf("reconcile error = %v, want the refused record write", err)
	}
	run := h.run("run1")
	if len(run.Status.Settled) != 0 || run.Status.Passed != 0 {
		t.Errorf("the status settled an execution with no record: settled %+v, passed %d", run.Status.Settled, run.Status.Passed)
	}
	for _, res := range run.Status.Results {
		if res.Phase.IsTerminal() {
			t.Errorf("result %s is %s in durable status with no record", res.Name, res.Phase)
		}
	}
	if len(h.allPods("run1")) != 1 {
		t.Errorf("the pod must survive to be harvested again")
	}

	// With the apiserver back, the same pod is harvested again and the run
	// passes: the retry is idempotent.
	h.r.Client = inner
	h.reconcileUntilSettled("run1")
	if got := h.run("run1").Status.Phase; got != burninv1alpha1.RunPassed {
		t.Fatalf("phase after recovery = %q, want Passed", got)
	}
	if recs := h.records("run1"); len(recs) != 1 || len(recs["spark-a"].Spec.Results) != 1 {
		t.Errorf("records after recovery = %+v, want one entry", recs)
	}
}

// Issue #121: a Group execution's verdict is about the collective, and its
// Metrics are the per-key election the gates read. What each NODE measured is
// kept on that node's own record, under registered names only, and never in
// the run's status.
func TestResults_GroupRecordsEachNodesOwnReadings(t *testing.T) {
	nodes := []string{"spark-a", "spark-b", "spark-c"}
	h := newHarness(t,
		gb10Node(nodes[0]), gb10Node(nodes[1]), gb10Node(nodes[2]),
		groupTest("nccl-group"),
		profile("acceptance", nil, false, testRef("nccl-group")),
		groupRun("run1", "acceptance", nodes...),
	)
	h.startGroup("run1", len(nodes))
	temps := []string{"70", "72", "95"}
	h.finishPod(h.rankPod("run1", 0), 0, "gpu_temp_c="+temps[0]+"\nvendor_widget_count=3\n"+ncclRootStdout, "Completed")
	for rank := 1; rank < len(nodes); rank++ {
		h.finishPod(h.rankPod("run1", rank), 0, "gpu_temp_c="+temps[rank]+"\n"+ncclWorkerStdout, "Completed")
	}
	h.reconcileUntilSettled("run1")

	run := h.run("run1")
	if run.Status.Phase != burninv1alpha1.RunPassed {
		t.Fatalf("phase = %q, want Passed: %+v", run.Status.Phase, run.Status.Results)
	}
	if got := run.Status.Results[0].Metrics["gpuTempC"]; got != "95" {
		t.Errorf("combined gpuTempC = %q, want 95 (the registered Max)", got)
	}
	raw, _ := json.Marshal(run.Status)
	if strings.Contains(string(raw), "nodeMetrics") || strings.Contains(string(raw), "\"70\"") {
		t.Errorf("per-node readings leaked into the run's status: %s", raw)
	}

	recs := h.records("run1")
	if len(recs[nodes[0]].Spec.Results) != 1 {
		t.Fatalf("rank 0's record holds %d results, want the one collective", len(recs[nodes[0]].Spec.Results))
	}
	for i, node := range nodes {
		rec := recs[node]
		if rec == nil || len(rec.Spec.NodeMetrics) != 1 {
			t.Fatalf("%s: record %+v, want one per-node metric set", node, rec)
		}
		set := rec.Spec.NodeMetrics[0]
		if set.Test != "nccl-group" || !sameNodes(set.Nodes, nodes) {
			t.Errorf("%s: metric set names %s %v, want the collective", node, set.Test, set.Nodes)
		}
		if set.Metrics["gpuTempC"] != temps[i] {
			t.Errorf("%s: gpuTempC = %q, want its own %s", node, set.Metrics["gpuTempC"], temps[i])
		}
		for k := range set.Metrics {
			if _, ok := contract.Lookup(k); !ok {
				t.Errorf("%s: unregistered metric %q in the per-node map", node, k)
			}
		}
		if i > 0 && len(rec.Spec.Results) != 0 {
			t.Errorf("%s: a non-root rank's record must not duplicate the collective's result", node)
		}
	}
	if _, ok := recs[nodes[0]].Spec.NodeMetrics[0].Metrics["busBandwidthGBs"]; !ok {
		t.Errorf("rank 0's own bus bandwidth reading is missing from its per-node set")
	}
}

// The same for the two ends of a link.
func TestResults_PairRecordsEachEndsOwnReadings(t *testing.T) {
	server := pairSide{node: "spark-a", result: mustParse(t, "gpu_temp_c=60\n")}
	client := pairSide{node: "spark-b", result: mustParse(t, "gpu_temp_c=81\n"+ibClientStdout)}
	out := combinePair(server, client, nil, &burninv1alpha1.BurnInTestSpec{})
	if out.PerNode["spark-a"]["gpuTempC"] != "60" || out.PerNode["spark-b"]["gpuTempC"] != "81" {
		t.Errorf("per-end readings = %+v", out.PerNode)
	}
}

func TestResults_BoundingDropsPassesFirstAndKeepsWhatHasNoOtherRecord(t *testing.T) {
	results := []burninv1alpha1.TestResult{
		{Name: "a", Kind: "k", Phase: burninv1alpha1.RunPassed, Nodes: []string{"n1"}, Message: strings.Repeat("x", 100)},
		{Name: "a", Kind: "k", Phase: burninv1alpha1.RunFailed, Nodes: []string{"n2"}, Message: strings.Repeat("x", 100)},
		{Name: "a", Kind: "k", Phase: burninv1alpha1.RunRunning, Nodes: []string{"n3"}},
		{Name: burninv1alpha1.SyntheticResultResolve, Phase: burninv1alpha1.RunError},
		{Name: "a", Kind: "k", Phase: burninv1alpha1.RunPassed, Nodes: []string{"n4"}, Elided: true},
		{Name: "b", Kind: "k", Phase: burninv1alpha1.RunPassed, Nodes: []string{"n5"}},
	}
	covered := map[*burninv1alpha1.TestResult]bool{&results[0]: true, &results[1]: true}
	always := resultSize(&results[2]) + resultSize(&results[3]) + resultSize(&results[5])
	budget := always + resultSize(&results[1])

	kept, elided := boundResults(results, covered, budget)
	var names []string
	for _, r := range kept {
		names = append(names, string(r.Phase)+"/"+strings.Join(r.Nodes, ""))
	}
	// In order; the Failed one kept over the Passed one; the stand-in never
	// persisted; the uncovered pass kept because nothing else holds its phase.
	if got, want := strings.Join(names, ","), "Failed/n2,Running/n3,Error/,Passed/n5"; got != want {
		t.Errorf("kept %s, want %s", got, want)
	}
	if elided != 2 {
		t.Errorf("elided = %d, want 2", elided)
	}

	if kept, elided := boundResults(results[:4], covered, 1<<20); len(kept) != 4 || elided != 0 {
		t.Errorf("a status that fits must be kept whole: %d kept, %d elided", len(kept), elided)
	}
}

// A ledger is merged, never recomputed: a writer handed a run whose stand-ins
// were never hydrated cannot erase a verdict by leaving it out.
func TestResults_TheLedgerNeverForgetsASettledExecution(t *testing.T) {
	p := &plan{Targets: []string{"n1", "n2", "n3"}, Tests: []plannedTest{{Name: "a"}, {Name: "g", Spec: burninv1alpha1.BurnInTestSpec{Scope: burninv1alpha1.ScopeGroup}}}}
	run := &burninv1alpha1.BurnInRun{}
	run.Status.Settled = []burninv1alpha1.SettledTest{{Test: "a", Phases: "F.?"}, {Test: "gone", Phases: "P"}}
	run.Status.Results = []burninv1alpha1.TestResult{
		{Name: "a", Phase: burninv1alpha1.RunPassed, Nodes: []string{"n2"}, Kind: "k"},
		{Name: "a", Phase: burninv1alpha1.RunRunning, Nodes: []string{"n3"}, Kind: "k"},
		{Name: "g", Phase: burninv1alpha1.RunSkipped, Nodes: []string{"n1", "n2", "n3"}, Kind: "k"},
	}
	got, _ := settledLedger(run, p)
	want := []burninv1alpha1.SettledTest{{Test: "a", Phases: "FP."}, {Test: "g", Phases: "S"}}
	if string(must(json.Marshal(got))) != string(must(json.Marshal(want))) {
		t.Errorf("ledger = %+v, want %+v", got, want)
	}

	// Hydration reads it back: n1 gets a stand-in, n2 and n3 keep theirs.
	run.Status.Settled = got
	hydrate(run, p)
	hydrate(run, p)
	if len(run.Status.Results) != 4 {
		t.Fatalf("hydrated %d results, want 4 (idempotent): %+v", len(run.Status.Results), run.Status.Results)
	}
	stub := run.Status.Results[3]
	if !stub.Elided || stub.Phase != burninv1alpha1.RunFailed || stub.Nodes[0] != "n1" {
		t.Errorf("stand-in = %+v", stub)
	}
}
