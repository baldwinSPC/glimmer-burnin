package localrun

import (
	"context"
	"crypto/rand"
	"math"
	"strconv"
	"strings"
	"time"

	api "github.com/baldwinSPC/glimmer-burnin/api/v1alpha1"
	"github.com/baldwinSPC/glimmer-burnin/pkg/verdict"
)

// ─── Soaks that outlive the session running them ────────────────────────────
//
// Without a journal a soak runs as ONE execution for its whole duration (see
// durationSeconds): nothing here could have kept the progress of a shorter
// window, so slicing would buy nothing. WITH one, a bare host meets the failure
// segmenting exists for in a cluster — an SSH session dropped, the host
// rebooted, the CLI killed — and the soak is cut into the operator's windows
// (pkg/plan.SegmentsRequired), each folded into the aggregate by the shared
// fold (pkg/contract.FoldMetrics) and journalled before the next starts. A
// resumed run continues at the next segment and pays for the one it lost from
// the interruption budget, exactly as the operator does for a pod lost to the
// cluster.
//
// The verdict is unchanged by any of this: the gates are applied ONCE, to the
// aggregate, after the last segment, as completeAttempt and segmentVerdict do.

// HostInterruptedCause leads the Error message of an attempt that was running
// when the session running it ended — a reboot, a crash, a SIGKILL, or a stop
// someone asked for. It is this dispatcher's PodVanished: the load stopped
// because of what happened AROUND the hardware, not because of the hardware.
const HostInterruptedCause = "HostInterrupted"

// interruptionCauses are the Error-message tokens that mark an interruption,
// the operator's vocabulary plus this dispatcher's own. HeartbeatLost is the
// watchdog's, which `burnin run` applies to a running container too.
var interruptionCauses = []string{HostInterruptedCause, "HeartbeatLost"}

// InterruptionCause is the cause token an Error message leads with, or "" for
// an Error that is not an interruption.
func InterruptionCause(message string) string {
	for _, c := range interruptionCauses {
		if strings.HasPrefix(message, c+":") {
			return c
		}
	}
	return ""
}

// Segments is a segmented soak's bookkeeping on its result: the operator's
// SegmentsRequired / SegmentsCompleted / AggregatedMetrics, and its continuity
// record under the operator's field names.
type Segments struct {
	Required       int32             `json:"required"`
	Completed      int32             `json:"completed"`
	SegmentSeconds int32             `json:"segmentSeconds"`
	Aggregated     map[string]string `json:"aggregated,omitempty"`
	Continuity     Continuity        `json:"continuity"`
}

// Continuity is how continuously a soak held its load, in the operator's
// vocabulary (status.results[].continuity). Bookkeeping, never a verdict.
type Continuity struct {
	// Interruptions counts attempts lost to the machinery around the hardware;
	// each re-ran the same segment index.
	Interruptions    int32  `json:"interruptions,omitempty"`
	LastInterruption string `json:"lastInterruption,omitempty"`
	// LoadSeconds is time a container of this soak was running, over every
	// attempt whose end is known. An attempt lost with its session has no
	// known end and contributes none.
	LoadSeconds int64 `json:"loadSeconds,omitempty"`
	// MaxLoadGapSeconds is the longest the part sat without load between one
	// attempt and the next. For an attempt lost with its session it is
	// measured from when that attempt STARTED, so it can overstate a gap and
	// never understates one.
	MaxLoadGapSeconds int64      `json:"maxLoadGapSeconds,omitempty"`
	LoadDutyPct       string     `json:"loadDutyPct,omitempty"`
	LastLoadEndedAt   *time.Time `json:"lastLoadEndedAt,omitempty"`
	// ResumedFrom names the session this soak continued, when it did.
	ResumedFrom   string     `json:"resumedFrom,omitempty"`
	SoakStartedAt *time.Time `json:"soakStartedAt,omitempty"`
}

// Journal makes a run's progress durable as it happens. Every call must be
// durable when it returns: an error stops the run, because an attempt whose
// start or result cannot be recorded is one a resume could not account for.
type Journal interface {
	// AttemptStarting is called before an attempt's container is started.
	AttemptStarting(InFlight) error
	// AttemptRecorded is called after an attempt is decided and the test is
	// still open, with the result so far.
	AttemptRecorded(TestResult) error
	// TestSettled is called once per test, when it reaches its verdict.
	TestSettled(TestResult) error
}

// InFlight is an attempt that has been started and not yet recorded.
type InFlight struct {
	Test    string `json:"test"`
	Attempt int32  `json:"attempt"`
	// Segment is the 1-based index of the soak window this attempt runs, or 0
	// for an unsegmented test.
	Segment int32 `json:"segment,omitempty"`
	// Container is the name the container was started under, so a resume can
	// stop one its predecessor left running.
	Container string    `json:"container,omitempty"`
	StartedAt time.Time `json:"startedAt"`
}

// Resume is what an earlier session established, handed to the next one.
type Resume struct {
	// StartedAt is when the run first started, so the report covers it all.
	StartedAt time.Time
	// Settled are the tests that reached a verdict. They are not run again.
	Settled []TestResult
	// InProgress is the open test's result as last recorded, or nil.
	InProgress *TestResult
	// InFlight is the attempt that was running when the session ended, or nil.
	InFlight *InFlight
	// StageInFlight are the attempts of a mixed-load stage's members that were
	// running together when the session ended, or nil. See StageJournal.
	StageInFlight []InFlight
	// Cause is the lost attempt's message, led by HostInterruptedCause.
	Cause string
	// From names the session being continued, for Continuity.ResumedFrom.
	From string
}

// Options configure RunWithOptions.
type Options struct {
	// Journal, when set, segments soaks and records every attempt.
	Journal Journal
	// Resume continues an earlier session's run.
	Resume *Resume
	// MaxInterruptions is each soak's interruption budget, the counterpart of
	// the operator's spec.soak.maxInterruptions: an interrupted segment is paid
	// for from here before retryOnErrorLimit. 0 keeps every interruption on
	// retryOnErrorLimit, as every Error is.
	MaxInterruptions int32
	// Clock replaces time.Now, for tests.
	Clock Clock
	// NodeTelemetry, when set, files the node sampler's series for each
	// attempt's window and merges its aggregates into the verdict (#949).
	NodeTelemetry *NodeTelemetry
}

// RunWithOptions executes a plan as Run does, journalled and resumable.
func RunWithOptions(ctx context.Context, p Plan, rt ContainerRuntime, h Hooks, o Options) (Report, error) {
	now := o.Clock
	if now == nil {
		now = time.Now
	}
	return runPlan(ctx, p, rt, h, now, o)
}

// segmentedHere reports whether this dispatcher slices t's soak: only when a
// journal keeps what each window established.
func segmentedHere(o Options, t PlannedTest) bool {
	return o.Journal != nil && t.Spec.Soak != nil
}

// recordContinuity folds one attempt that started into the soak's load record,
// as the operator's recordContinuity does. ended is nil for an attempt lost
// with its session, whose end nobody saw.
func recordContinuity(s *Segments, started time.Time, ended *time.Time) {
	c := &s.Continuity
	if c.LastLoadEndedAt != nil {
		if gap := int64(started.Sub(*c.LastLoadEndedAt) / time.Second); gap > c.MaxLoadGapSeconds {
			c.MaxLoadGapSeconds = gap
		}
	}
	end := started
	if ended != nil {
		end = *ended
		c.LoadSeconds += int64(end.Sub(started) / time.Second)
	}
	end = end.UTC()
	c.LastLoadEndedAt = &end
	if c.SoakStartedAt != nil {
		if wall := end.Sub(*c.SoakStartedAt).Seconds(); wall > 0 {
			pct := math.Min(100, 100*float64(c.LoadSeconds)/wall)
			c.LoadDutyPct = strconv.FormatFloat(pct, 'f', 1, 64)
		}
	}
}

// gateAggregate applies a soak's gates ONCE to its aggregate, as the
// operator's gateOutcome does at the last segment.
func gateAggregate(t PlannedTest, agg map[string]string, unmeasurable []string, runnerSaid string) (api.RunPhase, string, evidence) {
	declared := map[string]bool{}
	for _, n := range unmeasurable {
		declared[n] = true
	}
	ev := evidence{unmeasurable: append([]string(nil), unmeasurable...)}
	out := verdict.Evaluate(agg, declared, t.Spec.Thresholds)
	phase, message := api.RunPassed, runnerSaid
	if !out.Passed {
		phase, message = api.RunFailed, out.Message
		if prior := strings.TrimSpace(runnerSaid); prior != "" {
			message = strings.TrimSpace(message + " [" + prior + "]")
		}
		ev.violations = ViolationsFor(out)
		if more := out.ViolationSummary(); more != "" {
			message = strings.TrimSpace(message + " [" + more + "]")
		}
	}
	for _, n := range out.NotEvaluated {
		ev.notEvaluated = append(ev.notEvaluated, api.NotEvaluated{Metric: n.Metric, Reason: n.Reason})
	}
	if why := out.NotEvaluatedMessage(); why != "" {
		message = strings.TrimSpace(message + " [" + why + "]")
	}
	ev.applied = AppliedFor(out)
	return phase, message, ev
}

func copyResult(r TestResult) TestResult {
	out := r
	out.Attempts = append([]Attempt(nil), r.Attempts...)
	out.Unmeasurable = append([]string(nil), r.Unmeasurable...)
	if r.Segments != nil {
		s := *r.Segments
		s.Aggregated = copyMap(r.Segments.Aggregated)
		out.Segments = &s
	}
	out.Metrics = copyMap(r.Metrics)
	return out
}

func copyMap(m map[string]string) map[string]string {
	if m == nil {
		return nil
	}
	out := make(map[string]string, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

// NewContainerName is a fresh container name, chosen before the container is
// started so a journal can record it first.
func NewContainerName() string {
	return "burnin-" + strings.ToLower(rand.Text())
}
