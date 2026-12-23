package controller

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"sort"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	burninv1alpha1 "github.com/baldwinSPC/glimmer-burnin/api/v1alpha1"
	"github.com/baldwinSPC/glimmer-burnin/internal/metrics"
	"github.com/baldwinSPC/glimmer-burnin/pkg/identity"
)

// progressMarker digests what counts as progress: every result's phase and
// attempt count, and every pod's phase. Anything that changes it is the run
// moving; a run whose digest holds still is waiting on something.
func progressMarker(run *burninv1alpha1.BurnInRun, pods []corev1.Pod) string {
	var parts []string
	for _, res := range run.Status.Results {
		node := ""
		if len(res.Nodes) > 0 {
			node = res.Nodes[0]
		}
		parts = append(parts, fmt.Sprintf("r:%s/%s:%s:%d:%d", res.Name, node, res.Phase, len(res.Attempts), res.SegmentsCompleted))
	}
	for i := range pods {
		started := pods[i].Status.StartTime != nil
		parts = append(parts, fmt.Sprintf("p:%s:%s:%t", pods[i].Name, pods[i].Status.Phase, started))
	}
	sort.Strings(parts)
	sum := sha256.Sum256([]byte(strings.Join(parts, "\n")))
	return hex.EncodeToString(sum[:8])
}

// stallWindow is how long a run may go without progress before it is reported.
// Explicit spec.stallSeconds wins and 0 disables. Unset, it is the longest
// single attempt's budget in the plan: inside that window a healthy pod has to
// have finished and so changed phase.
func stallWindow(run *burninv1alpha1.BurnInRun, p *plan) time.Duration {
	if run.Spec.StallSeconds != nil {
		if *run.Spec.StallSeconds <= 0 {
			return 0
		}
		return time.Duration(*run.Spec.StallSeconds) * time.Second
	}
	overhead := defaultDeadlineOverheadSeconds
	if o := run.Spec.DeadlineOverheadSeconds; o != nil && *o >= 0 {
		overhead = *o
	}
	var longest int64
	for _, t := range p.Tests {
		if b := int64(executionDurationSeconds(&t.Spec)) + int64(deadlineGraceSeconds(&t.Spec)) + int64(overhead); b > longest {
			longest = b
		}
	}
	return time.Duration(longest) * time.Second
}

// observeProgress keeps status.lastProgressTime, the Progressing condition and
// the Stalled signal current, and reports whether it changed status (so the
// caller writes it).
//
// A stall is a SIGNAL and never a verdict: it sets a condition, a Warning Event
// and a gauge, and the run carries on. Only the deadline ends a run, as Error.
func (r *BurnInRunReconciler) observeProgress(ctx context.Context, run *burninv1alpha1.BurnInRun, p *plan) bool {
	var podList corev1.PodList
	if err := r.List(ctx, &podList, client.InNamespace(run.Namespace), client.MatchingLabels{labelRun(): run.Name}); err != nil {
		// Unknown is not stalled. Leave everything as it was.
		return false
	}
	now := metav1.NewTime(r.now())
	changed := false

	marker := progressMarker(run, podList.Items)
	if marker != run.Status.ProgressMarker || run.Status.LastProgressTime == nil {
		run.Status.ProgressMarker = marker
		run.Status.LastProgressTime = &now
		changed = true
	}
	last := run.Status.LastProgressTime.Time

	window := stallWindow(run, p)
	stalled := window > 0 && !suspended(run) && now.Sub(last) > window
	was := meta.IsStatusConditionTrue(run.Status.Conditions, burninv1alpha1.ConditionRunStalled)

	if !stalled {
		if was {
			meta.RemoveStatusCondition(&run.Status.Conditions, burninv1alpha1.ConditionRunStalled)
			changed = true
		}
		metrics.SetRunStalled(run.Namespace, run.Name, false)
		if changed || meta.FindStatusCondition(run.Status.Conditions, burninv1alpha1.ConditionRunProgressing) == nil {
			meta.SetStatusCondition(&run.Status.Conditions, metav1.Condition{
				Type:               burninv1alpha1.ConditionRunProgressing,
				Status:             metav1.ConditionTrue,
				Reason:             burninv1alpha1.ReasonProgressing,
				ObservedGeneration: run.Generation,
				LastTransitionTime: now,
				Message:            "last progress at " + last.UTC().Format(time.RFC3339),
			})
			changed = true
		}
		return changed
	}

	msg := fmt.Sprintf("no attempt recorded and no result or pod phase change since %s (window %s). "+
		"The run is still running; it ends as Error at its deadline.",
		last.UTC().Format(time.RFC3339), window)
	meta.SetStatusCondition(&run.Status.Conditions, metav1.Condition{
		Type:               burninv1alpha1.ConditionRunProgressing,
		Status:             metav1.ConditionFalse,
		Reason:             burninv1alpha1.ReasonNoProgress,
		ObservedGeneration: run.Generation,
		LastTransitionTime: now,
		Message:            clampConditionMessage(msg),
	})
	meta.SetStatusCondition(&run.Status.Conditions, metav1.Condition{
		Type:               burninv1alpha1.ConditionRunStalled,
		Status:             metav1.ConditionTrue,
		Reason:             burninv1alpha1.ReasonNoProgress,
		ObservedGeneration: run.Generation,
		LastTransitionTime: now,
		Message:            clampConditionMessage(msg),
	})
	metrics.SetRunStalled(run.Namespace, run.Name, true)
	if !was {
		r.warnEvent(ctx, run, fmt.Sprintf("%s.stalled.%x", run.Name, now.Unix()), "Stalled", "Stall", msg)
		changed = true
	}
	return changed
}

// warnEvent creates a Warning Event on the run directly, best effort. See
// markStuck for why this does not use a recorder.
func (r *BurnInRunReconciler) warnEvent(ctx context.Context, run *burninv1alpha1.BurnInRun, name, reason, action, message string) {
	now := metav1.NewTime(r.now())
	ev := &corev1.Event{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: run.Namespace},
		InvolvedObject: corev1.ObjectReference{
			APIVersion: burninv1alpha1.GroupVersion.String(),
			Kind:       "BurnInRun",
			Name:       run.Name,
			Namespace:  run.Namespace,
			UID:        run.UID,
		},
		Type:                corev1.EventTypeWarning,
		Reason:              reason,
		Message:             clampConditionMessage(message),
		Source:              corev1.EventSource{Component: "burninrun-controller"},
		FirstTimestamp:      now,
		LastTimestamp:       now,
		Count:               1,
		ReportingController: identity.APIGroup + "/burninrun-controller",
		ReportingInstance:   "burninrun-controller",
		Action:              action,
	}
	if err := r.Create(ctx, ev); err != nil && !apierrors.IsAlreadyExists(err) {
		log.FromContext(ctx).Error(err, "could not record Event", "run", run.Name, "reason", reason)
	}
}
