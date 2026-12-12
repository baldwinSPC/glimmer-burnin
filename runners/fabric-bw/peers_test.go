// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package main

import (
	"errors"
	"net"
	"strings"
	"testing"
	"time"
)

// mustPeers builds an allowlist for a test, failing it on a refusal.
func mustPeers(t *testing.T, hosts ...string) *peerAllowlist {
	t.Helper()
	p, err := newPeerAllowlist(hosts...)
	if err != nil {
		t.Fatalf("newPeerAllowlist(%q): %v", hosts, err)
	}
	return p
}

func TestPeerAllowlistRefusesMalformedSchedules(t *testing.T) {
	for _, bad := range []string{
		"server.svc:22",
		"http://server.svc",
		"server.svc/path",
		"user@server.svc",
		" server.svc",
		"-leading.svc",
		"0.0.0.0",
		"::",
		"224.0.0.1",
		strings.Repeat("a", 64) + ".svc",
	} {
		if _, err := newPeerAllowlist(bad); err == nil {
			t.Errorf("newPeerAllowlist(%q) accepted it; want a refusal", bad)
		}
	}
	for _, good := range []string{"client.bp-run-t0-a1-abcd1234.burnin.svc", "10.0.0.11", "fd00::1", "node-a.example."} {
		if _, err := newPeerAllowlist(good); err != nil {
			t.Errorf("newPeerAllowlist(%q): %v; want it accepted", good, err)
		}
	}
}

// An address that is not the scheduled peer is refused without a socket being
// opened: the refusal comes back as errPeerRefused, which a network error
// never is.
func TestPeerAllowlistRefusesAnUnexpectedPeer(t *testing.T) {
	p := mustPeers(t, "10.0.0.11")
	p.lookup = func(string) ([]net.IP, error) {
		t.Fatal("an IP-only allowlist has no host name to resolve")
		return nil, nil
	}
	for _, host := range []string{"10.0.0.12", "metadata.internal", "10.0.0.11:22"} {
		c, err := p.dial("tcp", host, 1, time.Millisecond)
		if c != nil {
			_ = c.Close()
		}
		if !errors.Is(err, errPeerRefused) {
			t.Errorf("dial(%q) = %v; want errPeerRefused", host, err)
		}
	}
	var nilList *peerAllowlist
	if _, err := nilList.dial("tcp", "10.0.0.11", 1, time.Millisecond); !errors.Is(err, errPeerRefused) {
		t.Errorf("a nil allowlist dialled: %v; want errPeerRefused", err)
	}
	if _, err := p.dial("tcp", "10.0.0.11", 0, time.Millisecond); !errors.Is(err, errPeerRefused) {
		t.Errorf("port 0 was dialled: %v; want errPeerRefused", err)
	}
}

// The client learns its peer's IP from the connection it made by NAME, so an
// IP is admitted when the scheduled name resolves to it — and only then.
func TestPeerAllowlistAdmitsAddressesOfTheScheduledName(t *testing.T) {
	p := mustPeers(t, "Server.Run.NS.svc")
	p.lookup = func(h string) ([]net.IP, error) {
		if h != "server.run.ns.svc" {
			t.Errorf("resolved %q; want the scheduled name", h)
		}
		return []net.IP{net.ParseIP("127.0.0.1")}, nil
	}
	if got, err := p.target("127.0.0.1"); err != nil || got != "127.0.0.1" {
		t.Errorf("target(127.0.0.1) = %q, %v; want the resolved address admitted", got, err)
	}
	if got, err := p.target("server.run.ns.svc"); err != nil || got != "Server.Run.NS.svc" {
		t.Errorf("target(name) = %q, %v; want the entry exactly as scheduled", got, err)
	}
	if _, err := p.target("127.0.0.2"); !errors.Is(err, errPeerRefused) {
		t.Errorf("target(127.0.0.2) = %v; want errPeerRefused for an address the name does not resolve to", err)
	}
}

// The admitted path really connects.
func TestPeerAllowlistDialsTheScheduledPeer(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ln.Close() }()
	port := ln.Addr().(*net.TCPAddr).Port
	c, err := mustPeers(t, "127.0.0.1").dial("tcp", "127.0.0.1", port, time.Second)
	if err != nil {
		t.Fatalf("dialling the scheduled peer: %v", err)
	}
	_ = c.Close()
}
