package localrun

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	api "github.com/baldwinSPC/glimmer-burnin/api/v1alpha1"
	"github.com/baldwinSPC/glimmer-burnin/pkg/contract"
	"github.com/baldwinSPC/glimmer-burnin/pkg/engine"
	"github.com/baldwinSPC/glimmer-burnin/pkg/plan"
	"github.com/baldwinSPC/glimmer-burnin/pkg/runner"
	"github.com/baldwinSPC/glimmer-burnin/pkg/verdict"
)

// errRefused is Start's answer for a test that settled without an attempt: a
// test that cannot be turned into a container invocation. runTest returns its
// result, and no error, because the run goes on.
var errRefused = errors.New("test settled without an attempt")

// containerLauncher is pkg/engine's Launcher, and its Ledger, for one test on
// this host: an attempt is one container, run to its end by Start. runTest
// calls Driver.Run on it, which blocks until the test has its verdict.
//
// The operator's podLauncher is the same interface over a pod, stepped once
// per reconcile; the loop both drive is the engine's.
type containerLauncher struct {
	p          Plan
	t          PlannedTest
	rt         ContainerRuntime
	h          Hooks
	now        Clock
	runStarted time.Time
	o          Options
	segmented  bool

	// res is runTest's result, written in place.
	res *TestResult
	// lost is the attempt an earlier session had running when it ended: the
	// first attempt this session records, without launching anything.
	lost *InFlight
	// settled is set once a step gives the test its verdict.
	settled bool
	// writeChecked is set once the test's scratch directories were checked
	// against the runner's uid (#1134): once per test, not per attempt.
	writeChecked bool

	// The attempt Start ran, or Observe found lost, for Harvest.
	ran ranAttempt
}

// ranAttempt is what one attempt established, after every rule that reads this
// dispatcher's own evidence.
type ranAttempt struct {
	parsed   runner.Result
	phase    api.RunPhase
	message  string
	ev       evidence
	exitCode int
	started  time.Time
	ended    *time.Time
}

// Attempt is the attempt the test is on. Every attempt appends one record, so
// the next one's number is one past them.
func (l *containerLauncher) Attempt() (int32, bool) {
	return int32(len(l.res.Attempts)) + 1, l.settled
}

// Observe reports the attempt an earlier session lost as Finished; anything
// else has yet to be launched, because no attempt outlives Start.
func (l *containerLauncher) Observe(_ context.Context, _ int32) (engine.Status, error) {
	if l.lost == nil {
		return engine.NotLaunched, nil
	}
	// It measured nothing anyone saw, so it is an Error — and the cause leads,
	// so it is charged as the interruption it was.
	message := HostInterruptedCause + ": the session running this attempt ended"
	if l.o.Resume != nil && l.o.Resume.Cause != "" {
		message = l.o.Resume.Cause
	}
	l.ran = ranAttempt{phase: api.RunError, message: message, exitCode: -1, started: l.lost.StartedAt}
	l.lost = nil
	return engine.Finished, nil
}

// Start runs the attempt's container to its end.
func (l *containerLauncher) Start(ctx context.Context, attempt int32) (engine.Status, error) {
	p, t, rt, h, now, o, res := l.p, l.t, l.rt, l.h, l.now, l.o, l.res
	if err := ctx.Err(); err != nil {
		res.Phase = api.RunError
		res.Message = "run cancelled before this test reached a verdict"
		res.FinishedAt = now()
		return engine.Held, err
	}

	spec, err := Translate(p, t)
	if err != nil {
		// A test that cannot be turned into a container invocation is a
		// configuration Error, not a hardware verdict — the same phase the
		// operator gives an unresolvable image.
		res.Phase = api.RunError
		res.Message = err.Error()
		res.FinishedAt = now()
		return engine.Held, errRefused
	}
	spec.Env["BURNIN_ATTEMPT"] = fmt.Sprint(attempt)
	var segment int32
	if l.segmented {
		// ONE WINDOW, sized and deadlined as the operator sizes a segment's
		// pod (executionDurationSeconds).
		seg := res.Segments.SegmentSeconds
		spec.Env["BURNIN_DURATION_SECONDS"] = fmt.Sprint(seg)
		spec.Timeout = time.Duration(seg+plan.DeadlineGraceSeconds(&t.Spec)) * time.Second
		segment = res.Segments.Completed + 1
	}

	if pl, ok := rt.(Puller); ok {
		// Fetched before the attempt is in flight, so a resume's create
		// window bounds only create and start (#1011).
		spec = pl.Pull(ctx, spec)
	}
	if !l.writeChecked {
		// After the pull, so the image config is there to read its USER;
		// before the attempt is journalled, so a refusal starts nothing.
		l.writeChecked = true
		refusal, warnings := hostPathWriteCheck(ctx, rt, spec)
		for _, w := range warnings {
			h.warning(t.Name, w)
		}
		if refusal != "" {
			res.Phase = api.RunError
			res.Message = refusal
			res.FinishedAt = now()
			return engine.Held, errRefused
		}
	}
	started := now()
	if o.Journal != nil {
		spec.Name = NewContainerName()
		if err := o.Journal.AttemptStarting(InFlight{
			Test: t.Name, Attempt: attempt, Segment: segment, Container: spec.Name, StartedAt: started,
		}); err != nil {
			return engine.Held, fmt.Errorf("journal: %w", err)
		}
	}
	closeWindow := o.NodeTelemetry.window(t.Name, attempt)
	exec, err := runOnce(ctx, rt, spec, t, attempt, started, l.runStarted, p, h, now)
	nodeAgg := closeWindow()
	if o.Journal != nil && ctx.Err() != nil {
		// STOPPED, not finished: the journal still holds this attempt as in
		// flight, and a resume charges it as the interruption it is rather
		// than this session guessing at a verdict.
		return engine.Running, ctx.Err()
	}
	verdictExit := exec.ExitCode
	if err != nil {
		// The runtime itself failed. Recorded as an Error attempt so the
		// retry budget applies, rather than aborting the whole run: a
		// transient docker hiccup is exactly what retries are for. The
		// verdict never reads its exit as a runner's, even when the runtime
		// used the runner contract's 1 for its own failure (#607); the
		// streams and that exit stay as the record.
		verdictExit = -1
		if exec.ExitCode == 0 {
			exec.ExitCode = -1
		}
		if strings.TrimSpace(exec.Stderr) == "" {
			exec.Stderr = err.Error()
		}
	} else {
		// The runtime ran the container, whatever its verdict. A runtime
		// that could not run it at all ran no image, so names none.
		res.RunnerImages = addSorted(res.RunnerImages, spec.Image)
	}

	// Compared with the pinned manifest before anything reads the result,
	// exactly as the operator does in harvestPod. A collision error needs no
	// handling here: the colliding name is withheld, so its gate fails closed
	// and names the metric.
	h.execution(t.Name, attempt, exec)
	parsed, _ := plan.ApplyManifest(t, runner.ParseStreams(string(t.Spec.Kind), exec.Stdout, exec.Stderr, verdictExit))
	measured := len(parsed.Printed()) > 0
	parsed = mergeNodeTelemetry(parsed, nodeAgg)
	h.attempt(t.Name, attempt, parsed)

	phase, message, ev := outcome(t, parsed, l.segmented)
	msg, absent := expectedHardwareAbsent(p, spec, phase, parsed, message)
	if absent {
		phase, message = api.RunFailed, msg
	}
	var diagnostic string
	switch {
	case exec.HeartbeatLost, exec.TimedOut:
		// The watchdog's or the deadline's account leads, as the operator's
		// does: it is the cause, and whatever the runner last printed (a soak's
		// progress line, say) is not.
		phase, message = api.RunError, strings.TrimSpace(firstLine(exec.Stderr)+bracket(parsed.Message))
	case err != nil:
		// The runtime's own account of why nothing ran.
		diagnostic = err.Error()
	case exec.Stderr == "" || absent:
	case phase == api.RunError && !measured:
		diagnostic = stderrExcerpt(exec)
	case phase == api.RunError && parsed.Message == "":
		// Nothing on stdout explained an Error. The runtime's own words are
		// the only account of what happened, and dropping them leaves a
		// verdict nobody can act on.
		diagnostic = stderrLine(exec)
	case phase == api.RunFailed && !measured:
		// A runner that failed without measuring anything explains itself,
		// if anywhere, at the end of its stderr.
		diagnostic = lastStderrLines(exec.Stderr)
	}
	if lead := abnormalExit(exec); lead != "" && err == nil && phase == api.RunError {
		// The runner did not choose this exit, so what ended it leads (#1147),
		// as the kubelet's account does on the operator's path. Its own words
		// follow as its last output, never as the cause.
		if rest := strings.TrimSpace(message); rest != "" {
			lead += " [" + rest + "]"
		}
		switch {
		case diagnostic == "":
		case isRuntimeFailure(exec.ExitCode):
			lead += " [" + diagnostic + "]" // the runtime's own error
		default:
			lead += " [last output: " + diagnostic + "]"
		}
		message, diagnostic = lead, ""
	}
	if diagnostic != "" && diagnostic != strings.TrimSpace(message) {
		// A message that already IS the diagnostic (the dynamic loader's
		// line, read from stderr) is not repeated.
		message = strings.TrimSpace(message + " [" + diagnostic + "]")
	}
	if phase == api.RunError {
		// An Error carries no measurand, however it became one: what the
		// runner printed is kept apart, in PartialMetrics (runner.Result.Partial).
		parsed = parsed.Withhold()
	}
	e := now()
	l.ran = ranAttempt{
		parsed: parsed, phase: phase, message: message, ev: ev,
		exitCode: exec.ExitCode, started: started, ended: &e,
	}
	return engine.Finished, nil
}

// Wait has nothing to wait for: Start returns only once the container has
// ended, and a held attempt is one Start already settled or abandoned.
func (l *containerLauncher) Wait(context.Context, int32) error { return nil }

// Harvest hands over what Start, or Observe, read.
func (l *containerLauncher) Harvest(_ context.Context, attempt int32) (engine.Recorder, error) {
	return &containerBook{l: l, attempt: attempt, ran: l.ran}, nil
}

// Cleanup has nothing to release: the runtime removes the container when it
// exits, and the journal entry it ran under is closed by the attempt's record.
func (l *containerLauncher) Cleanup(context.Context, int32) error { return nil }

// containerBook records one attempt on the journalled result.
type containerBook struct {
	l       *containerLauncher
	attempt int32
	ran     ranAttempt
}

// record makes an open test's progress durable before the next attempt.
func (b *containerBook) record() error {
	if b.l.o.Journal == nil {
		return nil
	}
	if err := b.l.o.Journal.AttemptRecorded(copyResult(*b.l.res)); err != nil {
		return fmt.Errorf("journal: %w", err)
	}
	return nil
}

// Record appends the attempt and says what it established.
func (b *containerBook) Record(context.Context) (engine.Loop, engine.Executed, error) {
	l, res, a := b.l, b.l.res, b.ran
	trigger := triggerFor(*res, b.attempt, l.segmented)
	finished := a.started
	if a.ended != nil {
		finished = *a.ended
	}
	res.Attempts = append(res.Attempts, Attempt{
		Attempt:    b.attempt,
		Trigger:    trigger,
		Phase:      a.phase,
		ExitCode:   a.exitCode,
		StartedAt:  a.started,
		FinishedAt: finished,
		Metrics:    a.parsed.Metrics,
		Partial:    a.parsed.Partial,
		Message:    a.message,
	})
	if l.segmented {
		recordContinuity(res.Segments, a.started, a.ended)
	}
	if len(a.parsed.Metrics) > 0 {
		res.Metrics = a.parsed.Metrics
	}
	res.PartialMetrics = a.parsed.Partial

	var proven []verdict.Violation
	if a.phase != api.RunPassed && a.phase != api.RunFailed && a.phase != api.RunSkipped {
		// Faults the runner counted before the attempt errored break a gate
		// no retry could retract.
		// An Error's counts are in Partial: kept out of the measurement,
		// never out of this rule.
		proven = verdict.InterruptedFaults(a.parsed.Printed(), l.t.Spec.Thresholds)
	}
	return loopOf(*res, l.p, l.o, l.segmented), engine.Executed{
		Attempt:     b.attempt,
		Phase:       a.phase,
		Message:     a.message,
		Proven:      proven,
		Interrupted: InterruptionCause(a.message) != "",
	}, nil
}

// Act applies the loop's decision: the evidence each step settles with, and
// making an open test's progress durable.
func (b *containerBook) Act(_ context.Context, step engine.Step) error {
	l, res, a := b.l, b.l.res, b.ran
	settleWith := func(final api.RunPhase, msg string, metrics map[string]string, ev evidence) error {
		res.Phase = final
		res.FinishedAt = l.now()
		res.Message = msg
		res.Metrics = metrics
		res.PartialMetrics = nil
		if final == api.RunError {
			res.PartialMetrics = a.parsed.Partial
		}
		// Assigned unconditionally and from the SAME evidence as Metrics, so
		// a retry that passes cannot keep its predecessor's evidence.
		res.Violations = ev.violations
		res.NotEvaluated = ev.notEvaluated
		res.Applied = ev.applied
		res.Unmeasurable = ev.unmeasurable
		l.settled = true
		return nil
	}
	applyLoop(res, step)
	if step.Charged {
		res.Segments.Continuity.LastInterruption = a.message
	}

	switch step.Reason {
	case engine.SegmentCompleted:
		// foldSegment, then segmentVerdict: the aggregate is the soak, and
		// the gates are applied to it once, after the last window.
		s := res.Segments
		s.Aggregated = contract.FoldMetrics(l.t.Spec.Kind, s.Aggregated, a.parsed.Metrics)
		res.Unmeasurable = contract.FoldUnmeasurable(res.Unmeasurable, a.parsed.Unmeasurable, s.Aggregated)
		if len(s.Aggregated) > 0 {
			res.Metrics = s.Aggregated
		}
		if step.SoakComplete {
			final, msg, aggEv := gateAggregate(l.t, s.Aggregated, res.Unmeasurable, a.parsed.Message)
			concluded := step.Loop.Conclude(final, engine.SoakSummary(s.Completed, s.SegmentSeconds, msg))
			applyLoop(res, concluded)
			return settleWith(concluded.Final, concluded.Message, s.Aggregated, aggEv)
		}
		res.Message = step.Message
		return b.record()

	case engine.RepeatPassed:
		res.Message = step.Message
		return b.record()

	case engine.FaultsProven:
		ev := evidence{violations: step.Violations, unmeasurable: a.ev.unmeasurable}
		metrics := a.parsed.Metrics
		if len(metrics) == 0 {
			// The attempt errored, so its readings were withheld: the Fail
			// carries the fault counts that proved it, and nothing else.
			metrics = verdict.WindowedCounts(a.parsed.Partial)
		}
		return settleWith(step.Final, step.Message, metrics, ev)

	case engine.SegmentInterrupted, engine.ErrorRetry:
		// An errored attempt measured nothing, so it consumes neither a
		// repeat nor a segment.
		res.Message = step.Message
		return b.record()

	case engine.DevicesLost:
		// A SKIP AFTER THE SOAK HAS MEASURED IS A LOST DEVICE, as the
		// operator settles it: Failed, with what the soak measured (#1058).
		return settleWith(step.Final, step.Message, res.Segments.Aggregated,
			evidence{unmeasurable: res.Unmeasurable})

	case engine.SoakKeptOnError:
		// AN ERROR AT THE END DOES NOT DISCARD THE SOAK: what the clean
		// segments measured stays the result's evidence.
		return settleWith(step.Final, step.Message, res.Segments.Aggregated,
			evidence{unmeasurable: res.Unmeasurable})
	}
	// RepeatsDone, AttemptFailed, AttemptSkipped, Errored: settled with this
	// attempt's own evidence. A Failed attempt settles with the retry budget
	// UNSPENT, at whatever hour it happened; a Skipped one will not start
	// applying by being repeated.
	return settleWith(step.Final, step.Message, a.parsed.Metrics, a.ev)
}
