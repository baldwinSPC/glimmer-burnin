// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package main

import (
	"fmt"
	"math"
	"net"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
)

// The rotation: every ACTIVE rail, in both directions (#726).
//
// A soak that runs one rail in one direction certifies that rail in that
// direction and says nothing about the rest of the node. A second rail with a
// marginal optic, or a transceiver whose TRANSMIT side is the one failing warm,
// passes untouched. So the soak's windows rotate: each window runs on the next
// (rail pair, direction) slot, round-robin, for the same total duration as
// before. A node with four rails gets eight slots and each slot an eighth of
// the soak, which keeps the soak's cost what the profile asked for while every
// rail and direction is exercised over its whole length, warm as well as cold.
//
// The client drives it. Before each window it tells the server, over the
// control channel, which server rail and which direction the window uses:
//
//	forward  the server starts an ib_write_bw listener on that rail and the
//	         client writes to it — the direction this runner always ran
//	reverse  the client starts the listener on its own rail and the server
//	         writes to it, then returns perftest's output for the client to
//	         read with the same parser and the same failure rules
//
// Reverse is a ROLE SWAP rather than perftest's --reversed flag, because the
// side that prints perftest's result table is the sender, and the swap keeps
// the measurement exactly ib_write_bw's in both directions.
//
// minBandwidthGbps and the other whole-soak figures are computed over every
// window, so they are now the minimum over all rails and directions. The
// per-rail and per-direction figures beside them say WHERE the minimum was.

// direction is which way a window's data flows.
type direction string

const (
	dirForward direction = "forward" // the client writes to the server
	dirReverse direction = "reverse" // the server writes to the client
)

// railInfo is what one end tells the other about one of its rails, and all
// either end needs to point perftest at it.
type railInfo struct {
	Key       string `json:"key"`
	Device    string `json:"device"`
	Port      int    `json:"port"`
	LinkLayer string `json:"linkLayer,omitempty"`
	GIDIndex  int    `json:"gidIndex"`
	GIDAddr   string `json:"gidAddr,omitempty"`
	Subnet    string `json:"subnet,omitempty"`
	// Primary marks the rail the route to the peer selected (selectPort). The
	// two primaries are the one pairing both ends already agree on.
	Primary bool `json:"primary,omitempty"`
}

func (r railInfo) port() rdmaPort {
	return rdmaPort{Device: r.Device, Port: r.Port, LinkLayer: r.LinkLayer, State: "ACTIVE",
		GIDIndex: r.GIDIndex, GIDAddr: r.GIDAddr}
}

// exercisableRails is every ACTIVE port on this node, as a rail the soak will
// carry traffic on.
//
// The caller has resolved each port's GID; primary is the port
// selectPort chose, whose GID was matched to the route rather than picked as
// the lowest. An ACTIVE RoCE port with no RoCE v2 IPv4 GID cannot be pointed
// at, and it is an ERROR naming it rather than a rail quietly left out: a soak
// that skipped it would report every rail clean while one was never tested.
//
// subnet says what each rail shares with its partner on the other node (see
// subnetOf); nil leaves it empty, which pairs by route and position only.
func exercisableRails(ports []rdmaPort, primary rdmaPort, subnet func(rdmaPort) string) ([]railInfo, error) {
	var out []railInfo
	var bad []string
	for _, p := range ports {
		if !p.active() {
			continue
		}
		isPrimary := railKey(p) == railKey(primary)
		if isPrimary {
			p = primary
		}
		if p.LinkLayer == linkLayerEthernet && p.GIDIndex < 0 {
			bad = append(bad, railKey(p)+" is ACTIVE but has no RoCE v2 IPv4 GID to run perftest over")
			continue
		}
		r := railInfo{
			Key: railKey(p), Device: p.Device, Port: p.Port, LinkLayer: p.LinkLayer,
			GIDIndex: p.GIDIndex, GIDAddr: p.GIDAddr, Primary: isPrimary,
		}
		if subnet != nil {
			r.Subnet = subnet(p)
		}
		out = append(out, r)
	}
	if len(bad) > 0 {
		return nil, fmt.Errorf("%s", strings.Join(bad, "; "))
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("no ACTIVE RDMA port: %s", summarise(ports))
	}
	return out, nil
}

// subnetOf is what a rail shares with its partner on the other node and
// usually not with a different fabric. On RoCE it is the network GIDAddr sits
// in, read from the netdev's own address and mask; on InfiniBand it is the
// 64-bit subnet prefix of GID 0, which the subnet manager assigns per fabric.
// "Usually", because a flat network or the default IB prefix gives every rail
// the same value, which pairRails detects and falls back from. "" when it
// cannot be read.
//
// Here and not in rdma.go, which is shared verbatim with the single-link
// runners that never pair rails.
func subnetOf(p rdmaPort) string {
	if p.LinkLayer == linkLayerEthernet {
		ip := net.ParseIP(p.GIDAddr)
		if ip == nil || p.NetDev == "" {
			return ""
		}
		ifc, err := net.InterfaceByName(p.NetDev)
		if err != nil {
			return ""
		}
		addrs, err := ifc.Addrs()
		if err != nil {
			return ""
		}
		for _, a := range addrs {
			if n, ok := a.(*net.IPNet); ok && n.IP.Equal(ip) {
				ones, _ := n.Mask.Size()
				return fmt.Sprintf("%s/%d", n.IP.Mask(n.Mask), ones)
			}
		}
		return ""
	}
	gid := readTrimmed(filepath.Join(sysInfiniband, p.Device, "ports", strconv.Itoa(p.Port), "gids", "0"))
	if groups := strings.Split(gid, ":"); len(groups) == 8 {
		return strings.Join(groups[:4], ":")
	}
	return ""
}

// railPair is one rail on the client node and the rail on the server node its
// traffic runs to.
type railPair struct {
	Client, Server railInfo
	// why says how the pair was chosen, for the log line.
	why string
}

func (p railPair) String() string { return p.Client.Key + "<->" + p.Server.Key }

// pairRails matches every client rail to one server rail.
//
// Names cannot do it: the same cable lands on different device names at its
// two ends (rdma.go). In order of trust:
//
//  1. the two primaries, which each end chose by the route to the other;
//  2. a subnet only one unpaired rail on each side is on;
//  3. what is left, in sorted order, when the subnets cannot tell rails apart
//     (a flat network, or InfiniBand's default prefix on every fabric).
//
// A rail left over on either side — the two nodes have different rail counts —
// is an ERROR naming it, as is a pair whose link layers differ. Never a skip:
// the point of the rotation is that no rail goes untested without saying so.
func pairRails(client, server []railInfo) ([]railPair, error) {
	cs := append([]railInfo(nil), client...)
	ss := append([]railInfo(nil), server...)
	sort.Slice(cs, func(i, j int) bool { return cs[i].Key < cs[j].Key })
	sort.Slice(ss, func(i, j int) bool { return ss[i].Key < ss[j].Key })
	cUsed := make([]bool, len(cs))
	sUsed := make([]bool, len(ss))
	var pairs []railPair

	for i, c := range cs {
		if !c.Primary {
			continue
		}
		for j, s := range ss {
			if s.Primary && !sUsed[j] {
				pairs = append(pairs, railPair{Client: c, Server: s, why: "each end's route to the other"})
				cUsed[i], sUsed[j] = true, true
				break
			}
		}
		break
	}

	count := func(rails []railInfo, used []bool, subnet string) (n, at int) {
		for k, r := range rails {
			if !used[k] && r.Subnet == subnet {
				n, at = n+1, k
			}
		}
		return n, at
	}
	for i, c := range cs {
		if cUsed[i] || c.Subnet == "" {
			continue
		}
		nc, _ := count(cs, cUsed, c.Subnet)
		ns, j := count(ss, sUsed, c.Subnet)
		if nc == 1 && ns == 1 {
			pairs = append(pairs, railPair{Client: c, Server: ss[j], why: "the only rail on each end in " + c.Subnet})
			cUsed[i], sUsed[j] = true, true
		}
	}

	j := 0
	for i, c := range cs {
		if cUsed[i] {
			continue
		}
		for j < len(ss) && sUsed[j] {
			j++
		}
		if j == len(ss) {
			break
		}
		pairs = append(pairs, railPair{Client: c, Server: ss[j], why: "by position; the subnets do not tell these rails apart"})
		cUsed[i], sUsed[j] = true, true
	}

	var bad []string
	for i, c := range cs {
		if !cUsed[i] {
			bad = append(bad, fmt.Sprintf("%s rail %s has no partner on the %s node (%d rails here, %d there)",
				pairRoleClient, c.Key, pairRoleServer, len(cs), len(ss)))
		}
	}
	for j, s := range ss {
		if !sUsed[j] {
			bad = append(bad, fmt.Sprintf("%s rail %s has no partner on the %s node (%d rails there, %d here)",
				pairRoleServer, s.Key, pairRoleClient, len(ss), len(cs)))
		}
	}
	for _, p := range pairs {
		if p.Client.LinkLayer != p.Server.LinkLayer {
			bad = append(bad, fmt.Sprintf("rails %s pair %s with %s", p, p.Client.LinkLayer, p.Server.LinkLayer))
		}
	}
	if len(bad) > 0 {
		return nil, fmt.Errorf("%s", strings.Join(bad, "; "))
	}
	// The primary pair first, so the first window is the link the soak always
	// started on; the rest in client-rail order.
	sort.SliceStable(pairs, func(a, b int) bool {
		if pairs[a].Client.Primary != pairs[b].Client.Primary {
			return pairs[a].Client.Primary
		}
		return pairs[a].Client.Key < pairs[b].Client.Key
	})
	return pairs, nil
}

// slot is one (rail pair, direction) the rotation cycles through.
type slot struct {
	pair int
	dir  direction
}

// rotation is the soak's schedule: every pair, both directions.
type rotation struct {
	pairs []railPair
	slots []slot
}

func newRotation(pairs []railPair) *rotation {
	r := &rotation{pairs: pairs}
	for i := range pairs {
		r.slots = append(r.slots, slot{pair: i, dir: dirForward}, slot{pair: i, dir: dirReverse})
	}
	return r
}

// at is the slot window n runs on.
func (r *rotation) at(n int) int { return n % len(r.slots) }

func (r *rotation) name(sl int) string {
	s := r.slots[sl]
	return fmt.Sprintf("%s %s", r.pairs[s.pair], s.dir)
}

// checkCoverage refuses a soak too short to give every slot one window. The
// total duration is the profile's and stays fixed, so a node with more rails
// than the soak has windows for cannot be covered, and running anyway would
// leave rails untested behind a pass.
func checkCoverage(durationSeconds, windowSeconds int, r *rotation) error {
	if have := durationSeconds / windowSeconds; have < len(r.slots) {
		return fmt.Errorf("a %ds soak in %ds windows holds %d windows, fewer than the %d it needs "+
			"to run every rail in both directions (%d rail pairs × 2); raise BURNIN_DURATION_SECONDS "+
			"or lower FABRIC_SOAK_WINDOW_SECONDS", durationSeconds, windowSeconds, have, len(r.slots), len(r.pairs))
	}
	return nil
}

// unexercised names every slot no window ran on. A slot whose windows all
// FAILED is not here — those are failures and the verdict is Fail — this is
// the slot the soak could never set up at all, which is unjudged.
func (r *rotation) unexercised(s *soak) []string {
	var out []string
	for sl := range r.slots {
		if s.attemptsIn(sl) == 0 {
			out = append(out, r.name(sl))
		}
	}
	return out
}

// spreadPct is (best − worst) / best × 100, the registry's spread shape.
func spreadPct(a, b float64) float64 {
	best, worst := math.Max(a, b), math.Min(a, b)
	if best <= 0 {
		return 0
	}
	return 100 * (best - worst) / best
}

// emitRotation prints the per-direction and per-rail figures.
//
// Each is omitted when what it describes has no completed window — never a
// zero — except railBandwidthSpreadPct on a node with one rail, which is n/a:
// a positive claim that there is nothing to spread across.
func emitRotation(s *soak, r *rotation) {
	if r == nil || len(r.pairs) == 0 {
		return
	}
	metric("railsSoaked", strconv.Itoa(len(r.pairs)))

	byDir := func(d direction) (float64, bool) {
		return s.minWhere(func(sl int) bool { return r.slots[sl].dir == d })
	}
	fwd, fok := byDir(dirForward)
	rev, rok := byDir(dirReverse)
	if fok {
		metric("forwardMinBandwidthGbps", trim(fwd))
	}
	if rok {
		metric("reverseMinBandwidthGbps", trim(rev))
	}
	if fok && rok {
		metric("directionImbalancePct", trim(spreadPct(fwd, rev)))
	}

	mins := make([]float64, len(r.pairs))
	labels := make([]string, 0, len(r.pairs))
	all := true
	for i := range r.pairs {
		v, ok := s.minWhere(func(sl int) bool { return r.slots[sl].pair == i })
		if !ok {
			all = false
			continue
		}
		mins[i] = v
		labels = append(labels, r.pairs[i].Client.Key+"="+trim(v))
	}
	if len(labels) > 0 {
		metric("railMinBandwidths", strings.Join(labels, ","))
	}
	if !all {
		return
	}
	lo, hi := 0, 0
	for i := range mins {
		if mins[i] < mins[lo] {
			lo = i
		}
		if mins[i] > mins[hi] {
			hi = i
		}
	}
	metric("worstRail", r.pairs[lo].String())
	if len(r.pairs) == 1 {
		metric("railBandwidthSpreadPct", "n/a")
		return
	}
	metric("railBandwidthSpreadPct", trim(spreadPct(mins[hi], mins[lo])))
}
