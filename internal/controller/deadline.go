package controller

import (
	"context"
	"fmt"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/log"

	burninv1alpha1 "github.com/baldwinSPC/glimmer-burnin/api/v1alpha1"
)

// defaultDeadlineOverheadSeconds is the per-attempt allowance the default
// deadline adds for scheduling, image pull and the cordon round trip. It is the
// value the CRD marker on spec.deadlineOverheadSeconds declares, re-applied here
// for the reason the other resolved knobs are: an object that predates the field
// must still run under the policy its documentation promises.
const defaultDeadlineOverheadSeconds int32 = 600

// defaultRunDeadline derives the whole-run bound from the pinned plan.
//
// For every execution unit of every test: repeats x (1 + retries) attempts, each
// costing the test's full duration, the pod's own grace and the overhead
// allowance. It sums over tests and units as if they ran one after another,
// which is the slowest schedule MaxConcurrentNodes can produce and a value that
// stays valid if an operator lowers the cap mid-run for a power event. The point
// is to bound a WEDGED run, not to time a healthy one, and a bound that fires on
// a slow-but-working run would turn the hardware's schedule into a verdict.
func defaultRunDeadline(run *burninv1alpha1.BurnInRun, p *plan) time.Duration {
	overhead := defaultDeadlineOverheadSeconds
	if o := run.Spec.DeadlineOverheadSeconds; o != nil && *o >= 0 {
		overhead = *o
	}
	attempts := int64(1) + int64(retryOnErrorLimit(run))
	var total int64
	for _, t := range p.Tests {
		duration := t.Spec.DurationSeconds
		if duration <= 0 {
			duration = defaultDurationSeconds
		}
		// A segmented soak is several pods whose windows sum to the duration,
		// and each pod pays the grace and the overhead of its own.
		pods := int64(1)
		if n := segmentsRequired(&t.Spec); n > 0 {
			pods = int64(n)
		}
		perAttempt := int64(duration) + pods*(int64(deadlineGraceSeconds)+int64(overhead))
		total += int64(len(executionUnits(p, t))) * int64(repeatsRequired(&t.Spec)) * attempts * perAttempt
	}
	return time.Duration(total) * time.Second
}

// pinEffectiveDeadline records, once at start, the deadline this run is held to.
//
// Pinned rather than recomputed because the bound must not move under a run in
// flight: it would otherwise shift with a retry-limit edit and could not be
// shown to a person reading the object after the fact. An explicit
// spec.deadlineSeconds is copied through so status always states the bound in
// force; an explicit 0 is the opt-out and leaves it unset.
func pinEffectiveDeadline(run *burninv1alpha1.BurnInRun, p *plan) {
	if run.Status.EffectiveDeadlineSeconds != nil {
		return
	}
	var secs int64
	if run.Spec.DeadlineSeconds != nil {
		secs = int64(*run.Spec.DeadlineSeconds)
	} else {
		secs = int64(defaultRunDeadline(run, p) / time.Second)
	}
	if secs <= 0 {
		return
	}
	if secs > 1<<31-1 {
		secs = 1<<31 - 1
	}
	v := int32(secs)
	run.Status.EffectiveDeadlineSeconds = &v
}

// markStuck records, on the run and as an Event, that it is being ended for
// outliving its deadline. The condition is set on the object that the terminal
// status write then persists; the Event is best effort and never blocks the
// terminal write, because the verdict matters more than the notice.
//
// The Event is created directly rather than through a recorder: it needs no
// manager wiring, and it carries a fixed name so a repeated pass cannot emit it
// twice.
func (r *BurnInRunReconciler) markStuck(ctx context.Context, run *burninv1alpha1.BurnInRun, message string) {
	meta.SetStatusCondition(&run.Status.Conditions, metav1.Condition{
		Type:               burninv1alpha1.ConditionRunStuck,
		Status:             metav1.ConditionTrue,
		Reason:             burninv1alpha1.ReasonDeadlineExceeded,
		ObservedGeneration: run.Generation,
		LastTransitionTime: metav1.NewTime(r.now()),
		Message:            clampConditionMessage(message),
	})
	now := metav1.NewTime(r.now())
	ev := &corev1.Event{
		ObjectMeta: metav1.ObjectMeta{
			Name:      fmt.Sprintf("%s.stuck", run.Name),
			Namespace: run.Namespace,
		},
		InvolvedObject: corev1.ObjectReference{
			APIVersion: burninv1alpha1.GroupVersion.String(),
			Kind:       "BurnInRun",
			Name:       run.Name,
			Namespace:  run.Namespace,
			UID:        run.UID,
		},
		Type:                corev1.EventTypeWarning,
		Reason:              burninv1alpha1.ReasonDeadlineExceeded,
		Message:             clampConditionMessage(message),
		Source:              corev1.EventSource{Component: "burninrun-controller"},
		FirstTimestamp:      now,
		LastTimestamp:       now,
		Count:               1,
		ReportingController: "burnin.glimmer.ai/burninrun-controller",
		ReportingInstance:   "burninrun-controller",
		Action:              "Expire",
	}
	if err := r.Create(ctx, ev); err != nil && !apierrors.IsAlreadyExists(err) {
		log.FromContext(ctx).Error(err, "could not record the Stuck event", "run", run.Name)
	}
}
