// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package plan

import (
	"math"
	"strings"
	"testing"
	"time"

	api "github.com/baldwinSPC/glimmer-burnin/api/v1alpha1"
)

func soak(name string, hours int32) Test {
	return Test{Name: name, Spec: api.BurnInTestSpec{DurationSeconds: hours * 3600}}
}

func days(d time.Duration) float64 { return d.Hours() / 24 }

// The table in docs/soaks.md's arithmetic: a 72 h soak over 100 nodes.
func TestSeventyTwoHourSoakOverAHundredNodes(t *testing.T) {
	for _, tc := range []struct {
		cap      int
		wantDays float64
	}{{1, 300}, {8, 39}, {25, 12}, {100, 3}} {
		e, err := EstimateRun(EstimateInput{Tests: []Test{soak("soak", 72)}, Targets: 100, MaxConcurrentNodes: tc.cap})
		if err != nil {
			t.Fatal(err)
		}
		if got := days(e.Wall); got != tc.wantDays {
			t.Errorf("cap %d: %.2f days, want %v", tc.cap, got, tc.wantDays)
		}
		// Node-hours do not depend on the cap: the fleet pays the same either way.
		if e.NodeHours != 7200 {
			t.Errorf("cap %d: node-hours %v, want 7200", tc.cap, e.NodeHours)
		}
	}
}

func TestDocsWorkedExamples(t *testing.T) {
	// 24 h across 8 nodes at cap 2 is four days; cap 1 is eight.
	for cap, want := range map[int]float64{2: 4, 1: 8} {
		e, _ := EstimateRun(EstimateInput{Tests: []Test{soak("s", 24)}, Targets: 8, MaxConcurrentNodes: cap})
		if days(e.Wall) != want {
			t.Errorf("cap %d: %v days, want %v", cap, days(e.Wall), want)
		}
	}
	// Four precision cells multiply the middle term: sixteen days at cap 2.
	cells := []Test{soak("a", 24), soak("b", 24), soak("c", 24), soak("d", 24)}
	e, _ := EstimateRun(EstimateInput{Tests: cells, Targets: 8, MaxConcurrentNodes: 2})
	if days(e.Wall) != 16 {
		t.Errorf("four cells: %v days, want 16", days(e.Wall))
	}
}

func TestRepeatsRetriesSegmentsAndEnergy(t *testing.T) {
	rep := int32(3)
	tst := Test{Name: "x", Spec: api.BurnInTestSpec{
		DurationSeconds: 3600 + 60, // 1 h 1 min
		RepeatCount:     &rep,
		Soak:            &api.SoakSpec{SegmentSeconds: 1800}, // rounds up to 3 segments = 1.5 h
	}}
	e, err := EstimateRun(EstimateInput{
		Tests: []Test{tst}, Targets: 5, MaxConcurrentNodes: 2, RetryOnErrorLimit: 2, NodePowerWatts: 1000,
	})
	if err != nil {
		t.Fatal(err)
	}
	// 3 waves x 3 repeats x 1.5 h = 13.5 h; worst adds 2 retries per wave: 3 x 5 x 1.5 = 22.5 h.
	if e.Wall != 13*time.Hour+30*time.Minute || e.WorstWall != 22*time.Hour+30*time.Minute {
		t.Errorf("wall %v worst %v", e.Wall, e.WorstWall)
	}
	// 5 nodes x 3 repeats x 1.5 h = 22.5 node-hours at 1 kW.
	if e.NodeHours != 22.5 || math.Abs(e.KWh-22.5) > 1e-9 {
		t.Errorf("node-hours %v kWh %v", e.NodeHours, e.KWh)
	}
	if e.Tests[0].Waves != 3 {
		t.Errorf("waves %d", e.Tests[0].Waves)
	}
}

func TestEnergyOmittedWithoutPower(t *testing.T) {
	e, _ := EstimateRun(EstimateInput{Tests: []Test{soak("s", 1)}, Targets: 2})
	if e.KWh != 0 || e.WorstKWh != 0 {
		t.Errorf("energy %v without a power figure", e.KWh)
	}
}

func TestUnsetDurationIsFlagged(t *testing.T) {
	e, _ := EstimateRun(EstimateInput{Tests: []Test{{Name: "x"}}, Targets: 1})
	if !e.Tests[0].AssumedDefaultDuration || e.Wall != 10*time.Minute {
		t.Errorf("%+v", e)
	}
}

func TestPairAndGroupTopology(t *testing.T) {
	pair := Test{Name: "link", Spec: api.BurnInTestSpec{Scope: api.ScopePair, DurationSeconds: 3600}}
	e, err := EstimateRun(EstimateInput{Tests: []Test{pair}, Targets: 2, MaxConcurrentNodes: 2})
	if err != nil || e.Wall != time.Hour || e.NodeHours != 2 {
		t.Errorf("pair: %v %v", e.Wall, err)
	}
	if _, err := EstimateRun(EstimateInput{Tests: []Test{pair}, Targets: 8, MaxConcurrentNodes: 8}); err == nil ||
		!strings.Contains(err.Error(), "exactly two") {
		t.Errorf("pair over 8 targets should be refused, got %v", err)
	}
	if _, err := EstimateRun(EstimateInput{Tests: []Test{pair}, Targets: 2, MaxConcurrentNodes: 1}); err == nil ||
		!strings.Contains(err.Error(), "Pair") {
		t.Errorf("pair at cap 1 should be refused, got %v", err)
	}
	group := Test{Name: "nccl", Spec: api.BurnInTestSpec{Scope: api.ScopeGroup, DurationSeconds: 3600}}
	if _, err := EstimateRun(EstimateInput{Tests: []Test{group}, Targets: 8, MaxConcurrentNodes: 4}); err == nil {
		t.Error("group below its target count should be refused")
	}
	if _, err := EstimateRun(EstimateInput{Tests: []Test{group}, Targets: 1, MaxConcurrentNodes: 1}); err == nil {
		t.Error("group of one should be refused")
	}
	e, err = EstimateRun(EstimateInput{Tests: []Test{group}, Targets: 8, MaxConcurrentNodes: 8})
	if err != nil || e.Wall != time.Hour || e.NodeHours != 8 {
		t.Errorf("group: %+v %v", e, err)
	}
}

func TestEstimateRefusesNonsense(t *testing.T) {
	if _, err := EstimateRun(EstimateInput{Tests: []Test{soak("s", 1)}}); err == nil {
		t.Error("zero targets")
	}
	if _, err := EstimateRun(EstimateInput{Targets: 1}); err == nil {
		t.Error("no tests")
	}
}

func TestTimelineSaysWhichNodesRunWhen(t *testing.T) {
	e, err := EstimateRun(EstimateInput{
		Tests:   []Test{soak("a", 2), soak("b", 1)},
		Targets: 5, TargetNames: []string{"n1", "n2", "n3", "n4"}, MaxConcurrentNodes: 2,
	})
	if err != nil {
		t.Fatal(err)
	}
	a := e.Tests[0].Timeline
	if len(a) != 3 || strings.Join(a[0].Nodes, ",") != "n1,n2" || strings.Join(a[2].Nodes, ",") != "node-5" ||
		a[1].Start != 2*time.Hour || a[2].End != 6*time.Hour {
		t.Errorf("test a timeline: %+v", a)
	}
	// The second test starts when the first ends.
	if b := e.Tests[1].Timeline; b[0].Start != 6*time.Hour || b[2].End != 9*time.Hour {
		t.Errorf("test b timeline: %+v", b)
	}
}

// A concurrent group's members run at the same time on each node, so the
// group counts as its longest member, not the sum (#966). Members are never
// retried, so the worst case adds no retries for them either.
func TestConcurrentGroupCountsAsItsLongestMember(t *testing.T) {
	member := func(name string, hours int32) Test {
		m := soak(name, hours)
		m.Concurrent = "combined"
		return m
	}
	tests := []Test{soak("before", 1), member("a", 4), member("b", 2), member("c", 4), soak("after", 1)}
	e, err := EstimateRun(EstimateInput{
		Tests: tests, Targets: 4, MaxConcurrentNodes: 2, RetryOnErrorLimit: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	// Two waves each: before 2 h, the group 2 x 4 h = 8 h, after 2 h.
	if e.Wall != 12*time.Hour {
		t.Errorf("wall %v, want 12h (the group counted once, at its longest member)", e.Wall)
	}
	// Retries widen only the two ungrouped tests: 2 waves x 2 x 1 h each.
	if e.WorstWall != 16*time.Hour {
		t.Errorf("worst %v, want 16h (no retries for group members)", e.WorstWall)
	}
	// 4 nodes x (1 + 4 + 1) h.
	if e.NodeHours != 24 || e.WorstNodeHours != 32 {
		t.Errorf("node-hours %v worst %v, want 24 and 32", e.NodeHours, e.WorstNodeHours)
	}
	// Every member's waves start together, after "before", and the group's
	// second wave starts when its longest member's first wave has ended.
	for _, te := range e.Tests[1:4] {
		if te.Group != "combined" {
			t.Errorf("%s: group %q", te.Name, te.Group)
		}
		if te.Timeline[0].Start != 2*time.Hour || te.Timeline[1].Start != 6*time.Hour {
			t.Errorf("%s: waves start at %v and %v, want 2h and 6h", te.Name, te.Timeline[0].Start, te.Timeline[1].Start)
		}
	}
	if b := e.Tests[2]; b.Timeline[0].End != 4*time.Hour || b.Wall != 4*time.Hour {
		t.Errorf("b: first wave ends %v, wall %v; want 4h and 4h", b.Timeline[0].End, b.Wall)
	}
	if after := e.Tests[4]; after.Timeline[0].Start != 10*time.Hour {
		t.Errorf("after starts at %v, want 10h", after.Timeline[0].Start)
	}
}
