// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package runners

import (
	"fmt"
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
// The NVLink health is read through nvmlDeviceGetNvLinkState,
// nvmlDeviceGetNvLinkErrorCounter and nvmlDeviceGetFieldValues, which the
// shared stand-in driver does not export. Each case builds its own
// libnvidia-ml.so.1 from that stand-in plus nvlinkStandInSource, so the faults
// below reach the runner through the real dlopen and dlsym path:
//
//	FAKE_NVLINK             active (default) | absent | unknown: the link-state answer
//	FAKE_NVML_BAD_BUS       limit FAKE_NVLINK=unknown to this one device
//	FAKE_NVLINK_ERROR_STEP  added to every link counter of a device on each read
//	FAKE_NVLINK_GEN         4 (default: the DL_* counters, as Hopper) | 5 (the
//	                        NVML_FI_DEV_NVLINK_COUNT_* fields, as Blackwell)
//	FAKE_NVLINK_DOWN        1: link 3 of every device is inactive from the
//	                        second read of the link states on

const nvlinkStandInSource = `
namespace {
long nvlinkReads[kMaxDevices];
bool nvlinkTargeted(void *d) {
  const char *bad = env("FAKE_NVML_BAD_BUS", "");
  return *bad == '\0' || strcasecmp(bad, gpu(d)->bus) == 0;
}

long stateReads[kMaxDevices];
bool gen5() { return is("FAKE_NVLINK_GEN", "4", "5"); }
bool linkUp(void *d, unsigned link) {
  return !(link == 3 && is("FAKE_NVLINK_DOWN", "0", "1") && stateReads[gpu(d) - gpus] >= 2);
}
unsigned long long step() { return std::strtoull(env("FAKE_NVLINK_ERROR_STEP", "0"), nullptr, 10); }
// nvmlFieldValue_t, laid out as nvml.h does.
struct FieldValue {
  unsigned fieldId, scopeId;
  long long timestamp, latencyUsec;
  int valueType;
  Return nvmlReturn;
  unsigned long long value;
};
} // namespace

extern "C" {
// Four NVLinks per device; link 4 and above is past the last.
Return nvmlDeviceGetNvLinkState(void *d, unsigned link, unsigned *on) {
  if (link >= 4) return kErrInvalid;
  if (is("FAKE_NVLINK", "active", "absent")) return kErrNotSupported;
  if (is("FAKE_NVLINK", "active", "unknown") && nvlinkTargeted(d)) return kErrUnknown;
  if (link == 0) stateReads[gpu(d) - gpus]++;
  *on = linkUp(d, link) ? 1 : 0;
  return kSuccess;
}
Return nvmlDeviceGetNvLinkErrorCounter(void *d, unsigned link, int, unsigned long long *v) {
  if (gen5()) return kErrNotSupported; // "unsupported for Blackwell+"
  const long i = gpu(d) - gpus;
  if (link == 0) nvlinkReads[i]++;
  *v = static_cast<unsigned long long>(nvlinkReads[i] - 1) * step();
  return kSuccess;
}
// Speed (164), state (165) and version (166) on every generation; the NVLink 5
// counter fields (206-222) only with FAKE_NVLINK_GEN=5.
Return nvmlDeviceGetFieldValues(void *d, int n, FieldValue *v) {
  const long reads = stateReads[gpu(d) - gpus];
  for (int k = 0; k < n; ++k) {
    v[k].nvmlReturn = kSuccess;
    v[k].valueType = 3; // NVML_VALUE_TYPE_UNSIGNED_LONG_LONG
    const bool up = linkUp(d, v[k].scopeId);
    switch (v[k].fieldId) {
      case 164: v[k].value = up ? 26562 : 0; break;
      case 165: v[k].value = up ? 1 : 0; break;
      case 166: v[k].value = gen5() ? 7 : 6; break;
      default:
        if (!gen5() || v[k].fieldId < 206 || v[k].fieldId > 222) {
          v[k].nvmlReturn = kErrNotSupported;
        } else {
          v[k].value = static_cast<unsigned long long>(reads - 1) * step();
        }
    }
  }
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

// fatalXidAfterCopy appends fatalXidLine to the case's kernel log once the
// runner has issued its first copy: a fatal fault on the device under test,
// which the runner's kernel-log watch (opened at the end of the log, before any
// copy) must see and fail on.
func fatalXidAfterCopy() func(*caseDirs, *os.Process) {
	return afterCopies(1, 30*time.Second, func(c *caseDirs) {
		appendLine(filepath.Join(c.dir, "kmsg"), "3,1,1000,-;"+fatalXidLine)
	})
}

// NVSwitch kernel-log lines in the Fabric Manager user guide's format, on a
// made-up switch address. An SXid names the switch, never a GPU.
const (
	fatalSXidLine    = "nvidia-nvswitch0: SXid (PCI:0000:05:00.0): 28002, Fatal, Link 5"
	nonFatalSXidLine = "nvidia-nvswitch0: SXid (PCI:0000:05:00.0): 20034, Non-fatal, Link 12"
)

// kmsgAfterCopy appends the lines to the case's kernel log once the runner has
// issued its first copy.
func kmsgAfterCopy(lines ...string) func(*caseDirs, *os.Process) {
	return afterCopies(1, 30*time.Second, func(c *caseDirs) {
		for i, l := range lines {
			appendLine(filepath.Join(c.dir, "kmsg"), fmt.Sprintf("3,%d,1000,-;%s", i+1, l))
		}
	})
}

// metricIs checks one parsed metric's value.
func metricIs(name, want string) func(runner.Result) []string {
	return func(res runner.Result) []string {
		if got, ok := res.Metrics[name]; !ok || got != want {
			return []string{fmt.Sprintf("%s=%q (present %v), want %q", name, got, ok, want)}
		}
		return nil
	}
}

func init() {
	measurands := []string{"p2p_link_min_bandwidth_gbs", "p2p_link_bandwidth_spread_pct",
		"p2p_link_window_spread_pct", "p2p_miscompares", "p2p_link_errors", "p2p_cycles", "elapsed_s",
		"nvlink_links_down", "p2p_active_links_min"}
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
	nvlinkKeys := []string{"p2p_link_errors", "nvlink_links_down", "p2p_active_links_min", "nvlink_link_speed_min_mbs"}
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
				during: fatalXidAfterCopy(),
				want:   []runner.Verdict{runner.VerdictFail}, marker: `^P2P_LINK_SOAK_FAIL: .*fatal kernel event`,
			},
			{
				// A fatal SXid names a switch, not a device under test, so it is
				// not an xid_fatal_count; the fabric the soak loads is broken
				// all the same, and the runner fails on it (#679).
				id: caseFaultMidWindow, name: "a fatal NVSwitch SXid during the window",
				env:    with(nil),
				setup:  withNVLinkDriver,
				during: kmsgAfterCopy(fatalSXidLine),
				want:   []runner.Verdict{runner.VerdictFail}, marker: `^P2P_LINK_SOAK_FAIL: 1 fatal NVSwitch SXid`,
				positive: []string{"sxid_fatal_count"},
				check: func(res runner.Result) []string {
					return append(metricIs("sxidFatalEvents", "1")(res), metricIs("xidFatalEvents", "0")(res)...)
				},
			},
			{
				// A non-fatal SXid is informational (Fabric Manager user guide):
				// counted as zero, with the fatal Xid keeping the run from Pass.
				id: caseFaultMidWindow, name: "a non-fatal NVSwitch SXid during the window",
				env:    with(nil),
				setup:  withNVLinkDriver,
				during: kmsgAfterCopy(nonFatalSXidLine, fatalXidLine),
				want:   []runner.Verdict{runner.VerdictFail}, marker: `^P2P_LINK_SOAK_FAIL: .*fatal kernel event`,
				check: metricIs("sxidFatalEvents", "0"),
			},
			{
				// A rising NVLink error count is left to a profile's gate: shown
				// to reach it, with the Xid keeping the run from settling Pass.
				id: caseFaultMidWindow, name: "NVLink error counters rise during the window",
				env:      with(map[string]string{"FAKE_NVLINK_ERROR_STEP": "3"}),
				setup:    withNVLinkDriver,
				during:   fatalXidAfterCopy(),
				want:     []runner.Verdict{runner.VerdictFail},
				positive: linkErrors,
			},
			{
				// Blackwell answers NOT_SUPPORTED for every DL_* counter; its
				// counts are the NVLink 5 fields, read per link (#679).
				id: caseFaultMidWindow, name: "NVLink 5 field counters rise during the window",
				env:      with(map[string]string{"FAKE_NVLINK_GEN": "5", "FAKE_NVLINK_ERROR_STEP": "2"}),
				setup:    withNVLinkDriver,
				during:   fatalXidAfterCopy(),
				want:     []runner.Verdict{runner.VerdictFail},
				positive: []string{"p2p_link_errors", "p2p_link_uncorrected_errors", "nvlink_symbol_errors"},
			},
			{
				// A link lost under load is a profile gate's to judge; it reaches
				// the output as a count, and its counts are not differenced.
				id: caseFaultMidWindow, name: "an NVLink goes down during the window",
				env:      with(map[string]string{"FAKE_NVLINK_DOWN": "1"}),
				setup:    withNVLinkDriver,
				during:   fatalXidAfterCopy(),
				want:     []runner.Verdict{runner.VerdictFail},
				positive: []string{"nvlink_links_down"}, absent: linkErrors,
			},
			{
				id: caseCounterUnreadable, name: "the NVLink state answers with an error",
				env:    with(map[string]string{"FAKE_NVLINK": "unknown"}),
				setup:  withNVLinkDriver,
				during: fatalXidAfterCopy(),
				want:   []runner.Verdict{runner.VerdictFail}, absent: nvlinkKeys,
			},
			{
				// A Sum over the device that answered would be the board's
				// count undercounted; absent, a gate fails closed.
				id: caseCounterUnreadable, name: "one of two devices' NVLink counters answers with an error",
				env:    with(map[string]string{"FAKE_NVLINK": "unknown", "FAKE_NVML_BAD_BUS": busB}),
				setup:  withNVLinkDriver,
				during: fatalXidAfterCopy(),
				want:   []runner.Verdict{runner.VerdictFail}, absent: linkErrors,
			},
			{
				id: caseTelemetryMissing, name: "no libnvidia-ml on the node",
				noNVML: true,
				env:    map[string]string{"LD_LIBRARY_PATH": "{lib}", "DYLD_LIBRARY_PATH": "{lib}"},
				during: fatalXidAfterCopy(),
				want:   []runner.Verdict{runner.VerdictFail}, absent: linkErrors,
			},
			{
				id: caseTelemetryMissing, name: "the driver refuses nvmlInit",
				env:    with(map[string]string{"FAKE_NVML_INIT": "driver-not-loaded"}),
				setup:  withNVLinkDriver,
				during: fatalXidAfterCopy(),
				want:   []runner.Verdict{runner.VerdictFail}, absent: linkErrors,
			},
		},
	}, measurands...)
}
