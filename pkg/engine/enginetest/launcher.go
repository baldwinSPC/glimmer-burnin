package enginetest

import (
	"context"
	"fmt"

	api "github.com/baldwinSPC/glimmer-burnin/api/v1alpha1"
	"github.com/baldwinSPC/glimmer-burnin/pkg/engine"
)

// Attempt scripts one attempt for Fake.
type Attempt struct {
	// Held is how many Starts the attempt is held for before it launches.
	Held int
	// Polls is how many observations after its launch find it Running. A
	// blocking Fake ignores it: its Start returns once the attempt ended.
	Polls int
	// Phase and Message are what the attempt established.
	Phase   api.RunPhase
	Message string
	// Interrupted marks an Error the dispatcher attributes to an
	// interruption.
	Interrupted bool
}

// Fake is a Launcher, Ledger and Recorder over a script: a dispatcher with no
// I/O, for testing engine.Driver itself. It records every call in Calls, as
// "observe 1", "start 1", "wait 1", "harvest 1", "record 1", "act 1",
// "cleanup 1", so a test can assert the sequence the driver made.
//
// The two shapes the real launchers take are the two values of Blocking: the
// operator's pod launcher returns from Start as soon as the pod exists and is
// stepped once per reconcile; pkg/localrun's container launcher returns from
// Start when the container has exited.
type Fake struct {
	Script   []Attempt
	Blocking bool
	// Loop is the test's bookkeeping, as the dispatcher would persist it.
	Loop engine.Loop
	// FailOn names a call ("observe", "start", "harvest", "record", "act",
	// "cleanup", "wait") that returns Err instead of doing anything.
	FailOn string
	Err    error

	Calls []string
	// Steps are the loop's decisions, in order.
	Steps   []engine.Step
	Settled bool

	recorded int32
	held     map[int32]int
	polls    map[int32]int
	launched map[int32]bool
	current  int32
}

func (f *Fake) call(name string, attempt int32) error {
	f.Calls = append(f.Calls, fmt.Sprintf("%s %d", name, attempt))
	if f.FailOn == name {
		return f.Err
	}
	return nil
}

func (f *Fake) script(attempt int32) (Attempt, error) {
	if attempt < 1 || int(attempt) > len(f.Script) {
		return Attempt{}, fmt.Errorf("enginetest: attempt %d is past the script's %d", attempt, len(f.Script))
	}
	if f.held == nil {
		f.held, f.polls, f.launched = map[int32]int{}, map[int32]int{}, map[int32]bool{}
	}
	return f.Script[attempt-1], nil
}

// Attempt implements engine.Ledger.
func (f *Fake) Attempt() (int32, bool) { return f.recorded + 1, f.Settled }

// Observe implements engine.Launcher.
func (f *Fake) Observe(_ context.Context, attempt int32) (engine.Status, error) {
	if err := f.call("observe", attempt); err != nil {
		return engine.Held, err
	}
	a, err := f.script(attempt)
	if err != nil {
		return engine.Held, err
	}
	switch {
	case !f.launched[attempt]:
		return engine.NotLaunched, nil
	case f.polls[attempt] < a.Polls:
		f.polls[attempt]++
		return engine.Running, nil
	}
	return engine.Finished, nil
}

// Start implements engine.Launcher.
func (f *Fake) Start(_ context.Context, attempt int32) (engine.Status, error) {
	if err := f.call("start", attempt); err != nil {
		return engine.Held, err
	}
	a, err := f.script(attempt)
	if err != nil {
		return engine.Held, err
	}
	if f.held[attempt] < a.Held {
		f.held[attempt]++
		return engine.Held, nil
	}
	f.launched[attempt] = true
	if f.Blocking {
		return engine.Finished, nil
	}
	return engine.Running, nil
}

// Wait implements engine.Launcher.
func (f *Fake) Wait(_ context.Context, attempt int32) error { return f.call("wait", attempt) }

// Harvest implements engine.Launcher.
func (f *Fake) Harvest(_ context.Context, attempt int32) (engine.Recorder, error) {
	if err := f.call("harvest", attempt); err != nil {
		return nil, err
	}
	f.current = attempt
	return f, nil
}

// Cleanup implements engine.Launcher.
func (f *Fake) Cleanup(_ context.Context, attempt int32) error { return f.call("cleanup", attempt) }

// Record implements engine.Recorder.
func (f *Fake) Record(context.Context) (engine.Loop, engine.Executed, error) {
	if err := f.call("record", f.current); err != nil {
		return engine.Loop{}, engine.Executed{}, err
	}
	a, err := f.script(f.current)
	if err != nil {
		return engine.Loop{}, engine.Executed{}, err
	}
	f.recorded = f.current
	return f.Loop, engine.Executed{
		Attempt: f.current, Phase: a.Phase, Message: a.Message, Interrupted: a.Interrupted,
	}, nil
}

// Act implements engine.Recorder. A soak's last window concludes Passed: the
// gates are the dispatcher's, and the Fake has none.
func (f *Fake) Act(_ context.Context, step engine.Step) error {
	if err := f.call("act", f.current); err != nil {
		return err
	}
	if step.Reason == engine.SegmentCompleted && step.SoakComplete {
		step = step.Loop.Conclude(api.RunPassed, step.Message)
	}
	f.Loop = step.Loop
	f.Steps = append(f.Steps, step)
	f.Settled = step.Settled()
	return nil
}
