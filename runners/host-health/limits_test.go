// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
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

// A DGX Spark's GPU is attached over NVLink-C2C and NVML reports a nominal x1
// of x16 PCIe link. That is not a host link, so both link figures are declared
// n/a with a reason, and the runner's own gate passes the node.
func TestDeviceLimitsC2CAtX1IsDeclaredUnmeasurable(t *testing.T) {
	out, _ := smiNode(sparkGPU())
	wantKV(t, out, map[string]string{
		keyPCIeLinkWidthDeficit: unmeasurableValue,
		keyPCIeLinkGenDeficit:   unmeasurableValue,
	})
	if v, ok := out.get(keyPCIeLinkUnmeasurableReason); !ok || v == "" {
		t.Errorf("%s missing: a declaration must carry its reason", keyPCIeLinkUnmeasurableReason)
	}
	// The GPU probe alone measures no gated counter here, so the node-level
	// pass is TestRunOnGB10DeclaresECCUnmeasurableAndStillPasses's to prove;
	// this only proves the link no longer fails it.
	if code, msg := decide(out); code == exitFail {
		t.Errorf("decide = %d (%s), want no fail", code, msg)
	}
}

// The rule is narrow. A C2C-attached GPU at any other width (GB200 and GH200
// have not been measured) is still checked, and an x1 link on a GPU that does
// not say it is C2C-attached — or whose driver cannot say — is a real deficit.
func TestDeviceLimitsC2CRuleIsNarrow(t *testing.T) {
	cases := []struct {
		name    string
		mutate  func(g map[string]string)
		width   string
		gen     string
		failing bool
	}{
		{"C2C enabled, wider link", func(g map[string]string) {
			g[fLinkWidthCur], g[fLinkGenCur] = "8", "1"
		}, "8", "0", true},
		{"C2C enabled, full link", func(g map[string]string) {
			g[fLinkWidthCur], g[fLinkWidthMax] = "16", "16"
		}, "0", "0", false},
		{"C2C disabled, x1", func(g map[string]string) {
			g[fC2CMode] = "Disabled"
		}, "15", "0", true},
		{"C2C not reported, x1", func(g map[string]string) {
			g[fC2CMode] = "[N/A]"
		}, "15", "0", true},
		{"driver does not know c2c.mode, x1", func(g map[string]string) {
			delete(g, fC2CMode)
		}, "15", "0", true},
		{"C2C disabled, x1, gen below max", func(g map[string]string) {
			g[fC2CMode] = "Disabled"
			g[fLinkGenMax] = "4"
		}, "15", "3", true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			g := sparkGPU()
			c.mutate(g)
			out, _ := smiNode(g)
			wantKV(t, out, map[string]string{
				keyPCIeLinkWidthDeficit: c.width,
				keyPCIeLinkGenDeficit:   c.gen,
			})
			if v, ok := out.get(keyPCIeLinkUnmeasurableReason); ok {
				t.Errorf("%s = %q, want absent when the link is judged", keyPCIeLinkUnmeasurableReason, v)
			}
			code, msg := decide(out)
			if c.failing && code != exitFail {
				t.Errorf("decide = %d (%s), want fail", code, msg)
			}
			if !c.failing && code != exitPass {
				t.Errorf("decide = %d (%s), want pass", code, msg)
			}
		})
	}
}

// Every GPU must match. A node where one GPU is C2C at x1 and another is a
// PCIe GPU at x1 is not excused for either.
func TestDeviceLimitsC2CMixedNodeIsJudged(t *testing.T) {
	pcie := sparkGPU()
	pcie[fC2CMode] = "Disabled"
	out, _ := smiNode(sparkGPU(), pcie)
	wantKV(t, out, map[string]string{keyPCIeLinkWidthDeficit: "15"})
}

// c2c.mode is asked for only when every GPU is at x1: no other node pays for
// the extra nvidia-smi call.
func TestC2CModeQueriedOnlyAtX1(t *testing.T) {
	for _, tc := range []struct {
		width string
		want  bool
	}{{"1", true}, {"16", false}} {
		g := sparkGPU()
		g[fLinkWidthCur] = tc.width
		asked := false
		smi := fakeSMI(g)
		s := probeGPU(testConfig(func(ctx context.Context, name string, args []string) (string, error) {
			for _, a := range args {
				if strings.Contains(a, fC2CMode) {
					asked = true
				}
			}
			return smi(ctx, name, args)
		}))
		if !s.ok() {
			t.Fatalf("width %s: probe status %q", tc.width, s.status)
		}
		if asked != tc.want {
			t.Errorf("width %s: c2c.mode queried = %v, want %v", tc.width, asked, tc.want)
		}
	}
}
