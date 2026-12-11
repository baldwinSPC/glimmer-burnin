package controller

import (
	"context"
	"fmt"
	"strconv"
	"strings"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/log"

	burninv1alpha1 "github.com/baldwinSPC/glimmer-burnin/api/v1alpha1"
)

// ReasonExpectedHardwareAbsent prefixes the message of a result that was
// declared a Skip by its runner and settled as a Fail here, because the node's
// own fingerprint says it carries the hardware the runner could not find.
const ReasonExpectedHardwareAbsent = "ExpectedHardwareAbsent"

// rdmaKindNeedsDevice reports whether t is one of the fabric kinds whose runner
// skips when it finds no RDMA device. Inside an operator-dispatched Pair the role is always set, so the
// ONLY skip these runners can declare there is "no RDMA device on this node".
// gpudirect-rdma is deliberately absent: it also skips for architectural
// reasons (no peer-memory provider on a unified-memory part) that are true of a
// node that has an HCA.
func rdmaKindNeedsDevice(t plannedTest) bool {
	if t.Spec.Applicability == burninv1alpha1.ApplicabilityIfPresent {
		return false
	}
	if t.Spec.Scope != burninv1alpha1.ScopePair {
		return false
	}
	switch t.Spec.Kind {
	case burninv1alpha1.KindIBWriteBW, burninv1alpha1.KindFabricSoak:
		return true
	}
	return false
}

// rdmaDeviceOf describes the first evidence the fingerprint holds that the node
// has an HCA, or "". Two sources count: a NIC labelled with an RDMA device, and
// the PCI bus count a fingerprint-probe recorded, which does not depend on any
// label or driver being present.
func rdmaDeviceOf(fp *burninv1alpha1.NodeFingerprint) string {
	if fp == nil {
		return ""
	}
	for _, n := range fp.Status.NICs {
		if n.RDMADevice != "" {
			return "RDMA device " + n.Name + "/" + n.RDMADevice
		}
	}
	if p := fp.Status.PCI; p != nil && p.HCACount != nil && *p.HCACount > 0 {
		return fmt.Sprintf("%d HCA(s) on the PCI bus (fingerprint-probe hcaCount)", *p.HCACount)
	}
	return ""
}

// skipContradictedByFingerprint reports whether a runner's skip is refuted by
// what the operator already knows about the nodes.
//
// A skip is a claim that the test does not apply to this hardware. For a fabric
// test on a node whose fingerprint records an RDMA device, that claim is false
// by the operator's own evidence: the HCA is dead, unbound, or missing from the
// pod, and each of those is a fault on a node that is supposed to have a fabric.
// Left as a Skip it is terminal, never retried, and a run of skips still passes.
//
// It returns the replacement message. An absent or unreadable fingerprint
// leaves the skip alone: nothing contradicts it.
func (r *BurnInRunReconciler) skipContradictedByFingerprint(
	ctx context.Context, t plannedTest, nodes []string, runnerSaid string,
) (string, bool) {
	if !rdmaKindNeedsDevice(t) || r.FingerprintNamespace == "" {
		return "", false
	}
	for _, node := range nodes {
		var fp burninv1alpha1.NodeFingerprint
		key := types.NamespacedName{Namespace: r.FingerprintNamespace, Name: fingerprintName(node)}
		if err := r.Get(ctx, key, &fp); err != nil {
			log.FromContext(ctx).V(1).Info("no fingerprint to check a skip against", "node", node, "error", err.Error())
			continue
		}
		if dev := rdmaDeviceOf(&fp); dev != "" {
			msg := fmt.Sprintf("%s: %s skipped as not applicable, but node %s's fingerprint records %s — "+
				"a node that carries a fabric and cannot present it to the test has a hardware or driver fault, not a "+
				"test that does not apply", ReasonExpectedHardwareAbsent, t.Spec.Kind, node, dev)
			if s := strings.TrimSpace(runnerSaid); s != "" {
				msg += " [runner said: " + s + "]"
			}
			return msg, true
		}
	}
	return "", false
}

// acceleratorResources are the extended resources a device plugin advertises
// accelerators under.
var acceleratorResources = []corev1.ResourceName{"nvidia.com/gpu", "amd.com/gpu"}

func allocatableAccelerators(alloc corev1.ResourceList) int64 {
	var n int64
	for _, name := range acceleratorResources {
		if q, ok := alloc[name]; ok {
			n += q.Value()
		}
	}
	return n
}

func advertisesAcceleratorResource(alloc corev1.ResourceList) bool {
	for _, name := range acceleratorResources {
		if _, ok := alloc[name]; ok {
			return true
		}
	}
	return false
}

func metricCount(m map[string]string, name string) *int32 {
	v, err := strconv.ParseInt(strings.TrimSpace(m[name]), 10, 32)
	if err != nil || v < 0 {
		return nil // absent or "n/a": not measured, which is not zero
	}
	c := int32(v)
	return &c
}

// recordProbeObservation stores a fingerprint-probe's PCI counts on the node's
// NodeFingerprint and checks the accelerator count against what the node
// advertises in status.allocatable.
//
// The two disagree when a device plugin never came up, lost a card, or
// advertises one that is not on the bus; the AcceleratorCountMismatch condition
// says so and clears when they agree again. Best effort: a missing fingerprint
// or node is logged and nothing is recorded, because this is evidence about a
// run and must never change that run's verdict.
func (r *BurnInRunReconciler) recordProbeObservation(ctx context.Context, t plannedTest, nodes []string, metrics map[string]string) {
	if t.Spec.Kind != burninv1alpha1.KindFingerprintProbe || len(nodes) != 1 || r.FingerprintNamespace == "" {
		return
	}
	logger := log.FromContext(ctx)
	var fp burninv1alpha1.NodeFingerprint
	key := types.NamespacedName{Namespace: r.FingerprintNamespace, Name: fingerprintName(nodes[0])}
	if err := r.Get(ctx, key, &fp); err != nil {
		logger.V(1).Info("no fingerprint to record the PCI counts on", "node", nodes[0], "error", err.Error())
		return
	}
	obs := &burninv1alpha1.PCIObservation{
		AcceleratorCount: metricCount(metrics, "acceleratorCount"),
		HCACount:         metricCount(metrics, "hcaCount"),
		ObservedAt:       metav1.NewTime(r.now()),
	}
	fp.Status.PCI = obs

	cond := metav1.Condition{
		Type:               burninv1alpha1.ConditionNodeFingerprintAcceleratorCountMismatch,
		Status:             metav1.ConditionFalse,
		Reason:             "CountsAgree",
		Message:            "the probe's PCI accelerator count matches status.allocatable",
		ObservedGeneration: fp.Generation,
	}
	var node corev1.Node
	switch {
	case obs.AcceleratorCount == nil:
		cond.Status, cond.Reason = metav1.ConditionUnknown, "CountUnmeasurable"
		cond.Message = "the probe could not count accelerators from sysfs, so there is nothing to compare"
	case r.Get(ctx, types.NamespacedName{Name: nodes[0]}, &node) != nil:
		cond.Status, cond.Reason = metav1.ConditionUnknown, "NodeUnreadable"
		cond.Message = "the node could not be read to compare its allocatable accelerators"
	case !advertisesAcceleratorResource(node.Status.Allocatable):
		cond.Status, cond.Reason = metav1.ConditionUnknown, "NoDevicePlugin"
		cond.Message = "the node advertises neither nvidia.com/gpu nor amd.com/gpu in status.allocatable, so there is no device plugin to compare the probe's count with"
	default:
		if alloc := allocatableAccelerators(node.Status.Allocatable); alloc != int64(*obs.AcceleratorCount) {
			cond.Status, cond.Reason = metav1.ConditionTrue, "CountsDiffer"
			cond.Message = fmt.Sprintf("the probe counted %d accelerator(s) on the PCI bus but status.allocatable advertises %d "+
				"(nvidia.com/gpu + amd.com/gpu): a device plugin that is down, a lost card, or a stale advertisement",
				*obs.AcceleratorCount, alloc)
		}
	}
	meta.SetStatusCondition(&fp.Status.Conditions, cond)
	if err := r.Status().Update(ctx, &fp); err != nil {
		logger.V(1).Info("could not record the probe's PCI counts", "node", nodes[0], "error", err.Error())
	}
}
