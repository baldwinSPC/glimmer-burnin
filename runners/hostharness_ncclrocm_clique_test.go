// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package runners

import (
	"bytes"
	"context"
	"fmt"
	"os/exec"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// rccl_pair.cc's clique ON THE HOST (#677): the AMD half of
// hostharness_ncclpair_test.go. The conformance cases in
// hostharness_ncclrocm_test.go judge the verdict each failure mode gets; these
// drive the collective engine itself — every collective at Node scope, two
// and three processes over loopback at Pair and Group scope with several
// devices each, the ragged-clique refusal and the soak's snapshots — against
// the same HIP and RCCL stand-ins.
//
// The RCCL stand-in MOVES NO DATA, and every pattern value in
// runners/common/collective/collective.h is at least 1, so every element read
// back is a miscompare: the run Fails (exit 1), and the tests assert the EXACT
// wrong_count. That proves every element of every device's receive buffer is
// read back, for every collective and size, and that a collective that did
// nothing cannot pass.

var (
	rcclPairOnce sync.Once
	rcclPairBin  string
	rcclPairErr  error
	rcclPairOut  []byte
)

func buildRcclPair(t *testing.T) string {
	t.Helper()
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		t.Skipf("the host harness builds for linux and darwin; not %s", runtime.GOOS)
	}
	if testing.Short() {
		t.Skip("builds rccl_pair.cc for the host; not under -short")
	}
	cxx := compiler(t)
	rcclPairOnce.Do(func() {
		r := hostRunner{dir: "nccl-rocm", kind: "nccl", hip: true, sources: []string{"rccl_pair.cc"},
			defines: amdBuiltTargets, extraFiles: map[string]string{"rccl/rccl.h": rcclStandIn}}
		rcclPairBin, rcclPairOut, rcclPairErr = compileHostRunner(cxx, r, runnerSourceFiles(t, "nccl-rocm"))
	})
	if rcclPairErr != nil {
		t.Fatalf("building runners/nccl-rocm/rccl_pair.cc for the host: %v\n%s", rcclPairErr, rcclPairOut)
	}
	return rcclPairBin
}

// startRccl runs rccl_pair with devices stand-in GPUs, all of them allocated,
// over a stand-in amdgpu sysfs tree of its own.
func startRccl(t *testing.T, bin string, devices int, env ...string) <-chan pairRun {
	t.Helper()
	buses := make([]string, devices)
	for i := range buses {
		buses[i] = fmt.Sprintf("0000:%02x:00.0", 0x18+i*0x10)
	}
	dirs := &caseDirs{dir: t.TempDir()}
	amdSysfsTree(buses...)(t, dirs)
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	cmd := exec.CommandContext(ctx, bin)
	cmd.Env = append([]string{
		"PATH=/usr/bin:/bin",
		"FAKE_NVML_BUSES=" + strings.Join(buses, ","),
		"BURNIN_SYSFS_ROOT=" + dirs.dir + "/sys",
		"BURNIN_RESOURCE_LIMITS=amd.com/gpu=" + strconv.Itoa(devices),
		"BURNIN_VARIANT_MESSAGEBYTES=" + hostSizes,
		"NCCL_DEBUG=WARN", // no INFO-log capture file: the stand-in writes none
	}, env...)
	var so, se bytes.Buffer
	cmd.Stdout, cmd.Stderr = &so, &se
	if err := cmd.Start(); err != nil {
		cancel()
		t.Fatal(err)
	}
	ch := make(chan pairRun, 1)
	go func() {
		_ = cmd.Wait()
		cancel()
		ch <- pairRun{so.String(), se.String(), cmd.ProcessState.ExitCode()}
	}()
	return ch
}

// lastKey is the LAST value printed for key — pkg/runner is
// last-occurrence-wins, and a soak prints wrong_count in every snapshot.
func lastKey(t *testing.T, r pairRun, key string) int {
	t.Helper()
	m := regexp.MustCompile(`(?m)^`+key+`=(\d+)$`).FindAllStringSubmatch(r.stdout, -1)
	if m == nil {
		t.Fatalf("no %s= line (exit %d)\nstdout:\n%s\nstderr:\n%s", key, r.code, r.stdout, r.stderr)
	}
	n, _ := strconv.Atoi(m[len(m)-1][1])
	return n
}

// moved-nothing runs Fail on the data and nothing else.
func wantMiscompareFail(t *testing.T, who string, r pairRun) {
	t.Helper()
	if r.code != 1 || !strings.Contains(r.stdout, "NCCL_PAIR_FAIL: ") || !strings.Contains(r.stdout, "incorrect data") {
		t.Fatalf("%s: exit %d, want the miscompare Fail\nstdout:\n%s\nstderr:\n%s", who, r.code, r.stdout, r.stderr)
	}
	if !strings.Contains(r.stdout, "\nbusbw=") {
		t.Errorf("%s: no busbw beside the Fail; the figures arrive with the verdict:\n%s", who, r.stdout)
	}
}

// Node scope: every collective, sendrecv included, over two stand-in devices.
func TestRcclPairNodeScopeEveryCollective(t *testing.T) {
	bin := buildRcclPair(t)
	for _, c := range []string{"allreduce", "allgather", "reducescatter", "alltoall", "sendrecv"} {
		t.Run(c, func(t *testing.T) {
			t.Parallel()
			r := <-startRccl(t, bin, 2, "BURNIN_VARIANT_COLLECTIVE="+c)
			wantMiscompareFail(t, c, r)
			if !strings.Contains(r.stdout, "ranks=2\n") {
				t.Errorf("no ranks=2:\n%s", r.stdout)
			}
			if got, want := lastKey(t, r, "wrong_count"), expectWrong(c, 2, 2); got != want {
				t.Errorf("wrong_count %d, want %d: every element of every device's receive buffer is read "+
					"back, and a collective that moved nothing is wrong in each", got, want)
			}
		})
	}
}

// startRcclClique starts nranks processes over loopback, each driving local
// devices, at Group scope (BURNIN_RANK/BURNIN_NRANKS), or at Pair scope
// (BURNIN_ROLE) when pair is true.
func startRcclClique(t *testing.T, bin string, nranks int, local []int, pair bool, env ...string) []<-chan pairRun {
	t.Helper()
	port := freePort(t)
	var runs []<-chan pairRun
	for r := 0; r < nranks; r++ {
		e := append([]string{"NCCL_PAIR_PORT=" + port, "NCCL_PAIR_READY_PORT=" + freePort(t),
			"NCCL_PAIR_BOOTSTRAP_TIMEOUT_S=30"}, env...)
		switch {
		case pair && r == 0:
			e = append(e, "BURNIN_ROLE=server")
		case pair:
			e = append(e, "BURNIN_ROLE=client", "BURNIN_PEER_HOST=127.0.0.1")
		default:
			e = append(e, "BURNIN_RANK="+strconv.Itoa(r), "BURNIN_NRANKS="+strconv.Itoa(nranks),
				"BURNIN_ROOT_HOST=127.0.0.1")
		}
		runs = append(runs, startRccl(t, bin, local[r], e...))
	}
	return runs
}

// Pair and Group scope: every local device a global rank, the collective the
// variant names, and every rank checking its own devices.
func TestRcclPairCliqueAcrossProcesses(t *testing.T) {
	bin := buildRcclPair(t)
	for _, tc := range []struct {
		name       string
		nranks     int
		local      int
		pair       bool
		collective string
	}{
		{"pair of two-GPU nodes, all-reduce", 2, 2, true, "allreduce"},
		{"group of three four-GPU nodes, all-to-all", 3, 4, false, "alltoall"},
		{"group of three two-GPU nodes, send/recv ring", 3, 2, false, "sendrecv"},
		{"group of three two-GPU nodes, all-gather", 3, 2, false, "allgather"},
		{"pair of two-GPU nodes, reduce-scatter", 2, 2, true, "reducescatter"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			local := make([]int, tc.nranks)
			for i := range local {
				local[i] = tc.local
			}
			runs := startRcclClique(t, bin, tc.nranks, local, tc.pair, "BURNIN_VARIANT_COLLECTIVE="+tc.collective)
			total := tc.nranks * tc.local
			for i, ch := range runs {
				r := <-ch
				who := fmt.Sprintf("rank %d", i)
				wantMiscompareFail(t, who, r)
				if !strings.Contains(r.stdout, fmt.Sprintf("ranks=%d\n", total)) {
					t.Errorf("%s: no ranks=%d — the clique is every device of every node:\n%s", who, total, r.stdout)
				}
				if !strings.Contains(r.stdout, fmt.Sprintf("device_count=%d\n", tc.local)) {
					t.Errorf("%s: no device_count=%d:\n%s", who, tc.local, r.stdout)
				}
				if got, want := lastKey(t, r, "wrong_count"), expectWrong(tc.collective, total, tc.local); got != want {
					t.Errorf("%s: wrong_count %d, want %d", who, got, want)
				}
			}
		})
	}
}

// A ragged clique — nodes allocated different device counts — is refused by
// rank 0, and every rank exits 3 with the reason instead of hanging.
func TestRcclPairRaggedCliqueIsRefusedEverywhere(t *testing.T) {
	bin := buildRcclPair(t)
	runs := startRcclClique(t, bin, 2, []int{2, 1}, false)
	for i, ch := range runs {
		r := <-ch
		if r.code != 3 || !strings.Contains(r.stdout, "NCCL_PAIR_ERROR: ") {
			t.Errorf("rank %d: exit %d, want 3\n%s\n%s", i, r.code, r.stdout, r.stderr)
		}
		if !strings.Contains(r.stdout, "device counts") {
			t.Errorf("rank %d: the refusal does not name the device counts:\n%s", i, r.stdout)
		}
		if strings.Contains(r.stdout, "busbw=") || strings.Contains(r.stdout, "wrong_count=") {
			t.Errorf("rank %d: printed results for a clique that was never formed:\n%s", i, r.stdout)
		}
	}
}

// The soak across processes: the sweep, then batches until the duration, a
// snapshot every interval, every batch read back, and the soak's figures.
func TestRcclPairSoakSnapshotsAndStops(t *testing.T) {
	bin := buildRcclPair(t)
	runs := startRcclClique(t, bin, 2, []int{2, 2}, false, "BURNIN_VARIANT_COLLECTIVE=sendrecv",
		"BURNIN_VARIANT_MESSAGEBYTES=4096", "BURNIN_NCCL_MODE=soak", "BURNIN_DURATION_SECONDS=3",
		"BURNIN_NCCL_SNAPSHOT_SECONDS=1")
	for i, ch := range runs {
		r := <-ch
		who := fmt.Sprintf("rank %d", i)
		wantMiscompareFail(t, who, r)
		if n := len(regexp.MustCompile(`(?m)^heartbeatSeq=\d+$`).FindAllString(r.stdout, -1)); n < 2 {
			t.Errorf("%s: %d snapshot(s) in a 3 s soak at 1 s intervals:\n%s", who, n, r.stdout)
		}
		batches := lastKey(t, r, "iterations_completed")
		if batches < 1 {
			t.Fatalf("%s: iterations_completed=%d", who, batches)
		}
		if !strings.Contains(r.stdout, "minBusBandwidthGBs=") {
			t.Errorf("%s: no minBusBandwidthGBs from a soak:\n%s", who, r.stdout)
		}
		// Every element of every batch is read back: the sweep's one size plus
		// every soak batch, on both devices.
		if got, want := lastKey(t, r, "wrong_count"), 1024*2*(1+batches); got != want {
			t.Errorf("%s: wrong_count %d, want %d (%d batches)", who, got, want, batches)
		}
	}
}

// Refusals before any collective, at every scope: an unknown collective is
// exit 3 on every rank before a rendezvous can hold a peer.
func TestRcclPairRefusesAnUnknownCollectiveAtEveryScope(t *testing.T) {
	bin := buildRcclPair(t)
	for name, env := range map[string][]string{
		"node":  nil,
		"pair":  {"BURNIN_ROLE=server", "NCCL_PAIR_PORT=0", "NCCL_PAIR_READY_PORT=0"},
		"group": {"BURNIN_RANK=1", "BURNIN_NRANKS=3", "BURNIN_ROOT_HOST=127.0.0.1"},
	} {
		t.Run(name, func(t *testing.T) {
			r := <-startRccl(t, bin, 2, append([]string{"BURNIN_VARIANT_COLLECTIVE=broadcast"}, env...)...)
			if r.code != 3 || !strings.Contains(r.stdout, "is not one of allreduce, allgather, reducescatter, alltoall, sendrecv") {
				t.Errorf("exit %d\n%s\n%s", r.code, r.stdout, r.stderr)
			}
		})
	}
}
