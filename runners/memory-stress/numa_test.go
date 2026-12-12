// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package main

import (
	"bytes"
	"errors"
	"reflect"
	"strings"
	"testing"
)

func twoNodeRoot(t *testing.T) string {
	t.Helper()
	return fakeRoot(t, map[string]string{
		"proc/meminfo":                          meminfo128G,
		"sys/devices/system/node/node0/meminfo": "Node 0 MemTotal: 67108864 kB\nNode 0 MemFree: 33554432 kB\n",
		"sys/devices/system/node/node0/cpulist": "0-7\n",
		"sys/devices/system/node/node1/meminfo": "Node 1 MemTotal: 67108864 kB\nNode 1 MemFree: 33554432 kB\n",
		"sys/devices/system/node/node1/cpulist": "8-15\n",
		// A memory-only node is a node: it holds memory to test.
		"sys/devices/system/node/node2/meminfo": "Node 2 MemTotal: 1048576 kB\nNode 2 MemFree: 1048576 kB\n",
		"sys/devices/system/node/node2/cpulist": "\n",
		// A node with no free memory cannot be tested and is not listed.
		"sys/devices/system/node/node3/meminfo": "Node 3 MemTotal: 1048576 kB\nNode 3 MemFree: 0 kB\n",
	})
}

func TestReadNumaNodes(t *testing.T) {
	nodes, present := readNumaNodes(twoNodeRoot(t))
	if !present || len(nodes) != 3 {
		t.Fatalf("present=%v nodes=%+v, want 3 nodes with memory", present, nodes)
	}
	if !reflect.DeepEqual(nodes[1].cpus, []int{8, 9, 10, 11, 12, 13, 14, 15}) || len(nodes[2].cpus) != 0 {
		t.Errorf("cpus wrong: %+v", nodes)
	}
	if _, present := readNumaNodes(t.TempDir()); present {
		t.Error("a tree with no node directory must report NUMA absent, not an empty node list")
	}
}

func TestParseCPUList(t *testing.T) {
	if got := parseCPUList("0-2,5,7-8\n"); !reflect.DeepEqual(got, []int{0, 1, 2, 5, 7, 8}) {
		t.Errorf("got %v", got)
	}
	for _, bad := range []string{"3-1", "a", "1-"} {
		if got := parseCPUList(bad); got != nil {
			t.Errorf("parseCPUList(%q) = %v, want nil", bad, got)
		}
	}
}

func TestSplitMBByNodeFollowsFreeMemory(t *testing.T) {
	nodes := []numaNode{{id: 0, freeBytes: 30 * 1024 * mib}, {id: 1, freeBytes: 10 * 1024 * mib}}
	got := splitMBByNode(4000, nodes)
	if got[0] != 3000 || got[1] != 1000 {
		t.Errorf("split = %v, want [3000 1000]", got)
	}
}

func noBind(numaNode) error { return nil }

func withBind(t *testing.T, f func(numaNode) error) {
	t.Helper()
	old := bindThreadToNode
	bindThreadToNode = f
	t.Cleanup(func() { bindThreadToNode = old })
}

func TestExecuteRunsOneBoundTestPerNodeAndReportsEveryNode(t *testing.T) {
	withBind(t, noBind)
	code, reason, stdout, stderr := runExecuteAt(t, twoNodeRoot(t), cleanRun, 0)
	if code != exitPass {
		t.Fatalf("exit = %d (%s)\n%s\n%s", code, reason, stdout, stderr)
	}
	m := metrics(t, stdout)
	if m["memory_numa_nodes"] != "3" || m["memory_nodes_covered"] != "3" {
		t.Errorf("nodes=%q covered=%q, want 3 and 3:\n%s", m["memory_numa_nodes"], m["memory_nodes_covered"], stdout)
	}
	if m["memory_node0_covered_pct"] == "" || m["memory_node2_covered_pct"] == "" {
		t.Errorf("per-node coverage missing:\n%s", stdout)
	}
	if got := strings.Count(stderr, "memory-stress: exec "); got != 3 {
		t.Errorf("%d stressapptest processes started, want one per node (3)", got)
	}
	// The fake tool reports 8737.85 MB/s per process; concurrent nodes add.
	if m["read_bandwidth_mbs"] != "26213.55" {
		t.Errorf("read_bandwidth_mbs = %q, want the three nodes summed", m["read_bandwidth_mbs"])
	}
}

// If the node cannot be bound the test still runs, once, but nothing is claimed
// about which node it landed on, so a gate on node coverage fails closed.
func TestExecuteWithoutBindingOmitsNodeCoverage(t *testing.T) {
	withBind(t, func(numaNode) error { return errors.New("operation not permitted") })
	code, reason, stdout, stderr := runExecuteAt(t, twoNodeRoot(t), cleanRun, 0)
	if code != exitPass {
		t.Fatalf("exit = %d (%s)", code, reason)
	}
	m := metrics(t, stdout)
	for _, k := range []string{"memory_nodes_covered", "memory_node_min_covered_pct"} {
		if _, ok := m[k]; ok {
			t.Errorf("%s was reported although binding failed:\n%s", k, stdout)
		}
	}
	if !strings.Contains(stderr, "cannot bind") {
		t.Errorf("the log does not say why:\n%s", stderr)
	}
}

func TestExecuteOnANonNumaKernelDeclaresNotApplicable(t *testing.T) {
	_, _, stdout, _ := runExecute(t, cleanRun, 0, nil)
	m := metrics(t, stdout)
	if m["memory_nodes_covered"] != "n/a" || m["memory_node_min_covered_pct"] != "n/a" {
		t.Errorf("a kernel with no NUMA topology is positively one node; got %q %q", m["memory_nodes_covered"], m["memory_node_min_covered_pct"])
	}
}

func TestMergeSatTakesTheWorstOutcome(t *testing.T) {
	merged := satResult{completed: true, status: statusPass}
	mergeSat(&merged, satResult{completed: true, status: statusPass, copyMBs: 100, miscompares: 0})
	mergeSat(&merged, satResult{completed: true, status: statusFailHardware, copyMBs: 50, miscompares: 3})
	if merged.status != statusFailHardware || merged.miscompares != 3 || merged.copyMBs != 150 || !merged.completed {
		t.Errorf("merged = %+v", merged)
	}
	mergeSat(&merged, satResult{})
	if merged.completed {
		t.Error("a node that never completed must make the whole run incomplete")
	}
}

func TestIncompleteNodeCountsAsZeroCoverage(t *testing.T) {
	sys := sysInfo{numaPresent: true, nodes: []numaNode{{id: 0, freeBytes: 1000 * mib}, {id: 1, freeBytes: 1000 * mib}}}
	var out bytes.Buffer
	emitNodeCoverage(&emitter{w: &out}, sys, nodeCoverage{known: true, perNode: []int64{700, 0}})
	m := metrics(t, out.String())
	if m["memory_nodes_covered"] != "1" || m["memory_node_min_covered_pct"] != "0.00" {
		t.Errorf("got covered=%q min=%q:\n%s", m["memory_nodes_covered"], m["memory_node_min_covered_pct"], out.String())
	}
}
