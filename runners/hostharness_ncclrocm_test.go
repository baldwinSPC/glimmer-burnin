// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package runners

import (
	"time"

	"github.com/baldwinSPC/glimmer-burnin/pkg/runner"
)

// rcclStandIn stands in for <rccl/rccl.h> on the host harness. It is NOT a
// collective library: a collective returns success and moves no data, so the
// runner's own result check finds every receive buffer wrong and the run
// Fails — it can never manufacture a passing collective. It does check what a
// real communicator would refuse: a rank or point-to-point peer outside the
// clique is ncclInvalidArgument, so a send/recv ring or all-to-all addressed
// to a rank that does not exist fails here as it would on hardware. Behaviour
// from the environment, read at call time:
//
//	FAKE_RCCL_INIT          ok (default) | system-error: communicator init
//	                        fails as it does when RCCL finds no usable network
//	                        or transport
//	FAKE_RCCL_REMOTE_AFTER  N: the N'th collective and every later one answer
//	                        ncclRemoteError, as a peer or link dying mid-run does
const rcclStandIn = `// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.
// A host stand-in for rccl/rccl.h (runners/hostharness_ncclrocm_test.go).
#pragma once
#include <atomic>
#include <cstdlib>
#include <cstring>
#include "../cuda_runtime.h"

typedef enum { ncclSuccess = 0, ncclUnhandledCudaError = 1, ncclSystemError = 2, ncclInternalError = 3,
               ncclInvalidArgument = 4, ncclInvalidUsage = 5, ncclRemoteError = 6 } ncclResult_t;
typedef enum { ncclInt32 = 2, ncclFloat = 7 } ncclDataType_t;
typedef enum { ncclSum = 0, ncclMax = 2 } ncclRedOp_t;
struct ncclComm { int rank; int nranks; };
typedef ncclComm *ncclComm_t;
typedef struct { char internal[128]; } ncclUniqueId;

namespace rcclshim {
inline bool initFails() {
  const char *v = std::getenv("FAKE_RCCL_INIT");
  return v != nullptr && std::strcmp(v, "system-error") == 0;
}
inline ncclResult_t collective(ncclComm_t c, int peer) {
  if (cudashim::driverMissing()) return ncclUnhandledCudaError;
  if (c == nullptr || peer < -1 || peer >= c->nranks) return ncclInvalidArgument;
  static std::atomic<long> n{0};
  const char *after = std::getenv("FAKE_RCCL_REMOTE_AFTER");
  if (after != nullptr && *after != '\0' && ++n >= std::strtol(after, nullptr, 10)) return ncclRemoteError;
  return ncclSuccess;
}
}  // namespace rcclshim

inline const char *ncclGetErrorString(ncclResult_t r) {
  switch (r) {
    case ncclSuccess: return "no error";
    case ncclSystemError: return "unhandled system error (run with NCCL_DEBUG=INFO for details)";
    case ncclRemoteError: return "remote process exited or there was a network error";
    case ncclInvalidArgument: return "invalid argument";
    default: return "harness stand-in RCCL error";
  }
}
inline ncclResult_t ncclGetVersion(int *v) { *v = 22205; return ncclSuccess; }
inline ncclResult_t ncclGetUniqueId(ncclUniqueId *id) {
  std::memset(id, 0, sizeof(*id));
  return rcclshim::initFails() ? ncclSystemError : ncclSuccess;
}
inline ncclResult_t ncclCommInitAll(ncclComm_t *comms, int n, const int *) {
  if (rcclshim::initFails()) return ncclSystemError;
  for (int i = 0; i < n; i++) comms[i] = new ncclComm{i, n};
  return ncclSuccess;
}
inline ncclResult_t ncclCommInitRank(ncclComm_t *c, int n, ncclUniqueId, int rank) {
  if (rcclshim::initFails()) return ncclSystemError;
  if (rank < 0 || rank >= n) return ncclInvalidArgument;
  *c = new ncclComm{rank, n};
  return ncclSuccess;
}
inline ncclResult_t ncclCommDestroy(ncclComm_t c) { delete c; return ncclSuccess; }
inline ncclResult_t ncclGroupStart() { return ncclSuccess; }
inline ncclResult_t ncclGroupEnd() { return ncclSuccess; }
inline ncclResult_t ncclAllReduce(const void *, void *, size_t, ncclDataType_t, ncclRedOp_t, ncclComm_t c,
                                  cudaStream_t) { return rcclshim::collective(c, -1); }
inline ncclResult_t ncclAllGather(const void *, void *, size_t, ncclDataType_t, ncclComm_t c, cudaStream_t) {
  return rcclshim::collective(c, -1);
}
inline ncclResult_t ncclReduceScatter(const void *, void *, size_t, ncclDataType_t, ncclRedOp_t, ncclComm_t c,
                                      cudaStream_t) { return rcclshim::collective(c, -1); }
inline ncclResult_t ncclSend(const void *, size_t, ncclDataType_t, int peer, ncclComm_t c, cudaStream_t) {
  return rcclshim::collective(c, peer);
}
inline ncclResult_t ncclRecv(void *, size_t, ncclDataType_t, int peer, ncclComm_t c, cudaStream_t) {
  return rcclshim::collective(c, peer);
}
`

// nccl-rocm on the host harness. Node scope (no role, no rank) runs the
// intra-node collective over every allocated device through ncclCommInitAll;
// Pair scope bootstraps with a peer over TCP first. Both against the stand-ins.
func init() {
	buses := []string{busA, busB}
	sys := amdSysfsTree(buses...)
	node := map[string]string{"BURNIN_SYSFS_ROOT": "{dir}/sys", "FAKE_NVML_BUSES": busA + "," + busB,
		"BURNIN_RESOURCE_LIMITS": "amd.com/gpu=2", "BURNIN_VARIANT_MESSAGEBYTES": "1048576"}
	with := func(kv ...string) map[string]string {
		out := map[string]string{}
		for k, v := range node {
			out[k] = v
		}
		for i := 0; i+1 < len(kv); i += 2 {
			out[kv[i]] = kv[i+1]
		}
		return out
	}
	errMarker := `^NCCL_PAIR_ERROR: `
	cases := []hostCase{
		{
			// Node scope with no device keeps its Skip: no peer is waiting.
			id: caseNoDevice, name: "Node scope, no device and none allocated", setup: sys,
			env:  with("FAKE_NVML_BUSES", "", "BURNIN_RESOURCE_LIMITS", unsetEnv),
			want: []runner.Verdict{runner.VerdictSkip}, marker: `^NCCL_PAIR_SKIP: `,
		},
		{
			// At Pair scope a peer is waiting: no device is an Error.
			id: caseNoDevice, name: "Pair scope, no device", setup: sys,
			env: with("FAKE_NVML_BUSES", "", "BURNIN_ROLE", "client", "BURNIN_PEER_HOST", "127.0.0.1",
				"NCCL_PAIR_BOOTSTRAP_TIMEOUT_S", "2"),
			want: onlyError, marker: errMarker,
		},
		{
			id: caseFewerDevices, name: "four allocated, two visible", setup: sys,
			env:  with("BURNIN_RESOURCE_LIMITS", "amd.com/gpu=4"),
			want: errorOrFail, marker: `^NCCL_PAIR_(ERROR|FAIL): `,
		},
		{
			id: caseToolNotFound, name: "no HSA runtime on the node", setup: sys,
			env:  with("CUDASHIM_DRIVER", "missing"),
			want: onlyError, marker: errMarker + `hipGetDeviceCount`,
		},
		{
			// RCCL finds no network it can use: communicator init fails.
			id: caseToolNotFound, name: "RCCL cannot initialise a communicator", setup: sys,
			env:  with("FAKE_RCCL_INIT", "system-error"),
			want: onlyError, marker: errMarker + `rccl error`,
		},
		{
			// The pair's peer is not there to hand over the bootstrap handle.
			id: caseToolNotFound, name: "Pair scope, the peer never answers", setup: sys,
			env: with("BURNIN_ROLE", "client", "BURNIN_PEER_HOST", "127.0.0.1", "NCCL_PAIR_PORT", "1",
				"NCCL_PAIR_BOOTSTRAP_TIMEOUT_S", "2", "BURNIN_RESOURCE_LIMITS", "amd.com/gpu=1",
				"FAKE_NVML_BUSES", busA),
			want: onlyError, marker: errMarker,
		},
		{
			// RDMA asked for on a node with no RDMA device or verbs library.
			id: caseToolNotFound, name: "RDMA transport with no verbs and no HCA", setup: sys,
			env: with("BURNIN_ROLE", "client", "BURNIN_PEER_HOST", "127.0.0.1", "BURNIN_NCCL_TRANSPORT", "rdma",
				"NCCL_PAIR_BOOTSTRAP_TIMEOUT_S", "2", "BURNIN_RESOURCE_LIMITS", "amd.com/gpu=1",
				"FAKE_NVML_BUSES", busA),
			want: onlyError, marker: errMarker,
		},
		{
			id: caseSIGTERM, name: "SIGTERM while the soak runs", setup: sys,
			env:    with("BURNIN_NCCL_MODE", "soak", "BURNIN_DURATION_SECONDS", "60"),
			during: sigtermAfter(1500 * time.Millisecond),
			want:   onlyError,
		},
		{
			id: caseSIGTERM, name: "SIGTERM while waiting for the pair's peer", setup: sys,
			env: with("BURNIN_ROLE", "server", "NCCL_PAIR_PORT", "0", "NCCL_PAIR_READY_PORT", "0",
				"NCCL_PAIR_BOOTSTRAP_TIMEOUT_S", "60", "BURNIN_RESOURCE_LIMITS", "amd.com/gpu=1",
				"FAKE_NVML_BUSES", busA),
			during: sigtermAfter(1500 * time.Millisecond),
			want:   onlyError,
		},
		{
			id: caseTimeout, name: "a collective that never completes", setup: sys,
			env:      with("CUDASHIM_HANG", "1", "BURNIN_DURATION_SECONDS", "5"),
			deadline: 12 * time.Second,
			want:     onlyError,
		},
		{
			// The collective stops part-way: the peer link dies after a few.
			id: caseTruncatedOutput, name: "the collective dies part-way through the sweep", setup: sys,
			env:  with("FAKE_RCCL_REMOTE_AFTER", "3"),
			want: errorOrFail, marker: `^NCCL_PAIR_(ERROR|FAIL): `,
		},
		{
			id: caseFaultMidWindow, name: "a device faults during the collective", setup: sys,
			env:  with("CUDASHIM_FAULT", "illegal-address", "CUDASHIM_FAULT_AFTER", "2"),
			want: errorOrFail, marker: `^NCCL_PAIR_(ERROR|FAIL): `,
		},
		{
			id: caseTelemetryMissing, name: "no amdgpu card in sysfs",
			env:    with(),
			during: amdFatalKmsgAfter(busA),
			want:   errorOrFail,
			absent: []string{"amd_ras_umc_ue_window", "amd_bad_pages_window"},
		},
	}
	registerHostRunner(hostRunner{
		dir: "nccl-rocm", kind: "nccl", hip: true, sources: []string{"rccl_pair.cc"},
		defines:    amdBuiltTargets,
		extraFiles: map[string]string{"rccl/rccl.h": rcclStandIn},
		env:        map[string]string{"BURNIN_DURATION_SECONDS": "3"},
		cases:      cases,
	}, "busbw", "algbw", "minBusBandwidthGBs", "wrong_count", "peak_size_bytes")
}
