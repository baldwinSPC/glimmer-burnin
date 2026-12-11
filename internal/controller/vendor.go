package controller

import (
	"context"

	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/log"

	burninv1alpha1 "github.com/baldwinSPC/glimmer-burnin/api/v1alpha1"
)

// vendorFor reads the node's accelerator inventory. With no fingerprint the
// shared resolver can still use an explicit GPU resource in the test.
func (r *BurnInRunReconciler) vendorFor(ctx context.Context, node string) []string {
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
	return vendorsOf(&fp)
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
