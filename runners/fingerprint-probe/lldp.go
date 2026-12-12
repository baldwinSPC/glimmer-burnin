// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package main

import (
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"
)

// Cabling check through LLDP (#727).
//
// The fabric port a test uses is chosen by route, so a miscabled but routable
// link passes. The switch says which port it is, in an LLDP frame it sends every
// 30 seconds by default. This file listens for one frame per interface the
// profile names, and compares the sender's chassis and port with what the
// profile says that interface is cabled to.
//
// NOTHING HERE KNOWS THE TOPOLOGY. The expectation comes from the profile
// through FINGERPRINT_PROBE_EXPECTED_LLDP, and without it the runner does not
// listen and emits no cabling metric, so a gate on cablingMismatches fails
// closed instead of passing on a check nobody configured.
//
// WHEN IT CANNOT LOOK it says n/a. Listening needs an AF_PACKET socket, which
// needs CAP_NET_RAW, which a runner pod does not have unless the profile grants
// it; and the pod must share the host's network namespace to see the host's
// interfaces. This runner never asks for either. Where the NIC firmware answers
// or consumes LLDP itself (some adapters run an offloaded agent that swallows
// the frames before the host stack sees them), no frame arrives and the
// interface is "unverified", never a pass. InfiniBand topology comes from the
// subnet manager and is out of scope.
//
// Not read: lldpd's neighbour table. It is reachable only through lldpcli or
// lldpd's private socket protocol, which the runner image has neither of.

// envExpectedLLDP is a comma-separated list of <interface>=<chassis>|<port>,
// e.g. "eth2=leaf1|Ethernet1/3,eth3=leaf2|Ethernet1/3". chassis matches the
// neighbour's chassis ID or system name, port its port ID or port description,
// both case-insensitively.
const envExpectedLLDP = "FINGERPRINT_PROBE_EXPECTED_LLDP"

// envLLDPTimeout is how many seconds to wait for a frame on each interface.
const envLLDPTimeout = "FINGERPRINT_PROBE_LLDP_TIMEOUT_SECONDS"

const (
	defaultLLDPTimeout = 35 // one default transmit interval (30s) plus margin
	maxLLDPTimeout     = 120
)

// errNoRawSocket is returned by a capture that was not allowed to listen.
var errNoRawSocket = errors.New("no AF_PACKET socket (CAP_NET_RAW missing or not Linux)")

type lldpNeighbor struct {
	chassis, port, sysName, portDesc string
}

type lldpExpect struct{ chassis, port string }

func (e lldpExpect) matches(n lldpNeighbor) bool {
	eq := func(a, b string) bool { return strings.EqualFold(strings.TrimSpace(a), strings.TrimSpace(b)) }
	return (eq(e.chassis, n.chassis) || (n.sysName != "" && eq(e.chassis, n.sysName))) &&
		(eq(e.port, n.port) || (n.portDesc != "" && eq(e.port, n.portDesc)))
}

func parseLLDPExpectations(s string) (map[string]lldpExpect, error) {
	out := map[string]lldpExpect{}
	for _, item := range strings.Split(s, ",") {
		item = strings.TrimSpace(item)
		if item == "" {
			continue
		}
		iface, rest, ok := strings.Cut(item, "=")
		chassis, port, ok2 := strings.Cut(rest, "|")
		iface, chassis, port = strings.TrimSpace(iface), strings.TrimSpace(chassis), strings.TrimSpace(port)
		if !ok || !ok2 || iface == "" || chassis == "" || port == "" {
			return nil, fmt.Errorf("%q is not <interface>=<chassis>|<port>", item)
		}
		if _, dup := out[iface]; dup {
			return nil, fmt.Errorf("interface %q is listed twice", iface)
		}
		out[iface] = lldpExpect{chassis, port}
	}
	if len(out) == 0 {
		return nil, errors.New("no entries")
	}
	return out, nil
}

// parseLLDP reads one Ethernet frame. The first two TLVs must be chassis ID and
// port ID, as the standard requires; anything else is not an LLDP frame.
func parseLLDP(frame []byte) (lldpNeighbor, bool) {
	const hdr = 14
	if len(frame) < hdr+4 || frame[12] != 0x88 || frame[13] != 0xcc {
		return lldpNeighbor{}, false
	}
	b := frame[hdr:]
	var n lldpNeighbor
	var haveChassis, havePort bool
	for idx := 0; len(b) >= 2; idx++ {
		typ := int(b[0] >> 1)
		l := int(b[0]&1)<<8 | int(b[1])
		if len(b) < 2+l {
			return lldpNeighbor{}, false
		}
		v := b[2 : 2+l]
		b = b[2+l:]
		if (idx == 0 && typ != 1) || (idx == 1 && typ != 2) {
			return lldpNeighbor{}, false
		}
		switch typ {
		case 0:
			return n, haveChassis && havePort
		case 1:
			n.chassis, haveChassis = lldpID(v, 4)
		case 2:
			n.port, havePort = lldpID(v, 3)
		case 4:
			n.portDesc = printable(v)
		case 5:
			n.sysName = printable(v)
		}
	}
	return n, haveChassis && havePort
}

// lldpID renders a chassis or port ID. macSubtype is the subtype that carries a
// MAC address (4 for chassis, 3 for port).
func lldpID(v []byte, macSubtype byte) (string, bool) {
	if len(v) < 2 {
		return "", false
	}
	sub, val := v[0], v[1:]
	if sub == macSubtype && len(val) == 6 {
		parts := make([]string, 6)
		for i, c := range val {
			parts[i] = hex.EncodeToString([]byte{c})
		}
		return strings.Join(parts, ":"), true
	}
	if s := printable(val); s != "" && s == string(val) {
		return s, true
	}
	return hex.EncodeToString(val), true
}

func printable(b []byte) string {
	s := string(b)
	for _, r := range s {
		if !unicode.IsPrint(r) {
			return ""
		}
	}
	return strings.TrimSpace(s)
}

// lldpMetrics compares what was heard with what was expected. seen holds an
// entry per interface a frame arrived on.
func lldpMetrics(expected map[string]lldpExpect, seen map[string]lldpNeighbor, capErr error) []kv {
	if capErr != nil {
		logf("fingerprint-probe: LLDP not listened for: %v", capErr)
		return []kv{{"cablingMismatches", notAvailable}, {"cablingPortsChecked", notAvailable},
			{"cablingPortsUnverified", strconv.Itoa(len(expected))}}
	}
	ifaces := make([]string, 0, len(expected))
	for k := range expected {
		ifaces = append(ifaces, k)
	}
	sort.Strings(ifaces)
	checked, mismatched, unverified := 0, 0, 0
	var detail []string
	for _, ifc := range ifaces {
		n, ok := seen[ifc]
		if !ok {
			unverified++
			detail = append(detail, ifc+" no LLDP frame")
			continue
		}
		checked++
		if !expected[ifc].matches(n) {
			mismatched++
			detail = append(detail, fmt.Sprintf("%s expected %s|%s, neighbour is %s|%s", ifc,
				expected[ifc].chassis, expected[ifc].port, n.chassis, n.port))
		}
	}
	out := []kv{
		{"cablingMismatches", countOrNA(mismatched, unverified)},
		{"cablingPortsChecked", strconv.Itoa(checked)},
		{"cablingPortsUnverified", strconv.Itoa(unverified)},
	}
	if len(detail) > 0 {
		out = append(out, kv{"cablingDetail", joinLimited(detail)})
	}
	return out
}

func loadLLDPTimeout() time.Duration {
	n := envInt(envLLDPTimeout, defaultLLDPTimeout)
	if n > maxLLDPTimeout {
		logf("fingerprint-probe: %s=%d is above the %d second limit; using %d", envLLDPTimeout, n, maxLLDPTimeout, maxLLDPTimeout)
		n = maxLLDPTimeout
	}
	return time.Duration(n) * time.Second
}

// cablingLinks reads the profile's expectation and, when there is one, listens.
// capture is injected so the comparison is testable without a raw socket.
func cablingLinks(getenv func(string) string, timeout time.Duration,
	capture func(ifaces []string, timeout time.Duration) (map[string]lldpNeighbor, error)) []kv {
	raw := strings.TrimSpace(getenv(envExpectedLLDP))
	if raw == "" {
		return nil
	}
	expected, err := parseLLDPExpectations(raw)
	if err != nil {
		logf("fingerprint-probe: %s: %v; cabling metrics not emitted", envExpectedLLDP, err)
		return nil
	}
	ifaces := make([]string, 0, len(expected))
	for k := range expected {
		ifaces = append(ifaces, k)
	}
	sort.Strings(ifaces)
	seen, err := capture(ifaces, timeout)
	return lldpMetrics(expected, seen, err)
}

// reportCabling is what main reaches through reportPhyAndCabling.
func reportCabling() []kv {
	if strings.TrimSpace(os.Getenv(envExpectedLLDP)) == "" {
		return nil
	}
	return cablingLinks(os.Getenv, loadLLDPTimeout(), captureLLDP)
}
