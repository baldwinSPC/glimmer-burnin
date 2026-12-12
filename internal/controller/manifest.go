package controller

import (
	"context"
	"fmt"
	"strconv"
	"strings"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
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
	if ref.PerModel {
		byModel, err := burninplan.ParseModelManifests(cm.Data)
		if err != nil {
			return profile, nil, fmt.Errorf("manifestRef ConfigMap %q (perModel): %w", ref.Name, err)
		}
		burninplan.WithModelManifests(tests, byModel)
		return profile, tests, nil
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

// applyManifest compares one parsed result with the test's pinned manifest,
// after adding the between-runs drift figures (inventoryDrift) for a result
// that carries firmware inventory. A runner that itself reported a derived
// name has that name withheld (its gate fails closed) and is logged; the
// result is never dropped.
func (r *BurnInRunReconciler) applyManifest(ctx context.Context, t plannedTest, node string, parsed runner.Result) runner.Result {
	parsed = r.inventoryDrift(ctx, node, parsed)
	out, err := burninplan.ApplyManifest(t, parsed)
	if err != nil {
		log.FromContext(ctx).Info("manifest comparison withheld a metric", "test", t.Name, "detail", err.Error())
	}
	return out
}

// Drift between runs, gateable (#709). The NodeFingerprint controller keeps
// the node's previous firmware inventory and raises Drifted when it changes
// (nodefingerprint_inventory.go); that signal is a condition and an Event, and
// nothing acts on a condition. These figures put the same comparison into the
// result, where a threshold can act on it:
//
//   - inventoryChangedComponents: inventory components whose known value
//     differs from the fingerprint's stored inventory (gate Equal 0). n/a when
//     the fingerprint holds no inventory yet: there is no earlier run to
//     compare with, and RequiredIfMeasurable is the way to accept a first run.
//   - inventoryChangeDetail: which, from what to what.
//   - fingerprintDrifted: 1 when the fingerprint's Drifted condition is True
//     (any cause, sticky until the fingerprint is re-baselined by deleting it),
//     0 when it is not. Gate Equal 0 to refuse a node whose identity changed
//     since its baseline until somebody has acknowledged it.
//
// Added only to a result that reports an inventory metric, and only when the
// fingerprint can be read: an unreadable fingerprint leaves them absent, so
// a gate on them fails closed. `burnin run` has no fingerprint and never adds
// them.
const (
	metricInventoryChangedComponents = "inventoryChangedComponents"
	metricInventoryChangeDetail      = "inventoryChangeDetail"
	metricFingerprintDrifted         = "fingerprintDrifted"
)

func (r *BurnInRunReconciler) inventoryDrift(ctx context.Context, node string, parsed runner.Result) runner.Result {
	if node == "" || r.FingerprintNamespace == "" {
		return parsed
	}
	current := map[string]string{}
	for _, k := range inventoryMetrics {
		if v, ok := parsed.Metrics[k]; ok {
			current[k] = v
		}
	}
	if len(current) == 0 {
		return parsed
	}
	for _, k := range []string{metricInventoryChangedComponents, metricInventoryChangeDetail, metricFingerprintDrifted} {
		if _, ok := parsed.Metrics[k]; ok || parsed.Unmeasurable[k] {
			log.FromContext(ctx).Info("runner reported a name the operator derives; not derived", "metric", k)
			return parsed
		}
	}
	var fp burninv1alpha1.NodeFingerprint
	key := types.NamespacedName{Namespace: r.FingerprintNamespace, Name: fingerprintName(node)}
	if err := r.Get(ctx, key, &fp); err != nil {
		log.FromContext(ctx).V(1).Info("no fingerprint for node; inventory drift not derived", "node", node, "error", err.Error())
		return parsed
	}

	metrics := make(map[string]string, len(parsed.Metrics)+3)
	for k, v := range parsed.Metrics {
		metrics[k] = v
	}
	unmeasurable := make(map[string]bool, len(parsed.Unmeasurable)+1)
	for k, v := range parsed.Unmeasurable {
		unmeasurable[k] = v
	}
	if len(fp.Status.Inventory) == 0 {
		unmeasurable[metricInventoryChangedComponents] = true
	} else {
		change := inventoryChange(fp.Status.Inventory, current)
		n := 0
		if change != "" {
			n = strings.Count(change, "; ") + 1
			metrics[metricInventoryChangeDetail] = change
		}
		metrics[metricInventoryChangedComponents] = strconv.Itoa(n)
	}
	if meta.IsStatusConditionTrue(fp.Status.Conditions, burninv1alpha1.ConditionNodeFingerprintDrifted) {
		metrics[metricFingerprintDrifted] = "1"
	} else {
		metrics[metricFingerprintDrifted] = "0"
	}
	parsed.Metrics, parsed.Unmeasurable = metrics, unmeasurable
	return parsed
}
