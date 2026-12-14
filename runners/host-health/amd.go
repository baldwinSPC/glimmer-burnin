// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package main

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
)

// AMD RAS counters, read from sysfs.
//
// host-health is the most portable runner in the suite — standard-library Go,
// no vendor SDK — and on an AMD node it was also the emptiest. The kernel-log
// scanner already carried an `amdgpu.*(gpu reset|ras)` pattern, but that feeds
// kernel_hw_errors, which is EVIDENCE and never a gate. The runner ran, and it
// barely measured: no ECC counters, no RAS counters, nothing gated.
//
// amdgpu exposes RAS through sysfs at
// /sys/class/drm/card*/device/ras/<block>_err_count, each file holding
//
//	ue: 0
//	ce: 0
//
// (plus "de: N" on the UMC block), which needs no privilege, no ioctl and no
// amd-smi: the files are created S_IRUGO (amdgpu_ras.c,
// amdgpu_ras_sysfs_create). The counts are kept in the driver's memory and
// accumulate from the moment amdgpu loaded (amdgpu_ras_query_error_status
// adds each harvest to obj->err_data), so they are "since driver load", not a
// count that survives a reboot the way NVML's InfoROM aggregate does. The
// persistent AMD record is the retired-page list (ras/gpu_vram_bad_pages, kept
// in the card's EEPROM). Within one boot the count only grows, so the Last
// aggregation and the window delta are both sound. That matters: the whole
// reason this runner works everywhere is that it links nothing, and reaching
// for a vendor tool to get these numbers would trade that away for counters
// already sitting in a file.
//
// THE THREE STATES ARE THE SAME THREE, and they are why this is trustworthy:
//
//   - A counter that could not be READ is omitted, so a gate on it fails the
//     node. Absence is not a declaration.
//   - `n/a` is a claim about the HARDWARE, emitted only where the runner
//     positively established the part has nothing to report — here, an amdgpu
//     device with no ras/ directory at all, which is the driver saying this
//     ASIC has no RAS block rather than us failing to look.
//   - A partial answer is not a smaller answer. If one card of eight cannot be
//     read, the node total is omitted: the card that did not answer is exactly
//     the one most likely to be broken.

const (
	// amdDriver is the kernel module name that marks a card as AMD's.
	//
	// Matched on the DRIVER rather than the PCI vendor ID because it is the
	// driver that owns the ras/ directory: a card bound to nothing exposes no
	// RAS regardless of who made it, and calling that "unmeasurable hardware"
	// would be a claim about silicon when the truth is a missing module.
	amdDriver = "amdgpu"

	// rasSuffix marks the per-block counter files.
	rasSuffix = "_err_count"
)

// amdSample is one reading of a node's AMD RAS counters.
type amdSample struct {
	// cards is how many amdgpu ACCELERATOR devices were found. An integrated
	// display GPU is not one; see integrated.
	cards int
	// integrated is how many amdgpu devices were set aside as integrated display
	// GPUs. They are reported as evidence and never stand in for the node's
	// accelerator (#600).
	integrated int
	// displayNoRAS is how many of the integrated ones are display-class with no
	// ras/ at all, and apusPromoted how many of those promoteAPUs (amdwindow.go)
	// then counted as the node's accelerator, on a node with no NVIDIA hardware.
	displayNoRAS int
	apusPromoted int
	// badPages is the per-state count of retired or retiring framebuffer pages
	// across every card that lists them, valid only when badPagesRead is true.
	badPages       badPageCounts
	badPagesRead   bool
	badPagesBroken bool
	// withRAS is how many of them exposed a ras/ directory.
	withRAS int
	// uncorrected and corrected are node totals across every block of every
	// card, valid only when read is true.
	uncorrected int64
	corrected   int64
	// blocks is how many per-block files contributed, for evidence.
	blocks int
	// read is true only when EVERY card with a ras/ directory answered
	// completely. A subset is a wrong total, not a partial one.
	read bool
	// failures records what could not be read, so an omission is explainable.
	failures []string

	// The baseline-free figures, one slot per card; see amdLimits.
	margin, widthDef, genDef, powerRatio []limitReading
}

// isAMDNode reports whether this node has any amdgpu device at all.
//
// The gate on emitting anything: on an NVIDIA or CPU-only node these metrics
// must not appear, because "no AMD RAS counters here" is not a measurement and
// an `n/a` would be a claim about hardware that is not present.
func (s amdSample) isAMDNode() bool { return s.cards > 0 }

// probeAMD reads the RAS counters under a sysfs root.
func probeAMD(sysfsRoot string) amdSample {
	var s amdSample

	cards, err := filepath.Glob(filepath.Join(sysfsRoot, "class", "drm", "card*"))
	if err != nil {
		return s
	}
	sort.Strings(cards)

	complete := true
	for _, card := range cards {
		// card1-DP-1 and friends are connectors, not devices. Filtered by
		// requiring the device/ directory rather than by parsing the name,
		// which would be a second place to get the naming convention wrong.
		device := filepath.Join(card, "device")
		if driverOfDevice(device) != amdDriver {
			continue
		}

		m, w, g := readAMDLimits(device)
		s.powerRatio = append(s.powerRatio, readAMDPowerRatio(device))
		s.margin = append(s.margin, m)
		s.widthDef = append(s.widthDef, w)
		s.genDef = append(s.genDef, g)

		rasDir := filepath.Join(device, "ras")
		entries, err := os.ReadDir(rasDir)

		// An integrated display GPU is not the node's accelerator. It has no RAS
		// block, so counting it would hand the node a "no RAS on this hardware"
		// declaration, and on a host whose real accelerators are another
		// vendor's that declaration was the entire verdict (#600). The test is
		// the stamped amdDisplayGPUShape (zz_runnerlib.go), the rule
		// fingerprint-probe counts accelerators by: a display-class function
		// (0x0300 or 0x0380) with no RAS block, which keeps an Instinct part
		// (class 0x1200, or display class with RAS) in. It is conservative the
		// other way: a discrete display-class card without RAS is also set
		// aside, which OMITS the counter rather than declaring it, so the node
		// fails closed instead of passing on nothing.
		//
		// On a node positively established to have no NVIDIA hardware the same
		// device is the accelerator (an APU such as gfx1151), and promoteAPUs
		// counts it back in, which is how it reaches the `n/a` below.
		if err != nil && amdDisplayGPUShape(readClass(device), amdDriver, false) {
			s.integrated++
			s.displayNoRAS++
			continue
		}
		s.cards++
		if err != nil {
			// No ras/ on an amdgpu device. The driver is loaded and this ASIC
			// has no RAS block — a positive fact about the part, and the one
			// case that earns the `n/a` sentinel. Not counted as a failure.
			continue
		}
		s.withRAS++

		bp, bpFound, bpOK := readBadPages(filepath.Join(rasDir, badPagesFile))
		if bpFound {
			if bpOK {
				s.badPages.add(bp)
				s.badPagesRead = true
			} else {
				// Evidence only: an unreadable bad-page list must not take the
				// ECC total down with it, so `complete` is left alone.
				s.badPagesBroken = true
				s.failures = append(s.failures, filepath.Base(card)+"/"+badPagesFile)
			}
		}

		for _, e := range entries {
			name := e.Name()
			if !strings.HasSuffix(name, rasSuffix) {
				continue
			}
			ue, ce, ok := readRASCounts(filepath.Join(rasDir, name))
			if !ok {
				complete = false
				s.failures = append(s.failures, filepath.Base(card)+"/"+name)
				continue
			}
			s.uncorrected += ue
			s.corrected += ce
			s.blocks++
		}
	}

	// read is true only when at least one block was counted AND nothing failed.
	// Both halves matter: a ras/ directory holding no *_err_count files at all
	// is not a zero, it is a layout this runner does not understand.
	s.read = complete && s.blocks > 0
	sort.Strings(s.failures)
	return s
}

// badPagesFile lists the framebuffer pages the driver has retired or is about to
// retire, one per line, ending in a state letter: R reserved (retired), P
// pending, F could not be reserved. amdgpu has no row remapper; this is its
// nearest equivalent, and it is reported under its own names rather than as
// remapped rows because the two are not the same measurement.
const badPagesFile = "gpu_vram_bad_pages"

type badPageCounts struct{ reserved, pending, failed int64 }

func (b *badPageCounts) add(o badPageCounts) {
	b.reserved += o.reserved
	b.pending += o.pending
	b.failed += o.failed
}

// readBadPages counts entries in one card's bad-page list. found is false when
// the card does not have the file at all (nothing to report, not a failure); ok
// is false when it exists but a line did not end in a state letter this runner
// knows, because guessing would understate the damage.
func readBadPages(path string) (counts badPageCounts, found, ok bool) {
	b, err := os.ReadFile(path)
	if err != nil {
		return counts, !os.IsNotExist(err), false
	}
	for _, line := range strings.Split(string(b), "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "0x") {
			continue // header line
		}
		fields := strings.Split(line, ":")
		switch strings.TrimSpace(fields[len(fields)-1]) {
		case "R":
			counts.reserved++
		case "P":
			counts.pending++
		case "F":
			counts.failed++
		default:
			return counts, true, false
		}
	}
	return counts, true, true
}

// readClass is a PCI device's class file, or "" when it cannot be read; an
// unreadable class is not a display class.
func readClass(deviceDir string) string {
	class, _ := readSysfsString(filepath.Join(deviceDir, "class"))
	return class
}

// readRASCounts parses one block's counter file.
//
// The format is two labelled lines:
//
//	ue: 0
//	ce: 0
//
// BOTH are required. A file with only one is not half a reading — it is a
// format this runner does not recognise, and guessing the other half as zero
// would understate the damage while looking like a complete answer.
func readRASCounts(path string) (ue, ce int64, ok bool) {
	b, err := os.ReadFile(path)
	if err != nil {
		return 0, 0, false
	}
	var haveUE, haveCE bool
	for _, line := range strings.Split(string(b), "\n") {
		key, value, found := strings.Cut(line, ":")
		if !found {
			continue
		}
		n, err := strconv.ParseInt(strings.TrimSpace(value), 10, 64)
		if err != nil {
			continue
		}
		switch strings.TrimSpace(key) {
		case "ue":
			ue, haveUE = n, true
		case "ce":
			ce, haveCE = n, true
		}
	}
	return ue, ce, haveUE && haveCE
}

// driverOfDevice resolves the kernel module bound to a device directory.
func driverOfDevice(deviceDir string) string {
	target, err := os.Readlink(filepath.Join(deviceDir, "driver"))
	if err != nil {
		return ""
	}
	return filepath.Base(target)
}

// limitReading is one card's answer for one baseline-free figure, in the same
// three states the counters use: a number, "the driver does not expose this"
// (no file at all), and "we could not read what is there".
type limitReading struct {
	state counterState
	value float64
}

// readAMDLimits reads, from one card's sysfs directory:
//
//   - the margin to the DEVICE-REPORTED critical temperature: for every hwmon
//     tempN_crit with a tempN_input, (crit - input) in degrees C, smallest wins.
//     The edge, junction and memory sensors each carry their own limit, and the
//     one closest to it is the one that matters.
//   - the PCIe link deficit against the device's own maximum, from
//     current_link_width/max_link_width and current_link_speed/max_link_speed.
func readAMDLimits(device string) (margin, width, gen limitReading) {
	margin = readAMDMargin(device)
	width = linkDeficitSysfs(device, "current_link_width", "max_link_width", parseLinkWidth)
	gen = linkDeficitSysfs(device, "current_link_speed", "max_link_speed", parseLinkSpeed)
	return
}

func readAMDMargin(device string) limitReading {
	crits, _ := filepath.Glob(filepath.Join(device, "hwmon", "hwmon*", "temp*_crit"))
	if len(crits) == 0 {
		return limitReading{state: counterUnmeasurable}
	}
	best, have := 0.0, false
	for _, c := range crits {
		crit, ok := readSysfsInt(c)
		in, ok2 := readSysfsInt(strings.TrimSuffix(c, "_crit") + "_input")
		if !ok || !ok2 {
			return limitReading{state: counterUnknown}
		}
		m := float64(crit-in) / 1000
		if !have || m < best {
			best, have = m, true
		}
	}
	return limitReading{state: counterOK, value: best}
}

// readAMDPowerRatio is the enforced power cap as a percentage of the card's
// default cap (hwmon powerN_cap / powerN_cap_default, both in microwatts). A
// card exposing neither file does not expose its limits; one exposing a cap with
// no default, or an unreadable pair, is a gap.
func readAMDPowerRatio(device string) limitReading {
	caps, _ := filepath.Glob(filepath.Join(device, "hwmon", "hwmon*", "power*_cap"))
	if len(caps) == 0 {
		return limitReading{state: counterUnmeasurable}
	}
	worst, have := 0.0, false
	for _, c := range caps {
		cur, ok := readSysfsInt(c)
		def, ok2 := readSysfsInt(c + "_default")
		if !ok || !ok2 || def <= 0 {
			return limitReading{state: counterUnknown}
		}
		r := 100 * float64(cur) / float64(def)
		if !have || r < worst {
			worst, have = r, true
		}
	}
	return limitReading{state: counterOK, value: float64(int64(worst*100+0.5)) / 100}
}

func parseLinkWidth(s string) (float64, bool) {
	f, err := strconv.ParseFloat(strings.TrimSpace(s), 64)
	return f, err == nil && f > 0
}

// parseLinkSpeed reads "16.0 GT/s PCIe" as 16.0 GT/s. Speed is compared
// within one device, so the unit never matters, only that both files use it.
func parseLinkSpeed(s string) (float64, bool) {
	f, err := strconv.ParseFloat(strings.Fields(s + " ")[0], 64)
	return f, err == nil && f > 0
}

func linkDeficitSysfs(device, curName, maxName string, parse func(string) (float64, bool)) limitReading {
	curS, curOK := readSysfsString(filepath.Join(device, curName))
	maxS, maxOK := readSysfsString(filepath.Join(device, maxName))
	_, curErr := os.Stat(filepath.Join(device, curName))
	_, maxErr := os.Stat(filepath.Join(device, maxName))
	if os.IsNotExist(curErr) && os.IsNotExist(maxErr) {
		return limitReading{state: counterUnmeasurable}
	}
	if !curOK || !maxOK {
		return limitReading{state: counterUnknown}
	}
	cur, ok1 := parse(curS)
	mx, ok2 := parse(maxS)
	if !ok1 || !ok2 {
		return limitReading{state: counterUnknown}
	}
	d := mx - cur
	if d < 0 {
		d = 0
	}
	return limitReading{state: counterOK, value: d}
}

// foldLimits folds one reading per card into the node's. Every card must be
// numeric for a number, every card must say "not exposed" for n/a, and anything
// else is omitted: a node figure built from a subset of its cards is wrong.
// worstHigh selects max (a deficit) over min (a margin).
func foldLimits(rs []limitReading, worstHigh bool) (float64, counterState) {
	if len(rs) == 0 {
		return 0, counterUnknown
	}
	ok, na := 0, 0
	var v float64
	for _, r := range rs {
		switch r.state {
		case counterOK:
			if ok == 0 || (worstHigh && r.value > v) || (!worstHigh && r.value < v) {
				v = r.value
			}
			ok++
		case counterUnmeasurable:
			na++
		default:
			return 0, counterUnknown
		}
	}
	switch {
	case ok == len(rs):
		return v, counterOK
	case na == len(rs):
		return 0, counterUnmeasurable
	}
	return 0, counterUnknown
}

// amdState maps a sample onto the same counterState vocabulary the NVIDIA path
// uses, so both feed setCounter and neither invents a fourth answer.
//
// The `n/a` case is narrow ON PURPOSE: every amdgpu device present, and not one
// of them exposing a ras/ directory. That is the driver saying these ASICs have
// no RAS block — the AMD analogue of GB10 answering [N/A] for ecc.errors, and
// the same shape of positive determination. A node where SOME cards have RAS
// and others do not is not unmeasurable; it is a node this runner could not
// read completely, and it is omitted so a gate fails it.
func amdState(s amdSample) counterState {
	switch {
	case !s.isAMDNode():
		return counterUnknown
	case s.withRAS == 0:
		return counterUnmeasurable
	case s.read && s.withRAS == s.cards:
		return counterOK
	default:
		return counterUnknown
	}
}

// emitAMD writes the AMD counters into the same canonical names the NVIDIA path
// uses, plus the evidence that explains them.
//
// eccErrors carries the UNCORRECTED total, the counterpart of what the NVIDIA
// path puts there (ecc.errors.uncorrected.aggregate.total): both count
// uncorrectable device-memory errors and both only grow. They differ in span:
// NVML's aggregate persists across reboots, amdgpu's restarts at driver load
// (see the top of this file), so on AMD a reboot clears it and the retired-page
// list is the persistent record. Corrected errors go to their own evidence key:
// they are a wear signal, not a fault, and folding them into a gated counter
// would fail nodes for doing exactly what ECC is for.
func emitAMD(out *emitter, before, after amdSample) {
	if after.integrated > 0 {
		out.setInt("amd_integrated_gpus_ignored", int64(after.integrated))
	}
	if !after.isAMDNode() {
		return
	}

	// A node holding BOTH vendors' accelerators is not a case this project
	// supports — one pod gets one image, which is why the imagesByVendor model
	// keys on a single vendor per node — and it is not one to paper over here.
	// If the NVIDIA path already claimed eccErrors, its value stands and the
	// situation is RECORDED, because silently overwriting would report one
	// vendor's errors as the node's total and silently summing would combine
	// two counters nobody has established mean the same thing on one machine.
	if _, taken := out.get(keyECCErrors); taken {
		out.set("ecc_vendor_conflict", "nvidia+amd")
		out.setInt("amd_gpus", int64(after.cards))
		return
	}

	if _, taken := out.get("thermal_margin_c"); !taken {
		v, st := foldLimits(after.margin, false)
		out.setFloat("thermal_margin_c", v, st)
		v, st = foldLimits(after.widthDef, true)
		out.setFloat("pcie_link_width_deficit", v, st)
		v, st = foldLimits(after.genDef, true)
		out.setFloat("pcie_link_gen_deficit", v, st)
		v, st = foldLimits(after.powerRatio, false)
		out.setFloat("power_limit_ratio_pct", v, st)
	}

	out.setInt("amd_gpus", int64(after.cards))
	out.setInt("amd_gpus_with_ras", int64(after.withRAS))
	out.set("ecc_source", "amdgpu-sysfs")

	state := amdState(after)
	out.setCounter(keyECCErrors, after.uncorrected, state)
	if state == counterUnmeasurable {
		// A declaration carries its reason, so a reader of the stored result can
		// tell which positive fact it rests on.
		reason := "no amdgpu device exposes a ras/ directory, so these parts have no RAS interface"
		if after.apusPromoted > 0 {
			reason += fmt.Sprintf("; %d display-class device(s) counted as the accelerator because the node has no NVIDIA hardware and amdgpu ras_enable is not 0",
				after.apusPromoted)
		}
		out.set("amd_ras_unmeasurable_reason", reason)
	}

	// amdgpu has no row remapper. That is a positive fact about the part, not a
	// gap in our reading, so the three row-remap gates are declared unmeasurable
	// and a RequiredIfMeasurable gate on them is not evaluated. Omitting them
	// instead failed every AMD node on a counter the hardware cannot produce
	// (#715). Only declared where the AMD path owns the node's counters (the
	// early return above handles the mixed-vendor case) and where an AMD
	// accelerator was actually seen.
	out.set(keyRowsRemapped, unmeasurableValue)
	out.set(keyRowsRemappedPending, unmeasurableValue)
	out.set(keyRowsRemappedFailure, unmeasurableValue)

	// The bad-page list is the closest AMD equivalent, reported as evidence
	// under its own names. Omitted when no card listed pages or one was unreadable.
	if after.badPagesRead && !after.badPagesBroken {
		out.setInt("amd_bad_pages_reserved", after.badPages.reserved)
		out.setInt("amd_bad_pages_pending", after.badPages.pending)
		out.setInt("amd_bad_pages_failed", after.badPages.failed)
	}

	if after.read {
		out.setInt("amd_ras_blocks", int64(after.blocks))
		out.setInt("ecc_corrected_aggregate", after.corrected)

		// An uncorrected error that happened WHILE we watched is a different
		// and worse thing than an old one, exactly as on the NVIDIA path.
		if before.read {
			if d, ok := delta(before.uncorrected, after.uncorrected, true, true); ok {
				out.setInt("ecc_uncorrected_window", d)
			}
		}
	}

	// The omission is explained rather than silent. Without this, a node whose
	// eccErrors is missing looks identical to one where the metric was never
	// implemented, and the operator's fail-closed verdict has no reason
	// attached to it.
	if len(after.failures) > 0 {
		out.setInt("amd_ras_unreadable", int64(len(after.failures)))
		out.set("amd_ras_unreadable_files", strings.Join(after.failures, ","))
	}
}
