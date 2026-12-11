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

// EDAC is the kernel's memory-controller error reporting. stressapptest finds
// errors by comparing what it wrote with what it read back, which sees only
// UNCORRECTED damage; a DIMM that is silently correcting a flood of single-bit
// errors passes it cleanly. The memory controller's own counters are the only
// witness to that, so they are sampled before and after the run and the delta
// is reported.
//
// Layout, per the kernel ABI document Documentation/ABI/testing/sysfs-devices-edac
// (https://docs.kernel.org/admin-guide/ras.html describes the model):
//
//	/sys/devices/system/edac/mc/mc<N>/ce_count          corrected errors, this controller
//	/sys/devices/system/edac/mc/mc<N>/ue_count          uncorrected errors, this controller
//	/sys/devices/system/edac/mc/mc<N>/dimm<M>/dimm_ce_count   per-DIMM, newer drivers
//	/sys/devices/system/edac/mc/mc<N>/dimm<M>/dimm_ue_count
//	/sys/devices/system/edac/mc/mc<N>/dimm<M>/dimm_label
//
// amd64_edac (EPYC) and skx_edac/i10nm_edac (Xeon) both publish this layout,
// and so does ghes_edac (firmware-first platforms, Arm servers such as Grace),
// which registers one controller and a dimm<M> per SMBIOS memory device.
// The controller totals are reported as metrics, and so is the WORST DIMM
// (dimm_uncorrected_delta, dimm_corrected_per_hour), because a summed count
// hides which slot is failing and a corrected-error ceiling is a per-DIMM
// question. Every DIMM that moved is logged with its label, because a DIMM
// slot is a label and not a metric name.
//
// This file is shared, byte for byte, by memory-stress and memory-retention
// (runners/sharedsource_test.go holds the copies together).

const edacMCDir = "sys/devices/system/edac/mc"

// edacSnapshot is one reading of every controller's counters.
type edacSnapshot struct {
	// controllers maps "mc0" to its totals.
	controllers map[string]edacCounts
	// dimms maps "mc0/dimm1" to its counts; it can be empty on a driver that
	// only exposes controller totals.
	dimms map[string]edacCounts
	// labels maps the same key to dimm_label, for the log line only.
	labels map[string]string
	// at is when the snapshot was taken; two of them bound the window a
	// corrected-error rate is computed over.
	at time.Time
}

type edacCounts struct{ ce, ue uint64 }

// readEDAC samples the counters beneath root. The first return is false when
// the node has no EDAC controllers at all (no driver loaded, a VM, or a
// platform without ECC reporting): that is "not measurable here", never "zero
// errors". A controller that exists but cannot be read is an error, for the
// same reason.
func readEDAC(root string) (edacSnapshot, bool, error) {
	base := filepath.Join(root, edacMCDir)
	entries, err := os.ReadDir(base)
	if err != nil {
		if os.IsNotExist(err) {
			return edacSnapshot{}, false, nil
		}
		return edacSnapshot{}, false, fmt.Errorf("cannot list %s: %w", base, err)
	}
	snap := edacSnapshot{
		controllers: map[string]edacCounts{},
		dimms:       map[string]edacCounts{},
		labels:      map[string]string{},
		at:          time.Now(),
	}
	for _, e := range entries {
		name := e.Name()
		// "mc0", "mc1"... — the directory also holds mc_data-ish siblings and
		// the reset_counters / sdram_scrub_rate attributes, which are not
		// controllers.
		if !isIndexed(name, "mc") {
			continue
		}
		dir := filepath.Join(base, name)
		ce, err := readCount(filepath.Join(dir, "ce_count"))
		if err != nil {
			return edacSnapshot{}, false, err
		}
		ue, err := readCount(filepath.Join(dir, "ue_count"))
		if err != nil {
			return edacSnapshot{}, false, err
		}
		snap.controllers[name] = edacCounts{ce, ue}

		subs, err := os.ReadDir(dir)
		if err != nil {
			return edacSnapshot{}, false, fmt.Errorf("cannot list %s: %w", dir, err)
		}
		for _, s := range subs {
			if !isIndexed(s.Name(), "dimm") {
				continue
			}
			key := name + "/" + s.Name()
			dd := filepath.Join(dir, s.Name())
			dce, err1 := readCount(filepath.Join(dd, "dimm_ce_count"))
			due, err2 := readCount(filepath.Join(dd, "dimm_ue_count"))
			if err1 != nil || err2 != nil {
				// Per-DIMM files are detail on top of the controller totals;
				// their absence must not discard the totals.
				continue
			}
			snap.dimms[key] = edacCounts{dce, due}
			if b, err := os.ReadFile(filepath.Join(dd, "dimm_label")); err == nil {
				snap.labels[key] = strings.TrimSpace(string(b))
			}
		}
	}
	if len(snap.controllers) == 0 {
		return edacSnapshot{}, false, nil
	}
	return snap, true, nil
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

// edacDelta is what the run added to the counters.
type edacDelta struct {
	ce, ue      uint64
	controllers int
	// perDIMM lists the DIMMs whose counters moved, for the log.
	perDIMM []string
	// dimmsTrusted is true when per-DIMM counters exist and the same set of
	// DIMMs was read before and after with no counter going backwards. Only
	// then do the fields below mean anything.
	dimmsTrusted bool
	dimms        int
	// dimmUEMax and dimmCEMax are the largest growth on any ONE DIMM.
	dimmUEMax, dimmCEMax uint64
	// window is the time between the two snapshots.
	window time.Duration
}

// diffEDAC returns the growth between two snapshots. ok is false when the
// delta cannot be trusted: a controller appeared or vanished mid-run, or a
// counter went DOWN (reset_counters was written, or the driver reloaded). A
// wrapped subtraction there would report a huge false delta, and silently
// reporting 0 would hide a real one, so the answer is "not measurable".
func diffEDAC(before, after edacSnapshot) (edacDelta, bool) {
	d := edacDelta{controllers: len(after.controllers)}
	if len(before.controllers) != len(after.controllers) {
		return d, false
	}
	for name, a := range after.controllers {
		b, ok := before.controllers[name]
		if !ok || a.ce < b.ce || a.ue < b.ue {
			return d, false
		}
		d.ce += a.ce - b.ce
		d.ue += a.ue - b.ue
	}
	d.window = after.at.Sub(before.at)
	// Per-DIMM numbers are only trusted when they cover the same DIMMs on both
	// sides. A DIMM that appeared, vanished or went backwards makes "the worst
	// DIMM" a guess, so the per-DIMM metrics are then not reported at all.
	d.dimmsTrusted = len(after.dimms) > 0 && len(after.dimms) == len(before.dimms)
	d.dimms = len(after.dimms)
	keys := make([]string, 0, len(after.dimms))
	for k := range after.dimms {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		a := after.dimms[k]
		b, seen := before.dimms[k]
		if !seen || a.ce < b.ce || a.ue < b.ue {
			d.dimmsTrusted = false
			continue
		}
		d.dimmUEMax = max(d.dimmUEMax, a.ue-b.ue)
		d.dimmCEMax = max(d.dimmCEMax, a.ce-b.ce)
		if a.ce > b.ce || a.ue > b.ue {
			label := after.labels[k]
			if label == "" {
				label = "unlabelled"
			}
			d.perDIMM = append(d.perDIMM, fmt.Sprintf("%s (%s): ce +%d, ue +%d", k, label, a.ce-b.ce, a.ue-b.ue))
		}
	}
	return d, true
}

// edacReport is what emitEDAC established, for the runner's decision.
type edacReport struct {
	// measured is true only when both snapshots were read and compared.
	measured bool
	// ue is the uncorrected-error growth over every controller.
	ue uint64
}

// startEDAC takes the before-snapshot. ok is false when there is nothing to
// compare against afterwards, for whatever reason (logged).
func startEDAC(root string, logf func(format string, a ...any)) (edacSnapshot, bool) {
	snap, present, err := readEDAC(root)
	if err != nil {
		logf("EDAC counters unreadable before the run: %v", err)
		return edacSnapshot{}, false
	}
	return snap, present
}

// emitEDAC reports what the memory controllers counted during the run. A node
// without EDAC, or whose counters could not be compared, reports the reserved
// n/a value rather than 0: "the controller counted nothing" and "nobody looked"
// must not read the same to a threshold.
//
// The per-DIMM metrics follow the same rule one level down. A driver that
// publishes controller totals only (no dimm<M> directories) positively has no
// per-DIMM answer, which is n/a. Per-DIMM counters that exist but could not be
// compared (a DIMM appeared or vanished, a counter went backwards) are
// omitted: nothing was established, and a gate on them fails closed.
func emitEDAC(put func(name, value string), logf func(format string, a ...any), root string, before edacSnapshot, haveBefore bool) edacReport {
	unmeasurable := func() edacReport {
		put("edac_ce_delta", "n/a")
		put("edac_ue_delta", "n/a")
		put("dimm_uncorrected_delta", "n/a")
		put("dimm_corrected_per_hour", "n/a")
		return edacReport{}
	}
	if !haveBefore {
		return unmeasurable()
	}
	after, ok, err := readEDAC(root)
	if err != nil || !ok {
		logf("EDAC counters unreadable after the run (present=%v, err=%v)", ok, err)
		return unmeasurable()
	}
	d, ok := diffEDAC(before, after)
	if !ok {
		logf("EDAC counters moved backwards or a controller changed during the run; delta not trusted")
		return unmeasurable()
	}
	put("edac_controllers", strconv.Itoa(d.controllers))
	put("edac_ce_delta", strconv.FormatUint(d.ce, 10))
	put("edac_ue_delta", strconv.FormatUint(d.ue, 10))
	switch {
	case d.dimms == 0:
		logf("EDAC driver publishes controller totals only; no per-DIMM counters")
		put("dimm_uncorrected_delta", "n/a")
		put("dimm_corrected_per_hour", "n/a")
	case !d.dimmsTrusted:
		logf("EDAC per-DIMM counters changed shape or moved backwards during the run; per-DIMM metrics not reported")
	default:
		put("edac_dimms", strconv.Itoa(d.dimms))
		put("dimm_uncorrected_delta", strconv.FormatUint(d.dimmUEMax, 10))
		if hours := d.window.Hours(); hours > 0 {
			put("dimm_corrected_per_hour", strconv.FormatFloat(float64(d.dimmCEMax)/hours, 'f', 2, 64))
		}
	}
	for _, line := range d.perDIMM {
		logf("EDAC %s", line)
	}
	return edacReport{measured: true, ue: d.ue}
}
