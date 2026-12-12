package envtest

import (
	"context"
	"encoding/json"
	"strconv"
	"strings"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/types"

	burninv1alpha1 "github.com/baldwinSPC/glimmer-burnin/api/v1alpha1"
	"github.com/baldwinSPC/glimmer-burnin/pkg/contract"
	"github.com/baldwinSPC/glimmer-burnin/pkg/modelbaseline"
)

// probeBaseline is a BurnInBaseline for test "probe" whose linkGbps values are
// 100 101 99 100 102: median 100, MAD 1.
func probeBaseline(t *testing.T, ns string) *burninv1alpha1.BurnInBaseline {
	t.Helper()
	var in []modelbaseline.Input
	for i, v := range []string{"100", "101", "99", "100", "102"} {
		n := "ref-" + strconv.Itoa(i)
		env := contract.Envelope{
			Version: contract.Version, Reason: contract.ReasonPhaseChanged, Phase: "Passed",
			Run: contract.RunRef{UID: "uid-" + n}, Fingerprint: map[string]string{n: "kernel=6.8"},
			Results: []contract.TestResult{{Name: "probe", Kind: "custom", Scope: "Node", Phase: "Passed",
				Metrics: map[string]string{"linkGbps": v, "gpuName": "NVIDIA GB10"}}},
		}
		b, _ := json.Marshal(env)
		in = append(in, modelbaseline.Input{Name: n, Data: b})
	}
	e, err := modelbaseline.Build(in, modelbaseline.Options{Now: time.Unix(1750000000, 0)})
	if err != nil {
		t.Fatal(err)
	}
	e.Revision = 1
	data, _ := modelbaseline.Marshal(e)
	b, err := burninv1alpha1.NewBurnInBaseline(ns, data)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// The whole of #699's operator path against a REAL apiserver: the
// BurnInBaseline round-trips byte-for-byte (a pruned or re-encoded entry would
// break its digest), fromBaseline and fleetGates survive structural-schema
// pruning, the shipped ClusterRole may read baselines, the value is pinned at
// plan time, and the fleet gate records its finding at run end.
func TestFromBaselineAndFleetGateAgainstARealApiserver(t *testing.T) {
	ns := newNamespace(t)
	ctx := context.Background()
	node := nodeName(t, "fb")
	newNode(t, node)

	b := probeBaseline(t, ns)
	create(t, b)
	var got burninv1alpha1.BurnInBaseline
	if err := admin.Get(ctx, types.NamespacedName{Namespace: ns, Name: b.Name}, &got); err != nil {
		t.Fatal(err)
	}
	if _, err := got.LibraryEntry(); err != nil {
		t.Fatalf("the apiserver changed the entry: %v", err)
	}

	create(t,
		customTest(ns, "probe", func(bt *burninv1alpha1.BurnInTest) {
			bt.Spec.Thresholds = []burninv1alpha1.Threshold{{
				Metric: "linkGbps", Comparison: burninv1alpha1.GTE,
				FromBaseline: &burninv1alpha1.BaselineRule{Baseline: b.Name, RelativeTolerance: "0.05"},
			}}
			bt.Spec.FleetGates = []burninv1alpha1.FleetGate{{Metric: "linkGbps", Tail: "Low"}}
		}),
		profile(ns, "acceptance", nil, burninv1alpha1.ProfileTest{TestRef: "probe"}),
		runFor(ns, "run", "acceptance", []string{node}, nil),
	)
	var stored burninv1alpha1.BurnInTest
	if err := admin.Get(ctx, types.NamespacedName{Namespace: ns, Name: "probe"}, &stored); err != nil {
		t.Fatal(err)
	}
	if stored.Spec.Thresholds[0].FromBaseline == nil || len(stored.Spec.FleetGates) != 1 {
		t.Fatalf("the apiserver pruned the new fields: %+v", stored.Spec)
	}

	d := newDriver(t, ns)
	d.reconcilerOver(asShippedServiceAccount(t))
	d.script("", script{stdout: "linkGbps=99.5\ngpuName=NVIDIA GB10\nDONE\n"})
	run := d.run("run", 40)
	if run.Status.Phase != burninv1alpha1.RunPassed {
		t.Fatalf("phase = %s: %s", run.Status.Phase, resultMessages(run))
	}
	res := run.Status.Results[0]
	if len(res.Applied) != 1 || res.Applied[0].Value != "95" {
		t.Errorf("applied = %+v, want the derived floor 95 (100 less 5%%)", res.Applied)
	}
	// One node is too few peers: the fleet gate says so instead of passing.
	if len(res.NotEvaluated) != 1 || !strings.Contains(res.NotEvaluated[0].Reason, "INSUFFICIENT_PEERS") {
		t.Errorf("notEvaluated = %+v", res.NotEvaluated)
	}
}

func TestApiserverRejectsMalformedBaselinesAndFleetGates(t *testing.T) {
	ns := newNamespace(t)
	ctx := context.Background()
	bad := probeBaseline(t, ns)
	bad.Spec.ContentDigest = "not-a-digest"
	if err := admin.Create(ctx, bad); err == nil || !strings.Contains(err.Error(), "contentDigest") {
		t.Errorf("a malformed digest: %v", err)
	}
	for name, gate := range map[string]map[string]any{
		"tail":       {"metric": "linkGbps", "tail": "Sideways"},
		"minPeers":   {"metric": "linkGbps", "tail": "Low", "minPeers": int64(2)},
		"maxRobustZ": {"metric": "linkGbps", "tail": "Low", "maxRobustZ": "NaN"},
	} {
		u := rawTest(ns, "fg-"+strings.ToLower(name), map[string]any{"fleetGates": []any{gate}})
		if err := admin.Create(ctx, u); err == nil || !strings.Contains(err.Error(), name) {
			t.Errorf("fleet gate with bad %s: %v", name, err)
		}
	}
	u := rawTest(ns, "fb-quantile", map[string]any{"thresholds": []any{map[string]any{
		"metric": "linkGbps", "comparison": "GreaterThanOrEqual",
		"fromBaseline": map[string]any{"baseline": "x", "quantile": "1.5"},
	}}})
	if err := admin.Create(ctx, u); err == nil || !strings.Contains(err.Error(), "quantile") {
		t.Errorf("a quantile of 1.5: %v", err)
	}
}
