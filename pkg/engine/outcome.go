// Package engine is the part of executing a burn-in test that does not depend
// on how the runner was launched: the rules that turn one runner execution into
// a phase, a message and structured evidence.
//
// Both dispatchers call it — internal/controller, which launches a pod and reads
// its log, and pkg/localrun, which launches a container on a bare host and reads
// its stdout. Before this package each carried its own copy of these rules,
// held in step only by mirrored test tables (pkg/localrun/conformance_test.go),
// and a divergence would surface as a node that passes on one path and fails
// on the other.
//
// It is the first slice of #646's execution engine. The attempt/repeat/retry
// and segment bookkeeping around these rules still lives in each dispatcher,
// because each persists it in its own shape (a TestResult in status, a
// journal); what is here is the decision those loops act on.
package engine

import (
	"fmt"
	"sort"
	"strings"

	api "github.com/baldwinSPC/glimmer-burnin/api/v1alpha1"
	"github.com/baldwinSPC/glimmer-burnin/pkg/runner"
	"github.com/baldwinSPC/glimmer-burnin/pkg/verdict"
)

// Evidence is the structured half of an outcome — everything a consumer would
// otherwise have to parse out of the message, which names only the first
// violation.
type Evidence struct {
	Violations   []api.Violation
	NotEvaluated []api.NotEvaluated
	Applied      []api.AppliedGate
	Unmeasurable []string
}

// Wording is the part of an outcome's MESSAGE the two dispatchers still say
// differently. The phase and the evidence never depend on it; the table test in
// this package runs every case under both and asserts exactly that.
//
// It exists so that unifying the words is a one-line change made deliberately,
// rather than a side effect of sharing the rules.
type Wording struct {
	// EmptyHarvest is the message for an exit 0 that printed nothing while
	// thresholds were owed. It takes one %d: the threshold count.
	EmptyHarvest string
	// UndeclaredSkip leads the message for an exit 2 with no skip declaration.
	UndeclaredSkip string
	// MaxNamedInvalid bounds how many contract-rejected metric names a message
	// spells out. The count is always exact.
	MaxNamedInvalid int
}

// OperatorWording is what internal/controller records.
var OperatorWording = Wording{
	EmptyHarvest: "runner exited 0 but reported no metrics at all — it measured nothing, so the test's %d " +
		"threshold(s) could not be evaluated; no verdict (a runner killed or evicted before it printed looks like this)",
	// pkg/runner sets Result.UndeclaredSkip when a runner exits 2 without
	// printing a skip declaration. Without this lead the stored message for a Go
	// panic is a stack frame, read a month later with nothing saying the runner
	// most likely crashed.
	UndeclaredSkip: "runner exited 2 (the skip code) without declaring a skip — it never " +
		"reported that this test does not apply to this hardware. An unrecovered Go panic exits 2, as does " +
		"every Go runtime fatal error (out of memory, concurrent map writes, stack exhaustion), so the " +
		"likeliest cause is a crashed runner: the hardware is UNJUDGED, not out of scope",
	MaxNamedInvalid: 8,
}

// LocalWording is what pkg/localrun records.
var LocalWording = Wording{
	EmptyHarvest: "runner exited 0 but reported nothing, with %d threshold(s) to evaluate — " +
		"the hardware was not measured and is UNJUDGED",
	UndeclaredSkip: "runner exited 2 (the skip code) without declaring a skip — an unrecovered Go panic " +
		"exits 2, as does every Go runtime fatal error, so the likeliest cause is a crashed " +
		"runner: the hardware is UNJUDGED, not out of scope",
	MaxNamedInvalid: 5,
}

// Outcome converts one runner execution into a phase.
//
// Thresholds are evaluated here, once, against a completed execution — never
// against a checkpoint. gatesAtEnd is set for one window of a segmented soak,
// which passes no gate here: they are applied once, to the aggregate, through
// Gate. The EMPTY-HARVEST rule still reads the test's real thresholds and still
// fires for a window: a segment that exits 0 having printed nothing measured
// nothing, and counting it would quietly shorten the soak.
//
// The violations are non-empty only when thresholds decided the phase. A
// runner's own exit 1 is its assertion about the hardware, not a threshold
// verdict, so it carries none.
func Outcome(spec api.BurnInTestSpec, parsed runner.Result, gatesAtEnd bool, w Wording) (api.RunPhase, string, Evidence) {
	var phase api.RunPhase
	var ev Evidence
	message := parsed.Message

	// The runner's own declarations survive whatever the thresholds decide.
	// "This part cannot produce this measurement" is a claim about the HARDWARE,
	// true of a passing run as much as a failing one.
	for name := range parsed.Unmeasurable {
		ev.Unmeasurable = append(ev.Unmeasurable, name)
	}
	sort.Strings(ev.Unmeasurable)

	switch parsed.Verdict {
	case runner.VerdictPass:
		switch {
		case len(spec.Thresholds) > 0 && parsed.ReportedNothing():
			// Exit 0, not one key=value line, and an acceptance bar to clear: a
			// SIGTERM, an eviction or a replaced controller all land here. Handing
			// an empty map to fail-closed evaluation manufactures a hardware
			// verdict out of an absence, so this is the retryable Error.
			//
			// THIS DOES NOT RELAX FAIL-CLOSED. A runner that reported SOME
			// metrics and omitted a gated one still Fails below. Only the TOTAL
			// absence of output qualifies.
			phase = api.RunError
			message = fmt.Sprintf(w.EmptyHarvest, len(spec.Thresholds))
			if parsed.Message != "" {
				// A runner that died saying why has told us the actual cause.
				message = strings.TrimSpace(message + " [runner said: " + parsed.Message + "]")
			}

		case parsed.Silent() && runner.OutputRequired(spec.Kind, spec.RequireOutput):
			// The same absence with NO acceptance bar. A pass marker is enough
			// here, but silence is not: it is the same "we do not know".
			phase = api.RunError
			message = runner.SilentPassMessage
			if parsed.Message != "" {
				message = strings.TrimSpace(message + " [runner said: " + parsed.Message + "]")
			}

		default:
			gates := spec.Thresholds
			if gatesAtEnd {
				gates = nil
			}
			var gateEv Evidence
			phase, message, gateEv = Gate(parsed.Metrics, parsed.Unmeasurable, gates, parsed.Message)
			ev.Violations = gateEv.Violations
			ev.NotEvaluated = gateEv.NotEvaluated
			ev.Applied = gateEv.Applied
		}

	case runner.VerdictFail:
		// Exit 1 is the runner's OWN assertion that this hardware failed, and it
		// is honoured whether or not any metric came with it.
		phase = api.RunFailed

	case runner.VerdictSkip:
		// Zero metrics is the NORMAL shape of a skip, and no threshold is
		// evaluated on this path, so the empty-harvest rule must not apply.
		phase = api.RunSkipped

	default:
		phase = api.RunError
		if parsed.UndeclaredSkip {
			// Lead with the explanation and DEMOTE the runner's own last line —
			// for a panic, the tail of the trace — to context.
			message = w.UndeclaredSkip
			if s := strings.TrimSpace(parsed.Message); s != "" {
				message += " [runner said: " + s + "]"
			}
		}
	}

	if len(parsed.InvalidNames) > 0 {
		// The COUNT is exact and the LIST is bounded: a Group execution
		// concatenates every rank's names, one per offending line.
		shown := parsed.InvalidNames
		suffix := ""
		if len(shown) > w.MaxNamedInvalid {
			shown = shown[:w.MaxNamedInvalid]
			suffix = fmt.Sprintf(", and %d more", len(parsed.InvalidNames)-w.MaxNamedInvalid)
		}
		message = strings.TrimSpace(message + fmt.Sprintf(
			" [runner emitted %d metric name(s) the contract rejects: %s%s]",
			len(parsed.InvalidNames), strings.Join(shown, ", "), suffix))
	}
	return phase, message, ev
}

// Gate applies a set of thresholds to a set of metrics and returns the phase
// they decide, the message that explains it, and the structured evidence.
//
// It is the ONE place a threshold becomes a phase: Outcome calls it with one
// execution's metrics, and each dispatcher's soak calls it with the
// accumulated aggregate. Sharing it is what guarantees a segmented soak and an
// unsegmented one report a shortfall in the same words.
//
// Evaluation is fail-closed. runnerSaid is the runner's own last line (or a
// message this project constructed for a Pair or Group), kept as context
// rather than replaced. Evidence.Unmeasurable is left for the caller.
func Gate(
	metrics map[string]string,
	unmeasurable map[string]bool,
	thresholds []api.Threshold,
	runnerSaid string,
) (api.RunPhase, string, Evidence) {
	var ev Evidence
	phase := api.RunPassed
	message := runnerSaid

	out := verdict.Evaluate(metrics, unmeasurable, thresholds)
	if !out.Passed {
		phase = api.RunFailed
		// THE RUNNER'S OWN MESSAGE IS KEPT, not replaced: a Pair or Group
		// message carries the clause saying the verdict is about the link or the
		// collective, and nothing else says it.
		message = out.Message
		if prior := strings.TrimSpace(runnerSaid); prior != "" {
			message = strings.TrimSpace(message + " [" + prior + "]")
		}
		ev.Violations = ViolationsFor(out)
		// Message names the first gate only; the summary names every one and
		// its cause.
		if more := out.ViolationSummary(); more != "" {
			message = strings.TrimSpace(message + " [" + more + "]")
		}
	}
	// A RequiredIfMeasurable gate the hardware cannot measure was not applied,
	// and the report has to say so.
	for _, n := range out.NotEvaluated {
		ev.NotEvaluated = append(ev.NotEvaluated, api.NotEvaluated{Metric: n.Metric, Reason: n.Reason})
	}
	if why := out.NotEvaluatedMessage(); why != "" {
		message = strings.TrimSpace(message + " [" + why + "]")
	}
	// Unconditional, unlike Violations: a Failed test still cleared some OTHER
	// gates (#262).
	ev.Applied = AppliedFor(out)
	return phase, message, ev
}

// InterruptedFailure is the message and violations for an attempt that errored
// after counting faults that already break a gate no retry could retract
// (verdict.InterruptedFaults). proven must be non-empty.
func InterruptedFailure(attempt int32, message string, proven []verdict.Violation) (string, []api.Violation) {
	out := verdict.Outcome{Violations: proven}
	msg := fmt.Sprintf("attempt %d errored (%s), but the faults it had already counted break a gate "+
		"no retry could retract: %s", attempt, message, proven[0].Reason)
	if more := out.ViolationSummary(); more != "" {
		msg = strings.TrimSpace(msg + " [" + more + "]")
	}
	return msg, ViolationsFor(out)
}

// ViolationsFor maps an evaluated outcome onto the API's own violation shape.
// pkg/verdict cannot import the API package back, so this is the one place
// that crossing happens.
func ViolationsFor(out verdict.Outcome) []api.Violation {
	if len(out.Violations) == 0 {
		return nil
	}
	vs := make([]api.Violation, 0, len(out.Violations))
	for _, v := range out.Violations {
		vs = append(vs, api.Violation{
			Index:      int32(v.Index),
			Metric:     v.Metric,
			Cause:      string(v.Cause),
			Kind:       string(v.Kind),
			Reason:     v.Reason,
			Provenance: string(v.Provenance),
		})
	}
	return vs
}

// AppliedFor is ViolationsFor's counterpart for the satisfied gates (#262).
func AppliedFor(out verdict.Outcome) []api.AppliedGate {
	if len(out.Applied) == 0 {
		return nil
	}
	ag := make([]api.AppliedGate, 0, len(out.Applied))
	for _, a := range out.Applied {
		ag = append(ag, api.AppliedGate{
			Index:      int32(a.Index),
			Metric:     a.Metric,
			Comparison: string(a.Comparison),
			Value:      a.Value,
			Provenance: string(a.Provenance),
		})
	}
	return ag
}
