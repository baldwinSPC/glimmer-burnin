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
	err := filepath.WalkDir(src, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(src, p)
		if d.IsDir() {
			return os.MkdirAll(filepath.Join(dst, rel), 0o755)
		}
		b, err := os.ReadFile(p)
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
	if err := os.WriteFile(filepath.Join(root, edacMCDir, rel), []byte(v+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestReadEDACEpycAndXeonLayouts(t *testing.T) {
	snap, ok, err := readEDAC(copyFixture(t, "edac-epyc"))
	if err != nil || !ok {
		t.Fatalf("epyc: ok=%v err=%v", ok, err)
	}
	if len(snap.controllers) != 2 || snap.controllers["mc0"].ce != 3 || len(snap.dimms) != 4 {
		t.Errorf("epyc snapshot = %+v", snap)
	}
	if snap.labels["mc0/dimm0"] != "CPU_SrcID#0_Ha#0_Chan#0_DIMM#0" {
		t.Errorf("label = %q", snap.labels["mc0/dimm0"])
	}

	// Controller totals alone are enough: not every driver exposes DIMMs.
	snap, ok, err = readEDAC(copyFixture(t, "edac-xeon"))
	if err != nil || !ok || len(snap.controllers) != 1 || len(snap.dimms) != 0 {
		t.Errorf("xeon: snap=%+v ok=%v err=%v", snap, ok, err)
	}
}

func TestReadEDACAbsentIsNotZero(t *testing.T) {
	_, ok, err := readEDAC(t.TempDir())
	if ok || err != nil {
		t.Errorf("no EDAC tree: ok=%v err=%v, want ok=false err=nil", ok, err)
	}
	// A controller whose counter is unreadable is an error, not a clean node.
	root := copyFixture(t, "edac-xeon")
	setCounter(t, root, "mc0/ue_count", "garbage")
	if _, _, err := readEDAC(root); err == nil {
		t.Error("garbage counter must be an error")
	}
}

func TestDiffEDAC(t *testing.T) {
	root := copyFixture(t, "edac-epyc")
	before, _, _ := readEDAC(root)
	setCounter(t, root, "mc0/ce_count", "10")
	setCounter(t, root, "mc0/dimm1/dimm_ce_count", "7")
	setCounter(t, root, "mc1/ue_count", "1")
	after, _, _ := readEDAC(root)

	d, ok := diffEDAC(before, after)
	if !ok || d.ce != 7 || d.ue != 1 || d.controllers != 2 {
		t.Fatalf("delta = %+v ok=%v", d, ok)
	}
	if len(d.perDIMM) != 1 || !strings.Contains(d.perDIMM[0], "mc0/dimm1") || !strings.Contains(d.perDIMM[0], "ce +7") {
		t.Errorf("perDIMM = %v", d.perDIMM)
	}

	// A counter that went backwards (reset_counters) is not a delta.
	setCounter(t, root, "mc0/ce_count", "0")
	reset, _, _ := readEDAC(root)
	if _, ok := diffEDAC(after, reset); ok {
		t.Error("a decreasing counter must be untrusted, not wrapped or zeroed")
	}
}

func TestExecuteReportsEDACDeltaAndNAWhenAbsent(t *testing.T) {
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

	// Absent: n/a, never 0.
	_, _, stdout, _ = runExecute(t, cleanRun, 0, nil)
	m = metrics(t, stdout)
	if m["edac_ce_delta"] != "n/a" || m["edac_ue_delta"] != "n/a" {
		t.Errorf("without EDAC the deltas must be n/a, got %v", m)
	}
	if _, ok := m["edac_controllers"]; ok {
		t.Error("edac_controllers must not be emitted when nothing was sampled")
	}
}

func TestDiffEDACReportsTheWorstDIMM(t *testing.T) {
	root := copyFixture(t, "edac-epyc")
	before, _, _ := readEDAC(root)
	setCounter(t, root, "mc0/dimm1/dimm_ce_count", "7")
	setCounter(t, root, "mc0/ce_count", "10")
	setCounter(t, root, "mc1/dimm0/dimm_ue_count", "2")
	setCounter(t, root, "mc1/dimm1/dimm_ue_count", "1")
	setCounter(t, root, "mc1/ue_count", "3")
	after, _, _ := readEDAC(root)

	d, ok := diffEDAC(before, after)
	if !ok || !d.dimmsTrusted || d.dimms != 4 {
		t.Fatalf("delta = %+v ok=%v", d, ok)
	}
	// The worst DIMM, not the sum: two DIMMs with 2 and 1 uncorrected errors
	// are a DIMM with 2, which is what a per-slot gate is about.
	if d.dimmUEMax != 2 || d.dimmCEMax != 7 {
		t.Errorf("dimmUEMax=%d dimmCEMax=%d, want 2 and 7", d.dimmUEMax, d.dimmCEMax)
	}
}

func TestDiffEDACDistrustsDIMMsThatChangedShape(t *testing.T) {
	root := copyFixture(t, "edac-epyc")
	before, _, _ := readEDAC(root)
	if err := os.RemoveAll(filepath.Join(root, edacMCDir, "mc1/dimm1")); err != nil {
		t.Fatal(err)
	}
	after, _, _ := readEDAC(root)
	d, ok := diffEDAC(before, after)
	if !ok {
		t.Fatal("controller totals are intact, so the controller delta stands")
	}
	if d.dimmsTrusted {
		t.Error("a DIMM that vanished mid-run must make the per-DIMM numbers untrusted")
	}

	// A per-DIMM counter that went backwards, controllers intact.
	root = copyFixture(t, "edac-epyc")
	setCounter(t, root, "mc0/dimm0/dimm_ce_count", "9")
	before, _, _ = readEDAC(root)
	setCounter(t, root, "mc0/dimm0/dimm_ce_count", "0")
	after, _, _ = readEDAC(root)
	if d, ok := diffEDAC(before, after); !ok || d.dimmsTrusted {
		t.Errorf("backwards DIMM counter: ok=%v trusted=%v, want ok and untrusted", ok, d.dimmsTrusted)
	}
}

// emitEDAC against each driver shape: per-DIMM, totals only, and per-DIMM
// counters that could not be compared.
func TestEmitEDACPerDIMMMetrics(t *testing.T) {
	run := func(root string, before edacSnapshot) (map[string]string, edacReport) {
		m := map[string]string{}
		rep := emitEDAC(func(k, v string) { m[k] = v }, func(string, ...any) {}, root, before, true)
		return m, rep
	}

	// Per-DIMM: an hour-long window with 6 corrected errors on one DIMM.
	root := copyFixture(t, "edac-epyc")
	before, _, _ := readEDAC(root)
	before.at = before.at.Add(-time.Hour)
	setCounter(t, root, "mc0/dimm0/dimm_ce_count", "9") // fixture holds 3
	setCounter(t, root, "mc0/ce_count", "9")
	setCounter(t, root, "mc1/dimm0/dimm_ue_count", "1")
	setCounter(t, root, "mc1/ue_count", "1")
	m, rep := run(root, before)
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
	before, _, _ = readEDAC(root)
	m, _ = run(root, before)
	if m["dimm_uncorrected_delta"] != "n/a" || m["dimm_corrected_per_hour"] != "n/a" || m["edac_ue_delta"] != "0" {
		t.Errorf("totals-only metrics = %v", m)
	}
	if _, ok := m["edac_dimms"]; ok {
		t.Error("edac_dimms must not be emitted when no DIMM was read")
	}

	// Per-DIMM counters that changed shape: nothing established, so omitted
	// (a gate on them fails closed), while the controller totals stand.
	root = copyFixture(t, "edac-epyc")
	before, _, _ = readEDAC(root)
	if err := os.RemoveAll(filepath.Join(root, edacMCDir, "mc0/dimm1")); err != nil {
		t.Fatal(err)
	}
	m, _ = run(root, before)
	for _, k := range []string{"dimm_uncorrected_delta", "dimm_corrected_per_hour", "edac_dimms"} {
		if v, ok := m[k]; ok {
			t.Errorf("%s = %q, want it omitted", k, v)
		}
	}
	if m["edac_ue_delta"] != "0" {
		t.Errorf("controller totals lost: %v", m)
	}

	// No before-snapshot: every EDAC metric is n/a and the report is unmeasured.
	m = map[string]string{}
	rep = emitEDAC(func(k, v string) { m[k] = v }, func(string, ...any) {}, root, edacSnapshot{}, false)
	if rep.measured || m["dimm_uncorrected_delta"] != "n/a" || m["edac_ue_delta"] != "n/a" {
		t.Errorf("unmeasured: rep=%+v metrics=%v", rep, m)
	}
}
