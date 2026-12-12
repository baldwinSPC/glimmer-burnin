package localrun

import (
	"testing"

	"github.com/baldwinSPC/glimmer-burnin/pkg/engine"
	"github.com/baldwinSPC/glimmer-burnin/pkg/engine/enginetest"
)

// The bare-metal path through pkg/engine's conformance table: outcome, the
// function runTest actually calls, must reach every case's verdict with this
// dispatcher's own words. internal/controller runs the same table through
// attemptOutcome.
func TestOutcome_SharedEngineTable(t *testing.T) {
	for _, c := range enginetest.Cases() {
		t.Run(c.Name, func(t *testing.T) {
			phase, msg, ev := outcome(PlannedTest{Name: "t", Spec: c.Spec}, c.Result, c.Segmented)
			enginetest.Check(t, "localrun", c, phase, msg, engine.Evidence{
				Violations: ev.violations, NotEvaluated: ev.notEvaluated,
				Applied: ev.applied, Unmeasurable: ev.unmeasurable,
			})
			if _, want, _ := engine.Outcome(c.Spec, c.Result, c.Segmented, engine.LocalWording); msg != want {
				t.Errorf("message = %q, want the bare-metal wording %q", msg, want)
			}
		})
	}
}
