package envtest

import (
	"context"
	"fmt"
	"strings"
	"testing"

	burninv1alpha1 "github.com/baldwinSPC/glimmer-burnin/api/v1alpha1"
)

// Per-test power shares (spec.powerPercent), against a real apiserver: the
// schema bounds, a stage budgeted at the sum of its members' shares, a stage
// with one unset member budgeted at the whole draw, and a node of unknown
// draw still refused however small the share.

func TestPowerPercentSchema(t *testing.T) {
	ctx := context.Background()
	ns := newNamespace(t)
	for _, v := range []int32{0, 101} {
		bt := customTest(ns, fmt.Sprintf("bad-%d", v), func(bt *burninv1alpha1.BurnInTest) {
			bt.Spec.PowerPercent = &v
		})
		if err := admin.Create(ctx, bt); err == nil {
			t.Errorf("the apiserver accepted powerPercent %d; a share is 1 to 100", v)
		}
	}
	ok := int32(40)
	create(t, customTest(ns, "ok", func(bt *burninv1alpha1.BurnInTest) { bt.Spec.PowerPercent = &ok }))
}

func TestARackPowerBudgetCountsAStageAtItsMembersShares(t *testing.T) {
	ns := newNamespace(t)
	rack := uniqueRack(t)
	a, b, c := nodeName(t, "ps-a"), nodeName(t, "ps-b"), nodeName(t, "ps-c")
	newRackNode(t, a, rack, 600)
	newRackNode(t, b, rack, 600)
	newRackNode(t, c, rack, 0)

	pct := func(v int32) func(*burninv1alpha1.BurnInTest) {
		return func(bt *burninv1alpha1.BurnInTest) { bt.Spec.PowerPercent = &v }
	}
	budget := func(r *burninv1alpha1.BurnInRun) {
		r.Spec.MaxConcurrentNodes = int32p(2)
		w := int64(1000)
		r.Spec.Racks = &burninv1alpha1.RackPolicy{TopologyKey: rackKey, PowerBudgetWatts: &w}
	}
	create(t,
		customTest(ns, "gpu", pct(30)),
		customTest(ns, "mem", pct(10)),
		customTest(ns, "plain", nil),
		// 30% + 10% of 600W is 240W a node: both nodes fit 1000W together.
		profile(ns, "shared", nil,
			burninv1alpha1.ProfileTest{TestRef: "gpu", Stage: "combo"},
			burninv1alpha1.ProfileTest{TestRef: "mem", Stage: "combo"}),
		// One member with no share makes the stage the whole 600W: one node.
		profile(ns, "unset", nil,
			burninv1alpha1.ProfileTest{TestRef: "gpu", Stage: "combo"},
			burninv1alpha1.ProfileTest{TestRef: "plain", Stage: "combo"}),
		runFor(ns, "shared", "shared", []string{a, b}, budget),
		runFor(ns, "unknown", "shared", []string{c}, budget),
	)
	d := newDriver(t, ns)
	d.reconcilerOver(admin)
	d.script("", script{stdout: "miscompares=0\n"})

	drive := func(name string) (most int, stamps map[string]bool) {
		stamps = map[string]bool{}
		for i := 0; i < 60; i++ {
			if _, err := d.reconcile(name); err != nil {
				t.Fatalf("%s: reconcile %d: %v", name, i, err)
			}
			if n := countCordoned(t, a, b); n > most {
				most = n
			}
			for _, n := range []string{a, b} {
				if v, ok := getNode(t, n).Annotations[burninv1alpha1.AnnotationLoadPercentKey()]; ok {
					stamps[v] = true
				}
			}
			if isTerminalPhase(getRun(t, ns, name).Status.Phase) {
				break
			}
			d.playKubelet(name)
		}
		run := d.run(name, 10)
		if run.Status.Phase != burninv1alpha1.RunPassed {
			t.Fatalf("%s phase = %q, want Passed: %s", name, run.Status.Phase, summarise(run))
		}
		assertFullyReleased(t, run, a, b)
		for _, n := range []string{a, b} {
			if v, ok := getNode(t, n).Annotations[burninv1alpha1.AnnotationLoadPercentKey()]; ok {
				t.Errorf("%s: node %s still carries %s=%s after release", name, n,
					burninv1alpha1.AnnotationLoadPercentKey(), v)
			}
		}
		return most, stamps
	}

	if most, stamps := drive("shared"); most != 2 {
		t.Errorf("shared: %d node(s) loaded at once; two nodes at 40%% of 600W fit a 1000W rack budget", most)
	} else if len(stamps) != 1 || !stamps["40"] {
		t.Errorf("shared: load-percent stamps seen = %v, want only 40", stamps)
	}
	// Created once "shared" is done, so admission does not refuse it as busy.
	create(t, runFor(ns, "unset", "unset", []string{a, b}, budget))
	if most, stamps := drive("unset"); most != 1 {
		t.Errorf("unset: %d node(s) loaded at once; a stage with an unset member counts the whole 600W", most)
	} else if len(stamps) != 0 {
		t.Errorf("unset: load-percent stamps seen = %v, want none for a whole-draw run", stamps)
	}

	unknown := d.run("unknown", 4)
	if unknown.Status.Phase != burninv1alpha1.RunError {
		t.Fatalf("unknown phase = %q, want Error: a share of an unknown draw is still unknown", unknown.Status.Phase)
	}
	if !strings.Contains(resultMessages(unknown), burninv1alpha1.AnnotationNodePowerWatts) {
		t.Errorf("results = %s, want the refusal to name the missing annotation", summarise(unknown))
	}
	if len(d.pods("unknown")) != 0 || getNode(t, c).Spec.Unschedulable {
		t.Error("a run refused at start touched its node")
	}
}

// Across runs: two runs in different namespaces, one node each, under a
// facility ceiling of 1000W with 600W nodes. At 40% each, the second run reads
// the first's node at its load-percent stamp (240W) and loads beside it; with
// no shares it would be held.
func TestAFacilityCeilingCountsAnotherRunsNodeAtItsStampedShare(t *testing.T) {
	rack := fmt.Sprintf("rack-%d", uniq.Add(1))
	nodeA, nodeB := nodeName(t, "psc-a"), nodeName(t, "psc-b")
	for _, n := range []string{nodeA, nodeB} {
		node := newNode(t, n)
		node.Labels["burnin-test/rack"] = rack
		if err := admin.Update(context.Background(), node); err != nil {
			t.Fatalf("label node: %v", err)
		}
	}
	maxW, nodeW := int64(1000), int64(600)
	newCeiling(t, rack, burninv1alpha1.BurnInFacilityCeilingSpec{
		NodeSelector: map[string]string{"burnin-test/rack": rack},
		TopologyKey:  "burnin-test/rack",
		MaxWatts:     &maxW,
		NodeWatts:    &nodeW,
	})
	setup := func(node string) *driver {
		ns := newNamespace(t)
		g, m := int32(30), int32(10)
		create(t,
			customTest(ns, "gpu", func(bt *burninv1alpha1.BurnInTest) { bt.Spec.PowerPercent = &g }),
			customTest(ns, "mem", func(bt *burninv1alpha1.BurnInTest) { bt.Spec.PowerPercent = &m }),
			profile(ns, "shared", nil,
				burninv1alpha1.ProfileTest{TestRef: "gpu", Stage: "combo"},
				burninv1alpha1.ProfileTest{TestRef: "mem", Stage: "combo"}),
			runFor(ns, "run", "shared", []string{node}, nil),
		)
		d := newDriver(t, ns)
		d.script("", script{stdout: "miscompares=0\n"})
		d.reconcilerOver(asShippedServiceAccount(t))
		return d
	}
	first, second := setup(nodeA), setup(nodeB)
	for i := 0; i < 3; i++ {
		if _, err := first.reconcile("run"); err != nil {
			t.Fatalf("first: %v%s", err, forbiddenHint(err))
		}
	}
	if len(first.pods("run")) != 2 {
		t.Fatalf("the first run has %d pods, want its stage's 2 members loading the rack", len(first.pods("run")))
	}
	if v := getNode(t, nodeA).Annotations[burninv1alpha1.AnnotationLoadPercentKey()]; v != "40" {
		t.Fatalf("node %s %s = %q, want 40", nodeA, burninv1alpha1.AnnotationLoadPercentKey(), v)
	}
	for i := 0; i < 3; i++ {
		if _, err := second.reconcile("run"); err != nil {
			t.Fatalf("second: %v%s", err, forbiddenHint(err))
		}
	}
	if n := len(second.pods("run")); n != 2 {
		t.Fatalf("the second run has %d pods; two nodes at 40%% of 600W fit a 1000W ceiling", n)
	}
	for _, d := range []*driver{first, second} {
		if run := d.run("run", 40); run.Status.Phase != burninv1alpha1.RunPassed {
			t.Fatalf("run = %q: %s", run.Status.Phase, summarise(run))
		}
	}
}
