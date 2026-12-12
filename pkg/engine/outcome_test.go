package engine_test

import (
	"fmt"
	"reflect"
	"strings"
	"testing"

	api "github.com/baldwinSPC/glimmer-burnin/api/v1alpha1"
	"github.com/baldwinSPC/glimmer-burnin/pkg/engine"
	"github.com/baldwinSPC/glimmer-burnin/pkg/engine/enginetest"
	"github.com/baldwinSPC/glimmer-burnin/pkg/runner"
	"github.com/baldwinSPC/glimmer-burnin/pkg/verdict"
)

var wordings = []struct {
	name string
	w    engine.Wording
}{
	{"operator", engine.OperatorWording},
	{"localrun", engine.LocalWording},
}

// Every case under both dispatchers' wordings: the phase and the evidence must
// be the case's, and identical between the two. Only the words may differ.
func TestOutcome_BothDispatchersReachTheSameVerdict(t *testing.T) {
	for _, c := range enginetest.Cases() {
		t.Run(c.Name, func(t *testing.T) {
			var first *engine.Evidence
			for _, d := range wordings {
				phase, msg, ev := engine.Outcome(c.Spec, c.Result, c.Segmented, d.w)
				enginetest.Check(t, d.name, c, phase, msg, ev)
				if first == nil {
					first = &ev
				} else if !reflect.DeepEqual(*first, ev) {
					t.Errorf("%s: evidence differs between dispatchers:\n%+v\n%+v", d.name, *first, ev)
				}
			}
		})
	}
}

// The words each dispatcher has always used are kept: this PR shares the rules,
// not the vocabulary, and a stored message changing is a behaviour change.
func TestOutcome_EachDispatcherKeepsItsOwnWords(t *testing.T) {
	th := api.Threshold{Metric: "tflops", Comparison: api.GTE, Value: "100"}
	spec := api.BurnInTestSpec{Kind: api.KindCustom, Thresholds: []api.Threshold{th}}
	empty := runner.Result{Verdict: runner.VerdictPass}
	crashed := runner.Parse("custom", "panic\n", 2)
	invalid := runner.Result{Verdict: runner.VerdictPass, Metrics: map[string]string{"tflops": "101"}}
	for i := 1; i <= 9; i++ {
		invalid.InvalidNames = append(invalid.InvalidNames, fmt.Sprintf("n_%d", i))
	}

	for _, d := range wordings {
		t.Run(d.name, func(t *testing.T) {
			if _, msg, _ := engine.Outcome(spec, empty, false, d.w); msg != fmt.Sprintf(d.w.EmptyHarvest, 1) {
				t.Errorf("empty harvest = %q", msg)
			}
			if _, msg, _ := engine.Outcome(spec, crashed, false, d.w); msg != d.w.UndeclaredSkip+" [runner said: panic]" {
				t.Errorf("undeclared skip = %q", msg)
			}
			_, msg, _ := engine.Outcome(api.BurnInTestSpec{Kind: api.KindCustom}, invalid, false, d.w)
			named := strings.Count(msg, "n_")
			if named != d.w.MaxNamedInvalid {
				t.Errorf("named %d rejected metric(s), want %d: %q", named, d.w.MaxNamedInvalid, msg)
			}
			if want := fmt.Sprintf(", and %d more]", 9-d.w.MaxNamedInvalid); !strings.HasSuffix(msg, want) {
				t.Errorf("message %q does not end %q", msg, want)
			}
		})
	}

	if engine.OperatorWording.MaxNamedInvalid != 8 || engine.LocalWording.MaxNamedInvalid != 5 {
		t.Error("the bound on named rejected metrics changed; that changes stored messages")
	}
}

// Gate is the aggregate path: a soak's verdict must read like an unsegmented
// test's, so it is the same function Outcome's default arm calls.
func TestGate_IsWhatOutcomeApplies(t *testing.T) {
	th := []api.Threshold{{Metric: "tflops", Comparison: api.GTE, Value: "100"}}
	metrics := map[string]string{"tflops": "50"}
	gp, gm, gev := engine.Gate(metrics, nil, th, "said")
	op, om, oev := engine.Outcome(api.BurnInTestSpec{Kind: api.KindCustom, Thresholds: th},
		runner.Result{Verdict: runner.VerdictPass, Metrics: metrics, Message: "said"}, false, engine.OperatorWording)
	if gp != op || gm != om || !reflect.DeepEqual(gev, oev) {
		t.Errorf("Gate = (%s, %q, %+v), Outcome = (%s, %q, %+v)", gp, gm, gev, op, om, oev)
	}
	if gp != api.RunFailed || len(gev.Violations) != 1 || !strings.HasSuffix(gm, "[said]") {
		t.Errorf("Gate = (%s, %q, %+v)", gp, gm, gev)
	}
}

func TestInterruptedFailure(t *testing.T) {
	proven := []verdict.Violation{{Metric: "xidErrors", Reason: "xidErrors 3 > 0"}}
	msg, vs := engine.InterruptedFailure(2, "evicted", proven)
	if !strings.HasPrefix(msg, "attempt 2 errored (evicted), but the faults it had already counted break a gate "+
		"no retry could retract: xidErrors 3 > 0") {
		t.Errorf("message = %q", msg)
	}
	if len(vs) != 1 || vs[0].Metric != "xidErrors" {
		t.Errorf("violations = %+v", vs)
	}
}
