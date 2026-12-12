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
	"time"
)

// EDAC: the host memory controllers' own error counters.
//
// stressapptest and the retention hold find errors by comparing what was
// written with what was read back, which sees only UNCORRECTED damage. A DIMM
// that is correcting a stream of single-bit errors passes them cleanly, and is
// invisible to every other probe too — nothing reaches NVML, AER or (on a
// firmware-first platform) the kernel log — yet it is the usual precursor to
// the uncorrected error that takes a node down mid-job. The controllers count
// both, per the kernel ABI (Documentation/ABI/testing/sysfs-devices-edac;
// https://docs.kernel.org/admin-guide/ras.html describes the model):
//
//	devices/system/edac/mc/mc<N>/{ce_count,ue_count}                  per controller
//	devices/system/edac/mc/mc<N>/dimm<M>/{dimm_ce_count,dimm_ue_count,dimm_label}
//	devices/system/edac/mc/mc<N>/csrow<M>/{ce_count,ue_count,ch0_dimm_label}   older drivers
//
// amd64_edac (EPYC) and skx_edac/i10nm_edac (Xeon) publish the dimm<M> layout,
// and so does ghes_edac (firmware-first platforms, Arm servers such as Grace),
// which registers one controller and a dimm<M> per SMBIOS memory device.
//
// THIS FILE IS SHARED, byte for byte, by host-health, memory-stress and
// memory-retention (runners/sharedsource_test.go holds the copies together),
// so one threshold on these keys means the same on every runner. Each runner
// takes two samples around its own window and hands them to emitEDAC.
//
// What the keys mean:
//   - no controller at all: edac_status=absent and every EDAC delta OMITTED,
//     never a zero. Not n/a either: the runner contract reserves n/a for what
//     a runner positively established about the hardware, and an empty EDAC
//     directory cannot tell non-ECC RAM from an EDAC driver that is simply not
//     loaded (or a VM). A profile gating edacUeDelta or dimmUncorrectedDelta
//     therefore fails closed on such a node, and no runner's own verdict is
//     moved by it.
//   - a controller that exists but cannot be read, or whose counters went
//     BACKWARDS or changed shape between the two reads (reset_counters, a
//     driver reload): edac_status=unreadable or reset, and the totals OMITTED,
//     so a gate on them fails closed — a wrapped subtraction would invent
//     errors and a zero would hide them. A controller that is still coherent
//     keeps its own per-controller figures.
//   - otherwise the growth, in total (edac_ce_delta, edac_ue_delta) and per
//     controller; per slot (dimm<M> or csrow<M>) only for slots that moved,
//     because a two-socket host has dozens and a wall of zeroes buries the one
//     that matters.
//   - the WORST single DIMM, from the dimm<M> counters: dimm_uncorrected_delta
//     and dimm_corrected_per_hour, with edac_dimms for context. A summed count
//     hides which slot is failing and a corrected-error ceiling is a per-DIMM
//     question. They are n/a when a readable driver publishes no dimm<M>
//     counters (it positively has no per-DIMM answer), and omitted when the
//     per-DIMM counters changed shape or went backwards, or when any dimm<M>
//     the driver publishes could not be read — "could not read the answer" is
//     not "there is no answer", and the worst of the DIMMs that WERE read is
//     not the worst DIMM.

const edacMCDir = "devices/system/edac/mc"

type edacCounts struct{ ce, ue uint64 }

// edacSample is one reading of every controller beneath the sysfs root.
type edacSample struct {
	// present: at least one mc<N> exists. False is the absent case.
	present bool
	// err is set when a controller exists but its counters could not be read.
	err error
	// controllers maps "mc0" to its totals.
	controllers map[string]edacCounts
	// detail maps "mc0/dimm1" or "mc0/csrow2" to its counts; empty on a driver
	// that publishes controller totals only.
	detail map[string]edacCounts
	// labels maps the same key to the slot's silkscreen label, where the
	// driver knows it.
	labels map[string]string
	// unreadable maps a slot that exists but whose counters could not be read
	// to why, so it is never mistaken for a slot that is not there.
	unreadable map[string]string
	// at is when the sample was taken; two of them bound the window a
	// corrected-error rate is computed over.
	at time.Time
}

// probeEDAC reads every controller beneath sysfsRoot (the directory that holds
// devices/, normally /sys).
func probeEDAC(sysfsRoot string) edacSample {
	s := edacSample{
		controllers: map[string]edacCounts{},
		detail:      map[string]edacCounts{},
		labels:      map[string]string{},
		unreadable:  map[string]string{},
		at:          time.Now(),
	}
	base := filepath.Join(sysfsRoot, edacMCDir)
	entries, err := os.ReadDir(base)
	if err != nil {
		if !os.IsNotExist(err) {
			s.present, s.err = true, fmt.Errorf("cannot list %s: %w", base, err)
		}
		return s
	}
	for _, e := range entries {
		mc := e.Name()
		if !isIndexed(mc, "mc") {
			continue // reset_counters, sdram_scrub_rate, power/ — not controllers
		}
		s.present = true
		dir := filepath.Join(base, mc)
		ce, err1 := readCount(filepath.Join(dir, "ce_count"))
		ue, err2 := readCount(filepath.Join(dir, "ue_count"))
		if err1 != nil || err2 != nil {
			s.err = firstErr(err1, err2)
			return s
		}
		s.controllers[mc] = edacCounts{ce, ue}

		subs, _ := os.ReadDir(dir)
		for _, sub := range subs {
			name := sub.Name()
			var ceFile, ueFile, labelFile string
			switch {
			case isIndexed(name, "dimm"):
				ceFile, ueFile, labelFile = "dimm_ce_count", "dimm_ue_count", "dimm_label"
			case isIndexed(name, "csrow"):
				ceFile, ueFile, labelFile = "ce_count", "ue_count", "ch0_dimm_label"
			default:
				continue
			}
			// Detail is on top of the controller totals; a slot whose files
			// are missing must not discard them. It is recorded as
			// unreadable, never dropped as though it did not exist.
			key := mc + "/" + name
			sd := filepath.Join(dir, name)
			dce, err1 := readCount(filepath.Join(sd, ceFile))
			due, err2 := readCount(filepath.Join(sd, ueFile))
			if err1 != nil || err2 != nil {
				s.unreadable[key] = firstErr(err1, err2).Error()
				continue
			}
			s.detail[key] = edacCounts{dce, due}
			if b, err := os.ReadFile(filepath.Join(sd, labelFile)); err == nil {
				if label := strings.TrimSpace(string(b)); label != "" {
					s.labels[key] = label
				}
			}
		}
	}
	return s
}

func firstErr(errs ...error) error {
	for _, err := range errs {
		if err != nil {
			return err
		}
	}
	return nil
}

func isIndexed(name, prefix string) bool {
	rest, ok := strings.CutPrefix(name, prefix)
	if !ok || rest == "" {
		return false
	}
	_, err := strconv.ParseUint(rest, 10, 32)
	return err == nil
}

func readCount(path string) (uint64, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return 0, fmt.Errorf("cannot read %s: %w", path, err)
	}
	n, err := strconv.ParseUint(strings.TrimSpace(string(b)), 10, 64)
	if err != nil {
		return 0, fmt.Errorf("%s does not hold a counter: %w", path, err)
	}
	return n, nil
}

// edacGrowth is the movement of one counter pair, or ok=false when it cannot
// be trusted.
func edacGrowth(before, after edacCounts) (edacCounts, bool) {
	if after.ce < before.ce || after.ue < before.ue {
		return edacCounts{}, false
	}
	return edacCounts{after.ce - before.ce, after.ue - before.ue}, true
}

// edacKey turns "mc0" or "mc0/dimm1" into the key stem "edac_mc0" or
// "edac_mc0_dimm1".
func edacKey(name string) string { return "edac_" + strings.ReplaceAll(name, "/", "_") }

// isDIMMSlot reports whether a detail key ("mc0/dimm1") is a dimm<M> entry,
// the layout the per-DIMM metrics are computed from. csrow<M> entries are
// ranks rather than modules, and a driver can publish both for one module.
func isDIMMSlot(key string) bool {
	_, slot, ok := strings.Cut(key, "/")
	return ok && isIndexed(slot, "dimm")
}

const (
	keyEDACUeDelta = "edac_ue_delta"
	keyEDACCeDelta = "edac_ce_delta"
)

// edacReport is what emitEDAC established, for the runner's own decision and
// log.
type edacReport struct {
	// measured is true only when both samples were read and the controller
	// totals compared.
	measured bool
	// ue is the uncorrected-error growth over every controller.
	ue uint64
	// ueSlots names each slot whose uncorrected count grew, as
	// "mc0/dimm1 (label) +N", so a verdict can say which part it blames.
	ueSlots []string
	// notes are human-readable lines for the runner's log: why a figure is
	// missing, and every slot that moved with its label.
	notes []string
}

// emitEDAC reports, through put, what the memory controllers counted between
// two samples. See the top of this file for what each key means and when it
// is omitted.
func emitEDAC(put func(key, value string), before, after edacSample) edacReport {
	var rep edacReport
	note := func(format string, a ...any) { rep.notes = append(rep.notes, fmt.Sprintf(format, a...)) }
	switch {
	case !before.present && !after.present:
		put("edac_status", "absent")
		note("no EDAC memory controller on this node; the EDAC deltas are omitted")
		return rep
	case before.err != nil || after.err != nil || !before.present || !after.present:
		put("edac_status", "unreadable")
		note("EDAC counters unreadable (before: present=%v err=%v; after: present=%v err=%v); the EDAC deltas are omitted",
			before.present, before.err, after.present, after.err)
		return rep
	}
	// Per controller first, so a controller that was reset mid-run still
	// leaves its siblings' figures behind.
	type mcGrowth struct {
		mc string
		g  edacCounts
	}
	var grown []mcGrowth
	var total edacCounts
	trusted := len(before.controllers) == len(after.controllers)
	for _, mc := range sortedNames(after.controllers) {
		b, had := before.controllers[mc]
		g, ok := edacGrowth(b, after.controllers[mc])
		if !had || !ok {
			trusted = false
			continue
		}
		grown = append(grown, mcGrowth{mc, g})
		total.ce += g.ce
		total.ue += g.ue
	}
	if trusted {
		put("edac_status", "ok")
	} else {
		put("edac_status", "reset")
	}
	put("edac_controllers", strconv.Itoa(len(after.controllers)))
	for _, c := range grown {
		put(edacKey(c.mc)+"_ce_delta", strconv.FormatUint(c.g.ce, 10))
		put(edacKey(c.mc)+"_ue_delta", strconv.FormatUint(c.g.ue, 10))
	}
	if !trusted {
		note("EDAC counters moved backwards or a controller changed during the run; the totals are omitted")
		return rep
	}
	put(keyEDACCeDelta, strconv.FormatUint(total.ce, 10))
	put(keyEDACUeDelta, strconv.FormatUint(total.ue, 10))
	rep.measured, rep.ue = true, total.ue

	// Slots only when they moved.
	for _, slot := range sortedNames(after.detail) {
		b, had := before.detail[slot]
		g, ok := edacGrowth(b, after.detail[slot])
		if !had || !ok || (g.ce == 0 && g.ue == 0) {
			continue
		}
		put(edacKey(slot)+"_ce_delta", strconv.FormatUint(g.ce, 10))
		put(edacKey(slot)+"_ue_delta", strconv.FormatUint(g.ue, 10))
		label := after.labels[slot]
		if label == "" {
			label = "unlabelled"
		}
		note("EDAC %s (%s): ce +%d ue +%d", slot, label, g.ce, g.ue)
		if g.ue > 0 {
			rep.ueSlots = append(rep.ueSlots, fmt.Sprintf("%s (%s) +%d", slot, label, g.ue))
		}
	}

	emitWorstDIMM(put, note, before, after)
	return rep
}

// emitWorstDIMM reports the single DIMM with the largest growth. Per-DIMM
// numbers are only trusted when they cover the same DIMMs on both sides: a
// DIMM that appeared, vanished or went backwards makes "the worst DIMM" a
// guess, so they are then not reported at all.
func emitWorstDIMM(put func(key, value string), note func(format string, a ...any), before, after edacSample) {
	if slots := unreadableDIMMs(before, after); len(slots) > 0 {
		note("EDAC per-DIMM counters could not be read for %s; the per-DIMM metrics are omitted, not n/a",
			strings.Join(slots, "; "))
		return
	}
	var dimms []string
	for _, k := range sortedNames(after.detail) {
		if isDIMMSlot(k) {
			dimms = append(dimms, k)
		}
	}
	beforeDIMMs := 0
	for k := range before.detail {
		if isDIMMSlot(k) {
			beforeDIMMs++
		}
	}
	if len(dimms) == 0 && beforeDIMMs == 0 {
		note("EDAC driver publishes no per-DIMM counters; the per-DIMM metrics are n/a")
		put("dimm_uncorrected_delta", "n/a")
		put("dimm_corrected_per_hour", "n/a")
		return
	}
	trusted := len(dimms) == beforeDIMMs
	var worst edacCounts
	for _, k := range dimms {
		b, had := before.detail[k]
		g, ok := edacGrowth(b, after.detail[k])
		if !had || !ok {
			trusted = false
			break
		}
		worst.ue = max(worst.ue, g.ue)
		worst.ce = max(worst.ce, g.ce)
	}
	if !trusted {
		note("EDAC per-DIMM counters changed shape or moved backwards during the run; the per-DIMM metrics are omitted")
		return
	}
	put("edac_dimms", strconv.Itoa(len(dimms)))
	put("dimm_uncorrected_delta", strconv.FormatUint(worst.ue, 10))
	if hours := after.at.Sub(before.at).Hours(); hours > 0 {
		put("dimm_corrected_per_hour", strconv.FormatFloat(float64(worst.ce)/hours, 'f', 2, 64))
	}
}

// unreadableDIMMs names every dimm<M> slot either sample found but could not
// read, with why.
func unreadableDIMMs(samples ...edacSample) []string {
	seen := map[string]bool{}
	var out []string
	for _, s := range samples {
		for slot, why := range s.unreadable {
			if isDIMMSlot(slot) && !seen[slot] {
				seen[slot] = true
				out = append(out, slot+" ("+why+")")
			}
		}
	}
	sort.Strings(out)
	return out
}

func sortedNames(m map[string]edacCounts) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
