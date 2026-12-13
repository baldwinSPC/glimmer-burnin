// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package runners

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/baldwinSPC/glimmer-burnin/internal/simdevice"
)

// AN AMDGPU SYSFS TREE FOR THE HOST HARNESS'S -rocm ROWS.
//
// The base is internal/simdevice's simulated MI300X node (#1083): its PCI
// devices, the amdgpu driver binding, class/drm/cardN leading back to each
// device, and the RAS block counters. The harness's one HIP device sits at
// soakBus, which is the simulated node's first accelerator. On top of it,
// amdSysfs writes the files the -rocm runners sample that the simulation does
// not: the DPM clock ladders, gpu_busy_percent, and an hwmon directory.
//
// The values are a part's answers, not measurements: every case that leaves
// them readable injects a fault beside them, so the run cannot Pass.

// amdSysfs is what the simulated card at soakBus answers.
type amdSysfs struct {
	// sclk and mclk are pp_dpm_sclk and pp_dpm_mclk; noMclk leaves the memory
	// ladder out (the driver's statement that there is none).
	sclk, mclk string
	noMclk     bool
	busy       string // gpu_busy_percent
	// noHwmon leaves the card without an hwmon directory; temp is
	// temp1_input in millidegrees.
	noHwmon bool
	temp    string
	// ras overrides <block>_err_count bodies on the card at soakBus.
	ras map[string]string
	// noCards builds the node without any drm card (no amdgpu device at all).
	noCards bool
}

// A ladder whose active level is far under its top: the clock floor fails.
const (
	sclkLow     = "0: 500Mhz *\n1: 1500Mhz\n2: 2100Mhz\n"
	mclkLadder  = "0: 900Mhz\n1: 1300Mhz *\n"
	sclkCutOff  = "0: 500Mhz *\n1: 1500Mhz\n2: 21"
	rasCleanUMC = "ue: 0\nce: 0\n"
)

// amdCardDir is the simulated card's PCI device directory under a node's sysfs.
func amdCardDir(sys string) string { return filepath.Join(sys, "bus", "pci", "devices", soakBus) }

// setup writes the node into {dir}/node and points BURNIN_SYSFS_ROOT at it
// (the case's env sets BURNIN_SYSFS_ROOT to "{sys}").
func (a amdSysfs) setup(t *testing.T, c *caseDirs) {
	t.Helper()
	root := filepath.Join(c.dir, "node")
	sys := filepath.Join(root, "sys")
	if c.vars == nil {
		c.vars = map[string]string{}
	}
	c.vars["sys"] = sys
	if a.noCards {
		if err := os.MkdirAll(filepath.Join(sys, "class", "drm"), 0o755); err != nil {
			t.Fatal(err)
		}
		return
	}
	part, ok := simdevice.PartNamed("mi300x")
	if !ok {
		t.Fatal("simdevice has no mi300x")
	}
	// One accelerator: the harness's one HIP device. A node of eight would
	// fold the other seven cards' RAS blocks into every key.
	part.GPUs = 1
	n, err := simdevice.Build(root, part)
	if err != nil {
		t.Fatal(err)
	}
	if n.SysfsRoot() != sys {
		t.Fatalf("simdevice's sysfs root moved to %s", n.SysfsRoot())
	}
	dev := amdCardDir(sys)
	if _, err := os.Stat(dev); err != nil {
		t.Fatalf("the simulated node has no accelerator at %s: %v", soakBus, err)
	}
	files := map[string]string{
		"pp_dpm_sclk":      a.sclk,
		"gpu_busy_percent": a.busy,
	}
	if !a.noMclk {
		files["pp_dpm_mclk"] = a.mclk
	}
	if !a.noHwmon {
		files["hwmon/hwmon0/temp1_input"] = a.temp
		files["hwmon/hwmon0/power1_average"] = "300000000\n"
		files["hwmon/hwmon0/power1_cap"] = "750000000\n"
		files["hwmon/hwmon0/power1_cap_default"] = "750000000\n"
	}
	for block, body := range a.ras {
		files["ras/"+block+"_err_count"] = body
	}
	for rel, body := range files {
		writeFile(t, filepath.Join(dev, rel), body)
	}
}

// healthyAMD is a card whose every file reads; the case's fault is elsewhere.
func healthyAMD() amdSysfs {
	return amdSysfs{sclk: sclkLow, mclk: mclkLadder, busy: "100\n", temp: "55000\n"}
}

// rasRiseAfter rewrites the card's UMC counter to one uncorrectable error d
// into the run: a fault the driver records while the load runs.
func rasRiseAfter(d time.Duration) func(*caseDirs, *os.Process) {
	return func(c *caseDirs, _ *os.Process) {
		time.Sleep(d)
		p := filepath.Join(amdCardDir(filepath.Join(c.dir, "node", "sys")), "ras", "umc_err_count")
		_ = os.WriteFile(p, []byte("ue: 1\nce: 0\n"), 0o600)
	}
}

// rewriteAfter replaces one of the card's files d into the run.
func rewriteAfter(d time.Duration, rel, body string) func(*caseDirs, *os.Process) {
	return func(c *caseDirs, _ *os.Process) {
		time.Sleep(d)
		p := filepath.Join(amdCardDir(filepath.Join(c.dir, "node", "sys")), filepath.FromSlash(rel))
		_ = os.WriteFile(p, []byte(body), 0o600)
	}
}

// amdRASUMCKeys are the per-block RAS keys amd_ras.h prints for the card's
// UMC block.
var amdRASUMCKeys = []string{"amd_ras_umc_ue_window", "amd_ras_umc_ce_window"}

func withAMDEnv(env map[string]string) map[string]string {
	out := map[string]string{"BURNIN_SYSFS_ROOT": "{sys}"}
	for k, v := range env {
		out[k] = v
	}
	return out
}
