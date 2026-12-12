package controller

import (
	"context"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	burninv1alpha1 "github.com/baldwinSPC/glimmer-burnin/api/v1alpha1"
	"github.com/baldwinSPC/glimmer-burnin/pkg/runner"
)

func probeRun(name, node string, finished time.Time, metrics map[string]string, unmeasurable ...string) *burninv1alpha1.BurnInRun {
	at := metav1.NewTime(finished)
	return &burninv1alpha1.BurnInRun{
		ObjectMeta: metav1.ObjectMeta{Namespace: "burnin", Name: name},
		Status: burninv1alpha1.BurnInRunStatus{
			Phase: burninv1alpha1.RunPassed,
			Results: []burninv1alpha1.TestResult{{
				Name: "fingerprint", Kind: burninv1alpha1.KindFingerprintProbe, Phase: burninv1alpha1.RunPassed,
				Nodes: []string{node}, FinishedAt: &at, Metrics: metrics, Unmeasurable: unmeasurable,
			}},
		},
	}
}

func plainNode(name string) *corev1.Node {
	return &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: name, Labels: map[string]string{corev1.LabelHostname: name}}}
}

func (h *nfpHarness) addRun(run *burninv1alpha1.BurnInRun) {
	h.t.Helper()
	if err := h.c.Create(context.Background(), run); err != nil {
		h.t.Fatal(err)
	}
}

func driftCond(fp *burninv1alpha1.NodeFingerprint) *metav1.Condition {
	return meta.FindStatusCondition(fp.Status.Conditions, burninv1alpha1.ConditionNodeFingerprintDrifted)
}

func TestInventory_IngestedWithoutDriftThenAChangeDrifts(t *testing.T) {
	t0 := time.Unix(1750000000, 0).UTC()
	h := newNFPHarness(t, plainNode("n1"),
		probeRun("r1", "n1", t0, map[string]string{
			"biosVersion": "2.3.4", "gpuUuidDigests": "aaaa,bbbb", "gpuVbiosVersions": "96.00.89.00.01",
			"acceleratorCount": "2", // not inventory
		}, "bmcFirmwareVersion"))
	h.reconcile("n1")

	fp := h.fingerprint("n1")
	inv := fp.Status.Inventory
	if inv["biosVersion"] != "2.3.4" || inv["gpuUuidDigests"] != "aaaa,bbbb" || inv["bmcFirmwareVersion"] != "n/a" {
		t.Fatalf("inventory = %v", inv)
	}
	if _, ok := inv["acceleratorCount"]; ok {
		t.Error("a non-inventory metric was ingested")
	}
	if src := fp.Status.InventorySource; src == nil || src.Run != "burnin/r1" || src.Test != "fingerprint" {
		t.Errorf("source = %+v", src)
	}
	digestBefore := fp.Status.Digest
	if c := driftCond(fp); c == nil || c.Status != metav1.ConditionFalse {
		t.Fatalf("first ingestion must not be drift: %+v", c)
	}

	// The BMC becomes readable (n/a -> known): not drift either.
	h.addRun(probeRun("r2", "n1", t0.Add(time.Hour), map[string]string{
		"biosVersion": "2.3.4", "gpuUuidDigests": "aaaa,bbbb", "gpuVbiosVersions": "96.00.89.00.01", "bmcFirmwareVersion": "7.10",
	}))
	h.reconcile("n1")
	if c := driftCond(h.fingerprint("n1")); c.Status != metav1.ConditionFalse {
		t.Fatalf("n/a -> known was reported as drift: %+v", c)
	}
	h.events()

	// A swapped GPU and a new BIOS.
	h.addRun(probeRun("r3", "n1", t0.Add(2*time.Hour), map[string]string{
		"biosVersion": "2.3.5", "gpuUuidDigests": "aaaa,cccc", "gpuVbiosVersions": "96.00.89.00.01", "bmcFirmwareVersion": "7.10",
	}))
	h.reconcile("n1")
	fp = h.fingerprint("n1")
	c := driftCond(fp)
	if c == nil || c.Status != metav1.ConditionTrue || c.Reason != burninv1alpha1.ReasonFingerprintInventoryChanged {
		t.Fatalf("condition = %+v, want Drifted InventoryChanged", c)
	}
	for _, want := range []string{"biosVersion 2.3.4 → 2.3.5", "gpuUuidDigests aaaa,bbbb → aaaa,cccc"} {
		if !strings.Contains(c.Message, want) {
			t.Errorf("message %q lacks %q", c.Message, want)
		}
	}
	if fp.Status.Digest != digestBefore {
		t.Error("the inventory moved the digest; it must stay outside digest scheme v2")
	}
	if ev := h.events(); len(ev) != 1 || !strings.Contains(ev[0], "HardwareDrift") {
		t.Errorf("events = %v, want one HardwareDrift", ev)
	}

	// Sticky, and an older result never replaces a newer one.
	h.addRun(probeRun("r0", "n1", t0.Add(-time.Hour), map[string]string{"biosVersion": "1.0.0"}))
	h.reconcile("n1")
	fp = h.fingerprint("n1")
	if fp.Status.Inventory["biosVersion"] != "2.3.5" || driftCond(fp).Status != metav1.ConditionTrue {
		t.Errorf("after an older result: inventory %v, condition %+v", fp.Status.Inventory, driftCond(fp))
	}
}

func TestInventory_OnlyThisNodesMeasuringProbeResultsCount(t *testing.T) {
	t0 := time.Unix(1750000000, 0).UTC()
	other := probeRun("other", "n2", t0, map[string]string{"biosVersion": "9"})
	errored := probeRun("errored", "n1", t0, map[string]string{"biosVersion": "8"})
	errored.Status.Results[0].Phase = burninv1alpha1.RunError
	h := newNFPHarness(t, plainNode("n1"), other, errored)
	h.reconcile("n1")
	if inv := h.fingerprint("n1").Status.Inventory; len(inv) != 0 {
		t.Errorf("inventory = %v, want none", inv)
	}
	if reqs := h.r.nodesForInventoryRun(context.Background(), other); len(reqs) != 1 || reqs[0].Name != "n2" {
		t.Errorf("run -> nodes = %v", reqs)
	}
}

func TestInventoryDrift_DerivedIntoTheResultFromTheFingerprint(t *testing.T) {
	fp := &burninv1alpha1.NodeFingerprint{
		ObjectMeta: metav1.ObjectMeta{Namespace: nfpNamespace, Name: fingerprintName("n1")},
		Status: burninv1alpha1.NodeFingerprintStatus{
			Inventory: map[string]string{"biosVersion": "2.3.4", "gpuVbiosVersions": "n/a"},
		},
	}
	h := newNFPHarness(t, fp)
	r := &BurnInRunReconciler{Client: h.c, FingerprintNamespace: nfpNamespace}
	ctx := context.Background()

	got := r.inventoryDrift(ctx, "n1", runner.Parse("fingerprint-probe", "biosVersion=2.3.5\ngpuVbiosVersions=96.00\n", 0))
	if got.Metrics[metricInventoryChangedComponents] != "1" || got.Metrics[metricFingerprintDrifted] != "0" ||
		!strings.Contains(got.Metrics[metricInventoryChangeDetail], "biosVersion 2.3.4 → 2.3.5") {
		t.Errorf("metrics = %v", got.Metrics)
	}

	// No inventory metric in the result: nothing derived.
	got = r.inventoryDrift(ctx, "n1", runner.Parse("gpu-burn", "maxTempC=80\n", 0))
	if _, ok := got.Metrics[metricFingerprintDrifted]; ok {
		t.Error("derived onto a result that carries no inventory")
	}
	// No fingerprint: absent, so a gate fails closed.
	got = r.inventoryDrift(ctx, "n2", runner.Parse("fingerprint-probe", "biosVersion=2.3.5\n", 0))
	if _, ok := got.Metrics[metricInventoryChangedComponents]; ok {
		t.Error("derived without a fingerprint")
	}
}
