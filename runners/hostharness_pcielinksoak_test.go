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

// pcie-link-soak on the host harness (hostharness_test.go). Its copies are
// host memcpys through the stand-in runtime, so what it would print as
// bandwidth was never carried by a PCIe link: every case injects a fault or
// cuts the run short, and none may Pass.
//
// The runner reads no NVML. Its telemetry is sysfs — the link speed and width
// and the AER counters at both ends of the device's link — under
// BURNIN_SYSFS_ROOT, and the kernel log. pcieSysfs writes that tree for the
// device under test: an upstream port 0000:00:01.0 and the device below it,
// reached through bus/pci/devices as the kernel lays it out.

// pcieEnd is one end of the link as sysfs shows it.
type pcieEnd map[string]string

func healthyPCIeEnd() pcieEnd {
	return pcieEnd{
		"current_link_speed": "32.0 GT/s PCIe\n", "max_link_speed": "32.0 GT/s PCIe\n",
		"current_link_width": "16\n", "max_link_width": "16\n",
		"aer_dev_correctable": "RxErr 0\nBadTLP 0\nTOTAL_ERR_COR 0\n",
		"aer_dev_nonfatal":    "Undefined 0\nTOTAL_ERR_NONFATAL 0\n",
		"aer_dev_fatal":       "Undefined 0\nTOTAL_ERR_FATAL 0\n",
	}
}

const pcieDevRel = "sys/devices/pci0000:00/0000:00:01.0/" + soakBus

// pcieSysfs writes the link's two ends, the device's end with edits applied
// (an empty value removes the file).
func pcieSysfs(devEdits pcieEnd) func(*testing.T, *caseDirs) {
	return func(t *testing.T, c *caseDirs) {
		t.Helper()
		port, dev := healthyPCIeEnd(), healthyPCIeEnd()
		for k, v := range devEdits {
			if v == "" {
				delete(dev, k)
			} else {
				dev[k] = v
			}
		}
		for f, body := range port {
			c.file(t, "sys/devices/pci0000:00/0000:00:01.0/"+f, body)
		}
		for f, body := range dev {
			c.file(t, pcieDevRel+"/"+f, body)
		}
		c.mkdir(t, "sys/bus/pci/devices")
		if err := os.Symlink(filepath.Join(c.dir, pcieDevRel), filepath.Join(c.dir, "sys/bus/pci/devices", soakBus)); err != nil {
			t.Fatal(err)
		}
	}
}

// pcieRewriteAfterBaseline rewrites a file of the device's end into the run: a
// counter that moves while the link is under load. The runner reads its AER
// baseline under its first copy, before that copy's device-to-host half, so
// the rewrite waits for the second copy call: after the baseline, never before
// it however slowly the runner started.
func pcieRewriteAfterBaseline(file, body string) func(*caseDirs, *os.Process) {
	return afterCopies(2, 30*time.Second, func(c *caseDirs) {
		_ = os.WriteFile(filepath.Join(c.dir, pcieDevRel, file), []byte(body), 0o600)
	})
}

func init() {
	measurands := []string{"pcie_bandwidth_min_gbs", "pcie_h2d_min_gbs", "pcie_d2h_min_gbs", "pcie_h2d_mean_gbs",
		"pcie_d2h_mean_gbs", "pcie_bandwidth_drift_pct", "pcie_copy_miscompares", "pcie_link_downgrades",
		"pcie_link_degraded_samples", "pcie_link_samples", "pcie_aer_correctable", "pcie_aer_correctable_per_hour",
		"pcie_aer_uncorrectable", "elapsed_s"}
	aerKeys := []string{"pcie_aer_correctable", "pcie_aer_correctable_per_hour", "pcie_aer_uncorrectable"}
	linkKeys := []string{"pcie_link_downgrades", "pcie_link_degraded_samples", "pcie_link_samples"}
	healthy := pcieSysfs(nil)
	narrowed := pcieSysfs(pcieEnd{"current_link_width": "8\n"})
	uncorrectedRise := pcieRewriteAfterBaseline("aer_dev_nonfatal", "Undefined 2\nTOTAL_ERR_NONFATAL 2\n")
	failVerdict := []runner.Verdict{runner.VerdictFail}
	registerHostRunner(hostRunner{
		dir: "pcie-link-soak", kind: "pcie-link-soak", sources: []string{"pcie_link_soak.cu"},
		env: map[string]string{"BURNIN_SYSFS_ROOT": "{dir}/sys", "BURNIN_PCIE_SAMPLE_S": "1",
			"BURNIN_PCIE_WARMUP_S": "1", "BURNIN_PCIE_CHUNK_MIB": "1"},
		cases: []hostCase{
			{
				id: caseNoDevice, name: "no device with a GPU allocated",
				env:  map[string]string{"FAKE_NVML_BUSES": ""},
				want: onlyError, marker: `^PCIE_LINK_SOAK_ERROR: `,
			},
			{
				id: caseNoDevice, name: "no device and none allocated",
				env:  map[string]string{"FAKE_NVML_BUSES": "", "BURNIN_RESOURCE_LIMITS": unsetEnv},
				want: []runner.Verdict{runner.VerdictSkip}, marker: `^PCIE_LINK_SOAK_SKIP: `,
			},
			{
				id: caseFewerDevices, name: "two GPUs allocated, one visible",
				env:  map[string]string{"BURNIN_RESOURCE_LIMITS": "nvidia.com/gpu=2"},
				want: errorOrFail, marker: `^PCIE_LINK_SOAK_(ERROR|FAIL): `,
			},
			{
				id: caseToolNotFound, name: "no CUDA driver library on the node",
				env:  map[string]string{"CUDASHIM_DRIVER": "missing"},
				want: onlyError, marker: `^PCIE_LINK_SOAK_ERROR: cudaGetDeviceCount`,
			},
			{
				id: caseSIGTERM, name: "SIGTERM while the link is loaded",
				env:    map[string]string{"BURNIN_DURATION_SECONDS": "60"},
				setup:  healthy,
				during: sigtermAfter(1500 * time.Millisecond),
				want:   onlyError,
			},
			{
				id: caseTimeout, name: "a copy that never completes",
				env:      map[string]string{"CUDASHIM_HANG": "1"},
				setup:    healthy,
				deadline: 10 * time.Second,
				want:     onlyError,
			},
			{
				// The round trip's copies stop completing after the first few
				// samples: what came back is partial, and the device is unjudged.
				id: caseTruncatedOutput, name: "the copies stop completing part-way through the window",
				env:   map[string]string{"CUDASHIM_FAULT": "launch-failure", "CUDASHIM_FAULT_AFTER": "200"},
				setup: healthy,
				want:  onlyError, marker: `^PCIE_LINK_SOAK_ERROR: .*copy`,
			},
			{
				id: caseFaultMidWindow, name: "an uncorrectable AER error during the window",
				setup:  healthy,
				during: uncorrectedRise,
				want:   failVerdict, marker: `^PCIE_LINK_SOAK_FAIL: .*uncorrectable AER`,
				positive: []string{"pcie_aer_uncorrectable"},
			},
			{
				id: caseFaultMidWindow, name: "the link runs narrower than both ends can",
				setup: narrowed,
				want:  failVerdict, marker: `^PCIE_LINK_SOAK_FAIL: .*link ran below`,
				positive: []string{"pcie_link_downgrades", "pcie_link_degraded_samples"},
			},
			{
				id: caseFaultMidWindow, name: "a fatal Xid on the device under test",
				setup:  healthy,
				during: fatalXidAfterCopy(),
				want:   failVerdict, marker: `^PCIE_LINK_SOAK_FAIL: `,
			},
			{
				id: caseFaultMidWindow, name: "an illegal address on a copy mid-window",
				env:   map[string]string{"CUDASHIM_FAULT": "illegal-address", "CUDASHIM_FAULT_AFTER": "50"},
				setup: healthy,
				want:  errorOrFail, marker: `^PCIE_LINK_SOAK_(ERROR|FAIL): `,
			},
			{
				id: caseCounterUnreadable, name: "the AER counters hold no number",
				setup: pcieSysfs(pcieEnd{"aer_dev_correctable": "garbled\n", "aer_dev_nonfatal": "garbled\n",
					"aer_dev_fatal": "garbled\n", "current_link_width": "8\n"}),
				// The port's AER still reads, but a sum over one end of the
				// link would print a clean count for the end nobody read.
				want: failVerdict, marker: `^PCIE_LINK_SOAK_FAIL: .*link ran below`, absent: aerKeys,
			},
			{
				id: caseCounterUnreadable, name: "the device's AER files are absent",
				setup: pcieSysfs(pcieEnd{"aer_dev_correctable": "", "aer_dev_nonfatal": "", "aer_dev_fatal": "",
					"current_link_width": "8\n"}),
				want: failVerdict, marker: `^PCIE_LINK_SOAK_FAIL: .*link ran below`, absent: aerKeys,
			},
			{
				id: caseCounterUnreadable, name: "the link speed reads as nothing",
				setup:  pcieSysfs(pcieEnd{"current_link_speed": "Unknown\n"}),
				during: uncorrectedRise,
				want:   failVerdict, marker: `^PCIE_LINK_SOAK_FAIL: .*uncorrectable AER`,
				absent: linkKeys,
			},
			{
				id: caseTelemetryMissing, name: "no sysfs view of the device",
				env:    map[string]string{"BURNIN_SYSFS_ROOT": "{dir}/nowhere"},
				during: fatalXidAfterCopy(),
				want:   failVerdict, absent: append(append([]string{}, aerKeys...), linkKeys...),
			},
			{
				id: caseTelemetryMissing, name: "no kernel log to watch",
				env:    map[string]string{"BURNIN_KMSG_PATH": "{dir}/absent-kmsg"},
				setup:  healthy,
				during: uncorrectedRise,
				want:   failVerdict, absent: []string{"xid_count", "xid_fatal_count"},
			},
		},
	}, measurands...)
}
