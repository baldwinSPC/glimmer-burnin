// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package runners

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/baldwinSPC/glimmer-burnin/pkg/runner"
)

// p2p-link-soak on the host harness (hostharness_test.go). Its fill and verify
// kernels never run and its peer copies are host memcpys, so a link "reads
// back clean" by construction: every case injects a fault or cuts the run
// short, and none may Pass.
//
// The NVLink error counters are read through nvmlDeviceGetNvLinkState and
// nvmlDeviceGetNvLinkErrorCounter, which the shared stand-in driver does not
// export. Each case builds its own libnvidia-ml.so.1 from that stand-in plus
// nvlinkStandInSource, so the faults below reach the runner through the real
// dlopen and dlsym path:
//
//	FAKE_NVLINK             active (default) | absent | unknown: the link-state answer
//	FAKE_NVML_BAD_BUS       limit FAKE_NVLINK=unknown to this one device
//	FAKE_NVLINK_ERROR_STEP  added to every link counter of a device on each read

const nvlinkStandInSource = `
namespace {
long nvlinkReads[kMaxDevices];
bool nvlinkTargeted(void *d) {
  const char *bad = env("FAKE_NVML_BAD_BUS", "");
  return *bad == '\0' || strcasecmp(bad, gpu(d)->bus) == 0;
}
} // namespace

extern "C" {
// Four NVLinks per device; link 4 and above is past the last.
Return nvmlDeviceGetNvLinkState(void *d, unsigned link, unsigned *on) {
  if (link >= 4) return kErrInvalid;
  if (is("FAKE_NVLINK", "active", "absent")) return kErrNotSupported;
  if (is("FAKE_NVLINK", "active", "unknown") && nvlinkTargeted(d)) return kErrUnknown;
  *on = 1;
  return kSuccess;
}
Return nvmlDeviceGetNvLinkErrorCounter(void *d, unsigned link, int, unsigned long long *v) {
  const long i = gpu(d) - gpus;
  if (link == 0) nvlinkReads[i]++;
  *v = static_cast<unsigned long long>(nvlinkReads[i] - 1) *
       std::strtoull(env("FAKE_NVLINK_ERROR_STEP", "0"), nullptr, 10);
  return kSuccess;
}
}
`

// withNVLinkDriver builds the stand-in driver with the NVLink entry points
// into the case's {dir}/lib.
func withNVLinkDriver(t *testing.T, c *caseDirs) {
	t.Helper()
	src := filepath.Join(c.dir, "fake_nvml_nvlink.cc")
	writeFile(t, src, fakeNVMLSource+nvlinkStandInSource)
	buildCxx(t, compiler(t), nil, filepath.Join(c.dir, "lib", "libnvidia-ml.so.1"), "-shared", "-fPIC", src)
}

// fatalXidAfter appends fatalXidLine to the case's kernel log d into the run:
// a fatal fault on the device under test, which the runner's kernel-log watch
// (opened at the end of the log) must see and fail on.
func fatalXidAfter(d time.Duration) func(*caseDirs, *os.Process) {
	return func(c *caseDirs, _ *os.Process) {
		time.Sleep(d)
		appendLine(filepath.Join(c.dir, "kmsg"), "3,1,1000,-;"+fatalXidLine)
	}
}

func init() {
	measurands := []string{"p2p_link_min_bandwidth_gbs", "p2p_link_bandwidth_spread_pct",
		"p2p_link_window_spread_pct", "p2p_miscompares", "p2p_link_errors", "p2p_cycles", "elapsed_s"}
	nvlinkLib := map[string]string{"LD_LIBRARY_PATH": "{dir}/lib", "DYLD_LIBRARY_PATH": "{dir}/lib"}
	with := func(extra map[string]string) map[string]string {
		out := map[string]string{}
		for k, v := range nvlinkLib {
			out[k] = v
		}
		for k, v := range extra {
			out[k] = v
		}
		return out
	}
	two := busA + "," + busB
	linkErrors := []string{"p2p_link_errors"}
	registerHostRunner(hostRunner{
		dir: "p2p-link-soak", kind: "p2p-link-soak", sources: []string{"p2p_link_soak.cu"},
		env: map[string]string{"FAKE_NVML_BUSES": two, "BURNIN_RESOURCE_LIMITS": "nvidia.com/gpu=2",
			"BURNIN_P2P_BUFFER_MB": "1"},
		cases: []hostCase{
			{
				id: caseNoDevice, name: "no device with two GPUs allocated",
				env:  map[string]string{"FAKE_NVML_BUSES": ""},
				want: onlyError, marker: `^P2P_LINK_SOAK_ERROR: `,
			},
			{
				id: caseNoDevice, name: "no device and none allocated",
				env:  map[string]string{"FAKE_NVML_BUSES": "", "BURNIN_RESOURCE_LIMITS": unsetEnv},
				want: []runner.Verdict{runner.VerdictSkip}, marker: `^P2P_LINK_SOAK_SKIP: `,
			},
			{
				// One device has no peer: the runner's one legitimate Skip on a
				// node with a device, declared with its marker.
				id: caseNoDevice, name: "one device: no peer link to soak",
				env:   map[string]string{"FAKE_NVML_BUSES": busA, "BURNIN_RESOURCE_LIMITS": "nvidia.com/gpu=1"},
				setup: withNVLinkDriver,
				want:  []runner.Verdict{runner.VerdictSkip}, marker: `^P2P_LINK_SOAK_SKIP: one device allocated`,
			},
			{
				id: caseFewerDevices, name: "two GPUs allocated, one visible",
				env:  map[string]string{"FAKE_NVML_BUSES": busA},
				want: errorOrFail, marker: `^P2P_LINK_SOAK_(ERROR|FAIL): `,
			},
			{
				id: caseToolNotFound, name: "no CUDA driver library on the node",
				env:  map[string]string{"CUDASHIM_DRIVER": "missing"},
				want: onlyError, marker: `^P2P_LINK_SOAK_ERROR: cudaGetDeviceCount`,
			},
			{
				id: caseSIGTERM, name: "SIGTERM while the links are soaked",
				env:    with(map[string]string{"BURNIN_DURATION_SECONDS": "60"}),
				setup:  withNVLinkDriver,
				during: sigtermAfter(1500 * time.Millisecond),
				want:   onlyError,
			},
			{
				id: caseTimeout, name: "a peer copy that never completes",
				env:      with(map[string]string{"CUDASHIM_HANG": "1", "BURNIN_DURATION_SECONDS": "5"}),
				setup:    withNVLinkDriver,
				deadline: 10 * time.Second,
				want:     onlyError,
			},
			{
				// Warm-up is two syncs to prepare and three per link: the
				// twentieth completion is inside the soak loop.
				id: caseTruncatedOutput, name: "a link's copies stop completing part-way through the window",
				env:   with(map[string]string{"CUDASHIM_FAULT": "launch-failure", "CUDASHIM_FAULT_AFTER": "20"}),
				setup: withNVLinkDriver,
				want:  onlyError, marker: `^P2P_LINK_SOAK_ERROR: soaking link`,
			},
			{
				id: caseFaultMidWindow, name: "an illegal address on a peer copy mid-window",
				env:   with(map[string]string{"CUDASHIM_FAULT": "illegal-address", "CUDASHIM_FAULT_AFTER": "20"}),
				setup: withNVLinkDriver,
				want:  errorOrFail, marker: `^P2P_LINK_SOAK_(ERROR|FAIL): `,
			},
			{
				id: caseFaultMidWindow, name: "a fatal Xid on a device under test",
				env:    with(nil),
				setup:  withNVLinkDriver,
				during: fatalXidAfter(time.Second),
				want:   []runner.Verdict{runner.VerdictFail}, marker: `^P2P_LINK_SOAK_FAIL: .*fatal kernel event`,
			},
			{
				// A rising NVLink error count is left to a profile's gate: shown
				// to reach it, with the Xid keeping the run from settling Pass.
				id: caseFaultMidWindow, name: "NVLink error counters rise during the window",
				env:      with(map[string]string{"FAKE_NVLINK_ERROR_STEP": "3"}),
				setup:    withNVLinkDriver,
				during:   fatalXidAfter(time.Second),
				want:     []runner.Verdict{runner.VerdictFail},
				positive: linkErrors,
			},
			{
				id: caseCounterUnreadable, name: "the NVLink state answers with an error",
				env:    with(map[string]string{"FAKE_NVLINK": "unknown"}),
				setup:  withNVLinkDriver,
				during: fatalXidAfter(time.Second),
				want:   []runner.Verdict{runner.VerdictFail}, absent: linkErrors,
			},
			{
				// A Sum over the device that answered would be the board's
				// count undercounted; absent, a gate fails closed.
				id: caseCounterUnreadable, name: "one of two devices' NVLink counters answers with an error",
				env:    with(map[string]string{"FAKE_NVLINK": "unknown", "FAKE_NVML_BAD_BUS": busB}),
				setup:  withNVLinkDriver,
				during: fatalXidAfter(time.Second),
				want:   []runner.Verdict{runner.VerdictFail}, absent: linkErrors,
			},
			{
				id: caseTelemetryMissing, name: "no libnvidia-ml on the node",
				noNVML: true,
				env:    map[string]string{"LD_LIBRARY_PATH": "{lib}", "DYLD_LIBRARY_PATH": "{lib}"},
				during: fatalXidAfter(time.Second),
				want:   []runner.Verdict{runner.VerdictFail}, absent: linkErrors,
			},
			{
				id: caseTelemetryMissing, name: "the driver refuses nvmlInit",
				env:    with(map[string]string{"FAKE_NVML_INIT": "driver-not-loaded"}),
				setup:  withNVLinkDriver,
				during: fatalXidAfter(time.Second),
				want:   []runner.Verdict{runner.VerdictFail}, absent: linkErrors,
			},
		},
	}, measurands...)
}
