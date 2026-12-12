package controller

import (
	"context"
	"slices"
	"sort"
	"strings"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	burninv1alpha1 "github.com/baldwinSPC/glimmer-burnin/api/v1alpha1"
	"github.com/baldwinSPC/glimmer-burnin/pkg/contract"
)

// Accelerator modes on the NodeFingerprint.
//
// The runners MEASURE the mode: host-health reads MIG, CC and virtualisation
// from the driver and AMD partitions from sysfs; fingerprint-probe reads the
// partitions per PCI device. Those readings land in a run's results, which is
// where nothing at start time can see them. This copies the newest reading of
// each dimension onto the node's NodeFingerprint, so the next run can refuse a
// node in a mode its profile did not declare before it cordons anything.
//
// Only a reading a runner POSITIVELY made is copied. A dimension no runner
// reported stays empty, and empty means unknown — never the default.

// maxModeSources bounds status.acceleratorModes.sources.
const maxModeSources = 8

// modeReading is one dimension's value as one result reported it.
type modeReading struct {
	value    string
	source   string
	finished metav1.Time
}

// modeKinds are the kinds whose results carry accelerator modes.
var modeKinds = map[burninv1alpha1.TestKind]bool{
	burninv1alpha1.KindHostHealth:       true,
	burninv1alpha1.KindFingerprintProbe: true,
}

// modesFromResult reads the modes one finished, single-node result reported.
func modesFromResult(r *burninv1alpha1.TestResult) map[string]string {
	out := map[string]string{}
	switch r.Kind {
	case burninv1alpha1.KindHostHealth:
		for _, d := range contract.AcceleratorModeDimensions {
			if v, ok := normaliseRecordedMode(d, r.Metrics[d.Metric]); ok {
				out[d.Name] = v
			}
		}
	case burninv1alpha1.KindFingerprintProbe:
		for dim, key := range map[string]string{
			contract.ModeDimensionComputePartition: "acceleratorComputePartitions",
			contract.ModeDimensionMemoryPartition:  "acceleratorMemoryPartitions",
		} {
			if v, ok := modeFromDeviceList(dim, r.Metrics[key]); ok {
				out[dim] = v
			}
		}
	}
	return out
}

// normaliseRecordedMode accepts a host-health mode ("enabled", "cpx+spx") only
// when every value is in the dimension's vocabulary.
func normaliseRecordedMode(d contract.AcceleratorModeDimension, raw string) (string, bool) {
	vals := contract.SplitObservedMode(raw)
	if len(vals) == 0 {
		return "", false
	}
	for _, v := range vals {
		_, equivalent := d.Equivalent[v]
		if !slices.Contains(d.Values, v) && !equivalent {
			return "", false
		}
	}
	sort.Strings(vals)
	return strings.Join(slices.Compact(vals), "+"), true
}

// modeFromDeviceList turns fingerprint-probe's per-device list ("cpx,cpx,none")
// into a node mode. "none" is a part with no partitioning and contributes
// nothing; any unreadable device makes the dimension unknown.
func modeFromDeviceList(dim, raw string) (string, bool) {
	d, _ := contract.AcceleratorModeDimensionNamed(dim)
	var vals []string
	for _, v := range strings.Split(raw, ",") {
		v = strings.ToLower(strings.TrimSpace(v))
		switch {
		case v == "" || v == "none":
			continue
		case !slices.Contains(d.Values, v):
			return "", false
		}
		vals = append(vals, v)
	}
	if len(vals) == 0 {
		return "", false
	}
	sort.Strings(vals)
	return strings.Join(slices.Compact(vals), "+"), true
}

// observeAcceleratorModes merges the newest reading of each dimension from
// every run's results on this node onto what the fingerprint already holds.
// A dimension no surviving run reports keeps its previous value: a run being
// garbage-collected is not the node changing mode.
func observeAcceleratorModes(prev *burninv1alpha1.ObservedAcceleratorModes, runs []burninv1alpha1.BurnInRun, node string) *burninv1alpha1.ObservedAcceleratorModes {
	newest := map[string]modeReading{}
	for i := range runs {
		run := &runs[i]
		for j := range run.Status.Results {
			res := &run.Status.Results[j]
			if !modeKinds[res.Kind] || res.FinishedAt == nil || len(res.Nodes) != 1 || res.Nodes[0] != node {
				continue
			}
			src := run.Namespace + "/" + run.Name + "/" + res.Name
			for dim, v := range modesFromResult(res) {
				if cur, ok := newest[dim]; ok && !res.FinishedAt.After(cur.finished.Time) {
					continue
				}
				newest[dim] = modeReading{value: v, source: src, finished: *res.FinishedAt}
			}
		}
	}

	out := &burninv1alpha1.ObservedAcceleratorModes{}
	if prev != nil {
		out = prev.DeepCopy()
	}
	if len(newest) == 0 {
		if prev == nil {
			return nil
		}
		return out
	}
	sources := slices.Clone(out.Sources)
	for dim, r := range newest {
		*modeField(out, dim) = r.value
		sources = append(sources, r.source)
		if out.ObservedAt == nil || r.finished.After(out.ObservedAt.Time) {
			t := r.finished
			out.ObservedAt = &t
		}
	}
	sort.Strings(sources)
	sources = slices.Compact(sources)
	if len(sources) > maxModeSources {
		sources = sources[len(sources)-maxModeSources:]
	}
	out.Sources = sources
	return out
}

// modeField is the status field for a dimension.
func modeField(m *burninv1alpha1.ObservedAcceleratorModes, dim string) *string {
	switch dim {
	case contract.ModeDimensionMIG:
		return &m.MIG
	case contract.ModeDimensionCC:
		return &m.CC
	case contract.ModeDimensionVirtualization:
		return &m.Virtualization
	case contract.ModeDimensionComputePartition:
		return &m.ComputePartition
	case contract.ModeDimensionMemoryPartition:
		return &m.MemoryPartition
	}
	panic("unknown accelerator mode dimension " + dim)
}

// recordedModes is the fingerprint's modes as the policy reads them: each
// recorded dimension's distinct values. Nil or empty means nothing recorded.
func recordedModes(m *burninv1alpha1.ObservedAcceleratorModes) map[string][]string {
	if m == nil {
		return nil
	}
	out := map[string][]string{}
	for _, d := range contract.AcceleratorModeDimensions {
		if vals := contract.SplitObservedMode(*modeField(m, d.Name)); len(vals) > 0 {
			out[d.Name] = vals
		}
	}
	return out
}

// nodeModesFromRuns lists every run and merges this node's mode readings.
func (r *NodeFingerprintReconciler) nodeModesFromRuns(ctx context.Context, prev *burninv1alpha1.ObservedAcceleratorModes, node string) (*burninv1alpha1.ObservedAcceleratorModes, error) {
	var runs burninv1alpha1.BurnInRunList
	if err := r.List(ctx, &runs); err != nil {
		return nil, err
	}
	return observeAcceleratorModes(prev, runs.Items, node), nil
}

// nodesForRunModes maps a run to the nodes its mode-bearing results name, so a
// finished host-health or fingerprint-probe result reaches the fingerprint
// without waiting for the node to change.
func (r *NodeFingerprintReconciler) nodesForRunModes(_ context.Context, obj client.Object) []reconcile.Request {
	run, ok := obj.(*burninv1alpha1.BurnInRun)
	if !ok {
		return nil
	}
	seen := map[string]bool{}
	var out []reconcile.Request
	for _, res := range run.Status.Results {
		if !modeKinds[res.Kind] || res.FinishedAt == nil || len(res.Nodes) != 1 || seen[res.Nodes[0]] {
			continue
		}
		seen[res.Nodes[0]] = true
		out = append(out, reconcile.Request{NamespacedName: types.NamespacedName{Name: res.Nodes[0]}})
	}
	return out
}
