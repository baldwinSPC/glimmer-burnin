package controller

import (
	"context"
	"fmt"
	"strings"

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
	if t.Spec.Scope != burninv1alpha1.ScopePair {
		return false
	}
	switch t.Spec.Kind {
	case burninv1alpha1.KindIBWriteBW, burninv1alpha1.KindFabricSoak:
		return true
	}
	return false
}

// rdmaDeviceOf returns "<nic>/<rdma device>" for the first NIC the fingerprint
// records with an RDMA device, or "".
func rdmaDeviceOf(fp *burninv1alpha1.NodeFingerprint) string {
	if fp == nil {
		return ""
	}
	for _, n := range fp.Status.NICs {
		if n.RDMADevice != "" {
			return n.Name + "/" + n.RDMADevice
		}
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
			msg := fmt.Sprintf("%s: %s skipped as not applicable, but node %s's fingerprint records RDMA device %s — "+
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
