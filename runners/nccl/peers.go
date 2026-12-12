// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package main

import (
	"errors"
	"fmt"
	"net"
	"sort"
	"strconv"
	"strings"
	"time"
)

// The scheduled-peer allowlist: the only addresses this runner will dial.
//
// A fabric runner dials exactly one other party, and the rendezvous contract
// names it: BURNIN_PEER_HOST for a Pair client, the root's host name for a Group
// rank, and for a Pair server — which is deliberately not told its peer (#287) —
// the address the peer's hello arrived from. Every dial goes through
// peerAllowlist.dial, which refuses anything that is not one of those or an
// address one of those names resolves to. So a value that reaches a dial by
// some other route (a mistyped variable, an address read from the wrong
// field, an injected "host:port/path") is refused with an error naming what
// was scheduled, rather than connected to.
//
// This file is byte-identical in every Pair runner that dials its peer;
// runners/sharedsource_test.go holds the copies in step.

// errPeerRefused marks every refusal, so a caller can tell "not the scheduled
// peer" from a network error and say which it was.
var errPeerRefused = errors.New("not the scheduled rendezvous peer")

// peerAllowlist is the set of scheduled peer addresses. The zero value and a
// nil pointer allow nothing.
type peerAllowlist struct {
	// entries maps an entry's canonical form (a lower-cased host name, or an
	// IP's String form) to the address exactly as it was scheduled. A dial
	// uses the stored entry, never the caller's argument.
	entries map[string]string
	// lookup resolves a scheduled host name; net.LookupIP outside tests.
	lookup func(string) ([]net.IP, error)
}

// newPeerAllowlist returns an allowlist holding the scheduled hosts. An empty
// host is skipped, not refused: a Pair server has no BURNIN_PEER_HOST to give.
func newPeerAllowlist(scheduled ...string) (*peerAllowlist, error) {
	p := &peerAllowlist{entries: map[string]string{}, lookup: net.LookupIP}
	for _, h := range scheduled {
		if h == "" {
			continue
		}
		if err := p.allow(h); err != nil {
			return nil, err
		}
	}
	return p, nil
}

// allow adds one scheduled peer: a bare host name or an IP literal. A port, a
// scheme, a path, user info or whitespace is refused, as is an address that
// cannot be one host (unspecified or multicast).
func (p *peerAllowlist) allow(host string) error {
	if p == nil || p.entries == nil {
		return errors.New("no peer allowlist to add to")
	}
	key, err := canonicalPeer(host)
	if err != nil {
		return err
	}
	p.entries[key] = host
	return nil
}

// canonicalPeer validates a scheduled or requested peer and returns the form
// it is keyed by.
func canonicalPeer(host string) (string, error) {
	if host == "" {
		return "", errors.New("empty peer address")
	}
	if ip := net.ParseIP(host); ip != nil {
		if ip.IsUnspecified() || ip.IsMulticast() {
			return "", fmt.Errorf("peer %q is not a single host address", host)
		}
		return ip.String(), nil
	}
	if !validHostName(host) {
		return "", fmt.Errorf("peer %q is neither an IP address nor a DNS host name", host)
	}
	return strings.ToLower(strings.TrimSuffix(host, ".")), nil
}

// validHostName is RFC 1123: dot-separated labels of letters, digits and
// hyphens, 1–63 bytes each, not starting or ending with a hyphen, 253 bytes in
// all. One trailing dot (a fully qualified name) is accepted.
func validHostName(host string) bool {
	host = strings.TrimSuffix(host, ".")
	if host == "" || len(host) > 253 {
		return false
	}
	for _, label := range strings.Split(host, ".") {
		if label == "" || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
			return false
		}
		for i := 0; i < len(label); i++ {
			c := label[i]
			if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-') {
				return false
			}
		}
	}
	return true
}

// target returns the scheduled entry a requested peer matches. An IP that is
// not itself scheduled is matched against the addresses the scheduled host
// names resolve to NOW — the client learns its peer's address from the
// connection it made by name, and DNS is the only thing that ties the two.
func (p *peerAllowlist) target(host string) (string, error) {
	if p == nil || len(p.entries) == 0 {
		return "", fmt.Errorf("refusing to dial %q: no peer is scheduled: %w", host, errPeerRefused)
	}
	key, err := canonicalPeer(host)
	if err != nil {
		return "", fmt.Errorf("refusing to dial: %v: %w", err, errPeerRefused)
	}
	if entry, ok := p.entries[key]; ok {
		return entry, nil
	}
	if net.ParseIP(key) != nil && p.lookup != nil {
		for k := range p.entries {
			if net.ParseIP(k) != nil {
				continue
			}
			addrs, err := p.lookup(k)
			if err != nil {
				continue
			}
			for _, a := range addrs {
				if a.String() == key {
					p.entries[key] = key
					return p.entries[key], nil
				}
			}
		}
	}
	return "", fmt.Errorf("refusing to dial %s: %w (scheduled: %s)",
		host, errPeerRefused, strings.Join(p.scheduled(), ", "))
}

// scheduled lists the scheduled entries, sorted, for an error message.
func (p *peerAllowlist) scheduled() []string {
	out := make([]string, 0, len(p.entries))
	for _, e := range p.entries {
		out = append(out, e)
	}
	sort.Strings(out)
	return out
}

// dial connects to a scheduled peer, or refuses without touching the network.
// A UDP "dial" sends nothing; it is how the route lookups ask the kernel which
// local address reaches the peer, and it is held to the same list.
func (p *peerAllowlist) dial(network, host string, port int, timeout time.Duration) (net.Conn, error) {
	entry, err := p.target(host)
	if err != nil {
		return nil, err
	}
	if port < 1 || port > 65535 {
		return nil, fmt.Errorf("refusing to dial %s: port %d is out of range: %w", entry, port, errPeerRefused)
	}
	// gosec's G704 taint tracker has no way to be told about a validator, so
	// it still sees the environment variable this entry was scheduled from.
	// This is the ONE dial in the runner, and the line above is the check it
	// asks for: entry is the allowlist's own stored value, never the caller's.
	//nolint:gosec // G704: entry is a scheduled-peer allowlist entry, validated by target above
	return net.DialTimeout(network, net.JoinHostPort(entry, strconv.Itoa(port)), timeout)
}
