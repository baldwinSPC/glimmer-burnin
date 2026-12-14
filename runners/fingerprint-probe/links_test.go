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
	return linksCfg(t, tree, linkConfig{expectedGbps: expected})
}

func linksCfg(t *testing.T, tree string, cfg linkConfig) map[string]string {
	t.Helper()
	got := map[string]string{}
	for _, m := range readLinks(filepath.Join("testdata", "links", tree, "sys"), cfg) {
		got[m.key] = m.val
	}
	return got
}

func TestHealthyLinksReadAsZeroDegraded(t *testing.T) {
	expect(t, links(t, "healthy", "400"), map[string]string{
		"pcieGpuLinksDegraded": "0", "pcieNicLinksDegraded": "0", "pcieNvmeLinksDegraded": "0",
		"pcieOtherLinksDegraded": "0", "pcieLinksDegraded": "0",
		"pcieGpuLinksUnknown": "0", "pcieNicLinksUnknown": "0", "pcieNvmeLinksUnknown": "0",
		"pcieOtherLinksUnknown": "0", "pcieLinksUnknown": "0",
		"pcieGpuLinkSpeedBelowMax": "0", "pcieNicLinkSpeedBelowMax": "0", "pcieNvmeLinkSpeedBelowMax": "0",
		"pcieOtherLinkSpeedBelowMax": "0", "pcieGpuLinkSpeedBelowExpected": "0",
		"ethPortCount": "1", "ethPortsDown": "0", "ethPortSpeedMinGbps": "400",
		"fabricLinkPortCount": "1", "fabricLinkPortsNotActive": "0", "fabricLinkPortsNotLinkUp": "0",
		"fabricLinkRateMinGbps": "400", "fabricLinkWidthMin": "4",
		// The deprecated names ride along, equal, on a node with an InfiniBand port.
		"ibPortCount": "1", "ibPortsNotActive": "0", "ibPortsNotLinkUp": "0",
		"ibPortRateMinGbps": "400", "ibPortWidthMin": "4",
		"portsBelowExpectedSpeed":   "0",
		"pcieUpstreamLinksDegraded": "0", "pcieDevicesAerFatal": "0", "pcieDevicesAerNonfatal": "0",
		"pcieAerCorrectableTotal": "0",
	})
	got := links(t, "healthy", "")
	for _, k := range []string{"pcieLinkDetail", "pcieLinkUnknownDetail", "portDetail", "portsBelowExpectedSpeed", "pcieUpstreamDetail",
		"pcieAerDetail", "pcieLinksBelowExpectedWidth"} {
		if v, ok := got[k]; ok {
			t.Errorf("%s = %q was emitted on a healthy host with no expectation", k, v)
		}
	}
}

func TestDegradedLinksShowEveryFault(t *testing.T) {
	got := links(t, "degraded", "400")
	expect(t, got, map[string]string{
		// One GPU at x8 of x16; the other is at full width but Gen1 of Gen5
		// in a Gen5 slot, which is how a GPU idles: width is judged, speed
		// is evidence.
		"pcieGpuLinksDegraded": "1", "pcieGpuLinksUnknown": "0", "pcieGpuLinkSpeedBelowMax": "2",
		"pcieGpuLinkSpeedBelowExpected": "2",
		"pcieNicLinksDegraded":          "0", "pcieNicLinksUnknown": "0", "pcieNicLinkSpeedBelowMax": "0",
		// The NVMe device exposes no link files: unknown, not healthy. Its
		// degraded count is a plain 0, and the unknown count fails the gate.
		"pcieNvmeLinksDegraded": "0", "pcieNvmeLinksUnknown": "1", "pcieNvmeLinkSpeedBelowMax": "n/a",
		"pcieLinksDegraded": "1", "pcieLinksUnknown": "1",
		"ethPortCount": "2", "ethPortsDown": "1", "ethPortSpeedMinGbps": "100",
		"fabricLinkPortCount": "2", "fabricLinkPortsNotActive": "1", "fabricLinkPortsNotLinkUp": "1",
		"fabricLinkRateMinGbps": "100", "fabricLinkWidthMin": "2",
		"ibPortCount": "2", "ibPortsNotActive": "1", "ibPortsNotLinkUp": "1",
		"ibPortRateMinGbps": "100", "ibPortWidthMin": "2",
		// eth0 at 100, eth1 down, mlx5_0/1 down, mlx5_0/2 at 100: all four below 400.
		"portsBelowExpectedSpeed": "4",
	})
	if d := got["pcieLinkDetail"]; !strings.Contains(d, "0000:3b:00.0 gpu x8/x16 16/32 GT/s") ||
		strings.Contains(d, "0000:3c:00.0") {
		t.Errorf("pcieLinkDetail = %q, want the x8 GPU with current/expected width and speed, and not the idle one", d)
	}
	if d := got["pcieGpuLinkSpeedDetail"]; !strings.Contains(d, "0000:3c:00.0 gpu 2.5/32 GT/s") {
		t.Errorf("pcieGpuLinkSpeedDetail = %q, want the idle GPU's speed", d)
	}
	if d := got["pcieLinkUnknownDetail"]; !strings.Contains(d, "0000:86:00.0 nvme no link attributes") {
		t.Errorf("pcieLinkUnknownDetail = %q, want it to name the NVMe device", d)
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
	for _, m := range readLinks(t.TempDir(), linkConfig{expectedGbps: "400", widths: widthExpectations{"0000:3b": 16}}) {
		got[m.key] = m.val
	}
	// The gated link counts are omitted, not n/a: nothing was looked at, and
	// an absent metric fails its gate under every applicability.
	for _, k := range []string{
		"pcieGpuLinksDegraded", "pcieNicLinksDegraded", "pcieNvmeLinksDegraded", "pcieOtherLinksDegraded",
		"pcieGpuLinksUnknown", "pcieNicLinksUnknown", "pcieNvmeLinksUnknown", "pcieOtherLinksUnknown",
		"pcieLinksDegraded", "pcieLinksUnknown",
	} {
		if v, ok := got[k]; ok {
			t.Errorf("%s = %q on an unreadable host, want it omitted", k, v)
		}
	}
	for _, k := range []string{
		"pcieGpuLinkSpeedBelowMax", "pcieOtherLinkSpeedBelowMax", "pcieNicLinkSpeedBelowMax", "pcieNvmeLinkSpeedBelowMax",
		"ethPortCount", "ethPortsDown", "ethPortSpeedMinGbps",
		"fabricLinkPortCount", "fabricLinkPortsNotActive", "fabricLinkPortsNotLinkUp", "fabricLinkRateMinGbps",
		"fabricLinkWidthMin",
		"portsBelowExpectedSpeed", "pcieUpstreamLinksDegraded", "pcieDevicesAerFatal",
		"pcieDevicesAerNonfatal", "pcieAerCorrectableTotal", "pcieLinksBelowExpectedWidth",
	} {
		if got[k] != "n/a" {
			t.Errorf("%s = %q on an unreadable host, want n/a", k, got[k])
		}
	}
	assertNoInfiniBandNames(t, got, "an unreadable host")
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

func TestAnUpstreamPortThatTrainedNarrowIsFoundBehindAHealthyDevice(t *testing.T) {
	got := links(t, "degraded", "")
	// GPU 3b is at x8 itself, and its bridge 3a:00.0 is x8 of x16 as well;
	// GPU 3c's bridge is fine.
	if got["pcieUpstreamLinksDegraded"] != "1" {
		t.Errorf("pcieUpstreamLinksDegraded = %q, want 1", got["pcieUpstreamLinksDegraded"])
	}
	if d := got["pcieUpstreamDetail"]; !strings.Contains(d, "0000:3b:00.0 gpu behind 0000:3a:00.0 x8/x16") {
		t.Errorf("pcieUpstreamDetail = %q", d)
	}
	// Devices with no parent bridge address (NIC, NVMe in the fixture) are not
	// unknown: there is no upstream port to read.
}

func TestAERIsAttributedToTheDevice(t *testing.T) {
	got := links(t, "degraded", "")
	expect(t, got, map[string]string{
		"pcieDevicesAerFatal": "1",
		// The NVMe device has no aer files, so a zero would be a guess.
		"pcieDevicesAerNonfatal": "n/a", "pcieAerCorrectableTotal": "n/a",
	})
	if d := got["pcieAerDetail"]; !strings.Contains(d, "0000:3b:00.0 gpu cor=5 nonfatal=0 fatal=1") ||
		!strings.Contains(d, "0000:3c:00.0 gpu cor=2") {
		t.Errorf("pcieAerDetail = %q", d)
	}
}

func TestPerDeviceWidthExpectationComesFromTheProfile(t *testing.T) {
	w, err := parseWidthExpectations("0000:3b=16, 0000:3b:00.0=8,0000:5e=16")
	if err != nil {
		t.Fatal(err)
	}
	got := linksCfg(t, "degraded", linkConfig{widths: w})
	// 3b:00.0 is x8 and the longest prefix expects 8; 3c is covered by no
	// entry; 5e is x16 against 16.
	expect(t, got, map[string]string{"pcieLinksBelowExpectedWidth": "0"})
	w, _ = parseWidthExpectations("0000:3b=16,0000:3c=16")
	got = linksCfg(t, "degraded", linkConfig{widths: w})
	expect(t, got, map[string]string{"pcieLinksBelowExpectedWidth": "1"})
	if !strings.Contains(got["pcieExpectedWidthDetail"], "0000:3b:00.0 gpu x8, expected x16") {
		t.Errorf("detail = %q", got["pcieExpectedWidthDetail"])
	}
	if _, ok := links(t, "degraded", "")["pcieLinksBelowExpectedWidth"]; ok {
		t.Error("pcieLinksBelowExpectedWidth emitted with no expectation")
	}
	for _, bad := range []string{"", "0000:3b", "0000:3b=x", "=16", "0000:3b=0", "0000:3b=-4"} {
		if _, err := parseWidthExpectations(bad); err == nil {
			t.Errorf("%q was accepted", bad)
		}
	}
}

func TestExcludedInterfacesAreNotPorts(t *testing.T) {
	got := linksCfg(t, "degraded", linkConfig{exclude: []string{"eth1", "mlx5_0"}})
	expect(t, got, map[string]string{
		"ethPortCount": "1", "ethPortsDown": "0", "fabricLinkPortCount": "0", "fabricLinkPortsNotActive": "0",
	})
	assertNoInfiniBandNames(t, got, "a node whose only InfiniBand device is excluded")
	cfg := linkConfig{exclude: []string{"eth*"}}
	if !cfg.excluded("eth0") || cfg.excluded("ib0") {
		t.Error("glob match is wrong")
	}
}

// assertNoInfiniBandNames fails on any ib* key: a node with no InfiniBand port
// (an Ethernet fabric such as Ultra Ethernet) reports the neutral names only.
func assertNoInfiniBandNames(t *testing.T, got map[string]string, where string) {
	t.Helper()
	for k, v := range got {
		if strings.HasPrefix(k, "ib") && len(k) > 2 && k[2] >= 'A' && k[2] <= 'Z' {
			t.Errorf("%s = %q on %s; an InfiniBand-named key with no InfiniBand port", k, v, where)
		}
	}
}

// An Ethernet fabric: the healthy tree with its one InfiniBand device left out
// leaves an Ethernet port and a RoCE port, and the link metrics come out under
// the neutral names alone, counting no InfiniBand port.
func TestEthernetFabricReportsNeutralNamesOnly(t *testing.T) {
	got := linksCfg(t, "healthy", linkConfig{exclude: []string{"mlx5_0"}})
	expect(t, got, map[string]string{"fabricLinkPortCount": "0", "fabricLinkPortsNotActive": "0", "ethPortCount": "1"})
	assertNoInfiniBandNames(t, got, "an Ethernet-fabric node")
}

// Wherever both are reported, the deprecated name carries exactly the neutral
// name's value, and every neutral link metric has its deprecated twin.
func TestDeprecatedInfiniBandNamesEqualTheNeutralOnes(t *testing.T) {
	for _, tree := range []string{"healthy", "degraded"} {
		got := links(t, tree, "")
		for neutral, old := range deprecatedIBNames {
			nv, nok := got[neutral]
			if !nok {
				// The PHY metrics come from phy.go, not here.
				continue
			}
			if ov, ook := got[old]; !ook || ov != nv {
				t.Errorf("%s: %s = %q but %s = %q, %v", tree, neutral, nv, old, ov, ook)
			}
		}
	}
}
