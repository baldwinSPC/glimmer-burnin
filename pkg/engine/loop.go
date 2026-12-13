package engine

import (
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"

	api "github.com/baldwinSPC/glimmer-burnin/api/v1alpha1"
	"github.com/baldwinSPC/glimmer-burnin/pkg/verdict"
)

// Loop is one test's attempt bookkeeping, as a dispatcher holds it between
// attempts: the counters both dispatchers persist under their own field names
// (a TestResult in status, a journalled result). A dispatcher copies them in,
// asks Next what the attempt just decided means, and copies Step.Loop back.
//
// The rules the loop applies are the ones the design hangs off:
//
//   - REPEATS ARE AN AND. Every execution RepeatCount demands must pass; the
//     first Failed attempt settles the test and no later pass retracts it.
//   - A RETRY ONLY EVER FOLLOWS AN ERROR. An Error says the hardware was not
//     judged; a Failed attempt is a measurement, and re-running a measurement
//     until it comes out clean launders a fault into an acceptance.
//   - A SEGMENT IS NEITHER. One window of a segmented soak is not a test: it
//     folds into the aggregate the test's ONE verdict is read from.
type Loop struct {
	RepeatsRequired  int32
	RepeatsCompleted int32
	ErrorRetries     int32
	// RetryLimit is the error-retry budget: retryOnErrorLimit, or 0 where a
	// dispatcher never retries (an operator stage member).
	RetryLimit int32

	// SegmentsRequired is > 0 for a segmented soak, and only then are the
	// segment and interruption fields read.
	SegmentsRequired  int32
	SegmentsCompleted int32
	// Interruptions counts errored segments an interruption caused, covered by
	// the budget or not; MaxInterruptions is that budget.
	Interruptions    int32
	MaxInterruptions int32
	// Measured is whether the soak had measured this hardware at all before
	// the attempt being decided (SoakMeasured). Read only for a Skip.
	Measured bool
	// Aggregated is whether the soak's aggregate holds any measurement, which
	// an Error at the end must not throw away.
	Aggregated bool
}

// Segmented reports whether the loop is a segmented soak's.
func (l Loop) Segmented() bool { return l.SegmentsRequired > 0 }

// Executed is what one attempt established, after every rule that reads the
// dispatcher's own evidence has adjusted its phase and message.
type Executed struct {
	Attempt int32
	Phase   api.RunPhase
	Message string
	// Proven are faults the runner counted before an Error that break a gate
	// no retry could retract (verdict.InterruptedFaults, over whatever counts
	// the dispatcher keeps). Read only for an Error.
	Proven []verdict.Violation
	// Interrupted is whether an Error's message names an interruption — the
	// machinery around the hardware, not the hardware. Each dispatcher has its
	// own cause vocabulary.
	Interrupted bool
	// Permanent is whether an Error is a configuration fault that no retry
	// changes (a scratch directory the runner's uid cannot write): the retry
	// and interruption budgets are not spent on it, and it settles at once.
	// Read only for an Error.
	Permanent bool
}

// Reason is why the loop took the step it did. A dispatcher switches on it to
// choose which evidence a settled test carries and what to persist.
type Reason string

const (
	// RepeatPassed: the attempt passed and more repeats are owed.
	RepeatPassed Reason = "RepeatPassed"
	// RepeatsDone: the last owed repeat passed; settle with this attempt's
	// evidence.
	RepeatsDone Reason = "RepeatsDone"
	// SegmentCompleted: a soak window passed. The dispatcher folds it into
	// its aggregate; Step.SoakComplete says whether it was the last one, in
	// which case the gates are applied to the aggregate (Gate) and Conclude
	// renders the verdict.
	SegmentCompleted Reason = "SegmentCompleted"
	// AttemptFailed: settle Failed with this attempt's evidence, the retry
	// budget unspent. A segment that fails settles the soak.
	AttemptFailed Reason = "AttemptFailed"
	// AttemptSkipped: settle Skipped. Neither a repeat nor a retry would make
	// the test start applying.
	AttemptSkipped Reason = "AttemptSkipped"
	// DevicesLost: a soak window skipped after the soak had measured; settle
	// Failed with the aggregate's evidence. Both dispatchers apply it (#1058).
	DevicesLost Reason = "DevicesLost"
	// FaultsProven: an Error after faults no retry could retract; settle
	// Failed with Step.Violations.
	FaultsProven Reason = "FaultsProven"
	// SegmentInterrupted: the interruption budget paid for an errored
	// segment, which runs again at the same index.
	SegmentInterrupted Reason = "SegmentInterrupted"
	// ErrorRetry: the error budget paid for an errored attempt, which
	// consumes neither a repeat nor a segment.
	ErrorRetry Reason = "ErrorRetry"
	// SoakKeptOnError: the budgets are spent, and the soak's aggregate is the
	// Error's evidence rather than the empty attempt's.
	SoakKeptOnError Reason = "SoakKeptOnError"
	// Errored: the budgets are spent; settle Error with this attempt's
	// evidence.
	Errored Reason = "Errored"
	// SoakConcluded: the soak's one verdict, from Conclude.
	SoakConcluded Reason = "SoakConcluded"
)

// Step is the loop's decision for one attempt.
type Step struct {
	Reason Reason
	// Loop is the bookkeeping after this decision.
	Loop Loop
	// Final is the test's phase when the step settles it, "" while it stays
	// open.
	Final api.RunPhase
	// Message is the settled test's message, or the open test's progress line.
	Message string
	// Violations are the settled test's, for FaultsProven only.
	Violations []api.Violation
	// SoakComplete is set on SegmentCompleted for the last owed window.
	SoakComplete bool
	// Charged is set when the attempt was counted as an interruption, whether
	// or not the budget covered it; the dispatcher records its message as the
	// soak's last interruption.
	Charged bool
}

// Settled reports whether the step gave the test its verdict.
func (s Step) Settled() bool { return s.Final != "" }

// Rules is where the two dispatchers' loops still differ. Like Wording it
// exists so that unifying them is a deliberate one-line change.
type Rules struct {
	// SegmentInterrupted is the progress line for a covered interruption. It
	// uses explicit argument indexes: %[1]d the segment being re-run, %[2]s
	// the attempt's message, %[3]d interruptions so far, %[4]d the budget.
	SegmentInterrupted string
}

// OperatorRules is what internal/controller applies.
var OperatorRules = Rules{
	SegmentInterrupted: "segment %[1]d interrupted (%[2]s); resuming (%[3]d of %[4]d interruption(s) allowed)",
}

// LocalRules is what pkg/localrun applies.
var LocalRules = Rules{
	SegmentInterrupted: "segment %[1]d interrupted (%[2]s); running it again",
}

// SoakMeasured reports whether a segmented soak had measured this hardware at
// all before the attempt being decided: a completed segment, or any metric an
// earlier attempt reported — folded into the aggregate, kept apart as an
// errored segment's fault counts, or carried by an errored attempt's record.
// prior are those metric sets; the deciding attempt's own must not be among
// them, because it is the one being judged. Each dispatcher passes what it
// keeps, so the rule that a Skip after this is a lost device is one rule.
func SoakMeasured(segmentsCompleted int32, prior ...map[string]string) bool {
	if segmentsCompleted > 0 {
		return true
	}
	for _, m := range prior {
		if len(m) > 0 {
			return true
		}
	}
	return false
}

// DevicesLostMessage explains a Skip that arrived after the soak had measured.
const DevicesLostMessage = "DevicesLostDuringSoak: segment %d of %d reported that this test does not apply " +
	"(%s), after %d segment(s) had already measured this hardware. The devices were there and were " +
	"measured; a device that disappears mid-soak is a hardware failure, not a test out of scope"

// Next decides what one attempt's phase means for the test.
//
// The switch is exhaustive over the attempt phases and only the Error arm
// consults the retry budget. That is the rule, not an accident of structure.
func (l Loop) Next(e Executed, r Rules) Step {
	switch e.Phase {
	case api.RunPassed:
		if l.Segmented() {
			l.SegmentsCompleted++
			return Step{
				Reason:       SegmentCompleted,
				Loop:         l,
				Message:      fmt.Sprintf("segment %d/%d complete", l.SegmentsCompleted, l.SegmentsRequired),
				SoakComplete: l.SegmentsCompleted >= l.SegmentsRequired,
			}
		}
		l.RepeatsCompleted++
		if l.RepeatsCompleted >= l.RepeatsRequired {
			return Step{Reason: RepeatsDone, Loop: l, Final: api.RunPassed, Message: e.Message}
		}
		// More repeats owed. Sequential, because two concurrent copies on one
		// machine would contend for the very resource under test.
		return Step{Reason: RepeatPassed, Loop: l,
			Message: fmt.Sprintf("attempt %d/%d passed", l.RepeatsCompleted, l.RepeatsRequired)}

	case api.RunFailed:
		// A fault observed at hour six is a fault; continuing to burn is not
		// evidence-gathering, it is hoping.
		return Step{Reason: AttemptFailed, Loop: l, Final: api.RunFailed, Message: e.Message}

	case api.RunSkipped:
		// A SKIP AFTER THE SOAK HAS MEASURED IS A LOST DEVICE. On segment one
		// a skip means the test does not apply; on segment forty, after the
		// devices were there and measured, it means they went away under load.
		// Fail-closed on both paths: a Skipped verdict on a node that was
		// only partly measured would read as "nothing wrong".
		if l.Segmented() && l.Measured {
			return Step{Reason: DevicesLost, Loop: l, Final: api.RunFailed,
				Message: fmt.Sprintf(DevicesLostMessage, l.SegmentsCompleted+1, l.SegmentsRequired,
					strings.TrimSpace(e.Message), l.SegmentsCompleted)}
		}
		return Step{Reason: AttemptSkipped, Loop: l, Final: api.RunSkipped, Message: e.Message}
	}

	// Error. A FAULT COUNTED BEFORE THE ERROR IS STILL A FAULT: a retry that
	// comes out clean must not erase it.
	if len(e.Proven) > 0 {
		msg, violations := InterruptedFailure(e.Attempt, e.Message, e.Proven)
		return Step{Reason: FaultsProven, Loop: l, Final: api.RunFailed, Message: msg, Violations: violations}
	}
	if e.Permanent {
		// Not a transient failure: a second pod meets the same directory. The
		// soak's windows already measured are kept, as for any Error.
		if l.Segmented() && l.Aggregated {
			return Step{Reason: SoakKeptOnError, Loop: l, Final: api.RunError, Message: e.Message}
		}
		return Step{Reason: Errored, Loop: l, Final: api.RunError, Message: e.Message}
	}
	charged := false
	if l.Segmented() && e.Interrupted {
		// Counted always, paid for from the interruption budget while it
		// lasts, and the soak resumes at the SAME segment index — nothing
		// measured is lost and nothing unmeasured is counted.
		covered := l.Interruptions < l.MaxInterruptions
		l.Interruptions++
		charged = true
		if covered {
			return Step{Reason: SegmentInterrupted, Loop: l, Charged: true,
				Message: fmt.Sprintf(r.SegmentInterrupted,
					l.SegmentsCompleted+1, e.Message, l.Interruptions, l.MaxInterruptions)}
		}
	}
	if l.ErrorRetries < l.RetryLimit {
		// An errored attempt measured nothing, so it consumes neither a repeat
		// nor a segment, and the retry re-runs THE SAME segment index.
		l.ErrorRetries++
		return Step{Reason: ErrorRetry, Loop: l, Charged: charged,
			Message: fmt.Sprintf("attempt %d errored (%s); retrying", e.Attempt, e.Message)}
	}
	if l.Segmented() && l.Aggregated {
		// AN ERROR AT THE END DOES NOT DISCARD THE SOAK: an Error asserts
		// nothing about the hardware, which is no reason to throw away the
		// windows that did.
		return Step{Reason: SoakKeptOnError, Loop: l, Charged: charged, Final: api.RunError, Message: e.Message}
	}
	return Step{Reason: Errored, Loop: l, Charged: charged, Final: api.RunError, Message: e.Message}
}

// Conclude renders a soak's verdict once its gates were applied to the
// aggregate: final and message are what they decided. The one repeat a
// segmented test owes is the soak itself, so a pass completes it.
func (l Loop) Conclude(final api.RunPhase, message string) Step {
	if final == api.RunPassed {
		l.RepeatsCompleted = l.RepeatsRequired
	}
	return Step{Reason: SoakConcluded, Loop: l, Final: final, Message: message}
}

// SoakSummary leads a soak's verdict with how much was actually burned in,
// because it is the first thing anyone reading the verdict wants and the only
// place it is stated in words. rest is what the gates said.
func SoakSummary(completed, segmentSeconds int32, rest string) string {
	msg := fmt.Sprintf("%d segment(s) of %ds completed", completed, segmentSeconds)
	if rest = strings.TrimSpace(rest); rest != "" {
		msg += "; " + rest
	}
	return msg
}

// Trigger says why an attempt is happening, derived from the attempt before it
// rather than tracked separately, so the recorded history cannot disagree with
// what caused it. A soak's next window is AttemptSegment, not a repeat: the
// previous window folded into the aggregate this test's one verdict is read
// from, where a repeat is the whole test run again for a verdict of its own.
func Trigger(first, previousErrored, segmented bool) api.AttemptTrigger {
	switch {
	case first:
		return api.AttemptInitial
	case previousErrored:
		return api.AttemptErrorRetry
	case segmented:
		return api.AttemptSegment
	}
	return api.AttemptRepeat
}

// Load is how continuously a soak held its load: bookkeeping, never a verdict.
type Load struct {
	// Seconds is time an attempt of the soak was running, over every attempt
	// whose end is known.
	Seconds int64
	// MaxGapSeconds is the longest the part sat without load between one
	// attempt and the next.
	MaxGapSeconds int64
	// DutyPct is Seconds over the soak's wall time, one decimal place.
	DutyPct string
	// LastEndedAt is when the last attempt's load ended.
	LastEndedAt *time.Time
}

// Record folds one attempt that started into the record. ended is nil for an
// attempt whose end nobody saw (lost with the session running it): it adds no
// load, and the next gap is measured from its start, which can overstate a gap
// and never understates one. soakStart may be nil, which leaves DutyPct alone.
func (c Load) Record(soakStart *time.Time, started time.Time, ended *time.Time) Load {
	if c.LastEndedAt != nil {
		if gap := secondsBetween(*c.LastEndedAt, started); gap > c.MaxGapSeconds {
			c.MaxGapSeconds = gap
		}
	}
	end := started
	if ended != nil {
		end = *ended
		c.Seconds += secondsBetween(started, end)
	}
	c.LastEndedAt = &end
	if soakStart != nil {
		if wall := end.Sub(*soakStart).Seconds(); wall > 0 {
			pct := math.Min(100, 100*float64(c.Seconds)/wall)
			c.DutyPct = strconv.FormatFloat(pct, 'f', 1, 64)
		}
	}
	return c
}

// secondsBetween is whole seconds from a to b, never negative.
func secondsBetween(a, b time.Time) int64 {
	if d := int64(b.Sub(a) / time.Second); d > 0 {
		return d
	}
	return 0
}
