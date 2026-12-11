package controller

import (
	"context"
	"fmt"
	"math"
	"strconv"
	"strings"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	burninv1alpha1 "github.com/baldwinSPC/glimmer-burnin/api/v1alpha1"
	"github.com/baldwinSPC/glimmer-burnin/pkg/runner"
)

// ─── Heartbeat watchdog ───────────────────────────────────────────────────────
//
// Before this, a hung runner was noticed only at its pod deadline. A wedged
// kernel or a blocked NVML call one hour into an unsegmented week-long soak
// idled the hardware for six days and twenty-three hours and then reported a
// deadline Error; a checkpoint kept being stamped the whole time, because the
// checkpoint asks only whether the log PARSES, and a log that stopped growing
// still parses into the last snapshot it printed.
//
// The watchdog asks the question the checkpoint cannot: is the counter the
// runner prints while it is making progress still moving? Two runners print
// one today — the CUDA soak engine's snapshotSeq on every progress snapshot,
// and heartbeatSeq from the Go runners' shared helper (hack/runnerlib) — and
// either one moving is life.
//
// Three rules keep it from ever condemning a healthy execution:
//
//   - It ARMS ONLY ONCE IT HAS SEEN A HEARTBEAT. A runner that does not print
//     one (every burst kind, the ROCm soak engine, a custom image) is never
//     judged by it.
//   - A read that succeeds and shows NO heartbeat is life, not a stall. The
//     log was read as a tail, and a runner printing enough to push its last
//     heartbeat out of the window is a runner that is running.
//   - Its state is IN MEMORY and that is deliberate. Persisting "last seen
//     at" would cost a status write every observation for the whole of every
//     soak; losing it on a manager restart costs only detection latency — the
//     new manager re-arms from its first read and needs one full timeout of
//     no progress before it fires. A lost state can delay the watchdog and
//     can never make it fire early.
//
// It is an ERROR, never a Fail. A heartbeat that stopped says the runner, its
// device or its node stopped answering. That is not a measurement, and a Fail
// is the one phase that is never retried; spending the retry (or interruption)
// budget on a hang is the honest outcome, and a genuine hardware fault will
// still be there for the next attempt to measure.

// defaultHeartbeatTimeout is the watchdog's bound when the test does not set
// one. Sixty CUDA progress snapshots, fifteen Go-runner heartbeats.
const defaultHeartbeatTimeout = 15 * time.Minute

// minHeartbeatTimeout is the floor the CRD validates against, enforced here as
// well because the reconciler must not assume admission has run.
const minHeartbeatTimeout = 60 * time.Second

// heartbeatReadsPerTimeout is how many times per bound the watchdog reads a
// running pod's log. Enough that a stall is noticed within a fifth of the
// bound of crossing it; few enough that a week-long soak costs a log read
// every three minutes at the default bound.
const heartbeatReadsPerTimeout = 5

// heartbeatForget is how long an entry may go unobserved before it is dropped.
// Entries are keyed by pod UID, so one that is not observed for a day belongs
// to a pod that is gone.
const heartbeatForget = 24 * time.Hour

// heartbeatKeys are the progress counters, by their CANONICAL names (the
// parser camel-cases heartbeat_seq and snapshot_seq to these).
var heartbeatKeys = []string{"heartbeatSeq", "snapshotSeq"}

// heartbeatTimeout resolves the watchdog bound for a test; 0 means off.
func heartbeatTimeout(spec *burninv1alpha1.BurnInTestSpec) time.Duration {
	if spec.HeartbeatTimeoutSeconds == nil {
		return defaultHeartbeatTimeout
	}
	v := *spec.HeartbeatTimeoutSeconds
	if v <= 0 {
		return 0
	}
	d := time.Duration(v) * time.Second
	if d < minHeartbeatTimeout {
		// Rounded UP, never down: a bound shorter than a runner's own heartbeat
		// interval fires on a healthy execution.
		return minHeartbeatTimeout
	}
	return d
}

// heartbeatOf is the progress reading in a parsed log, and whether it has one.
// Both counters go into one string, so either one moving reads as progress.
func heartbeatOf(metrics map[string]string) (string, bool) {
	var parts []string
	for _, k := range heartbeatKeys {
		if v, ok := metrics[k]; ok {
			parts = append(parts, k+"="+v)
		}
	}
	return strings.Join(parts, " "), len(parts) > 0
}

// heartbeatWatch is the watchdog's memory: per pod, the last heartbeat it saw
// and when that value first appeared. The zero value is ready to use.
type heartbeatWatch struct {
	mu   sync.Mutex
	pods map[string]*heartbeatState
}

type heartbeatState struct {
	value   string    // the last heartbeat reading
	changed time.Time // when value was first seen
	read    time.Time // the last time the log was read
	armed   bool      // a heartbeat has been seen at all
}

// heartbeatStalled reads a RUNNING pod's log when a read is due and reports
// whether its heartbeat has stood still for longer than the test's bound,
// with the message that records it.
//
// It is called only for a pod that has started and not terminated, and only
// ever reads: the caller records the Error and defers the kill until that
// record is durable, the same as for an overdue pod.
func (r *BurnInRunReconciler) heartbeatStalled(ctx context.Context, t plannedTest, pod *corev1.Pod) (bool, string) {
	timeout := heartbeatTimeout(&t.Spec)
	if timeout <= 0 || pod == nil {
		return false, ""
	}
	now := r.now()
	key := pod.Namespace + "/" + pod.Name + "/" + string(pod.UID)

	w := &r.heartbeats
	w.mu.Lock()
	if w.pods == nil {
		w.pods = map[string]*heartbeatState{}
	}
	st, seen := w.pods[key]
	if !seen {
		st = &heartbeatState{}
		w.pods[key] = st
	}
	due := !seen || now.Sub(st.read) >= timeout/heartbeatReadsPerTimeout
	if due {
		st.read = now
	}
	w.mu.Unlock()
	if !due {
		return false, ""
	}

	stdout, readErr := r.fetchLogs(ctx, pod)
	var value string
	var found bool
	if readErr == nil {
		value, found = heartbeatOf(runner.Parse(string(t.Spec.Kind), stdout, 0).Metrics)
	}

	w.mu.Lock()
	defer w.mu.Unlock()
	w.forgetStale(now)
	switch {
	case readErr == nil && found && (!st.armed || value != st.value):
		// Armed, or advanced: either way the clock restarts here.
		st.armed, st.value, st.changed = true, value, now
		return false, ""
	case readErr == nil && !found:
		// Not armed: this runner has not heartbeated (yet), and may never.
		// Armed: the heartbeat scrolled out of the tail, which is output,
		// which is life.
		if st.armed {
			st.changed = now
		}
		return false, ""
	case !st.armed:
		// An unreadable log before any heartbeat proves nothing either way.
		return false, ""
	}
	// Armed, and this read either repeated the last heartbeat or could not be
	// made — a node that stopped answering is exactly the case where the log
	// cannot be read, and must not be able to hide a hang forever.
	stood := now.Sub(st.changed)
	if stood <= timeout {
		return false, ""
	}
	delete(w.pods, key)
	how := "has not advanced"
	if readErr != nil {
		how = fmt.Sprintf("could not be read (%v) and has not been seen to advance", readErr)
	}
	return true, fmt.Sprintf("%s: the runner's heartbeat (%s) %s for %s, past this test's %s bound — "+
		"the runner, its device or its node stopped answering; the pod was stopped; no verdict",
		heartbeatLostCause, st.value, how, stood.Round(time.Second), timeout)
}

// forgetStale drops entries for pods not observed in a day. Called with mu held.
func (w *heartbeatWatch) forgetStale(now time.Time) {
	for k, st := range w.pods {
		if now.Sub(st.read) > heartbeatForget {
			delete(w.pods, k)
		}
	}
}

// ─── Interruptions and continuity ─────────────────────────────────────────────
//
// An INTERRUPTION is an Error the cluster caused rather than the measurement:
// the pod was deleted or evicted out from under the runner, or stopped
// heartbeating. The cause is the leading token of the attempt's message, which
// is how the operator already types its own Errors (PodVanished and
// PodInterrupted are the pod-lifecycle ones, HeartbeatLost is the watchdog's).

// heartbeatLostCause leads the watchdog's Error message.
const heartbeatLostCause = "HeartbeatLost"

// interruptionCauses are the message tokens that mark an interruption.
var interruptionCauses = []string{heartbeatLostCause, "PodVanished", "PodInterrupted"}

// interruptionCause is the cause token an Error message leads with, or "" for
// an Error that is not an interruption.
func interruptionCause(message string) string {
	for _, c := range interruptionCauses {
		if strings.HasPrefix(message, c+":") {
			return c
		}
	}
	return ""
}

// maxInterruptions is the test's interruption budget; 0 means none.
func maxInterruptions(spec *burninv1alpha1.BurnInTestSpec) int32 {
	if spec.Soak == nil || spec.Soak.MaxInterruptions == nil || *spec.Soak.MaxInterruptions < 0 {
		return 0
	}
	return *spec.Soak.MaxInterruptions
}

// chargeInterruption records an errored SEGMENT whose message names an
// interruption, and reports whether the test's interruption budget covers it.
//
// It only counts; the decision to resume is completeAttempt's, which is the
// one place a phase is decided. A covered interruption consumes neither a
// segment nor a retry, so the soak resumes at the same index exactly as an
// error-retry would — the difference is which budget paid.
func chargeInterruption(t plannedTest, res *burninv1alpha1.TestResult, message string) bool {
	if res.SegmentsRequired <= 0 || interruptionCause(message) == "" {
		return false
	}
	c := continuityOf(res)
	covered := c.Interruptions < maxInterruptions(&t.Spec)
	c.Interruptions++
	c.LastInterruption = message
	return covered
}

// recordContinuity folds one finished attempt into its soak's load record:
// how long it held the hardware, and how long the hardware had sat idle
// before it started. Called once per attempt, from completeAttempt, while the
// attempt is still the last in the list.
//
// An attempt that never started (unschedulable, never pulled) contributes no
// load and closes no gap, so the gap it sat through is measured by the next
// attempt that does start.
func recordContinuity(res *burninv1alpha1.TestResult, a *burninv1alpha1.TestAttempt, now metav1.Time) {
	if res.SegmentsRequired <= 0 || a.StartedAt == nil {
		return
	}
	c := continuityOf(res)
	if c.LastLoadEndedAt != nil {
		if gap := secondsBetween(c.LastLoadEndedAt.Time, a.StartedAt.Time); gap > c.MaxLoadGapSeconds {
			c.MaxLoadGapSeconds = gap
		}
	}
	ended := now
	if a.FinishedAt != nil {
		ended = *a.FinishedAt
	}
	c.LoadSeconds += secondsBetween(a.StartedAt.Time, ended.Time)
	c.LastLoadEndedAt = &ended
	if res.StartedAt != nil {
		if wall := ended.Sub(res.StartedAt.Time).Seconds(); wall > 0 {
			pct := math.Min(100, 100*float64(c.LoadSeconds)/wall)
			c.LoadDutyPct = strconv.FormatFloat(pct, 'f', 1, 64)
		}
	}
}

// continuityOf is the result's continuity block, created on first use.
func continuityOf(res *burninv1alpha1.TestResult) *burninv1alpha1.SoakContinuity {
	if res.Continuity == nil {
		res.Continuity = &burninv1alpha1.SoakContinuity{}
	}
	return res.Continuity
}

// secondsBetween is whole seconds from a to b, never negative.
func secondsBetween(a, b time.Time) int64 {
	if d := int64(b.Sub(a) / time.Second); d > 0 {
		return d
	}
	return 0
}
