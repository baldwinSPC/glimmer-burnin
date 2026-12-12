// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package plan

import (
	"fmt"
	"strings"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	api "github.com/baldwinSPC/glimmer-burnin/api/v1alpha1"
)

// Mixed-load stages, for the dispatcher that does not own a copy.
//
// internal/controller/stages.go holds the operator's: it launches a stage's
// members in one sweep pass and folds them into status.stages. `burnin run`
// launches them as concurrent containers on the one host it runs on, and the
// two must refuse the same stages, pin the same combined window and fold the
// same verdict, or one profile would mean two different loads.

// StageSpan is one stage's extent in plan order.
type StageSpan struct {
	Name        string
	First, Last int
}

// StageSpans lists the stages of tests in order of first appearance.
func StageSpans(tests []Test) []StageSpan {
	var out []StageSpan
	at := map[string]int{}
	for i, t := range tests {
		if t.Stage == "" {
			continue
		}
		k, seen := at[t.Stage]
		if !seen {
			at[t.Stage] = len(out)
			out = append(out, StageSpan{Name: t.Stage, First: i, Last: i})
			continue
		}
		out[k].Last = i
	}
	return out
}

// StageWindow is the longest duration among the members that honour one, or 0
// when every member is burst-only.
func StageWindow(members []Test) int32 {
	var window int32
	for i := range members {
		if members[i].Spec.Kind.BurstOnly() {
			continue
		}
		d := members[i].Spec.DurationSeconds
		if d <= 0 {
			d = defaultDurationSeconds
		}
		if d > window {
			window = d
		}
	}
	return window
}

// PlanStages validates every stage in tests and pins each stage's combined
// window onto its members, in place. Every refusal names the test and the
// reason: a stage that silently degraded to sequential execution would still
// report a verdict, about a load the node was never under.
//
// A SEGMENTED SOAK CANNOT BE A MEMBER, by construction rather than by omission.
// A segment is a separate container (a separate pod, in a cluster) that starts
// only after the previous one has been folded, with a gap between them; a stage
// is one window that every member shares. Joining the two would need every
// partner to stop and restart at the soak's segment boundaries, so the stage
// would be N short stages and each gap would be a moment with no combined load
// on the node. Folding per-segment overlaps into one stage verdict would then
// report a combined window the node was never under continuously. Segmenting
// exists so an eviction costs one window; a stage's window is already
// whole-or-nothing (a member is never retried), so the member that would need
// segmenting is better run as a soak of its own, after or before the stage.
func PlanStages(tests []Test) error {
	for _, st := range StageSpans(tests) {
		members := tests[st.First : st.Last+1]
		for _, t := range members {
			if t.Stage != st.Name {
				return fmt.Errorf(
					"the members of stage %q must be adjacent in the profile, but test %q sits between them — "+
						"a stage runs as one step, so a test in the middle of it could not run in order",
					st.Name, t.Name)
			}
		}
		if len(members) < 2 {
			return fmt.Errorf(
				"stage %q has one member (%q) — a stage is tests run TOGETHER, and one test alone is not a mixed load; "+
					"add the tests it should run beside, or drop the stage", st.Name, members[0].Name)
		}
		for _, t := range members {
			if t.Spec.Scope != "" && t.Spec.Scope != api.ScopeNode {
				return fmt.Errorf(
					"test %q in stage %q is %s scope: a stage is loads held together on ONE node, and a %s "+
						"execution spans several, so it cannot share the stage's window on each node",
					t.Name, st.Name, t.Spec.Scope, t.Spec.Scope)
			}
			if t.Spec.Redfish != nil {
				return fmt.Errorf(
					"test %q in stage %q is out-of-band (redfish): it runs off the node and applies no load to it, "+
						"so it adds nothing to the stage's combined load", t.Name, st.Name)
			}
			if t.Spec.Soak != nil {
				return fmt.Errorf(
					"test %q in stage %q is a segmented soak (spec.soak): its segments are separate pods over time, "+
						"so it cannot share one combined window with the rest of the stage", t.Name, st.Name)
			}
			if t.Spec.RepeatCount != nil && *t.Spec.RepeatCount > 1 {
				return fmt.Errorf(
					"test %q in stage %q repeats (repeatCount %d): its repeats run one after another, so only the "+
						"first could share the stage's combined window", t.Name, st.Name, *t.Spec.RepeatCount)
			}
		}
		window := StageWindow(members)
		for j := range members {
			if !members[j].Spec.Kind.BurstOnly() {
				members[j].Spec.DurationSeconds = window
			}
		}
	}
	return nil
}

// StageMember is what the fold reads of one settled member.
type StageMember struct {
	Name    string
	Phase   api.RunPhase
	Message string
	// FinishedAt is when the member settled; zero if unknown.
	FinishedAt time.Time
	// FinalStart and FinalEnd bound the member's final attempt; either zero
	// means unknown, and an unknown window never counts as overlap.
	FinalStart, FinalEnd time.Time
}

// stagePhaseRank is the fold's precedence: Error > Failed > Cancelled >
// Skipped > Passed.
func stagePhaseRank(p api.RunPhase) int {
	switch p {
	case api.RunPassed:
		return 0
	case api.RunSkipped:
		return 1
	case api.RunCancelled:
		return 2
	case api.RunFailed:
		return 3
	}
	return 4
}

// FoldStage is the verdict of one stage on one node, from its settled members
// in plan order. Pure.
//
// FAIL CLOSED: members that all passed but whose final attempts never ran at
// the same time make the stage Error, because its whole claim — this node holds
// up under these loads AT ONCE — was never put to the hardware.
func FoldStage(name, node string, window int32, members []StageMember, now time.Time) api.StageResult {
	out := api.StageResult{Name: name, Node: node, Phase: api.RunPassed, WindowSeconds: window}
	var worst *StageMember
	var finished time.Time
	var loaded []*StageMember
	for i := range members {
		m := &members[i]
		out.Tests = append(out.Tests, m.Name)
		if stagePhaseRank(m.Phase) > stagePhaseRank(out.Phase) {
			out.Phase, worst = m.Phase, m
		}
		if m.FinishedAt.After(finished) {
			finished = m.FinishedAt
		}
		if m.Phase != api.RunSkipped {
			loaded = append(loaded, m)
		}
	}
	if finished.IsZero() {
		finished = now
	}
	fin := metav1.NewTime(finished)
	out.FinishedAt = &fin

	var lo, hi time.Time
	known := len(loaded) > 0
	for i, m := range loaded {
		if m.FinalStart.IsZero() || m.FinalEnd.IsZero() {
			known = false
			break
		}
		if i == 0 || m.FinalStart.After(lo) {
			lo = m.FinalStart
		}
		if i == 0 || m.FinalEnd.Before(hi) {
			hi = m.FinalEnd
		}
	}
	if known && hi.After(lo) {
		a, b := metav1.NewTime(lo), metav1.NewTime(hi)
		out.OverlapStartedAt, out.OverlapEndedAt = &a, &b
		out.OverlapSeconds = int64(hi.Sub(lo) / time.Second)
	}

	switch {
	case stagePhaseRank(out.Phase) > stagePhaseRank(api.RunSkipped):
		out.Message = fmt.Sprintf("member %q is %s: %s", worst.Name, worst.Phase, worst.Message)
	case len(loaded) >= 2 && out.OverlapStartedAt == nil:
		names := make([]string, 0, len(loaded))
		for _, m := range loaded {
			names = append(names, m.Name)
		}
		out.Phase = api.RunError
		out.Message = fmt.Sprintf(
			"members %s passed but their final attempts never ran at the same time on %s — the stage's "+
				"combined load was not applied; no verdict for the stage", strings.Join(names, ", "), node)
	case len(loaded) < 2:
		out.Message = fmt.Sprintf("%d of %d members applied load on %s; the rest skipped, so the stage was not a mixed load here",
			len(loaded), len(members), node)
	case worst != nil:
		out.Message = fmt.Sprintf("member %q is %s: %s", worst.Name, worst.Phase, worst.Message)
	}
	return out
}
