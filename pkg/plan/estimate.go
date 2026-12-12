// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package plan

import (
	"fmt"
	"math"
	"time"

	api "github.com/baldwinSPC/glimmer-burnin/api/v1alpha1"
)

// DefaultDurationSeconds is what a test with no durationSeconds is assumed to
// run for. It mirrors the operator's own default (a runner's kind default is
// shorter or longer in places, so an estimate that leans on it is flagged in
// TestEstimate.AssumedDefaultDuration rather than presented as exact).
const DefaultDurationSeconds int32 = 600

// EstimateInput is everything the arithmetic in docs/soaks.md needs.
type EstimateInput struct {
	// Tests is the expanded plan (see ExpandVariants), in profile order.
	Tests []Test
	// Targets is how many nodes the run is aimed at.
	Targets int
	// TargetNames optionally names them, in order, for the timeline. When
	// shorter than Targets the rest are called node-<n>.
	TargetNames []string
	// MaxConcurrentNodes is the run's concurrency cap. Below 1 reads as the
	// default of 1, which is what the operator does.
	MaxConcurrentNodes int
	// RetryOnErrorLimit is the run's retry budget per test. It only widens the
	// Worst figures: a retry happens only after an Error.
	RetryOnErrorLimit int
	// NodePowerWatts is an optional average per-node draw under load. Zero
	// omits the energy figures.
	NodePowerWatts float64
}

// Wave is one round of one test: when it starts and ends (best case, from the
// start of the run) and which nodes it holds.
type Wave struct {
	Start time.Duration
	End   time.Duration
	Nodes []string
}

// TestEstimate is one expanded test's share of the total.
type TestEstimate struct {
	Name string
	// Stage is the mixed-load stage the test runs in, or empty. A stage's
	// members run at the same time, so Estimate's totals count the stage as
	// its longest member and summing the members' Wall overstates it.
	Stage string
	// Scope is the resolved topology (empty reads as Node).
	Scope api.TestScope
	// Waves is how many sequential rounds of this test the cap forces.
	Waves int
	// ExecutionSeconds is the length of one execution on one node, including
	// whole-segment overrun for a segmented soak.
	ExecutionSeconds int64
	// ExecutionsPerNode is RepeatCount.
	ExecutionsPerNode int
	// AssumedDefaultDuration is true when the test sets no durationSeconds.
	AssumedDefaultDuration bool

	Wall      time.Duration
	WorstWall time.Duration
	NodeHours float64
	// Timeline is one entry per wave, in order. It is as long as Waves, which
	// can be hundreds; callers that persist an estimate should not keep it.
	Timeline []Wave
}

// Estimate is the result. Wall is the best case (no retries); Worst spends the
// whole retry budget on every test.
type Estimate struct {
	Tests          []TestEstimate
	Targets        int
	Cap            int
	Wall           time.Duration
	WorstWall      time.Duration
	NodeHours      float64
	WorstNodeHours float64
	// KWh and WorstKWh are zero unless EstimateInput.NodePowerWatts was given.
	KWh      float64
	WorstKWh float64
}

func ceilDiv(a, b int) int { return (a + b - 1) / b }

// EstimateRun computes the wall-clock, node-hours and optional energy of a
// plan. It is pure, and generalises
//
//	wall-clock = ceil(targets / maxConcurrentNodes) x testsPerNode x duration
//
// per test: a Node test runs in ceil(targets/cap) waves; a Pair needs exactly two
// targets and cap >= 2 and runs once; a Group needs at least two targets and
// cap >= targets and runs once (the operator refuses both otherwise). An execution is the test's durationSeconds,
// or whole segments of soak.segmentSeconds (a soak overruns by < 1 segment),
// times repeatCount. Node-hours count every targeted node for every execution.
//
// A mixed-load stage's members (Test.Stage, adjacent in the plan) run at the
// same time on each node, so the stage adds its LONGEST member to the
// wall-clock and node-hours, not the sum, and adds no retries to the worst
// case: the operator never retries a stage member.
//
// It is an estimate: pod scheduling, image pulls, cordon/uncordon and backoff
// are not modelled, and a retry is costed as a full extra execution.
func EstimateRun(in EstimateInput) (Estimate, error) {
	if in.Targets < 1 {
		return Estimate{}, fmt.Errorf("an estimate needs at least one target node, got %d", in.Targets)
	}
	if len(in.Tests) == 0 {
		return Estimate{}, fmt.Errorf("the plan has no tests to estimate")
	}
	if in.RetryOnErrorLimit < 0 || in.NodePowerWatts < 0 {
		return Estimate{}, fmt.Errorf("retries and node power cannot be negative")
	}
	cap := in.MaxConcurrentNodes
	if cap < 1 {
		cap = 1
	}

	out := Estimate{Targets: in.Targets, Cap: cap}
	var wall, worst float64 // seconds
	var nodeSecs, worstNodeSecs float64
	names := make([]string, in.Targets)
	for i := range names {
		if i < len(in.TargetNames) {
			names[i] = in.TargetNames[i]
		} else {
			names[i] = fmt.Sprintf("node-%d", i+1)
		}
	}

	// A unit is one test, or one stage's members (adjacent in the plan; the
	// operator refuses a stage that is not): they run at the same time on
	// each node, so the unit holds the node for its LONGEST member, not the
	// sum.
	for i := 0; i < len(in.Tests); {
		j := i + 1
		if st := in.Tests[i].Stage; st != "" {
			for j < len(in.Tests) && in.Tests[j].Stage == st {
				j++
			}
		}
		unit := in.Tests[i:j]
		i = j

		ests := make([]TestEstimate, len(unit))
		pers := make([]float64, len(unit))
		perWorsts := make([]float64, len(unit))
		var span, spanWorst float64 // one wave of the unit, seconds
		for k, t := range unit {
			te, err := estimateOne(t, in.Targets, cap)
			if err != nil {
				return Estimate{}, err
			}
			per := float64(te.ExecutionSeconds) * float64(te.ExecutionsPerNode)
			perWorst := float64(te.ExecutionSeconds) * float64(te.ExecutionsPerNode+in.RetryOnErrorLimit)
			if t.Stage != "" {
				// A member is never retried (retryLimitFor in the operator):
				// a retry would run it alone, outside the stage's window.
				perWorst = per
			}
			ests[k], pers[k], perWorsts[k] = te, per, perWorst
			span, spanWorst = math.Max(span, per), math.Max(spanWorst, perWorst)
		}
		// Every member of a stage is Node scope, so one unit has one wave
		// count and one wave width.
		waves := ests[0].Waves
		width := cap
		switch unit[0].Spec.Scope {
		case api.ScopePair:
			// Nodes per wave: cap for Node scope, 2 for Pair, everyone for Group.
			width = 2
		case api.ScopeGroup:
			width = in.Targets
		}
		for k := range unit {
			te := &ests[k]
			for w := 0; w < waves; w++ {
				lo, hi := w*width, (w+1)*width
				if hi > in.Targets {
					hi = in.Targets
				}
				// Each wave starts when the whole unit's previous wave has
				// ended; a shorter member ends early and holds nothing after.
				te.Timeline = append(te.Timeline, Wave{
					Start: secs(wall + span*float64(w)),
					End:   secs(wall + span*float64(w) + pers[k]),
					Nodes: append([]string(nil), names[lo:hi]...),
				})
			}
			te.Wall = secs(pers[k] * float64(waves))
			te.WorstWall = secs(perWorsts[k] * float64(waves))
			te.NodeHours = pers[k] * float64(in.Targets) / 3600
			out.Tests = append(out.Tests, *te)
		}
		wall += span * float64(waves)
		worst += spanWorst * float64(waves)
		nodeSecs += span * float64(in.Targets)
		worstNodeSecs += spanWorst * float64(in.Targets)
	}

	out.Wall, out.WorstWall = secs(wall), secs(worst)
	out.NodeHours, out.WorstNodeHours = nodeSecs/3600, worstNodeSecs/3600
	out.KWh = out.NodeHours * in.NodePowerWatts / 1000
	out.WorstKWh = out.WorstNodeHours * in.NodePowerWatts / 1000
	return out, nil
}

// estimateOne is one test's execution length, repeats and wave count, with the
// operator's topology refusals.
func estimateOne(t Test, targets, cap int) (TestEstimate, error) {
	te := TestEstimate{Name: t.Name, Scope: t.Spec.Scope, Stage: t.Stage, ExecutionsPerNode: 1}
	if t.Spec.RepeatCount != nil && *t.Spec.RepeatCount > 1 {
		te.ExecutionsPerNode = int(*t.Spec.RepeatCount)
	}

	d := int64(t.Spec.DurationSeconds)
	if d <= 0 {
		d = int64(DefaultDurationSeconds)
		te.AssumedDefaultDuration = true
	}
	if s := t.Spec.Soak; s != nil && s.SegmentSeconds > 0 {
		seg := int64(s.SegmentSeconds)
		d = (d + seg - 1) / seg * seg
	}
	// A thermal cycling soak holds the node through every cool-down too.
	if n := ThermalCycles(t.Spec); n > 0 {
		d += int64(n) * int64(t.Spec.Soak.ThermalCycle.IdleSeconds)
	}
	te.ExecutionSeconds = d

	switch t.Spec.Scope {
	case api.ScopePair:
		// The operator's rule (validatePairTopology): exactly two targets, one
		// indivisible unit holding two slots.
		if targets != 2 {
			return TestEstimate{}, fmt.Errorf(
				"test %q is Pair scope and needs exactly two target nodes, got %d", t.Name, targets)
		}
		if cap < 2 {
			return TestEstimate{}, fmt.Errorf(
				"test %q is a Pair and holds two slots, so maxConcurrentNodes %d can never admit it", t.Name, cap)
		}
		te.Waves = 1
	case api.ScopeGroup:
		if targets < 2 {
			return TestEstimate{}, fmt.Errorf(
				"test %q is Group scope and needs at least two target nodes, got %d", t.Name, targets)
		}
		if cap < targets {
			return TestEstimate{}, fmt.Errorf(
				"test %q is a Group and needs maxConcurrentNodes >= its %d targets, got %d", t.Name, targets, cap)
		}
		te.Waves = 1
	default:
		te.Waves = ceilDiv(targets, cap)
	}
	return te, nil
}

func secs(s float64) time.Duration { return time.Duration(math.Round(s)) * time.Second }
