package controller

import (
	"context"
	"encoding/json"
	"slices"
	"strings"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	burninv1alpha1 "github.com/baldwinSPC/glimmer-burnin/api/v1alpha1"
)

// The failure policy: spec.onFailure. Issue #634.
//
// A release restores the schedulability the run found, whatever the verdict, so
// a node that FAILED went straight back to the scheduler unless a sink consumer
// acted first. spec.onFailure keeps it out instead, and the shape of that hold
// is chosen against the two failures cordon.go is written against:
//
//   - It must never be mistaken for a live run's cordon. The hold REPLACES the
//     cordon stamp rather than sitting beside it, so the orphaned-cordon reaper
//     — which keys on the stamp — never sees a hold whose run has since been
//     deleted and "repairs" it, and no later run's release can treat it as its
//     own.
//   - It must be undone exactly. The record (AnnotationFailureHoldKey()) carries the
//     schedulability the run found and the taint and label the hold added, so a
//     release puts back what the run found and removes only what the hold
//     wrote.
//
// It applies to a FAILED run's failed nodes only. An Error is the machinery's
// fault and says nothing about the hardware, so it is never a reason to keep a
// node out of service; a node that passed in a run that failed elsewhere goes
// back like any other.

// failureHoldApplies reports whether this run's policy holds failed nodes.
func failureHoldApplies(run *burninv1alpha1.BurnInRun) bool {
	return run.Spec.OnFailure.EffectiveAction() != burninv1alpha1.FailureRelease
}

// failedNodes are the nodes named by a result that settled Failed.
func failedNodes(run *burninv1alpha1.BurnInRun) map[string]bool {
	out := map[string]bool{}
	for i := range run.Status.Results {
		res := &run.Status.Results[i]
		if res.IsSynthetic() || res.Phase != burninv1alpha1.RunFailed {
			continue
		}
		for _, n := range res.Nodes {
			if n != "" {
				out[n] = true
			}
		}
	}
	return out
}

// holdOnRelease reports whether, at this moment, releasing `node` must hold it
// rather than give it back: the run is terminal Failed, its policy holds, and
// the node failed.
func holdOnRelease(run *burninv1alpha1.BurnInRun, failed map[string]bool, node string) bool {
	return run.Status.Phase == burninv1alpha1.RunFailed && failureHoldApplies(run) && failed[node]
}

// keepThroughWave reports whether a wave release must NOT give a node back
// mid-run: under a holding policy, a node whose result has already failed stays
// cordoned until the run's verdict decides whether to hold it. Releasing it in
// between would put a node that has just failed acceptance back in the
// scheduler for however long the rest of the sweep takes.
func keepThroughWave(run *burninv1alpha1.BurnInRun, failed map[string]bool, node string) bool {
	return failureHoldApplies(run) && failed[node]
}

// applyFailureHold rewrites a node in memory from "held by this run" to "held
// for a human", and the caller writes it in ONE update together with the
// removal of the cordon stamp — for releaseCordons' reason: a node that is
// cordoned and carries neither a stamp nor a hold is the state nothing can
// recover.
//
// prior is the schedulability the run found, which a later release restores.
func applyFailureHold(node *corev1.Node, run *burninv1alpha1.BurnInRun, prior bool) {
	pol := run.Spec.OnFailure
	rec := burninv1alpha1.FailureHoldRecord{
		Run:                cordonOwnerID(run),
		Action:             pol.EffectiveAction(),
		PriorUnschedulable: prior,
	}
	switch rec.Action {
	case burninv1alpha1.FailureTaint:
		node.Spec.Unschedulable = prior
		key, effect := burninv1alpha1.FailureTaintKey(), corev1.TaintEffectNoSchedule
		if pol.Taint != nil {
			if pol.Taint.Key != "" {
				key = pol.Taint.Key
			}
			if pol.Taint.Effect != "" {
				effect = pol.Taint.Effect
			}
		}
		present := false
		for _, t := range node.Spec.Taints {
			if t.Key == key && t.Effect == effect {
				present = true
			}
		}
		if !present {
			node.Spec.Taints = append(node.Spec.Taints, corev1.Taint{Key: key, Value: "Failed", Effect: effect})
			// Recorded only when the hold ADDED it: a taint somebody else put
			// there first is theirs, and the release must leave it.
			rec.TaintKey, rec.TaintEffect = key, effect
		}
	default:
		node.Spec.Unschedulable = true
	}
	if pol != nil && pol.Label != "" {
		if _, exists := node.Labels[pol.Label]; !exists {
			if node.Labels == nil {
				node.Labels = map[string]string{}
			}
			node.Labels[pol.Label] = string(burninv1alpha1.RunFailed)
			rec.Label = pol.Label
		}
	}
	raw, _ := json.Marshal(rec)
	if node.Annotations == nil {
		node.Annotations = map[string]string{}
	}
	node.Annotations[burninv1alpha1.AnnotationFailureHoldKey()] = string(raw)
}

// parseFailureHold reads AnnotationFailureHoldKey().
func parseFailureHold(raw string) (burninv1alpha1.FailureHoldRecord, bool) {
	var rec burninv1alpha1.FailureHoldRecord
	if err := json.Unmarshal([]byte(raw), &rec); err != nil || rec.Run == "" {
		return burninv1alpha1.FailureHoldRecord{}, false
	}
	return rec, true
}

// releaseFailureHold clears a failure hold a human asked to clear, by setting
// AnnotationReleaseHold on the node. It mutates the node in memory and reports
// whether anything changed; the caller writes it.
//
// It restores the schedulability the run found ONLY if no burn-in currently
// holds the node: a live run's cordon is that run's to give back. A hold this
// operator cannot parse is left exactly as it is, release request included, for
// parseCordonOwner's reason — "I cannot read this" is not permission to undo it.
func releaseFailureHold(ctx context.Context, node *corev1.Node) bool {
	if node.Annotations[burninv1alpha1.AnnotationReleaseHoldKey()] == "" {
		return false
	}
	logger := log.FromContext(ctx)
	raw, held := node.Annotations[burninv1alpha1.AnnotationFailureHoldKey()]
	if !held {
		// Nothing to release; consume the request so it cannot fire on a hold
		// placed later.
		delete(node.Annotations, burninv1alpha1.AnnotationReleaseHoldKey())
		return true
	}
	rec, ok := parseFailureHold(raw)
	if !ok {
		logger.Info("node carries a failure hold this operator cannot parse; leaving it alone",
			"node", node.Name, "hold", raw)
		return false
	}
	if node.Annotations[burninv1alpha1.AnnotationCordonOwnerKey()] == "" {
		node.Spec.Unschedulable = rec.PriorUnschedulable
	}
	if rec.TaintKey != "" {
		kept := node.Spec.Taints[:0]
		for _, t := range node.Spec.Taints {
			if t.Key == rec.TaintKey && t.Effect == rec.TaintEffect {
				continue
			}
			kept = append(kept, t)
		}
		node.Spec.Taints = kept
	}
	if rec.Label != "" && node.Labels[rec.Label] == string(burninv1alpha1.RunFailed) {
		delete(node.Labels, rec.Label)
	}
	delete(node.Annotations, burninv1alpha1.AnnotationFailureHoldKey())
	delete(node.Annotations, burninv1alpha1.AnnotationReleaseHoldKey())
	// The release is recorded, not just performed. The run that held the node
	// is still Failed and its cleanup is level-based, so without a record a
	// later pass of it (a retry after a conflict, or one working from a cached
	// copy of the run that still shows its finalizer) finds a failed node with
	// no hold and holds it again, and the human's release is lost.
	recordHoldReleased(node.Annotations, rec.Run)
	logger.Info("released a failure hold", "node", node.Name, "heldBy", rec.Run,
		"restoredUnschedulable", node.Spec.Unschedulable)
	return true
}

// maxHoldReleased bounds the release record. A node is released by a human, a
// handful of times in its life; the cap only stops a pathological history from
// growing an annotation without limit. When it is hit the OLDEST entry goes.
const maxHoldReleased = 16

// heldReleasedRuns reads AnnotationHoldReleasedKey(): run ids, oldest first,
// separated by commas (namespaces, names and UIDs cannot contain one). A value
// written by an earlier version, a single run id, is a list of one.
func heldReleasedRuns(annotations map[string]string) []string {
	raw := annotations[burninv1alpha1.AnnotationHoldReleasedKey()]
	if raw == "" {
		return nil
	}
	var runs []string
	for _, id := range strings.Split(raw, ",") {
		if id != "" {
			runs = append(runs, id)
		}
	}
	return runs
}

// setHoldReleased writes the record, or removes the annotation when it is empty.
func setHoldReleased(annotations map[string]string, runs []string) {
	if len(runs) == 0 {
		delete(annotations, burninv1alpha1.AnnotationHoldReleasedKey())
		return
	}
	annotations[burninv1alpha1.AnnotationHoldReleasedKey()] = strings.Join(runs, ",")
}

// recordHoldReleased adds `run` as the newest entry (moving it if already
// present) and drops the oldest entries beyond maxHoldReleased.
func recordHoldReleased(annotations map[string]string, run string) {
	runs := slices.DeleteFunc(heldReleasedRuns(annotations), func(id string) bool { return id == run })
	runs = append(runs, run)
	if len(runs) > maxHoldReleased {
		runs = runs[len(runs)-maxHoldReleased:]
	}
	setHoldReleased(annotations, runs)
}

// holdReleasedFor reports whether a human has already released the failure hold
// the run `owner` placed on a node. That run never holds the node again: the
// release was a human's decision about that run's verdict. The record names
// every such run still relevant, so a later release of another run's hold does
// not make the node forget this one.
func holdReleasedFor(annotations map[string]string, owner string) bool {
	return slices.Contains(heldReleasedRuns(annotations), owner)
}

// pruneHoldReleased drops the entries whose run no longer exists: nothing can
// pass through a run that is gone, so its entry protects nothing. It reports
// whether the record changed.
//
// It keys on the run's EXISTENCE, not on its finalizer. A run whose finalizer
// has just been removed can still be reconciled from a cache that has not seen
// the removal; that is the very pass the record exists to stop. A run that was
// deleted and recreated under the same name has a different UID and is gone
// for this purpose. An id this operator cannot parse is kept.
func pruneHoldReleased(ctx context.Context, reader client.Reader, annotations map[string]string) (bool, error) {
	runs := heldReleasedRuns(annotations)
	kept := make([]string, 0, len(runs))
	for _, id := range runs {
		owner, ok := parseCordonOwner(id)
		if !ok {
			kept = append(kept, id)
			continue
		}
		var run burninv1alpha1.BurnInRun
		err := reader.Get(ctx, types.NamespacedName{Namespace: owner.namespace, Name: owner.name}, &run)
		switch {
		case apierrors.IsNotFound(err), err == nil && string(run.UID) != owner.uid:
			continue
		case err != nil:
			return false, err
		}
		kept = append(kept, id)
	}
	if len(kept) == len(runs) {
		return false, nil
	}
	setHoldReleased(annotations, kept)
	return true, nil
}

// releaseHold is the NodeFingerprint reconciler's hook: the node side of the
// operator watches Nodes, so it is where a release request is noticed even in
// a cluster with no BurnInRun left to reconcile.
func (r *NodeFingerprintReconciler) releaseHold(ctx context.Context, node *corev1.Node) error {
	changed := releaseFailureHold(ctx, node)
	pruned, err := pruneHoldReleased(ctx, r.uncached(), node.Annotations)
	if err != nil {
		return err
	}
	if !changed && !pruned {
		return nil
	}
	return client.IgnoreNotFound(r.Update(ctx, node))
}
