// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package runners

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/baldwinSPC/glimmer-burnin/pkg/runner"
)

// memory-bw on the host harness (hostharness_test.go). memory_bw.cc is plain
// C++: it probes the driver through dlopen("libcuda.so.1") and measures by
// running nvbandwidth and managed_triad as children. So the stand-ins here are
// a libcuda.so.1 answering the driver API from FAKE_NVML_BUSES
// (fakeLibcudaSource), the stand-in libnvidia-ml for its memory-health window,
// and shell scripts in place of the two children — each of which fails,
// stalls or is cut short, so no figure a script could print is ever read as a
// measurement. The binary is compiled to find the children at bin/, which is
// the case's PATH directory under its working directory.
//
// Two devices are visible unless a case says otherwise: on one, memory-bw
// positively declares the peer figures n/a before any copy runs, and every
// case here is about what happens once copies are attempted.
func init() {
	measurands := []string{"h2d_bandwidth_gbs", "d2h_bandwidth_gbs", "d2d_bandwidth_gbs",
		"hostToDeviceBandwidthMaxGBs", "deviceToHostBandwidthMaxGBs", "deviceToDeviceBandwidthMaxGBs",
		"hostToDeviceBandwidthGBsByDevice", "deviceToHostBandwidthGBsByDevice", "deviceToDeviceBandwidthGBsByDevice",
		"peer_read_bandwidth_gbs", "peerReadBandwidthMaxGBs", "peerReadBandwidthGBsByDevice",
		"peer_write_bandwidth_gbs", "peerWriteBandwidthMaxGBs", "peerWriteBandwidthGBsByDevice",
		"managed_memory_bandwidth_gbs"}
	two := busA + "," + busB
	libs := "{dir}/cudalib:{lib}"
	fail := []runner.Verdict{runner.VerdictFail}
	registerHostRunner(hostRunner{
		dir: "memory-bw", kind: "memory-bw", sources: []string{"memory_bw.cc"}, plain: true,
		defines: []string{`NVBANDWIDTH_BIN="bin/nvbandwidth"`, `MANAGED_TRIAD_BIN="bin/managed_triad"`},
		env: map[string]string{"LD_LIBRARY_PATH": libs, "DYLD_LIBRARY_PATH": libs, "FAKE_NVML_BUSES": two,
			"BURNIN_RESOURCE_LIMITS": "nvidia.com/gpu=2", "BURNIN_MEMORY_BW_BUFFER_MIB": "1",
			"BURNIN_MEMORY_BW_SAMPLES": "1"},
		cases: []hostCase{
			{
				id: caseNoDevice, name: "the driver reports no device, a GPU allocated",
				env:   map[string]string{"FAKE_NVML_BUSES": "", "BURNIN_RESOURCE_LIMITS": "nvidia.com/gpu=1"},
				setup: memoryBWStandIns("error"),
				want:  onlyError, marker: `^MEMORY_BW_ERROR: `,
			},
			{
				id: caseNoDevice, name: "the driver reports no device, none allocated",
				env:   map[string]string{"FAKE_NVML_BUSES": "", "BURNIN_RESOURCE_LIMITS": unsetEnv},
				setup: memoryBWStandIns("error"),
				want:  []runner.Verdict{runner.VerdictSkip}, marker: `^MEMORY_BW_SKIP: `,
			},
			{
				id: caseFewerDevices, name: "two GPUs allocated, one visible",
				env:   map[string]string{"FAKE_NVML_BUSES": busA},
				setup: memoryBWStandIns("error"),
				want:  errorOrFail, marker: `^MEMORY_BW_(ERROR|FAIL): `,
			},
			{
				id: caseToolNotFound, name: "no libcuda.so.1 on a node with GPUs allocated",
				setup: memoryBWScripts("error"),
				want:  errorOrFail, marker: `^MEMORY_BW_(ERROR|FAIL): `,
			},
			{
				id: caseToolNotFound, name: "nvbandwidth missing from the image",
				setup: func(t *testing.T, c *caseDirs) { buildFakeLibcuda(t, c) },
				want:  onlyError, marker: `^MEMORY_BW_ERROR: bin/nvbandwidth is missing`,
			},
			{
				id: caseTelemetryMissing, name: "no libnvidia-ml, and the copies miscompare",
				noNVML: true,
				setup:  memoryBWStandIns("corrupt"),
				want:   fail, marker: `^MEMORY_BW_FAIL: .*data verification`,
				absent: memHealthKeys,
			},
			{
				id: caseCounterUnreadable, name: "the ECC and link reads answer with an error, and the copies miscompare",
				env:   map[string]string{"FAKE_NVML_COUNTERS": "unknown"},
				setup: memoryBWStandIns("corrupt"),
				want:  fail, marker: `^MEMORY_BW_FAIL: .*data verification`,
				absent: memHealthKeys,
			},
			{
				id: caseFaultMidWindow, name: "nvbandwidth's post-copy verification finds corrupt bytes",
				setup: memoryBWStandIns("corrupt"),
				want:  fail, marker: `^MEMORY_BW_FAIL: .*data verification`,
			},
			{
				id: caseFaultMidWindow, name: "an uncorrected ECC error during the copies",
				env:   map[string]string{"FAKE_NVML_UNCORRECTED_STEP": "1"},
				setup: memoryBWStandIns("error"),
				want:  fail, marker: `^MEMORY_BW_FAIL: .*uncorrected ECC`,
				positive: []string{"ecc_uncorrected", "ecc_errors"},
			},
			{
				id: caseTruncatedOutput, name: "nvbandwidth's output stops before its matrix",
				setup: memoryBWStandIns("truncated"),
				want:  onlyError, marker: `^MEMORY_BW_ERROR: no bandwidth figure could be read`,
			},
			{
				id: caseTimeout, name: "nvbandwidth never returns",
				env:   map[string]string{"BURNIN_DURATION_SECONDS": "2"},
				setup: memoryBWStandIns("hang"),
				want:  onlyError, marker: `^MEMORY_BW_ERROR: nvbandwidth .* exceeded the BURNIN_DURATION_SECONDS budget`,
			},
			{
				id: caseSIGTERM, name: "SIGTERM while nvbandwidth runs",
				env:    map[string]string{"BURNIN_DURATION_SECONDS": "60"},
				setup:  memoryBWStandIns("hang"),
				during: sigtermAfter(1500 * time.Millisecond),
				want:   onlyError,
			},
		},
	}, measurands...)
}

// memoryBWStandIns writes the stand-in libcuda.so.1 and both child scripts.
func memoryBWStandIns(mode string) func(*testing.T, *caseDirs) {
	return func(t *testing.T, c *caseDirs) {
		buildFakeLibcuda(t, c)
		memoryBWScripts(mode)(t, c)
	}
}

// memoryBWScripts writes nvbandwidth and managed_triad. mode says how
// nvbandwidth answers every testcase:
//
//	error      exits 1 with a CUDA error, no figure
//	corrupt    exits 1 reporting a post-copy data mismatch
//	truncated  exits 0 with its preamble and the matrix's title, then nothing
//	hang       never returns
//
// managed_triad always fails without a figure.
func memoryBWScripts(mode string) func(*testing.T, *caseDirs) {
	body := map[string]string{
		"error":     "echo 'CUDA error: an illegal memory access was encountered'\nexit 1",
		"corrupt":   "echo 'Running host_to_device_memcpy_ce.'\necho 'Data mismatch detected at offset 4096'\nexit 1",
		"truncated": "echo 'nvbandwidth Version: v0.8'\necho 'Running host_to_device_memcpy_ce.'\necho 'memcpy CE CPU(row) -> GPU(column) bandwidth (GB/s)'\nexit 0",
		"hang":      "exec sleep 60",
	}[mode]
	return func(t *testing.T, c *caseDirs) {
		c.script(t, "nvbandwidth", body)
		c.script(t, "managed_triad", "echo 'managed_triad: cudaMallocManaged failed'\nexit 3")
	}
}

// buildFakeLibcuda compiles fakeLibcudaSource into {dir}/cudalib.
func buildFakeLibcuda(t *testing.T, c *caseDirs) {
	t.Helper()
	src := c.file(t, "fake_libcuda.cc", fakeLibcudaSource)
	buildCxx(t, compiler(t), nil, filepath.Join(c.dir, "cudalib", "libcuda.so.1"), "-shared", "-fPIC", src)
}

// fakeLibcudaSource is a stand-in libcuda.so.1 exporting the driver API
// memory-bw probes with: one device per FAKE_NVML_BUSES address, cuInit
// answering CUDA_ERROR_NO_DEVICE when there are none.
const fakeLibcudaSource = `// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.
#include <cstdio>
#include <cstdlib>
#include <cstring>
#include <string>
#include <vector>

namespace {
std::vector<std::string> buses() {
  std::vector<std::string> out;
  const char *s = std::getenv("FAKE_NVML_BUSES");
  std::string cur;
  for (; s != nullptr && *s != '\0'; ++s) {
    if (*s == ',') { out.push_back(cur); cur.clear(); } else { cur += *s; }
  }
  if (!cur.empty()) out.push_back(cur);
  return out;
}
} // namespace

extern "C" {
int cuInit(unsigned int) { return buses().empty() ? 100 : 0; }
int cuDeviceGetCount(int *n) { *n = static_cast<int>(buses().size()); return 0; }
int cuDeviceGet(int *d, int i) {
  if (i < 0 || i >= static_cast<int>(buses().size())) return 101;
  *d = i;
  return 0;
}
int cuDeviceGetName(char *out, int n, int) { std::snprintf(out, static_cast<size_t>(n), "%s", "harness stand-in device"); return 0; }
int cuDriverGetVersion(int *v) { *v = 13000; return 0; }
int cuDeviceGetPCIBusId(char *out, int n, int d) {
  const auto b = buses();
  if (d < 0 || d >= static_cast<int>(b.size())) return 101;
  std::snprintf(out, static_cast<size_t>(n), "%s", b[static_cast<size_t>(d)].c_str());
  return 0;
}
}
`
