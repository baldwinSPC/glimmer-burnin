// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package main

import (
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// The PCI reading, deliberately a SECOND implementation of what
// pkg/hostinfo.accelerators does — and the reason is the image build, not a
// preference.
//
// Every runner image builds a throwaway module: `COPY *.go` from a context of
// this directory, `go mod init`, `GOPROXY=off`. A runner's non-test sources are
// therefore standard-library-only by construction and cannot import a repo
// package. See issue #250 for the three ways out and why this one was taken:
// the alternative was making one runner build from the repository root, which
// would make it different from the other thirteen in how it is built.
//
// What keeps the two honest is probe_conformance_test.go, which runs BOTH over
// the same fixture tree and fails if they disagree about a single field. A test
// file may import the repo — the image build deletes *_test.go before compiling
// — so the guard costs the shipped image nothing.
//
// KEEP THIS SUBSET SMALL. It mirrors accelerators() and nothing else: no OS, no
// kernel, no memory, no NICs. hostinfo is 378 lines and most of it is not what
// a runner needs; copying all of it would be a fork rather than a subset.

// acceleratorClasses are the PCI class prefixes that mean "accelerator"
// WITHOUT further questions being asked.
//
// 0x0302 is a 3D controller and 0x1200 is a processing accelerator. VGA
// (0x0300) is deliberately absent HERE, and is handled separately below: a
// display adapter is not what this operator measures, and on a node with an
// onboard VGA it would otherwise be reported as an accelerator the fleet does
// not have.
var acceleratorClasses = []string{"0x0302", "0x1200"}

// displayClass is the VGA-compatible-controller prefix.
//
// THIS IS NOT A SYNONYM FOR "NOT AN ACCELERATOR", which is what this runner
// used to assume, and it cost a fleet a false verdict. A GB10 presents as
// 0x030000 — measured, device 0x2e12, driver nvidia — so excluding VGA
// outright reported acceleratorCount=0 on a node compute-smoke measured at
// 104 TFLOPS in the same run, and the sample's own threshold turned that into
// a FAIL, which is never retried (#380).
//
// The discriminator is not the class and not the vendor: it is whether the
// device exposes a DRM RENDER NODE. See hasRenderNode.
const displayClass = "0x0300"

// otherDisplayClass is 0x0380, "other display controller". Some parts present
// there instead of as 0x0300 or 0x0302, and a prefix list that stops at the two
// documented classes undercounts them. It takes exactly the VGA path: it counts
// with a render node, is unmeasurable from a known accelerator vendor without
// one, and is ignored otherwise.
const otherDisplayClass = "0x0380"

// isDisplay reports whether a PCI class is a display controller this scan has
// to classify further.
func isDisplay(class string) bool {
	c := strings.ToLower(class)
	return strings.HasPrefix(c, displayClass) || strings.HasPrefix(c, otherDisplayClass)
}

// pciVendors resolves the IDs this project has names for — held to
// pkg/contract.AcceleratorVendors and to pkg/hostinfo's own copy by
// pci_vendors_test.go (a _test.go file, since this package's non-test
// sources cannot import the repo; see the header comment above).
var pciVendors = map[string]string{
	"0x10de": "nvidia",
	"0x1002": "amd",
	"0x8086": "intel",
	"0x1e52": "tenstorrent",
	"0x1da3": "habana",
}

// knownAcceleratorIDs are PCI vendor:device pairs known to be compute
// accelerators, matched whatever class the device presents as and whether or not
// a DRM render node exists. They settle the one case class codes cannot: a
// catalogued part presenting as display class with no driver bound is counted
// rather than reported unmeasurable.
//
// A SMALL HAND-KEPT SUBSET, deliberately. It should fold into pkg/hwcatalog
// (which keys parts by the same vendor and device IDs) once that package
// lands; until then an ID missing here only means the class rules decide, as
// they did before. Every entry was checked on 2026-12-11 against the PCI ID
// Repository (https://pci-ids.ucw.cz/v2.2/pci.ids), whose names are noted
// below; 0x2e12 was also measured on a GB10. None but that one has been seen on
// hardware here.
var knownAcceleratorIDs = map[string]string{
	"0x10de:0x2e12": "NVIDIA GB10",                   // pci.ids: GB20B [GB10]
	"0x10de:0x2330": "NVIDIA H100 SXM",               // pci.ids: GH100 [H100 SXM5 80GB]
	"0x10de:0x2331": "NVIDIA H100 PCIe",              // pci.ids: GH100 [H100 PCIe]
	"0x10de:0x2335": "NVIDIA H200 SXM",               // pci.ids: GH100 [H200 SXM 141GB]
	"0x10de:0x2901": "NVIDIA B200",                   // pci.ids: GB100 [B200]
	"0x10de:0x2bb1": "NVIDIA RTX PRO 6000 Blackwell", // pci.ids: GB202GL [RTX PRO 6000 Blackwell Workstation Edition]
	"0x1002:0x74a1": "AMD Instinct MI300X",           // pci.ids: Aqua Vanjaram [Instinct MI300X]
	"0x1002:0x74a5": "AMD Instinct MI325X",           // pci.ids: Aqua Vanjaram [Instinct MI325X]
	"0x1002:0x75a3": "AMD Instinct MI355X",           // pci.ids: Aqua Vanjaram [Instinct MI355X]
	"0x1002:0x1586": "AMD Strix Halo (gfx1151)",      // pci.ids: Strix Halo [Radeon Graphics ...]
}

func knownAcceleratorDevice(vendorID, deviceID string) bool {
	_, ok := knownAcceleratorIDs[strings.ToLower(vendorID)+":"+strings.ToLower(deviceID)]
	return ok
}

// hasRenderNode reports whether a PCI device exposes a DRM render node.
//
// This is the question "can this thing COMPUTE?", asked of the kernel rather
// than inferred from a class code or a vendor table.
//
// A DRM driver only gets a renderD* node when it declares DRIVER_RENDER. A
// display-only controller — the ASPEED or Matrox VGA on a server baseboard —
// exposes drm/card* and no render node, which is exactly the false positive
// the old VGA exclusion was protecting against. An accelerator exposes both.
//
// Measured on a GB10 (2026-08-17): 000f:01:00.0, class 0x030000, driver nvidia,
// drm/ containing card0 AND renderD128 — and it was the only PCI device on the
// node with a drm/ directory at all.
//
// Deliberately NOT a vendor allowlist and NOT a driver allowlist. Both work on
// today's evidence and both are lists somebody has to maintain, which is the
// shape this project keeps out of the reconciler: adding support for a vendor
// should mean adding a runner, not adding a name to a table here.
func hasRenderNode(deviceDir string) bool {
	entries, err := os.ReadDir(filepath.Join(deviceDir, "drm"))
	if err != nil {
		return false
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), "renderD") {
			return true
		}
	}
	return false
}

// device is one accelerator as the hardware describes itself.
type device struct {
	PCIAddress string
	Vendor     string
	VendorID   string
	DeviceID   string
	Class      string
	Driver     string
}

// scanPCI reads the accelerators under a sysfs root.
//
// This is the whole point of the runner: PCI IDs are what the hardware says
// about itself, readable on a node with no device plugin, no NFD and no labels
// at all — the case where both the label derivation and the allocatable
// fallback have nothing to work from.
// scanResult is what one pass over sysfs established.
//
// Ambiguous is the honest half. A device that is DISPLAY class, from a vendor
// this project knows makes accelerators, with NO render node, cannot be
// classified from sysfs alone: it is either a display adapter (not an
// accelerator, count it out) or an accelerator whose driver never bound (an
// accelerator, count it in). Reporting either answer would be a guess, so the
// caller reports the COUNT as unmeasurable instead. Absence is not a
// declaration, and neither is presence.
type scanResult struct {
	Devices   []device
	Ambiguous []device
	// SetAside are AMD display GPUs with no RAS block beside NVIDIA GPUs:
	// integrated GPUs, not accelerators (amdDisplayGPURoleOn, zz_runnerlib.go).
	// Evidence only.
	SetAside []device
}

func scanPCI(sysfsRoot string) []device { return scan(sysfsRoot).Devices }

func scan(sysfsRoot string) scanResult {
	base := filepath.Join(sysfsRoot, "bus", "pci", "devices")
	entries, err := os.ReadDir(base)
	if err != nil {
		// Absent sysfs is an OMISSION, not zero devices. The caller reports it
		// as such: "this node has no accelerators" and "I could not look" are
		// different claims, and only one of them is safe to certify against.
		return scanResult{}
	}

	nvidiaOnBus, nvidiaAbsent := nvidiaEvidence(sysfsRoot, base, entries)
	var out, ambiguous, setAside []device
	for _, e := range entries {
		dir := filepath.Join(base, e.Name())
		class := readTrimmed(filepath.Join(dir, "class"))
		vendorID := readTrimmed(filepath.Join(dir, "vendor"))

		deviceID := readTrimmed(filepath.Join(dir, "device"))
		accel := isAccelerator(class) || knownAcceleratorDevice(vendorID, deviceID)
		display := isDisplay(class)
		render := display && hasRenderNode(dir)
		apuShape := display && amdDisplayGPUShape(class, driverOf(dir), hasRAS(dir))

		switch {
		case accel:
			// An unambiguous accelerator class. No further question.
		case apuShape:
			// An AMD display GPU with no RAS block: an integrated GPU beside
			// the node's accelerators, or an APU that is one. The shared rule
			// decides, the same one host-health's counters use.
			switch amdDisplayGPURoleOn(nvidiaOnBus, nvidiaAbsent) {
			case displayGPUAccelerator:
			case displayGPUBesideNVIDIA:
				setAside = append(setAside, device{
					PCIAddress: e.Name(), VendorID: vendorID, Class: class, DeviceID: deviceID, Driver: driverOf(dir),
				})
				continue
			default:
				ambiguous = append(ambiguous, device{
					PCIAddress: e.Name(), VendorID: vendorID, Class: class, DeviceID: deviceID, Driver: driverOf(dir),
				})
				continue
			}
		case render:
			// Display class WITH a render node: it computes, so it counts.
		case display && knownAcceleratorVendor(vendorID):
			// Display class, no render node, from a vendor that makes
			// accelerators. Unclassifiable from sysfs — recorded, not guessed.
			ambiguous = append(ambiguous, device{
				PCIAddress: e.Name(), VendorID: vendorID, Class: class,
				DeviceID: readTrimmed(filepath.Join(dir, "device")), Driver: driverOf(dir),
			})
			continue
		default:
			continue
		}
		d := device{
			PCIAddress: e.Name(),
			VendorID:   vendorID,
			DeviceID:   readTrimmed(filepath.Join(dir, "device")),
			Class:      class,
			Driver:     driverOf(dir),
		}
		if name, ok := pciVendors[strings.ToLower(vendorID)]; ok {
			d.Vendor = name
		} else {
			// The hex ID is true; "unknown" is not. A vendor this project has
			// never heard of is still a fact about the node, and recording the
			// raw ID is what lets someone look it up.
			d.Vendor = vendorID
		}
		out = append(out, d)
	}

	// Sorted by slot, so two reads of an unchanged node produce an identical
	// result and a diff between runs means the hardware moved.
	sort.Slice(out, func(i, j int) bool { return out[i].PCIAddress < out[j].PCIAddress })
	sort.Slice(ambiguous, func(i, j int) bool { return ambiguous[i].PCIAddress < ambiguous[j].PCIAddress })
	sort.Slice(setAside, func(i, j int) bool { return setAside[i].PCIAddress < setAside[j].PCIAddress })
	return scanResult{Devices: out, Ambiguous: ambiguous, SetAside: setAside}
}

// hasRAS reports whether an amdgpu device exposes the driver's ras/ directory.
func hasRAS(deviceDir string) bool {
	info, err := os.Stat(filepath.Join(deviceDir, "ras"))
	return err == nil && info.IsDir()
}

// nvidiaEvidence is the input to amdDisplayGPURoleOn, read from sysfs alone.
// onBus: an NVIDIA function of class 0x0300 or 0x0302 is on the PCI bus.
// absent: every PCI function's vendor file was read and none is NVIDIA's, and
// /sys/module was listed with neither nvidia nor nvgpu loaded (an NVIDIA GPU
// that is not a PCI function, as on Tegra, still loads its driver). "None seen"
// is not "none there", so anything unread leaves absent false.
func nvidiaEvidence(sysfsRoot, base string, entries []os.DirEntry) (onBus, absent bool) {
	absent = len(entries) > 0
	for _, e := range entries {
		dir := filepath.Join(base, e.Name())
		vendor := strings.ToLower(readTrimmed(filepath.Join(dir, "vendor")))
		if vendor == "" {
			absent = false
			continue
		}
		if vendor != "0x10de" {
			continue
		}
		absent = false
		class := strings.ToLower(readTrimmed(filepath.Join(dir, "class")))
		if strings.HasPrefix(class, "0x0300") || strings.HasPrefix(class, "0x0302") {
			onBus = true
		}
	}
	modules, err := os.ReadDir(filepath.Join(sysfsRoot, "module"))
	if err != nil || len(modules) == 0 {
		return onBus, false
	}
	for _, m := range modules {
		if m.Name() == "nvidia" || m.Name() == "nvgpu" {
			return onBus, false
		}
	}
	return onBus, absent
}

// knownAcceleratorVendor reports whether this project has a NAME for the vendor.
//
// Used ONLY to decide whether an unclassifiable display device is worth
// reporting as ambiguous — never to decide that something IS an accelerator.
// That distinction is the whole reason a vendor table is tolerable here: a
// vendor nobody has heard of making a display adapter is not a fleet's problem,
// while an NVIDIA display-class device with no render node is exactly the case
// that should stop the runner asserting a number.
func knownAcceleratorVendor(vendorID string) bool {
	_, ok := pciVendors[strings.ToLower(vendorID)]
	return ok
}

// isAccelerator matches a PCI class against the accelerator prefixes.
//
// The class file is "0x030200" — class, subclass, then programming interface —
// so the comparison is on the prefix.
func isAccelerator(class string) bool {
	c := strings.ToLower(class)
	for _, want := range acceleratorClasses {
		if strings.HasPrefix(c, want) {
			return true
		}
	}
	return false
}

// driverOf resolves the bound kernel module from the driver symlink.
//
// Empty when nothing is bound, which is a real and interesting state: a device
// the kernel can see but no driver claims is exactly the shape of a node whose
// device plugin never came up, and it is the reason this runner exists.
func driverOf(deviceDir string) string {
	target, err := os.Readlink(filepath.Join(deviceDir, "driver"))
	if err != nil {
		return ""
	}
	return filepath.Base(target)
}

func readTrimmed(path string) string {
	b, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}

// hcaClasses are the PCI classes an RDMA adapter presents as.
//
// 0x0207 is the InfiniBand controller class and is unambiguous. A ConnectX in
// Ethernet (RoCE) mode presents as 0x0200 instead, and 0x0200 is every NIC on
// the bus, so it only counts for a vendor whose 0x0200 devices are HCAs —
// today Mellanox/NVIDIA. A vendor whose plain NICs also do RDMA is left out
// rather than guessed at: an undercount is a gate that fails closed, an
// overcount certifies a fabric that is not there.
const infinibandClass = "0x0207"

const ethernetClass = "0x0200"

var ethernetHCAVendors = map[string]bool{"0x15b3": true}

// scanHCAs lists the RDMA adapters under a sysfs root, found by class and
// vendor and never by whether a driver bound, so a card the driver dropped is
// still on the list.
func scanHCAs(sysfsRoot string) []device {
	base := filepath.Join(sysfsRoot, "bus", "pci", "devices")
	entries, err := os.ReadDir(base)
	if err != nil {
		return nil
	}
	var out []device
	for _, e := range entries {
		dir := filepath.Join(base, e.Name())
		class := strings.ToLower(readTrimmed(filepath.Join(dir, "class")))
		vendorID := strings.ToLower(readTrimmed(filepath.Join(dir, "vendor")))
		if !strings.HasPrefix(class, infinibandClass) &&
			!(strings.HasPrefix(class, ethernetClass) && ethernetHCAVendors[vendorID]) {
			continue
		}
		out = append(out, device{
			PCIAddress: e.Name(), VendorID: vendorID, Class: class,
			DeviceID: readTrimmed(filepath.Join(dir, "device")), Driver: driverOf(dir),
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].PCIAddress < out[j].PCIAddress })
	return out
}

// driverBoundAddresses lists the PCI addresses the vendor accelerator drivers
// themselves say they are bound to, read from /sys/bus/pci/drivers/<driver>/.
// It is the driver's own device list, independent of this scan's class rules.
func driverBoundAddresses(sysfsRoot string) []string {
	var out []string
	for _, drv := range []string{"nvidia", "amdgpu"} {
		entries, err := os.ReadDir(filepath.Join(sysfsRoot, "bus", "pci", "drivers", drv))
		if err != nil {
			continue
		}
		for _, e := range entries {
			// Device bindings are named by PCI address ("0000:01:00.0");
			// bind, unbind, module and uevent are not.
			if strings.Count(e.Name(), ":") >= 2 && strings.Contains(e.Name(), ".") {
				out = append(out, e.Name())
			}
		}
	}
	sort.Strings(out)
	return out
}

// uncountedDriverDevices are addresses a vendor driver is bound to that the scan
// did not count as accelerators. NVSwitches also bind the NVIDIA driver, so this
// is evidence for a person to read, never a reason to change the count.
func uncountedDriverDevices(bound []string, counted []device) []string {
	have := map[string]bool{}
	for _, d := range counted {
		have[d.PCIAddress] = true
	}
	var out []string
	for _, a := range bound {
		if !have[a] {
			out = append(out, a)
		}
	}
	return out
}
