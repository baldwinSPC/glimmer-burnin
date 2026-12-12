package controller

import (
	"strings"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	burninv1alpha1 "github.com/baldwinSPC/glimmer-burnin/api/v1alpha1"
)

func staleCond(fp *burninv1alpha1.NodeFingerprint) *metav1.Condition {
	return meta.FindStatusCondition(fp.Status.Conditions, burninv1alpha1.ConditionNodeFingerprintVerdictStale)
}

func softCond(fp *burninv1alpha1.NodeFingerprint) *metav1.Condition {
	return meta.FindStatusCondition(fp.Status.Conditions, burninv1alpha1.ConditionNodeFingerprintSoftwareDrifted)
}

func passedRun(name, node string, finished time.Time) *burninv1alpha1.BurnInRun {
	at := metav1.NewTime(finished)
	return &burninv1alpha1.BurnInRun{
		ObjectMeta: metav1.ObjectMeta{Namespace: "burnin", Name: name},
		Status: burninv1alpha1.BurnInRunStatus{
			Phase: burninv1alpha1.RunPassed, FinishedAt: &at,
			Results: []burninv1alpha1.TestResult{{Name: "t", Phase: burninv1alpha1.RunPassed, Nodes: []string{node}}},
		},
	}
}

func TestStale_SoftwareDriftIsRecordedNotHardwareDriftAndClearsOnPassingRun(t *testing.T) {
	h := newNFPHarness(t, plainNode("n1"))
	h.reconcile("n1")
	fp := h.fingerprint("n1")
	if fp.Status.HardwareDigest == "" || fp.Status.SoftwareDigest == "" {
		t.Fatal("split digests not recorded")
	}
	digest := fp.Status.Digest

	n := h.node("n1")
	n.Status.NodeInfo.KernelVersion = "6.8.1"
	if err := h.c.Status().Update(t.Context(), n); err != nil {
		t.Fatal(err)
	}
	h.events()
	h.reconcile("n1")
	fp = h.fingerprint("n1")
	if fp.Status.Digest == digest {
		t.Fatal("test premise: kernel change must move Digest")
	}
	if c := driftCond(fp); c == nil || c.Status != metav1.ConditionFalse {
		t.Errorf("kernel patch raised hardware drift: %+v", c)
	}
	if c := softCond(fp); c == nil || c.Status != metav1.ConditionTrue || !strings.Contains(c.Message, "kernel") {
		t.Errorf("SoftwareDrifted = %+v", c)
	}
	if staleCond(fp) != nil || fp.Labels[burninv1alpha1.LabelRequalifyKey()] != "" {
		t.Error("software drift made the verdict stale")
	}
	for _, e := range h.events() {
		if strings.Contains(e, "HardwareDrift") {
			t.Errorf("HardwareDrift event for software drift: %s", e)
		}
	}

	h.addRun(passedRun("ok", "n1", time.Now().Add(time.Hour)))
	h.reconcile("n1")
	if softCond(h.fingerprint("n1")) != nil {
		t.Error("SoftwareDrifted not cleared by a later passing run")
	}
}

func TestStale_MeaningfulInventoryChangeMarksStaleAndLabelsUntilARunPasses(t *testing.T) {
	t0 := time.Unix(1750000000, 0).UTC()
	h := newNFPHarness(t, plainNode("n1"), probeRun("r1", "n1", t0, map[string]string{"biosVersion": "1"}))
	h.reconcile("n1")
	if staleCond(h.fingerprint("n1")) != nil {
		t.Fatal("stale on first ingestion")
	}

	// Cosmetic: not stale.
	h.addRun(probeRun("r2", "n1", t0.Add(time.Hour), map[string]string{"biosVersion": "1", "biosDate": "x"}))
	h.reconcile("n1")
	if staleCond(h.fingerprint("n1")) != nil {
		t.Fatal("cosmetic change made the verdict stale")
	}

	h.addRun(probeRun("r3", "n1", t0.Add(2*time.Hour), map[string]string{"biosVersion": "2"}))
	h.reconcile("n1")
	fp := h.fingerprint("n1")
	if c := staleCond(fp); c == nil || c.Status != metav1.ConditionTrue {
		t.Fatalf("VerdictStale = %+v", c)
	}
	if fp.Labels[burninv1alpha1.LabelRequalifyKey()] != "true" {
		t.Errorf("labels = %v", fp.Labels)
	}

	// A run that finished before the change does not re-qualify.
	h.addRun(passedRun("old", "n1", t0))
	h.reconcile("n1")
	if staleCond(h.fingerprint("n1")) == nil {
		t.Error("an earlier run cleared the stale verdict")
	}
	h.addRun(passedRun("new", "n1", time.Now().Add(time.Hour)))
	h.reconcile("n1")
	fp = h.fingerprint("n1")
	if staleCond(fp) != nil {
		t.Error("VerdictStale not cleared by a later passing run")
	}
	if _, ok := fp.Labels[burninv1alpha1.LabelRequalifyKey()]; ok {
		t.Error("label not removed")
	}
}

func TestStale_HardwareDigestChangeMarksStale(t *testing.T) {
	n := plainNode("n1")
	h := newNFPHarness(t, n)
	h.reconcile("n1")
	h.relabel("n1", map[string]string{"nvidia.com/gpu.product": "H100"})
	h.reconcile("n1")
	fp := h.fingerprint("n1")
	if c := staleCond(fp); c == nil || c.Status != metav1.ConditionTrue {
		t.Fatalf("labels=%v conditions=%+v", fp.Labels, fp.Status.Conditions)
	}
}
