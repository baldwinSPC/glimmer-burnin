// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package main

import (
	"context"
	"net"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// What PRRTE hands an ssh agent for a bash remote shell with a prefix set:
// the environment assignments joined with ';', the daemon by absolute path,
// then its arguments with MCA values wrapped in quotes (plm_ssh_module.c
// setup_launch and prte_plm_base_wrap_args at the PRRTE commit OpenMPI v5.0.7
// pins). The values are illustrative; the SHAPE is the source's.
var prtedLaunch = []string{
	"PRTE_PREFIX=/opt/ompi;export PRTE_PREFIX;LD_LIBRARY_PATH=/opt/ompi/lib:$LD_LIBRARY_PATH;export LD_LIBRARY_PATH;/opt/ompi/bin/prted",
	"--daemonize", "--prtemca", "ess", `"env"`, "--prtemca", "ess_base_nspace", `"prte-rank0-41@0"`,
	"--prtemca", "ess_base_vpid", "1", "--prtemca", "ess_base_num_procs", `"3"`,
	"--prtemca", "prte_hnp_uri", `"prte-rank0-41@0.0;tcp://10.0.0.5:39001:24"`,
	"--prtemca", "plm", "ssh",
}

func TestValidateLaunch(t *testing.T) {
	text, err := validateLaunch(prtedLaunch)
	if err != nil {
		t.Fatalf("a real prted launch was refused: %v", err)
	}
	if !strings.Contains(text, "/opt/ompi/bin/prted --daemonize") {
		t.Errorf("launch text = %q", text)
	}
	for name, argv := range map[string][]string{
		"empty":                nil,
		"not prted":            {"/bin/sh", "-c", "id"},
		"prted by bare name":   {"prted", "--daemonize"},
		"command substitution": append(append([]string{}, prtedLaunch...), "$(id)"),
		"backticks":            append(append([]string{}, prtedLaunch...), "`id`"),
		"embedded newline":     append(append([]string{}, prtedLaunch...), "x\nid"),
		"look-alike path":      {"/tmp/opt/ompi/bin/prted-evil", "x"},
		"oversized":            {"/opt/ompi/bin/prted " + strings.Repeat("a", maxLaunchBytes)},
	} {
		if _, err := validateLaunch(argv); err == nil {
			t.Errorf("%s: accepted %q", name, argv)
		}
	}
}

func TestHostLabelsRoundTrip(t *testing.T) {
	for rank := 1; rank < 40; rank++ {
		got, err := rankOfHost(hostOfRank(rank))
		if err != nil || got != rank {
			t.Fatalf("rank %d -> %q -> %d, %v", rank, hostOfRank(rank), got, err)
		}
	}
	for _, bad := range []string{"rank-1", "burnin-rank-0", "burnin-rank-x", "node-a"} {
		if _, err := rankOfHost(bad); err == nil {
			t.Errorf("rankOfHost(%q) accepted a host that is not a worker label", bad)
		}
	}
}

// The whole Group launch path in one process: a readiness probe that says
// nothing, two workers dialling in, mpirun's agent asking for a daemon on
// rank 2, the worker running it, and the end of the run reaching both.
func TestTheLaunchRelayEndToEnd(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := ln.Addr().(*net.TCPAddr).Port

	var mu sync.Mutex
	ran := map[string]int{}
	origLauncher, origSocket := launcher, agentSocket
	t.Cleanup(func() { launcher, agentSocket = origLauncher, origSocket })
	launcher = func(text string) int {
		mu.Lock()
		defer mu.Unlock()
		ran[text]++
		return 0
	}

	// A kubelet tcpSocket probe: connect, say nothing, leave.
	go func() {
		if c, err := net.Dial("tcp", ln.Addr().String()); err == nil {
			_ = c.Close()
		}
	}()

	outcomes := make(chan string, 2)
	for _, rank := range []int{1, 2} {
		go func(rank int) {
			ch, err := dialRoot("127.0.0.1", port, 10*time.Second)
			if err != nil {
				outcomes <- "dial: " + err.Error()
				return
			}
			if err := ch.send(message{Kind: kindHello, Rank: rank, Devices: 8, VRAMBytes: 64 << 30}); err != nil {
				outcomes <- "hello: " + err.Error()
				return
			}
			out, err := serveRoot(ch, 10*time.Second)
			if err != nil {
				out = "error: " + err.Error()
			}
			outcomes <- out
		}(rank)
	}

	r, err := gatherWorkers(ln, 3, 10*time.Second)
	if err != nil {
		t.Fatalf("gatherWorkers: %v", err)
	}
	if r.hellos[2].Devices != 8 || r.hellos[1].VRAMBytes != 64<<30 {
		t.Errorf("hellos = %+v", r.hellos)
	}

	agentSocket = filepath.Join(t.TempDir(), "agent.sock")
	aln, err := net.Listen("unix", agentSocket)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go serveAgents(ctx, aln, r)

	if code := runAgent(append([]string{hostOfRank(2)}, prtedLaunch...)); code != 0 {
		t.Fatalf("agent exit = %d, want 0", code)
	}
	if code := runAgent([]string{hostOfRank(1), "/bin/sh", "-c", "id"}); code == 0 {
		t.Error("the agent reported success for a launch the worker must refuse")
	}
	if code := runAgent(append([]string{"burnin-rank-9"}, prtedLaunch...)); code == 0 {
		t.Error("the agent reported success for a rank that never connected")
	}

	r.end("pass")
	for i := 0; i < 2; i++ {
		if got := <-outcomes; got != "pass" {
			t.Errorf("worker outcome = %q, want pass", got)
		}
	}
	mu.Lock()
	defer mu.Unlock()
	if len(ran) != 1 {
		t.Errorf("workers ran %d distinct commands, want exactly the one prted launch: %v", len(ran), ran)
	}
}

// A worker that never arrives is named, and the wait is bounded.
func TestGatherWorkersNamesTheMissingRank(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() {
		ch, err := dialRoot("127.0.0.1", ln.Addr().(*net.TCPAddr).Port, 5*time.Second)
		if err == nil {
			_ = ch.send(message{Kind: kindHello, Rank: 1, Devices: 8})
		}
	}()
	_, err = gatherWorkers(ln, 3, 2*time.Second)
	if err == nil || !strings.Contains(err.Error(), "[2]") {
		t.Fatalf("err = %v, want one naming missing rank 2", err)
	}
}

// Rank 0 lost mid-run is the worker's Error, never a quiet pass.
func TestAWorkerThatLosesRankZeroErrors(t *testing.T) {
	a, b := net.Pipe()
	go func() { _ = a.Close() }()
	if _, err := serveRoot(newChannel(b), time.Second); err == nil {
		t.Fatal("serveRoot returned no error after rank 0 vanished")
	}
}
