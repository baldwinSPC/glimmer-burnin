package main

import (
	"bytes"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/baldwinSPC/glimmer-burnin/pkg/contract"
	"github.com/baldwinSPC/glimmer-burnin/pkg/runner"
)

// withEDAC copies a testdata EDAC tree into the fixture's sysfs root, so a
// test can move its counters without touching the checked-in files.
func withEDAC(t *testing.T, sysfsRoot, fixture string) {
	t.Helper()
	// Walked through an fs.FS rooted at the fixture, so every read stays
	// inside it.
	src := os.DirFS(filepath.Join("testdata", fixture))
	err := fs.WalkDir(src, ".", func(rel string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return os.MkdirAll(filepath.Join(sysfsRoot, filepath.FromSlash(rel)), 0o755)
		}
		b, err := fs.ReadFile(src, rel)
		if err != nil {
			return err
		}
		return os.WriteFile(filepath.Join(sysfsRoot, filepath.FromSlash(rel)), b, 0o644)
	})
	if err != nil {
		t.Fatal(err)
	}
}

func setEDAC(t *testing.T, sysfsRoot, rel, v string) {
	t.Helper()
	mustWrite(t, filepath.Join(sysfsRoot, edacMCDir, rel), v+"\n")
}

// runEDAC runs the whole runner over an EDAC fixture, writing `during` into the
// tree inside the observation window (between the two reads).
func runEDAC(t *testing.T, fixture string, during map[string]string) (runner.Result, string, int) {
	t.Helper()
	f := newE2EFixture(t, healthyGPU(), "0")
	if fixture != "" {
		withEDAC(t, f.cfg.sysfsRoot, fixture)
	}
	f.cfg.sleep = func(time.Duration) {
		for rel, v := range during {
			setEDAC(t, f.cfg.sysfsRoot, rel, v)
		}
	}
	var buf bytes.Buffer
	code := run(f.cfg, &buf)
	return runner.Parse("host-health", buf.String(), code), buf.String(), code
}

func TestProbeEDACReadsDimmAndCsrowLayouts(t *testing.T) {
	root := t.TempDir()
	withEDAC(t, root, "edac-dimm")
	s := probeEDAC(root)
	if !s.present || s.err != nil || len(s.controllers) != 2 || s.controllers["mc0"].ce != 3 {
		t.Fatalf("dimm layout: %+v", s)
	}
	if len(s.detail) != 3 || s.labels["mc1/dimm0"] != "P1 CHANNEL A DIMM 0" {
		t.Errorf("dimm detail = %+v labels = %+v", s.detail, s.labels)
	}

	root = t.TempDir()
	withEDAC(t, root, "edac-csrow")
	s = probeEDAC(root)
	if !s.present || s.err != nil || len(s.controllers) != 1 || len(s.detail) != 2 || s.labels["mc0/csrow0"] != "DIMM_A1" {
		t.Errorf("csrow layout: %+v", s)
	}

	// Totals alone are enough: detail is optional.
	root = t.TempDir()
	setEDAC(t, root, "mc0/ce_count", "0")
	setEDAC(t, root, "mc0/ue_count", "0")
	if s = probeEDAC(root); !s.present || s.err != nil || len(s.detail) != 0 {
		t.Errorf("totals only: %+v", s)
	}
}

// No EDAC controller is never a zero, and it neither fails nor passes the node
// by itself. Nor is it n/a: an empty EDAC directory cannot tell non-ECC RAM
// from an unloaded driver, so the totals are omitted and a gate on them fails
// closed.
func TestEDACAbsentOmitsTheTotals(t *testing.T) {
	res, out, code := runEDAC(t, "", nil)
	if code != exitPass {
		t.Fatalf("exit = %d, want 0:\n%s", code, out)
	}
	for _, name := range []string{"edacCeDelta", "edacUeDelta"} {
		if v, ok := res.Metrics[name]; ok || res.IsUnmeasurable(name) {
			t.Errorf("%s = %q (unmeasurable=%v) with no EDAC controller; it must be omitted", name, v, res.IsUnmeasurable(name))
		}
	}
	if strings.Contains(out, unmeasurableValue) {
		t.Errorf("no EDAC controller must not be declared n/a:\n%s", out)
	}
	if res.Metrics["edacStatus"] != "absent" {
		t.Errorf("edacStatus = %q", res.Metrics["edacStatus"])
	}
}

func TestEDACNewUncorrectedErrorFailsTheNode(t *testing.T) {
	res, out, code := runEDAC(t, "edac-dimm", map[string]string{
		"mc1/ue_count":            "1",
		"mc1/dimm0/dimm_ue_count": "1",
	})
	if code != exitFail || res.Verdict != runner.VerdictFail {
		t.Fatalf("exit = %d verdict = %q, want Fail:\n%s", code, res.Verdict, out)
	}
	if !strings.Contains(res.Message, "edac_ue_delta=1") {
		t.Errorf("verdict does not name the EDAC fault: %q", res.Message)
	}
	want := map[string]string{
		"edacControllers":     "2",
		"edacUeDelta":         "1",
		"edacCeDelta":         "0",
		"edacMc0UeDelta":      "0",
		"edacMc1UeDelta":      "1",
		"edacMc1Dimm0UeDelta": "1",
		"edacMc1Dimm0CeDelta": "0",
		"edacMc0CeDelta":      "0",
		// The worst DIMM, from the same shared edac.go memory-stress uses.
		"dimmUncorrectedDelta": "1",
		"edacDimms":            "3",
	}
	for name, v := range want {
		if got := res.Metrics[name]; got != v {
			t.Errorf("%s = %q, want %q", name, got, v)
		}
	}
	// Slots that did not move are not listed.
	if _, ok := res.Metrics["edacMc0Dimm1CeDelta"]; ok {
		t.Error("an unmoved slot was emitted")
	}
	for name := range res.Metrics {
		if err := contract.ValidateMetricName(name); err != nil {
			t.Errorf("EDAC emitted an invalid name: %v", err)
		}
	}
}

// Corrected growth is evidence: reported per controller and per slot, but it
// does not fail the node on the runner's own authority.
func TestEDACCorrectedGrowthIsEvidence(t *testing.T) {
	res, out, code := runEDAC(t, "edac-csrow", map[string]string{
		"mc0/ce_count":        "6",
		"mc0/csrow0/ce_count": "6",
	})
	if code != exitPass {
		t.Fatalf("exit = %d, want 0:\n%s", code, out)
	}
	for name, v := range map[string]string{
		"edacCeDelta": "5", "edacUeDelta": "0", "edacMc0CeDelta": "5", "edacMc0Csrow0CeDelta": "5",
	} {
		if got := res.Metrics[name]; got != v {
			t.Errorf("%s = %q, want %q", name, got, v)
		}
	}
}

// A counter that went backwards (reset_counters, a driver reload) or cannot be
// read leaves the gated total OUT, so a gate on it fails closed; a controller
// that is still coherent keeps its own figures.
func TestEDACResetOrUnreadableIsNotAZero(t *testing.T) {
	res, out, _ := runEDAC(t, "edac-dimm", map[string]string{"mc0/ce_count": "0", "mc1/ce_count": "2"})
	if res.Metrics["edacStatus"] != "reset" {
		t.Errorf("edacStatus = %q, want reset:\n%s", res.Metrics["edacStatus"], out)
	}
	for _, name := range []string{"edacCeDelta", "edacUeDelta", "edacMc0CeDelta"} {
		if v, ok := res.Metrics[name]; ok || res.IsUnmeasurable(name) {
			t.Errorf("%s = %q after a reset; it must be omitted", name, v)
		}
	}
	if res.Metrics["edacMc1CeDelta"] != "2" {
		t.Errorf("edacMc1CeDelta = %q, want 2", res.Metrics["edacMc1CeDelta"])
	}

	res, out, _ = runEDAC(t, "edac-dimm", map[string]string{"mc1/ue_count": "garbage"})
	if res.Metrics["edacStatus"] != "unreadable" {
		t.Errorf("edacStatus = %q, want unreadable:\n%s", res.Metrics["edacStatus"], out)
	}
	if v, ok := res.Metrics["edacUeDelta"]; ok || res.IsUnmeasurable("edacUeDelta") {
		t.Errorf("edacUeDelta = %q from an unreadable controller; it must be omitted", v)
	}
}

// Under the run-scoped watch, a UE anywhere in the run is an event naming the
// controller and the slot, and the block it lands in fails.
func TestWatchTurnsAnEDACErrorIntoAFailingEvent(t *testing.T) {
	f := newWatchFixture(t)
	withEDAC(t, f.cfg.sysfsRoot, "edac-dimm")
	f.during = func(tick int) {
		if tick == 7 {
			setEDAC(t, f.cfg.sysfsRoot, "mc1/ue_count", "1")
			setEDAC(t, f.cfg.sysfsRoot, "mc1/dimm0/dimm_ue_count", "1")
		}
	}
	out, code := f.watch(t, 12)
	if code != exitFail {
		t.Errorf("exit = %d, want 1", code)
	}
	rep, ok := runner.ParseFaultWatch("host-health", out)
	if !ok {
		t.Fatalf("no block:\n%s", out)
	}
	if rep.Result.Metrics["edacUeDelta"] != "1" || rep.Result.Metrics["edacMc1UeDelta"] != "1" {
		t.Errorf("edac deltas = %v", rep.Result.Metrics)
	}
	var found bool
	for _, e := range rep.Events {
		if e.Source == "counter" && e.Severity == "warn" && e.Device == "mc1" &&
			strings.Contains(e.Detail, "mc1/dimm0 (P1 CHANNEL A DIMM 0) ce +0 ue +1") {
			found = true
		}
	}
	if !found {
		t.Errorf("no EDAC event naming the slot: %+v", rep.Events)
	}
}
