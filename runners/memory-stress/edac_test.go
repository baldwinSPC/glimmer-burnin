// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package main

import (
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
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
