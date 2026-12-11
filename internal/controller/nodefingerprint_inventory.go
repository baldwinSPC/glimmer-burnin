package controller

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	burninv1alpha1 "github.com/baldwinSPC/glimmer-burnin/api/v1alpha1"
	"github.com/baldwinSPC/glimmer-burnin/pkg/runner"
)

// Firmware inventory in the fingerprint (#654, #709).
//
// A NodeFingerprint is derived from Node labels and allocatable resources,
// which say nothing about firmware: a reflashed BIOS, a GPU on a different
// VBIOS, a swapped card with the same model are all invisible there. The node
// reports those about itself through fingerprint-probe, and its result is
// already persisted on the BurnInRun that ran it. This file ingests the latest
// finished such result for each node into Status.Inventory and compares it
// component by component with the previous one.
//
// WHY NOT IN THE DIGEST (digest scheme v2, #807, is unchanged). The inventory
// arrives later than the label facts and from a different source, and only
// when a run executes the probe. Folding it into Digest would make the FIRST
// ingestion on every node a digest change — a fleet-wide drift alarm with no
// hardware change, unless the scheme moved to v3, and even then a node whose
// probe one day cannot read a component (n/a) would "drift". Compared per
// component, a known value that changes to another known value is drift, and
// nothing else is. The existing signal carries it: Drifted=True (sticky, as for
// a digest change) with reason InventoryChanged, and the HardwareDrift Event.

// inventoryMetrics are the result metrics kept in Status.Inventory. Every one
// is a label or a 0/1 setting about firmware, BIOS or device identity; serials
// and UUIDs arrive only as digests (the runner never emits them raw).
var inventoryMetrics = []string{
	"biosVersion", "biosVendor", "biosDate",
	"systemVendor", "systemProductName", "boardVendor", "boardName",
	"systemSerialDigest", "boardSerialDigest",
	"bmcFirmwareVersion",
	"gpuVbiosVersions", "gpuInforomVersions", "gpuUuidDigests", "gpuSerialDigests", "gpuBoardPartNumbers",
	"driverVersion", "cudaVersion",
	"nicFirmwareVersions", "nvmeFirmwareRevisions",
	"uefiBoot", "secureBootEnabled", "secureBootSetupMode", "iommuEnabled",
}

// ingestInventory sets desired.Inventory from the latest fingerprint-probe
// result for the node, keeping the stored one when there is none newer, and
// returns the component-level change since the stored inventory ("" for
// none). It is the only call the reconciler makes into this file, after
// applyDriftCondition.
func (r *NodeFingerprintReconciler) ingestInventory(
	ctx context.Context,
	nodeName string,
	before *burninv1alpha1.NodeFingerprintStatus,
	desired *burninv1alpha1.NodeFingerprintStatus,
	generation int64,
) (string, error) {
	desired.Inventory, desired.InventorySource = before.Inventory, before.InventorySource

	inv, src, err := r.latestInventory(ctx, nodeName)
	if err != nil || inv == nil {
		return "", err
	}
	if before.InventorySource != nil && sameSource(before.InventorySource, src) {
		return "", nil
	}
	if before.InventorySource != nil && before.InventorySource.FinishedAt != nil && src.FinishedAt != nil &&
		src.FinishedAt.Before(before.InventorySource.FinishedAt) {
		return "", nil // never go backwards to an older result
	}
	desired.Inventory, desired.InventorySource = inv, src

	change := inventoryChange(before.Inventory, inv)
	if change != "" {
		meta.SetStatusCondition(&desired.Conditions, metav1.Condition{
			Type:               burninv1alpha1.ConditionNodeFingerprintDrifted,
			Status:             metav1.ConditionTrue,
			ObservedGeneration: generation,
			Reason:             burninv1alpha1.ReasonFingerprintInventoryChanged,
			Message: clampConditionMessage(fmt.Sprintf("firmware inventory changed since %s: %s",
				src.Run, change)),
		})
	}
	if !maps.Equal(before.Inventory, inv) {
		now := metav1.NewTime(r.now())
		desired.CapturedAt = &now
	}
	return change, nil
}

func sameSource(a, b *burninv1alpha1.InventorySource) bool {
	return a.Run == b.Run && a.Test == b.Test &&
		((a.FinishedAt == nil && b.FinishedAt == nil) ||
			(a.FinishedAt != nil && b.FinishedAt != nil && a.FinishedAt.Equal(b.FinishedAt)))
}

// latestInventory finds the newest finished fingerprint-probe result about
// exactly this node, in any namespace. A result that measured (Passed, or
// Failed on a threshold: the probe still read the hardware) counts; Error and
// Skipped did not read anything trustworthy.
func (r *NodeFingerprintReconciler) latestInventory(ctx context.Context, nodeName string) (map[string]string, *burninv1alpha1.InventorySource, error) {
	var runs burninv1alpha1.BurnInRunList
	if err := r.List(ctx, &runs); err != nil {
		return nil, nil, err
	}
	var best *burninv1alpha1.TestResult
	var bestRun string
	for i := range runs.Items {
		run := &runs.Items[i]
		for j := range run.Status.Results {
			res := &run.Status.Results[j]
			if !isInventoryResult(res, nodeName) {
				continue
			}
			name := run.Namespace + "/" + run.Name
			if best == nil || res.FinishedAt.After(best.FinishedAt.Time) ||
				(res.FinishedAt.Equal(best.FinishedAt) && name > bestRun) {
				best, bestRun = res, name
			}
		}
	}
	if best == nil {
		return nil, nil, nil
	}
	inv := map[string]string{}
	for _, k := range inventoryMetrics {
		if v, ok := best.Metrics[k]; ok {
			inv[k] = v
		}
	}
	for _, k := range best.Unmeasurable {
		if slices.Contains(inventoryMetrics, k) {
			inv[k] = runner.Unmeasurable
		}
	}
	if len(inv) == 0 {
		return nil, nil, nil
	}
	finished := *best.FinishedAt
	return inv, &burninv1alpha1.InventorySource{Run: bestRun, Test: best.Name, FinishedAt: &finished}, nil
}

func isInventoryResult(res *burninv1alpha1.TestResult, nodeName string) bool {
	if res.Kind != burninv1alpha1.KindFingerprintProbe || len(res.Nodes) != 1 || res.Nodes[0] != nodeName ||
		res.FinishedAt == nil {
		return false
	}
	if res.Phase != burninv1alpha1.RunPassed && res.Phase != burninv1alpha1.RunFailed {
		return false
	}
	for _, k := range inventoryMetrics {
		if _, ok := res.Metrics[k]; ok {
			return true
		}
	}
	return false
}

// inventoryChange names the components whose value moved from one known value
// to another. First sightings and n/a on either side are not drift: neither
// is evidence that the hardware changed.
func inventoryChange(before, after map[string]string) string {
	var parts []string
	for _, k := range inventoryMetrics {
		b, okB := before[k]
		a, okA := after[k]
		if !okB || !okA || isNA(b) || isNA(a) || b == a {
			continue
		}
		parts = append(parts, fmt.Sprintf("%s %s → %s", k, b, a))
	}
	return strings.Join(parts, "; ")
}

func isNA(v string) bool { return strings.EqualFold(strings.TrimSpace(v), runner.Unmeasurable) }

// nodesForInventoryRun maps a BurnInRun to the nodes whose fingerprint-probe
// results it carries, so a finished probe updates the fingerprint at once
// rather than at the next node event.
func (r *NodeFingerprintReconciler) nodesForInventoryRun(_ context.Context, obj client.Object) []reconcile.Request {
	run, ok := obj.(*burninv1alpha1.BurnInRun)
	if !ok {
		return nil
	}
	seen := map[string]bool{}
	var out []reconcile.Request
	for i := range run.Status.Results {
		res := &run.Status.Results[i]
		if len(res.Nodes) != 1 || seen[res.Nodes[0]] || !isInventoryResult(res, res.Nodes[0]) {
			continue
		}
		seen[res.Nodes[0]] = true
		out = append(out, reconcile.Request{NamespacedName: types.NamespacedName{Name: res.Nodes[0]}})
	}
	return out
}
