package controller

import (
	"context"
	"fmt"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	burninv1alpha1 "github.com/baldwinSPC/glimmer-burnin/api/v1alpha1"
	"github.com/baldwinSPC/glimmer-burnin/pkg/engine/enginetest"
	"github.com/baldwinSPC/glimmer-burnin/pkg/runner"
)

// The operator's path through pkg/engine's attempt-loop table: every execution
// harvested as a pod's log and handed to completeAttempt, the function the
// reconciler calls, and the result left in status checked against the case.
// pkg/localrun runs the same table through runTest.
func TestCompleteAttempt_SharedEngineLoopTable(t *testing.T) {
	for _, c := range enginetest.LoopCases() {
		t.Run(c.Name, func(t *testing.T) {
			h := newHarness(t, gb10Node("spark-a"))
			run := newRun("run1", "loop", "spark-a")
			run.Status.Phase = burninv1alpha1.RunRunning
			limit := c.RetryLimit
			run.Spec.RetryOnErrorLimit = &limit
			pt := plannedTest{Name: "t", Required: true, Spec: c.Spec}
			p := &plan{Version: 1, Targets: []string{"spark-a"}, Tests: []plannedTest{pt}}

			for i, e := range c.Executions {
				if len(run.Status.Results) == 1 && run.Status.Results[0].Phase.IsTerminal() {
					t.Fatalf("settled %s after %d of %d executions (%q)", run.Status.Results[0].Phase,
						i, len(c.Executions), run.Status.Results[0].Message)
				}
				h.r.completeAttempt(context.Background(), run, p, pt, []string{"spark-a"}, int32(i+1),
					fmt.Sprintf("run1-t-%d", i+1), nil, runner.Parse(string(c.Spec.Kind), e.Stdout, e.Exit))
			}

			res := soakResult(t, run)
			got := enginetest.Settled{
				Phase: res.Phase, Message: res.Message,
				RepeatsCompleted: res.RepeatsCompleted, ErrorRetries: res.ErrorRetries,
				SegmentsCompleted: res.SegmentsCompleted, Violations: len(res.Violations),
				Metrics: res.Metrics,
			}
			for _, a := range res.Attempts {
				got.Triggers = append(got.Triggers, a.Trigger)
			}
			enginetest.CheckLoop(t, "operator", c, got)
		})
	}
}

// The same table through the whole reconcile: every execution is a pod the
// podLauncher created, started and harvested through engine.Driver.Step, one
// pass at a time, so the driver's sequence (observe, start, harvest, complete,
// clean up) is what the case checks and not only completeAttempt's decision.
// pkg/localrun runs it through runTest's containerLauncher.
func TestAdvance_SharedEngineLoopTableThroughTheDriver(t *testing.T) {
	for _, c := range enginetest.LoopCases() {
		t.Run(c.Name, func(t *testing.T) {
			spec := c.Spec
			spec.Scope = burninv1alpha1.ScopeNode
			spec.Runner = &burninv1alpha1.RunnerSpec{Image: "example.invalid/runner:v1"}
			run := newRun("run1", "loop", "spark-a")
			limit := c.RetryLimit
			run.Spec.RetryOnErrorLimit = &limit
			h := newHarness(t,
				gb10Node("spark-a"),
				&burninv1alpha1.BurnInTest{ObjectMeta: metav1.ObjectMeta{Namespace: "burnin", Name: "t"}, Spec: spec},
				profile("loop", nil, false, testRef("t")),
				run,
			)
			for i, e := range c.Executions {
				if res := h.run("run1").Status.Results; len(res) == 1 && res[0].Phase.IsTerminal() {
					t.Fatalf("settled %s after %d of %d executions (%q)", res[0].Phase, i, len(c.Executions), res[0].Message)
				}
				h.burnSegment("run1", i+1, e.Exit, e.Stdout)
			}
			if pod := h.attemptPod("run1", len(c.Executions)+1); pod != nil {
				t.Fatalf("launched attempt %d after the table's last execution", len(c.Executions)+1)
			}

			res := soakResult(t, h.run("run1"))
			got := enginetest.Settled{
				Phase: res.Phase, Message: res.Message,
				RepeatsCompleted: res.RepeatsCompleted, ErrorRetries: res.ErrorRetries,
				SegmentsCompleted: res.SegmentsCompleted, Violations: len(res.Violations),
				Metrics: res.Metrics,
			}
			for _, a := range res.Attempts {
				got.Triggers = append(got.Triggers, a.Trigger)
			}
			enginetest.CheckLoop(t, "operator (driver)", c, got)
		})
	}
}
