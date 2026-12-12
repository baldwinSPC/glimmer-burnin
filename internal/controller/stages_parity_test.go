package controller

import (
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	burninv1alpha1 "github.com/baldwinSPC/glimmer-burnin/api/v1alpha1"
	burninplan "github.com/baldwinSPC/glimmer-burnin/pkg/plan"
)

// `burnin run` runs a mixed-load stage with pkg/plan's rules and fold. A stage
// one path refuses and the other runs, a window pinned differently, or a fold
// that reads the same members differently is two answers to one profile, so the
// two copies are held to each other here.
func TestStageRulesAndFoldAgreeWithTheCLIs(t *testing.T) {
	two := int32(2)
	m := func(name, stage string, d int32) plannedTest {
		return plannedTest{Name: name, Stage: stage, Spec: burninv1alpha1.BurnInTestSpec{Kind: burninv1alpha1.KindCustom, DurationSeconds: d}}
	}
	plans := [][]plannedTest{
		{m("a", "mix", 300), m("b", "mix", 900), m("c", "", 60)},
		{m("a", "mix", 300), m("b", "mix", 0)},
		{m("a", "mix", 60), m("x", "", 60), m("b", "mix", 60)},
		{m("a", "mix", 60)},
		func() []plannedTest {
			b := m("b", "mix", 3600)
			b.Spec.Soak = &burninv1alpha1.SoakSpec{SegmentSeconds: 900}
			return []plannedTest{m("a", "mix", 60), b}
		}(),
		func() []plannedTest {
			b := m("b", "mix", 60)
			b.Spec.RepeatCount = &two
			return []plannedTest{m("a", "mix", 60), b}
		}(),
		func() []plannedTest {
			b := m("b", "mix", 60)
			b.Spec.Kind = burninv1alpha1.KindComputeSmoke
			return []plannedTest{m("a", "mix", 600), b}
		}(),
	}
	for i, tests := range plans {
		op := &plan{Tests: append([]plannedTest(nil), tests...)}
		cli := append([]plannedTest(nil), tests...)
		opErr := planStages(op, "", "")
		cliErr := burninplan.PlanStages(cli)
		if (opErr == nil) != (cliErr == nil) {
			t.Errorf("plan %d: operator %v, plan.PlanStages %v", i, opErr, cliErr)
			continue
		}
		if opErr != nil {
			continue
		}
		byName := map[string]int32{}
		for _, ct := range cli {
			byName[ct.Name] = ct.Spec.DurationSeconds
		}
		for _, ot := range op.Tests {
			if byName[ot.Name] != ot.Spec.DurationSeconds {
				t.Errorf("plan %d: %s pinned to %d by the operator, %d by plan.PlanStages",
					i, ot.Name, ot.Spec.DurationSeconds, byName[ot.Name])
			}
		}
	}

	t0 := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	members := []plannedTest{m("a", "mix", 60), m("b", "mix", 60)}
	at := func(s int) *metav1.Time { v := metav1.NewTime(t0.Add(time.Duration(s) * time.Second)); return &v }
	res := func(name string, phase burninv1alpha1.RunPhase, from, to int) *burninv1alpha1.TestResult {
		return &burninv1alpha1.TestResult{Name: name, Phase: phase, Message: "m-" + name, StartedAt: at(from), FinishedAt: at(to)}
	}
	cases := [][]*burninv1alpha1.TestResult{
		{res("a", burninv1alpha1.RunPassed, 0, 60), res("b", burninv1alpha1.RunPassed, 5, 65)},
		{res("a", burninv1alpha1.RunPassed, 0, 60), res("b", burninv1alpha1.RunPassed, 60, 120)},
		{res("a", burninv1alpha1.RunFailed, 0, 60), res("b", burninv1alpha1.RunError, 5, 65)},
		{res("a", burninv1alpha1.RunPassed, 0, 60), res("b", burninv1alpha1.RunSkipped, 0, 1)},
		{res("a", burninv1alpha1.RunCancelled, 0, 60), res("b", burninv1alpha1.RunPassed, 0, 60)},
	}
	for i, rs := range cases {
		want := foldStage("mix", "n1", members, rs, t0)
		folded := make([]burninplan.StageMember, 0, len(rs))
		for _, r := range rs {
			folded = append(folded, burninplan.StageMember{
				Name: r.Name, Phase: r.Phase, Message: r.Message, FinishedAt: r.FinishedAt.Time,
				FinalStart: r.StartedAt.Time, FinalEnd: r.FinishedAt.Time,
			})
		}
		got := burninplan.FoldStage("mix", "n1", burninplan.StageWindow(members), folded, t0)
		if got.Phase != want.Phase || got.Message != want.Message || got.OverlapSeconds != want.OverlapSeconds ||
			got.WindowSeconds != want.WindowSeconds || (got.OverlapStartedAt == nil) != (want.OverlapStartedAt == nil) {
			t.Errorf("case %d:\n operator %+v\n plan     %+v", i, want, got)
		}
	}
}
