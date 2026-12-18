package controller

import (
	"context"

	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/selection"
	"sigs.k8s.io/controller-runtime/pkg/client"

	burninv1alpha1 "github.com/baldwinSPC/glimmer-burnin/api/v1alpha1"
	"github.com/baldwinSPC/glimmer-burnin/pkg/identity"
)

// OwnedObjectLabel is carried by every Pod, Service and artifact ConfigMap this
// operator creates, naming the run it belongs to. The manager scopes its Pod
// and Service caches to it (--cache-owned-only), so a cluster's other
// workloads are never held in this operator's memory.
//
// It follows the configured label domain, so it is read after flags are parsed.
func OwnedObjectLabel() string { return labelRun() }

// OwnedObjectSelector is the selector the manager scopes its Pod and Service
// caches to under --cache-owned-only: OwnedObjectLabel exists. It is here, not
// in cmd, so a test can build the cache the manager builds.
func OwnedObjectSelector() labels.Selector {
	req, err := labels.NewRequirement(OwnedObjectLabel(), selection.Exists, nil)
	if err != nil {
		panic(err) // a constant label key; unreachable
	}
	return labels.NewSelector().Add(*req)
}

// Field indexes over the manager's cache.
//
// The one that exists today is for admission (admission.go). Without it,
// admitting a run means listing every BurnInRun in the cluster and decoding
// every one of their pinned plans, which at fleet scale is the most expensive
// read this controller makes — and it is made uncached, on purpose. The index
// answers the same question from the cache in time proportional to the runs
// that actually touch the wanted nodes, and admission then re-reads exactly
// those runs from the apiserver before deciding anything. See findConflict.

// indexRunHeldNode keys a BurnInRun by every node it may be holding.
//
// A run with a pinned plan is keyed by its plan's targets; the plan cannot
// change once pinned, so the key cannot go stale in the direction that
// matters. A run that has not pinned yet is keyed by unpinnedRunKey, because
// its targets are a selector only a live node read can resolve, and admission
// re-resolves it exactly as the uncached path does.
//
// A run that can no longer hold anything (runHolds false: terminal with its
// cordon finalizer gone) has no keys at all. That transition only goes one
// way — a run never leaves a terminal phase and the finalizer is never
// re-added — so a cache that is behind can only list a run that has since let
// go, never omit one that still holds. Admission re-reads every candidate
// uncached, which drops the first kind.
//
// It is a cache index name, never written to an object, so it stays under the
// fixed API group rather than the configurable label domain.
const indexRunHeldNode = identity.APIGroup + "/held-node"

// unpinnedRunKey is the index key for runs that have not pinned their plan.
// It is not a valid node name (node names are DNS subdomains), so it cannot
// collide with one.
const unpinnedRunKey = "*unpinned"

// runHeldNodeKeys is the index function for indexRunHeldNode.
func runHeldNodeKeys(obj client.Object) []string {
	run, ok := obj.(*burninv1alpha1.BurnInRun)
	if !ok || !runHolds(run) {
		return nil
	}
	p, pinned, err := loadPlan(run)
	switch {
	case !pinned:
		return []string{unpinnedRunKey}
	case err != nil || p == nil:
		// A plan that does not decode finalizes its run as Error on its next
		// reconcile. Until then it is listed as unpinned, so admission reads it
		// itself rather than the index guessing.
		return []string{unpinnedRunKey}
	}
	seen := make(map[string]bool, len(p.Targets))
	out := make([]string, 0, len(p.Targets))
	for _, n := range p.Targets {
		if n != "" && !seen[n] {
			seen[n] = true
			out = append(out, n)
		}
	}
	return out
}

// SetupIndexes registers this package's field indexes with a manager's cache.
// It must run before the cache starts, which in a manager means before
// mgr.Start; main calls it only when an index-backed path is enabled.
func SetupIndexes(ctx context.Context, indexer client.FieldIndexer) error {
	return indexer.IndexField(ctx, &burninv1alpha1.BurnInRun{}, indexRunHeldNode, runHeldNodeKeys)
}
