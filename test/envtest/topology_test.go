package envtest

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/types"

	burninv1alpha1 "github.com/baldwinSPC/glimmer-burnin/api/v1alpha1"
)

// Scale-up domains, rails and feeds, against a real apiserver.
//
// The CRD must keep spec.scaleUpDomain (a pruned field would silently drop the
// constraint) and status.topologyVerdicts, and the split check lists a
// domain's members through the uncached reader.

// topoNode creates a racked node with a scale-up domain, rails and feeds.
func topoNode(t *testing.T, name, rack, domain, rails, feeds string) {
	t.Helper()
	newRackNode(t, name, rack, 0)
	node := getNode(t, name)
	node.Labels[burninv1alpha1.LabelScaleUpDomainKey()] = domain
	node.Annotations = map[string]string{
		burninv1alpha1.AnnotationFabricRailsKey(): rails,
		burninv1alpha1.AnnotationPowerFeedsKey():  feeds,
	}
	if err := admin.Update(context.Background(), node); err != nil {
		t.Fatalf("label node %s: %v", name, err)
	}
}

func TestRackScopeRollsUpByDomainRailAndFeed(t *testing.T) {
	ns := newNamespace(t)
	rack := uniqueRack(t)
	domain := fmt.Sprintf("domain-%d", uniq.Add(1))
	a, b := nodeName(t, "dom-a"), nodeName(t, "dom-b")
	topoNode(t, a, rack, domain, "rail0,rail1", "A,B")
	topoNode(t, b, rack, domain, "rail1", "B")

	racked := func(r *burninv1alpha1.BurnInRun) {
		r.Spec.MaxConcurrentNodes = int32p(2)
		r.Spec.Racks = &burninv1alpha1.RackPolicy{TopologyKey: rackKey}
	}
	create(t,
		customTest(ns, "tray-smoke", func(bt *burninv1alpha1.BurnInTest) { bt.Spec.Scope = burninv1alpha1.ScopeRack }),
		profile(ns, "rack", nil, burninv1alpha1.ProfileTest{TestRef: "tray-smoke"}),
		runFor(ns, "whole", "rack", []string{a, b}, racked),
	)
	d := newDriver(t, ns)
	d.reconcilerOver(admin)
	d.script("tray-smoke", script{stdout: "miscompares=0\n"})
	d.script("tray-smoke@"+b, script{stdout: "miscompares=3\n", exitCode: 1})

	run := d.run("whole", 20)
	if run.Status.Phase != burninv1alpha1.RunFailed {
		t.Fatalf("phase = %q, want Failed: %s", run.Status.Phase, summarise(run))
	}
	got := map[string]burninv1alpha1.RunPhase{}
	for _, v := range run.Status.TopologyVerdicts {
		got[string(v.Kind)+"/"+v.Name] = v.Phase
	}
	want := map[string]burninv1alpha1.RunPhase{
		"ScaleUpDomain/" + domain: burninv1alpha1.RunFailed,
		"FabricRail/rail0":        burninv1alpha1.RunPassed,
		"FabricRail/rail1":        burninv1alpha1.RunFailed,
		"PowerFeed/A":             burninv1alpha1.RunPassed,
		"PowerFeed/B":             burninv1alpha1.RunFailed,
	}
	if len(got) != len(want) {
		t.Fatalf("topologyVerdicts = %v, want %v", got, want)
	}
	for k, p := range want {
		if got[k] != p {
			t.Errorf("%s = %q, want %q", k, got[k], p)
		}
	}
	// The failing node is held out of service under the default onFailure
	// (KeepCordoned, #896); the passing one is given back.
	assertFullyReleased(t, run, a)
	if held := getNode(t, b); !held.Spec.Unschedulable {
		t.Errorf("node %s failed and was released; the default onFailure keeps it cordoned", b)
	} else if _, ok := held.Annotations[burninv1alpha1.AnnotationFailureHoldKey()]; !ok {
		t.Errorf("node %s is cordoned without the failure-hold record", b)
	}
}

// A Rack-scope run over part of a domain is refused at start, naming the
// member left out; a Same-domain Group across two domains is refused too.
func TestScaleUpDomainsAreRespectedAtStart(t *testing.T) {
	ns := newNamespace(t)
	rack := uniqueRack(t)
	d1 := fmt.Sprintf("domain-%d", uniq.Add(1))
	d2 := fmt.Sprintf("domain-%d", uniq.Add(1))
	a, b, c := nodeName(t, "split-a"), nodeName(t, "split-b"), nodeName(t, "split-c")
	topoNode(t, a, rack, d1, "", "")
	topoNode(t, b, rack, d1, "", "")
	topoNode(t, c, rack, d2, "", "")

	capped := func(r *burninv1alpha1.BurnInRun) {
		r.Spec.MaxConcurrentNodes = int32p(2)
		r.Spec.Racks = &burninv1alpha1.RackPolicy{TopologyKey: rackKey}
	}
	create(t,
		customTest(ns, "tray-smoke", func(bt *burninv1alpha1.BurnInTest) { bt.Spec.Scope = burninv1alpha1.ScopeRack }),
		customTest(ns, "collective", func(bt *burninv1alpha1.BurnInTest) {
			bt.Spec.Scope = burninv1alpha1.ScopeGroup
			bt.Spec.ScaleUpDomain = burninv1alpha1.ScaleUpDomainSame
		}),
		profile(ns, "rack", nil, burninv1alpha1.ProfileTest{TestRef: "tray-smoke"}),
		profile(ns, "group", nil, burninv1alpha1.ProfileTest{TestRef: "collective"}),
		runFor(ns, "split", "rack", []string{a}, capped),
		runFor(ns, "across", "group", []string{b, c}, capped),
	)
	var stored burninv1alpha1.BurnInTest
	if err := admin.Get(context.Background(), types.NamespacedName{Namespace: ns, Name: "collective"}, &stored); err != nil {
		t.Fatal(err)
	}
	if stored.Spec.ScaleUpDomain != burninv1alpha1.ScaleUpDomainSame {
		t.Fatalf("the CRD dropped spec.scaleUpDomain: %q", stored.Spec.ScaleUpDomain)
	}

	d := newDriver(t, ns)
	d.reconcilerOver(admin)

	split := d.run("split", 6)
	if split.Status.Phase != burninv1alpha1.RunError || len(d.pods("split")) != 0 {
		t.Fatalf("split = %q with %d pod(s), want Error before any pod: %s",
			split.Status.Phase, len(d.pods("split")), summarise(split))
	}
	if s := summarise(split); !strings.Contains(s, "part of scale-up domain") || !strings.Contains(s, b) {
		t.Errorf("the refusal does not name %s: %s", b, s)
	}
	assertFullyReleased(t, split, a)

	across := d.run("across", 6)
	if across.Status.Phase != burninv1alpha1.RunError || len(d.pods("across")) != 0 {
		t.Fatalf("across = %q with %d pod(s), want Error before any pod: %s",
			across.Status.Phase, len(d.pods("across")), summarise(across))
	}
	if s := summarise(across); !strings.Contains(s, "span scale-up domains") {
		t.Errorf("the refusal does not say the group spans domains: %s", s)
	}
}
