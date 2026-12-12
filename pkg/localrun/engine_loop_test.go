package localrun

import (
	"context"
	"testing"
	"time"

	"github.com/baldwinSPC/glimmer-burnin/pkg/engine/enginetest"
)

// The bare-metal path through pkg/engine's attempt-loop table: every execution
// replayed by a container runtime and run through runTest, segmented soaks with
// a journal (without one this dispatcher runs a soak as one execution). The
// operator runs the same table through completeAttempt.
func TestRunTest_SharedEngineLoopTable(t *testing.T) {
	for _, c := range enginetest.LoopCases() {
		t.Run(c.Name, func(t *testing.T) {
			rt := &fakeRuntime{}
			for _, e := range c.Executions {
				rt.steps = append(rt.steps, exits(e.Exit, e.Stdout))
			}
			spec := c.Spec
			spec.Runner = testSpec().Runner
			p := onePlan(PlannedTest{Name: "t", Required: true, Spec: spec}, c.RetryLimit)
			var o Options
			if c.Segmented() {
				o.Journal = &memJournal{}
			}
			clock := time.Date(2026, 8, 6, 12, 0, 0, 0, time.UTC)
			o.Clock = func() time.Time {
				clock = clock.Add(time.Second)
				return clock
			}
			rep, err := RunWithOptions(context.Background(), p, rt, Hooks{}, o)
			if err != nil {
				t.Fatalf("Run: %v", err)
			}
			if rt.calls != len(c.Executions) {
				t.Fatalf("ran %d of %d executions", rt.calls, len(c.Executions))
			}
			res := rep.Results[0]
			got := enginetest.Settled{
				Phase: res.Phase, Message: res.Message,
				RepeatsCompleted: res.RepeatsCompleted, ErrorRetries: res.ErrorRetries,
				Violations: len(res.Violations), Metrics: res.Metrics,
			}
			if res.Segments != nil {
				got.SegmentsCompleted = res.Segments.Completed
			}
			for _, a := range res.Attempts {
				got.Triggers = append(got.Triggers, a.Trigger)
			}
			enginetest.CheckLoop(t, "localrun", c, got)
		})
	}
}
