package controller

import (
	"testing"

	"github.com/baldwinSPC/glimmer-burnin/pkg/engine"
	"github.com/baldwinSPC/glimmer-burnin/pkg/engine/enginetest"
)

// The operator's path through pkg/engine's conformance table: attemptOutcome,
// the function completeAttempt actually calls, must reach every case's verdict
// with the operator's own words. pkg/localrun runs the same table through its
// outcome, which is what makes the two dispatchers agree by construction rather
// than by mirrored tests.
func TestAttemptOutcome_SharedEngineTable(t *testing.T) {
	for _, c := range enginetest.Cases() {
		t.Run(c.Name, func(t *testing.T) {
			phase, msg, ev := attemptOutcome(plannedTest{Name: "t", Spec: c.Spec}, c.Result)
			enginetest.Check(t, "operator", c, phase, msg, engine.Evidence{
				Violations: ev.violations, NotEvaluated: ev.notEvaluated,
				Applied: ev.applied, Unmeasurable: ev.unmeasurable,
			})
			if _, want, _ := engine.Outcome(c.Spec, c.Result, c.Segmented, engine.OperatorWording); msg != want {
				t.Errorf("message = %q, want the operator's wording %q", msg, want)
			}
		})
	}
}
