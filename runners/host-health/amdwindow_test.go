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

// amdOnlyNode turns the e2e fixture into a node positively without NVIDIA
// hardware: every PCI function has a readable non-NVIDIA vendor, /sys/module
// lists amdgpu and no nvidia, and nvidia-smi is absent (newE2EFixture's nil).
func amdOnlyNode(t *testing.T, f *e2eFixture) {
	t.Helper()
	root := f.cfg.sysfsRoot
	devs, _ := filepath.Glob(filepath.Join(root, "bus", "pci", "devices", "*"))
	for _, d := range devs {
		if _, err := os.Stat(filepath.Join(d, "vendor")); os.IsNotExist(err) {
			mustWrite(t, filepath.Join(d, "vendor"), "0x1022\n")
		}
	}
	mustWrite(t, filepath.Join(root, "bus", "pci", "devices", "0000:c2:00.0", "vendor"), "0x1002\n")
	mustWrite(t, filepath.Join(root, "bus", "pci", "devices", "0000:c2:00.0", "class"), "0x030000\n")
	mustWrite(t, filepath.Join(root, "module", "amdgpu", "parameters", rasEnableParam), "-1\n")
}

// addAPU adds a gfx1151-shaped device: amdgpu-bound, display class 0x0300, no
// ras/ directory.
func addAPU(t *testing.T, root string) {
	t.Helper()
	card := filepath.Join(root, "class", "drm", "card0", "device")
	mustWrite(t, filepath.Join(card, "class"), "0x030000\n")
	drv := filepath.Join(root, "bus", "pci", "drivers", "amdgpu")
	if err := os.MkdirAll(drv, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(drv, filepath.Join(card, "driver")); err != nil {
		t.Fatal(err)
	}
}

func runE2E(t *testing.T, f *e2eFixture) (int, string, runner.Result) {
	t.Helper()
	var buf bytes.Buffer
	code := run(f.cfg, &buf)
	return code, buf.String(), runner.Parse("host-health", buf.String(), code)
}

// (1) An Xid is NVIDIA's; on a node with none, the count is n/a, not 0.
func TestXidCountsAreUnmeasurableOnANodeWithNoNVIDIAHardware(t *testing.T) {
	f := newE2EFixture(t, nil, "0")
	amdOnlyNode(t, f)
	code, out, res := runE2E(t, f)
	if code != exitPass {
		t.Fatalf("exit = %d, want pass\n%s", code, out)
	}
	for _, want := range []string{"xid_count=n/a\n", "xid_fatal_count=n/a\n", "xid_preexisting=n/a\n", "xid_unmeasurable_reason="} {
		if !strings.Contains(out, want) {
			t.Errorf("output missing %q:\n%s", want, out)
		}
	}
	for _, name := range []string{"xidEvents", "xidFatalEvents", "xidPreexisting"} {
		if !res.IsUnmeasurable(name) {
			t.Errorf("%s did not reach the parser as unmeasurable", name)
		}
	}
	// The amdgpu counters from the same scan are real measurements.
	if res.Metrics["amdgpuFatalEvents"] != "0" {
		t.Errorf("amdgpuFatalEvents = %q, want 0", res.Metrics["amdgpuFatalEvents"])
	}
}

// Each leg of the determination is required; failing any one keeps the old,
// measured 0.
func TestXidStaysMeasuredUnlessNoNVIDIAIsEstablished(t *testing.T) {
	cases := map[string]func(t *testing.T, f *e2eFixture){
		"nvidia module loaded": func(t *testing.T, f *e2eFixture) {
			if err := os.MkdirAll(filepath.Join(f.cfg.sysfsRoot, "module", "nvidia"), 0o755); err != nil {
				t.Fatal(err)
			}
		},
		"nvgpu module loaded": func(t *testing.T, f *e2eFixture) {
			if err := os.MkdirAll(filepath.Join(f.cfg.sysfsRoot, "module", "nvgpu"), 0o755); err != nil {
				t.Fatal(err)
			}
		},
		"a PCI vendor unreadable": func(t *testing.T, f *e2eFixture) {
			if err := os.MkdirAll(filepath.Join(f.cfg.sysfsRoot, "bus", "pci", "devices", "0000:09:00.0"), 0o755); err != nil {
				t.Fatal(err)
			}
		},
		"no /sys/module": func(t *testing.T, f *e2eFixture) {
			if err := os.RemoveAll(filepath.Join(f.cfg.sysfsRoot, "module")); err != nil {
				t.Fatal(err)
			}
		},
		"nvidia-smi answers": func(t *testing.T, f *e2eFixture) {
			f.cfg.run = fakeSMI(healthyGPU())
		},
	}
	for name, spoil := range cases {
		t.Run(name, func(t *testing.T) {
			f := newE2EFixture(t, nil, "0")
			amdOnlyNode(t, f)
			spoil(t, f)
			_, out, _ := runE2E(t, f)
			if !strings.Contains(out, "xid_count=0\n") || strings.Contains(out, "xid_unmeasurable_reason=") {
				t.Errorf("want a measured xid_count=0 and no declaration:\n%s", out)
			}
		})
	}
}

// A scan that could not run is still an omission, never a declaration.
func TestXidIsOmittedNotDeclaredWhenTheScanCouldNotRun(t *testing.T) {
	f := newE2EFixture(t, nil, "0")
	amdOnlyNode(t, f)
	f.cfg.kmsgPath = filepath.Join(f.cfg.sysfsRoot, "no-such-kmsg")
	f.cfg.kernLogPaths = nil
	_, out, _ := runE2E(t, f)
	if strings.Contains(out, "xid_count=") {
		t.Errorf("xid_count must be omitted when the scan did not run:\n%s", out)
	}
}

// An Xid line on a node that "has no NVIDIA" means the determination was wrong
// somewhere; the measured count wins.
func TestAnXidSeenOnANoNVIDIANodeIsStillCounted(t *testing.T) {
	f := newE2EFixture(t, nil, "0")
	amdOnlyNode(t, f)
	f.logDuringWindow(t, "3,9,9,-;NVRM: Xid (PCI:0000:01:00): 13, pid=1\n")
	code, out, _ := runE2E(t, f)
	if code != exitFail || !strings.Contains(out, "xid_count=1\n") {
		t.Errorf("exit %d; want the Xid counted and failing:\n%s", code, out)
	}
}

// (2) A display-class APU with no ras/, on a node with no NVIDIA, is the
// accelerator: eccErrors and the row-remap gates are n/a, with a reason.
func TestADisplayClassAPUWithoutRASDeclaresItsCountersOnANoNVIDIANode(t *testing.T) {
	f := newE2EFixture(t, nil, "0")
	amdOnlyNode(t, f)
	addAPU(t, f.cfg.sysfsRoot)
	code, out, res := runE2E(t, f)
	if code != exitPass {
		t.Fatalf("exit = %d, want pass\n%s", code, out)
	}
	for _, want := range []string{"amd_gpus=1\n", keyECCErrors + "=n/a\n", keyRowsRemappedFailure + "=n/a\n", "amd_ras_unmeasurable_reason="} {
		if !strings.Contains(out, want) {
			t.Errorf("output missing %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "amd_integrated_gpus_ignored=") {
		t.Errorf("the APU was still set aside:\n%s", out)
	}
	if !res.IsUnmeasurable("eccUncorrectedLifetime") {
		t.Error("eccUncorrectedLifetime did not reach the parser as unmeasurable")
	}
}

// #600 still holds, and ras_enable=0 is "switched off", not "has none".
func TestADisplayClassDeviceStaysSetAsideUnlessThePartPositivelyHasNoRAS(t *testing.T) {
	cases := map[string]func(t *testing.T, f *e2eFixture){
		"ras disabled by module parameter": func(t *testing.T, f *e2eFixture) {
			mustWrite(t, filepath.Join(f.cfg.sysfsRoot, "module", "amdgpu", "parameters", rasEnableParam), "0\n")
		},
		"ras_enable unreadable": func(t *testing.T, f *e2eFixture) {
			if err := os.Remove(filepath.Join(f.cfg.sysfsRoot, "module", "amdgpu", "parameters", rasEnableParam)); err != nil {
				t.Fatal(err)
			}
		},
		"nvidia module loaded": func(t *testing.T, f *e2eFixture) {
			if err := os.MkdirAll(filepath.Join(f.cfg.sysfsRoot, "module", "nvidia"), 0o755); err != nil {
				t.Fatal(err)
			}
		},
	}
	for name, spoil := range cases {
		t.Run(name, func(t *testing.T) {
			f := newE2EFixture(t, nil, "0")
			amdOnlyNode(t, f)
			addAPU(t, f.cfg.sysfsRoot)
			spoil(t, f)
			_, out, _ := runE2E(t, f)
			if strings.Contains(out, keyECCErrors+"=") || strings.Contains(out, "amd_gpus=") {
				t.Errorf("the device stood in for the accelerator:\n%s", out)
			}
			if !strings.Contains(out, "amd_integrated_gpus_ignored=1\n") {
				t.Errorf("want the device set aside:\n%s", out)
			}
		})
	}
}

// (3) Page faults: counted from pkg/kernsig's class, zero included, and not a
// runner fault on their own.
func TestAMDGPUPageFaultStormIsCountedAndGateable(t *testing.T) {
	found := false
	for _, s := range kmwAMDGPUSigs {
		if s.class == amdgpuPageFaultClass {
			found = true
		}
	}
	if !found {
		t.Fatalf("pkg/kernsig has no %q row; the counter would read 0 forever", amdgpuPageFaultClass)
	}

	f := newE2EFixture(t, healthyGPU(), "0")
	f.logDuringWindow(t, strings.Repeat("3,10,9,-;"+fxPageFault+"\n", 3))
	code, out, res := runE2E(t, f)
	if code != exitPass {
		t.Fatalf("exit = %d, want pass (a storm is the profile's call)\n%s", code, out)
	}
	if res.Metrics["amdgpuPageFaultEvents"] != "3" {
		t.Errorf("amdgpuPageFaultEvents = %q, want 3\n%s", res.Metrics["amdgpuPageFaultEvents"], out)
	}
	if !contract.SafeToThresholdOn("amdgpuPageFaultEvents") {
		t.Error("amdgpuPageFaultEvents must be gateable")
	}

	quiet := newE2EFixture(t, healthyGPU(), "0")
	if _, out, _ := runE2E(t, quiet); !strings.Contains(out, keyAMDGPUPageFaultCount+"=0\n") {
		t.Errorf("a completed scan with no faults must print 0:\n%s", out)
	}
}

// fenceInfo renders a two-ring amdgpu_fence_info with the gfx ring's Last
// reset set to reset.
func fenceInfo(reset string) string {
	return `--- ring 0 (gfx_0.0.0) ---
Last signaled fence          0x00000010
Last emitted                 0x00000010
Last signaled trailing fence 0x00000000
Last emitted                 0x00000000
Last preempted               0x00000000
Last reset                   ` + reset + `
Last both                    0x00000000
--- ring 1 (comp_1.0.0) ---
Last signaled fence          0x00000004
Last emitted                 0x00000004
`
}

func TestFenceInfoCountsRingsResetDuringTheWindow(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "kernel", "debug", "dri", "0", "amdgpu_fence_info")
	mustWrite(t, path, fenceInfo("0x00000000"))
	// The same device under an alias must not be counted twice.
	if err := os.Symlink(filepath.Join(root, "kernel", "debug", "dri", "0"), filepath.Join(root, "kernel", "debug", "dri", "1")); err != nil {
		t.Fatal(err)
	}
	before := probeFenceInfo(root)
	mustWrite(t, path, fenceInfo("0x0000000f"))
	after := probeFenceInfo(root)

	out := newEmitter()
	emitFenceInfo(out, before, after)
	wantKey(t, out, keyAMDGPUFenceRingResets, "1")
	wantKey(t, out, "amdgpu_fence_rings", "1")
	wantKey(t, out, "amdgpu_fence_reset_rings", "0/gfx_0.0.0")

	quiet := newEmitter()
	emitFenceInfo(quiet, after, after)
	wantKey(t, quiet, keyAMDGPUFenceRingResets, "0")
}

// gfx1151Fence lays out a captured amdgpu_fence_info the way debugfs does on
// the AI Halo (gfx1151) it came from: a directory named by PCI address, and
// the "0" and "128" minors as symlinks to it.
func gfx1151Fence(t *testing.T, capture string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", "amdgpu-fence-info", capture))
	if err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	dri := filepath.Join(root, "kernel", "debug", "dri")
	mustWrite(t, filepath.Join(dri, "0000:c2:00.0", "amdgpu_fence_info"), string(b))
	for _, minor := range []string{"0", "128"} {
		if err := os.Symlink("0000:c2:00.0", filepath.Join(dri, minor)); err != nil {
			t.Fatal(err)
		}
	}
	return root
}

// Captured as root on a gfx1151 unit before and after a 30 s host-health
// window: 17 rings, of which only gfx_0.0.0 carries a "Last reset" line. Both
// captures parse, the three dri entries count as one device, and the delta is 0.
func TestFenceInfoParsesARealGfx1151CaptureAcrossAWindow(t *testing.T) {
	before := probeFenceInfo(gfx1151Fence(t, "gfx1151-before.txt"))
	after := probeFenceInfo(gfx1151Fence(t, "gfx1151-after.txt"))
	for name, s := range map[string]fenceSample{"before": before, "after": after} {
		if !s.ok {
			t.Fatalf("%s capture did not parse", name)
		}
		if len(s.lastReset) != 1 || s.lastReset["0/gfx_0.0.0"] != "0x00000000" {
			t.Errorf("%s capture: lastReset = %v, want only 0/gfx_0.0.0 = 0x00000000", name, s.lastReset)
		}
	}
	out := newEmitter()
	emitFenceInfo(out, before, after)
	wantKey(t, out, keyAMDGPUFenceRingResets, "0")
	wantKey(t, out, "amdgpu_fence_rings", "1")
}

func TestFenceInfoIsOmittedWhenItCannotBeRead(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "kernel", "debug", "dri", "0", "amdgpu_fence_info")
	mustWrite(t, path, fenceInfo("0x00000000"))
	good := probeFenceInfo(root)

	for name, after := range map[string]fenceSample{
		"no debugfs": probeFenceInfo(t.TempDir()),
		"garbled": func() fenceSample {
			r := t.TempDir()
			mustWrite(t, filepath.Join(r, "kernel", "debug", "dri", "0", "amdgpu_fence_info"), "permission denied\n")
			return probeFenceInfo(r)
		}(),
		"bad value": func() fenceSample {
			r := t.TempDir()
			mustWrite(t, filepath.Join(r, "kernel", "debug", "dri", "0", "amdgpu_fence_info"), fenceInfo("zzz"))
			return probeFenceInfo(r)
		}(),
		"no ring with a Last reset": func() fenceSample {
			r := t.TempDir()
			mustWrite(t, filepath.Join(r, "kernel", "debug", "dri", "0", "amdgpu_fence_info"), "--- ring 1 (comp_1.0.0) ---\nLast emitted 0x1\n")
			return probeFenceInfo(r)
		}(),
	} {
		t.Run(name, func(t *testing.T) {
			out := newEmitter()
			emitFenceInfo(out, good, after)
			emitFenceInfo(out, after, after)
			if v, ok := out.get(keyAMDGPUFenceRingResets); ok {
				t.Errorf("%s = %q, want omitted", keyAMDGPUFenceRingResets, v)
			}
		})
	}
}

// Reading amdgpu_evict_vram or amdgpu_evict_gtt EVICTS memory; they are
// actions, not counters, and must never appear on this runner's read path.
func TestTheRunnerNeverReadsTheEvictionTriggers(t *testing.T) {
	files, _ := filepath.Glob("*.go")
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(b), `"amdgpu_evict`) {
			t.Errorf("%s names an amdgpu_evict_* file as a string literal", f)
		}
	}
}

// (4) PCIe replay on an AMD node, where there is no NVML: the sysfs AER
// fallback is the source, and a replay during the window is a fault.
func TestPCIeReplayOnAnAMDNodeComesFromSysfsAER(t *testing.T) {
	f := newE2EFixture(t, nil, "0")
	amdOnlyNode(t, f)
	addAPU(t, f.cfg.sysfsRoot)
	aer := filepath.Join(f.cfg.sysfsRoot, "bus", "pci", "devices", "0000:c2:00.0", "aer_dev_correctable")
	mustWrite(t, aer, "RxErr 0\nBadTLP 0\nBadDLLP 0\nRollover 1\nTimeout 2\n")

	quietCode, quiet, _ := runE2E(t, f)
	if quietCode != exitPass || !strings.Contains(quiet, keyPCIeReplayCount+"=0\n") ||
		!strings.Contains(quiet, "pcie_replay_source=sysfsAer\n") {
		t.Fatalf("exit %d; want a measured 0 from sysfs AER:\n%s", quietCode, quiet)
	}

	f.cfg.sleep = func(time.Duration) {
		mustWrite(t, aer, "RxErr 0\nBadTLP 0\nBadDLLP 0\nRollover 2\nTimeout 5\n")
	}
	code, out, res := runE2E(t, f)
	if code != exitFail {
		t.Fatalf("exit = %d, want Fail\n%s", code, out)
	}
	if res.Metrics["pcieReplayErrors"] != "4" {
		t.Errorf("pcieReplayErrors = %q, want 4\n%s", res.Metrics["pcieReplayErrors"], out)
	}
}

// nvidiaAbsence requires both NVML samples to have found nothing.
func TestNVIDIAAbsenceNeedsEveryNVMLSampleEmpty(t *testing.T) {
	f := newE2EFixture(t, nil, "0")
	amdOnlyNode(t, f)
	root := f.cfg.sysfsRoot
	if _, ok := nvidiaAbsence(root, gpuSample{status: "absent"}, gpuSample{status: "noDevices"}); !ok {
		t.Error("absent + noDevices should establish no NVIDIA")
	}
	for _, st := range []string{"timeout", "error", "ok"} {
		if _, ok := nvidiaAbsence(root, gpuSample{status: "absent"}, gpuSample{status: st}); ok {
			t.Errorf("NVML status %q must not establish absence", st)
		}
	}
	if _, ok := nvidiaAbsence(""); ok {
		t.Error("no sysfs root must not establish absence")
	}
}
