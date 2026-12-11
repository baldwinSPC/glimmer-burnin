package controller

import (
	"strconv"
	"strings"

	burninv1alpha1 "github.com/baldwinSPC/glimmer-burnin/api/v1alpha1"
	"github.com/baldwinSPC/glimmer-burnin/pkg/hwcatalog"
)

// ─── Hardware catalog ─────────────────────────────────────────────────────────
//
// A GPU's model and architecture otherwise come from whatever labelled the
// node, in whatever spelling that publisher uses ("NVIDIA-H100-80GB-HBM3",
// "hopper", "9.0"), or — on the allocatable fallback — not at all. Where the
// node publishes its PCI IDs, pkg/hwcatalog says what the part IS, with a
// source for every value, and that wins over a publisher's spelling.
//
// Still no vendor branch: the catalog is data keyed by numeric PCI IDs, and a
// GPU group is matched to it by the same vendor name the label domain gave it.
//
// Three cases deliberately change NOTHING, so the label-derived values stand:
//   - no PCI IDs on the node (NFD absent, or not configured to label devices);
//   - an ID the catalog does not hold — it is unknown, and the catalog never
//     resolves it from a family or a neighbouring ID;
//   - more than one distinct device ID for one vendor, because then which GPU
//     is which part cannot be told from labels, and attributing one ID's model
//     to every GPU would be a guess.

// nfdDomain publishes Node Feature Discovery's labels.
const nfdDomain = "feature.node.kubernetes.io"

// pciIDsFromLabels reads the PCI vendor:device pairs NFD publishes as
// `feature.node.kubernetes.io/pci-<fields>.present=true`.
//
// NFD joins the configured `sources.pci.deviceLabelFields` with "_" in a fixed
// order — class, vendor, device, subsystem_vendor, subsystem_device — keeping
// only the configured ones (its default is class and vendor, which names no
// device). A reader cannot see the configuration, so only the two layouts that
// are unambiguous are accepted: three fields (class, vendor, device: the form
// NFD's own documentation shows) and all five. Anything else is ignored rather
// than interpreted.
func pciIDsFromLabels(labels map[string]string) []hwcatalog.Key {
	var out []hwcatalog.Key
	for k, v := range labels {
		domain, name := splitLabelKey(k)
		if domain != nfdDomain || v != "true" {
			continue
		}
		fields, ok := strings.CutPrefix(name, "pci-")
		if !ok {
			continue
		}
		fields, ok = strings.CutSuffix(fields, ".present")
		if !ok {
			continue
		}
		parts := strings.Split(fields, "_")
		if len(parts) != 3 && len(parts) != 5 {
			continue
		}
		ids := make([]uint16, len(parts))
		valid := true
		for i, p := range parts {
			n, err := strconv.ParseUint(p, 16, 16)
			if len(p) != 4 || err != nil {
				valid = false
				break
			}
			ids[i] = uint16(n)
		}
		if valid {
			out = append(out, hwcatalog.Key{Vendor: ids[1], Device: ids[2]})
		}
	}
	return out
}

// catalogPartsByVendor resolves the node's PCI IDs to catalog entries, one per
// vendor name, only where that vendor's devices are all ONE catalogued part.
func catalogPartsByVendor(labels map[string]string) map[string]hwcatalog.Entry {
	devices := map[string]map[hwcatalog.Key]bool{}
	for _, k := range pciIDsFromLabels(labels) {
		name := hwcatalog.VendorName(k.Vendor)
		if name == "" {
			continue
		}
		if devices[name] == nil {
			devices[name] = map[hwcatalog.Key]bool{}
		}
		devices[name][k] = true
	}
	out := map[string]hwcatalog.Entry{}
	for vendor, keys := range devices {
		if len(keys) != 1 {
			continue
		}
		for k := range keys {
			if e, ok := hwcatalog.Lookup(k.Vendor, k.Device); ok {
				out[vendor] = e
			}
		}
	}
	return out
}

// applyCatalog overwrites each GPU's model, and its architecture where the
// catalog knows it, from the catalog part its vendor resolved to.
func applyCatalog(gpus []burninv1alpha1.GPUInfo, labels map[string]string) []burninv1alpha1.GPUInfo {
	parts := catalogPartsByVendor(labels)
	if len(parts) == 0 {
		return gpus
	}
	for i := range gpus {
		e, ok := parts[gpus[i].Vendor]
		if !ok {
			continue
		}
		gpus[i].Model = e.Model
		if e.ArchTarget.Known() {
			gpus[i].Arch = e.ArchTarget.Value
		}
	}
	return gpus
}
