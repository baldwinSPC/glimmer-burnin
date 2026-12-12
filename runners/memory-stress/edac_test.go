// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package main

import (
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// copyFixture copies a testdata sysfs tree into a temp dir so a test can bump
// counters in it without touching the checked-in fixture.
func copyFixture(t *testing.T, name string) string {
	t.Helper()
	src := filepath.Join("testdata", name)
	dst := t.TempDir()
	// Read through an os.Root on the fixture, so a symlink in testdata that
	// points out of it fails the copy instead of importing a host file.
	root, err := os.OpenRoot(src)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = root.Close() }()
	err = filepath.WalkDir(src, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(src, p)
		if d.IsDir() {
			return os.MkdirAll(filepath.Join(dst, rel), 0o755)
		}
		b, err := root.ReadFile(rel)
		if err != nil {
			return err
		}
		return os.WriteFile(filepath.Join(dst, rel), b, 0o644)
	})
	if err != nil {
		t.Fatal(err)
	}
	return dst
}

func setCounter(t *testing.T, root, rel, v string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(root, "sys", edacMCDir, rel), []byte(v+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
}

// probe reads the fixture's EDAC tree the way execute does.
func probe(root string) edacSample { return probeEDAC(filepath.Join(root, "sys")) }

// emitted runs emitEDAC over two samples and collects what it printed.
func emitted(before, after edacSample) (map[string]string, edacReport) {
	m := map[string]string{}
	rep := emitEDAC(func(k, v string) { m[k] = v }, before, after)
	return m, rep
}

func TestProbeEDACEpycAndXeonLayouts(t *testing.T) {
	s := probe(copyFixture(t, "edac-epyc"))
	if !s.present || s.err != nil {
		t.Fatalf("epyc: present=%v err=%v", s.present, s.err)
	}
	if len(s.controllers) != 2 || s.controllers["mc0"].ce != 3 || len(s.detail) != 4 {
		t.Errorf("epyc sample = %+v", s)
	}
	if s.labels["mc0/dimm0"] != "CPU_SrcID#0_Ha#0_Chan#0_DIMM#0" {
		t.Errorf("label = %q", s.labels["mc0/dimm0"])
	}

	// Controller totals alone are enough: not every driver exposes DIMMs.
	s = probe(copyFixture(t, "edac-xeon"))
	if !s.present || s.err != nil || len(s.controllers) != 1 || len(s.detail) != 0 {
		t.Errorf("xeon: %+v", s)
	}
}

func TestProbeEDACAbsentAndUnreadable(t *testing.T) {
	if s := probe(t.TempDir()); s.present || s.err != nil {
		t.Errorf("no EDAC tree: present=%v err=%v, want absent", s.present, s.err)
	}
	// A controller whose counter is unreadable is an error, not a clean node.
	root := copyFixture(t, "edac-xeon")
	setCounter(t, root, "mc0/ue_count", "garbage")
	if s := probe(root); !s.present || s.err == nil {
		t.Error("garbage counter must be an error")
	}
}

func TestEmitEDACTotalsAndMovedSlots(t *testing.T) {
	root := copyFixture(t, "edac-epyc")
	before := probe(root)
	setCounter(t, root, "mc0/ce_count", "10")
	setCounter(t, root, "mc0/dimm1/dimm_ce_count", "7")
	setCounter(t, root, "mc1/ue_count", "1")
	m, rep := emitted(before, probe(root))
	if m["edac_ce_delta"] != "7" || m["edac_ue_delta"] != "1" || m["edac_controllers"] != "2" || m["edac_status"] != "ok" {
		t.Fatalf("metrics = %v", m)
	}
	if m["edac_mc0_ce_delta"] != "7" || m["edac_mc1_ue_delta"] != "1" || m["edac_mc0_dimm1_ce_delta"] != "7" {
		t.Errorf("per-controller / per-slot = %v", m)
	}
	if _, ok := m["edac_mc0_dimm0_ce_delta"]; ok {
		t.Error("a slot that did not move was emitted")
	}
	if !rep.measured || rep.ue != 1 {
		t.Errorf("report = %+v", rep)
	}
	var logged bool
	for _, n := range rep.notes {
		if strings.Contains(n, "mc0/dimm1") && strings.Contains(n, "ce +7") {
			logged = true
		}
	}
	if !logged {
		t.Errorf("the moved DIMM was not logged: %v", rep.notes)
	}
}

// A counter that went backwards (reset_counters) is not a delta: the totals
// are omitted, never wrapped or zeroed.
func TestEmitEDACResetOmitsTheTotals(t *testing.T) {
	root := copyFixture(t, "edac-epyc")
	setCounter(t, root, "mc0/ce_count", "10")
	before := probe(root)
	setCounter(t, root, "mc0/ce_count", "0")
	m, rep := emitted(before, probe(root))
	if m["edac_status"] != "reset" || rep.measured {
		t.Errorf("status = %q measured = %v, want reset and unmeasured", m["edac_status"], rep.measured)
	}
	for _, k := range []string{"edac_ce_delta", "edac_ue_delta", "edac_mc0_ce_delta", "dimm_uncorrected_delta"} {
		if v, ok := m[k]; ok {
			t.Errorf("%s = %q after a reset; it must be omitted", k, v)
		}
	}
	if m["edac_mc1_ce_delta"] != "0" {
		t.Errorf("the coherent controller lost its figures: %v", m)
	}
}

func TestExecuteReportsEDACDeltaAndOmitsItWhenAbsent(t *testing.T) {
	// Present: the fake stressapptest cannot bump counters, so a clean run
	// reports zeros plus the controller count.
	root := copyFixture(t, "edac-epyc")
	if err := os.MkdirAll(filepath.Join(root, "proc"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "proc/meminfo"), []byte(meminfo128G), 0o644); err != nil {
		t.Fatal(err)
	}
	_, _, stdout, _ := runExecuteAt(t, root, cleanRun, 0)
	m := metrics(t, stdout)
	if m["edac_ce_delta"] != "0" || m["edac_ue_delta"] != "0" || m["edac_controllers"] != "2" {
		t.Errorf("edac metrics = %v", m)
	}

	// Absent: omitted, never 0 and never n/a — an empty EDAC directory cannot
	// tell non-ECC RAM from an unloaded driver, so a gate on them fails closed.
	_, _, stdout, _ = runExecute(t, cleanRun, 0, nil)
	m = metrics(t, stdout)
	for _, k := range []string{"edac_ce_delta", "edac_ue_delta", "edac_controllers", "dimm_uncorrected_delta", "dimm_corrected_per_hour", "edac_dimms"} {
		if v, ok := m[k]; ok {
			t.Errorf("%s = %q without EDAC; it must be omitted", k, v)
		}
	}
	if m["edac_status"] != "absent" {
		t.Errorf("edac_status = %q, want absent", m["edac_status"])
	}
}

func TestEmitEDACReportsTheWorstDIMM(t *testing.T) {
	root := copyFixture(t, "edac-epyc")
	before := probe(root)
	setCounter(t, root, "mc0/dimm1/dimm_ce_count", "7")
	setCounter(t, root, "mc0/ce_count", "10")
	setCounter(t, root, "mc1/dimm0/dimm_ue_count", "2")
	setCounter(t, root, "mc1/dimm1/dimm_ue_count", "1")
	setCounter(t, root, "mc1/ue_count", "3")
	m, _ := emitted(before, probe(root))
	// The worst DIMM, not the sum: two DIMMs with 2 and 1 uncorrected errors
	// are a DIMM with 2, which is what a per-slot gate is about.
	if m["edac_dimms"] != "4" || m["dimm_uncorrected_delta"] != "2" || m["edac_ue_delta"] != "3" {
		t.Errorf("metrics = %v", m)
	}
}

// emitEDAC against each driver shape: per-DIMM, totals only, and per-DIMM
// counters that could not be compared.
func TestEmitEDACPerDIMMMetrics(t *testing.T) {
	// Per-DIMM: an hour-long window with 6 corrected errors on one DIMM.
	root := copyFixture(t, "edac-epyc")
	before := probe(root)
	before.at = before.at.Add(-time.Hour)
	setCounter(t, root, "mc0/dimm0/dimm_ce_count", "9") // fixture holds 3
	setCounter(t, root, "mc0/ce_count", "9")
	setCounter(t, root, "mc1/dimm0/dimm_ue_count", "1")
	setCounter(t, root, "mc1/ue_count", "1")
	m, rep := emitted(before, probe(root))
	if m["dimm_uncorrected_delta"] != "1" || m["edac_dimms"] != "4" || m["edac_ue_delta"] != "1" {
		t.Errorf("metrics = %v", m)
	}
	// A few milliseconds past the hour: just under 6/h, never more.
	if r, err := strconv.ParseFloat(m["dimm_corrected_per_hour"], 64); err != nil || r > 6 || r < 5.9 {
		t.Errorf("dimm_corrected_per_hour = %q, want about 6", m["dimm_corrected_per_hour"])
	}
	if !rep.measured || rep.ue != 1 {
		t.Errorf("report = %+v", rep)
	}

	// Totals only: positively no per-DIMM answer, so n/a.
	root = copyFixture(t, "edac-xeon")
	before = probe(root)
	m, _ = emitted(before, probe(root))
	if m["dimm_uncorrected_delta"] != "n/a" || m["dimm_corrected_per_hour"] != "n/a" || m["edac_ue_delta"] != "0" {
		t.Errorf("totals-only metrics = %v", m)
	}
	if _, ok := m["edac_dimms"]; ok {
		t.Error("edac_dimms must not be emitted when no DIMM was read")
	}

	// Per-DIMM counters that changed shape: nothing established, so omitted
	// (a gate on them fails closed), while the controller totals stand.
	root = copyFixture(t, "edac-epyc")
	before = probe(root)
	if err := os.RemoveAll(filepath.Join(root, "sys", edacMCDir, "mc0/dimm1")); err != nil {
		t.Fatal(err)
	}
	m, _ = emitted(before, probe(root))
	for _, k := range []string{"dimm_uncorrected_delta", "dimm_corrected_per_hour", "edac_dimms"} {
		if v, ok := m[k]; ok {
			t.Errorf("%s = %q, want it omitted", k, v)
		}
	}
	if m["edac_ue_delta"] != "0" {
		t.Errorf("controller totals lost: %v", m)
	}

	// A per-DIMM counter that went backwards, controllers intact: omitted.
	root = copyFixture(t, "edac-epyc")
	setCounter(t, root, "mc0/dimm0/dimm_ce_count", "9")
	before = probe(root)
	setCounter(t, root, "mc0/dimm0/dimm_ce_count", "0")
	m, _ = emitted(before, probe(root))
	if v, ok := m["dimm_uncorrected_delta"]; ok || m["edac_ue_delta"] != "0" {
		t.Errorf("backwards DIMM counter: dimm_uncorrected_delta=%q (present=%v), metrics=%v", v, ok, m)
	}

	// No EDAC at all: every EDAC metric omitted and the report is unmeasured.
	m, rep = emitted(edacSample{}, edacSample{})
	if rep.measured || len(m) != 1 || m["edac_status"] != "absent" {
		t.Errorf("absent: rep=%+v metrics=%v", rep, m)
	}
}
