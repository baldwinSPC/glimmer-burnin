package controller

import (
	"context"
	"fmt"
	"strings"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"

	burninv1alpha1 "github.com/baldwinSPC/glimmer-burnin/api/v1alpha1"
)

// Operator observability for the run controller: Kubernetes Events.
//
// Everything an operator needs to follow a run with `kubectl describe` is here,
// in one file, so the reconciler's own logic stays free of it. The call sites in
// the reconciler are one-liners that cannot change what a run decides.
//
// Events are EVIDENCE OF PROGRESS, not state. They expire after an hour, they are
// rate-limited and aggregated by the recorder, and they can be dropped under
// load. Nothing may read one back, and nothing here changes a verdict, a cordon
// or a retry. The record is status; an Event is the operator saying so out loud.
// (That is also why the threshold linter's note is a condition: a verdict's
// qualifier must outlive the hour an Event lives for.)

// Event reasons. They are part of the operator's interface: dashboards, alerts
// and `kubectl get events --field-selector reason=...` match on them.
const (
	EventRunStarted = "RunStarted"
	// EventNodeCordoned is also the wave-start signal: nodes are held one wave at
	// a time, immediately before load lands on them, so a cordon IS a wave starting.
	EventNodeCordoned   = "NodeCordoned"
	EventNodeReleased   = "NodeReleased"
	EventTestPassed     = "TestPassed"
	EventTestFailed     = "TestFailed"
	EventTestError      = "TestError"
	EventTestSkipped    = "TestSkipped"
	EventRunPassed      = "RunPassed"
	EventRunFailed      = "RunFailed"
	EventRunError       = "RunError"
	EventRunCancelled   = "RunCancelled"
	eventMessageMaxRune = 512
)

// EventNodeKeptCordoned accompanies a NodeReleased whose node was left cordoned
// because somebody marked it out of service while the run held it
// (foreigncordon.go). Its message names the markers.
const EventNodeKeptCordoned = "NodeKeptCordoned"

// event records one Event against a run. A nil Events recorder (a unit test that
// does not care) is a no-op, never a panic, so observability can never be the
// reason a reconcile fails.
func (r *BurnInRunReconciler) event(run *burninv1alpha1.BurnInRun, eventType, reason, format string, args ...any) {
	if r.Events == nil {
		return
	}
	msg := fmt.Sprintf(format, args...)
	if rs := []rune(msg); len(rs) > eventMessageMaxRune {
		msg = string(rs[:eventMessageMaxRune]) + "…"
	}
	r.Events.Event(run, eventType, reason, msg)
}

// reconcileObserved wraps one reconcile so every phase transition produces
// exactly one consistent Event, wherever in the controller the transition was
// made. Instrumenting each of the ways a run can end (finalize, finalizeError,
// cancel, expire, fail-fast, ...) would be a call at every one of them, and the
// next path added would silently miss it; comparing the phase before and after
// the pass cannot miss one.
//
// The Event is emitted when the in-memory phase moved, whether or not the pass
// then returned an error. A status write that fails AFTER the phase was recorded
// (the later steps of a terminal pass can) would otherwise lose the terminal
// Event for good, since the retry sees a terminal run and does nothing. The
// price is that a write that never landed is announced and then announced again
// by the retry; the recorder aggregates identical Events into a count.
func (r *BurnInRunReconciler) reconcileObserved(
	ctx context.Context, run *burninv1alpha1.BurnInRun,
	pass func(context.Context, *burninv1alpha1.BurnInRun) (ctrl.Result, error),
) (ctrl.Result, error) {
	before := run.Status.Phase
	res, err := pass(ctx, run)
	if after := run.Status.Phase; after != before {
		r.phaseEvent(run, after)
	}
	return res, err
}

func (r *BurnInRunReconciler) phaseEvent(run *burninv1alpha1.BurnInRun, phase burninv1alpha1.RunPhase) {
	st := run.Status
	switch phase {
	case burninv1alpha1.RunRunning:
		r.event(run, corev1.EventTypeNormal, EventRunStarted, "run started")
	case burninv1alpha1.RunPassed:
		r.event(run, corev1.EventTypeNormal, EventRunPassed, "run passed: %s", tally(st))
	case burninv1alpha1.RunFailed:
		r.event(run, corev1.EventTypeWarning, EventRunFailed, "run failed: %s", tally(st))
	case burninv1alpha1.RunError:
		r.event(run, corev1.EventTypeWarning, EventRunError, "run errored, no hardware verdict: %s", tally(st))
	case burninv1alpha1.RunCancelled:
		r.event(run, corev1.EventTypeNormal, EventRunCancelled, "run cancelled: %s", tally(st))
	}
}

func tally(st burninv1alpha1.BurnInRunStatus) string {
	return fmt.Sprintf("%d passed, %d failed, %d errored, %d skipped",
		st.Passed, st.Failed, st.Errored, st.Skipped)
}

// verdictEvent announces one execution reaching its verdict. It is called from
// the single place a result settles, so a retried attempt (which does not
// settle) is silent and a settled execution is announced once.
func (r *BurnInRunReconciler) verdictEvent(
	run *burninv1alpha1.BurnInRun, res *burninv1alpha1.TestResult, nodes []string,
) {
	reason, eventType := EventTestError, corev1.EventTypeWarning
	switch res.Phase {
	case burninv1alpha1.RunPassed:
		reason, eventType = EventTestPassed, corev1.EventTypeNormal
	case burninv1alpha1.RunFailed:
		reason = EventTestFailed
	case burninv1alpha1.RunSkipped:
		reason, eventType = EventTestSkipped, corev1.EventTypeNormal
	}
	r.event(run, eventType, reason, "%s on %s: %s", res.Name, strings.Join(nodes, ", "), res.Message)
}

// admissionEvent mirrors the admission decision as an Event. The reason is the
// condition's own, so `kubectl describe` and `status.conditions` use one
// vocabulary. A forced admission is a Warning: it is the one decision whose
// results are not comparable to a run measured alone.
func (r *BurnInRunReconciler) admissionEvent(
	run *burninv1alpha1.BurnInRun, status metav1.ConditionStatus, reason, message string,
) {
	eventType := corev1.EventTypeNormal
	if status != metav1.ConditionTrue || reason == burninv1alpha1.ReasonRunForced {
		eventType = corev1.EventTypeWarning
	}
	r.event(run, eventType, reason, "%s", message)
}
