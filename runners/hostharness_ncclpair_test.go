// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package runners

import (
	"bytes"
	"context"
	"fmt"
	"net"
	"os/exec"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// nccl_pair.cu ON THE HOST (#677).
//
// runners/nccl's image entrypoint is a Go wrapper (main.go), so its C++ harness
// is not a hostRunner of the "nccl" kind: the wrapper's contract is covered by
// runners/nccl's own tests and conformance_devicesim_test.go. What nothing
// else can exercise without a GPU is nccl_pair.cu itself — the multi-device
// clique, the bootstrap handshake that now carries every rank's device count,
// the five collectives' launch and readback, and the soak's agreed stop and
// periodic snapshots. So this builds the REAL nccl_pair.cu, through the same
// compileHostRunner the host harness uses, against the CUDA stand-in
// (hostshim_test.go) and the NCCL stand-in below, and runs it directly: one
// process at Node scope, and two or three processes over loopback at Pair and
// Group scope.
//
// The NCCL stand-in MOVES NO DATA: every collective returns success and leaves
// the receive buffers as the harness zeroed them. Every pattern value is at
// least 1 (collective.h), so every element read back is a miscompare, and the
// tests assert the EXACT count — which proves the harness reads back every
// element of every device's receive buffer, for every collective and size, and
// that nothing can pass on a collective that did nothing.
const ncclStandIn = `// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.
// A host stand-in for nccl.h (runners/hostharness_ncclpair_test.go).
#pragma once
#include <cstdlib>
#include <cstring>
#include "cuda_runtime.h"

typedef enum { ncclSuccess = 0, ncclUnhandledCudaError = 1, ncclSystemError = 2, ncclInternalError = 3,
               ncclInvalidArgument = 4, ncclInvalidUsage = 5, ncclRemoteError = 6 } ncclResult_t;
typedef enum { ncclInt32 = 2, ncclFloat = 7 } ncclDataType_t;
typedef enum { ncclSum = 0, ncclMax = 2 } ncclRedOp_t;
struct ncclComm { int rank; int nranks; };
typedef ncclComm *ncclComm_t;
typedef struct { char internal[128]; } ncclUniqueId;

namespace ncclshim {
inline bool initFails() {
  const char *v = std::getenv("FAKE_NCCL_INIT");
  return v != nullptr && std::strcmp(v, "system-error") == 0;
}
inline ncclResult_t op(ncclComm_t c, int peer) {
  if (cudashim::driverMissing()) return ncclUnhandledCudaError;
  if (c == nullptr || peer < -1 || peer >= c->nranks) return ncclInvalidArgument;
  return ncclSuccess;
}
}  // namespace ncclshim

inline const char *ncclGetErrorString(ncclResult_t r) {
  switch (r) {
    case ncclSuccess: return "no error";
    case ncclSystemError: return "unhandled system error";
    case ncclInvalidArgument: return "invalid argument";
    default: return "harness stand-in NCCL error";
  }
}
inline ncclResult_t ncclGetVersion(int *v) { *v = 22707; return ncclSuccess; }
inline ncclResult_t ncclGetUniqueId(ncclUniqueId *id) {
  std::memset(id, 7, sizeof(*id));
  return ncclshim::initFails() ? ncclSystemError : ncclSuccess;
}
inline ncclResult_t ncclCommInitAll(ncclComm_t *comms, int n, const int *) {
  if (ncclshim::initFails()) return ncclSystemError;
  for (int i = 0; i < n; i++) comms[i] = new ncclComm{i, n};
  return ncclSuccess;
}
inline ncclResult_t ncclCommInitRank(ncclComm_t *c, int n, ncclUniqueId, int rank) {
  if (ncclshim::initFails()) return ncclSystemError;
  if (rank < 0 || rank >= n) return ncclInvalidArgument;
  *c = new ncclComm{rank, n};
  return ncclSuccess;
}
inline ncclResult_t ncclCommDestroy(ncclComm_t c) { delete c; return ncclSuccess; }
inline ncclResult_t ncclGroupStart() { return ncclSuccess; }
inline ncclResult_t ncclGroupEnd() { return ncclSuccess; }
inline ncclResult_t ncclAllReduce(const void *, void *, size_t, ncclDataType_t, ncclRedOp_t, ncclComm_t c,
                                  cudaStream_t) { return ncclshim::op(c, -1); }
inline ncclResult_t ncclAllGather(const void *, void *, size_t, ncclDataType_t, ncclComm_t c, cudaStream_t) {
  return ncclshim::op(c, -1);
}
inline ncclResult_t ncclReduceScatter(const void *, void *, size_t, ncclDataType_t, ncclRedOp_t, ncclComm_t c,
                                      cudaStream_t) { return ncclshim::op(c, -1); }
inline ncclResult_t ncclSend(const void *, size_t, ncclDataType_t, int peer, ncclComm_t c, cudaStream_t) {
  return ncclshim::op(c, peer);
}
inline ncclResult_t ncclRecv(void *, size_t, ncclDataType_t, int peer, ncclComm_t c, cudaStream_t) {
  return ncclshim::op(c, peer);
}
`

var (
	ncclPairOnce sync.Once
	ncclPairBin  string
	ncclPairErr  error
	ncclPairOut  []byte
)

func buildNcclPair(t *testing.T) string {
	t.Helper()
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		t.Skipf("the host harness builds for linux and darwin; not %s", runtime.GOOS)
	}
	if testing.Short() {
		t.Skip("builds nccl_pair.cu for the host; not under -short")
	}
	cxx := compiler(t)
	ncclPairOnce.Do(func() {
		r := hostRunner{dir: "nccl", kind: "nccl", sources: []string{"nccl_pair.cu"},
			extraFiles: map[string]string{"nccl.h": ncclStandIn}}
		ncclPairBin, ncclPairOut, ncclPairErr = compileHostRunner(cxx, r, runnerSourceFiles(t, "nccl"))
	})
	if ncclPairErr != nil {
		t.Fatalf("building runners/nccl/nccl_pair.cu for the host: %v\n%s", ncclPairErr, ncclPairOut)
	}
	return ncclPairBin
}

type pairRun struct {
	stdout, stderr string
	code           int
}

// startPair runs nccl_pair with devices stand-in GPUs and returns a channel
// that yields its outcome.
func startPair(t *testing.T, bin string, devices int, env []string, args ...string) <-chan pairRun {
	t.Helper()
	buses := make([]string, devices)
	for i := range buses {
		buses[i] = fmt.Sprintf("0000:%02x:00.0", 0x18+i*0x10)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	cmd := exec.CommandContext(ctx, bin, args...)
	cmd.Env = append([]string{"FAKE_NVML_BUSES=" + strings.Join(buses, ","), "PATH=/usr/bin:/bin"}, env...)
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

func freePort(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ln.Close() }()
	return strconv.Itoa(ln.Addr().(*net.TCPAddr).Port)
}

// recvElements is plan.RecvCount (collective.h, PlanBuffers) for one size.
func recvElements(collective string, count, ranks int) int {
	per := count / ranks
	if per == 0 {
		per = 1
	}
	switch collective {
	case "allgather", "alltoall":
		return per * ranks
	case "reducescatter":
		return per
	default:
		return count
	}
}

var resultWrongRe = regexp.MustCompile(`(?m)^RESULT_WRONG (\d+)$`)

func wrongOf(t *testing.T, r pairRun) int {
	t.Helper()
	m := resultWrongRe.FindStringSubmatch(r.stdout)
	if m == nil {
		t.Fatalf("no RESULT_WRONG line (exit %d)\nstdout:\n%s\nstderr:\n%s", r.code, r.stdout, r.stderr)
	}
	n, _ := strconv.Atoi(m[1])
	return n
}

const hostSizes = "4096,65536" // 1 Ki and 16 Ki float32 elements

func expectWrong(collective string, ranks, local int) int {
	n := 0
	for _, b := range []int{4096, 65536} {
		n += recvElements(collective, b/4, ranks) * local
	}
	return n
}

// Node scope: every collective over two stand-in devices. The harness reads
// every element back, and a collective that moved nothing fails every one.
func TestNcclPairNodeScopeEveryCollective(t *testing.T) {
	bin := buildNcclPair(t)
	for _, c := range []string{"allreduce", "allgather", "reducescatter", "alltoall", "sendrecv"} {
		t.Run(c, func(t *testing.T) {
			t.Parallel()
			r := <-startPair(t, bin, 2, nil, "--local-multi-gpu", "--collective", c, "--warmup", "1", "--iters", "2",
				"--sizes", hostSizes, "--local-devices", "2")
			if r.code != 0 {
				t.Fatalf("exit %d\n%s\n%s", r.code, r.stdout, r.stderr)
			}
			if !strings.Contains(r.stdout, "RESULT_CLIQUE ranks=2 local=2 collective="+c+" mode=sweep") {
				t.Errorf("no clique line:\n%s", r.stdout)
			}
			if n := strings.Count(r.stdout, "RESULT size_bytes="); n != 2 {
				t.Errorf("%d RESULT lines, want one per size:\n%s", n, r.stdout)
			}
			if got, want := wrongOf(t, r), expectWrong(c, 2, 2); got != want {
				t.Errorf("RESULT_WRONG %d, want %d: every element of every device's receive buffer is read "+
					"back, and a collective that moved nothing is wrong in each", got, want)
			}
		})
	}
}

// Pair and Group scope: two and three processes over loopback, each driving
// several devices, each device a global rank.
func TestNcclPairCliqueAcrossProcesses(t *testing.T) {
	bin := buildNcclPair(t)
	for _, tc := range []struct {
		name       string
		nranks     int
		local      int
		collective string
	}{
		{"pair of two-GPU nodes, all-reduce", 2, 2, "allreduce"},
		{"group of three four-GPU nodes, all-to-all", 3, 4, "alltoall"},
		{"group of three two-GPU nodes, send/recv ring", 3, 2, "sendrecv"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			port := freePort(t)
			common := []string{"--nranks", strconv.Itoa(tc.nranks), "--port", port, "--collective", tc.collective,
				"--warmup", "1", "--iters", "1", "--sizes", hostSizes}
			var runs []<-chan pairRun
			runs = append(runs, startPair(t, bin, tc.local, nil, append([]string{"--rank", "0"}, common...)...))
			for r := 1; r < tc.nranks; r++ {
				runs = append(runs, startPair(t, bin, tc.local, nil,
					append([]string{"--rank", strconv.Itoa(r), "--peer", "127.0.0.1"}, common...)...))
			}
			total := tc.nranks * tc.local
			for i, ch := range runs {
				r := <-ch
				if r.code != 0 {
					t.Fatalf("rank %d exit %d\n%s\n%s", i, r.code, r.stdout, r.stderr)
				}
				want := fmt.Sprintf("RESULT_CLIQUE ranks=%d local=%d collective=%s", total, tc.local, tc.collective)
				if !strings.Contains(r.stdout, want) {
					t.Errorf("rank %d: no %q:\n%s", i, want, r.stdout)
				}
				if got, want := wrongOf(t, r), expectWrong(tc.collective, total, tc.local); got != want {
					t.Errorf("rank %d: RESULT_WRONG %d, want %d", i, got, want)
				}
			}
		})
	}
}

// A ragged clique — nodes allocated different device counts — is refused by
// rank 0, and every rank exits 3 with the reason instead of hanging.
func TestNcclPairRaggedCliqueIsRefusedEverywhere(t *testing.T) {
	bin := buildNcclPair(t)
	port := freePort(t)
	common := []string{"--nranks", "2", "--port", port, "--sizes", "4096"}
	root := startPair(t, bin, 2, nil, append([]string{"--rank", "0"}, common...)...)
	worker := startPair(t, bin, 1, nil, append([]string{"--rank", "1", "--peer", "127.0.0.1"}, common...)...)
	for name, ch := range map[string]<-chan pairRun{"rank 0": root, "rank 1": worker} {
		r := <-ch
		if r.code != 3 {
			t.Errorf("%s: exit %d, want 3\n%s", name, r.code, r.stderr)
		}
		if !strings.Contains(r.stderr, "local device counts") {
			t.Errorf("%s: the refusal does not name the device counts:\n%s", name, r.stderr)
		}
		if strings.Contains(r.stdout, "RESULT") {
			t.Errorf("%s: printed results for a clique that was never formed:\n%s", name, r.stdout)
		}
	}
}

// A connection that never says hello (a readiness probe) does not take a
// rank's slot.
func TestNcclPairProbeDoesNotStrandARank(t *testing.T) {
	bin := buildNcclPair(t)
	port := freePort(t)
	common := []string{"--nranks", "2", "--port", port, "--sizes", "4096", "--iters", "1", "--warmup", "0"}
	root := startPair(t, bin, 1, nil, append([]string{"--rank", "0"}, common...)...)
	deadline := time.Now().Add(20 * time.Second)
	for {
		c, err := net.Dial("tcp", "127.0.0.1:"+port)
		if err == nil {
			_ = c.Close() // connect-then-close, as a kubelet tcpSocket probe does
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("rank 0 never listened")
		}
		time.Sleep(50 * time.Millisecond)
	}
	worker := startPair(t, bin, 1, nil, append([]string{"--rank", "1", "--peer", "127.0.0.1"}, common...)...)
	for name, ch := range map[string]<-chan pairRun{"rank 0": root, "rank 1": worker} {
		if r := <-ch; r.code != 0 || !strings.Contains(r.stdout, "RESULT_CLIQUE ranks=2") {
			t.Errorf("%s: exit %d\n%s\n%s", name, r.code, r.stdout, r.stderr)
		}
	}
}

// The soak: the sweep, then batches until the duration, a SNAPSHOT line every
// interval, every batch read back, and a stop both ranks agree on.
func TestNcclPairSoakSnapshotsAndStops(t *testing.T) {
	bin := buildNcclPair(t)
	port := freePort(t)
	common := []string{"--nranks", "2", "--port", port, "--sizes", "4096", "--iters", "1", "--warmup", "0",
		"--collective", "reducescatter", "--mode", "soak", "--duration", "3", "--snapshot-seconds", "1"}
	root := startPair(t, bin, 2, nil, append([]string{"--rank", "0"}, common...)...)
	worker := startPair(t, bin, 2, nil, append([]string{"--rank", "1", "--peer", "127.0.0.1"}, common...)...)
	snap := regexp.MustCompile(`(?m)^SNAPSHOT seq=(\d+) elapsed_s=\S+ batches=(\d+) wrong=(\d+) min_busbw_gbs=`)
	soak := regexp.MustCompile(`(?m)^RESULT_SOAK batches=(\d+) `)
	for name, ch := range map[string]<-chan pairRun{"rank 0": root, "rank 1": worker} {
		r := <-ch
		if r.code != 0 {
			t.Fatalf("%s: exit %d\n%s\n%s", name, r.code, r.stdout, r.stderr)
		}
		snaps := snap.FindAllStringSubmatch(r.stdout, -1)
		if len(snaps) < 2 {
			t.Errorf("%s: %d snapshot(s) in a 3 s soak at 1 s intervals:\n%s", name, len(snaps), r.stdout)
		}
		m := soak.FindStringSubmatch(r.stdout)
		if m == nil {
			t.Fatalf("%s: no RESULT_SOAK:\n%s", name, r.stdout)
		}
		batches, _ := strconv.Atoi(m[1])
		// Every element of every batch is read back: the sweep's size plus
		// every soak batch, on both devices.
		per := recvElements("reducescatter", 1024, 4)
		if got, want := wrongOf(t, r), per*2*(1+batches); got != want {
			t.Errorf("%s: RESULT_WRONG %d, want %d (%d batches)", name, got, want, batches)
		}
	}
}

// Refusals before any collective: the driver and the runtime disagreeing about
// the device count, a soak with no duration, an unknown collective, and a
// communicator that cannot be formed.
func TestNcclPairRefusals(t *testing.T) {
	bin := buildNcclPair(t)
	for _, tc := range []struct {
		name string
		env  []string
		args []string
		want string
	}{
		{"driver counts three, runtime sees two", nil,
			[]string{"--local-multi-gpu", "--local-devices", "3", "--sizes", "4096"}, "the driver lists 3 GPU(s)"},
		{"soak with no duration", nil, []string{"--local-multi-gpu", "--mode", "soak"}, "needs a positive --duration"},
		{"unknown collective", nil, []string{"--local-multi-gpu", "--collective", "broadcast"}, "is not one of"},
		{"NCCL cannot form a communicator", []string{"FAKE_NCCL_INIT=system-error"},
			[]string{"--local-multi-gpu", "--sizes", "4096"}, "nccl error"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := <-startPair(t, bin, 2, tc.env, tc.args...)
			if r.code != 3 || !strings.Contains(r.stderr, tc.want) {
				t.Errorf("exit %d, stderr lacks %q:\n%s", r.code, tc.want, r.stderr)
			}
			if strings.Contains(r.stdout, "RESULT_WRONG") {
				t.Errorf("a refused run reported a miscompare count:\n%s", r.stdout)
			}
		})
	}
}
