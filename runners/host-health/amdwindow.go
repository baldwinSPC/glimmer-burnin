// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package main

import (
	"bufio"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
)

// The AMD side of the window that the NVIDIA path already had (#317): what an
// Xid count means on a node with no NVIDIA hardware, what an APU without a RAS
// block declares, a page-fault storm counter, and per-ring resets from
// debugfs.

// ---------------------------------------------------------------------------
// "this node has no NVIDIA hardware", established rather than assumed
// ---------------------------------------------------------------------------

// nvidiaAbsence reports whether this node POSITIVELY has no NVIDIA GPU and no
// NVIDIA driver, and if so says how that was established.
//
// An Xid is NVIDIA's own fault report. On a node with no NVIDIA part, a count
// of Xids is not a measurement that happened to be 0; there was nothing that
// could have produced one, so the number is `n/a`. The same fact is what lets
// an AMD display-class APU stand as the node's accelerator: #600's rule sets
// such a device aside because, beside another vendor's GPUs, it is not the
// accelerator, and that cannot be the case on a node that has none.
//
// "None seen" is not "none there", so every leg must be positively read:
//
//   - the PCI bus was enumerated, at least one function was found, and EVERY
//     function's vendor file was readable, with none of them NVIDIA's;
//   - /sys/module was listed, and neither the nvidia nor the nvgpu module is
//     loaded (an NVIDIA GPU that is not a PCI function, as on Tegra, still has
//     its driver there);
//   - NVML answered neither sample: nvidia-smi is absent or reports no devices.
//
// Anything short of that returns ok=false, and the callers keep their old
// behaviour: an Xid count of 0 when the scan ran, and #600's set-aside.
func nvidiaAbsence(sysfsRoot string, samples ...gpuSample) (string, bool) {
	if sysfsRoot == "" || len(samples) == 0 {
		return "", false
	}
	for _, s := range samples {
		if s.status != "absent" && s.status != "noDevices" {
			return "", false
		}
	}
	devs, err := filepath.Glob(filepath.Join(sysfsRoot, "bus", "pci", "devices", "*"))
	if err != nil || len(devs) == 0 {
		return "", false
	}
	for _, d := range devs {
		vendor, ok := readSysfsString(filepath.Join(d, "vendor"))
		if !ok || strings.EqualFold(vendor, pciVendorNVIDIA) {
			return "", false
		}
	}
	modules, err := os.ReadDir(filepath.Join(sysfsRoot, "module"))
	if err != nil || len(modules) == 0 {
		return "", false
	}
	for _, m := range modules {
		if m.Name() == "nvidia" || m.Name() == "nvgpu" {
			return "", false
		}
	}
	return fmt.Sprintf("no NVIDIA function among %d PCI devices, no nvidia or nvgpu module loaded, NVML %s",
		len(devs), samples[len(samples)-1].status), true
}

// ---------------------------------------------------------------------------
// APUs: a display-class amdgpu device that is the node's accelerator
// ---------------------------------------------------------------------------

// rasEnableParam is the amdgpu module parameter that turns RAS off. With
// ras_enable=0 the driver never creates ras/ on ANY part, so a missing ras/
// says nothing about the silicon; it is the "ECC switched off" case, not the
// "no ECC" one, and is never declarable.
const rasEnableParam = "ras_enable"

// rasEnabledByDriver reads /sys/module/amdgpu/parameters/ras_enable. ok is
// true only when the file was read and the driver was NOT told to disable RAS
// (the default is -1, auto). An unreadable parameter is not a "yes".
func rasEnabledByDriver(sysfsRoot string) bool {
	v, ok := readSysfsString(filepath.Join(sysfsRoot, "module", amdDriver, "parameters", rasEnableParam))
	if !ok {
		return false
	}
	n, err := strconv.Atoi(v)
	return err == nil && n != 0
}

// promoteAPUs counts the display-class amdgpu devices without ras/ that
// probeAMD set aside as the node's accelerators, on a node already established
// to have no NVIDIA hardware and whose driver did not have RAS turned off.
//
// Such a device is an APU (gfx1151 enumerates this way) or a discrete display
// card, and either way it IS what this node accelerates with, and the driver,
// asked, created no RAS interface for it. That is the positive "this part has no
// RAS" fact amd.go already declares `n/a` for on a non-display part, so eccErrors
// and the row-remap gates now get the declaration, with a reason, instead of
// being omitted. Beside NVIDIA hardware, or with RAS disabled, nothing changes:
// the device stays set aside and the counters stay omitted.
//
// Whether the device is the accelerator is the stamped amdDisplayGPURoleOn,
// the rule fingerprint-probe counts by. ras_enable is this runner's own extra
// condition, and it is about the counters, not the count: with RAS switched off
// a missing ras/ cannot be declared `n/a`, so the device stays out and the
// counters stay omitted, which fails closed.
func promoteAPUs(s amdSample, sysfsRoot string, nvidiaOnBus, nvidiaAbsent bool) amdSample {
	if amdDisplayGPURoleOn(nvidiaOnBus, nvidiaAbsent) != displayGPUAccelerator || s.displayNoRAS == 0 || !rasEnabledByDriver(sysfsRoot) {
		return s
	}
	s.cards += s.displayNoRAS
	s.integrated -= s.displayNoRAS
	s.apusPromoted = s.displayNoRAS
	return s
}

// ---------------------------------------------------------------------------
// page-fault storm, from the classified kernel-log table
// ---------------------------------------------------------------------------

// amdgpuPageFaultClass is pkg/kernsig's class for an amdgpu VM page fault. The
// count is read off the classified tally, so the pattern lives in one table
// (pkg/kernsig, stamped into zz_kernsig.go) and nowhere here.
//
// A single fault is an application bug, which is why the class is Info and
// does not feed amdgpu_fatal_count. A STORM of them during a passive window is
// a part or firmware in trouble, and how many is a storm is policy, so the
// count is gateable (amdgpuPageFaultEvents LessThanOrEqual N) and not gated
// by the runner.
const amdgpuPageFaultClass = "gpu_page_fault"

const keyAMDGPUPageFaultCount = "amdgpu_page_fault_count"

// ---------------------------------------------------------------------------
// debugfs amdgpu_fence_info: per-ring resets over the window
// ---------------------------------------------------------------------------

// keyAMDGPUFenceRingResets is gateable, not gated: debugfs is root-only and
// usually unmounted, so on most nodes the key is absent, and a runner gate on a
// key that is usually absent would change nothing but the documentation.
const keyAMDGPUFenceRingResets = "amdgpu_fence_ring_resets"

// fenceSample is every amdgpu ring's "Last reset" fence value, keyed
// "<dri dir>/<ring>". ok is false when no fence_info file was found or any
// file found could not be read or parsed.
//
// The format is the kernel's, drivers/gpu/drm/amd/amdgpu/amdgpu_fence.c
// amdgpu_debugfs_fence_info_show():
//
//	--- ring %d (%s) ---
//	Last signaled fence          0x%08x
//	Last emitted                 0x%08x
//	...
//	Last reset                   0x%08x    (GFX rings only)
//
// "Last reset" is the fence sequence number at which the CP last reset a VMID
// on that ring, not a count. A ring whose value CHANGED across the window was
// reset during it; that is what this counts.
//
// The neighbouring amdgpu_evict_vram and amdgpu_evict_gtt are deliberately
// never opened: they are debugfs attributes whose READ handler evicts every
// buffer from that memory domain and returns the call's status, not a counter.
// Reading them would perturb the node under test and still measure nothing,
// so there is no eviction delta here and nothing is emitted for one.
type fenceSample struct {
	lastReset map[string]string
	ok        bool
}

// probeFenceInfo reads <sysfsRoot>/kernel/debug/dri/*/amdgpu_fence_info.
func probeFenceInfo(sysfsRoot string) fenceSample {
	files, _ := filepath.Glob(filepath.Join(sysfsRoot, "kernel", "debug", "dri", "*", "amdgpu_fence_info"))
	if len(files) == 0 {
		return fenceSample{}
	}
	sort.Strings(files)
	s := fenceSample{lastReset: map[string]string{}, ok: true}
	// One device can appear under more than one dri directory (a minor index
	// and a symlinked alias). Counting it twice would double every reset.
	seen := map[string]bool{}
	for _, f := range files {
		real, err := filepath.EvalSymlinks(filepath.Dir(f))
		if err != nil {
			return fenceSample{}
		}
		if seen[real] {
			continue
		}
		seen[real] = true
		rings, ok := readFenceInfo(f)
		if !ok {
			return fenceSample{}
		}
		dev := filepath.Base(filepath.Dir(f))
		for ring, v := range rings {
			s.lastReset[dev+"/"+ring] = v
		}
	}
	return s
}

// readFenceInfo returns each ring's "Last reset" value. A file with ring
// headers and no "Last reset" line at all is fine (no GFX ring); a file with
// no ring header is not a format this runner understands.
func readFenceInfo(path string) (map[string]string, bool) {
	fh, err := os.Open(path)
	if err != nil {
		return nil, false
	}
	defer func() { _ = fh.Close() }()
	rings := map[string]string{}
	ring, headers := "", 0
	sc := bufio.NewScanner(fh)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if strings.HasPrefix(line, "--- ring ") && strings.HasSuffix(line, " ---") {
			// "--- ring 0 (gfx_0.0.0) ---": the name is what survives a reorder.
			inner := strings.TrimSuffix(strings.TrimPrefix(line, "--- ring "), " ---")
			if i, j := strings.Index(inner, "("), strings.LastIndex(inner, ")"); i >= 0 && j > i {
				ring = inner[i+1 : j]
			} else {
				ring = inner
			}
			headers++
			continue
		}
		if ring == "" {
			continue
		}
		if rest, found := strings.CutPrefix(line, "Last reset"); found {
			v := strings.TrimSpace(rest)
			if _, err := strconv.ParseUint(strings.TrimPrefix(v, "0x"), 16, 32); err != nil {
				return nil, false
			}
			rings[ring] = v
		}
	}
	if sc.Err() != nil || headers == 0 {
		return nil, false
	}
	return rings, true
}

// emitFenceInfo writes the ring-reset delta, only when both samples read and
// saw the same, non-empty set of rings carrying a "Last reset" field.
// Unreadable, unmounted, reshaped, or no such ring is omitted, never 0.
func emitFenceInfo(out *emitter, before, after fenceSample) {
	if !before.ok || !after.ok || len(after.lastReset) == 0 || len(before.lastReset) != len(after.lastReset) {
		return
	}
	var reset []string
	for ring, v := range after.lastReset {
		b, ok := before.lastReset[ring]
		if !ok {
			return
		}
		if b != v {
			reset = append(reset, ring)
		}
	}
	sort.Strings(reset)
	out.setInt("amdgpu_fence_rings", int64(len(after.lastReset)))
	out.setInt(keyAMDGPUFenceRingResets, int64(len(reset)))
	if len(reset) > 0 {
		out.set("amdgpu_fence_reset_rings", strings.Join(reset, ","))
	}
}
