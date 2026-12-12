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
	for _, d := range pciDevicesFromLabels(labels) {
		out = append(out, d.key)
	}
	return out
}

// pciDevice is one NFD PCI label: the device's class and its vendor:device.
type pciDevice struct {
	class uint16
	key   hwcatalog.Key
}

// pciDevicesFromLabels is pciIDsFromLabels keeping the PCI class, which says
// whether a device is an accelerator at all.
func pciDevicesFromLabels(labels map[string]string) []pciDevice {
	var out []pciDevice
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
			out = append(out, pciDevice{class: ids[0], key: hwcatalog.Key{Vendor: ids[1], Device: ids[2]}})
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

// ─── Vendor: what the devices report outranks a label's domain ───────────────
//
// A GPU group's vendor otherwise comes from the DNS domain of the labels (or
// extended resource) that described it, and whoever writes a node label picks
// that domain. The vendor selects the runner image. NFD's PCI labels are read
// by nfd-worker from the devices' own sysfs vendor IDs — a probe, not a
// publisher's claim — so where they are present they decide the vendor:
//
//   - a group whose label vendor has NO accelerator-class PCI device on the
//     node is not that vendor's hardware, and becomes "unknown";
//   - a group with no vendor (described only by NFD or this project's own
//     labels), or "unknown", takes the vendor the PCI IDs name — but only when
//     they name exactly one, because otherwise which group is whose cannot be
//     told.
//
// With no accelerator-class PCI labels nothing changes: the label-derived
// vendor stands, as before.

// acceleratorPCIClasses are the PCI class codes (base class + subclass) of
// devices this operator tests: VGA and 3D display controllers, and processing
// accelerators. A NIC or a storage controller from the same vendor ID (Intel
// makes both) must not make the node look like it has that vendor's GPU.
var acceleratorPCIClasses = map[uint16]bool{
	0x0300: true, // display controller, VGA
	0x0302: true, // display controller, 3D
	0x0380: true, // display controller, other
	0x1200: true, // processing accelerator
}

// pciAcceleratorVendors is the set of vendor names of the node's
// accelerator-class PCI devices, as NFD reported them.
func pciAcceleratorVendors(labels map[string]string) map[string]bool {
	out := map[string]bool{}
	for _, d := range pciDevicesFromLabels(labels) {
		if !acceleratorPCIClasses[d.class] {
			continue
		}
		if name := hwcatalog.VendorName(d.key.Vendor); name != "" {
			out[name] = true
		}
	}
	return out
}

// applyPCIVendors corrects each GPU's vendor from the node's PCI IDs.
func applyPCIVendors(gpus []burninv1alpha1.GPUInfo, labels map[string]string) []burninv1alpha1.GPUInfo {
	present := pciAcceleratorVendors(labels)
	if len(present) == 0 {
		return gpus
	}
	only := ""
	if len(present) == 1 {
		for v := range present {
			only = v
		}
	}
	for i := range gpus {
		switch {
		case present[gpus[i].Vendor]:
		case (gpus[i].Vendor == "" || gpus[i].Vendor == unknownVendor) && only != "":
			gpus[i].Vendor = only
		default:
			gpus[i].Vendor = unknownVendor
		}
	}
	return gpus
}

// unknownVendor is the vendor of an accelerator no device-reported fact
// attributes. vendorsOf leaves it out of the node's vendors.
const unknownVendor = "unknown"
