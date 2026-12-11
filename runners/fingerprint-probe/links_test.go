// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package main

import (
	"path/filepath"
	"strings"
	"testing"
)

// testdata/links/{healthy,degraded} are sysfs trees only (sys/ stands for /sys).
// healthy is one GPU, NIC and NVMe at full width and speed, a 400G Ethernet
// port, an NDR InfiniBand port, and the things that must not be counted: a
// bridge, loopback, a device-less bridge interface and a RoCE port that class/net
// already lists. degraded has every fault at once.

func links(t *testing.T, tree, expected string) map[string]string {
	t.Helper()
	got := map[string]string{}
	for _, m := range readLinks(filepath.Join("testdata", "links", tree, "sys"), expected) {
		got[m.key] = m.val
	}
	return got
}

func TestHealthyLinksReadAsZeroDegraded(t *testing.T) {
	expect(t, links(t, "healthy", "400"), map[string]string{
		"pcieGpuLinksDegraded": "0", "pcieNicLinksDegraded": "0", "pcieNvmeLinksDegraded": "0",
		"pcieLinksDegraded":        "0",
		"pcieGpuLinkSpeedBelowMax": "0", "pcieNicLinkSpeedBelowMax": "0", "pcieNvmeLinkSpeedBelowMax": "0",
		"ethPortCount": "1", "ethPortsDown": "0", "ethPortSpeedMinGbps": "400",
		"ibPortCount": "1", "ibPortsNotActive": "0", "ibPortsNotLinkUp": "0",
		"ibPortRateMinGbps": "400", "ibPortWidthMin": "4",
		"portsBelowExpectedSpeed": "0",
	})
	got := links(t, "healthy", "")
	for _, k := range []string{"pcieLinkDetail", "portDetail", "portsBelowExpectedSpeed"} {
		if v, ok := got[k]; ok {
			t.Errorf("%s = %q was emitted on a healthy host with no expectation", k, v)
		}
	}
}

func TestDegradedLinksShowEveryFault(t *testing.T) {
	got := links(t, "degraded", "400")
	expect(t, got, map[string]string{
		// One GPU at x8 of x16; the other is at full width but Gen1 of Gen5,
		// which is a speed deficit only.
		"pcieGpuLinksDegraded": "1", "pcieGpuLinkSpeedBelowMax": "2",
		"pcieNicLinksDegraded": "0", "pcieNicLinkSpeedBelowMax": "0",
		// The NVMe device exposes no link files: unknown, not healthy.
		"pcieNvmeLinksDegraded": "n/a", "pcieNvmeLinkSpeedBelowMax": "n/a",
		"pcieLinksDegraded": "1",
		"ethPortCount":      "2", "ethPortsDown": "1", "ethPortSpeedMinGbps": "100",
		"ibPortCount": "2", "ibPortsNotActive": "1", "ibPortsNotLinkUp": "1",
		"ibPortRateMinGbps": "100", "ibPortWidthMin": "2",
		// eth0 at 100, eth1 down, mlx5_0/1 down, mlx5_0/2 at 100: all four below 400.
		"portsBelowExpectedSpeed": "4",
	})
	if d := got["pcieLinkDetail"]; !strings.Contains(d, "0000:3b:00.0 gpu x8/x16") {
		t.Errorf("pcieLinkDetail = %q, want it to name the x8 GPU", d)
	}
	if d := got["portDetail"]; !strings.Contains(d, "eth1 down") || !strings.Contains(d, "eth0 100 Gbps") {
		t.Errorf("portDetail = %q, want eth1 down and eth0 at 100", d)
	}
}

func TestAPortsExpectationIsTheProfilesAndNeverACompiledInDefault(t *testing.T) {
	// 100G ports are all fine when the profile says 100.
	got := links(t, "degraded", "100")
	if got["portsBelowExpectedSpeed"] != "2" { // eth1 and mlx5_0/1 are down
		t.Errorf("portsBelowExpectedSpeed = %q at 100 Gbps expected, want 2", got["portsBelowExpectedSpeed"])
	}
	for _, bad := range []string{"fast", "0", "-5", "NaN", "Inf"} {
		if v, ok := links(t, "degraded", bad)["portsBelowExpectedSpeed"]; ok {
			t.Errorf("expectation %q was accepted and gave portsBelowExpectedSpeed=%q", bad, v)
		}
	}
}

func TestUnreadableLinksAreNotApplicableNeverZero(t *testing.T) {
	got := map[string]string{}
	for _, m := range readLinks(t.TempDir(), "400") {
		got[m.key] = m.val
	}
	for _, k := range []string{
		"pcieGpuLinksDegraded", "pcieNicLinksDegraded", "pcieNvmeLinksDegraded", "pcieLinksDegraded",
		"pcieGpuLinkSpeedBelowMax", "pcieNicLinkSpeedBelowMax", "pcieNvmeLinkSpeedBelowMax",
		"ethPortCount", "ethPortsDown", "ethPortSpeedMinGbps",
		"ibPortCount", "ibPortsNotActive", "ibPortsNotLinkUp", "ibPortRateMinGbps", "ibPortWidthMin",
		"portsBelowExpectedSpeed",
	} {
		if got[k] != "n/a" {
			t.Errorf("%s = %q on an unreadable host, want n/a", k, got[k])
		}
	}
}

func TestLinkFileParsing(t *testing.T) {
	for in, want := range map[string]float64{"16.0 GT/s PCIe": 16, "2.5 GT/s PCIe (downgraded)": 2.5, "8 GT/s": 8} {
		if v, ok := parseLinkSpeed(in); !ok || v != want {
			t.Errorf("parseLinkSpeed(%q) = %v, %v", in, v, ok)
		}
	}
	for _, in := range []string{"", "Unknown speed", "0 GT/s"} {
		if _, ok := parseLinkSpeed(in); ok {
			t.Errorf("parseLinkSpeed(%q) was accepted", in)
		}
	}
	for _, in := range []string{"", "Unknown width", "0", "-1"} {
		if _, ok := parseLinkWidth(in); ok {
			t.Errorf("parseLinkWidth(%q) was accepted", in)
		}
	}
}
