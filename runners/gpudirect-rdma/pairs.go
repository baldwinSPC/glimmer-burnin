// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// EVERY GPU, EACH WITH A NUMA-LOCAL NIC.
//
// The runner used to measure one GPU over one port. On a node with eight GPUs
// and eight NICs that certified one path in eight and said nothing about the
// other seven, which is exactly where a GPUDirect misconfiguration hides: one
// GPU behind a switch whose ACS setting forces peer traffic up to the root
// complex measures a fraction of the others, and a single-device test picks
// whichever enumerates first.
//
// So every measurable GPU is paired with an RDMA port and measured in turn. The
// port is chosen, in this order:
//
//  1. NUMA-local to the GPU (numa_node in sysfs). A GPU whose NUMA node is
//     unreported (-1, a single-node host), or that has no NUMA-local ACTIVE
//     port, may use any ACTIVE port, and the log says so.
//  2. Nearest in the PCI tree: the most /sys/devices path components shared
//     with the GPU, so a NIC behind the GPU's own PCIe switch wins over one
//     that is merely on the same socket.
//  3. Least used so far, so GPUs that tie on 1 and 2 spread across ports.
//  4. The port the route to the peer leaves by (rdma.go's selectPort), which
//     is the whole answer on a one-GPU node such as GB10: its two ConnectX
//     ports are cabled asymmetrically and only the route knows which is live.
//  5. sysfs order, so the choice is deterministic.
//
// Both ends pair independently and the server runs round r on its GPU
// r mod n(server) while the client runs its GPU r mod n(client), for
// max(n(server), n(client)) rounds, so every GPU on BOTH nodes is measured. Two
// identical nodes pair GPU i with GPU i, and the same rule on both picks the
// same rail.

// gpuPair is one measured combination: a GPU, its path and its port.
type gpuPair struct {
	GPU  gpuTarget
	Port rdmaPort
	// Why says how the port was chosen, for the log.
	Why string
}

func (p gpuPair) String() string {
	return fmt.Sprintf("GPU %s over %s via %s/%d", p.GPU.Dev.Bus, p.GPU.Path, p.Port.Device, p.Port.Port)
}

// nicCandidate is an ACTIVE port with what pairing needs to know about it.
type nicCandidate struct {
	Port    rdmaPort
	NUMA    int
	PCIPath []string
	Route   bool
}

// locality is what pairing needs to know about a GPU.
type locality struct {
	NUMA    int
	PCIPath []string
}

// pciDevicesDir is where a GPU's PCI function lives in sysfs, under the same
// root as the RDMA ports so one fixture tree stages both.
func pciDevicesDir() string { return filepath.Join(FabricSysfsRoot(), "bus", "pci", "devices") }

// gpuLocality reads a GPU's NUMA node and PCI path. An unreadable value is
// "unknown" (-1, nil), which pairing treats as matching anything.
func gpuLocality(bus string) locality {
	dir := filepath.Join(pciDevicesDir(), bus)
	return locality{NUMA: readNUMA(filepath.Join(dir, "numa_node")), PCIPath: pciPath(dir)}
}

// nicCandidates lists the ports a GPU may be paired with: every ACTIVE port
// that perftest can address (an InfiniBand port, or a RoCE port with a v2 IPv4
// GID). route is selectPort's choice; it keeps the GID the route chose.
func nicCandidates(ports []rdmaPort, route rdmaPort, routeChosen bool) []nicCandidate {
	var out []nicCandidate
	for _, p := range ports {
		if !p.active() {
			continue
		}
		isRoute := p.Device == route.Device && p.Port == route.Port
		if isRoute {
			p = route
		} else {
			resolveGID(&p, nil)
		}
		if p.LinkLayer == linkLayerEthernet && p.GIDIndex < 0 {
			continue
		}
		dev := filepath.Join(sysInfiniband, p.Device, "device")
		out = append(out, nicCandidate{
			Port:    p,
			NUMA:    readNUMA(filepath.Join(dev, "numa_node")),
			PCIPath: pciPath(dev),
			Route:   isRoute && routeChosen,
		})
	}
	return out
}

// pairGPUs gives every GPU a port. It returns nil only when there is no
// candidate at all, which the caller has already ruled out.
func pairGPUs(gpus []gpuTarget, loc map[string]locality, cands []nicCandidate) []gpuPair {
	if len(cands) == 0 {
		return nil
	}
	uses := make([]int, len(cands))
	pairs := make([]gpuPair, 0, len(gpus))
	for _, g := range gpus {
		l, ok := loc[g.Dev.Bus]
		if !ok {
			l = locality{NUMA: -1}
		}
		var local []int
		for i, c := range cands {
			if l.NUMA < 0 || c.NUMA < 0 || c.NUMA == l.NUMA {
				local = append(local, i)
			}
		}
		numaNote := fmt.Sprintf("NUMA-local (node %d)", l.NUMA)
		switch {
		case l.NUMA < 0:
			numaNote = "the GPU's NUMA node is unreported, so any ACTIVE port is local"
		case len(local) == 0:
			numaNote = fmt.Sprintf("NO ACTIVE port is on the GPU's NUMA node %d, so a remote one is used", l.NUMA)
			for i := range cands {
				local = append(local, i)
			}
		}
		best := local[0]
		bestShared := commonPrefix(l.PCIPath, cands[best].PCIPath)
		for _, i := range local[1:] {
			shared := commonPrefix(l.PCIPath, cands[i].PCIPath)
			if better(shared, uses[i], cands[i].Route, bestShared, uses[best], cands[best].Route) {
				best, bestShared = i, shared
			}
		}
		chosen := cands[best]
		uses[best]++
		why := numaNote
		if bestShared > 0 {
			why += fmt.Sprintf(", %d PCI path component(s) shared", bestShared)
		}
		if chosen.Route {
			why += ", the port the route to the peer uses"
		}
		pairs = append(pairs, gpuPair{GPU: g, Port: chosen.Port, Why: why})
	}
	return pairs
}

// better reports whether candidate a beats candidate b. Candidates are visited
// in sysfs order, so a tie keeps the earlier one.
func better(aShared, aUses int, aRoute bool, bShared, bUses int, bRoute bool) bool {
	if aShared != bShared {
		return aShared > bShared
	}
	if aUses != bUses {
		return aUses < bUses
	}
	return aRoute && !bRoute
}

func commonPrefix(a, b []string) int {
	n := 0
	for n < len(a) && n < len(b) && a[n] == b[n] {
		n++
	}
	return n
}

// readNUMA reads a sysfs numa_node; anything unreadable is -1.
func readNUMA(path string) int {
	b, err := os.ReadFile(path)
	if err != nil {
		return -1
	}
	n, err := strconv.Atoi(strings.TrimSpace(string(b)))
	if err != nil || n < 0 {
		return -1
	}
	return n
}

// pciPath is the resolved sysfs path of a PCI function split into components
// below "devices", e.g. [pci0000:00 0000:00:01.0 0000:01:00.0 ...]. A path
// that does not resolve is nil: no locality is known.
func pciPath(dir string) []string {
	r, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return nil
	}
	parts := strings.Split(filepath.ToSlash(r), "/")
	for i := len(parts) - 1; i >= 0; i-- {
		if parts[i] == "devices" {
			return parts[i+1:]
		}
	}
	return nil
}
