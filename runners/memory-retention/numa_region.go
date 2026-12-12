// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package main

import (
	"fmt"
	"syscall"
)

// mbind is a variable so a test can run the per-node path on a host that cannot
// bind.
var mbind = mbindOS

// allocRegion returns the region to test. With several NUMA nodes it is mapped
// directly and each node's share is bound to that node BEFORE any page is
// touched (the Go heap would not promise untouched pages), so the fill that
// follows faults every share onto its own node. bound reports whether that
// happened for every node; false means nothing may be claimed about where the
// pages are. release must be called when the test is over.
func allocRegion(p plan) (buf []byte, release func(), bound bool, err error) {
	size := int(p.regionMB * mib)
	if len(p.nodes) < 2 {
		return make([]byte, size), func() {}, false, nil
	}
	region, merr := syscall.Mmap(-1, 0, size, syscall.PROT_READ|syscall.PROT_WRITE, syscall.MAP_ANON|syscall.MAP_PRIVATE)
	if merr != nil {
		return make([]byte, size), func() {}, false,
			fmt.Errorf("could not map the region directly (%v); using the Go heap, per-node coverage is not reported", merr)
	}
	release = func() { _ = syscall.Munmap(region) }
	off := 0
	for i, n := range p.nodes {
		length := int(p.nodeMB[i] * mib)
		if length == 0 {
			continue
		}
		if berr := mbind(region, off, length, n.id); berr != nil {
			return region, release, false,
				fmt.Errorf("cannot bind %d MiB to NUMA node %d (%v); testing an unbound region, per-node coverage is not reported", p.nodeMB[i], n.id, berr)
		}
		off += length
	}
	return region, release, true, nil
}

// emitNodeCoverage reports how much of every NUMA node was verified. The
// minimum is over ALL nodes and a node counts as covered only once the whole
// plan completed, so an interrupted run reads 0 and a gate on it fails closed.
// With binding unavailable on a multi-node host nothing is emitted: "we could
// not look" is an omission, not a declaration.
func emitNodeCoverage(em *emitter, sys sysInfo, p plan, bound, completed bool) {
	if !sys.numaPresent && len(sys.nodes) == 0 {
		em.text("retention_nodes_covered", "n/a")
		em.text("retention_node_min_covered_pct", "n/a")
		return
	}
	multi := len(sys.nodes) >= 2
	if multi && !bound {
		return
	}
	covered := 0
	minPct := -1.0
	for i, n := range sys.nodes {
		tested := int64(0)
		if completed {
			tested = p.regionMB // a single node holds the whole region
			if multi {
				tested = p.nodeMB[i]
			}
		}
		pct := 100 * float64(tested) / (float64(n.freeBytes) / float64(mib))
		if tested > 0 {
			covered++
		}
		if minPct < 0 || pct < minPct {
			minPct = pct
		}
		em.float(fmt.Sprintf("retention_node%d_covered_pct", n.id), pct)
	}
	if minPct < 0 {
		return
	}
	em.int("retention_numa_nodes", int64(len(sys.nodes)))
	em.int("retention_nodes_covered", int64(covered))
	em.float("retention_node_min_covered_pct", minPct)
}
