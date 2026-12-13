// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

// Command fingerprint-probe reports what the hardware says about itself.
//
// Every other way this operator learns a node's identity depends on something
// else having described it: the NodeFingerprint derives a vendor from the DNS
// domain of labels a device plugin wrote, and falls back to the domain of the
// node's extended resources. Both are excellent, and both are silent on a node
// with no plugin, no NFD and no labels — where the node simply looks like it
// has no accelerator at all.
//
// PCI IDs are ground truth in a way labels are not: they are what the device
// reports, over a bus, with no software having chosen to describe it. This
// runner reads them and puts them in the result, so the evidence travels the
// ordinary channel into envelopes and reports.
//
// THE RUNNER ITSELF NEVER FAILS A NODE: it passes whenever it could look and
// errors when it could not. It never skips: every node has a PCI bus, so
// nothing it can observe is evidence that the probe does not apply. A verdict, if a profile wants one, comes from a
// threshold — see the note at the bottom of this file for why a count may be
// gated and an identity string may not.
//
// Contract:
//
//	exit 0                                     the hardware was read
//	exit 3  FINGERPRINT_PROBE_ERROR: <reason>  the sysfs mount, or the PCI bus under it, is unreadable
//
// There is deliberately no exit 1: this runner reads, it does not judge. See the
// note at the bottom of this file for what may and may not be gated on.
package main

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
)

const (
	exitPass  = 0
	exitError = 3
)

// defaultSysfs is where the host's sysfs is expected to be mounted.
//
// The BurnInTest declares the mount through spec.runner.hostPaths and nothing
// else — a test that declares nothing gets a pod with no volumes at all — so
// this is the path the sample mounts it at, not a path this runner can conjure.
const defaultSysfs = "/host/sys"

func main() { os.Exit(run()) }

func fin(code int, format string, args ...any) int {
	msg := fmt.Sprintf(format, args...)
	if code == exitError {
		fmt.Printf("FINGERPRINT_PROBE_ERROR: %s\n", sanitize(msg))
	}
	logf("%s", msg)
	return code
}

func run() int {
	sysfs := strings.TrimSpace(os.Getenv("FINGERPRINT_PROBE_SYSFS"))
	if sysfs == "" {
		sysfs = defaultSysfs
	}

	if _, err := os.Stat(sysfs); err != nil {
		// An ERROR, never a Skip: the runner was not given the mount it needs,
		// so it did not look. That is not evidence the probe does not apply —
		// every node has a PCI bus — and a Skip would settle the node as one
		// acceptance does not cover. Reporting zero accelerators would be worse
		// still: a fabricated measurement of exactly the kind that certifies a
		// fleet nobody examined.
		return fin(exitError, "%s is not readable (%v) — this runner needs the host's sysfs mounted "+
			"read-only through spec.runner.hostPaths, and reports nothing rather than guessing without it",
			sysfs, err)
	}
	// The mount exists but the PCI bus under it cannot be listed: a mount of the
	// wrong directory, or a permission problem. scan() treats that as an
	// omission, and acceleratorCount below is ALWAYS emitted, so continuing
	// would print acceleratorCount=0 for a bus nobody read.
	if _, err := os.ReadDir(filepath.Join(sysfs, "bus", "pci", "devices")); err != nil {
		return fin(exitError, "the PCI bus under %s cannot be listed (%v) — is the host's /sys mounted there? "+
			"Reporting nothing rather than zero accelerators", sysfs, err)
	}

	// The root being mounted is not the same as being able to count. A tree
	// with no readable bus/pci/devices is "could not look", and counting zero
	// accelerators from it would certify a node nobody examined. The host is
	// unjudged: an Error, before any count is printed.
	if _, err := os.ReadDir(filepath.Join(sysfs, "bus", "pci", "devices")); err != nil {
		return fin(exitError, "%s is mounted but its PCI device list is not readable (%v), so no "+
			"device count can be taken", sysfs, err)
	}

	res := scan(sysfs)
	report(res)
	reportModes(sysfs, res.Devices)
	reportHost(scanHost(sysfs))
	metric("hcaCount", strconv.Itoa(len(scanHCAs(sysfs))))

	// The vendor driver's own device list, as a cross-check on the class and ID
	// rules. Evidence only: see uncountedDriverDevices.
	bound := driverBoundAddresses(sysfs)
	if len(bound) > 0 {
		metric("driverBoundDeviceCount", strconv.Itoa(len(bound)))
		if extra := uncountedDriverDevices(bound, res.Devices); len(extra) > 0 {
			logf("fingerprint-probe: the vendor driver is bound to %d device(s) this scan did not count as "+
				"accelerators (%s) — NVSwitch, or a part the class and ID rules miss", len(extra), strings.Join(extra, ", "))
		}
	}
	reportPlatform(sysfs, res.Devices)
	reportLinks(sysfs)
	reportPhyAndCabling(sysfs)
	reportFirmware(sysfs, res.Devices)

	for _, d := range res.SetAside {
		logf("fingerprint-probe: %s (vendor %s, device %s, class %s) is an AMD display GPU with no RAS block "+
			"beside NVIDIA GPUs — an integrated GPU, not counted as an accelerator", d.PCIAddress, d.VendorID, d.DeviceID, d.Class)
	}
	if len(res.Ambiguous) > 0 {
		logf("fingerprint-probe: %d accelerator(s) under %s, and %d display-class device(s) "+
			"from an accelerator vendor with no DRM render node — the count is UNMEASURABLE",
			len(res.Devices), sysfs, len(res.Ambiguous))
		return exitPass
	}
	logf("fingerprint-probe: %d accelerator(s) under %s", len(res.Devices), sysfs)
	return exitPass
}

// report turns the devices into metrics.
//
// Aggregated into a handful of label-valued metrics rather than one per device,
// because the metric registry is a flat namespace of CANONICAL names: a
// per-device key would have to be synthesised (`pciVendorId0`, `pciVendorId1`)
// and no threshold could ever be written against a name that depends on how
// many cards a node happens to hold.
//
// The joined forms are stable — scanPCI sorts by slot — so two reads of an
// unchanged node produce identical strings and a diff means the hardware moved.
func report(res scanResult) {
	devices := res.Devices

	// Emitted as the reserved unmeasurable value when the node holds a
	// display-class device from an accelerator vendor with no render node.
	//
	// That device is either a display adapter or an accelerator whose driver
	// never bound, and sysfs cannot say which. Emitting a NUMBER would pick one
	// silently: too low if it was an accelerator, too high if it was not. `n/a`
	// puts it in Result.Unmeasurable instead, so a threshold with the default
	// Required applicability still FAILS CLOSED rather than certifying a guess,
	// and one marked RequiredIfMeasurable is honestly not evaluated.
	if len(res.Ambiguous) > 0 {
		metric("acceleratorCount", "n/a")
		var parts []string
		for _, d := range res.Ambiguous {
			parts = append(parts, fmt.Sprintf("%s (vendor %s, device %s, class %s, driver %q)",
				d.PCIAddress, d.VendorID, d.DeviceID, d.Class, d.Driver))
		}
		metric("acceleratorCountDetail", "display-class device(s) from an accelerator vendor "+
			"that sysfs alone cannot classify: "+
			strings.Join(parts, "; ")+". With no DRM render node it is either a display adapter or an "+
			"accelerator whose driver did not bind; check that the vendor driver is loaded. An amdgpu "+
			"device with no RAS block is an integrated GPU beside NVIDIA GPUs and the accelerator on a node "+
			"with none, and NVIDIA was neither seen on the PCI bus nor ruled out (nvidia or nvgpu module "+
			"loaded, or /sys/module unreadable)")
	} else {
		// Always emitted, including zero. Unlike the identity strings, a count
		// of zero IS a measurement here: the runner reached sysfs, found no
		// accelerator and nothing it could not classify, which is a true and
		// useful thing to say about a CPU-only node. The skip path above is
		// what covers "could not look".
		metric("acceleratorCount", strconv.Itoa(len(devices)))
	}
	if len(devices) == 0 {
		return
	}

	var addresses, vendorIDs, deviceIDs, drivers []string
	vendorSet := map[string]bool{}
	for _, d := range devices {
		addresses = append(addresses, d.PCIAddress)
		vendorIDs = append(vendorIDs, d.VendorID)
		deviceIDs = append(deviceIDs, d.DeviceID)
		vendorSet[d.Vendor] = true
		if d.Driver != "" {
			drivers = append(drivers, d.Driver)
		}
	}

	metric("pciAddresses", strings.Join(addresses, ","))
	metric("pciVendorIds", strings.Join(vendorIDs, ","))
	metric("pciDeviceIds", strings.Join(deviceIDs, ","))

	// What the hardware catalog says each device is, in the same order. An ID
	// the catalog does not hold is reported as "unknown" in its position —
	// never resolved from a family or a neighbouring ID — and named in the
	// log so the gap is visible rather than silently absent.
	models, archs, uncatalogued := describe(devices)
	metric("acceleratorModels", strings.Join(models, ","))
	metric("acceleratorArchTargets", strings.Join(archs, ","))
	if len(uncatalogued) > 0 {
		logf("fingerprint-probe: PCI ID(s) not in the hardware catalog, reported as unknown: %s",
			strings.Join(uncatalogued, ","))
	}
	metric("acceleratorVendors", strings.Join(sortedKeys(vendorSet), ","))

	// OMITTED when nothing is bound, rather than reported as an empty string.
	// A device with no driver is the shape of a node whose plugin never came up
	// — one of the cases this runner exists to make visible — and an empty
	// value would read as "there is no driver information" rather than "the
	// kernel has bound nothing to this card".
	if len(drivers) > 0 {
		metric("acceleratorDrivers", strings.Join(drivers, ","))
	} else {
		logf("fingerprint-probe: no kernel driver is bound to any accelerator on this node")
	}
}

func sortedKeys(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// Why there is no exit 1.
//
// This runner does not judge. It reads an identity and reports it, and the
// verdict — if a profile wants one — comes from a THRESHOLD, which is the only
// place in this system that turns a number into an acceptance.
//
// That distinction matters for what may be gated. `acceleratorCount` is a
// legitimate acceptance gate: a node that should hold eight cards and reports
// seven has lost one, and that is a hardware fault worth failing. The identity
// STRINGS are not: `acceleratorVendors Equal nvidia` would fail an AMD node for
// being AMD, and it would read as a hardware verdict. pkg/contract marks them
// Evidence so the threshold linter says so at authoring time, and
// fleet-composition rules stay in a node selector — where they are a targeting
// decision rather than an accusation.
