package controller

import (
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	burninv1alpha1 "github.com/baldwinSPC/glimmer-burnin/api/v1alpha1"
)

func TestClassifyChange_EachClass(t *testing.T) {
	for _, tc := range []struct {
		name, key, before, after string
		want                     driftClass
	}{
		{"bios flash", "biosVersion", "2.3.4", "2.3.5", driftFirmware},
		{"vbios", "gpuVbiosVersions", "96.00.89", "96.00.90", driftFirmware},
		{"driver", "driverVersion", "550.1", "560.2", driftFirmware},
		{"gpu swapped by uuid digest", "gpuUuidDigests", "aaaa,bbbb", "aaaa,cccc", driftSwap},
		{"gpu serial digest", "gpuSerialDigests", "aaaa", "dddd", driftSwap},
		{"board swapped", "boardSerialDigest", "1111", "2222", driftSwap},
		{"gpu lost", "gpuUuidDigests", "aaaa,bbbb", "aaaa", driftCount},
		{"nic added", "nicFirmwareVersions", "1.0", "1.0,1.0", driftCount},
		{"setting flipped", "secureBootEnabled", "1", "0", driftSetting},
		{"product changed", "systemProductName", "A", "B", driftIdentity},
		{"unclassified metric fails closed", "somethingNew", "x", "y", driftIdentity},
		{"bios build date", "biosDate", "01/02/2024", "02/03/2024", driftCosmetic},
		{"bios vendor string", "biosVendor", "ACME", "Acme Inc", driftCosmetic},
		{"list reordered", "gpuUuidDigests", "aaaa,bbbb", "bbbb,aaaa", driftCosmetic},
		{"list spacing", "nvmeFirmwareRevisions", "1.0, 2.0", "1.0,2.0", driftCosmetic},
		{"firmware case only", "bmcFirmwareVersion", "AB12", "ab12", driftCosmetic},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := classifyChange(tc.key, tc.before, tc.after); got != tc.want {
				t.Errorf("classifyChange(%s, %q, %q) = %s, want %s", tc.key, tc.before, tc.after, got, tc.want)
			}
		})
	}
}

func TestSplitChanges_OnlyMeaningfulOnesAreDrift(t *testing.T) {
	before := map[string]string{"biosVersion": "1", "biosDate": "a", "gpuUuidDigests": "x,y", "bmcFirmwareVersion": "n/a"}
	after := map[string]string{"biosVersion": "1", "biosDate": "b", "gpuUuidDigests": "y,x", "bmcFirmwareVersion": "7"}
	m, c := splitChanges(before, after)
	if m != "" || !strings.Contains(c, "biosDate a → b") || !strings.Contains(c, "gpuUuidDigests x,y → y,x") {
		t.Errorf("meaningful=%q cosmetic=%q", m, c)
	}
	if inventoryChange(before, after) != "" {
		t.Error("inventoryChange (used by the harvest gate) counted cosmetic changes")
	}
	after["biosVersion"] = "2"
	if got := inventoryChange(before, after); !strings.Contains(got, "biosVersion 1 → 2 (firmware)") {
		t.Errorf("inventoryChange = %q", got)
	}
}

func TestInventory_CosmeticChangeIsEvidenceNotDrift(t *testing.T) {
	t0 := time.Unix(1750000000, 0).UTC()
	h := newNFPHarness(t, plainNode("n1"),
		probeRun("r1", "n1", t0, map[string]string{"biosVersion": "2.3.4", "biosDate": "01/01/24", "gpuUuidDigests": "aaaa,bbbb"}))
	h.reconcile("n1")
	h.events()

	h.addRun(probeRun("r2", "n1", t0.Add(time.Hour), map[string]string{
		"biosVersion": "2.3.4", "biosDate": "02/02/24", "gpuUuidDigests": "bbbb,aaaa"}))
	h.reconcile("n1")
	fp := h.fingerprint("n1")
	if c := driftCond(fp); c == nil || c.Status != metav1.ConditionFalse {
		t.Fatalf("cosmetic change raised drift: %+v", c)
	}
	ev := h.events()
	if len(ev) != 1 || !strings.Contains(ev[0], eventReasonFingerprintEvidence) || strings.Contains(ev[0], "HardwareDrift") {
		t.Fatalf("events = %v, want one Evidence and no HardwareDrift", ev)
	}
	if fp.Status.Inventory["biosDate"] != "02/02/24" {
		t.Errorf("cosmetic change not recorded in the inventory: %v", fp.Status.Inventory)
	}
}

func TestInventory_MeaningfulClassesRaiseHardwareDrift(t *testing.T) {
	t0 := time.Unix(1750000000, 0).UTC()
	base := map[string]string{"driverVersion": "550", "gpuUuidDigests": "aaaa,bbbb", "gpuSerialDigests": "s1,s2"}
	for _, tc := range []struct {
		name  string
		after map[string]string
		want  string
	}{
		{"driver", map[string]string{"driverVersion": "560", "gpuUuidDigests": "aaaa,bbbb", "gpuSerialDigests": "s1,s2"}, "(firmware)"},
		{"swap", map[string]string{"driverVersion": "550", "gpuUuidDigests": "aaaa,cccc", "gpuSerialDigests": "s1,s2"}, "(swap)"},
		{"count", map[string]string{"driverVersion": "550", "gpuUuidDigests": "aaaa", "gpuSerialDigests": "s1,s2"}, "(count)"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newNFPHarness(t, plainNode("n1"), probeRun("r1", "n1", t0, base))
			h.reconcile("n1")
			h.events()
			h.addRun(probeRun("r2", "n1", t0.Add(time.Hour), tc.after))
			h.reconcile("n1")
			c := driftCond(h.fingerprint("n1"))
			if c == nil || c.Status != metav1.ConditionTrue || c.Reason != burninv1alpha1.ReasonFingerprintInventoryChanged ||
				!strings.Contains(c.Message, tc.want) {
				t.Fatalf("condition = %+v, want Drifted InventoryChanged with %s", c, tc.want)
			}
			if ev := h.events(); len(ev) != 1 || !strings.Contains(ev[0], "HardwareDrift") {
				t.Errorf("events = %v", ev)
			}
		})
	}
}
