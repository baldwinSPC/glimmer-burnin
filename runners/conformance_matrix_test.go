// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package runners

import (
	"encoding/json"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/baldwinSPC/glimmer-burnin/pkg/nodeagent"
	"github.com/baldwinSPC/glimmer-burnin/pkg/runner"
)

// conformanceMatrix is every runner's row. See conformance_test.go for what
// the four dispositions mean and conformance_exec_test.go for how an executed
// case is judged.
//
// A NEW RUNNER NEEDS A ROW HERE, and CI fails until it has one. For a Go
// runner, start with what can be executed against fakes; for a C++/CUDA/HIP
// runner, name the host-side *_test.cc that covers a decision and register the
// runner with the host harness (hostharness_test.go), which closes the rest.
var conformanceMatrix = map[string]conformance{
	// ---------------------------------------------------------------- Go ---

	"cpu-soak": {
		// cpuSoakWorkers is NOT a measurand: it is the affinity mask's size,
		// printed before the soak starts.
		measurands: []string{"miscompares", "cpuSoakThroughputFloorPct", "cpuSoakWindows", "elapsedS"},
		exec: []execCase{
			{
				id: caseSIGTERM, name: "SIGTERM mid-soak",
				env:    map[string]string{"BURNIN_DURATION_SECONDS": "30", "CPU_SOAK_WINDOW_SECONDS": "1"},
				during: signalAfter(1500*time.Millisecond, sigterm),
				want:   runner.VerdictError,
			},
		},
		delegated: map[caseID][]string{
			caseFaultMidWindow: {"cpu-soak/kernel_test.go:TestSoakCatchesACoreThatGoesWrong"},
			caseTimeout:        {"cpu-soak/kernel_test.go:TestSoakTimesCompleteWindowsAndCountsWork"},
		},
		notApplicable: map[caseID]string{
			caseNoDevice:          "every node has a CPU; an empty affinity mask is an Error, never a skip",
			caseFewerDevices:      "one worker per CPU in the pod's affinity mask; there is no device budget",
			caseTelemetryMissing:  "reads no telemetry; its own kernel's answers and timings are the measurement",
			caseCounterUnreadable: "reads no counters; miscompares are counted in-process",
			caseToolNotFound:      "drives no external tool; the kernel is in-process",
			caseTruncatedOutput:   "parses no tool output",
		},
	},

	"disk-soak": {
		measurands: []string{"diskSoakWriteFloorMBs", "diskSoakReadFloorMBs", "diskSoakPasses", "ioErrors",
			"diskSoakVerifyErrors"},
		exec: []execCase{
			{
				id: caseNoDevice, name: "no declared path to soak",
				env:    map[string]string{"BURNIN_DURATION_SECONDS": "5"},
				want:   runner.VerdictSkip,
				marker: `^DISK_SOAK_SKIP: `,
			},
			{
				// diskIoPath is printed once every refusal has passed, just
				// before the first pass; the signal waits for the soak file.
				// O_DIRECT is Linux's, so elsewhere the runner skips first.
				id: caseSIGTERM, name: "SIGTERM while the write-and-verify passes run",
				env: map[string]string{"DISK_SOAK_PATH": "{dir}", "DISK_SOAK_SIZE_MB": "64",
					"BURNIN_DURATION_SECONDS": "60"},
				onlyGOOS: "linux",
				during:   sigtermWhenFile(".burnin-disk-soak.tmp", time.Second, 30*time.Second),
				want:     runner.VerdictError,
				marker:   `^diskIoPath=`,
			},
		},
		delegated: map[caseID][]string{
			caseCounterUnreadable: {"disk-soak/passes_test.go:TestSoakRefusesAFileItDidNotCreate"},
			caseFaultMidWindow:    {"disk-soak/passes_test.go:TestSoakCatchesStaleAndCorruptBlocks"},
			caseTruncatedOutput:   {"disk-soak/passes_test.go:TestACutPassIsNotCounted"},
			caseTimeout:           {"disk-soak/passes_test.go:TestSoakRunsCompletePassesUntilTheDeadline"},
		},
		notApplicable: map[caseID]string{
			caseFewerDevices:     "soaks one declared path, not a set of devices",
			caseTelemetryMissing: "reads no telemetry; its own I/O is the measurement",
			caseToolNotFound:     "drives no external tool",
		},
	},

	"fabric-bw": {
		measurands: []string{"fabric_bandwidth_gbps", "fabric_latency_us", "fabricErrorDelta"},
		exec: []execCase{
			{
				id: caseNoDevice, name: "not half of a Pair",
				env:    map[string]string{"BURNIN_DURATION_SECONDS": "10"},
				want:   runner.VerdictSkip,
				marker: `^FABRIC_BW_SKIP: `,
			},
			{
				// fi_getinfo's ENODATA: libfabric found no provider on this
				// node. That is an Error (the link is unjudged), not a Skip.
				id: caseNoDevice, name: "fi_info finds no provider",
				env: map[string]string{"BURNIN_ROLE": "client", "BURNIN_PEER_HOST": "127.0.0.1",
					"BURNIN_DURATION_SECONDS": "10"},
				setup: func(t *testing.T, c *caseDirs) {
					c.script(t, "fi_info", `/bin/echo "fi_getinfo: -61 (No data available)"`+"\nexit 1")
				},
				want:   runner.VerdictError,
				marker: `^FABRIC_BW_ERROR: `,
			},
			{
				// A provider list nobody can read is no provider at all, and
				// what fi_info said is echoed into the reason — so the fake
				// says something hostile and the echo must stay on its line.
				id: caseTruncatedOutput, name: "fi_info prints no provider list",
				env: map[string]string{"BURNIN_ROLE": "client", "BURNIN_PEER_HOST": "127.0.0.1",
					"BURNIN_DURATION_SECONDS": "10"},
				setup: func(t *testing.T, c *caseDirs) {
					c.file(t, "fi_info.out", "fi_info: provider table follows"+canary)
					c.script(t, "fi_info", "/bin/cat "+c.dir+"/fi_info.out")
				},
				want:   runner.VerdictError,
				marker: `^FABRIC_BW_ERROR: `,
			},
			{
				id: caseToolNotFound, name: "fi_info not on PATH",
				env: map[string]string{"BURNIN_ROLE": "client", "BURNIN_PEER_HOST": "127.0.0.1",
					"BURNIN_DURATION_SECONDS": "10"},
				want:   runner.VerdictError,
				marker: `^FABRIC_BW_ERROR: `,
			},
		},
		delegated: map[caseID][]string{
			caseTelemetryMissing: {"fabric-bw/linkstate_test.go:TestDomainLinkWithNothingUnderSysfs"},
			caseCounterUnreadable: {
				"fabric-bw/linkstate_test.go:TestUnknownNetdevSpeedIsNotAZero",
				"fabric-bw/metricnames_test.go:TestNoLinkReadingEmitsOnlyTheProvider",
			},
			caseTruncatedOutput: {
				"fabric-bw/fabtests_test.go:TestParsePerfMRRefusesTheHumanTable",
				"fabric-bw/fabtests_test.go:TestParseFiInfoDistinguishesNoDataFromNoOutput",
			},
		},
		notApplicable: map[caseID]string{
			caseFewerDevices: "tests the one fabric domain fi_info resolves; there is no device budget",
		},
	},

	"hpl-mxp": {
		measurands: []string{"hplMxpGflops", "hplMxpPeakGflops", "hplMxpScaledResidual", "hplMxpResidualFailures",
			"hplMxpSolves", "hplMxpRefinementSteps"},
		exec: []execCase{
			{
				// The device probe is the solver binary at a fixed image path;
				// without it nothing can say which accelerators are ours.
				id: caseToolNotFound, name: "no solver binary to probe devices",
				env:           map[string]string{"BURNIN_DURATION_SECONDS": "10"},
				requireAbsent: []string{"/opt/hpl-mxp/bin/hpl-mxp-solver"},
				want:          runner.VerdictError,
				marker:        `^HPL_MXP_ERROR: `,
			},
		},
		delegated: map[caseID][]string{
			caseNoDevice:        {"hpl-mxp/solver_test.go:TestParseProbe"},
			caseFewerDevices:    {"hpl-mxp/solver_test.go:TestParseProbeExpectedAcceleratorMissing"},
			caseFaultMidWindow:  {"hpl-mxp/metricnames_test.go:TestAFailedResidualReachesTheOperatorAsAFail"},
			caseTruncatedOutput: {"hpl-mxp/metricnames_test.go:TestASolverErrorReachesTheOperatorAsAnError"},
			caseTimeout: {
				"hpl-mxp/control_test.go:TestGatherWorkersNamesTheMissingRank",
				"hpl-mxp/control_test.go:TestAWorkerThatLosesRankZeroErrors",
			},
		},
		// telemetry source missing and counter unreadable: hplmxpwatch_test.go.
	},

	"hpl-mxp-rocm": {
		measurands: []string{"hplMxpGflops", "hplMxpPeakGflops", "hplMxpScaledResidual", "hplMxpResidualFailures",
			"hplMxpSolves", "powerDrawW", "gpuTempC", "meanTempUnderLoadC"},
		exec: []execCase{
			{
				id: caseNoDevice, name: "no render node",
				env:           map[string]string{"BURNIN_DURATION_SECONDS": "10"},
				requireAbsent: []string{"/dev/dri/renderD*"},
				want:          runner.VerdictError,
				marker:        `^HPL_MXP_ERROR: `,
			},
			{
				// Asked before "no render node": a node known to carry cards
				// the pod cannot see is a Fail of the node, not an Error.
				id: caseFewerDevices, name: "node known to carry accelerators, none visible",
				env:           map[string]string{"BURNIN_DURATION_SECONDS": "10", "BURNIN_EXPECTED_ACCELERATORS": "8"},
				requireAbsent: []string{"/dev/dri/renderD*"},
				want:          runner.VerdictFail,
				marker:        `^HPL_MXP_FAIL: ExpectedHardwareAbsent`,
			},
		},
		delegated: map[caseID][]string{
			caseFewerDevices: {
				"hpl-mxp-rocm/solve_test.go:TestParseBudget",
				"hpl-mxp-rocm/solve_test.go:TestExpectedAcceleratorsAreCheckedBeforeTheVisibleCountErrors",
			},
			caseCounterUnreadable: {"hpl-mxp-rocm/ras_test.go:TestRASWindowThatNeverOpensIsAnError"},
			caseFaultMidWindow: {
				"hpl-mxp-rocm/solve_test.go:TestAFailedResidualIsAFailEvenAfterACleanOrDirtyExit",
				"hpl-mxp-rocm/ras_test.go:TestRASWindowRelaysDeltasAndJudges",
			},
			caseTruncatedOutput: {"hpl-mxp-rocm/solve_test.go:TestNothingButAResidualDecidesAVerdict"},
			caseTimeout: {
				"hpl-mxp-rocm/control_test.go:TestGatherWorkersNamesTheMissingRank",
				"hpl-mxp-rocm/control_test.go:TestAWorkerThatLosesRankZeroErrors",
			},
		},
	},

	"node-cycle": {
		measurands: []string{"linkFlapsCompleted", "linkFlapFailures", "linkRetrainMaxS", "linkRetrainMeanS",
			"linkErrorsDelta"},
		exec: []execCase{
			{
				// Refused before any link is touched: a refusal judges
				// nothing about the hardware, so it is exit 3, never a skip.
				id: caseNoDevice, name: "link-flap on an interface that does not exist",
				env: map[string]string{"BURNIN_CYCLE_ACTION": "link-flap", "BURNIN_CYCLE_INTERFACE": "burninabsent0",
					"BURNIN_CYCLE_PROTECTED_IPS": "192.0.2.1"},
				want:   runner.VerdictError,
				marker: `^NODE_CYCLE_ERROR: `,
			},
			{
				// The Reset request is in flight (the BMC accepted the
				// connection and has not answered) when the pod is stopped.
				// SIGTERM cancels it, and the action is an Error that says so.
				id: caseSIGTERM, name: "SIGTERM while the power-cycle request is in flight",
				env: map[string]string{"BURNIN_CYCLE_ACTION": "power-cycle",
					"BURNIN_REDFISH_ENDPOINT": "https://{stallAddr}",
					"BURNIN_REDFISH_USERNAME": "burnin", "BURNIN_REDFISH_PASSWORD": "not-a-secret"},
				setup:  stallingListener("stallAddr"),
				during: signalAfter(1500*time.Millisecond, sigterm),
				want:   runner.VerdictError,
				marker: `^NODE_CYCLE_ERROR: `,
			},
		},
		delegated: map[caseID][]string{
			// link-flap's window needs CAP_NET_ADMIN on a real interface, so
			// its SIGTERM is driven through the same cancellation main wires
			// the signal to, against fake links.
			caseSIGTERM:         {"node-cycle/main_test.go:TestLinkFlapInterruptedMidWindowIsAnErrorWithNoMeasurand"},
			caseFewerDevices:    {"node-cycle/main_test.go:TestPowerCycleRefusesWhatItCannotDoSafely"},
			caseTruncatedOutput: {"node-cycle/main_test.go:TestPowerCycleRefusesWhatItCannotDoSafely"},
			caseFaultMidWindow:  {"node-cycle/main_test.go:TestLinkFlapThatDoesNotRetrainFails"},
			caseTimeout:         {"node-cycle/main_test.go:TestLinkFlapThatDoesNotRetrainFails"},
		},
		notApplicable: map[caseID]string{
			caseTelemetryMissing: "reads no telemetry; power-cycle and reboot report nothing from the node, " +
				"and link-flap reads only the interface's own state",
			caseToolNotFound: "drives no external tool: Redfish over HTTPS, a signal to PID 1, and the " +
				"SIOCSIFFLAGS ioctl made directly",
		},
	},

	"redfish-oob": {
		measurands: []string{"inletTempMaxC", "coolantFlowMinLpm", "leakDetectorsTriggered", "psuUnhealthy",
			"sensorsCritical", "selCriticalNew"},
		exec: []execCase{
			{
				id: caseNoDevice, name: "no BMC endpoint configured",
				env:    map[string]string{"BURNIN_DURATION_SECONDS": "5"},
				want:   runner.VerdictError,
				marker: `^REDFISH_OOB_ERROR: `,
			},
			{
				id: caseTelemetryMissing, name: "BMC unreachable",
				env: map[string]string{"BURNIN_DURATION_SECONDS": "5", "BURNIN_REDFISH_ENDPOINT": "https://127.0.0.1:1",
					"BURNIN_REDFISH_USERNAME": "burnin", "BURNIN_REDFISH_PASSWORD": "not-a-secret"},
				want:   runner.VerdictError,
				marker: `^REDFISH_OOB_ERROR: `,
			},
			{
				// A BMC that accepts the connection and then says nothing:
				// every GET is bounded, so discovery gives up and the run is
				// unjudged instead of hanging until the pod's deadline.
				id: caseTimeout, name: "BMC accepts and never answers",
				env: map[string]string{"BURNIN_DURATION_SECONDS": "5",
					"BURNIN_REDFISH_ENDPOINT": "https://{stallAddr}",
					"BURNIN_REDFISH_USERNAME": "burnin", "BURNIN_REDFISH_PASSWORD": "not-a-secret"},
				setup:  stallingListener("stallAddr"),
				want:   runner.VerdictError,
				marker: `^REDFISH_OOB_ERROR: `,
			},
			{
				// A fixture BMC serving a DMTF mockup; the signal waits until
				// it is being sampled, i.e. discovery is done and the window
				// is open.
				id: caseSIGTERM, name: "SIGTERM while the BMC is being sampled",
				env: map[string]string{"BURNIN_DURATION_SECONDS": "60", "BURNIN_REDFISH_POLL_SECONDS": "5",
					"BURNIN_REDFISH_ENDPOINT": "https://{bmcAddr}", "BURNIN_REDFISH_CA_BUNDLE": "{bmcCA}",
					"BURNIN_REDFISH_USERNAME": "burnin", "BURNIN_REDFISH_PASSWORD": "not-a-secret"},
				setup:  redfishBMC("public-liquid-cooled-server"),
				during: sigtermWhenFile(redfishWindowFile, 200*time.Millisecond, 40*time.Second),
				want:   runner.VerdictError,
			},
		},
		delegated: map[caseID][]string{
			caseCounterUnreadable: {"redfish-oob/main_test.go:TestFailedReadsAreOmittedNotNA"},
			caseTruncatedOutput:   {"redfish-oob/main_test.go:TestIncompleteDiscoveryIsAnError"},
			caseFaultMidWindow: {
				"redfish-oob/main_test.go:TestLeakDuringWindowIsReported",
				"redfish-oob/main_test.go:TestNewCriticalLogEntryIsCounted",
			},
		},
		notApplicable: map[caseID]string{
			caseFewerDevices: "reads one BMC endpoint; there is no device budget",
			caseToolNotFound: "drives no external tool; the HTTPS client is in-process",
		},
	},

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
	},

	"disk-io": {
		measurands: []string{"writeBandwidthMBs", "readBandwidthMBs", "ioLatencyUs", "p99LatencyUs", "ioErrors",
			"randReadIops", "randReadP99LatencyUs", "nvmeMediaErrorsDelta"},
		exec: []execCase{
			{
				// With no DISK_IO_PATH it measures the NVMe-backed mounts it
				// finds through /proc/self/mountinfo and /sys/block, so on a
				// host with a local NVMe namespace this is not a no-path run.
				id: caseNoDevice, name: "no declared path to measure",
				env:    map[string]string{"BURNIN_DURATION_SECONDS": "5"},
				want:   runner.VerdictSkip,
				marker: `^DISK_IO_SKIP: `,
				// With no DISK_IO_PATH the runner discovers the NVMe-backed
				// mounts in its own mount namespace, which on a host with local
				// NVMe (some CI runners) are the host's: there is then a path.
				requireAbsent: []string{"/sys/block/nvme*"},
			},
			{
				// A 1 PiB write leaves less than the reserve free on any host,
				// so the refusal fires before a byte is written whatever disk
				// CI has (#1015: this printed ioErrors=0). The scratch dir is
				// declared, so NVMe discovery never runs; the drives' health
				// is read but must not be reported for a run with no I/O.
				// O_DIRECT and statfs are Linux-only: elsewhere it is a Skip.
				id: caseCounterUnreadable, name: "write refused by the free-space reserve",
				env: map[string]string{"DISK_IO_PATH": "{dir}", "DISK_IO_SIZE_MB": "1073741824",
					"BURNIN_DURATION_SECONDS": "5"},
				onlyGOOS: "linux",
				want:     runner.VerdictError,
				marker:   `^DISK_IO_ERROR: writing .* would leave less than the .* reserve free`,
				absent:   []string{"ioErrors", "nvmeSmartDrives"},
			},
			{
				// The signal waits for the scratch file the write pass opens;
				// the read and random-read passes then fill the window.
				id: caseSIGTERM, name: "SIGTERM while the passes run",
				env: map[string]string{"DISK_IO_PATH": "{dir}", "DISK_IO_SIZE_MB": "64",
					"BURNIN_DURATION_SECONDS": "60"},
				onlyGOOS: "linux",
				during:   sigtermWhenFile(".burnin-disk-io.tmp", time.Second, 30*time.Second),
				want:     runner.VerdictError,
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
	},

	"fabric-soak": {
		measurands: []string{"meanBandwidthGbps", "minBandwidthGbps", "p1BandwidthGbps", "peakBandwidthGbps",
			"soakIterations", "soakFailedIterations", "linkErrorEvents", "fabricErrorDelta"},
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
			},
		},
		delegated: map[caseID][]string{
			caseCounterUnreadable: {
				"fabric-soak/soak_test.go:TestAnUnreadableCounterIsOmittedNotZero",
				"fabric-soak/metricnames_test.go:TestAnUnreadableCounterIsDeclaredRatherThanReportedAsZero",
				"fabric-soak/soak_test.go:TestACounterTreeWithNothingInItDeclaresLinkErrorEventsNA",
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
	},

	"fingerprint-probe": {
		measurands: []string{"acceleratorCount", "nvmeCount",
			"pcieGpuLinksDegraded", "pcieGpuLinksUnknown", "pcieNicLinksDegraded", "pcieNicLinksUnknown",
			"pcieNvmeLinksDegraded", "pcieNvmeLinksUnknown", "pcieOtherLinksDegraded", "pcieOtherLinksUnknown",
			"pcieLinksDegraded", "pcieLinksUnknown"},
		exec: []execCase{
			{
				// No skip: a probe that could not look has inventoried
				// nothing, which is an Error, never "this node has none".
				id: caseNoDevice, name: "host sysfs not mounted",
				env:    map[string]string{"FINGERPRINT_PROBE_SYSFS": "{dir}/absent"},
				want:   runner.VerdictError,
				marker: `^FINGERPRINT_PROBE_ERROR: `,
				absent: []string{"acceleratorCount", "nvmeCount"},
			},
			{
				id: caseCounterUnreadable, name: "sysfs mounted but bus/pci unreadable",
				env:    map[string]string{"FINGERPRINT_PROBE_SYSFS": "{dir}/sys"},
				setup:  func(t *testing.T, c *caseDirs) { c.mkdir(t, "sys") },
				want:   runner.VerdictError,
				marker: `^FINGERPRINT_PROBE_ERROR: `,
				// The run looked at a tree with no bus/pci/devices at all —
				// "could not look", not "a CPU-only node" — and must not
				// count zero devices from it.
				absent: []string{"acceleratorCount", "nvmeCount", "pcieGpuLinksDegraded", "pcieGpuLinksUnknown",
					"pcieLinksDegraded", "pcieLinksUnknown"},
			},
			{
				// A GPU whose link width reads 0 (the GPU class judges
				// width; its idle speed is evidence): the link is counted
				// unknown, which the default gate fails on, and the
				// degraded count is a measured 0 rather than an n/a a
				// RequiredIfMeasurable gate would skip.
				id: caseCounterUnreadable, name: "a GPU's PCIe link width unreadable",
				env: map[string]string{"FINGERPRINT_PROBE_SYSFS": "{dir}/sys"},
				setup: func(t *testing.T, c *caseDirs) {
					dev := "sys/bus/pci/devices/0000:3b:00.0/"
					c.file(t, dev+"class", "0x030200\n")
					c.file(t, dev+"vendor", "0x10de\n")
					c.file(t, dev+"device", "0x2330\n")
					c.file(t, dev+"current_link_width", "0\n")
					c.file(t, dev+"max_link_width", "16\n")
					c.file(t, dev+"current_link_speed", "32.0 GT/s PCIe\n")
					c.file(t, dev+"max_link_speed", "32.0 GT/s PCIe\n")
				},
				want: runner.VerdictPass,
				values: map[string]string{"pcieGpuLinksUnknown": "1", "pcieGpuLinksDegraded": "0",
					"pcieNicLinksUnknown": "0", "pcieLinksUnknown": "1", "pcieLinksDegraded": "0"},
			},
		},
		delegated: map[caseID][]string{
			caseCounterUnreadable: {
				"fingerprint-probe/links_class_test.go:TestEveryClassCountsDegradedSlotLimitedAndUnreadableLinks",
				"fingerprint-probe/links_class_test.go:TestOnlyAPositivelyEstablishedAbsenceOfALinkIsNotCounted",
			},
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
		measurands: []string{"bw_average", "t_avg_usec", "fabricErrorDelta"},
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
			{
				// #656: a GPU the driver says can be a GPUDirect target, an RDMA
				// device, and no working path (no dma-buf, no provider). That is
				// a node set up wrong, so it is unjudged, never "not applicable".
				id: caseNoDevice, name: "GPU and RDMA device present, no working peer path",
				env: map[string]string{"BURNIN_ROLE": "client", "BURNIN_PEER_HOST": "127.0.0.1",
					"BURNIN_DURATION_SECONDS": "10", "BURNIN_PROC_ROOT": "{dir}/proc", "BURNIN_FABRIC_SYSFS": "{dir}/sys"},
				setup: func(t *testing.T, c *caseDirs) {
					fakeRDMASysfs(t, c)
					fakeGPUDirectGPU(t, c, "dmabuf=0 gdr=1")
				},
				want:   runner.VerdictError,
				marker: `^GPUDIRECT_RDMA_ERROR: a GPU and an RDMA device are present but 1 GPU\(s\) have no working GPUDirect RDMA path`,
			},
			{
				// GB10: the driver attests the GPU is no GPUDirect target.
				id: caseNoDevice, name: "the driver attests no GPU can be a GPUDirect target",
				env: map[string]string{"BURNIN_ROLE": "client", "BURNIN_PEER_HOST": "127.0.0.1",
					"BURNIN_DURATION_SECONDS": "10", "BURNIN_PROC_ROOT": "{dir}/proc", "BURNIN_FABRIC_SYSFS": "{dir}/sys"},
				setup: func(t *testing.T, c *caseDirs) {
					fakeRDMASysfs(t, c)
					fakeGPUDirectGPU(t, c, "dmabuf=0 gdr=0")
				},
				want:   runner.VerdictSkip,
				marker: `^GPUDIRECT_RDMA_SKIP: the NVIDIA driver attests`,
			},
			{
				// The probe cannot reach the driver: unjudged.
				id: caseNoDevice, name: "GPU and RDMA device present, the driver cannot be queried",
				env: map[string]string{"BURNIN_ROLE": "client", "BURNIN_PEER_HOST": "127.0.0.1",
					"BURNIN_DURATION_SECONDS": "10", "BURNIN_PROC_ROOT": "{dir}/proc", "BURNIN_FABRIC_SYSFS": "{dir}/sys"},
				setup: func(t *testing.T, c *caseDirs) {
					fakeRDMASysfs(t, c)
					c.file(t, "proc/driver/nvidia/gpus/0000:18:00.0/information", "Model: \t\t NVIDIA H100 80GB HBM3\n")
					c.script(t, "gpudirect-probe", `/bin/echo "error=cuInit failed: CUDA_ERROR_NO_DEVICE (100)"; exit 3`)
				},
				want:   runner.VerdictError,
				marker: `^GPUDIRECT_RDMA_ERROR: asking the NVIDIA driver`,
			},
		},
		delegated: map[caseID][]string{
			caseTruncatedOutput: {"ib-write-bw/perftest_test.go:TestParseBandwidthWithNoTable"},
			caseFewerDevices:    {"ib-write-bw/rdma_test.go:TestSelectPortRefusesWhenNothingIsActive"},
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
				// The part answers N/A for its ECC mode and every ECC and
				// row-remap counter: it has no ECC subsystem NVML can see
				// (GB10). That is the one positive fact that makes n/a legal.
				// The GPU name carries the canary inside a quoted CSV field.
				id: caseTelemetryMissing, name: "part reports no ECC subsystem",
				env: hostHealthEnv("{dir}/kmsg", "{bin}/nvidia-smi"),
				setup: func(t *testing.T, c *caseDirs) {
					emptyKmsg(t, c)
					fakeNvidiaSMI(t, c, map[string]string{"name": `"NVIDIA GB10` + canary + `"`})
				},
				want:         runner.VerdictPass,
				values:       map[string]string{"nvml_status": "ok"},
				unmeasurable: []string{"ecc_errors", "rows_remapped"},
			},
			{
				// ECC is Enabled, so the part HAS the counters, and they come
				// back N/A: our failure to read them, which must be omitted
				// rather than dressed up as the hardware's declaration.
				id: caseCounterUnreadable, name: "ECC enabled, counters N/A",
				env: hostHealthEnv("{dir}/kmsg", "{bin}/nvidia-smi"),
				setup: func(t *testing.T, c *caseDirs) {
					emptyKmsg(t, c)
					fakeNvidiaSMI(t, c, map[string]string{"ecc.mode.current": "Enabled"})
				},
				want:   runner.VerdictPass,
				values: map[string]string{"nvml_status": "ok"},
				absent: []string{"ecc_errors", "rows_remapped"},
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
				// The agent's socket is mounted, the agent answers, but the
				// kernel overwrote records between its two reads. The direct
				// log is readable and clean, and must not be read instead.
				id: caseTruncatedOutput, name: "node agent answers with a gap in the kernel log",
				env: withEnv(hostHealthEnv("{dir}/kmsg", "{dir}/absent-smi"),
					"BURNIN_NODE_AGENT_SOCKET", "agent.sock"), // relative to the runner's cwd, {dir}
				setup: func(t *testing.T, c *caseDirs) {
					emptyKmsg(t, c)
					gappyNodeAgent(t, c)
				},
				want:   runner.VerdictError,
				marker: `^HOST_HEALTH_ERROR: .*node agent`,
				values: map[string]string{"xid_source": "agent"},
				absent: []string{"xid_count"},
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
		measurands: []string{"bw_average", "latency_us", "latency_p99_us", "msg_rate_mpps", "fabricErrorDelta"},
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
			caseTelemetryMissing: "reads no telemetry beyond perftest's own report",
		},
	},

	"memory-retention": {
		measurands: []string{"retention_bit_flips", "retention_bytes_flipped", "retention_patterns_completed",
			// The host counters bracketing the hold (#1029).
			"edac_ue_delta", "edac_ce_delta", "dimm_uncorrected_delta", "dimm_corrected_per_hour", "edac_dimms",
			"xid_count", "kernel_hw_errors"},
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
		// memory_covered_pct is NOT a measurand: it is the planned region
		// as a share of MemTotal, read from /proc/meminfo before the tool
		// runs — sizing evidence, true even when stressapptest never starts.
		measurands: []string{"hardware_incidents", "miscompares", "sdc_count", "read_bandwidth_mbs",
			"write_bandwidth_mbs",
			// The host counters bracketing the load (#1027).
			"edac_ue_delta", "edac_ce_delta", "dimm_uncorrected_delta", "dimm_corrected_per_hour", "edac_dimms",
			"xid_count", "xid_fatal_count", "kernel_hw_errors", "kernel_fatal_errors"},
		exec: []execCase{
			{
				// Host-independent by construction: without /proc/meminfo the
				// run cannot be sized, and with it stressapptest is not on PATH.
				// Both are Error, and neither may report memory health. The
				// EDAC tree and the kernel log are fixtures, readable on every
				// host, so their counters WOULD be printed if the runner
				// reported a window that held no load.
				id: caseToolNotFound, name: "stressapptest not on PATH",
				env: map[string]string{"BURNIN_DURATION_SECONDS": "5", "BURNIN_MEMORY_MB": "64",
					"BURNIN_STRESSAPPTEST_BIN": "{bin}/stressapptest",
					"BURNIN_KMSG_PATH":         "{dir}/kmsg", "BURNIN_SYSFS_ROOT": "{dir}/sys"},
				setup:  fakeEDACAndKmsg,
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
		measurands: []string{"busbw", "algbw", "latency_us", "wrong_count", "fabricErrorDelta"},
		exec: []execCase{
			{
				id: caseNoDevice, name: "node scope with no accelerator",
				env:           map[string]string{"BURNIN_DURATION_SECONDS": "10"},
				requireAbsent: []string{"/proc/driver/nvidia/gpus/*", "/dev/nvidia[0-9]*"},
				want:          runner.VerdictSkip,
				marker:        `^NCCL_SKIP: `,
			},
			{
				id: caseNoDevice, name: "Pair client with no accelerator",
				env: map[string]string{"BURNIN_ROLE": "client", "BURNIN_PEER_HOST": "127.0.0.1",
					"BURNIN_DURATION_SECONDS": "10"},
				requireAbsent: []string{"/proc/driver/nvidia/gpus/*", "/dev/nvidia[0-9]*"},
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
	},

	"rvs-diag": {
		measurands: []string{"tests_run", "tests_failed", "device_memory_errors"},
		exec: []execCase{
			{
				id: caseToolNotFound, name: "no rvs binary at the configured path",
				env: map[string]string{"BURNIN_DURATION_SECONDS": "5", "BURNIN_RVS_BIN": "{dir}/no-such-rvs",
					"BURNIN_RVS_KFD_PATH": "/dev/null"},
				want:   runner.VerdictError,
				marker: `^RVS_DIAG_ERROR: `,
			},
			{
				// The kubelet's SIGTERM while RVS runs: the run is cut short,
				// whatever the runner does with the signal, and must not read
				// as a pass or a skip.
				id: caseSIGTERM, name: "SIGTERM while RVS runs",
				env: map[string]string{"BURNIN_DURATION_SECONDS": "30", "BURNIN_RVS_BIN": "{bin}/rvs",
					"BURNIN_RVS_KFD_PATH": "/dev/null"},
				setup:  fakeRVS("exec /bin/sleep 30"),
				during: signalAfter(1500*time.Millisecond, sigterm),
				want:   runner.VerdictError,
			},
			{
				id: caseTelemetryMissing, name: "RVS exits 0 and writes no result file",
				env: map[string]string{"BURNIN_DURATION_SECONDS": "30", "BURNIN_RVS_BIN": "{bin}/rvs",
					"BURNIN_RVS_KFD_PATH": "/dev/null"},
				setup:  fakeRVS("/bin/cat {dir}/rvs.out"),
				want:   runner.VerdictError,
				marker: `^RVS_DIAG_ERROR: `,
			},
		},
		delegated: map[caseID][]string{
			caseNoDevice:          {"rvs-diag/run_test.go:TestNoDevicesIsAnErrorNeverASkip"},
			caseFewerDevices:      {"rvs-diag/result_test.go:TestASilentDeviceIsACoverageGapNotAPass"},
			caseTelemetryMissing:  {"rvs-diag/run_test.go:TestNoResultFileIsAnErrorWhateverTheExitCode"},
			caseCounterUnreadable: {"rvs-diag/result_test.go:TestAModuleThatWroteNothingIsAnErrorNotAPass"},
			caseFaultMidWindow:    {"rvs-diag/run_test.go:TestAFailedModuleExitsOneEvenWhenRVSExitsZero"},
			caseTruncatedOutput:   {"rvs-diag/run_test.go:TestATruncatedFileIsAnErrorNotAPass"},
			caseTimeout:           {"rvs-diag/run_test.go:TestTheRunnerBoundsItselfAtTheDuration"},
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
			{
				// The client end against a loopback peer: the guard passes
				// (loopback is not the default route's interface), the server
				// answers the handshake, and the signal waits for iperf3 to
				// start. tcpTestInterface=lo is printed only on that path. The
				// guard reads /proc/net/route, so it runs on Linux.
				id: caseSIGTERM, name: "SIGTERM while iperf3 measures",
				env: map[string]string{"BURNIN_ROLE": "client", "BURNIN_PEER_HOST": "127.0.0.1",
					"TCP_BASELINE_GUARD_PORT": "{guardPort}", "TCP_BASELINE_PORT": "{iperfPort}",
					"TCP_BASELINE_STREAMS": "1", "BURNIN_DURATION_SECONDS": "60"},
				onlyGOOS: "linux",
				setup:    tcpBaselinePeer,
				during:   sigtermWhenFile(iperfStartedFile, 500*time.Millisecond, 40*time.Second),
				want:     runner.VerdictError,
				marker:   `^tcpTestInterface=lo$`,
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
				want:   runner.VerdictError,
				marker: `^XPU_DIAG_ERROR: `,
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
	},

	// ---------------------------------------------------- C++ / CUDA / HIP ---
	//
	// None of these can be built for their device on a CI host, so none has
	// black-box exec cases. What the host-side unit tests (cxxtests_test.go)
	// cover is named here; a CUDA or ROCm runner's (gpuRow) built image is
	// also run with no GPU in CI (imagestage_test.go); every other case runs
	// on the host harness (hostharness_*_test.go).

	"clockprobe": gpuRow(map[caseID][]string{
		caseFewerDevices: {"common/device_fold_test.cc"},
	}),
	"clockprobe-rocm": gpuRow(map[caseID][]string{
		caseFewerDevices:      {"common/device_fold_test.cc"},
		caseCounterUnreadable: {"clockprobe-rocm/sysfs_clocks_test.cc", amdRASTest},
		caseFaultMidWindow:    {amdRASTest},
	}),
	"compute-smoke": gpuRow(map[caseID][]string{
		caseFewerDevices: {"common/device_fold_test.cc"},
		caseNoDevice:     {"compute-smoke/arch_match_test.cc"},
	}),
	"compute-smoke-rocm": gpuRow(map[caseID][]string{
		caseFewerDevices:      {"common/device_fold_test.cc"},
		caseNoDevice:          {"compute-smoke-rocm/gfx_gate_test.cc"},
		caseCounterUnreadable: {amdRASTest},
		caseFaultMidWindow:    {amdRASTest},
	}),
	"compute-smoke-sm10x": gpuRow(map[caseID][]string{
		caseFewerDevices: {"common/device_fold_test.cc"},
		caseNoDevice:     {"compute-smoke-sm10x/arch_match_test.cc"},
	}),
	"cpu-bench": cxxRow(nil),
	"gemm-sweep": gpuRow(map[caseID][]string{
		caseFewerDevices:      {"common/device_fold_test.cc"},
		caseCounterUnreadable: {"common/precision_test.cc:testAnUnreadableCapabilityRefusesRatherThanSkips"},
	}),
	// The same source as gemm-sweep built with Sm100 kernels (#651); the
	// family gate's refusal of the other family is precision_test.cc's.
	"gemm-sweep-sm10x": gpuRow(map[caseID][]string{
		caseFewerDevices:      {"common/device_fold_test.cc"},
		caseCounterUnreadable: {"common/precision_test.cc:testAnUnreadableCapabilityRefusesRatherThanSkips"},
	}),
	"gemm-sweep-rocm": gpuRow(map[caseID][]string{
		caseFewerDevices:      {"common/device_fold_test.cc"},
		caseNoDevice:          {"gemm-sweep-rocm/gfx_precision_test.cc"},
		caseCounterUnreadable: {amdRASTest},
		caseFaultMidWindow:    {amdRASTest},
	}),
	"gpudirect-storage": gpuRow(map[caseID][]string{
		caseFewerDevices: {"common/device_fold_test.cc"},
	}),
	"gpu-burn": gpuRow(map[caseID][]string{
		caseFewerDevices: {"common/device_fold_test.cc"},
	}),
	"gpu-burn-rocm": gpuRow(map[caseID][]string{
		caseFewerDevices: {"common/device_fold_test.cc"},
	}),
	"memory-bw": gpuRow(map[caseID][]string{
		caseFewerDevices:    {"common/device_fold_test.cc"},
		caseTruncatedOutput: {"memory-bw/scan_test.cc"},
	}),
	"memory-bw-rocm": gpuRow(map[caseID][]string{
		caseFewerDevices:      {"common/device_fold_test.cc"},
		caseCounterUnreadable: {amdRASTest},
		caseFaultMidWindow:    {amdRASTest},
	}),
	// #677: the clique engine itself — every collective at every scope, the
	// ragged-clique refusal, every soak batch read back — is driven on the host
	// by hostharness_ncclrocm_clique_test.go; the data patterns that turn a
	// corrupted, misrouted or missing chunk into a miscompare are the shared
	// collective.h's, proven against reference collectives in
	// common/collective/collective_test.cc.
	"nccl-rocm": gpuRow(map[caseID][]string{
		caseCounterUnreadable: {amdRASTest},
		caseFaultMidWindow:    {amdRASTest, "hostharness_ncclrocm_clique_test.go:TestRcclPairSoakSnapshotsAndStops"},
		caseFewerDevices: {"common/device_fold_test.cc",
			"hostharness_ncclrocm_clique_test.go:TestRcclPairRaggedCliqueIsRefusedEverywhere"},
	}),
	"p2p-link-soak": gpuRow(map[caseID][]string{
		caseFewerDevices: {"common/device_fold_test.cc"},
	}),
	"p2p-link-soak-rocm": gpuRow(map[caseID][]string{
		caseFewerDevices: {"common/device_fold_test.cc"},
	}),
	"pcie-link-soak": gpuRow(map[caseID][]string{
		caseFewerDevices:      {"common/device_fold_test.cc"},
		caseCounterUnreadable: {"common/pcie_link_test.cc:testUnreadableSampleBreaksARun"},
	}),
	"pcie-link-soak-rocm": gpuRow(map[caseID][]string{
		caseFewerDevices:      {"common/device_fold_test.cc"},
		caseCounterUnreadable: {"common/pcie_link_test.cc:testUnreadableSampleBreaksARun"},
	}),
	"power-swing": gpuRow(map[caseID][]string{
		caseFewerDevices: {"common/device_fold_test.cc"},
	}),
	"power-swing-rocm": gpuRow(map[caseID][]string{
		caseFewerDevices: {"common/device_fold_test.cc"},
	}),
	"vram-pattern": gpuRow(map[caseID][]string{
		caseFewerDevices:   {"common/device_fold_test.cc"},
		caseFaultMidWindow: {"common/vram_pattern_test.cc:testAbsorbAndSummarize"},
	}),
	"vram-pattern-rocm": gpuRow(map[caseID][]string{
		caseFewerDevices:      {"common/device_fold_test.cc"},
		caseFaultMidWindow:    {"common/vram_pattern_test.cc:testAbsorbAndSummarize", amdRASTest},
		caseCounterUnreadable: {amdRASTest},
	}),
	"thermal-soak": gpuRow(map[caseID][]string{
		caseFewerDevices: {"common/device_fold_test.cc"},
	}),
	"thermal-soak-rocm": gpuRow(map[caseID][]string{
		caseFewerDevices:      {"common/device_fold_test.cc"},
		caseTelemetryMissing:  {amdTelemetryMissingTest},
		caseCounterUnreadable: {amdTelemetryUnreadableTest},
	}),
}

// amdRASTest covers the amdgpu RAS window every -rocm runner keeps around its
// run (amd_ras.h, byte-identical in each, #953): a ue, de or retired-page rise
// between the two reads fails it (a fault mid-window), and a block or page list
// that cannot be read at either end is omitted, never zeroed (a counter
// unreadable).
const amdRASTest = "common/amd_ras_test.cc:gpu_vram_bad_pages"

// thermal-soak-rocm's soak (soak_core_rocm.h) reads gpu_metrics VR temperature
// and rail power, the hwmon fan and the pp_dpm_fclk/socclk ladders through
// amd_health.h (#663). amd_telemetry_test.cc drives those readers over
// the kernel's own gpu_metrics layouts: a file or sensor that is not there is
// Absent (the key is left out, a passively cooled part has no fan), and one
// that cannot be parsed, or a table whose header states no unit, is Unknown and
// never a number.
const (
	amdTelemetryMissingTest    = "thermal-soak-rocm/amd_telemetry_test.cc:no gpu_metrics file: both Absent"
	amdTelemetryUnreadableTest = "thermal-soak-rocm/amd_telemetry_test.cc:an unparsable pwm1 is Unknown, never 0%"
)

// cxxRow is a C++/CUDA/HIP runner's row: what the host-side tests cover, and
// every other required case a gap until the host harness runs it.
func cxxRow(covered map[caseID][]string) conformance {
	row := conformance{delegated: covered, gaps: map[caseID]string{}}
	for _, id := range requiredCases {
		if len(covered[id]) == 0 {
			row.gaps[id] = notOnTheHostHarness
		}
	}
	return row
}

// gpuRow is cxxRow for a CUDA or ROCm runner: its built image is run on the
// CI host, which has no GPU, so "no device" is delegated to the image stage
// (imagestage_test.go) as well as to anything the host-side tests cover.
func gpuRow(covered map[caseID][]string) conformance {
	all := map[caseID][]string{}
	for id, refs := range covered {
		all[id] = refs
	}
	all[caseNoDevice] = append(append([]string{}, covered[caseNoDevice]...), imageStageRef)
	return cxxRow(all)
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
		// Neither the host's kernel command line nor its /proc/uptime may
		// steer a case: both are read with a host default otherwise.
		"BURNIN_CMDLINE_PATH": "{dir}/absent-cmdline",
		"BURNIN_PROC_ROOT":    "{dir}/absent-proc",
		// Never the host's own agent, on a host that runs one.
		"BURNIN_NODE_AGENT_SOCKET": "{dir}/absent-agent.sock",
	}
}

// gappyNodeAgent serves a node agent at {dir}/agent.sock whose second answer
// starts past the end of its first: records were overwritten in between.
// The socket itself lives in a short directory, because a unix socket path is
// limited to 104 bytes on darwin; {dir}/agent.sock is a link to it.
func gappyNodeAgent(t *testing.T, c *caseDirs) {
	t.Helper()
	short, err := os.MkdirTemp("", "hh")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(short) })
	sock := filepath.Join(short, "a.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	var calls atomic.Int32
	srv := &http.Server{ReadHeaderTimeout: 5 * time.Second, Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		oldest, records := 1, []string{"6,1,1,-;a", "6,2,2,-;b"}
		if calls.Add(1) > 1 {
			oldest, records = 10, []string{"6,10,10,-;c", "6,11,11,-;d"}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"schema": nodeagent.KmsgSchema, "source": "/dev/kmsg",
			"oldest": oldest, "newest": oldest + 1, "records": records,
		})
	})}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })
	if err := os.Symlink(sock, filepath.Join(c.dir, "agent.sock")); err != nil {
		t.Fatal(err)
	}
}

// fakeNvidiaSMI writes an nvidia-smi that answers any --query-gpu for one GPU:
// index 0, a driver version, the given field values, and "[N/A]" for every
// other field. Any other invocation prints nothing and succeeds.
func fakeNvidiaSMI(t *testing.T, c *caseDirs, fields map[string]string) {
	t.Helper()
	values := map[string]string{"index": "0", "name": "NVIDIA GB10", "driver_version": "580.82.09"}
	for k, v := range fields {
		values[k] = v
	}
	var cases strings.Builder
	for k, v := range values {
		c.file(t, "smi/"+k, v)
		cases.WriteString("\t" + k + ") v=$(/bin/cat '" + c.dir + "/smi/" + k + "') ;;\n")
	}
	c.script(t, "nvidia-smi", `q=""
for a in "$@"; do case "$a" in --query-gpu=*) q="${a#--query-gpu=}" ;; esac; done
[ -n "$q" ] || exit 0
out=""
IFS=,
for f in $q; do
	case "$f" in
`+cases.String()+`	*) v="[N/A]" ;;
	esac
	if [ -z "$out" ]; then out="$v"; else out="$out, $v"; fi
done
/usr/bin/printf '%s\n' "$out"`)
}

// fakeRVS writes an rvs that answers --version and runs body for the
// diagnostic itself. "{dir}" in body is the case directory; the file rvs.out
// there holds a first line of prose followed by the canary.
func fakeRVS(body string) func(*testing.T, *caseDirs) {
	return func(t *testing.T, c *caseDirs) {
		c.file(t, "rvs.out", "rvs: no device answered"+canary)
		c.script(t, "rvs", `case "$1" in
--version) /bin/echo "1.2.0" ;;
*) `+strings.ReplaceAll(body, "{dir}", c.dir)+` ;;
esac`)
	}
}

// stallingListener opens a TCP listener on loopback that accepts every
// connection and never writes a byte, and publishes its address as {name}.
func stallingListener(name string) func(*testing.T, *caseDirs) {
	return func(t *testing.T, c *caseDirs) {
		l, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		var held []net.Conn
		done := make(chan struct{})
		go func() {
			defer close(done)
			for {
				conn, err := l.Accept()
				if err != nil {
					return
				}
				held = append(held, conn)
			}
		}()
		t.Cleanup(func() {
			_ = l.Close()
			<-done
			for _, conn := range held {
				_ = conn.Close()
			}
		})
		if c.vars == nil {
			c.vars = map[string]string{}
		}
		c.vars[name] = l.Addr().String()
	}
}

func emptyKmsg(t *testing.T, c *caseDirs) {
	c.file(t, "kmsg", "")
	c.mkdir(t, "sys")
}

// fakeEDACAndKmsg writes a readable EDAC controller with two DIMMs and a
// one-record kernel log, so a runner's host counters do not depend on whether
// the machine running the test has either.
func fakeEDACAndKmsg(t *testing.T, c *caseDirs) {
	c.file(t, "kmsg", "6,1,10,-;an unrelated record\n")
	mc := "sys/devices/system/edac/mc/mc0/"
	for _, f := range []string{"ce_count", "ue_count", "dimm0/dimm_ce_count", "dimm0/dimm_ue_count",
		"dimm1/dimm_ce_count", "dimm1/dimm_ue_count"} {
		c.file(t, mc+f, "0\n")
	}
}

// requireTmpfsAt skips a case unless dir is a tmpfs mount, read from
// /proc/self/mounts rather than through the runner's own statfs probe.
func requireTmpfsAt(dir string) func(*testing.T, *caseDirs) {
	return func(t *testing.T, _ *caseDirs) {
		b, err := os.ReadFile("/proc/self/mounts")
		if err != nil {
			t.Skipf("no /proc/self/mounts: %v", err)
		}
		fstype := ""
		for _, line := range strings.Split(string(b), "\n") {
			if f := strings.Fields(line); len(f) >= 3 && f[1] == dir {
				fstype = f[2]
			}
		}
		if fstype != "tmpfs" {
			t.Skipf("%s is not a tmpfs mount on this host (%q)", dir, fstype)
		}
	}
}

// requireMount finds a mount on this host that match accepts (by source
// device and filesystem type, from /proc/self/mounts) and exposes its mount
// point as {target}; with none, the case skips and says what it needed.
func requireMount(what string, match func(source, fstype string) bool) func(*testing.T, *caseDirs) {
	return func(t *testing.T, c *caseDirs) {
		b, err := os.ReadFile("/proc/self/mounts")
		if err != nil {
			t.Skipf("no /proc/self/mounts: %v", err)
		}
		for _, line := range strings.Split(string(b), "\n") {
			if f := strings.Fields(line); len(f) >= 3 && match(f[0], f[2]) {
				if fi, err := os.Stat(f[1]); err == nil && fi.IsDir() {
					if c.vars == nil {
						c.vars = map[string]string{}
					}
					c.vars["target"] = f[1]
					return
				}
			}
		}
		t.Skipf("this host has no %s mount to declare as the path", what)
	}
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

// ------------------------------------------- closed after the first pass ---
//
// Cases that close gaps the first matrix left open, kept in one block so the
// rows above stay as they were.

func init() {
	// node-cycle's link-flap needs CAP_NET_ADMIN on a real non-management
	// interface, so its unreadable counter is proven against fake links.
	addDelegated("node-cycle", caseCounterUnreadable,
		"node-cycle/main_test.go:TestLinkFlapOmitsAnUnreadableErrorCounter")

	// dcgmi diagnoses every GPU the driver exposes, so a budget smaller than
	// what DCGM sees is the expected shape. One it cannot read, or one larger
	// than what DCGM sees or with a count DCGM cannot give, leaves the node
	// unjudged.
	addExec("dcgm-diag",
		execCase{
			id: caseFewerDevices, name: "allocated two GPUs, DCGM sees one",
			env:    withEnv(dcgmEnv("{bin}/dcgmi"), "BURNIN_RESOURCE_LIMITS", "cpu=4,nvidia.com/gpu=2"),
			setup:  fakeDcgmi("1 GPU found.", "exit 1", "exec /bin/cat {dir}/diag.json"),
			want:   runner.VerdictError,
			marker: `^DCGM_DIAG_ERROR: `,
		},
		execCase{
			// Without the budget, an empty node known to carry a GPU would
			// read as "should reach none" and Skip.
			id: caseFewerDevices, name: "device budget unreadable",
			env: withEnv(withEnv(dcgmEnv("{bin}/dcgmi"), "BURNIN_EXPECTED_ACCELERATORS", "1"),
				"BURNIN_RESOURCE_LIMITS", "nvidia.com/gpu=one"),
			setup:  fakeDcgmi("0 GPUs found.", "exit 1", "exec /bin/cat {dir}/diag.json"),
			want:   runner.VerdictError,
			marker: `^DCGM_DIAG_ERROR: BURNIN_RESOURCE_LIMITS is unusable`,
		},
		execCase{
			// Discovery answers without a count, so nothing shows the
			// allocated GPU was among those diagnosed.
			id: caseFewerDevices, name: "GPU allocated, DCGM's count unreadable",
			env:    withEnv(dcgmEnv("{bin}/dcgmi"), "BURNIN_RESOURCE_LIMITS", "nvidia.com/gpu=1"),
			setup:  fakeDcgmi("GPU list follows.", "exit 1", "exec /bin/cat {dir}/diag.json"),
			want:   runner.VerdictError,
			marker: `^DCGM_DIAG_ERROR: this pod was allocated 1 NVIDIA GPU`,
		},
	)
}

// ------------------------------------------ fail-closed coverage table ---
//
// Cases that fill TestFailClosedCoverageTable's columns: every Go runner
// executes an Error path, every Go runner that can skip executes a Skip with
// its marker, and every unread counter is shown to be omitted rather than n/a.

func init() {
	// The Pair-only fabric runners: a Group rendezvous is answered before any
	// hardware is inspected, and the answer is an Error, never a Skip (#118).
	// It is the one Error path a host with no RDMA device reaches.
	for kind, prefix := range map[string]string{"ib-write-bw": "IB_WRITE_BW", "gpudirect-rdma": "GPUDIRECT_RDMA",
		"fabric-soak": "FABRIC_SOAK"} {
		addExec(kind, execCase{
			id: caseUnusableRequest, name: "Group-scope run of a Pair-only runner",
			env:    map[string]string{"BURNIN_RANK": "0", "BURNIN_NRANKS": "2", "BURNIN_DURATION_SECONDS": "10"},
			want:   runner.VerdictError,
			marker: `^` + prefix + `_ERROR: `,
		})
	}
	// nccl does speak the Group rendezvous, and one it cannot parse is an
	// Error before any accelerator is counted.
	addExec("nccl", execCase{
		id: caseUnusableRequest, name: "Group rendezvous that does not parse",
		env:    map[string]string{"BURNIN_RANK": "first", "BURNIN_NRANKS": "2", "BURNIN_DURATION_SECONDS": "10"},
		want:   runner.VerdictError,
		marker: `^NCCL_ERROR: `,
	})

	// The two Pair runners read the port error counters through the stamped
	// fabriccounters reader (#948); an unread counter is omitted there, never
	// zero, and that reader's tests prove it for every stamped copy.
	for _, kind := range []string{"ib-write-bw", "gpudirect-rdma"} {
		addDelegated(kind, caseCounterUnreadable,
			"../internal/fabriccounters/fabriccounters_test.go:TestNothingReadIsOmittedNeverZero",
			"../internal/fabriccounters/fabriccounters_test.go:TestACounterThatDisappearsIsBrokenButAnUnreadableSourceIsOmitted")
	}

	// disk-soak: a declared path that is a file, not a directory. statfs
	// answers for it, so the space check passes and the first open fails:
	// the soak never reached the device, and its pass and error counts must
	// not be printed as zeros it measured. O_DIRECT is Linux-only.
	addExec("disk-soak", execCase{
		id: caseNoDevice, name: "declared path is not a directory",
		env: map[string]string{"DISK_SOAK_PATH": "{dir}/not-a-dir", "DISK_SOAK_SIZE_MB": "1",
			"BURNIN_DURATION_SECONDS": "5"},
		setup:    func(t *testing.T, c *caseDirs) { c.file(t, "not-a-dir", "") },
		onlyGOOS: "linux",
		want:     runner.VerdictError,
		marker:   `^DISK_SOAK_ERROR: could not use `,
		absent:   []string{"ioErrors", "diskSoakPasses", "diskSoakVerifyErrors"},
	})

	// disk-io and disk-soak: a declared path on tmpfs. Since Linux 6.6 tmpfs
	// accepts O_DIRECT, so the open no longer refuses it, and a disk-io run
	// there measured RAM and passed. The filesystem check refuses it before a
	// byte is written, and nothing measured may be printed. Runs against the
	// real /dev/shm, so only where that is a tmpfs mount.
	for kind, absent := range map[string][]string{
		"disk-io":   {"ioErrors", "nvmeSmartDrives"},
		"disk-soak": {"ioErrors", "diskSoakPasses", "diskSoakVerifyErrors"},
	} {
		prefix := strings.ToUpper(strings.ReplaceAll(kind, "-", "_"))
		addExec(kind, execCase{
			id: caseUnusableRequest, name: "declared path is RAM-backed (tmpfs)",
			env: map[string]string{prefix + "_PATH": "/dev/shm", prefix + "_SIZE_MB": "1",
				"BURNIN_DURATION_SECONDS": "5"},
			setup:    requireTmpfsAt("/dev/shm"),
			onlyGOOS: "linux",
			want:     runner.VerdictError,
			marker:   `^` + prefix + `_ERROR: /dev/shm is on tmpfs, which is RAM-backed .*O_DIRECT`,
			absent:   absent,
		})
		// The other two RAM- or container-backed targets an operator meets: a
		// path inside an overlay mount (a container's own root), and ext4 on a
		// zram device. statfs cannot be faked from outside the process, so each
		// row runs only where the host has such a mount, and skips saying so.
		addExec(kind, execCase{
			id: caseUnusableRequest, name: "declared path is on overlay",
			env: map[string]string{prefix + "_PATH": "{target}", prefix + "_SIZE_MB": "1",
				"BURNIN_DURATION_SECONDS": "5"},
			setup:    requireMount("overlay", func(_, fstype string) bool { return fstype == "overlay" }),
			onlyGOOS: "linux",
			want:     runner.VerdictError,
			marker:   `^` + prefix + `_ERROR: .* is on overlay, .*O_DIRECT`,
			absent:   absent,
		})
		addExec(kind, execCase{
			id: caseUnusableRequest, name: "declared path is ext4 on zram",
			env: map[string]string{prefix + "_PATH": "{target}", prefix + "_SIZE_MB": "1",
				"BURNIN_DURATION_SECONDS": "5"},
			setup: requireMount("ext4 on zram", func(source, fstype string) bool {
				return fstype == "ext4" && strings.HasPrefix(source, "/dev/zram")
			}),
			onlyGOOS: "linux",
			want:     runner.VerdictError,
			marker:   `^` + prefix + `_ERROR: .* is on ext4 over zram[0-9]+, a RAM-backed block device.*O_DIRECT`,
			absent:   absent,
		})
	}

	// The memory runners skip only a node too small to test with no cgroup
	// limit in force; a floor larger than any machine makes every node that.
	// Both read the host's own /proc/meminfo and cgroup files with no
	// override, so the case runs only on Linux where no cgroup limit file is.
	noCgroupLimit := []string{"/sys/fs/cgroup/memory.max", "/sys/fs/cgroup/memory/memory.limit_in_bytes"}
	addExec("memory-stress", execCase{
		id: caseNoDevice, name: "node smaller than the minimum region",
		env: map[string]string{"BURNIN_DURATION_SECONDS": "5", "BURNIN_MEMORY_MIN_MB": "1099511627776",
			"BURNIN_STRESSAPPTEST_BIN": "{bin}/stressapptest",
			"BURNIN_KMSG_PATH":         "{dir}/kmsg", "BURNIN_SYSFS_ROOT": "{dir}/sys"},
		setup:         fakeEDACAndKmsg,
		onlyGOOS:      "linux",
		requireAbsent: noCgroupLimit,
		want:          runner.VerdictSkip,
		marker:        `^STRESSAPPTEST_SKIP: `,
	})
	addExec("memory-retention", execCase{
		id: caseNoDevice, name: "node smaller than the minimum region",
		env: map[string]string{"BURNIN_DURATION_SECONDS": "5", "BURNIN_RETENTION_MIN_MB": "1099511627776",
			"BURNIN_KMSG_PATH": "{dir}/kmsg"},
		setup:         fakeEDACAndKmsg,
		onlyGOOS:      "linux",
		requireAbsent: noCgroupLimit,
		want:          runner.VerdictSkip,
		marker:        `^MEMORY_RETENTION_SKIP: `,
	})

	// xpu-diag never skips: xpu-smi's own error document (no device behind
	// the requested ID) is an Error, and what it said stays on one line. The
	// Level Zero user-mode libraries are staged (BURNIN_XPU_UMD_DIRS) so the
	// vendor's own message is what is reported: a complete stack must never be
	// blamed for a device problem.
	xpuUMD := func(t *testing.T, c *caseDirs, omit string) {
		for _, lib := range []string{"libze_loader.so.1", "libze_intel_gpu.so.1", "libigc.so.2", "libigdgmm.so.12"} {
			if lib != omit {
				c.file(t, "umd/"+lib, "")
			}
		}
		c.mkdir(t, "umd")
	}
	addExec("xpu-diag", execCase{
		id: caseNoDevice, name: "xpu-smi reports no such device",
		env: map[string]string{"BURNIN_XPU_SMI_BIN": "{bin}/xpu-smi", "BURNIN_DURATION_SECONDS": "30",
			"BURNIN_XPU_UMD_DIRS": "{dir}/umd"},
		setup: func(t *testing.T, c *caseDirs) {
			xpuUMD(t, c, "")
			c.file(t, "xpu.json", `{"errno": 3, "error": "device not found`+strings.ReplaceAll(canary, "\n", `\n`)+`"}`)
			c.script(t, "xpu-smi", "/bin/cat "+c.dir+"/xpu.json\nexit 1")
		},
		want:   runner.VerdictError,
		marker: `^XPU_DIAG_ERROR: device not found`,
	})

	// The Level Zero GPU driver is not in the image (nothing injects it: the
	// device plugin grants /dev/dri only), so zeInit cannot succeed. xpu-smi
	// dies without output; the Error must name the missing library, not just
	// "no output", and never be a hardware Fail.
	addExec("xpu-diag", execCase{
		id: caseNoDevice, name: "Level Zero GPU driver missing from the image",
		env: map[string]string{"BURNIN_XPU_SMI_BIN": "{bin}/xpu-smi", "BURNIN_DURATION_SECONDS": "30",
			"BURNIN_XPU_UMD_DIRS": "{dir}/umd"},
		setup: func(t *testing.T, c *caseDirs) {
			xpuUMD(t, c, "libze_intel_gpu.so.1")
			c.script(t, "xpu-smi", "echo 'zeInit failed' >&2\nexit 1")
		},
		want:   runner.VerdictError,
		marker: `^XPU_DIAG_ERROR: zeInit cannot succeed: .*libze_intel_gpu\.so\.1 \(Level Zero GPU driver`,
	})

	// Same fault, but xpu-smi reports it as its own error document instead of
	// dying: the vendor's message is kept and the missing library is added.
	addExec("xpu-diag", execCase{
		id: caseNoDevice, name: "Level Zero loader missing, xpu-smi reports an error document",
		env: map[string]string{"BURNIN_XPU_SMI_BIN": "{bin}/xpu-smi", "BURNIN_DURATION_SECONDS": "30",
			"BURNIN_XPU_UMD_DIRS": "{dir}/umd"},
		setup: func(t *testing.T, c *caseDirs) {
			xpuUMD(t, c, "libze_loader.so.1")
			c.file(t, "xpu.json", `{"errno": 3, "error": "no device"}`)
			c.script(t, "xpu-smi", "/bin/cat "+c.dir+"/xpu.json\nexit 1")
		},
		want:   runner.VerdictError,
		marker: `^XPU_DIAG_ERROR: zeInit cannot succeed: .*libze_loader\.so\.1 .*no device$`,
	})
}

func addExec(dir string, cases ...execCase) {
	row := conformanceMatrix[dir]
	row.exec = append(row.exec, cases...)
	conformanceMatrix[dir] = row
}

func addDelegated(dir string, id caseID, refs ...string) {
	row := conformanceMatrix[dir]
	if row.delegated == nil {
		row.delegated = map[caseID][]string{}
	}
	row.delegated[id] = append(row.delegated[id], refs...)
	conformanceMatrix[dir] = row
}
