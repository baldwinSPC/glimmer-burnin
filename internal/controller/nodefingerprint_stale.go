package controller

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"maps"
	"slices"
	"time"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	burninv1alpha1 "github.com/baldwinSPC/glimmer-burnin/api/v1alpha1"
)

// Hardware/software drift split and stale verdicts (#732).
//
// Digest covers everything, so a routine kernel patch looked like a hardware
// change. HardwareDigest and SoftwareDigest split it; Digest and its scheme are
// untouched. Hardware drift (digest or a meaningful inventory change) marks the
// node's verdict stale and labels the fingerprint for an external scheduler.
// Software-only drift is recorded and cleared by the next passing run.
//
// RE-VERIFICATION. BurnInSchedule is cron-only: it has no way to enqueue a run
// for a node on demand, so nothing here launches one. The signal is the
// VerdictStale condition and the label LabelRequalifyKey()=true on the
// NodeFingerprint, e.g.
//
//	kubectl get nodefingerprints -l burnin.glimmer.ai/requalify=true
//
// which a scheduler of the operator's choosing turns into a BurnInRun.

const splitDigestVersion = "v1"

func splitDigest(kind string, add func(func(k, v string))) string {
	h := sha256.New()
	put := func(k, v string) {
		h.Write([]byte(k))
		h.Write([]byte{0})
		h.Write([]byte(v))
		h.Write([]byte{0})
	}
	put("scheme", splitDigestVersion+kind)
	add(put)
	return splitDigestVersion + ":" + hex.EncodeToString(h.Sum(nil))
}

func hardwareDigest(s *burninv1alpha1.NodeFingerprintStatus) string {
	return splitDigest("hw", func(add func(k, v string)) {
		for _, k := range slices.Sorted(maps.Keys(s.Labels)) {
			add("label:"+k, s.Labels[k])
		}
		for _, g := range s.GPUs {
			add("gpu", fmt.Sprintf("%d|%s|%s|%s|%d|%s", g.Index, g.Vendor, g.Model, g.Arch, g.MemoryBytes, g.DriverVer))
		}
		for _, n := range s.NICs {
			add("nic", fmt.Sprintf("%s|%s|%s|%s|%s|%s|%d|%d",
				n.Name, n.Role, n.PCIVendor, n.Model, n.RDMADevice, n.LinkLayer, n.SpeedMbps, n.MTU))
		}
	})
}

func softwareDigest(s *burninv1alpha1.NodeFingerprintStatus) string {
	return splitDigest("sw", func(add func(k, v string)) {
		add("osImage", s.OSImage)
		add("kernel", s.Kernel)
	})
}

// splitDrift fills the two digests and, when Digest changed but the hardware
// part did not, turns what applyDriftCondition recorded as hardware drift into
// SoftwareDrifted. It returns the verdict the reconciler should act on.
func (r *NodeFingerprintReconciler) splitDrift(
	before, desired *burninv1alpha1.NodeFingerprintStatus, drift driftVerdict, change string, generation int64,
) driftVerdict {
	desired.HardwareDigest = hardwareDigest(desired)
	desired.SoftwareDigest = softwareDigest(desired)
	if drift == driftStartupIncomplete {
		r.markStale(desired, generation, "incomplete hardware inventory: "+change)
		return drift
	}
	if drift != driftChanged {
		return drift
	}
	if before.HardwareDigest == "" || before.HardwareDigest != desired.HardwareDigest {
		r.markStale(desired, generation, "hardware identity changed: "+describeDrift(before, desired))
		return drift
	}
	// Software only: undo the hardware-drift verdict for this change.
	if prev := meta.FindStatusCondition(before.Conditions, burninv1alpha1.ConditionNodeFingerprintDrifted); prev != nil {
		meta.SetStatusCondition(&desired.Conditions, *prev)
	} else {
		meta.RemoveStatusCondition(&desired.Conditions, burninv1alpha1.ConditionNodeFingerprintDrifted)
	}
	meta.SetStatusCondition(&desired.Conditions, metav1.Condition{
		Type:               burninv1alpha1.ConditionNodeFingerprintSoftwareDrifted,
		Status:             metav1.ConditionTrue,
		ObservedGeneration: generation,
		Reason:             burninv1alpha1.ReasonSoftwareChanged,
		LastTransitionTime: metav1.NewTime(r.now()),
		Message:            clampConditionMessage("OS image or kernel changed: " + describeDrift(before, desired)),
	})
	return driftStable
}

func (r *NodeFingerprintReconciler) markStale(desired *burninv1alpha1.NodeFingerprintStatus, generation int64, why string) {
	meta.SetStatusCondition(&desired.Conditions, metav1.Condition{
		Type:               burninv1alpha1.ConditionNodeFingerprintVerdictStale,
		Status:             metav1.ConditionTrue,
		ObservedGeneration: generation,
		Reason:             burninv1alpha1.ReasonVerdictStaleHardwareChanged,
		LastTransitionTime: metav1.NewTime(r.now()),
		Message:            clampConditionMessage("verdicts recorded before this change describe other hardware; re-qualify. " + why),
	})
}

// settleVerdict marks the node stale for a meaningful inventory change, and
// clears VerdictStale and SoftwareDrifted once a BurnInRun covering the node
// has passed after they were set.
func (r *NodeFingerprintReconciler) settleVerdict(
	ctx context.Context, node string, desired *burninv1alpha1.NodeFingerprintStatus, invChange string, generation int64,
) error {
	if invChange != "" {
		r.markStale(desired, generation, "inventory changed: "+invChange)
		return nil
	}
	var open []*metav1.Condition
	for _, t := range []string{burninv1alpha1.ConditionNodeFingerprintVerdictStale, burninv1alpha1.ConditionNodeFingerprintSoftwareDrifted} {
		if c := meta.FindStatusCondition(desired.Conditions, t); c != nil && c.Status == metav1.ConditionTrue {
			open = append(open, c)
		}
	}
	if len(open) == 0 {
		return nil
	}
	var runs burninv1alpha1.BurnInRunList
	if err := r.List(ctx, &runs); err != nil {
		return err
	}
	for _, c := range open {
		if passedSince(runs.Items, node, c.LastTransitionTime.Time) {
			meta.RemoveStatusCondition(&desired.Conditions, c.Type)
		}
	}
	return nil
}

// passedSince reports whether a run that passed overall, and ran something on
// the node, finished after t.
func passedSince(runs []burninv1alpha1.BurnInRun, node string, t time.Time) bool {
	for i := range runs {
		run := &runs[i]
		if run.Status.Phase != burninv1alpha1.RunPassed || run.Status.FinishedAt == nil || !run.Status.FinishedAt.After(t) {
			continue
		}
		for j := range run.Status.Results {
			if slices.Contains(run.Status.Results[j].Nodes, node) {
				return true
			}
		}
	}
	return false
}

// syncRequalifyLabel keeps LabelRequalifyKey() equal to the VerdictStale condition.
func (r *NodeFingerprintReconciler) syncRequalifyLabel(
	ctx context.Context, fp *burninv1alpha1.NodeFingerprint, desired *burninv1alpha1.NodeFingerprintStatus,
) error {
	want := meta.IsStatusConditionTrue(desired.Conditions, burninv1alpha1.ConditionNodeFingerprintVerdictStale)
	have := fp.Labels[burninv1alpha1.LabelRequalifyKey()] == "true"
	if want == have {
		return nil
	}
	orig := fp.DeepCopy()
	if want {
		if fp.Labels == nil {
			fp.Labels = map[string]string{}
		}
		fp.Labels[burninv1alpha1.LabelRequalifyKey()] = "true"
	} else {
		delete(fp.Labels, burninv1alpha1.LabelRequalifyKey())
	}
	return r.Patch(ctx, fp, client.MergeFrom(orig))
}
