package engine_test

import (
	"strings"
	"testing"
	"time"

	api "github.com/baldwinSPC/glimmer-burnin/api/v1alpha1"
	"github.com/baldwinSPC/glimmer-burnin/pkg/engine"
	"github.com/baldwinSPC/glimmer-burnin/pkg/verdict"
)

var rules = []struct {
	name string
	r    engine.Rules
}{
	{"operator", engine.OperatorRules},
	{"localrun", engine.LocalRules},
}

func errored(attempt int32, msg string) engine.Executed {
	return engine.Executed{Attempt: attempt, Phase: api.RunError, Message: msg}
}

func TestNext_RepeatsAreAnAnd(t *testing.T) {
	l := engine.Loop{RepeatsRequired: 2, RetryLimit: 3}
	s := l.Next(engine.Executed{Attempt: 1, Phase: api.RunPassed, Message: "ok"}, engine.OperatorRules)
	if s.Reason != engine.RepeatPassed || s.Settled() || s.Message != "attempt 1/2 passed" || s.Loop.RepeatsCompleted != 1 {
		t.Fatalf("first pass: %+v", s)
	}
	f := s.Loop.Next(engine.Executed{Attempt: 2, Phase: api.RunFailed, Message: "bad"}, engine.OperatorRules)
	if f.Reason != engine.AttemptFailed || f.Final != api.RunFailed || f.Loop.ErrorRetries != 0 || f.Message != "bad" {
		t.Errorf("a failed repeat must settle Failed with the retry budget unspent: %+v", f)
	}
	p := s.Loop.Next(engine.Executed{Attempt: 2, Phase: api.RunPassed, Message: "ok"}, engine.OperatorRules)
	if p.Reason != engine.RepeatsDone || p.Final != api.RunPassed || p.Message != "ok" {
		t.Errorf("last repeat: %+v", p)
	}
}

func TestNext_ErrorBudget(t *testing.T) {
	l := engine.Loop{RepeatsRequired: 1, RetryLimit: 1}
	s := l.Next(errored(1, "boom"), engine.LocalRules)
	if s.Reason != engine.ErrorRetry || s.Settled() || s.Loop.ErrorRetries != 1 ||
		s.Message != "attempt 1 errored (boom); retrying" || s.Loop.RepeatsCompleted != 0 {
		t.Fatalf("retry: %+v", s)
	}
	e := s.Loop.Next(errored(2, "boom again"), engine.LocalRules)
	if e.Reason != engine.Errored || e.Final != api.RunError || e.Message != "boom again" {
		t.Errorf("spent: %+v", e)
	}
}

// A configuration Error (a scratch directory the runner's uid cannot write) is
// not a transient failure: the retry and interruption budgets are not spent on
// it, in a plain test or a soak, and a soak's measured windows are kept.
func TestNext_PermanentErrorIsNotRetried(t *testing.T) {
	perm := engine.Executed{Attempt: 1, Phase: api.RunError, Message: "HostPathNotWritable: x", Permanent: true, Interrupted: true}
	for _, tc := range rules {
		t.Run(tc.name, func(t *testing.T) {
			plain := engine.Loop{RepeatsRequired: 1, RetryLimit: 3}
			s := plain.Next(perm, tc.r)
			if s.Reason != engine.Errored || s.Final != api.RunError || s.Loop.ErrorRetries != 0 || s.Message != perm.Message {
				t.Errorf("a permanent Error must settle at once, retry budget unspent: %+v", s)
			}
			// The same Error without the flag is retried: the flag is the whole difference.
			transient := perm
			transient.Permanent = false
			if r := (engine.Loop{RepeatsRequired: 1, RetryLimit: 3}).Next(transient, tc.r); r.Reason != engine.ErrorRetry {
				t.Errorf("control: a transient Error = %+v, want ErrorRetry", r)
			}

			soak := engine.Loop{RepeatsRequired: 1, RetryLimit: 3, SegmentsRequired: 4, MaxInterruptions: 3}
			s = soak.Next(perm, tc.r)
			if s.Reason != engine.Errored || s.Charged || s.Loop.Interruptions != 0 || s.Loop.ErrorRetries != 0 {
				t.Errorf("a permanent Error in a soak spends neither budget: %+v", s)
			}
			soak.Aggregated = true
			if s = soak.Next(perm, tc.r); s.Reason != engine.SoakKeptOnError || s.Final != api.RunError {
				t.Errorf("a permanent Error must keep a soak's measured windows: %+v", s)
			}
		})
	}
}

func TestNext_ProvenFaultsFailUnretried(t *testing.T) {
	l := engine.Loop{RepeatsRequired: 1, RetryLimit: 5, SegmentsRequired: 4, MaxInterruptions: 5}
	e := errored(3, "PodVanished: gone")
	e.Interrupted = true
	e.Proven = []verdict.Violation{{Metric: "xidEvents", Reason: "xidEvents 3 != 0"}}
	s := l.Next(e, engine.OperatorRules)
	want, vs := engine.InterruptedFailure(3, "PodVanished: gone", e.Proven)
	if s.Reason != engine.FaultsProven || s.Final != api.RunFailed || s.Message != want || len(s.Violations) != len(vs) {
		t.Errorf("proven: %+v", s)
	}
	if s.Charged || s.Loop.ErrorRetries != 0 || s.Loop.Interruptions != 0 {
		t.Errorf("a proven fault spends no budget: %+v", s.Loop)
	}
}

// Each dispatcher keeps its own words for a covered interruption, and the
// shorter one must not leak fmt's complaint about the arguments it leaves out.
func TestNext_InterruptionBudget(t *testing.T) {
	want := map[string]string{
		"operator": "segment 3 interrupted (HostInterrupted: x); resuming (1 of 1 interruption(s) allowed)",
		"localrun": "segment 3 interrupted (HostInterrupted: x); running it again",
	}
	for _, d := range rules {
		t.Run(d.name, func(t *testing.T) {
			l := engine.Loop{RepeatsRequired: 1, RetryLimit: 1, SegmentsRequired: 4, SegmentsCompleted: 2, MaxInterruptions: 1}
			e := errored(3, "HostInterrupted: x")
			e.Interrupted = true
			s := l.Next(e, d.r)
			if s.Reason != engine.SegmentInterrupted || !s.Charged || s.Loop.Interruptions != 1 ||
				s.Loop.ErrorRetries != 0 || s.Loop.SegmentsCompleted != 2 || s.Message != want[d.name] {
				t.Fatalf("covered: %+v", s)
			}
			// The budget is spent: still counted, now paid for by a retry.
			e.Attempt = 4
			r := s.Loop.Next(e, d.r)
			if r.Reason != engine.ErrorRetry || !r.Charged || r.Loop.Interruptions != 2 || r.Loop.ErrorRetries != 1 {
				t.Fatalf("uncovered: %+v", r)
			}
			// And with no aggregate an Error at the end is the attempt's.
			e.Attempt = 5
			if x := r.Loop.Next(e, d.r); x.Reason != engine.Errored || !x.Charged || x.Loop.Interruptions != 3 {
				t.Errorf("spent: %+v", x)
			}
			r.Loop.Aggregated = true
			if x := r.Loop.Next(e, d.r); x.Reason != engine.SoakKeptOnError || x.Final != api.RunError {
				t.Errorf("an Error at the end must keep the soak: %+v", x)
			}
		})
	}
	// An unsegmented test has no interruption budget.
	e := errored(1, "HostInterrupted: x")
	e.Interrupted = true
	if s := (engine.Loop{RepeatsRequired: 1, MaxInterruptions: 3}).Next(e, engine.OperatorRules); s.Charged || s.Reason != engine.Errored {
		t.Errorf("unsegmented: %+v", s)
	}
}

func TestNext_SegmentsFoldAndConclude(t *testing.T) {
	l := engine.Loop{RepeatsRequired: 1, SegmentsRequired: 2}
	s := l.Next(engine.Executed{Attempt: 1, Phase: api.RunPassed}, engine.LocalRules)
	if s.Reason != engine.SegmentCompleted || s.Settled() || s.SoakComplete || s.Message != "segment 1/2 complete" ||
		s.Loop.RepeatsCompleted != 0 {
		t.Fatalf("first window: %+v", s)
	}
	s = s.Loop.Next(engine.Executed{Attempt: 2, Phase: api.RunPassed}, engine.LocalRules)
	if !s.SoakComplete || s.Loop.SegmentsCompleted != 2 {
		t.Fatalf("last window: %+v", s)
	}
	msg := engine.SoakSummary(2, 900, "  gate said  ")
	if msg != "2 segment(s) of 900s completed; gate said" || engine.SoakSummary(2, 900, " ") != "2 segment(s) of 900s completed" {
		t.Errorf("summary = %q", msg)
	}
	if c := s.Loop.Conclude(api.RunPassed, msg); c.Final != api.RunPassed || c.Loop.RepeatsCompleted != 1 || c.Message != msg {
		t.Errorf("a passed soak completes its one repeat: %+v", c)
	}
	if c := s.Loop.Conclude(api.RunFailed, msg); c.Loop.RepeatsCompleted != 0 {
		t.Errorf("a failed soak completes no repeat: %+v", c)
	}
}

// A skip after the soak measured is a lost device under BOTH dispatchers'
// rules (#1058): fail-closed is not a per-dispatcher choice.
func TestNext_SkipAfterTheSoakMeasured(t *testing.T) {
	skip := engine.Executed{Attempt: 3, Phase: api.RunSkipped, Message: " no accelerator "}
	for _, d := range rules {
		t.Run(d.name, func(t *testing.T) {
			l := engine.Loop{RepeatsRequired: 1, SegmentsRequired: 4, SegmentsCompleted: 2, Measured: true}
			s := l.Next(skip, d.r)
			if s.Reason != engine.DevicesLost || s.Final != api.RunFailed ||
				!strings.HasPrefix(s.Message, "DevicesLostDuringSoak: segment 3 of 4 reported that this test does not apply "+
					"(no accelerator), after 2 segment(s)") {
				t.Errorf("measured: %+v", s)
			}
			l.Measured = false
			if s := l.Next(skip, d.r); s.Reason != engine.AttemptSkipped || s.Final != api.RunSkipped {
				t.Errorf("a skip before the soak measured anything is not a lost device: %+v", s)
			}
			// An unsegmented test has no soak to have measured.
			if s := (engine.Loop{RepeatsRequired: 3, RepeatsCompleted: 2, Measured: true}).Next(skip, d.r); s.Reason != engine.AttemptSkipped {
				t.Errorf("unsegmented: %+v", s)
			}
		})
	}
}

func TestSoakMeasured(t *testing.T) {
	if engine.SoakMeasured(0) || engine.SoakMeasured(0, nil, map[string]string{}) {
		t.Error("nothing completed and nothing reported is not measured")
	}
	if !engine.SoakMeasured(1) {
		t.Error("a completed segment measured")
	}
	if !engine.SoakMeasured(0, nil, map[string]string{"xidEvents": "0"}) {
		t.Error("an earlier attempt's report measured")
	}
}

func TestTrigger(t *testing.T) {
	for _, c := range []struct {
		first, errored, segmented bool
		want                      api.AttemptTrigger
	}{
		{true, true, true, api.AttemptInitial},
		{false, true, true, api.AttemptErrorRetry},
		{false, false, true, api.AttemptSegment},
		{false, false, false, api.AttemptRepeat},
	} {
		if got := engine.Trigger(c.first, c.errored, c.segmented); got != c.want {
			t.Errorf("Trigger(%v, %v, %v) = %s, want %s", c.first, c.errored, c.segmented, got, c.want)
		}
	}
}

func TestLoad_Record(t *testing.T) {
	t0 := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	at := func(s int) time.Time { return t0.Add(time.Duration(s) * time.Second) }
	end := func(s int) *time.Time { e := at(s); return &e }

	var c engine.Load
	c = c.Record(&t0, at(0), end(900))
	c = c.Record(&t0, at(1500), end(2400)) // a 600 s hole
	if c.Seconds != 1800 || c.MaxGapSeconds != 600 || c.DutyPct != "75.0" || !c.LastEndedAt.Equal(at(2400)) {
		t.Fatalf("load = %+v", c)
	}
	// An attempt whose end nobody saw adds no load; the next gap is measured
	// from its start.
	c = c.Record(&t0, at(2500), nil)
	if c.Seconds != 1800 || !c.LastEndedAt.Equal(at(2500)) || c.DutyPct != "72.0" {
		t.Fatalf("lost attempt: %+v", c)
	}
	c = c.Record(nil, at(3400), end(3500))
	if c.MaxGapSeconds != 900 || c.Seconds != 1900 || c.DutyPct != "72.0" {
		t.Errorf("after a lost attempt, with no soak start: %+v", c)
	}
	// A clock that runs backwards contributes nothing negative.
	if b := (engine.Load{}).Record(&t0, at(10), end(5)); b.Seconds != 0 {
		t.Errorf("backwards: %+v", b)
	}
}
