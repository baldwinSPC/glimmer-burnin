package controller

import (
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	burninv1alpha1 "github.com/baldwinSPC/glimmer-burnin/api/v1alpha1"
	"github.com/baldwinSPC/glimmer-burnin/pkg/hwcatalog"
)

func labelledNode(labels map[string]string, allocatable corev1.ResourceList) *corev1.Node {
	return &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: "n1", Labels: labels},
		Status:     corev1.NodeStatus{Allocatable: allocatable},
	}
}

// Where NFD publishes PCI IDs, the catalog names the part and its target, and
// a publisher's spelling ("NVIDIA-H100-80GB-HBM3", "hopper") is replaced.
func TestNodeFingerprint_CatalogFactsWinOverLabelSpellings(t *testing.T) {
	node := labelledNode(map[string]string{
		"nvidia.com/gpu.product":                                "NVIDIA-H100-80GB-HBM3",
		"nvidia.com/gpu.family":                                 "hopper",
		"nvidia.com/gpu.count":                                  "8",
		"nvidia.com/gpu.memory":                                 "81559",
		"feature.node.kubernetes.io/pci-0302_10de_2330.present": "true",
	}, nil)
	gpus := gpusFrom(node)
	if len(gpus) != 8 {
		t.Fatalf("gpus = %d, want 8", len(gpus))
	}
	for _, g := range gpus {
		if g.Model != "NVIDIA H100 SXM5 80GB" || g.Arch != "sm_90" {
			t.Errorf("gpu %d = %q / %q, want the catalog's NVIDIA H100 SXM5 80GB / sm_90", g.Index, g.Model, g.Arch)
		}
		if g.MemoryBytes != 81559<<20 {
			t.Errorf("gpu %d memory = %d; the catalog must not touch what it was not asked to", g.Index, g.MemoryBytes)
		}
	}
}

// The allocatable fallback knows only vendor and count; PCI IDs let the
// catalog fill in what it is.
func TestNodeFingerprint_CatalogFillsTheAllocatableFallback(t *testing.T) {
	node := labelledNode(map[string]string{
		"feature.node.kubernetes.io/pci-1200_1002_75a3.present": "true",
	}, corev1.ResourceList{corev1.ResourceName("amd.com/gpu"): resource.MustParse("8")})
	gpus := gpusFrom(node)
	if len(gpus) != 8 || gpus[0].Vendor != "amd" || gpus[0].Model != "AMD Instinct MI355X" || gpus[0].Arch != "gfx950" {
		t.Fatalf("gpus = %+v, want 8x amd AMD Instinct MI355X gfx950", gpus)
	}
}

// An uncatalogued ID is unknown: the labels stand, and nothing is borrowed
// from a related part.
func TestNodeFingerprint_AnUncataloguedPCIIDChangesNothing(t *testing.T) {
	labels := map[string]string{
		"nvidia.com/gpu.product":                                "NVIDIA H100 NVL",
		"nvidia.com/gpu.family":                                 "hopper",
		"nvidia.com/gpu.count":                                  "2",
		"feature.node.kubernetes.io/pci-0302_10de_2321.present": "true", // H100 NVL: not catalogued
	}
	gpus := gpusFrom(labelledNode(labels, nil))
	if len(gpus) != 2 || gpus[0].Model != "NVIDIA H100 NVL" || gpus[0].Arch != "hopper" {
		t.Fatalf("gpus = %+v, want the labelled values untouched", gpus)
	}
}

// Two different parts from one vendor: which GPU is which cannot be told from
// labels, so neither part is attributed to all of them.
func TestNodeFingerprint_MixedPartsOfOneVendorAreNotAttributed(t *testing.T) {
	labels := map[string]string{
		"nvidia.com/gpu.product":                                "NVIDIA-H100-80GB-HBM3",
		"nvidia.com/gpu.count":                                  "2",
		"feature.node.kubernetes.io/pci-0302_10de_2330.present": "true",
		"feature.node.kubernetes.io/pci-0302_10de_2335.present": "true",
	}
	gpus := gpusFrom(labelledNode(labels, nil))
	if gpus[0].Model != "NVIDIA-H100-80GB-HBM3" {
		t.Errorf("model = %q; a mixed node must keep its labelled model", gpus[0].Model)
	}
}

// The vendor match is by name: an AMD part must not relabel NVIDIA GPUs.
func TestNodeFingerprint_CatalogPartsApplyOnlyToTheirOwnVendor(t *testing.T) {
	labels := map[string]string{
		"nvidia.com/gpu.product":                                "NVIDIA GB10",
		"nvidia.com/gpu.count":                                  "1",
		"feature.node.kubernetes.io/pci-1200_1002_74a1.present": "true",
	}
	gpus := gpusFrom(labelledNode(labels, nil))
	if len(gpus) != 1 || gpus[0].Model != "NVIDIA GB10" {
		t.Fatalf("gpus = %+v; an AMD ID relabelled an NVIDIA GPU", gpus)
	}
}

func TestPCIIDsFromLabels_OnlyUnambiguousNFDLayouts(t *testing.T) {
	for _, tc := range []struct {
		key, value string
		want       *hwcatalog.Key
	}{
		{"feature.node.kubernetes.io/pci-0302_10de_2330.present", "true", &hwcatalog.Key{Vendor: 0x10de, Device: 0x2330}},
		{"feature.node.kubernetes.io/pci-0302_10de_2330_10de_16c1.present", "true", &hwcatalog.Key{Vendor: 0x10de, Device: 0x2330}},
		{"feature.node.kubernetes.io/pci-0302_10de.present", "true", nil},           // NFD's default: no device
		{"feature.node.kubernetes.io/pci-10de_2330.present", "true", nil},           // two fields: ambiguous
		{"feature.node.kubernetes.io/pci-0302_10de_2330_10de.present", "true", nil}, // four fields: ambiguous
		{"feature.node.kubernetes.io/pci-0302_10de_2330.present", "false", nil},
		{"feature.node.kubernetes.io/pci-0302_10de_2330.sriov.capable", "true", nil},
		{"feature.node.kubernetes.io/pci-0302_10de_zzzz.present", "true", nil},
		{"example.com/pci-0302_10de_2330.present", "true", nil}, // not NFD
	} {
		got := pciIDsFromLabels(map[string]string{tc.key: tc.value})
		switch {
		case tc.want == nil && len(got) != 0:
			t.Errorf("%s=%s: read %v, want nothing", tc.key, tc.value, got)
		case tc.want != nil && (len(got) != 1 || got[0] != *tc.want):
			t.Errorf("%s=%s: read %v, want %v", tc.key, tc.value, got, *tc.want)
		}
	}
}

// A label writer chooses a label's domain, and the vendor selects the runner
// image. Where NFD reports the devices' own PCI vendor IDs, a group claiming a
// vendor the node has no accelerator from is not that vendor's hardware.
func TestNodeFingerprint_PCIVendorOutranksALabelDomain(t *testing.T) {
	node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "n", Labels: map[string]string{
		"amd.com/gpu.product": "AMD Instinct MI300X",
		"amd.com/gpu.count":   "8",
		"feature.node.kubernetes.io/pci-0302_10de_2330.present": "true",
	}}}
	gpus := gpusFrom(node)
	if len(gpus) != 8 {
		t.Fatalf("gpus = %d, want 8", len(gpus))
	}
	for _, g := range gpus {
		if g.Vendor != "unknown" {
			t.Fatalf("an amd.com label on a node whose only accelerator is NVIDIA produced vendor %q, want unknown", g.Vendor)
		}
		if g.Model == "NVIDIA H100 SXM5 80GB" {
			t.Fatalf("the NVIDIA catalog part was attributed to a contradicted label group: %+v", g)
		}
	}
	fp := &burninv1alpha1.NodeFingerprint{Status: burninv1alpha1.NodeFingerprintStatus{GPUs: gpus}}
	if got := vendorsOf(fp); len(got) != 0 {
		t.Errorf("vendorsOf = %q, want no vendor: nothing the devices report agrees with the label", got)
	}
}

// A group nothing attributed (NFD-only labels) takes the one vendor the PCI
// IDs name, and a NIC from another vendor does not count as an accelerator.
func TestNodeFingerprint_PCIVendorFillsAnUnattributedGroup(t *testing.T) {
	node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "n", Labels: map[string]string{
		"feature.node.kubernetes.io/gpu.product":                "whatever",
		"feature.node.kubernetes.io/gpu.count":                  "1",
		"feature.node.kubernetes.io/pci-0302_10de_2330.present": "true",
		"feature.node.kubernetes.io/pci-0200_8086_1572.present": "true", // an Intel NIC
	}}}
	gpus := gpusFrom(node)
	if len(gpus) != 1 || gpus[0].Vendor != "nvidia" {
		t.Fatalf("gpus = %+v, want one nvidia GPU", gpus)
	}
}

// A label vendor the devices confirm is left alone, and a node with no PCI
// labels keeps the label-derived vendor exactly as before.
func TestNodeFingerprint_PCIVendorLeavesAConfirmedOrUncheckableVendor(t *testing.T) {
	confirmed := gpusFrom(&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "n", Labels: map[string]string{
		"nvidia.com/gpu.count":                                  "2",
		"feature.node.kubernetes.io/pci-0302_10de_2330.present": "true",
	}}})
	if len(confirmed) != 2 || confirmed[0].Vendor != "nvidia" {
		t.Errorf("confirmed vendor changed: %+v", confirmed)
	}
	unchecked := gpusFrom(&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "n", Labels: map[string]string{
		"amd.com/gpu.count": "2",
	}}})
	if len(unchecked) != 2 || unchecked[0].Vendor != "amd" {
		t.Errorf("with no PCI labels the label vendor must stand: %+v", unchecked)
	}
}
