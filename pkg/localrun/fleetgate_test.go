package localrun

import (
	"strconv"
	"strings"
	"testing"

	api "github.com/baldwinSPC/glimmer-burnin/api/v1alpha1"
	"github.com/baldwinSPC/glimmer-burnin/pkg/contract"
)

// Results merged from six single-node runs of one profile: the slow node fails,
// the rest pass, and a node whose test errored is neither judged nor a peer.
func TestApplyFleetGatesOverMergedResults(t *testing.T) {
	tests := []PlannedTest{{Name: "gemm", Spec: api.BurnInTestSpec{Kind: api.KindGemmSweep, Scope: api.ScopeNode,
		FleetGates: []api.FleetGate{{Metric: "sustainedThroughputTflops", Tail: "Low"}}}}}
	var results []TestResult
	for i, v := range []string{"1300", "1310", "1290", "1305", "1295", "1100"} {
		results = append(results, TestResult{Name: "gemm", Kind: "gemm-sweep", Scope: api.ScopeNode, Phase: api.RunPassed,
			Nodes: []string{"mi-" + strconv.Itoa(i)}, Metrics: map[string]string{"sustainedThroughputTflops": v, "gpuName": "AMD Instinct MI300X"}})
	}
	results = append(results, TestResult{Name: "gemm", Kind: "gemm-sweep", Scope: api.ScopeNode, Phase: api.RunError,
		Nodes: []string{"mi-err"}, Metrics: map[string]string{"gpuName": "AMD Instinct MI300X"}})
	if err := ApplyFleetGates(tests, results, nil); err != nil {
		t.Fatal(err)
	}
	for _, r := range results {
		want := api.RunPassed
		switch r.Nodes[0] {
		case "mi-5":
			want = api.RunFailed
			if len(r.Violations) != 1 || r.Violations[0].Kind != string(contract.KindFleetOutlier) || !strings.Contains(r.Message, "fleet gate") {
				t.Errorf("outlier recorded as %+v %q", r.Violations, r.Message)
			}
		case "mi-err":
			want = api.RunError
			if len(r.Violations)+len(r.NotEvaluated) != 0 {
				t.Error("an errored node was judged")
			}
		}
		if r.Phase != want {
			t.Errorf("%s: %s, want %s", r.Nodes[0], r.Phase, want)
		}
	}
	bad := []PlannedTest{{Name: "gemm", Spec: api.BurnInTestSpec{FleetGates: []api.FleetGate{{Metric: "m", Tail: "Up"}}}}}
	if err := ApplyFleetGates(bad, results, nil); err == nil {
		t.Error("a malformed gate was applied")
	}
}
