// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package main

import (
	"strings"
	"testing"
	"time"
)

func tlv(typ int, val ...byte) []byte {
	return append([]byte{byte(typ<<1) | byte(len(val)>>8), byte(len(val))}, val...)
}

// frame builds an LLDP frame: chassis ID (MAC subtype 4 when mac, else locally
// assigned text subtype 7), port ID (interface name subtype 5), TTL, optional
// system name and port description, end of LLDPDU.
func frame(chassis string, mac bool, port, sysName, portDesc string) []byte {
	f := []byte{0x01, 0x80, 0xc2, 0x00, 0x00, 0x0e, 2, 0, 0, 0, 0, 1, 0x88, 0xcc}
	if mac {
		f = append(f, tlv(1, append([]byte{4}, 0xaa, 0xbb, 0xcc, 0x00, 0x11, 0x22)...)...)
	} else {
		f = append(f, tlv(1, append([]byte{7}, chassis...)...)...)
	}
	f = append(f, tlv(2, append([]byte{5}, port...)...)...)
	f = append(f, tlv(3, 0, 120)...)
	if portDesc != "" {
		f = append(f, tlv(4, []byte(portDesc)...)...)
	}
	if sysName != "" {
		f = append(f, tlv(5, []byte(sysName)...)...)
	}
	return append(f, 0, 0)
}

func TestParseLLDP(t *testing.T) {
	n, ok := parseLLDP(frame("", true, "Ethernet1/3", "leaf1", "to node-7"))
	if !ok || n.chassis != "aa:bb:cc:00:11:22" || n.port != "Ethernet1/3" || n.sysName != "leaf1" || n.portDesc != "to node-7" {
		t.Fatalf("parsed %+v ok=%v", n, ok)
	}
	n, ok = parseLLDP(frame("leaf2", false, "swp4", "", ""))
	if !ok || n.chassis != "leaf2" || n.port != "swp4" {
		t.Fatalf("parsed %+v ok=%v", n, ok)
	}
}

func TestParseLLDPRejectsWhatIsNotAFrame(t *testing.T) {
	good := frame("leaf1", false, "swp1", "", "")
	cases := map[string][]byte{
		"empty":          nil,
		"wrong type":     append([]byte{1, 2, 3, 4, 5, 6, 1, 2, 3, 4, 5, 6, 0x08, 0x00}, good[14:]...),
		"truncated":      good[:20],
		"port first":     append(append([]byte{}, good[:14]...), append(tlv(2, 5, 'x'), tlv(1, 7, 'y')...)...),
		"no port id":     append(append([]byte{}, good[:14]...), append(tlv(1, 7, 'y'), 0, 0)...),
		"length overrun": append(append([]byte{}, good[:14]...), 0x02, 0xff, 7),
	}
	for name, f := range cases {
		if n, ok := parseLLDP(f); ok {
			t.Errorf("%s parsed as %+v", name, n)
		}
	}
}

func TestParseLLDPExpectations(t *testing.T) {
	m, err := parseLLDPExpectations("eth2=leaf1|Ethernet1/3, eth3 = leaf2|Ethernet1/3")
	if err != nil || len(m) != 2 || m["eth3"] != (lldpExpect{"leaf2", "Ethernet1/3"}) {
		t.Fatalf("got %v, %v", m, err)
	}
	for _, bad := range []string{"", "eth2", "eth2=leaf1", "eth2=|p", "=a|b", "e=a|b,e=c|d"} {
		if _, err := parseLLDPExpectations(bad); err == nil {
			t.Errorf("%q parsed", bad)
		}
	}
}

func fakeCapture(seen map[string]lldpNeighbor, err error) func([]string, time.Duration) (map[string]lldpNeighbor, error) {
	return func([]string, time.Duration) (map[string]lldpNeighbor, error) { return seen, err }
}

func cabling(t *testing.T, env string, seen map[string]lldpNeighbor, err error) map[string]string {
	t.Helper()
	return phyKV(cablingLinks(func(string) string { return env }, time.Second, fakeCapture(seen, err)))
}

func TestCablingMatchesAndMismatches(t *testing.T) {
	env := "eth2=leaf1|Ethernet1/3,eth3=leaf2|Ethernet1/3"
	good, _ := parseLLDP(frame("", true, "Ethernet1/3", "leaf1", ""))
	other, _ := parseLLDP(frame("leaf2", false, "Ethernet1/7", "", ""))
	got := cabling(t, env, map[string]lldpNeighbor{"eth2": good, "eth3": other}, nil)
	expect(t, got, map[string]string{"cablingMismatches": "1", "cablingPortsChecked": "2", "cablingPortsUnverified": "0"})
	if d := got["cablingDetail"]; !strings.Contains(d, "eth3 expected leaf2|Ethernet1/3, neighbour is leaf2|Ethernet1/7") {
		t.Errorf("cablingDetail = %q", d)
	}

	// System name and port description also satisfy the expectation, case-insensitively.
	got = cabling(t, "eth2=LEAF1|to node-7", map[string]lldpNeighbor{
		"eth2": {chassis: "aa:bb:cc:00:11:22", port: "Ethernet1/3", sysName: "leaf1", portDesc: "to node-7"}}, nil)
	expect(t, got, map[string]string{"cablingMismatches": "0", "cablingPortsChecked": "1"})
}

func TestCablingASilentPortIsUnverifiedNeverAPass(t *testing.T) {
	got := cabling(t, "eth2=leaf1|p1,eth3=leaf2|p2", map[string]lldpNeighbor{}, nil)
	expect(t, got, map[string]string{"cablingMismatches": "n/a", "cablingPortsChecked": "0", "cablingPortsUnverified": "2"})

	// A confirmed mismatch is still a number when another port is silent.
	got = cabling(t, "eth2=leaf1|p1,eth3=leaf2|p2", map[string]lldpNeighbor{"eth2": {chassis: "x", port: "y"}}, nil)
	expect(t, got, map[string]string{"cablingMismatches": "1", "cablingPortsUnverified": "1"})
}

func TestCablingWithoutRawSocketIsNA(t *testing.T) {
	got := cabling(t, "eth2=leaf1|p1", nil, errNoRawSocket)
	expect(t, got, map[string]string{"cablingMismatches": "n/a", "cablingPortsChecked": "n/a", "cablingPortsUnverified": "1"})
}

func TestCablingNeedsAnExpectationFromTheProfile(t *testing.T) {
	called := false
	capture := func([]string, time.Duration) (map[string]lldpNeighbor, error) { called = true; return nil, nil }
	for _, env := range []string{"", "  ", "garbage"} {
		if m := cablingLinks(func(string) string { return env }, time.Second, capture); len(m) != 0 {
			t.Errorf("env %q emitted %v", env, m)
		}
	}
	if called {
		t.Error("listened without a usable expectation")
	}
}
