package controller

import (
	"context"
	"strconv"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/log"

	burninv1alpha1 "github.com/baldwinSPC/glimmer-burnin/api/v1alpha1"
	"github.com/baldwinSPC/glimmer-burnin/pkg/contract"
)

// vendorFor reads the node's accelerator inventory. With no fingerprint the
// shared resolver can still use an explicit GPU resource in the test.
func (r *BurnInRunReconciler) vendorFor(ctx context.Context, node string) []string {
	return vendorsOf(r.fingerprintFor(ctx, node))
}

// fingerprintFor returns the node's NodeFingerprint, or nil when there is none
// to read.
func (r *BurnInRunReconciler) fingerprintFor(ctx context.Context, node string) *burninv1alpha1.NodeFingerprint {
	if node == "" || r.FingerprintNamespace == "" {
		return nil
	}

	var fp burninv1alpha1.NodeFingerprint
	key := types.NamespacedName{Namespace: r.FingerprintNamespace, Name: fingerprintName(node)}
	if err := r.Get(ctx, key, &fp); err != nil {
		// Logged at V(1), not surfaced. On a fleet with no accelerators, or one
		// where the fingerprint controller has not caught up with a new node,
		// this is the ordinary case and not a problem — it becomes a problem
		// only if a test asked for imagesByVendor, and that is reported loudly
		// where it happens.
		log.FromContext(ctx).V(1).Info("no fingerprint for node; runner image will resolve without a vendor",
			"node", node, "error", err.Error())
		return nil
	}
	return &fp
}

// expectAccelerators tells a device runner how many accelerators the node is
// known to carry, so "the runtime shows none" or "shows fewer" is a Fail of the
// node rather than a Skip of the test. Nothing is set when the count is not
// known: absent is the pre-existing behaviour, and a guessed zero would be a
// claim the operator cannot back.
func (r *BurnInRunReconciler) expectAccelerators(ctx context.Context, node string, pod *corev1.Pod) {
	n := expectedAcceleratorsOf(r.fingerprintFor(ctx, node))
	if n <= 0 || pod == nil || len(pod.Spec.Containers) == 0 {
		return
	}
	c := &pod.Spec.Containers[0]
	c.Env = append(c.Env, corev1.EnvVar{Name: contract.EnvExpectedAccelerators, Value: strconv.Itoa(n)})
}

// expectedAcceleratorsOf is how many accelerators the fingerprint says the node
// carries, or 0 for "not known". A node whose accelerators come from more than
// one vendor yields 0: the runner counts only its own vendor's devices and the
// operator does not interpret vendors (see TestTheReconcilerHasNoVendorBranch),
// so a total could fail a node for hardware the runner was never meant to see.
func expectedAcceleratorsOf(fp *burninv1alpha1.NodeFingerprint) int {
	if fp == nil {
		return 0
	}
	vendors := map[string]bool{}
	for _, gpu := range fp.Status.GPUs {
		vendors[gpu.Vendor] = true
	}
	if len(vendors) != 1 {
		return 0
	}
	return len(fp.Status.GPUs)
}

func vendorsOf(fp *burninv1alpha1.NodeFingerprint) []string {
	var vendors []string
	if fp != nil {
		for _, gpu := range fp.Status.GPUs {
			if gpu.Vendor != "" && gpu.Vendor != "unknown" {
				vendors = append(vendors, gpu.Vendor)
			}
		}
	}
	return vendors
}
