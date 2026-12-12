// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package main

import (
	"os"
	"path/filepath"
	"testing"
)

// The rate strings below are the kernel's own format, "%d%s Gb/sec (%dX%s)"
// from drivers/infiniband/core/sysfs.c rate_show, with the speed names and
// per-lane rates from ib_speed_attrs in drivers/infiniband/core/verbs.c.
func TestParseIBRate(t *testing.T) {
	for _, tc := range []struct {
		in    string
		gbps  float64
		width int
		ok    bool
	}{
		{"100 Gb/sec (4X EDR)", 100, 4, true},
		{"400 Gb/sec (4X NDR)", 400, 4, true},
		{"200 Gb/sec (2X NDR)", 200, 2, true}, // a 4X port trained at two lanes
		{"2.5 Gb/sec (1X SDR)", 2.5, 1, true},
		{"56 Gb/sec (4X FDR)", 56, 4, true},
		{"800 Gb/sec (4X XDR)\n", 800, 4, true},
		{"", 0, 0, false},
		{"invalid", 0, 0, false},
		{"0 Gb/sec (4X SDR)", 0, 0, false},
	} {
		g, w, ok := parseIBRate(tc.in)
		if ok != tc.ok || g != tc.gbps || w != tc.width {
			t.Errorf("parseIBRate(%q) = %v, %v, %v; want %v, %v, %v", tc.in, g, w, ok, tc.gbps, tc.width, tc.ok)
		}
	}
}

func write(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

// A RoCE device as verbs names its domain: the first ACTIVE port is read, its
// rate carries the width, and its netdev is what the guard compares.
func TestDomainLinkReadsTheRDMAPort(t *testing.T) {
	sys := t.TempDir()
	dev := filepath.Join(sys, "class", "infiniband", "mlx5_0")
	write(t, filepath.Join(dev, "device", "net", "enp1s0f0np0", "ifindex"), "4\n")
	write(t, filepath.Join(dev, "ports", "1", "state"), "1: DOWN\n")
	write(t, filepath.Join(dev, "ports", "1", "phys_state"), "3: Disabled\n")
	write(t, filepath.Join(dev, "ports", "1", "rate"), "10 Gb/sec (4X SDR)\n")
	write(t, filepath.Join(dev, "ports", "2", "state"), "4: ACTIVE\n")
	write(t, filepath.Join(dev, "ports", "2", "phys_state"), "5: LinkUp\n")
	write(t, filepath.Join(dev, "ports", "2", "rate"), "200 Gb/sec (2X NDR)\n")

	for _, domain := range []string{"mlx5_0", "mlx5_0-dgram", "mlx5_0-xrc"} {
		l, netdev, ok := domainLink(sys, domain)
		if !ok || netdev != "enp1s0f0np0" {
			t.Fatalf("%s: ok=%v netdev=%q", domain, ok, netdev)
		}
		if l.Name != "mlx5_0/2" || l.State != "ACTIVE" || l.PhysState != "LinkUp" ||
			!l.RateKnown || l.RateGbps != 200 || !l.WidthKnown || l.Width != 2 {
			t.Errorf("%s: got %+v", domain, l)
		}
	}
	if all := allRDMAPorts(sys); len(all) != 2 || all[0].Name != "mlx5_0/1" || all[0].State != "DOWN" {
		t.Errorf("allRDMAPorts = %+v", all)
	}
}

// EFA's domain carries an endpoint-type suffix and the device has no netdev:
// a reading, and no interface for the guard.
func TestDomainLinkWithoutANetdev(t *testing.T) {
	sys := t.TempDir()
	dev := filepath.Join(sys, "class", "infiniband", "rdmap16s27")
	write(t, filepath.Join(dev, "ports", "1", "state"), "4: ACTIVE\n")
	write(t, filepath.Join(dev, "ports", "1", "rate"), "100 Gb/sec (4X EDR)\n")
	l, netdev, ok := domainLink(sys, "rdmap16s27-rdm")
	if !ok || netdev != "" || l.RateGbps != 100 || l.Width != 4 {
		t.Errorf("got %+v netdev=%q ok=%v", l, netdev, ok)
	}
}

// The tcp provider's domain IS the netdev: speed, and no width.
func TestDomainLinkForANetdev(t *testing.T) {
	sys := t.TempDir()
	write(t, filepath.Join(sys, "class", "net", "eth1", "operstate"), "up\n")
	write(t, filepath.Join(sys, "class", "net", "eth1", "speed"), "200000\n")

	l, netdev, ok := domainLink(sys, "eth1")
	if !ok || netdev != "eth1" {
		t.Fatalf("ok=%v netdev=%q", ok, netdev)
	}
	if l.Class != "netdev" || l.State != "up" || !l.RateKnown || l.RateGbps != 200 || l.WidthKnown {
		t.Errorf("got %+v", l)
	}
}

// A down Ethernet link reports speed -1. That is an unknown, never a 0 Gb/s
// measurement, so link_rate_gbps is omitted and a gate on it fails closed.
func TestUnknownNetdevSpeedIsNotAZero(t *testing.T) {
	sys := t.TempDir()
	write(t, filepath.Join(sys, "class", "net", "eth0", "operstate"), "down\n")
	write(t, filepath.Join(sys, "class", "net", "eth0", "speed"), "-1\n")
	l, _, ok := domainLink(sys, "eth0")
	if !ok || l.RateKnown || l.State != "down" {
		t.Errorf("got %+v, %v", l, ok)
	}
}

// cxi's domain ("cxi0") is in neither class; nothing is reported.
func TestDomainLinkWithNothingUnderSysfs(t *testing.T) {
	if _, _, ok := domainLink(t.TempDir(), "cxi0"); ok {
		t.Error("a domain sysfs knows nothing about must not produce a reading")
	}
	if _, _, ok := domainLink(t.TempDir(), ""); ok {
		t.Error("no domain, no reading")
	}
}

func TestSocketsProvider(t *testing.T) {
	for name, want := range map[string]bool{
		"tcp": true, "tcp;ofi_rxm": true, "udp;ofi_rxd": true,
		"verbs;ofi_rxm": false, "efa": false, "cxi": false,
	} {
		if got := socketsProvider(name); got != want {
			t.Errorf("socketsProvider(%q) = %v, want %v", name, got, want)
		}
	}
}
