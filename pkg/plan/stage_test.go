// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package plan

import (
	"strings"
	"testing"
	"time"

	api "github.com/baldwinSPC/glimmer-burnin/api/v1alpha1"
)

func member(name, stage string, duration int32) Test {
	return Test{Name: name, Stage: stage, Spec: api.BurnInTestSpec{Kind: api.KindCustom, DurationSeconds: duration}}
}

func TestPlanStages_PinsTheLongestWindow(t *testing.T) {
	tests := []Test{member("a", "mix", 300), member("b", "mix", 0), member("c", "", 60)}
	if err := PlanStages(tests); err != nil {
		t.Fatal(err)
	}
	if tests[0].Spec.DurationSeconds != 600 || tests[1].Spec.DurationSeconds != 600 {
		t.Errorf("windows = %d, %d; want both pinned to the default 600 (b's unset duration is the longest)",
			tests[0].Spec.DurationSeconds, tests[1].Spec.DurationSeconds)
	}
	if tests[2].Spec.DurationSeconds != 60 {
		t.Errorf("a test outside the stage was changed")
	}
}

func TestPlanStages_Refusals(t *testing.T) {
	two := int32(2)
	cases := []struct {
		name  string
		tests []Test
		want  string
	}{
		{"not adjacent", []Test{member("a", "mix", 60), member("x", "", 60), member("b", "mix", 60)}, "adjacent"},
		{"one member", []Test{member("a", "mix", 60)}, "one member"},
		{"pair scope", func() []Test {
			b := member("b", "mix", 60)
			b.Spec.Scope = api.ScopePair
			return []Test{member("a", "mix", 60), b}
		}(), "Pair scope"},
		{"out of band", func() []Test {
			b := member("b", "mix", 60)
			b.Spec.Redfish = &api.RedfishSpec{}
			return []Test{member("a", "mix", 60), b}
		}(), "out-of-band"},
		{"segmented", func() []Test {
			b := member("b", "mix", 3600)
			b.Spec.Soak = &api.SoakSpec{SegmentSeconds: 900}
			return []Test{member("a", "mix", 60), b}
		}(), "segmented soak"},
		{"repeated", func() []Test {
			b := member("b", "mix", 60)
			b.Spec.RepeatCount = &two
			return []Test{member("a", "mix", 60), b}
		}(), "repeats"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if err := PlanStages(c.tests); err == nil || !strings.Contains(err.Error(), c.want) {
				t.Errorf("err = %v, want one containing %q", err, c.want)
			}
		})
	}
}

// FAIL CLOSED: members that each passed, but never at the same time, are no
// evidence about the combined load.
func TestFoldStage_PassesThatNeverOverlappedAreError(t *testing.T) {
	t0 := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	m := func(name string, from, to int) StageMember {
		return StageMember{Name: name, Phase: api.RunPassed, FinishedAt: t0.Add(time.Duration(to) * time.Second),
			FinalStart: t0.Add(time.Duration(from) * time.Second), FinalEnd: t0.Add(time.Duration(to) * time.Second)}
	}
	apart := FoldStage("mix", "n1", 60, []StageMember{m("a", 0, 60), m("b", 60, 120)}, t0)
	if apart.Phase != api.RunError || apart.OverlapSeconds != 0 || apart.OverlapStartedAt != nil {
		t.Errorf("apart = %+v, want Error with no overlap", apart)
	}
	together := FoldStage("mix", "n1", 60, []StageMember{m("a", 0, 60), m("b", 5, 65)}, t0)
	if together.Phase != api.RunPassed || together.OverlapSeconds != 55 {
		t.Errorf("together = %+v, want Passed with 55 s of overlap", together)
	}
	unknown := m("b", 0, 60)
	unknown.FinalStart = time.Time{}
	if got := FoldStage("mix", "n1", 60, []StageMember{m("a", 0, 60), unknown}, t0); got.Phase != api.RunError {
		t.Errorf("an unknown window counted as overlap: %+v", got)
	}
}
