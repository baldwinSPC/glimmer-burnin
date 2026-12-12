package main

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
)

// EDAC: the host memory controllers' own error counters.
//
// A DIMM that is correcting a stream of single-bit errors is invisible to every
// other probe here — nothing reaches NVML, AER or (on a firmware-first
// platform) the kernel log — and it is the usual precursor to the uncorrected
// error that takes a node down mid-job. The controllers count both, per the
// kernel ABI (Documentation/ABI/testing/sysfs-devices-edac):
//
//	devices/system/edac/mc/mc<N>/{ce_count,ue_count}                  per controller
//	devices/system/edac/mc/mc<N>/dimm<M>/{dimm_ce_count,dimm_ue_count,dimm_label}
//	devices/system/edac/mc/mc<N>/csrow<M>/{ce_count,ue_count,ch0_dimm_label}   older drivers
//
// The reading and the trust rules are memory-stress's (runners/memory-stress/
// edac.go), and so are the metric keys — edac_ce_delta, edac_ue_delta,
// edac_controllers — so one threshold means the same on either runner. They
// are restated rather than shared because each runner is its own
// standard-library-only main package.
//
// What the keys mean here:
//   - no controller at all: edac_status=absent and both totals OMITTED, never
//     a zero. Not n/a: the runner contract reserves n/a for what a runner
//     positively established about the hardware, and an empty EDAC directory
//     cannot tell non-ECC RAM from an EDAC driver that is simply not loaded
//     (or a VM). A profile gating edacUeDelta therefore fails closed on such a
//     node, and the runner's own gate neither passes nor fails it. (This also
//     keeps n/a meaning one thing in this runner's output: a GPU property.)
//   - a controller that exists but cannot be read, or whose counters went
//     BACKWARDS or changed shape between the two reads (reset_counters, a
//     driver reload): OMITTED, so a gate on it fails closed — a wrapped
//     subtraction would invent errors and a zero would hide them;
//   - otherwise the growth, in total and per controller. A new uncorrected
//     error fails the node (edac_ue_delta is gated); corrected growth is
//     evidence a profile may gate.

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
}

func probeEDAC(sysfsRoot string) edacSample {
	s := edacSample{controllers: map[string]edacCounts{}, detail: map[string]edacCounts{}, labels: map[string]string{}}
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
			// are missing must not discard them.
			sd := filepath.Join(dir, name)
			dce, err1 := readCount(filepath.Join(sd, ceFile))
			due, err2 := readCount(filepath.Join(sd, ueFile))
			if err1 != nil || err2 != nil {
				continue
			}
			key := mc + "/" + name
			s.detail[key] = edacCounts{dce, due}
			if label, ok := readSysfsString(filepath.Join(sd, labelFile)); ok && label != "" {
				s.labels[key] = label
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

const (
	keyEDACUeDelta = "edac_ue_delta"
	keyEDACCeDelta = "edac_ce_delta"
)

func emitEDAC(out *emitter, before, after edacSample) {
	switch {
	case !before.present && !after.present:
		out.set("edac_status", "absent")
		return
	case before.err != nil || after.err != nil || !before.present || !after.present:
		out.set("edac_status", "unreadable")
		return
	}
	out.set("edac_status", "ok")
	out.setInt("edac_controllers", int64(len(after.controllers)))

	// Per controller first, so a controller that was reset mid-run still
	// leaves its siblings' figures behind.
	var total edacCounts
	trusted := len(before.controllers) == len(after.controllers)
	for _, mc := range sortedNames(after.controllers) {
		b, had := before.controllers[mc]
		g, ok := edacGrowth(b, after.controllers[mc])
		if !had || !ok {
			trusted = false
			continue
		}
		out.set(edacKey(mc)+"_ce_delta", strconv.FormatUint(g.ce, 10))
		out.set(edacKey(mc)+"_ue_delta", strconv.FormatUint(g.ue, 10))
		total.ce += g.ce
		total.ue += g.ue
	}
	if !trusted {
		out.set("edac_status", "reset")
		return
	}
	out.set(keyEDACCeDelta, strconv.FormatUint(total.ce, 10))
	out.set(keyEDACUeDelta, strconv.FormatUint(total.ue, 10))

	// Slots only when they moved: a two-socket host has dozens, and a wall
	// of zeroes buries the one that matters.
	for _, slot := range sortedNames(after.detail) {
		b, had := before.detail[slot]
		g, ok := edacGrowth(b, after.detail[slot])
		if !had || !ok || (g.ce == 0 && g.ue == 0) {
			continue
		}
		out.set(edacKey(slot)+"_ce_delta", strconv.FormatUint(g.ce, 10))
		out.set(edacKey(slot)+"_ue_delta", strconv.FormatUint(g.ue, 10))
	}
}

// edacSlotsMoved names the slots whose counters grew, with their labels, for
// a fault event's detail.
func edacSlotsMoved(mc string, before, after edacSample) string {
	var parts []string
	for _, slot := range sortedNames(after.detail) {
		if !strings.HasPrefix(slot, mc+"/") {
			continue
		}
		b, had := before.detail[slot]
		g, ok := edacGrowth(b, after.detail[slot])
		if !had || !ok || (g.ce == 0 && g.ue == 0) {
			continue
		}
		label := after.labels[slot]
		if label == "" {
			label = "unlabelled"
		}
		parts = append(parts, fmt.Sprintf("%s (%s) ce +%d ue +%d", slot, label, g.ce, g.ue))
	}
	return strings.Join(parts, "; ")
}

func sortedNames(m map[string]edacCounts) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// edacController recovers "mc0" from a watch counter name "edac_mc0_ue".
func edacController(counter string) (string, bool) {
	rest, ok := strings.CutPrefix(counter, "edac_")
	if !ok {
		return "", false
	}
	mc, _, ok := strings.Cut(rest, "_")
	return mc, ok
}
