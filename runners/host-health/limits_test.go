// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package main

import (
	"os"
	"path/filepath"
	"testing"
)

func smiNode(g ...map[string]string) (*emitter, error) {
	s := probeGPU(testConfig(fakeSMI(g...)))
	out := newEmitter()
	emitGPU(out, s, s)
	return out, nil
}

func wantKV(t *testing.T, out *emitter, want map[string]string) {
	t.Helper()
	for k, v := range want {
		if got, ok := out.get(k); !ok || got != v {
			t.Errorf("%s = %q (present=%v), want %q", k, got, ok, v)
		}
	}
}

func limitGPU() map[string]string {
	g := healthyGPU()
	g[fTLimit] = "43"
	g[fLinkWidthCur], g[fLinkWidthMax] = "16", "16"
	g[fLinkGenCur], g[fLinkGenMax] = "5", "5"
	g[fPowerLimit], g[fPowerDefault] = "700.00", "700.00"
	return g
}

func TestDeviceLimitsHealthy(t *testing.T) {
	out, _ := smiNode(limitGPU())
	wantKV(t, out, map[string]string{
		"thermal_margin_c": "43", "pcie_link_width_deficit": "0",
		"pcie_link_gen_deficit": "0", "power_limit_ratio_pct": "100",
	})
}

func TestDeviceLimitsWorstGPUWins(t *testing.T) {
	bad := limitGPU()
	bad[fTLimit] = "4"
	bad[fLinkWidthCur] = "8"
	bad[fPowerLimit] = "525"
	out, _ := smiNode(limitGPU(), bad)
	wantKV(t, out, map[string]string{
		"thermal_margin_c": "4", "pcie_link_width_deficit": "8", "power_limit_ratio_pct": "75",
	})
}

// A driver that hides the figure declares n/a (GB10 answers [N/A] for the
// power limit); one GPU hiding it of two is a gap and is omitted.
func TestDeviceLimitsUnmeasurableVersusUnread(t *testing.T) {
	hidden := limitGPU()
	hidden[fTLimit], hidden[fPowerLimit], hidden[fPowerDefault] = "[N/A]", "[N/A]", "[N/A]"
	out, _ := smiNode(hidden)
	wantKV(t, out, map[string]string{"thermal_margin_c": "n/a", "power_limit_ratio_pct": "n/a"})

	mixed := limitGPU()
	mixed[fTLimit] = "[N/A]"
	out, _ = smiNode(limitGPU(), mixed)
	if v, ok := out.get("thermal_margin_c"); ok {
		t.Errorf("thermal_margin_c = %q, want omitted when only some GPUs answered", v)
	}
}

func writeFile(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestAMDLimits(t *testing.T) {
	root := amdFixture(t, []amdCard{
		{name: "card0", driver: "amdgpu", ras: clean("0", "0")},
		{name: "card1", driver: "amdgpu", ras: clean("0", "0")},
	})
	for i, in := range []string{"60000", "95000"} {
		dev := filepath.Join(root, "class", "drm", []string{"card0", "card1"}[i], "device")
		writeFile(t, filepath.Join(dev, "hwmon", "hwmon0", "temp1_input"), in)
		writeFile(t, filepath.Join(dev, "hwmon", "hwmon0", "temp1_crit"), "100000")
		writeFile(t, filepath.Join(dev, "hwmon", "hwmon0", "power1_cap_default"), "750000000")
		writeFile(t, filepath.Join(dev, "hwmon", "hwmon0", "power1_cap"), []string{"750000000", "600000000"}[i])
		writeFile(t, filepath.Join(dev, "max_link_width"), "16")
		writeFile(t, filepath.Join(dev, "current_link_width"), []string{"16", "8"}[i])
		writeFile(t, filepath.Join(dev, "max_link_speed"), "32.0 GT/s PCIe")
		writeFile(t, filepath.Join(dev, "current_link_speed"), "32.0 GT/s PCIe")
	}
	s := probeAMD(root)
	out := newEmitter()
	emitAMD(out, s, s)
	wantKV(t, out, map[string]string{
		"thermal_margin_c": "5", "pcie_link_width_deficit": "8", "pcie_link_gen_deficit": "0",
		"power_limit_ratio_pct": "80",
	})
}

func TestAMDLimitsNotExposedIsDeclaredAndPartialIsOmitted(t *testing.T) {
	root := amdFixture(t, []amdCard{{name: "card0", driver: "amdgpu", ras: clean("0", "0")}})
	s := probeAMD(root)
	out := newEmitter()
	emitAMD(out, s, s)
	wantKV(t, out, map[string]string{
		"thermal_margin_c": "n/a", "pcie_link_width_deficit": "n/a", "pcie_link_gen_deficit": "n/a",
		"power_limit_ratio_pct": "n/a",
	})

	// A crit file with no matching input is unreadable, not "not exposed".
	dev := filepath.Join(root, "class", "drm", "card0", "device")
	writeFile(t, filepath.Join(dev, "hwmon", "hwmon0", "temp1_crit"), "100000")
	s = probeAMD(root)
	out = newEmitter()
	emitAMD(out, s, s)
	if v, ok := out.get("thermal_margin_c"); ok {
		t.Errorf("thermal_margin_c = %q, want omitted", v)
	}
}
