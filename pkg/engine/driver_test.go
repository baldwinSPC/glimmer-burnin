package engine_test

import (
	"context"
	"errors"
	"reflect"
	"testing"

	api "github.com/baldwinSPC/glimmer-burnin/api/v1alpha1"
	"github.com/baldwinSPC/glimmer-burnin/pkg/engine"
	"github.com/baldwinSPC/glimmer-burnin/pkg/engine/enginetest"
)

func driverOver(f *enginetest.Fake) engine.Driver {
	return engine.Driver{Ledger: f, Launcher: f, Rules: engine.OperatorRules}
}

func passed(polls int) enginetest.Attempt {
	return enginetest.Attempt{Polls: polls, Phase: api.RunPassed, Message: "ok"}
}

// The operator's shape: Step once per reconcile, and a pass that records an
// attempt returns before launching the next one, so the record is durable
// before anything new loads the node.
func TestStep_OneTransitionPerPass(t *testing.T) {
	f := &enginetest.Fake{
		Script: []enginetest.Attempt{passed(1), passed(0)},
		Loop:   engine.Loop{RepeatsRequired: 2},
	}
	d := driverOver(f)
	want := []struct {
		p     engine.Progress
		calls []string
	}{
		{engine.InFlight, []string{"observe 1", "start 1"}},
		{engine.InFlight, []string{"observe 1"}},
		{engine.Completed, []string{"observe 1", "harvest 1", "record 1", "act 1", "cleanup 1"}},
		{engine.InFlight, []string{"observe 2", "start 2"}},
		{engine.Completed, []string{"observe 2", "harvest 2", "record 2", "act 2", "cleanup 2"}},
		{engine.Settled, nil},
	}
	for i, w := range want {
		f.Calls = nil
		p, err := d.Step(context.Background())
		if err != nil {
			t.Fatalf("pass %d: %v", i+1, err)
		}
		if p != w.p || !reflect.DeepEqual(f.Calls, w.calls) {
			t.Fatalf("pass %d: progress %v, calls %v; want %v, %v", i+1, p, f.Calls, w.p, w.calls)
		}
	}
	if last := f.Steps[len(f.Steps)-1]; last.Reason != engine.RepeatsDone || last.Final != api.RunPassed {
		t.Errorf("verdict: %+v", last)
	}
}

// A held launch is Pending, not a stall and not an attempt: nothing is
// recorded and the next pass asks again.
func TestStep_HeldLaunchIsPending(t *testing.T) {
	f := &enginetest.Fake{
		Script: []enginetest.Attempt{{Held: 2, Phase: api.RunPassed}},
		Loop:   engine.Loop{RepeatsRequired: 1},
	}
	d := driverOver(f)
	for i := 0; i < 2; i++ {
		if p, err := d.Step(context.Background()); err != nil || p != engine.Pending {
			t.Fatalf("held pass %d: %v, %v", i+1, p, err)
		}
	}
	if p, _ := d.Step(context.Background()); p != engine.InFlight || len(f.Steps) != 0 {
		t.Fatalf("launch: %v, steps %v", p, f.Steps)
	}
}

// The CLI's shape: Run blocks to the verdict, and a launcher whose Start runs
// the attempt to its end is never asked to wait.
func TestRun_BlockingLauncher(t *testing.T) {
	f := &enginetest.Fake{
		Blocking: true,
		Script: []enginetest.Attempt{
			{Phase: api.RunError, Message: "boom"},
			passed(0),
		},
		Loop: engine.Loop{RepeatsRequired: 1, RetryLimit: 1},
	}
	if err := driverOver(f).Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	want := []string{
		"observe 1", "start 1", "harvest 1", "record 1", "act 1", "cleanup 1",
		"observe 2", "start 2", "harvest 2", "record 2", "act 2", "cleanup 2",
	}
	if !reflect.DeepEqual(f.Calls, want) {
		t.Errorf("calls %v, want %v", f.Calls, want)
	}
	if len(f.Steps) != 2 || f.Steps[0].Reason != engine.ErrorRetry || f.Steps[1].Final != api.RunPassed {
		t.Errorf("steps %+v", f.Steps)
	}
}

// Run over a launcher that returns at launch waits between observations, and
// reaches the same verdict a stepped one does.
func TestRun_WaitsOnALauncherThatReturnsAtLaunch(t *testing.T) {
	f := &enginetest.Fake{
		Script: []enginetest.Attempt{{Held: 1, Polls: 2, Phase: api.RunFailed, Message: "bad"}},
		Loop:   engine.Loop{RepeatsRequired: 3, RetryLimit: 2},
	}
	if err := driverOver(f).Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	want := []string{
		"observe 1", "start 1", "wait 1", // held
		"observe 1", "start 1", "wait 1", // launched
		"observe 1", "wait 1", "observe 1", "wait 1", // running
		"observe 1", "harvest 1", "record 1", "act 1", "cleanup 1",
	}
	if !reflect.DeepEqual(f.Calls, want) {
		t.Errorf("calls %v, want %v", f.Calls, want)
	}
	// A Failed attempt settles with the retry budget unspent.
	if s := f.Steps[0]; s.Reason != engine.AttemptFailed || s.Loop.ErrorRetries != 0 || s.Message != "bad" {
		t.Errorf("verdict %+v", s)
	}
}

// A soak's windows run through the driver like any attempt; the one verdict is
// the dispatcher's, from the aggregate.
func TestRun_Soak(t *testing.T) {
	f := &enginetest.Fake{
		Blocking: true,
		Script:   []enginetest.Attempt{passed(0), passed(0), passed(0)},
		Loop:     engine.Loop{RepeatsRequired: 1, SegmentsRequired: 3},
	}
	if err := driverOver(f).Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(f.Steps) != 3 || f.Loop.SegmentsCompleted != 3 || f.Loop.RepeatsCompleted != 1 ||
		f.Steps[2].Reason != engine.SoakConcluded {
		t.Errorf("loop %+v, steps %+v", f.Loop, f.Steps)
	}
}

// Every failure stops the driver where it happened. Nothing after a failed
// record is acted on, and nothing is cleaned up before its record exists.
func TestStep_Errors(t *testing.T) {
	boom := errors.New("boom")
	for _, c := range []struct {
		on    string
		p     engine.Progress
		calls []string
	}{
		{"observe", engine.Pending, []string{"observe 1"}},
		{"start", engine.Pending, []string{"observe 1", "start 1"}},
		{"harvest", engine.Pending, []string{"observe 1", "start 1", "harvest 1"}},
		{"record", engine.Completed, []string{"observe 1", "start 1", "harvest 1", "record 1"}},
		{"act", engine.Completed, []string{"observe 1", "start 1", "harvest 1", "record 1", "act 1"}},
		{"cleanup", engine.Completed, []string{"observe 1", "start 1", "harvest 1", "record 1", "act 1", "cleanup 1"}},
	} {
		t.Run(c.on, func(t *testing.T) {
			f := &enginetest.Fake{
				Blocking: true, FailOn: c.on, Err: boom,
				Script: []enginetest.Attempt{passed(0)},
				Loop:   engine.Loop{RepeatsRequired: 1},
			}
			p, err := driverOver(f).Step(context.Background())
			if !errors.Is(err, boom) || p != c.p || !reflect.DeepEqual(f.Calls, c.calls) {
				t.Errorf("progress %v, err %v, calls %v; want %v, boom, %v", p, err, f.Calls, c.p, c.calls)
			}
		})
	}
	// Run returns the first error, including Wait's.
	f := &enginetest.Fake{FailOn: "wait", Err: boom, Script: []enginetest.Attempt{passed(1)},
		Loop: engine.Loop{RepeatsRequired: 1}}
	if err := driverOver(f).Run(context.Background()); !errors.Is(err, boom) {
		t.Errorf("Run: %v", err)
	}
}

// Complete is the one place Loop.Next is asked, with the rules it is given.
func TestComplete_AsksTheLoopWithTheDispatchersRules(t *testing.T) {
	want := map[string]string{
		"operator": "segment 3 interrupted (HostInterrupted: x); resuming (1 of 1 interruption(s) allowed)",
		"localrun": "segment 3 interrupted (HostInterrupted: x); running it again",
	}
	for _, d := range rules {
		f := &enginetest.Fake{
			Script: []enginetest.Attempt{{Phase: api.RunError, Message: "HostInterrupted: x", Interrupted: true}},
			Loop:   engine.Loop{RepeatsRequired: 1, SegmentsRequired: 4, SegmentsCompleted: 2, MaxInterruptions: 1},
		}
		rec, err := f.Harvest(context.Background(), 1)
		if err != nil {
			t.Fatal(err)
		}
		s, err := engine.Complete(context.Background(), rec, d.r)
		if err != nil {
			t.Fatal(err)
		}
		if s.Reason != engine.SegmentInterrupted || s.Message != want[d.name] || !reflect.DeepEqual(f.Steps, []engine.Step{s}) {
			t.Errorf("%s: %+v (acted on %+v)", d.name, s, f.Steps)
		}
	}
}
