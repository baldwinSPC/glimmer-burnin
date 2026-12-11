package controller

import (
	"context"
	"fmt"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/log"

	burninv1alpha1 "github.com/baldwinSPC/glimmer-burnin/api/v1alpha1"
	burninplan "github.com/baldwinSPC/glimmer-burnin/pkg/plan"
	"github.com/baldwinSPC/glimmer-burnin/pkg/runner"
	"github.com/baldwinSPC/glimmer-burnin/pkg/verdict"
)

// The expected-inventory manifest (#709, #681): a profile's spec.manifestRef
// names a ConfigMap whose key holds pkg/verdict.Manifest JSON. Two hooks in
// burninrun_controller.go call into this file and nothing else does:
//
//   - resolveProfile returns through withManifest, which reads the ConfigMap
//     ONCE, before the plan is pinned, and pins the parsed manifest on every
//     test. Editing the ConfigMap mid-run changes nothing about a run already
//     started, which is the rule for everything a verdict is read against.
//   - harvestPod passes every parsed result through applyManifest, so the
//     derived <metric>Conformant and manifestNonConformant are ordinary metrics
//     from then on: gated by the attempt's thresholds, folded across soak
//     segments, recorded on the TestResult and delivered in the envelope.
//
// The comparison itself is pkg/plan.ApplyManifest over pkg/verdict, the same
// call `burnin run --manifest` makes, so the two dispatchers cannot disagree
// about conformance.

// withManifest pins the profile's manifest on tests. Without a manifestRef it
// is the identity. A missing ConfigMap is NotFound (a config error the run
// waits out its grace period for, like a missing testRef); a missing key or a
// manifest that does not parse is a config error at once.
func (r *BurnInRunReconciler) withManifest(
	ctx context.Context,
	run *burninv1alpha1.BurnInRun,
	profile *burninv1alpha1.BurnInProfile,
	tests []plannedTest,
) (*burninv1alpha1.BurnInProfile, []plannedTest, error) {
	ref := profile.Spec.ManifestRef
	if ref == nil {
		return profile, tests, nil
	}
	key := ref.Key
	if key == "" {
		key = burninv1alpha1.ManifestKeyDefault
	}
	var cm corev1.ConfigMap
	if err := r.uncached().Get(ctx, types.NamespacedName{Namespace: run.Namespace, Name: ref.Name}, &cm); err != nil {
		return profile, nil, fmt.Errorf("manifestRef ConfigMap %q: %w", ref.Name, err)
	}
	raw, ok := cm.Data[key]
	if !ok {
		return profile, nil, fmt.Errorf("manifestRef ConfigMap %q has no key %q", ref.Name, key)
	}
	m, err := verdict.ParseManifest([]byte(raw))
	if err != nil {
		return profile, nil, fmt.Errorf("manifestRef ConfigMap %q key %q: %w", ref.Name, key, err)
	}
	burninplan.WithManifest(tests, &m)
	return profile, tests, nil
}

// applyManifest compares one parsed result with the test's pinned manifest.
// A runner that itself reported a derived name has that name withheld (its
// gate fails closed) and is logged; the result is never dropped.
func applyManifest(ctx context.Context, t plannedTest, parsed runner.Result) runner.Result {
	out, err := burninplan.ApplyManifest(t, parsed)
	if err != nil {
		log.FromContext(ctx).Info("manifest comparison withheld a metric", "test", t.Name, "detail", err.Error())
	}
	return out
}
