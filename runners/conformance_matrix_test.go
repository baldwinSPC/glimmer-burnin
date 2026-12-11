// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package runners

import (
	"os"
	"strings"
	"testing"
	"time"

	"github.com/baldwinSPC/glimmer-burnin/pkg/runner"
)

// conformanceMatrix is every runner's row. See conformance_test.go for what
// the four dispositions mean and conformance_exec_test.go for how an executed
// case is judged.
//
// A NEW RUNNER NEEDS A ROW HERE, and CI fails until it has one. For a Go
// runner, start with what can be executed against fakes; for a C++/CUDA/HIP
// runner, name the host-side *_test.cc that covers a decision and declare the
// rest a gap until #771's simulated devices exist.
var conformanceMatrix = map[string]conformance{
	// ---------------------------------------------------------------- Go ---

	"dcgm-diag": {
		measurands: []string{"tests_run", "tests_failed", "tests_warned", "tests_not_run", "tests_skipped",
			"gpu_temp_c", "last_xid_code", "pcie_replay_count", "ecc_sbe_total", "ecc_dbe_total", "rows_remapped"},
		exec: []execCase{
			{
				id: caseToolNotFound, name: "no dcgmi on PATH",
				env:    dcgmEnv(""),
				want:   runner.VerdictError,
				marker: `^DCGM_DIAG_ERROR: `,
			},
			{
				id: caseNoDevice, name: "DCGM discovers no GPU",
				env:    dcgmEnv("{bin}/dcgmi"),
				setup:  fakeDcgmi("0 GPUs found.", "/bin/echo", ""),
				want:   runner.VerdictSkip,
				marker: `^DCGM_DIAG_SKIP: `,
			},
			{
				id: caseTelemetryMissing, name: "field sampling unavailable, diagnostic passes",
				env:   dcgmEnv("{bin}/dcgmi"),
				setup: fakeDcgmi("1 GPU found.", "exit 1", "exec /bin/cat {dir}/diag.json"),
				want:  runner.VerdictPass,
				// The diagnostic passed and was read; the sampled counters were
				// not, so they are omitted rather than reported as quiet.
				absent: []string{"gpu_temp_c", "last_xid_code", "pcie_replay_count", "ecc_sbe_total",
					"ecc_dbe_total", "rows_remapped"},
			},
			{
				id: caseTruncatedOutput, name: "diagnostic JSON cut off mid-document",
				env:    dcgmEnv("{bin}/dcgmi"),
				setup:  fakeDcgmi("1 GPU found.", "exit 1", `/usr/bin/head -c 120 {dir}/diag.json`),
				want:   runner.VerdictError,
				marker: `^DCGM_DIAG_ERROR: `,
			},
			{
				id: caseTimeout, name: "diagnostic never returns",
				env:    withEnv(dcgmEnv("{bin}/dcgmi"), "BURNIN_DURATION_SECONDS", "3"),
				setup:  fakeDcgmi("1 GPU found.", "exit 1", "exec /bin/sleep 30"),
				want:   runner.VerdictError,
				marker: `^DCGM_DIAG_ERROR: `,
			},
			{
				id: caseSIGTERM, name: "SIGTERM while the diagnostic runs",
				env:    dcgmEnv("{bin}/dcgmi"),
				setup:  fakeDcgmi("1 GPU found.", "exit 1", "exec /bin/sleep 30"),
				during: signalAfter(1500*time.Millisecond, sigterm),
				want:   runner.VerdictError,
			},
		},
		delegated: map[caseID][]string{
			caseCounterUnreadable: {
				"dcgm-diag/fields_test.go:TestParseDmonSample_NotAvailableIsNotZero",
				"dcgm-diag/fields_test.go:TestSampler_CounterResetIsUnmeasurableNotZero",
			},
			caseFaultMidWindow: {"dcgm-diag/verdict_test.go:TestVerdict_FailedSubtestIsFailNotError"},
		},
		gaps: map[caseID]string{
			caseFewerDevices: "reads no device budget (BURNIN_RESOURCE_LIMITS is ignored), so a node DCGM sees " +
				"one GPU short of its allocation is diagnosed on the survivors; follow-up",
		},
	},

	"disk-io": {
		measurands: []string{"writeBandwidthMBs", "readBandwidthMBs", "ioLatencyUs", "p99LatencyUs", "ioErrors",
			"randReadIops", "randReadP99LatencyUs"},
		exec: []execCase{
			{
				id: caseNoDevice, name: "no declared path to measure",
				env:    map[string]string{"BURNIN_DURATION_SECONDS": "5"},
				want:   runner.VerdictSkip,
				marker: `^DISK_IO_SKIP: `,
			},
		},
		delegated: map[caseID][]string{
			caseCounterUnreadable: {
				"disk-io/safety_test.go:TestATargetTheRunnerCannotCreateIsAnErrorAndNotAFailedDisk",
				"disk-io/randread_test.go:TestAnUnopenableFileHasNotReachedTheDevice",
			},
			caseTruncatedOutput: {"disk-io/safety_test.go:TestAReadThatNeverReachedTheDeviceIsAnErrorNotAFailedDisk"},
			caseTimeout:         {"disk-io/passes_test.go:TestTheDeadlineStopsAWriteShortRatherThanOverrunning"},
		},
		notApplicable: map[caseID]string{
			caseFewerDevices:     "measures one declared path, not a set of devices",
			caseTelemetryMissing: "reads no telemetry; its own I/O is the measurement",
			caseToolNotFound:     "drives no external tool",
		},
		gaps: map[caseID]string{
			caseFaultMidWindow: "an I/O error mid-pass needs a faulting block device; " + needsDeviceSimulation,
			caseSIGTERM: "a real pass needs a filesystem with O_DIRECT, which a CI scratch dir may not be; " +
				"no SIGTERM handling exists to test",
		},
	},

	"fabric-soak": {
		measurands: []string{"meanBandwidthGbps", "minBandwidthGbps", "p1BandwidthGbps", "peakBandwidthGbps",
			"soakIterations", "soakFailedIterations", "linkErrorEvents"},
		exec: []execCase{
			{
				id: caseNoDevice, name: "not half of a Pair",
				env:    map[string]string{"BURNIN_DURATION_SECONDS": "10"},
				want:   runner.VerdictSkip,
				marker: `^FABRIC_SOAK_SKIP: `,
			},
			{
				// FABRIC_SOAK_SYSFS redirects only the counter reads; port
				// discovery always reads the host's /sys/class/infiniband.
				id: caseNoDevice, name: "client with no RDMA device",
				env: map[string]string{"BURNIN_ROLE": "client", "BURNIN_PEER_HOST": "127.0.0.1",
					"BURNIN_DURATION_SECONDS": "10", "FABRIC_SOAK_WINDOW_SECONDS": "2"},
				requireAbsent: []string{"/sys/class/infiniband/*"},
				want:          runner.VerdictSkip,
				marker:        `^FABRIC_SOAK_SKIP: `,
				knownViolation: "discoverPorts' errNoRDMA (documented as the SKIP condition) is reported as " +
					"exit 3 \"enumerating RDMA devices\"; ib-write-bw, sharing the same rdma.go, skips",
			},
		},
		delegated: map[caseID][]string{
			caseCounterUnreadable: {
				"fabric-soak/soak_test.go:TestAnUnreadableCounterIsOmittedNotZero",
				"fabric-soak/metricnames_test.go:TestAnUnreadableCounterIsDeclaredRatherThanReportedAsZero",
			},
			caseTelemetryMissing: {"fabric-soak/metricnames_test.go:TestAnUnreadableCounterIsDeclaredRatherThanReportedAsZero"},
			caseFaultMidWindow:   {"fabric-soak/soak_test.go:TestAFailedWindowIsCountedAndNotAveragedIn"},
			caseTruncatedOutput: {
				"fabric-soak/soak_test.go:TestNoCompletedWindowIsNotZeroBandwidth",
				"fabric-soak/connectrace_test.go:TestEveryWindowRefusedLeavesNothingMeasured",
			},
			caseTimeout: {"fabric-soak/rendezvous_test.go:TestAwaitPeer_TimesOutIfNoRealPeerEverConnects"},
		},
		notApplicable: map[caseID]string{
			caseFewerDevices: "soaks the one port that reaches the peer; there is no device budget",
		},
		gaps: map[caseID]string{
			caseToolNotFound: "ib_write_bw is first exec'd after the Pair rendezvous and an RDMA port; " + needsDeviceSimulation,
			caseSIGTERM:      "the soak window opens only with an RDMA port and a peer; " + needsDeviceSimulation,
		},
	},

	"fingerprint-probe": {
		measurands: []string{"acceleratorCount", "nvmeCount"},
		exec: []execCase{
			{
				id: caseNoDevice, name: "host sysfs not mounted",
				env:    map[string]string{"FINGERPRINT_PROBE_SYSFS": "{dir}/absent"},
				want:   runner.VerdictSkip,
				marker: `^FINGERPRINT_PROBE_SKIP: `,
			},
			{
				id: caseCounterUnreadable, name: "sysfs mounted but bus/pci unreadable",
				env:   map[string]string{"FINGERPRINT_PROBE_SYSFS": "{dir}/sys"},
				setup: func(t *testing.T, c *caseDirs) { c.mkdir(t, "sys") },
				want:  runner.VerdictPass,
				// The run looked at a tree with no bus/pci/devices at all —
				// "could not look", not "a CPU-only node" — and must not
				// count zero devices from it.
				absent:         []string{"acceleratorCount", "nvmeCount"},
				knownViolation: "a mounted sysfs with no readable bus/pci reports acceleratorCount=0 and nvmeCount=0",
			},
		},
		delegated: map[caseID][]string{
			caseTelemetryMissing: {"fingerprint-probe/host_test.go:TestAnUnreadableNUMANodeOmitsTheMemoryTotal"},
			caseTruncatedOutput:  {"fingerprint-probe/host_test.go:TestPartialCapacityDataIsOmitted"},
		},
		notApplicable: map[caseID]string{
			caseFewerDevices:   "reports what it finds; a device budget is enforced by a threshold on acceleratorCount",
			caseToolNotFound:   "drives no external tool; reads sysfs only",
			caseFaultMidWindow: "a single read with no window",
			caseTimeout:        "a single sysfs read with no external process to wait on",
			caseSIGTERM:        "a single sysfs read with no window to interrupt",
		},
	},

	"gpudirect-rdma": {
		measurands: []string{"bw_average", "t_avg_usec"},
		exec: []execCase{
			{
				id: caseNoDevice, name: "not half of a Pair",
				env:    map[string]string{"BURNIN_DURATION_SECONDS": "10"},
				want:   runner.VerdictSkip,
				marker: `^GPUDIRECT_RDMA_SKIP: `,
			},
			{
				id: caseNoDevice, name: "client with no accelerator",
				env: map[string]string{"BURNIN_ROLE": "client", "BURNIN_PEER_HOST": "127.0.0.1",
					"BURNIN_DURATION_SECONDS": "10"},
				requireAbsent: []string{"/proc/driver/nvidia/gpus/*", "/dev/nvidia[0-9]*"},
				want:          runner.VerdictSkip,
				marker:        `^GPUDIRECT_RDMA_SKIP: `,
			},
		},
		delegated: map[caseID][]string{
			caseTruncatedOutput: {"ib-write-bw/perftest_test.go:TestParseBandwidthWithNoTable"},
			caseFewerDevices:    {"ib-write-bw/rdma_test.go:TestSelectPortRefusesWhenNothingIsActive"},
		},
		gaps: map[caseID]string{
			caseTelemetryMissing:  "reads no telemetry beyond perftest's own report; " + needsDeviceSimulation,
			caseCounterUnreadable: needsDeviceSimulation,
			caseToolNotFound:      "perftest is first exec'd after a GPU, an RDMA port and a peer are found; " + needsDeviceSimulation,
			caseFaultMidWindow:    needsDeviceSimulation,
			caseTimeout:           needsDeviceSimulation,
			caseSIGTERM:           needsDeviceSimulation,
		},
	},

	"host-health": {
		measurands: []string{"xid_count", "kernel_hw_errors", "kernel_fatal_errors", "ecc_errors",
			"retired_pages_total", "remapped_rows_uncorrectable"},
		exec: []execCase{
			{
				id: caseTelemetryMissing, name: "no kernel log readable",
				env:  hostHealthEnv("{dir}/absent-kmsg", "{dir}/absent-smi"),
				want: runner.VerdictError,
				// It never skips; an unread node is unjudged.
				marker: `^HOST_HEALTH_`,
				absent: []string{"xid_count"},
			},
			{
				id: caseToolNotFound, name: "no nvidia-smi, empty sysfs",
				env:    hostHealthEnv("{dir}/kmsg", "{dir}/absent-smi"),
				setup:  emptyKmsg,
				want:   runner.VerdictPass,
				values: map[string]string{"nvml_status": "absent", "xid_count": "0"},
				absent: []string{"ecc_errors", "retired_pages_total", "remapped_rows_uncorrectable"},
			},
			{
				id: caseNoDevice, name: "nvidia-smi lists no GPU",
				env: hostHealthEnv("{dir}/kmsg", "{bin}/nvidia-smi"),
				setup: func(t *testing.T, c *caseDirs) {
					emptyKmsg(t, c)
					c.script(t, "nvidia-smi", "exit 0")
				},
				want:   runner.VerdictPass,
				values: map[string]string{"nvml_status": "noDevices"},
				absent: []string{"ecc_errors"},
			},
			{
				id: caseTruncatedOutput, name: "nvidia-smi output cut off mid-row",
				env: hostHealthEnv("{dir}/kmsg", "{bin}/nvidia-smi"),
				setup: func(t *testing.T, c *caseDirs) {
					emptyKmsg(t, c)
					c.script(t, "nvidia-smi", `/bin/echo "0, NVIDIA GB10, 5"`+"\n"+`/bin/echo "1, NVID"`)
				},
				want:   runner.VerdictPass,
				values: map[string]string{"nvml_status": "error"},
				absent: []string{"ecc_errors", "retired_pages_total", "remapped_rows_uncorrectable"},
			},
			{
				id: caseFaultMidWindow, name: "Xid logged during the observation window",
				env:   withEnv(hostHealthEnv("{dir}/kmsg", "{dir}/absent-smi"), "BURNIN_DURATION_SECONDS", "3"),
				setup: emptyKmsg,
				during: func(c *caseDirs, _ *os.Process) {
					time.Sleep(time.Second)
					appendLine(c.dir+"/kmsg", "4,1234,5678,-;NVRM: Xid (PCI:0000:01:00): 79, pid=1, GPU has fallen off the bus.")
				},
				want:   runner.VerdictFail,
				marker: `^HOST_HEALTH_FAULT`,
				values: map[string]string{"xid_count": "1"},
			},
			{
				id: caseSIGTERM, name: "SIGTERM during the observation window",
				env:    withEnv(hostHealthEnv("{dir}/kmsg", "{dir}/absent-smi"), "BURNIN_DURATION_SECONDS", "10"),
				setup:  emptyKmsg,
				during: signalAfter(1500*time.Millisecond, sigterm),
				want:   runner.VerdictError,
			},
		},
		delegated: map[caseID][]string{
			caseCounterUnreadable: {
				"host-health/main_test.go:TestRunUnreadableNodeIsError",
				"host-health/amd_test.go:TestACounterThatCouldNotBeReadIsOmittedAndExplained",
				"host-health/kernlog_test.go:TestWindowScanFailureOmitsTheCounterRatherThanZeroingIt",
			},
			caseFewerDevices: {"host-health/nvidia_test.go:TestSumRequiresEveryGPU"},
			// nvidia-smi's own timeout is 8s per probe; executing it would add
			// ~17s to every CI run for a branch the probe test pins exactly.
			caseTimeout: {"host-health/main_test.go:TestSleepWindowRespectsTheRunnerDeadline"},
		},
	},

	"ib-write-bw": {
		measurands: []string{"bw_average", "latency_us", "latency_p99_us", "msg_rate_mpps"},
		exec: []execCase{
			{
				id: caseNoDevice, name: "not half of a Pair",
				env:    map[string]string{"BURNIN_DURATION_SECONDS": "10"},
				want:   runner.VerdictSkip,
				marker: `^IB_WRITE_BW_SKIP: `,
			},
			{
				id: caseNoDevice, name: "client with no RDMA device",
				env: map[string]string{"BURNIN_ROLE": "client", "BURNIN_PEER_HOST": "127.0.0.1",
					"BURNIN_DURATION_SECONDS": "10"},
				requireAbsent: []string{"/sys/class/infiniband/*"},
				want:          runner.VerdictSkip,
				marker:        `^IB_WRITE_BW_SKIP: `,
			},
		},
		delegated: map[caseID][]string{
			caseFewerDevices: {
				"ib-write-bw/rdma_test.go:TestSelectPortRefusesWhenNothingIsActive",
				"ib-write-bw/rdma_test.go:TestSelectPortWithNoDevicesIsSkip",
			},
			caseTruncatedOutput: {
				"ib-write-bw/perftest_test.go:TestParseBandwidthWithNoTable",
				"ib-write-bw/perftest_test.go:TestParseLatencyWithoutPercentileColumns",
			},
		},
		notApplicable: map[caseID]string{
			caseTelemetryMissing:  "reads no telemetry beyond perftest's own report",
			caseCounterUnreadable: "reads no counters; bandwidth and latency come from perftest's table",
		},
		gaps: map[caseID]string{
			caseToolNotFound:   "perftest is first exec'd after an RDMA port and a peer are found; " + needsDeviceSimulation,
			caseFaultMidWindow: needsDeviceSimulation,
			caseTimeout:        needsDeviceSimulation,
			caseSIGTERM:        needsDeviceSimulation,
		},
	},

	"memory-retention": {
		measurands: []string{"retention_bit_flips", "retention_bytes_flipped", "retention_patterns_completed"},
		exec: []execCase{
			{
				id: caseTelemetryMissing, name: "malformed configuration",
				env:    map[string]string{"BURNIN_DURATION_SECONDS": "5", "BURNIN_RETENTION_MB": "lots"},
				want:   runner.VerdictError,
				marker: `^MEMORY_RETENTION_ERROR: `,
			},
			{
				id: caseTelemetryMissing, name: "no /proc/meminfo to size from",
				env:           map[string]string{"BURNIN_DURATION_SECONDS": "5"},
				requireAbsent: []string{"/proc/meminfo"},
				want:          runner.VerdictError,
				marker:        `^MEMORY_RETENTION_ERROR: `,
			},
		},
		delegated: map[caseID][]string{
			caseCounterUnreadable: {
				"memory-retention/main_test.go:TestExecuteErrorsWhenMeminfoIsUnreadable",
				"memory-retention/sysinfo_test.go:TestReadSysInfoNoTotalIsAnError",
			},
			caseNoDevice:       {"memory-retention/main_test.go:TestExecuteSkipsATooSmallMachine"},
			caseFaultMidWindow: {"memory-retention/pattern_test.go:TestRunTestDetectsARealFlipDuringTheHold"},
			caseSIGTERM: {
				"memory-retention/pattern_test.go:TestRunTestStopsDuringTheHoldOfTheSecondPattern",
				"memory-retention/pattern_test.go:TestDecideErrorsOnInterruptionWithNothingFoundYet",
			},
			caseTimeout: {"memory-retention/pattern_test.go:TestRunTestStopsBeforeTheFirstPatternReportsNothingCompleted"},
		},
		notApplicable: map[caseID]string{
			caseFewerDevices:    "tests one memory region sized from the cgroup and meminfo",
			caseToolNotFound:    "drives no external tool; the pattern loop is in-process",
			caseTruncatedOutput: "parses no tool output",
		},
	},

	"memory-stress": {
		measurands: []string{"hardware_incidents", "miscompares", "sdc_count", "read_bandwidth_mbs",
			"write_bandwidth_mbs", "memory_covered_pct"},
		exec: []execCase{
			{
				// Host-independent by construction: without /proc/meminfo the
				// run cannot be sized, and with it stressapptest is not on PATH.
				// Both are Error, and neither may report memory health.
				id: caseToolNotFound, name: "stressapptest not on PATH",
				env: map[string]string{"BURNIN_DURATION_SECONDS": "5", "BURNIN_MEMORY_MB": "64",
					"BURNIN_STRESSAPPTEST_BIN": "{bin}/stressapptest"},
				want:   runner.VerdictError,
				marker: `^STRESSAPPTEST_ERROR: `,
			},
		},
		delegated: map[caseID][]string{
			caseTelemetryMissing:  {"memory-stress/memory_test.go:TestReadSysInfoWithoutMeminfoIsAnError"},
			caseCounterUnreadable: {"memory-stress/sat_test.go:TestNoPassWithoutCompletionSummary"},
			caseNoDevice:          {"memory-stress/main_test.go:TestExecuteSkipsAnUnsizableNode"},
			caseFaultMidWindow:    {"memory-stress/sat_test.go:TestParseHardwareFailure"},
			caseTruncatedOutput:   {"memory-stress/sat_test.go:TestIncompleteRunIsError"},
			caseTimeout:           {"memory-stress/main_test.go:TestExecuteKillsAWedgedRunAndReportsError"},
			caseSIGTERM:           {"memory-stress/sat_test.go:TestInterruptionWithoutEvidenceIsError"},
		},
		notApplicable: map[caseID]string{
			caseFewerDevices: "tests one memory region sized from the cgroup and meminfo",
		},
	},

	"nccl": {
		measurands: []string{"busbw", "algbw", "latency_us", "wrong_count"},
		exec: []execCase{
			{
				id: caseNoDevice, name: "node scope with no accelerator",
				env:           map[string]string{"BURNIN_DURATION_SECONDS": "10"},
				requireAbsent: []string{"/proc/driver/nvidia/gpus/*"},
				want:          runner.VerdictSkip,
				marker:        `^NCCL_SKIP: `,
			},
			{
				id: caseNoDevice, name: "Pair client with no accelerator",
				env: map[string]string{"BURNIN_ROLE": "client", "BURNIN_PEER_HOST": "127.0.0.1",
					"BURNIN_DURATION_SECONDS": "10"},
				requireAbsent: []string{"/proc/driver/nvidia/gpus/*"},
				want:          runner.VerdictSkip,
				marker:        `^NCCL_SKIP: `,
			},
		},
		delegated: map[caseID][]string{
			caseFewerDevices:      {"nccl/nodescope_test.go:TestNodeScopeDecisionIsPositiveNotAbsence"},
			caseCounterUnreadable: {"nccl/results_test.go:TestMiscompareCountIsNotInventedWhenAbsent"},
			caseFaultMidWindow:    {"nccl/metricnames_test.go:TestMiscompareIsFail"},
			caseTruncatedOutput: {
				"nccl/results_test.go:TestParseSweepRejectsEmptyOutput",
				"nccl/results_test.go:TestParseSweepRejectsAMalformedRow",
			},
		},
		notApplicable: map[caseID]string{
			caseTelemetryMissing: "reads no telemetry beyond the harness's own report",
		},
		gaps: map[caseID]string{
			caseToolNotFound: "the harness is first exec'd after a GPU is found; " + needsDeviceSimulation,
			caseTimeout:      needsDeviceSimulation,
			caseSIGTERM:      needsDeviceSimulation,
		},
	},

	"tcp-baseline": {
		measurands: []string{"tcpThroughputGbps", "tcpRetransmits", "tcpRttUs"},
		exec: []execCase{
			{
				id: caseNoDevice, name: "not half of a Pair",
				env:    map[string]string{"BURNIN_DURATION_SECONDS": "5"},
				want:   runner.VerdictSkip,
				marker: `^TCP_BASELINE_SKIP: `,
			},
			{
				id: caseToolNotFound, name: "iperf3 not on PATH",
				env: map[string]string{"BURNIN_ROLE": "client", "BURNIN_PEER_HOST": "127.0.0.1",
					"BURNIN_DURATION_SECONDS": "5"},
				want:   runner.VerdictError,
				marker: `^TCP_BASELINE_ERROR: `,
			},
		},
		delegated: map[caseID][]string{
			caseFewerDevices:      {"tcp-baseline/mgmtguard_test.go:TestASingleNICNodeSkipsAndIsNotCondemned"},
			caseTelemetryMissing:  {"tcp-baseline/mgmtguard_test.go:TestTheGuardFailsClosedWhenItCannotTell"},
			caseCounterUnreadable: {"tcp-baseline/main_test.go:TestAMissingRTTIsOmittedAndNotReportedAsZero"},
			caseTruncatedOutput:   {"tcp-baseline/main_test.go:TestOutputThatIsNotIperfJSONIsRefused"},
			caseTimeout:           {"tcp-baseline/main_test.go:TestWaitingGivesUpEventuallyRatherThanHanging"},
		},
		notApplicable: map[caseID]string{
			caseFaultMidWindow: "a TCP stream has no kernel-fault channel; iperf3's own error is covered by " +
				"TestIperfsOwnErrorIsNotEvidenceAboutACable",
		},
		gaps: map[caseID]string{
			caseSIGTERM: "the measurement window opens only after the Pair guard handshake with a live peer",
		},
	},

	"xpu-diag": {
		measurands: []string{"tests_run", "tests_passed", "tests_failed", "tests_incomplete"},
		exec: []execCase{
			{
				id: caseToolNotFound, name: "no xpu-smi",
				env:    map[string]string{"BURNIN_XPU_SMI_BIN": "{bin}/xpu-smi", "BURNIN_DURATION_SECONDS": "30"},
				want:   runner.VerdictError,
				marker: `^XPU_DIAG_ERROR: `,
			},
			{
				id: caseTruncatedOutput, name: "diag JSON cut off mid-document",
				env: map[string]string{"BURNIN_XPU_SMI_BIN": "{bin}/xpu-smi", "BURNIN_DURATION_SECONDS": "30"},
				setup: func(t *testing.T, c *caseDirs) {
					c.script(t, "xpu-smi", `/bin/echo '{"level": 1, "component_list": [{"component_type": 1, "fini'`)
				},
				want:           runner.VerdictError,
				marker:         `^XPU_DIAG_ERROR: `,
				knownViolation: "an unparseable document still prints tests_run=0, tests_failed=0 … as if counted",
			},
			{
				id: caseFaultMidWindow, name: "a component reports FAIL",
				env: map[string]string{"BURNIN_XPU_SMI_BIN": "{bin}/xpu-smi", "BURNIN_DURATION_SECONDS": "30"},
				setup: func(t *testing.T, c *caseDirs) {
					c.script(t, "xpu-smi", `/bin/echo '{"level": 1, "component_list": [`+
						`{"component_type": 1, "finished": true, "result": 1}, `+
						`{"component_type": 2, "finished": true, "result": 2, "message": "memory error"}]}'`)
				},
				want:   runner.VerdictFail,
				values: map[string]string{"tests_failed": "1", "tests_run": "2"},
			},
			{
				id: caseTimeout, name: "xpu-smi never returns",
				env: map[string]string{"BURNIN_XPU_SMI_BIN": "{bin}/xpu-smi", "BURNIN_DURATION_SECONDS": "2"},
				setup: func(t *testing.T, c *caseDirs) {
					c.script(t, "xpu-smi", "exec /bin/sleep 30")
				},
				want:   runner.VerdictError,
				marker: `^XPU_DIAG_ERROR: `,
			},
			{
				id: caseSIGTERM, name: "SIGTERM while xpu-smi runs",
				env: map[string]string{"BURNIN_XPU_SMI_BIN": "{bin}/xpu-smi", "BURNIN_DURATION_SECONDS": "30"},
				setup: func(t *testing.T, c *caseDirs) {
					c.script(t, "xpu-smi", "exec /bin/sleep 30")
				},
				during: signalAfter(1500*time.Millisecond, sigterm),
				want:   runner.VerdictError,
			},
		},
		delegated: map[caseID][]string{
			caseCounterUnreadable: {"xpu-diag/decide_test.go:TestDecideFinishedButUnknownResultIsError"},
		},
		notApplicable: map[caseID]string{
			caseFewerDevices:     "diagnoses the one device BURNIN_XPU_DEVICE_ID names",
			caseTelemetryMissing: "samples no telemetry; xpu-smi's JSON is the whole result",
		},
		gaps: map[caseID]string{
			caseNoDevice: "never skips: a node with no Intel device surfaces as an xpu-smi error, and no " +
				"captured no-device document exists to drive it; " + needsDeviceSimulation,
		},
	},

	// ---------------------------------------------------- C++ / CUDA / HIP ---
	//
	// None of these can be built on a CI host, so nothing here is executed.
	// What the host-side harness (runners/cxxtests_test.go) covers is named;
	// the rest waits on simulated devices (#771).

	"clockprobe": cxxRow(map[caseID][]string{
		caseFewerDevices: {"gpu-burn/device_fold_test.cc"},
	}),
	"clockprobe-rocm": cxxRow(map[caseID][]string{
		caseFewerDevices:      {"gpu-burn/device_fold_test.cc"},
		caseCounterUnreadable: {"clockprobe-rocm/sysfs_clocks_test.cc"},
	}),
	"compute-smoke": cxxRow(map[caseID][]string{
		caseFewerDevices: {"gpu-burn/device_fold_test.cc"},
		caseNoDevice:     {"compute-smoke/arch_match_test.cc"},
	}),
	"compute-smoke-rocm": cxxRow(map[caseID][]string{
		caseFewerDevices: {"gpu-burn/device_fold_test.cc"},
		caseNoDevice:     {"compute-smoke-rocm/gfx_gate_test.cc"},
	}),
	"cpu-bench": cxxRow(nil),
	"gemm-sweep": cxxRow(map[caseID][]string{
		caseFewerDevices:      {"gpu-burn/device_fold_test.cc"},
		caseCounterUnreadable: {"gemm-sweep/precision_test.cc:testAnUnreadableCapabilityRefusesRatherThanSkips"},
	}),
	"gpu-burn": cxxRow(map[caseID][]string{
		caseFewerDevices: {"gpu-burn/device_fold_test.cc"},
	}),
	"gpu-burn-rocm": cxxRow(map[caseID][]string{
		caseFewerDevices: {"gpu-burn/device_fold_test.cc"},
	}),
	"memory-bw": cxxRow(map[caseID][]string{
		caseFewerDevices:    {"gpu-burn/device_fold_test.cc"},
		caseTruncatedOutput: {"memory-bw/scan_test.cc"},
	}),
	"memory-bw-rocm": cxxRow(map[caseID][]string{
		caseFewerDevices: {"gpu-burn/device_fold_test.cc"},
	}),
	"nccl-rocm": cxxRow(nil),
	"power-swing": cxxRow(map[caseID][]string{
		caseFewerDevices: {"gpu-burn/device_fold_test.cc"},
	}),
	"thermal-soak": cxxRow(map[caseID][]string{
		caseFewerDevices: {"gpu-burn/device_fold_test.cc"},
	}),
	"thermal-soak-rocm": cxxRow(map[caseID][]string{
		caseFewerDevices: {"gpu-burn/device_fold_test.cc"},
	}),
}

// cxxRow is a C++/CUDA/HIP runner's row: what the host-side tests cover, and
// every other required case a gap until devices can be simulated.
func cxxRow(covered map[caseID][]string) conformance {
	row := conformance{delegated: covered, gaps: map[caseID]string{}}
	for _, id := range requiredCases {
		if len(covered[id]) == 0 {
			row.gaps[id] = "C++ entry logic needs a GPU to reach; " + needsDeviceSimulation
		}
	}
	return row
}

func dcgmEnv(dcgmi string) map[string]string {
	env := map[string]string{
		// Connect to an "existing" host engine, so no nv-hostengine is needed.
		"BURNIN_DCGM_HOSTENGINE_ADDRESS":      "127.0.0.1:1",
		"BURNIN_DURATION_SECONDS":             "30",
		"BURNIN_DCGM_SAMPLE_INTERVAL_SECONDS": "1",
		"BURNIN_DCGM_PRUNED_MANIFEST":         "{dir}/absent-manifest",
	}
	if dcgmi != "" {
		env["BURNIN_DCGM_BIN"] = dcgmi
	} else {
		env["BURNIN_DCGM_BIN"] = "dcgmi"
	}
	return env
}

// passingDiag is the smallest DCGM document this runner reads as a clean,
// fully executed level-1 run.
const passingDiag = `{"DCGM Diagnostic": {"test_categories": [{"category": "Deployment", "tests": [` +
	`{"name": "software", "results": [{"entity_group": "GPU", "entity_group_id": 1, "entity_id": 0, ` +
	`"status": "Pass"}], "test_summary": {"status": "Pass"}}]}]}, "entity_groups": [{"entities": ` +
	`[{"device_id": "2e12", "entity_id": 0}], "entity_group": "GPU", "entity_group_id": 1}], ` +
	`"metadata": {"Driver Version Detected": "580.82.09", "version": "4.2.3"}}`

// fakeDcgmi writes a dcgmi that answers discovery with a fixed banner and runs
// the given shell for dmon and diag. "{dir}" in a body is the case directory.
func fakeDcgmi(discovery, dmon, diag string) func(*testing.T, *caseDirs) {
	return func(t *testing.T, c *caseDirs) {
		c.file(t, "diag.json", passingDiag)
		r := strings.NewReplacer("{dir}", c.dir)
		if diag == "" {
			diag = "exit 1"
		}
		c.script(t, "dcgmi", `case "$1" in
discovery) /bin/echo "`+discovery+`" ;;
dmon) `+r.Replace(dmon)+` ;;
diag) `+r.Replace(diag)+` ;;
*) exit 1 ;;
esac`)
	}
}

func hostHealthEnv(kmsg, smi string) map[string]string {
	return map[string]string{
		"BURNIN_DURATION_SECONDS": "1",
		"BURNIN_KMSG_PATH":        kmsg,
		"BURNIN_KERN_LOG_PATHS":   "{dir}/absent-kern.log",
		"BURNIN_SYSFS_ROOT":       "{dir}/sys",
		"BURNIN_NVIDIA_SMI":       smi,
	}
}

func emptyKmsg(t *testing.T, c *caseDirs) {
	c.file(t, "kmsg", "")
	c.mkdir(t, "sys")
}

func appendLine(path, line string) {
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		return
	}
	defer f.Close()
	_, _ = f.WriteString(line + "\n")
}

func withEnv(env map[string]string, k, v string) map[string]string {
	out := make(map[string]string, len(env)+1)
	for key, val := range env {
		out[key] = val
	}
	out[k] = v
	return out
}
