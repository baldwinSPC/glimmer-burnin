package engine

import "context"

// Status is where one attempt stands, as its Launcher sees it.
type Status int

const (
	// NotLaunched: nothing exists for the attempt yet, so the driver starts it.
	NotLaunched Status = iota
	// Held: the attempt is owed but the launcher is not starting it now (an
	// admission cap, a launch gate, a drain still in progress elsewhere).
	// Nothing is running, and asking again later is the whole remedy.
	Held
	// Running: the attempt is in flight. A reconcile-driven dispatcher comes
	// back on its next pass; a blocking one waits.
	Running
	// Finished: the attempt ended, by its runner exiting or by the launcher
	// deciding it never will (a vanished pod, a refused launch, an overdue
	// one). Harvest reads what it established.
	Finished
)

// Launcher is how a dispatcher runs ONE attempt of one test: the Kubernetes pod
// launcher in internal/controller, the container launcher in pkg/localrun. It
// owns the I/O and nothing else — what an attempt means for the test is
// decided by Complete, the same way for both.
//
// Every method takes the attempt number the Ledger gave the driver, so a
// launcher that derives its objects' names from it (a pod per attempt) never
// has to track which attempt is current.
type Launcher interface {
	// Observe says where the attempt stands, without blocking and without
	// starting anything. A launcher with nothing to look at (a blocking one,
	// whose attempts never outlive Start) answers NotLaunched.
	Observe(ctx context.Context, attempt int32) (Status, error)
	// Start launches the attempt. A reconcile-driven launcher returns as soon
	// as the attempt exists (Running) or is held (Held); a blocking one
	// returns when it has ended (Finished). A launch the launcher refuses is
	// Finished too, with Harvest saying why: an attempt that could not run is
	// an Error the retry budget applies to, not a stall.
	Start(ctx context.Context, attempt int32) (Status, error)
	// Wait blocks until the attempt is worth observing again. Only Run calls
	// it; a launcher only ever driven by Step may refuse it.
	Wait(ctx context.Context, attempt int32) error
	// Harvest reads a Finished attempt's output and returns what records it.
	Harvest(ctx context.Context, attempt int32) (Recorder, error)
	// Cleanup releases what the attempt held, after Complete has recorded it,
	// so nothing the record still needs (a pod's log, its artifacts) is gone
	// before the record exists.
	Cleanup(ctx context.Context, attempt int32) error
}

// Ledger is the dispatcher's record of one test: a TestResult in status, a
// journalled result.
type Ledger interface {
	// Attempt is the attempt the test is on — the one open, or the next one
	// owed — and whether the test already has its verdict.
	Attempt() (attempt int32, settled bool)
}

// Recorder records one finished attempt in the dispatcher's own shape. Complete
// calls Record, decides with Loop.Next, and hands the Step to Act.
type Recorder interface {
	// Record writes the attempt into the result, applying every rule that
	// reads the dispatcher's own evidence, and returns the loop's bookkeeping
	// as it stood before the attempt and what the attempt established.
	Record(ctx context.Context) (Loop, Executed, error)
	// Act applies the decision: folds a soak window, settles the test with
	// the evidence the step names, makes an open test's progress durable.
	Act(ctx context.Context, step Step) error
}

// Complete records one finished attempt and decides what it means for the
// test. It is the one place either dispatcher asks Loop.Next, whether the
// attempt came through a Driver or was closed by the dispatcher itself (the
// operator's Pair, Group and cycle units, which drive several pods per
// attempt).
func Complete(ctx context.Context, rec Recorder, r Rules) (Step, error) {
	l, e, err := rec.Record(ctx)
	if err != nil {
		return Step{}, err
	}
	step := l.Next(e, r)
	return step, rec.Act(ctx, step)
}

// Progress is what one Driver.Step did.
type Progress int

const (
	// Settled: the test already had its verdict; nothing was done.
	Settled Progress = iota
	// Pending: the attempt is owed and nothing is running for it.
	Pending
	// InFlight: the attempt is running.
	InFlight
	// Completed: an attempt finished and was recorded. The test may or may
	// not have settled; the Ledger says which.
	Completed
)

// Driver runs one test's attempt loop over a Launcher.
//
// The operator is reconcile-driven, so it calls Step once per pass and acts on
// the Progress; the bare-metal CLI calls Run, which blocks until the test has
// its verdict. Both are the same sequence — observe, start, harvest, complete,
// clean up — and Step never does more than one attempt's worth of it, so a
// pass that recorded an attempt returns before launching the next.
type Driver struct {
	Ledger   Ledger
	Launcher Launcher
	Rules    Rules
}

// Step advances the test by at most one attempt transition.
func (d Driver) Step(ctx context.Context) (Progress, error) {
	n, settled := d.Ledger.Attempt()
	if settled {
		return Settled, nil
	}
	st, err := d.Launcher.Observe(ctx, n)
	if err != nil {
		return Pending, err
	}
	if st == NotLaunched {
		if st, err = d.Launcher.Start(ctx, n); err != nil {
			return Pending, err
		}
	}
	switch st {
	case NotLaunched, Held:
		return Pending, nil
	case Running:
		return InFlight, nil
	}
	rec, err := d.Launcher.Harvest(ctx, n)
	if err != nil {
		return Pending, err
	}
	if _, err := Complete(ctx, rec, d.Rules); err != nil {
		return Completed, err
	}
	return Completed, d.Launcher.Cleanup(ctx, n)
}

// Run drives the test until it has its verdict, waiting on the launcher
// whenever a step leaves the attempt held or running.
func (d Driver) Run(ctx context.Context) error {
	for {
		p, err := d.Step(ctx)
		if err != nil || p == Settled {
			return err
		}
		if p == Completed {
			continue
		}
		n, _ := d.Ledger.Attempt()
		if err := d.Launcher.Wait(ctx, n); err != nil {
			return err
		}
	}
}
