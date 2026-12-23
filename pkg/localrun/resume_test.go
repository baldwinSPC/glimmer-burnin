package localrun

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	api "github.com/baldwinSPC/glimmer-burnin/api/v1alpha1"
	"github.com/baldwinSPC/glimmer-burnin/pkg/contract"
	"github.com/baldwinSPC/glimmer-burnin/pkg/plan"
)

// ─── Soaks that survive a dropped session and a reboot (#759) ────────────────
//
// Everything here runs on a fake clock against a fake runtime, and a "crash" is
// the journal refusing to return at a chosen call: the run stops exactly where
// a SIGKILL or a power cut would stop it, with the journal holding whatever was
// durable at that instant. A second session then resumes from that journal.

// fakeClock advances only when told to.
type fakeClock struct{ t time.Time }

func (c *fakeClock) now() time.Time { c.t = c.t.Add(time.Second); return c.t }

// soakRuntime runs each window for its full BURNIN_DURATION_SECONDS on the fake
// clock and reports it as elapsedS, a Sum-aggregated metric, so a segment
// counted twice or not at all shows in the aggregate.
type soakRuntime struct {
	clock *fakeClock
	calls []RunSpec
	// script, when set, decides one call's execution; nil runs a clean window.
	script func(call int, spec RunSpec) Execution
}

func (r *soakRuntime) Name() string { return "fake" }

func (r *soakRuntime) Run(_ context.Context, spec RunSpec) (Execution, error) {
	r.calls = append(r.calls, spec)
	var secs int
	fmt.Sscan(spec.Env["BURNIN_DURATION_SECONDS"], &secs)
	r.clock.t = r.clock.t.Add(time.Duration(secs) * time.Second)
	if r.script != nil {
		return r.script(len(r.calls), spec), nil
	}
	return exits(0, fmt.Sprintf("elapsed_s=%d\nmin_clock=97\n", secs)), nil
}

var errCrash = errors.New("simulated crash")

// memJournal is a journal whose durable state is three fields, and which can
// be told to crash at its n-th call — before or after that call's write.
type memJournal struct {
	settled    []TestResult
	inProgress *TestResult
	inFlight   *InFlight

	calls      int
	crashAt    int  // 1-based call that crashes; 0 never
	afterWrite bool // the crashing call's write is durable
	lastEvent  string
}

func (j *memJournal) step(event string, write func()) error {
	j.calls++
	j.lastEvent = event
	if j.calls == j.crashAt {
		if j.afterWrite {
			write()
		}
		return errCrash
	}
	write()
	return nil
}

func (j *memJournal) AttemptStarting(a InFlight) error {
	return j.step("AttemptStarting", func() { j.inFlight = &a })
}

func (j *memJournal) AttemptRecorded(r TestResult) error {
	return j.step("AttemptRecorded", func() { j.inProgress, j.inFlight = &r, nil })
}

func (j *memJournal) TestSettled(r TestResult) error {
	return j.step("TestSettled", func() { j.settled, j.inProgress, j.inFlight = append(j.settled, r), nil, nil })
}

func (j *memJournal) resume(started time.Time) *Resume {
	return &Resume{
		StartedAt:  started,
		Settled:    j.settled,
		InProgress: j.inProgress,
		InFlight:   j.inFlight,
		Cause:      HostInterruptedCause + ": the host rebooted",
		From:       "session 1",
	}
}

// soakTest is a one-hour soak in four 15-minute windows, gated on the
// aggregate: elapsedS sums to exactly 3600 only if every window was counted
// once.
func soakTest() PlannedTest {
	spec := testSpec(
		api.Threshold{Metric: "elapsedS", Comparison: api.GTE, Value: "3600"},
		api.Threshold{Metric: "elapsedS", Comparison: api.LTE, Value: "3600"},
	)
	spec.DurationSeconds = 3600
	spec.Soak = &api.SoakSpec{SegmentSeconds: 900}
	return PlannedTest{Name: "soak", Spec: spec, Required: true}
}

func TestTheGateMetricSumsAcrossWindows(t *testing.T) {
	// The whole suite below leans on this; if it moves, its assertions mean
	// something else.
	if got := contract.AggregationFor("elapsedS"); got != contract.AggSum {
		t.Fatalf("elapsedS aggregates %s; these tests need a Sum metric", got)
	}
}

func TestWithoutAJournalASoakIsStillOneExecution(t *testing.T) {
	clock := &fakeClock{t: time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)}
	rt := &soakRuntime{clock: clock}
	rep, err := RunWithOptions(context.Background(), onePlan(soakTest(), 0), rt, Hooks{}, Options{Clock: clock.now})
	if err != nil {
		t.Fatal(err)
	}
	if len(rt.calls) != 1 || rt.calls[0].Env["BURNIN_DURATION_SECONDS"] != "3600" {
		t.Fatalf("calls = %d (duration %q), want one execution of the whole soak", len(rt.calls), rt.calls[0].Env["BURNIN_DURATION_SECONDS"])
	}
	if r := rep.Results[0]; r.Phase != api.RunPassed || r.Segments != nil {
		t.Errorf("phase %s, segments %+v; want Passed with no segment bookkeeping", r.Phase, r.Segments)
	}
}

// A journalled soak's per-segment timeout takes the test's own grace, as the
// operator's segment pod does.
func TestAJournalledSegmentHonoursAPerTestGrace(t *testing.T) {
	clock := &fakeClock{t: time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)}
	rt := &soakRuntime{clock: clock}
	st := soakTest()
	grace := int32(240)
	st.Spec.DeadlineGraceSeconds = &grace
	if _, err := RunWithOptions(context.Background(), onePlan(st, 0), rt, Hooks{}, Options{Journal: &memJournal{}, Clock: clock.now}); err != nil {
		t.Fatal(err)
	}
	if len(rt.calls) == 0 {
		t.Fatal("no container runs")
	}
	for i, c := range rt.calls {
		if c.Timeout != (900+240)*time.Second {
			t.Errorf("window %d: timeout %s, want 1140s (one segment + the test's grace)", i+1, c.Timeout)
		}
	}
}

func TestAJournalledSoakRunsInWindowsAndGatesTheAggregateOnce(t *testing.T) {
	clock := &fakeClock{t: time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)}
	rt := &soakRuntime{clock: clock}
	j := &memJournal{}
	rep, err := RunWithOptions(context.Background(), onePlan(soakTest(), 0), rt, Hooks{}, Options{Journal: j, Clock: clock.now})
	if err != nil {
		t.Fatal(err)
	}
	if len(rt.calls) != 4 {
		t.Fatalf("%d container runs, want 4 windows", len(rt.calls))
	}
	for i, c := range rt.calls {
		if c.Env["BURNIN_DURATION_SECONDS"] != "900" || c.Timeout != (900+time.Duration(plan.DefaultDeadlineGraceSeconds))*time.Second {
			t.Errorf("window %d: duration %q timeout %s, want one 900 s segment", i+1, c.Env["BURNIN_DURATION_SECONDS"], c.Timeout)
		}
		if c.Name == "" {
			t.Errorf("window %d started with no name the journal could record", i+1)
		}
	}
	r := rep.Results[0]
	if r.Phase != api.RunPassed || r.Metrics["elapsedS"] != "3600" {
		t.Fatalf("phase %s elapsedS %q (%s); want Passed over an aggregate of 3600", r.Phase, r.Metrics["elapsedS"], r.Message)
	}
	if !strings.HasPrefix(r.Message, "4 segment(s) of 900s completed") {
		t.Errorf("message %q does not lead with how much was burned in", r.Message)
	}
	s := r.Segments
	if s == nil || s.Completed != 4 || s.Required != 4 {
		t.Fatalf("segments %+v, want 4/4", s)
	}
	if s.Continuity.LoadSeconds < 3600 || s.Continuity.Interruptions != 0 || s.Continuity.LoadDutyPct == "" {
		t.Errorf("continuity %+v; want >= 3600 s of load, no interruptions, a duty figure", s.Continuity)
	}
	if got := []api.AttemptTrigger{r.Attempts[0].Trigger, r.Attempts[1].Trigger}; got[0] != api.AttemptInitial || got[1] != api.AttemptSegment {
		t.Errorf("triggers %v, want Initial then Segment", got)
	}
	if len(j.settled) != 1 || j.inFlight != nil || j.inProgress != nil {
		t.Errorf("journal holds settled=%d inFlight=%v inProgress=%v after a finished run", len(j.settled), j.inFlight, j.inProgress)
	}
}

// THE PROPERTY: wherever the first session dies, the resumed soak counts every
// window exactly once, charges a lost window to the interruption budget, and
// records the time the host sat idle as a gap.
func TestASoakResumedAfterACrashAtAnyPointCountsEveryWindowOnce(t *testing.T) {
	// 4 windows: 4 AttemptStarting, 3 AttemptRecorded, 1 TestSettled.
	const journalCalls = 8
	for crashAt := 1; crashAt <= journalCalls; crashAt++ {
		for _, afterWrite := range []bool{false, true} {
			t.Run(fmt.Sprintf("call%d/durable=%v", crashAt, afterWrite), func(t *testing.T) {
				clock := &fakeClock{t: time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)}
				started := clock.t
				j := &memJournal{crashAt: crashAt, afterWrite: afterWrite}
				p := onePlan(soakTest(), 0)
				_, err := RunWithOptions(context.Background(), p, &soakRuntime{clock: clock}, Hooks{}, Options{Journal: j, Clock: clock.now, MaxInterruptions: 1})
				if !errors.Is(err, errCrash) {
					t.Fatalf("first session: err = %v, want the simulated crash at %s", err, j.lastEvent)
				}
				lostWindow := j.inFlight != nil
				midSoak := j.inFlight != nil || j.inProgress != nil

				// The reboot: two hours with nothing running.
				clock.t = clock.t.Add(2 * time.Hour)
				j.crashAt = 0
				rt := &soakRuntime{clock: clock}
				rep, err := RunWithOptions(context.Background(), p, rt, Hooks{}, Options{Journal: j, Clock: clock.now, MaxInterruptions: 1, Resume: j.resume(started)})
				if err != nil {
					t.Fatalf("resumed session: %v", err)
				}
				r := rep.Results[0]
				if r.Phase != api.RunPassed || r.Metrics["elapsedS"] != "3600" {
					t.Fatalf("resumed soak: %s with elapsedS %q (%s); every window must be counted exactly once",
						r.Phase, r.Metrics["elapsedS"], r.Message)
				}
				if r.Segments.Completed != 4 {
					t.Errorf("completed %d segments, want 4", r.Segments.Completed)
				}
				c := r.Segments.Continuity
				if want := int32(0); lostWindow {
					want = 1
					if c.Interruptions != want || !strings.HasPrefix(c.LastInterruption, HostInterruptedCause+":") {
						t.Errorf("continuity %+v, want one %s interruption", c, HostInterruptedCause)
					}
				} else if c.Interruptions != want {
					t.Errorf("interruptions = %d with no window in flight at the crash", c.Interruptions)
				}
				if midSoak && c.MaxLoadGapSeconds < int64((2*time.Hour).Seconds()) {
					t.Errorf("maxLoadGapSeconds = %d; the two hours the host was down are a gap in load", c.MaxLoadGapSeconds)
				}
				if midSoak && c.ResumedFrom != "session 1" {
					t.Errorf("resumedFrom = %q", c.ResumedFrom)
				}
				if !rep.StartedAt.Equal(started) {
					t.Errorf("the report starts %s, want the first session's start %s", rep.StartedAt, started)
				}
				if r.ErrorRetries != 0 {
					t.Errorf("an interruption covered by its budget spent %d error retries", r.ErrorRetries)
				}
			})
		}
	}
}

func TestAnInterruptionPastItsBudgetIsAnErrorThatKeepsTheSoaksEvidence(t *testing.T) {
	clock := &fakeClock{t: time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)}
	j := &memJournal{crashAt: 3} // the second window's AttemptStarting: one window folded
	j.afterWrite = true
	p := onePlan(soakTest(), 0)
	if _, err := RunWithOptions(context.Background(), p, &soakRuntime{clock: clock}, Hooks{}, Options{Journal: j, Clock: clock.now}); !errors.Is(err, errCrash) {
		t.Fatalf("err = %v", err)
	}
	j.crashAt = 0
	rt := &soakRuntime{clock: clock}
	rep, err := RunWithOptions(context.Background(), p, rt, Hooks{}, Options{Journal: j, Clock: clock.now, Resume: j.resume(clock.t)})
	if err != nil {
		t.Fatal(err)
	}
	r := rep.Results[0]
	if r.Phase != api.RunError || !strings.HasPrefix(r.Message, HostInterruptedCause+":") {
		t.Fatalf("phase %s message %q; with no budget and no retries the interruption settles Error", r.Phase, r.Message)
	}
	if len(rt.calls) != 0 {
		t.Errorf("%d windows burned after the budget was spent", len(rt.calls))
	}
	if r.Metrics["elapsedS"] != "900" || r.Segments.Completed != 1 || r.Segments.Continuity.Interruptions != 1 {
		t.Errorf("metrics %v segments %+v; the folded window stays the result's evidence", r.Metrics, r.Segments)
	}
}

func TestAnInterruptionPastItsBudgetFallsBackToTheRetryBudget(t *testing.T) {
	clock := &fakeClock{t: time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)}
	j := &memJournal{crashAt: 1, afterWrite: true}
	p := onePlan(soakTest(), 1)
	if _, err := RunWithOptions(context.Background(), p, &soakRuntime{clock: clock}, Hooks{}, Options{Journal: j, Clock: clock.now}); !errors.Is(err, errCrash) {
		t.Fatalf("err = %v", err)
	}
	j.crashAt = 0
	rep, err := RunWithOptions(context.Background(), p, &soakRuntime{clock: clock}, Hooks{}, Options{Journal: j, Clock: clock.now, Resume: j.resume(clock.t)})
	if err != nil {
		t.Fatal(err)
	}
	if r := rep.Results[0]; r.Phase != api.RunPassed || r.ErrorRetries != 1 || r.Segments.Continuity.Interruptions != 1 {
		t.Errorf("phase %s retries %d continuity %+v; want Passed, paid for by the one error retry", r.Phase, r.ErrorRetries, r.Segments.Continuity)
	}
}

func TestAFailedWindowSettlesTheSoakAndIsNeverResumedPast(t *testing.T) {
	clock := &fakeClock{t: time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)}
	rt := &soakRuntime{clock: clock, script: func(call int, _ RunSpec) Execution {
		if call == 2 {
			return exits(1, "elapsed_s=900\n")
		}
		return exits(0, "elapsed_s=900\n")
	}}
	j := &memJournal{}
	rep, err := RunWithOptions(context.Background(), onePlan(soakTest(), 3), rt, Hooks{}, Options{Journal: j, Clock: clock.now, MaxInterruptions: 5})
	if err != nil {
		t.Fatal(err)
	}
	if r := rep.Results[0]; r.Phase != api.RunFailed || len(rt.calls) != 2 {
		t.Fatalf("phase %s after %d windows; a failing window settles the soak where it happened", r.Phase, len(rt.calls))
	}
	if len(j.settled) != 1 || j.settled[0].Phase != api.RunFailed {
		t.Errorf("journal: %+v; the Fail must be durable so no resume can run past it", j.settled)
	}
}

func TestARunnersOwnErrorIsNeverChargedToTheInterruptionBudget(t *testing.T) {
	clock := &fakeClock{t: time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)}
	rt := &soakRuntime{clock: clock, script: func(call int, _ RunSpec) Execution {
		if call == 1 {
			return exits(3, "THERMAL_ERROR: nvml went away\n")
		}
		return exits(0, "elapsed_s=900\n")
	}}
	rep, err := RunWithOptions(context.Background(), onePlan(soakTest(), 0), rt, Hooks{}, Options{Journal: &memJournal{}, Clock: clock.now, MaxInterruptions: 5})
	if err != nil {
		t.Fatal(err)
	}
	if r := rep.Results[0]; r.Phase != api.RunError || r.Segments.Continuity.Interruptions != 0 {
		t.Errorf("phase %s interruptions %d; a runner's Error is the run's to retry, not an interruption", r.Phase, r.Segments.Continuity.Interruptions)
	}
}

func TestAStoppedSessionLeavesItsWindowInFlightForTheResume(t *testing.T) {
	// SIGTERM mid-window: nothing is guessed about the window, and no retry is
	// spent on it in this session — the journal keeps it in flight.
	clock := &fakeClock{t: time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)}
	ctx, cancel := context.WithCancel(context.Background())
	rt := &soakRuntime{clock: clock, script: func(call int, _ RunSpec) Execution {
		if call == 2 {
			cancel()
			return exits(137, "")
		}
		return exits(0, "elapsed_s=900\n")
	}}
	j := &memJournal{}
	_, err := RunWithOptions(ctx, onePlan(soakTest(), 2), rt, Hooks{}, Options{Journal: j, Clock: clock.now})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v", err)
	}
	if j.inFlight == nil || j.inFlight.Segment != 2 {
		t.Fatalf("in flight %+v, want window 2", j.inFlight)
	}
	if j.inProgress == nil || j.inProgress.ErrorRetries != 0 || j.inProgress.Segments.Completed != 1 {
		t.Errorf("recorded progress %+v; the stopped window must spend nothing and fold nothing", j.inProgress)
	}
}

func TestSettledTestsAreNotRunAgainOnResume(t *testing.T) {
	clock := &fakeClock{t: time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)}
	smoke := PlannedTest{Name: "smoke", Spec: testSpec(), Required: true}
	p := Plan{Node: "n1", Tests: []PlannedTest{smoke, soakTest()}}
	j := &memJournal{crashAt: 3, afterWrite: true} // smoke: Starting, Settled; soak: Starting
	rt := &soakRuntime{clock: clock, script: func(int, RunSpec) Execution { return exits(0, "elapsed_s=900\n") }}
	if _, err := RunWithOptions(context.Background(), p, rt, Hooks{}, Options{Journal: j, Clock: clock.now, MaxInterruptions: 1}); !errors.Is(err, errCrash) {
		t.Fatalf("err = %v", err)
	}
	j.crashAt = 0
	rt2 := &soakRuntime{clock: clock}
	rep, err := RunWithOptions(context.Background(), p, rt2, Hooks{}, Options{Journal: j, Clock: clock.now, MaxInterruptions: 1, Resume: j.resume(clock.t)})
	if err != nil {
		t.Fatal(err)
	}
	if len(rep.Results) != 2 || rep.Results[0].Name != "smoke" || rep.Results[0].Phase != api.RunPassed {
		t.Fatalf("results %+v", rep.Results)
	}
	if len(rt2.calls) != 4 {
		t.Errorf("%d container runs on resume, want only the soak's 4 windows", len(rt2.calls))
	}
	if rep.Phase != api.RunPassed {
		t.Errorf("run phase %s", rep.Phase)
	}
}

func TestAnInvalidSoakIsRefusedBeforeItBurns(t *testing.T) {
	clock := &fakeClock{t: time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)}
	tst := soakTest()
	tst.Spec.Soak.SegmentSeconds = 60
	rt := &soakRuntime{clock: clock}
	rep, err := RunWithOptions(context.Background(), onePlan(tst, 0), rt, Hooks{}, Options{Journal: &memJournal{}, Clock: clock.now})
	if err != nil {
		t.Fatal(err)
	}
	if r := rep.Results[0]; r.Phase != api.RunError || !strings.Contains(r.Message, "floor") || len(rt.calls) != 0 {
		t.Errorf("phase %s message %q calls %d", r.Phase, r.Message, len(rt.calls))
	}
}
