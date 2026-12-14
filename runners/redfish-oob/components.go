package main

import (
	"io"
	"sort"
	"strings"
)

// Component firmware (#955): the PSU, power-shelf, CPLD and NVSwitch firmware
// a node runs, as manifest keys. Like fingerprint-probe's firmware inventory
// these are LABELS — distinct versions, sorted, comma-joined — and a manifest
// component (pkg/verdict.ApplyManifest) is what gates them; this runner holds
// no expected version.
//
// Where each comes from, most standard first:
//
//	psuFirmwareVersions         PowerSupply.FirmwareVersion on every PRESENT
//	                            supply (PowerSubsystem.PowerSupplies, or the
//	                            deprecated Power.PowerSupplies array)
//	powerShelfFirmwareVersions  PowerDistribution.FirmwareVersion on every
//	                            PowerEquipment/PowerShelves member
//	nvswitchFirmwareVersions    FirmwareInventory entries whose RelatedItem is
//	                            a Switch (…/Switches/…), or whose Id or Name
//	                            names an NVSwitch
//	cpldFirmwareVersions        FirmwareInventory entries whose Id or Name
//	                            names a CPLD
//
// The first two are schema properties (PowerSupply v1, PowerDistribution v1).
// Redfish has no CPLD resource and NVIDIA publishes NVSwitch firmware only
// through the firmware inventory, so those two are read by the names the
// inventory gives: NVIDIA's HGX baseboard lists HGX_FW_NVSwitch_<n> and
// HGX_InfoROM_NVSwitch_<n>, and CPLDs as CPLDMB_0 and CPLDMID_0
// (https://docs.nvidia.com/dgx/dgxh100-fw-update-guide/view-fw-components-packages.html).
// An InfoROM entry is a data image, not the switch's firmware, and is left
// out. A name match is a convention, not a schema: an inventory that names
// these parts differently reports n/a, which a Required gate fails closed,
// and the raw list stays in redfishFirmwareInventory for whoever extends the
// match.
//
// n/a whenever a member of the class could not say: one supply with no
// FirmwareVersion makes the class n/a, because a list of the others would
// certify a supply nobody read.

type componentClass string

const (
	classNVSwitch componentClass = "nvswitch"
	classCPLD     componentClass = "cpld"
)

// classifyFirmware puts one FirmwareInventory entry in a class, or "".
func classifyFirmware(id string, f fwItem) componentClass {
	label := strings.ToLower(id + " " + f.name)
	if strings.Contains(label, "inforom") {
		return ""
	}
	for _, r := range f.related {
		if strings.Contains(r, "/Switches/") {
			return classNVSwitch
		}
	}
	switch {
	case strings.Contains(label, "nvswitch"):
		return classNVSwitch
	case strings.Contains(label, "cpld"):
		return classCPLD
	}
	return ""
}

// emitInventoryComponents prints the two FirmwareInventory-derived classes.
// ok is false when the inventory could not be read (the keys are then
// omitted, as every failed read is); present is false when the service has
// no FirmwareInventory (n/a).
func emitInventoryComponents(w io.Writer, present, ok bool, fw map[string]fwItem) {
	if !present {
		kv(w, "nvswitchFirmwareVersions", "n/a")
		kv(w, "cpldFirmwareVersions", "n/a")
		return
	}
	if !ok {
		return
	}
	byClass := map[componentClass]map[string]string{}
	for id, f := range fw {
		if c := classifyFirmware(id, f); c != "" {
			if byClass[c] == nil {
				byClass[c] = map[string]string{}
			}
			byClass[c][id] = f.version
		}
	}
	kv(w, "nvswitchFirmwareVersions", versionList(byClass[classNVSwitch]))
	kv(w, "cpldFirmwareVersions", versionList(byClass[classCPLD]))
}

// emitResourceFirmware prints psuFirmwareVersions and
// powerShelfFirmwareVersions, folded over the samples: the union of what was
// read. Absent class: n/a. A class no sample read: omitted if any sample
// failed (unknown), n/a if every sample was clean (nothing there).
func emitResourceFirmware(w io.Writer, t *topology, samples []sample) {
	fold := func(key string, present bool, get func(sample) map[string]string) {
		if !present {
			kv(w, key, "n/a")
			return
		}
		union := map[string]string{}
		clean, read := false, false
		missing := false
		for _, s := range samples {
			if len(s.errs) == 0 {
				clean = true
			}
			m := get(s)
			if m == nil {
				continue
			}
			read = true
			for id, v := range m {
				if v == "" {
					missing = true
					continue
				}
				union[id+"\x00"+v] = v
			}
		}
		switch {
		case !read && !clean:
			// Every read failed: unknown, omitted.
		case !read || missing:
			kv(w, key, "n/a")
		default:
			kv(w, key, versionList(union))
		}
	}
	fold("psuFirmwareVersions", len(t.powerSubsys)+len(t.legacyPower)+len(t.shelfPSUs) > 0, func(s sample) map[string]string { return s.psuFirmware })
	fold("powerShelfFirmwareVersions", len(t.powerShelves) > 0, func(s sample) map[string]string { return s.shelfFirmware })
}

// versionList renders the distinct versions of m, sorted and comma-joined, or
// n/a when m is empty or any version is blank.
func versionList(m map[string]string) string {
	if len(m) == 0 {
		return "n/a"
	}
	clean := strings.NewReplacer(",", ";", "=", "-")
	seen := map[string]bool{}
	for _, v := range m {
		v = strings.Join(strings.Fields(v), " ")
		if v == "" {
			return "n/a"
		}
		seen[clean.Replace(v)] = true
	}
	out := make([]string, 0, len(seen))
	for v := range seen {
		out = append(out, v)
	}
	sort.Strings(out)
	return strings.Join(out, ",")
}
