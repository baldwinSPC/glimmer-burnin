// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package main

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// numaNode is one NUMA node that has memory.
type numaNode struct {
	id        int
	cpus      []int // empty for a memory-only node
	freeBytes int64 // MemFree of this node when the run was sized
}

// readNumaNodes lists the nodes under root/sys/devices/system/node that hold
// memory. present is false when the directory does not exist at all, which is a
// kernel built without NUMA: positively one node, as opposed to a layout this
// could not read, which the caller must not mistake for it.
func readNumaNodes(root string) (nodes []numaNode, present bool) {
	base := filepath.Join(root, "sys", "devices", "system", "node")
	entries, err := os.ReadDir(base)
	if err != nil {
		return nil, false
	}
	for _, e := range entries {
		id, ok := strings.CutPrefix(e.Name(), "node")
		if !ok {
			continue
		}
		n, err := strconv.Atoi(id)
		if err != nil {
			continue
		}
		free := readNodeMemFree(filepath.Join(base, e.Name(), "meminfo"))
		if free <= 0 {
			continue
		}
		raw, _ := os.ReadFile(filepath.Join(base, e.Name(), "cpulist"))
		nodes = append(nodes, numaNode{id: n, cpus: parseCPUList(string(raw)), freeBytes: free})
	}
	return nodes, true
}

// readNodeMemFree reads "Node N MemFree: X kB" and returns bytes, or 0.
func readNodeMemFree(path string) int64 {
	b, err := os.ReadFile(path)
	if err != nil {
		return 0
	}
	for _, line := range strings.Split(string(b), "\n") {
		f := strings.Fields(line)
		// Node 0 MemFree: 123456 kB
		if len(f) >= 4 && f[2] == "MemFree:" {
			kb, err := strconv.ParseInt(f[3], 10, 64)
			if err == nil && kb > 0 {
				return kb * 1024
			}
		}
	}
	return 0
}

// parseCPUList parses the kernel's "0-3,8,10-11" list; malformed input is empty.
func parseCPUList(s string) []int {
	var out []int
	for _, part := range strings.Split(strings.TrimSpace(s), ",") {
		if part == "" {
			continue
		}
		lo, hi, isRange := strings.Cut(part, "-")
		a, err := strconv.Atoi(lo)
		if err != nil || a < 0 {
			return nil
		}
		b := a
		if isRange {
			if b, err = strconv.Atoi(hi); err != nil || b < a || b > 1<<20 {
				return nil
			}
		}
		for c := a; c <= b; c++ {
			out = append(out, c)
		}
	}
	return out
}

// splitMBByNode divides totalMB across nodes in proportion to each node's free
// memory, so every node is tested at the same fraction of what it has rather
// than a small node being overcommitted while a large one is barely touched.
func splitMBByNode(totalMB int64, nodes []numaNode) []int64 {
	var sum int64
	for _, n := range nodes {
		sum += n.freeBytes
	}
	out := make([]int64, len(nodes))
	if sum <= 0 {
		return out
	}
	for i, n := range nodes {
		out[i] = int64(float64(totalMB) * float64(n.freeBytes) / float64(sum))
	}
	return out
}
