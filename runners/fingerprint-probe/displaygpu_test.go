// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package main

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/baldwinSPC/glimmer-burnin/pkg/hostinfo"
)

// pciFn is one PCI function in a display-GPU fixture.
type pciFn struct {
	addr, class, vendor, device, driver string
	render, ras                         bool
}

// displayFixture builds a sysfs tree of PCI functions and a /sys/module listing
// (nil modules leaves /sys/module absent: NVIDIA cannot be ruled out).
func displayFixture(t *testing.T, fns []pciFn, modules []string) string {
	t.Helper()
	root := t.TempDir()
	for _, f := range fns {
		dir := filepath.Join(root, "bus", "pci", "devices", f.addr)
		for _, sub := range []string{"", "drm/card0"} {
			if sub == "drm/card0" && !f.render {
				continue
			}
			if err := os.MkdirAll(filepath.Join(dir, sub), 0o755); err != nil {
				t.Fatal(err)
			}
		}
		if f.render {
			if err := os.MkdirAll(filepath.Join(dir, "drm", "renderD128"), 0o755); err != nil {
				t.Fatal(err)
			}
		}
		if f.ras {
			if err := os.MkdirAll(filepath.Join(dir, "ras"), 0o755); err != nil {
				t.Fatal(err)
			}
		}
		for name, body := range map[string]string{"class": f.class, "vendor": f.vendor, "device": f.device} {
			if err := os.WriteFile(filepath.Join(dir, name), []byte(body+"\n"), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		if f.driver != "" {
			drv := filepath.Join(root, "bus", "pci", "drivers", f.driver)
			if err := os.MkdirAll(drv, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(drv, filepath.Join(dir, "driver")); err != nil {
				t.Fatal(err)
			}
		}
	}
	for _, m := range modules {
		if err := os.MkdirAll(filepath.Join(root, "module", m), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	return root
}

// Four RTX PRO 6000 (display class, nvidia, render node each), as measured on a
// workstation host whose Ryzen carries an integrated GPU.
func rtxPro6000x4() []pciFn {
	var out []pciFn
	for _, a := range []string{"0000:01:00.0", "0000:21:00.0", "0000:41:00.0", "0000:61:00.0"} {
		out = append(out, pciFn{addr: a, class: "0x030000", vendor: "0x10de", device: "0x2bb5", driver: "nvidia", render: true})
	}
	return out
}

// The rule for an AMD display GPU with no RAS block, shared with host-health
// through zz_runnerlib.go, applied to whole nodes: an integrated GPU beside
// NVIDIA GPUs is not an accelerator, and an APU on a node with no NVIDIA
// hardware is. pkg/hostinfo must give the same count on every row.
func TestAnIntegratedDisplayGPUBesideNVIDIAIsNotAnAccelerator(t *testing.T) {
	// The CPU package's integrated GPU: amdgpu, display class, a render node,
	// no ras/. Device IDs are not in the known-accelerator table, so the class
	// and RAS rule decides.
	igpu := func(class string) pciFn {
		return pciFn{addr: "0000:7c:00.0", class: class, vendor: "0x1002", device: "0x13c0", driver: "amdgpu", render: true}
	}
	apu := func(class, device string) pciFn {
		return pciFn{addr: "0000:c2:00.0", class: class, vendor: "0x1002", device: device, driver: "amdgpu", render: true}
	}
	host := []string{"amdgpu", "nvme"}
	rows := []struct {
		name          string
		fns           []pciFn
		modules       []string
		wantCount     int
		wantSetAside  int
		wantAmbiguous int
	}{
		{"iGPU VGA class beside 4 NVIDIA", append(rtxPro6000x4(), igpu("0x030000")), append(host, "nvidia"), 4, 1, 0},
		{"iGPU other-display class beside 4 NVIDIA", append(rtxPro6000x4(), igpu("0x038000")), append(host, "nvidia"), 4, 1, 0},
		{"iGPU beside NVIDIA, module list unreadable", append(rtxPro6000x4(), igpu("0x030000")), nil, 4, 1, 0},
		{"Strix Halo APU (gfx1151, catalogued ID)", []pciFn{apu("0x030000", "0x1586")}, host, 1, 0, 0},
		{"APU VGA class, no NVIDIA", []pciFn{apu("0x030000", "0x150e")}, host, 1, 0, 0},
		{"APU other-display class, no NVIDIA", []pciFn{apu("0x038000", "0x150e")}, host, 1, 0, 0},
		// NVIDIA neither seen nor ruled out: a number would be a guess.
		{"APU, nvidia module loaded with no PCI function", []pciFn{apu("0x030000", "0x150e")}, append(host, "nvgpu"), 0, 0, 1},
		{"APU, module list unreadable", []pciFn{apu("0x030000", "0x150e")}, nil, 0, 0, 1},
		// Not the shape: an Instinct part in display class keeps its RAS block.
		{"display-class Instinct with RAS beside NVIDIA", append(rtxPro6000x4(),
			pciFn{addr: "0000:a1:00.0", class: "0x038000", vendor: "0x1002", device: "0x740f", driver: "amdgpu", render: true, ras: true}),
			append(host, "nvidia"), 5, 0, 0},
	}
	for _, r := range rows {
		t.Run(r.name, func(t *testing.T) {
			root := displayFixture(t, r.fns, r.modules)
			res := scan(root)
			if len(res.Devices) != r.wantCount || len(res.SetAside) != r.wantSetAside || len(res.Ambiguous) != r.wantAmbiguous {
				t.Errorf("counted %d, set aside %d, ambiguous %d; want %d, %d, %d",
					len(res.Devices), len(res.SetAside), len(res.Ambiguous), r.wantCount, r.wantSetAside, r.wantAmbiguous)
			}
			if theirs := hostinfo.Probe(hostinfo.Options{SysfsRoot: root}).Accelerators; len(theirs) != len(res.Devices) {
				t.Errorf("pkg/hostinfo counts %d, this probe %d: the two disagree about what an accelerator is",
					len(theirs), len(res.Devices))
			}
		})
	}
}

// The stamped rule on its own, for the cases above and the ones around them.
func TestTheAMDDisplayGPURule(t *testing.T) {
	shapes := []struct {
		class, driver string
		ras, want     bool
	}{
		{"0x030000", "amdgpu", false, true},
		{"0x038000", "amdgpu", false, true},
		{"0x030000", "amdgpu", true, false},  // RAS block: an Instinct or a part that reports it
		{"0x038000", "amdgpu", true, false},  // MI2xx enumerates here, with RAS
		{"0x030200", "amdgpu", false, false}, // 3D controller: an accelerator by class
		{"0x120000", "amdgpu", false, false}, // processing accelerator: MI300 and later
		{"0x030000", "nvidia", false, false},
		{"0x030000", "", false, false}, // nothing bound: the render-node rules decide
	}
	for _, s := range shapes {
		if got := amdDisplayGPUShape(s.class, s.driver, s.ras); got != s.want {
			t.Errorf("amdDisplayGPUShape(%s, %q, ras=%v) = %v, want %v", s.class, s.driver, s.ras, got, s.want)
		}
	}
	roles := []struct {
		onBus, absent bool
		want          displayGPURole
	}{
		{true, false, displayGPUBesideNVIDIA},
		{true, true, displayGPUBesideNVIDIA}, // seeing one wins
		{false, true, displayGPUAccelerator},
		{false, false, displayGPUUndetermined},
	}
	for _, r := range roles {
		if got := amdDisplayGPURoleOn(r.onBus, r.absent); got != r.want {
			t.Errorf("amdDisplayGPURoleOn(onBus=%v, absent=%v) = %v, want %v", r.onBus, r.absent, got, r.want)
		}
	}
}
