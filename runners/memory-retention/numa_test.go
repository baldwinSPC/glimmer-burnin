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
		"sys/devices/system/node/node0/meminfo": "Node 0 MemTotal: 67108864 kB\nNode 0 MemFree: 49152 kB\n",
		"sys/devices/system/node/node0/cpulist": "0-7\n",
		"sys/devices/system/node/node1/meminfo": "Node 1 MemTotal: 67108864 kB\nNode 1 MemFree: 16384 kB\n",
		"sys/devices/system/node/node1/cpulist": "8-15\n",
	})
}

func withMbind(t *testing.T, f func([]byte, int, int, int) error) {
	t.Helper()
	old := mbind
	mbind = f
	t.Cleanup(func() { mbind = old })
}

func TestParseCPUListAndSplit(t *testing.T) {
	if got := parseCPUList("0-2,5"); !reflect.DeepEqual(got, []int{0, 1, 2, 5}) {
		t.Errorf("got %v", got)
	}
	nodes := []numaNode{{id: 0, freeBytes: 30 * mib}, {id: 1, freeBytes: 10 * mib}}
	if got := splitMBByNode(40, nodes); got[0] != 30 || got[1] != 10 {
		t.Errorf("split = %v", got)
	}
}

func TestPlanSplitsTheRegionAcrossNodesExactly(t *testing.T) {
	cfg, _ := loadConfig(env(map[string]string{"BURNIN_RETENTION_MB": "1001"}))
	nodes := []numaNode{{id: 0, freeBytes: 3000 * mib}, {id: 1, freeBytes: 1000 * mib}}
	p, err := planRun(cfg, sysInfo{memTotalBytes: 8192 * mib, memAvailableBytes: 4000 * mib, cpus: 4, nodes: nodes, numaPresent: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(p.nodeMB) != 2 || p.nodeMB[0]+p.nodeMB[1] != 1001 || p.nodeMB[0] < 3*p.nodeMB[1]-3 {
		t.Errorf("nodeMB = %v, want 1001 MiB split 3:1", p.nodeMB)
	}
}

func TestExecuteBindsEachNodesShareAndReportsCoverage(t *testing.T) {
	old := minHoldSeconds
	minHoldSeconds = 1
	defer func() { minHoldSeconds = old }()
	type call struct{ off, length, node int }
	var calls []call
	withMbind(t, func(_ []byte, off, length, node int) error {
		calls = append(calls, call{off, length, node})
		return nil
	})
	vars := map[string]string{"BURNIN_DURATION_SECONDS": "60", "BURNIN_RETENTION_MB": "4", "BURNIN_RETENTION_HOLD_SECONDS": "1"}
	var out, errOut bytes.Buffer
	code, reason := execute(&out, &errOut, env(vars), twoNodeRoot(t))
	if code != exitPass {
		t.Fatalf("exit = %d (%s)\n%s", code, reason, errOut.String())
	}
	if len(calls) != 2 || calls[0].node != 0 || calls[1].node != 1 || calls[1].off != calls[0].length {
		t.Fatalf("mbind calls = %+v, want node 0 then node 1 over adjacent ranges", calls)
	}
	if calls[0].length+calls[1].length != 4*int(mib) || calls[0].length != 3*int(mib) {
		t.Errorf("shares = %d + %d bytes, want 3 MiB + 1 MiB", calls[0].length, calls[1].length)
	}
	m := metricsOf(out.String())
	if m["retention_nodes_covered"] != "2" || m["retention_numa_nodes"] != "2" {
		t.Errorf("coverage metrics wrong:\n%s", out.String())
	}
	if m["retention_node0_covered_pct"] == "" || m["retention_node1_covered_pct"] == "" {
		t.Errorf("per-node coverage missing:\n%s", out.String())
	}
}

func TestExecuteWithoutBindingTestsTheRegionButClaimsNoNodeCoverage(t *testing.T) {
	old := minHoldSeconds
	minHoldSeconds = 1
	defer func() { minHoldSeconds = old }()
	withMbind(t, func([]byte, int, int, int) error { return errors.New("operation not permitted") })
	vars := map[string]string{"BURNIN_DURATION_SECONDS": "60", "BURNIN_RETENTION_MB": "4", "BURNIN_RETENTION_HOLD_SECONDS": "1"}
	var out, errOut bytes.Buffer
	code, reason := execute(&out, &errOut, env(vars), twoNodeRoot(t))
	if code != exitPass {
		t.Fatalf("exit = %d (%s)", code, reason)
	}
	m := metricsOf(out.String())
	if _, ok := m["retention_nodes_covered"]; ok {
		t.Errorf("node coverage claimed although binding failed:\n%s", out.String())
	}
	if !strings.Contains(errOut.String(), "cannot bind") {
		t.Errorf("log does not say why:\n%s", errOut.String())
	}
}

func TestNonNumaKernelDeclaresNodeCoverageNotApplicable(t *testing.T) {
	var out bytes.Buffer
	emitNodeCoverage(&emitter{w: &out}, sysInfo{}, plan{}, false, true)
	m := metricsOf(out.String())
	if m["retention_nodes_covered"] != "n/a" || m["retention_node_min_covered_pct"] != "n/a" {
		t.Errorf("got %v", m)
	}
}

func TestInterruptedRunCoversNoNode(t *testing.T) {
	sys := sysInfo{numaPresent: true, nodes: []numaNode{{id: 0, freeBytes: 100 * mib}, {id: 1, freeBytes: 100 * mib}}}
	var out bytes.Buffer
	emitNodeCoverage(&emitter{w: &out}, sys, plan{regionMB: 100, nodeMB: []int64{50, 50}}, true, false)
	m := metricsOf(out.String())
	if m["retention_nodes_covered"] != "0" || m["retention_node_min_covered_pct"] != "0.00" {
		t.Errorf("got %v", m)
	}
}
