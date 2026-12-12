// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/baldwinSPC/glimmer-burnin/pkg/contract"
	"github.com/baldwinSPC/glimmer-burnin/pkg/runner"
)

// Fixtures follow the kernel's own output formats, quoted in amdras.go:
// amdgpu_ras.c (amdgpu_ras_sysfs_read, amdgpu_ras_sysfs_badpages_read),
// drivers/pci/pci-sysfs.c (current_/max_link_*), amdgpu_ucode.c
// (FW_VERSION_ATTR). They are written from upstream source, not captured from
// an Instinct part.

// rasCard is one fixture amdgpu device laid out as real sysfs lays it out: the
// device directory sits under its port in /sys/devices, and
// class/drm/cardN/device is a symlink to it.
type rasCard struct {
	card, bdf string
	// ras maps a file under ras/ to its contents; nil means no ras/ at all.
	ras map[string]string
	// link is {current_speed, current_width, max_speed, max_width}; nil means
	// no link files at all.
	link  []string
	fw    map[string]string
	vbios string
}

const (
	gen5 = "32.0 GT/s PCIe"
	gen4 = "16.0 GT/s PCIe"
)

func fullLink() []string { return []string{gen5, "16", gen5, "16"} }

// instinctRAS is a healthy card's ras/ tree in the formats amdgpu_ras.c
// prints: `de` on UMC only, and an empty bad-page list.
func instinctRAS(umcUE, umcDE, badPages string) map[string]string {
	return map[string]string{
		"umc_err_count":       "ue: " + umcUE + "\nce: 0\nde: " + umcDE + "\n",
		"gfx_err_count":       "ue: 0\nce: 0\n",
		"sdma_err_count":      "ue: 0\nce: 0\n",
		"xgmi_wafl_err_count": "ue: 0\nce: 0\n",
		"pcie_bif_err_count":  "ue: 0\nce: 0\n",
		"gpu_vram_bad_pages":  badPages,
		"features":            "feature mask: 0x000001ff\n",
	}
}

func writeRASCards(t *testing.T, root string, cards []rasCard) {
	t.Helper()
	drv := filepath.Join(root, "bus", "pci", "drivers", "amdgpu")
	if err := os.MkdirAll(drv, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, c := range cards {
		port := filepath.Join(root, "devices", "pci0000:00", "port-"+c.card)
		dev := filepath.Join(port, c.bdf)
		if err := os.MkdirAll(dev, 0o755); err != nil {
			t.Fatal(err)
		}
		linkPath := filepath.Join(dev, "driver")
		if _, err := os.Lstat(linkPath); err != nil {
			if err := os.Symlink(drv, linkPath); err != nil {
				t.Fatal(err)
			}
		}
		cardDir := filepath.Join(root, "class", "drm", c.card)
		if err := os.MkdirAll(cardDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Lstat(filepath.Join(cardDir, "device")); err != nil {
			if err := os.Symlink(dev, filepath.Join(cardDir, "device")); err != nil {
				t.Fatal(err)
			}
		}
		_ = os.RemoveAll(filepath.Join(dev, "ras"))
		for name, body := range c.ras {
			mustWrite(t, filepath.Join(dev, "ras", name), body)
		}
		for _, f := range []string{"current_link_speed", "current_link_width", "max_link_speed", "max_link_width"} {
			_ = os.Remove(filepath.Join(dev, f))
		}
		if c.link != nil {
			mustWrite(t, filepath.Join(dev, "current_link_speed"), c.link[0]+"\n")
			mustWrite(t, filepath.Join(dev, "current_link_width"), c.link[1]+"\n")
			mustWrite(t, filepath.Join(dev, "max_link_speed"), c.link[2]+"\n")
			mustWrite(t, filepath.Join(dev, "max_link_width"), c.link[3]+"\n")
		}
		for name, v := range c.fw {
			mustWrite(t, filepath.Join(dev, "fw_version", name+"_fw_version"), v+"\n")
		}
		if c.vbios != "" {
			mustWrite(t, filepath.Join(dev, "vbios_version"), c.vbios+"\n")
		}
	}
}

func mi300(card, bdf string, ras map[string]string) rasCard {
	return rasCard{
		card: card, bdf: bdf, ras: ras, link: fullLink(),
		fw:    map[string]string{"smc": "0x00557300", "sos": "0x00240043"},
		vbios: "113-M3000100-102",
	}
}

// windowed probes, applies `during` to the tree, probes again and emits.
func windowed(t *testing.T, before []rasCard, during []rasCard) *emitter {
	t.Helper()
	t.Setenv(envBadPageThreshold, "")
	root := t.TempDir()
	writeRASCards(t, root, before)
	s0 := probeAMDRAS(root)
	if during != nil {
		writeRASCards(t, root, during)
	}
	s1 := probeAMDRAS(root)
	out := newEmitter()
	emitAMDRAS(out, s0, s1)
	return out
}

func wantKey(t *testing.T, out *emitter, key, want string) {
	t.Helper()
	got, ok := out.get(key)
	if want == "" {
		if ok {
			t.Errorf("%s = %q, want it OMITTED", key, got)
		}
		return
	}
	if !ok {
		t.Errorf("%s missing, want %q", key, want)
		return
	}
	if got != want {
		t.Errorf("%s = %q, want %q", key, got, want)
	}
}

func TestAHealthyInstinctNodeMeasuresZeroOnEveryWindowGate(t *testing.T) {
	cards := []rasCard{
		mi300("card0", "0000:c1:00.0", instinctRAS("0", "0", "")),
		mi300("card1", "0000:c2:00.0", instinctRAS("0", "0", "")),
	}
	out := windowed(t, cards, nil)
	for _, k := range []string{keyAMDRASUncorrectedWindow, keyAMDRASDeferredWindow, keyAMDBadPagesWindow, keyPCIeLinkWidthDeficit, keyPCIeLinkGenDeficit} {
		wantKey(t, out, k, "0")
	}
	wantKey(t, out, "amd_pcie_link_below_max", "none")
	wantKey(t, out, "amd_ras_nonzero_blocks", "none")
	wantKey(t, out, "amd_ras_window_blocks", "none")
	wantKey(t, out, "amd_bad_pages_total", "0")
	wantKey(t, out, "amd_vbios_version", "113-M3000100-102")
	wantKey(t, out, "amd_fw_versions", "smc:0x00557300,sos:0x00240043")
	wantKey(t, out, "amd_fw_mismatched", "0")
	if code, _ := decide(out); code != exitPass {
		t.Errorf("decide = %d, want pass", code)
	}
}

func TestANewUncorrectableErrorFailsAndNamesTheCardAndBlock(t *testing.T) {
	// An OLD error is history, so the before state carries one already; only
	// the new one may fail the node.
	before := []rasCard{
		mi300("card0", "0000:c1:00.0", instinctRAS("1", "0", "")),
		mi300("card1", "0000:c2:00.0", instinctRAS("0", "0", "")),
	}
	during := []rasCard{
		mi300("card0", "0000:c1:00.0", instinctRAS("1", "0", "")),
		mi300("card1", "0000:c2:00.0", instinctRAS("0", "0", "")),
	}
	during[1].ras["xgmi_wafl_err_count"] = "ue: 2\nce: 5\n"

	out := windowed(t, before, during)
	wantKey(t, out, keyAMDRASUncorrectedWindow, "2")
	wantKey(t, out, "amd_ras_corrected_window", "5")
	wantKey(t, out, "amd_ras_window_blocks", "0000:c2:00.0/xgmi_wafl ue+2 ce+5 de+0")
	if v, _ := out.get("amd_ras_nonzero_blocks"); !strings.Contains(v, "0000:c1:00.0/umc ue:1") {
		t.Errorf("the lifetime per-block evidence lost card0's old error: %q", v)
	}
	if code, verdict := decide(out); code != exitFail || !strings.Contains(verdict, keyAMDRASUncorrectedWindow+"=2") {
		t.Errorf("decide = %d %q, want a fail naming the window counter", code, verdict)
	}
}

func TestAnOldUncorrectableErrorAloneDoesNotFailTheWindowGate(t *testing.T) {
	cards := []rasCard{mi300("card0", "0000:c1:00.0", instinctRAS("3", "4", ""))}
	out := windowed(t, cards, nil)
	wantKey(t, out, keyAMDRASUncorrectedWindow, "0")
	wantKey(t, out, keyAMDRASDeferredWindow, "0")
	wantKey(t, out, "amd_ras_deferred", "4")
}

func TestANewDeferredErrorFails(t *testing.T) {
	before := []rasCard{mi300("card0", "0000:c1:00.0", instinctRAS("0", "0", ""))}
	during := []rasCard{mi300("card0", "0000:c1:00.0", instinctRAS("0", "3", ""))}
	out := windowed(t, before, during)
	wantKey(t, out, keyAMDRASDeferredWindow, "3")
	wantKey(t, out, keyAMDRASUncorrectedWindow, "0")
	if code, _ := decide(out); code != exitFail {
		t.Errorf("decide = %d, want fail on a new deferred error", code)
	}
}

func TestAKernelThatPrintsNoDeferredCountDeclaresItUnmeasurable(t *testing.T) {
	// Older kernels print only ue/ce, even for UMC. That is the interface
	// missing, so `n/a` — never a zero nobody measured.
	ras := instinctRAS("0", "0", "")
	ras["umc_err_count"] = "ue: 0\nce: 0\n"
	out := windowed(t, []rasCard{mi300("card0", "0000:c1:00.0", ras)}, nil)
	wantKey(t, out, keyAMDRASDeferredWindow, unmeasurableValue)
	wantKey(t, out, keyAMDRASUncorrectedWindow, "0")
}

func TestANewBadPageFails(t *testing.T) {
	old := "0x00000001 : 0x00001000 : R\n"
	before := []rasCard{mi300("card0", "0000:c1:00.0", instinctRAS("0", "0", old))}
	during := []rasCard{mi300("card0", "0000:c1:00.0", instinctRAS("0", "0", old+"0x00000002 : 0x00001000 : P\n"))}
	out := windowed(t, before, during)
	wantKey(t, out, keyAMDBadPagesWindow, "1")
	wantKey(t, out, "amd_bad_pages_total", "2")
	if code, _ := decide(out); code != exitFail {
		t.Errorf("decide = %d, want fail on a newly retired page", code)
	}
}

func TestAnUnrecognisedBadPageLineIsOmittedNotCounted(t *testing.T) {
	out := windowed(t, []rasCard{mi300("card0", "0000:c1:00.0", instinctRAS("0", "0", "0x00000001 : 0x00001000 : Q\n"))}, nil)
	wantKey(t, out, keyAMDBadPagesWindow, "")
	wantKey(t, out, "amd_bad_pages_total", "")
}

func TestNoBadPageListOnAnyCardIsUnmeasurable(t *testing.T) {
	ras := instinctRAS("0", "0", "")
	delete(ras, "gpu_vram_bad_pages")
	out := windowed(t, []rasCard{mi300("card0", "0000:c1:00.0", ras)}, nil)
	wantKey(t, out, keyAMDBadPagesWindow, unmeasurableValue)
}

func TestAQueryTheKernelCouldNotAnswerIsOmitted(t *testing.T) {
	// amdgpu_ras_sysfs_read prints this when the RAS query is not ready. It is
	// the kernel saying it could not look, not a zero and not "no RAS here".
	ras := instinctRAS("0", "0", "")
	ras["umc_err_count"] = "Query currently inaccessible\n"
	out := windowed(t, []rasCard{mi300("card0", "0000:c1:00.0", ras)}, nil)
	wantKey(t, out, keyAMDRASUncorrectedWindow, "")
	wantKey(t, out, keyAMDRASDeferredWindow, "")
}

func TestSomeCardsWithRASAndSomeWithoutIsOmittedNotDeclared(t *testing.T) {
	out := windowed(t, []rasCard{
		mi300("card0", "0000:c1:00.0", instinctRAS("0", "0", "")),
		mi300("card1", "0000:c2:00.0", nil),
	}, nil)
	wantKey(t, out, keyAMDRASUncorrectedWindow, "")
	wantKey(t, out, keyAMDBadPagesWindow, "")
}

func TestAnAPUWithNoRASAndNoLinkDeclaresEveryGateUnmeasurable(t *testing.T) {
	// gfx1151 as measured on #317: no ras/ directory, no RAS TA. A positive
	// fact about the part: `n/a`, which can never satisfy a Required gate.
	apu := rasCard{card: "card0", bdf: "0000:c2:00.0"}
	out := windowed(t, []rasCard{apu}, nil)
	for _, k := range []string{keyAMDRASUncorrectedWindow, keyAMDRASDeferredWindow, keyAMDBadPagesWindow,
		keyAMDBadPagesOverThreshold, keyPCIeLinkWidthDeficit, keyPCIeLinkGenDeficit} {
		wantKey(t, out, k, unmeasurableValue)
	}
	if _, verdict := decide(out); !strings.Contains(verdict, "unmeasurable") {
		t.Errorf("verdict = %q: with nothing else measured the node must be unjudged, naming what was unmeasurable", verdict)
	}
}

func TestANarrowLinkFails(t *testing.T) {
	c := mi300("card0", "0000:c1:00.0", instinctRAS("0", "0", ""))
	c.link = []string{gen5, "8", gen5, "16"}
	out := windowed(t, []rasCard{c}, nil)
	wantKey(t, out, keyPCIeLinkWidthDeficit, "8")
	wantKey(t, out, keyPCIeLinkGenDeficit, "0")
	wantKey(t, out, "amd_pcie_link_below_max", "0000:c1:00.0 x8<x16")
	if code, verdict := decide(out); code != exitFail || !strings.Contains(verdict, keyPCIeLinkWidthDeficit+"=8") {
		t.Errorf("decide = %d %q, want a fail on a x8 link to an x16 card", code, verdict)
	}
}

func TestALinkThatNarrowedDuringTheWindowFails(t *testing.T) {
	c := mi300("card0", "0000:c1:00.0", instinctRAS("0", "0", ""))
	d := c
	d.link = []string{gen5, "4", gen5, "16"}
	out := windowed(t, []rasCard{c}, []rasCard{d})
	wantKey(t, out, keyPCIeLinkWidthDeficit, "12")
}

func TestASlowLinkIsEvidenceNotAFault(t *testing.T) {
	// PCIe power management retrains an idle link to a lower speed. A passive
	// read of a healthy idle card is routinely below max, so speed is recorded
	// and never gated; width does not power-manage and stays the gate.
	c := mi300("card0", "0000:c1:00.0", instinctRAS("0", "0", ""))
	c.link = []string{"2.5 GT/s PCIe", "16", gen5, "16"}
	out := windowed(t, []rasCard{c}, nil)
	wantKey(t, out, keyPCIeLinkGenDeficit, "29.5")
	wantKey(t, out, keyPCIeLinkWidthDeficit, "0")
	wantKey(t, out, "amd_pcie_link_below_max", "0000:c1:00.0 2.5GT/s<32GT/s")
	if code, verdict := decide(out); code != exitPass {
		t.Errorf("decide = %d %q, want pass: a downtrained idle link is not a fault", code, verdict)
	}
}

func TestTheWorstCardSetsTheDeficit(t *testing.T) {
	a := mi300("card0", "0000:c1:00.0", instinctRAS("0", "0", ""))
	b := mi300("card1", "0000:c2:00.0", instinctRAS("0", "0", ""))
	b.link = []string{gen5, "8", gen5, "16"}
	out := windowed(t, []rasCard{a, b}, nil)
	wantKey(t, out, keyPCIeLinkWidthDeficit, "8")
}

func TestAnUnknownLinkSpeedOmitsOnlyTheSpeed(t *testing.T) {
	c := mi300("card0", "0000:c1:00.0", instinctRAS("0", "0", ""))
	c.link = []string{"Unknown", "16", gen5, "16"}
	out := windowed(t, []rasCard{c}, nil)
	wantKey(t, out, keyPCIeLinkGenDeficit, "")
	wantKey(t, out, keyPCIeLinkWidthDeficit, "0")
}

func TestAnotherProbesLinkReadingIsNotOverwritten(t *testing.T) {
	// The NVIDIA path writes the same names. One node, one reading per name.
	c := mi300("card0", "0000:c1:00.0", instinctRAS("0", "0", ""))
	c.link = []string{gen5, "8", gen5, "16"}
	root := t.TempDir()
	writeRASCards(t, root, []rasCard{c})
	s := probeAMDRAS(root)
	out := newEmitter()
	out.setInt(keyPCIeLinkWidthDeficit, 0)
	emitAMDRAS(out, s, s)
	wantKey(t, out, keyPCIeLinkWidthDeficit, "0")
}

// --- the bad-page (RMA) threshold -----------------------------------------

const twoPages = "0x00000001 : 0x00001000 : R\n0x00000002 : 0x00001000 : R\n"

func thresholdRun(t *testing.T, env, moduleParam, vram, pages string) *emitter {
	t.Helper()
	t.Setenv(envBadPageThreshold, env)
	root := t.TempDir()
	c := mi300("card0", "0000:c1:00.0", instinctRAS("0", "0", pages))
	writeRASCards(t, root, []rasCard{c})
	if moduleParam != "" {
		mustWrite(t, filepath.Join(root, "module", "amdgpu", "parameters", "bad_page_threshold"), moduleParam+"\n")
	}
	if vram != "" {
		mustWrite(t, filepath.Join(root, "devices", "pci0000:00", "port-card0", "0000:c1:00.0", "mem_info_vram_total"), vram+"\n")
	}
	s := probeAMDRAS(root)
	out := newEmitter()
	emitAMDRAS(out, s, s)
	return out
}

func TestACardAtAnEnvThresholdFails(t *testing.T) {
	out := thresholdRun(t, "2", "", "", twoPages)
	wantKey(t, out, keyAMDBadPagesOverThreshold, "1")
	wantKey(t, out, "amd_bad_page_threshold", "2")
	wantKey(t, out, "amd_bad_page_threshold_source", "env")
	if code, _ := decide(out); code != exitFail {
		t.Errorf("decide = %d, want fail at the threshold", code)
	}
}

func TestACardBelowTheThresholdPasses(t *testing.T) {
	out := thresholdRun(t, "3", "", "", twoPages)
	wantKey(t, out, keyAMDBadPagesOverThreshold, "0")
}

func TestTheModuleParameterIsTheDefault(t *testing.T) {
	out := thresholdRun(t, "", "2", "", twoPages)
	wantKey(t, out, keyAMDBadPagesOverThreshold, "1")
	wantKey(t, out, "amd_bad_page_threshold_source", "module-param")
}

func TestTheDriverFormulaIsOnePagePer100MiB(t *testing.T) {
	// amdgpu.bad_page_threshold=-2: VRAM / RAS_BAD_PAGE_COVER (100 MiB).
	out := thresholdRun(t, "", "-2", "209715200", twoPages) // 200 MiB -> 2 pages
	wantKey(t, out, "amd_bad_page_threshold", "2")
	wantKey(t, out, keyAMDBadPagesOverThreshold, "1")
	wantKey(t, out, "amd_bad_page_threshold_source", "module-param formula")

	big := thresholdRun(t, "formula", "", "206158430208", twoPages) // 192 GiB
	wantKey(t, big, "amd_bad_page_threshold", "1966")
	wantKey(t, big, keyAMDBadPagesOverThreshold, "0")
}

func TestTheFormulaWithoutAVRAMSizeIsOmitted(t *testing.T) {
	out := thresholdRun(t, "formula", "", "", twoPages)
	wantKey(t, out, keyAMDBadPagesOverThreshold, "")
}

func TestNoConfiguredThresholdIsUnmeasurableNotAPass(t *testing.T) {
	// The driver default (-1) derives its threshold from reserved memory that
	// sysfs does not expose, so there is nothing to reproduce: n/a.
	for _, r := range []struct{ env, param string }{{"", "-1"}, {"", ""}, {"none", "5"}, {"", "0"}} {
		out := thresholdRun(t, r.env, r.param, "", twoPages)
		wantKey(t, out, keyAMDBadPagesOverThreshold, unmeasurableValue)
		wantKey(t, out, "amd_bad_page_threshold_source", "none")
	}
}

func TestAnInvalidThresholdIsOmittedAndExplained(t *testing.T) {
	out := thresholdRun(t, "lots", "", "", twoPages)
	wantKey(t, out, keyAMDBadPagesOverThreshold, "")
	wantKey(t, out, "amd_bad_page_threshold_source", "invalid "+envBadPageThreshold+" lots")
}

func TestMixedFirmwareAcrossCardsIsRecorded(t *testing.T) {
	a := mi300("card0", "0000:c1:00.0", instinctRAS("0", "0", ""))
	b := mi300("card1", "0000:c2:00.0", instinctRAS("0", "0", ""))
	b.fw = map[string]string{"smc": "0x00557400", "sos": "0x00240043"}
	out := windowed(t, []rasCard{a, b}, nil)
	wantKey(t, out, "amd_fw_versions", "smc:0x00557300|0x00557400,sos:0x00240043")
	wantKey(t, out, "amd_fw_mismatched", "1")
}

func TestANodeWithNoAMDCardEmitsNoAMDRASKeys(t *testing.T) {
	out := newEmitter()
	s := probeAMDRAS(amdFixture(t, []amdCard{{name: "card0", driver: "nvidia"}}))
	emitAMDRAS(out, s, s)
	if len(out.order) != 0 {
		t.Errorf("emitted %v on a node with no amdgpu card", out.order)
	}
}

// The seam: the new keys reach the operator under registered, thresholdable
// canonical names, and a new uncorrectable error during a real run() fails it.
func TestAMDWindowGatesReachTheParserAsRegisteredAcceptanceMetrics(t *testing.T) {
	t.Setenv(envBadPageThreshold, "10")
	f := newE2EFixture(t, nil, "0")
	root := f.cfg.sysfsRoot
	writeRASCards(t, root, []rasCard{mi300("card0", "0000:c1:00.0", instinctRAS("0", "0", ""))})
	f.cfg.sleep = func(time.Duration) {
		writeRASCards(t, root, []rasCard{mi300("card0", "0000:c1:00.0", instinctRAS("1", "0", ""))})
	}

	var buf bytes.Buffer
	code := run(f.cfg, &buf)
	res := runner.Parse("host-health", buf.String(), code)
	if len(res.InvalidNames) != 0 {
		t.Errorf("invalid names: %v", res.InvalidNames)
	}
	want := map[string]string{
		"amdRasUncorrectedWindow":  "1",
		"amdRasDeferredWindow":     "0",
		"amdBadPagesWindow":        "0",
		"pcieLinkWidthDeficit":     "0",
		"amdBadPagesOverThreshold": "0",
	}
	for name, v := range want {
		if got := res.Metrics[name]; got != v {
			t.Errorf("%s = %q, want %q\n%s", name, got, v, buf.String())
		}
		if !contract.SafeToThresholdOn(name) {
			t.Errorf("%s is not thresholdable", name)
		}
	}
	for _, label := range []string{"amdRasNonzeroBlocks", "amdRasWindowBlocks", "amdPcieLinkBelowMax", "amdBadPageThresholdSource", "amdVbiosVersion", "amdFwVersions"} {
		if _, ok := res.Metrics[label]; !ok {
			t.Errorf("%s not emitted", label)
		}
		if contract.SafeToThresholdOn(label) {
			t.Errorf("%s is a label and must be registered Evidence", label)
		}
	}
	if res.Verdict != runner.VerdictFail {
		t.Errorf("verdict = %q, want Fail on a new uncorrectable error", res.Verdict)
	}
}
