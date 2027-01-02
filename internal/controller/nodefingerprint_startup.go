package controller

import (
	"fmt"
	"maps"
	"slices"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"

	burninv1alpha1 "github.com/baldwinSPC/glimmer-burnin/api/v1alpha1"
)

// DefaultStartupGrace is how long a newly joined worker's GPU software has to
// bring all expected accelerators online before a count below inventory is
// reported as HardwareDrift.
const DefaultStartupGrace = 10 * time.Minute

func (r *NodeFingerprintReconciler) startupGrace() time.Duration {
	if r.StartupGrace > 0 {
		return r.StartupGrace
	}
	return DefaultStartupGrace
}

// expectedGPUCount returns the node's expected accelerator count from
// inventory, or 0 when no expected count is declared.
//
// Sources, in precedence order:
//  1. The operator's own expected-gpu-count label (LabelExpectedGPUCountKey).
//  2. Any vendor-neutral node label named "gpu.count.expected" or
//     "expected-gpu-count" (for example, a cluster inventory labeler).
//  3. The PCI bus accelerator count recorded by fingerprint-probe.
func expectedGPUCount(node *corev1.Node, before *burninv1alpha1.NodeFingerprintStatus) int {
	if node != nil && len(node.Labels) > 0 {
		if n, ok := gpuCount(node.Labels[burninv1alpha1.LabelExpectedGPUCountKey()]); ok && n > 0 {
			return n
		}
		best := 0
		for _, k := range slices.Sorted(maps.Keys(node.Labels)) {
			_, name := splitLabelKey(k)
			if name != "gpu.count.expected" && name != "expected-gpu-count" {
				continue
			}
			if n, ok := gpuCount(node.Labels[k]); ok && n > best {
				best = n
			}
		}
		if best > 0 {
			return best
		}
	}
	if before != nil && before.PCI != nil && before.PCI.AcceleratorCount != nil && *before.PCI.AcceleratorCount > 0 {
		return int(*before.PCI.AcceleratorCount)
	}
	return 0
}

// isStartingState reports whether the fingerprint's previous state was the
// bounded startup grace period (never yet settled with full inventory).
func isStartingState(status *burninv1alpha1.NodeFingerprintStatus) bool {
	if status == nil {
		return false
	}
	cond := meta.FindStatusCondition(status.Conditions, burninv1alpha1.ConditionNodeFingerprintDrifted)
	return cond != nil && cond.Status == "False" && cond.Reason == burninv1alpha1.ReasonFingerprintStarting
}

// startupOrigin anchors the startup grace clock so intermediate GPU count
// ramps (0 -> 1 -> 3) never reset the deadline.
func startupOrigin(node *corev1.Node, before *burninv1alpha1.NodeFingerprintStatus, now time.Time) time.Time {
	if node != nil && !node.CreationTimestamp.IsZero() {
		return node.CreationTimestamp.Time
	}
	if before != nil {
		if cond := meta.FindStatusCondition(before.Conditions, burninv1alpha1.ConditionNodeFingerprintDrifted); cond != nil &&
			cond.Reason == burninv1alpha1.ReasonFingerprintStarting && !cond.LastTransitionTime.IsZero() {
			return cond.LastTransitionTime.Time
		}
	}
	return now
}

// evaluateStartup handles the bounded startup period for a newly joined node
// whose expected GPU inventory is known.
//
// Once a node has reached full inventory and settled its baseline (in service),
// evaluateStartup returns handled=false so any subsequent drop (e.g. 4 -> 3)
// raises HardwareDrift immediately with no grace delay.
func evaluateStartup(
	node *corev1.Node,
	before, desired *burninv1alpha1.NodeFingerprintStatus,
	now time.Time,
	grace time.Duration,
) (verdict driftVerdict, msg string, origin time.Time, requeueAfter time.Duration, handled bool) {
	expected := expectedGPUCount(node, before)
	if expected <= 0 {
		return 0, "", time.Time{}, 0, false
	}

	wasStarting := isStartingState(before)
	isNew := before.Digest == ""
	if !isNew && !wasStarting {
		// Already in service (settled baseline or already drifted): no grace delay.
		return 0, "", time.Time{}, 0, false
	}

	observed := len(desired.GPUs)
	if observed >= expected {
		// Reached full inventory within the bound (or at first capture):
		// settle cleanly as the baseline with no HardwareDrift warning.
		return driftBaseline, "", time.Time{}, 0, true
	}

	origin = startupOrigin(node, before, now)
	elapsed := now.Sub(origin)
	if elapsed < grace {
		remaining := grace - elapsed
		msg = fmt.Sprintf("starting: observed %d of %d expected GPU(s) while GPU software initializes (startup bound %s)",
			observed, expected, grace)
		return driftStarting, msg, origin, remaining, true
	}

	msg = fmt.Sprintf("observed %d of %d expected GPU(s) after startup bound (%s)",
		observed, expected, grace)
	return driftStartupIncomplete, msg, origin, 0, true
}
