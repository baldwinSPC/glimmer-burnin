package envtest

import (
	"context"
	"fmt"
	"strings"
	"testing"

	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	burninv1alpha1 "github.com/baldwinSPC/glimmer-burnin/api/v1alpha1"
)

// The facility ceiling (#761), against a real apiserver: the CRD's scope and
// validation, and a run held by a ceiling through the operator's own service
// account — the cluster-wide reads the ceiling needs (every ceiling, every
// runner pod in every namespace, every run) are exactly the grants a fake
// client cannot be wrong about.

func newCeiling(t *testing.T, name string, spec burninv1alpha1.BurnInFacilityCeilingSpec) *burninv1alpha1.BurnInFacilityCeiling {
	t.Helper()
	c := &burninv1alpha1.BurnInFacilityCeiling{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: spec}
	if err := admin.Create(context.Background(), c); err != nil {
		t.Fatalf("create ceiling %s: %v", name, err)
	}
	t.Cleanup(func() { _ = admin.Delete(context.Background(), c) })
	return c
}

func TestFacilityCeilingSchema(t *testing.T) {
	ctx := context.Background()
	one := int32(1)
	w := int64(10000)

	refused := map[string]burninv1alpha1.BurnInFacilityCeilingSpec{
		"neither limit":            {TopologyKey: "rack"},
		"maxWatts with no default": {MaxWatts: &w},
		"a ramp with no interval":  {RampNodesPer: &one},
		"a ramp with no step":      {MaxLoadedNodes: &one, RampIntervalSeconds: &one},
	}
	for why, spec := range refused {
		c := &burninv1alpha1.BurnInFacilityCeiling{
			ObjectMeta: metav1.ObjectMeta{Name: fmt.Sprintf("refused-%d", uniq.Add(1))},
			Spec:       spec,
		}
		err := admin.Create(ctx, c)
		if err == nil {
			_ = admin.Delete(ctx, c)
			t.Errorf("%s: the apiserver accepted a ceiling that bounds nothing it can count", why)
		}
	}

	name := fmt.Sprintf("ok-%d", uniq.Add(1))
	newCeiling(t, name, burninv1alpha1.BurnInFacilityCeilingSpec{
		TopologyKey: "rack", MaxLoadedNodes: &one, MaxWatts: &w, NodeWatts: &w,
	})
	// A ramp alone is a bound.
	newCeiling(t, fmt.Sprintf("ramp-%d", uniq.Add(1)), burninv1alpha1.BurnInFacilityCeilingSpec{
		TopologyKey: "row", RampNodesPer: &one, RampIntervalSeconds: &one,
	})
	// Cluster-scoped: read back with no namespace at all.
	var got burninv1alpha1.BurnInFacilityCeiling
	if err := admin.Get(ctx, types.NamespacedName{Name: name}, &got); err != nil {
		t.Fatalf("get cluster-scoped ceiling: %v", err)
	}
	if got.Namespace != "" {
		t.Errorf("ceiling has namespace %q; a facility bound is not per namespace", got.Namespace)
	}
}

// Two runs in different namespaces on one rack, under a one-node ceiling: the
// second waits while the first is loading the rack, says why, and runs once the
// first is done.
func TestFacilityCeilingHoldsARunAcrossNamespaces(t *testing.T) {
	rack := fmt.Sprintf("rack-%d", uniq.Add(1))
	nodeA, nodeB := nodeName(t, "ceil-a"), nodeName(t, "ceil-b")
	for _, n := range []string{nodeA, nodeB} {
		node := newNode(t, n)
		node.Labels["burnin-test/rack"] = rack
		if err := admin.Update(context.Background(), node); err != nil {
			t.Fatalf("label node: %v", err)
		}
	}
	one := int32(1)
	newCeiling(t, rack, burninv1alpha1.BurnInFacilityCeilingSpec{
		NodeSelector:   map[string]string{"burnin-test/rack": rack},
		TopologyKey:    "burnin-test/rack",
		MaxLoadedNodes: &one,
	})

	setup := func(node string) (*driver, string) {
		ns := newNamespace(t)
		create(t,
			customTest(ns, "smoke", func(bt *burninv1alpha1.BurnInTest) {
				bt.Spec.Thresholds = []burninv1alpha1.Threshold{
					{Metric: "miscompares", Comparison: burninv1alpha1.EQ, Value: "0"},
				}
			}),
			profile(ns, "acceptance", nil, burninv1alpha1.ProfileTest{TestRef: "smoke"}),
			runFor(ns, "run", "acceptance", []string{node}, nil),
		)
		d := newDriver(t, ns)
		d.script("", script{stdout: "miscompares=0\n", exitCode: 0})
		d.reconcilerOver(asShippedServiceAccount(t))
		return d, ns
	}
	first, _ := setup(nodeA)
	second, secondNS := setup(nodeB)

	for i := 0; i < 3; i++ {
		if _, err := first.reconcile("run"); err != nil {
			t.Fatalf("first: %v%s", err, forbiddenHint(err))
		}
	}
	if len(first.pods("run")) != 1 {
		t.Fatalf("the first run has %d pods, want 1 loading the rack", len(first.pods("run")))
	}
	for i := 0; i < 3; i++ {
		if _, err := second.reconcile("run"); err != nil {
			t.Fatalf("second: %v%s", err, forbiddenHint(err))
		}
	}
	if n := len(second.pods("run")); n != 0 {
		t.Fatalf("the second run created %d pods on a rack already at its ceiling", n)
	}
	if getNode(t, nodeB).Spec.Unschedulable {
		t.Error("a held launch cordoned its node")
	}
	cond := apimeta.FindStatusCondition(getRun(t, secondNS, "run").Status.Conditions, "FacilityCeiling")
	if cond == nil || cond.Status != metav1.ConditionFalse || !strings.Contains(cond.Message, rack) {
		t.Fatalf("FacilityCeiling = %+v, want False naming the ceiling", cond)
	}

	if run := first.run("run", 40); run.Status.Phase != burninv1alpha1.RunPassed {
		t.Fatalf("first run = %q: %s", run.Status.Phase, summarise(run))
	}
	run := second.run("run", 40)
	if run.Status.Phase != burninv1alpha1.RunPassed {
		t.Fatalf("second run = %q once the rack had room: %s", run.Status.Phase, summarise(run))
	}
	cond = apimeta.FindStatusCondition(run.Status.Conditions, "FacilityCeiling")
	if cond == nil || cond.Status != metav1.ConditionTrue {
		t.Errorf("FacilityCeiling = %+v, want True once admitted", cond)
	}
}
