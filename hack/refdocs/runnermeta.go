// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package main

// runnerMeta is what a runner directory's image decides ON ITS OWN, stated as
// data so the runner reference can be generated rather than copied out of each
// README. Everything else on that page — image, posture, skip markers, the
// environment a runner reads and the metrics it prints — is derived from code.
//
// Fails, Skips and Errors are the conditions under which the runner itself
// exits 1, 2 and 3. A threshold failure is not one: thresholds are the
// profile's, and the operator applies them after the runner exits 0. Where a
// README and the source disagree, these follow the source.
//
// Adding a runner directory without an entry here fails TestEveryRunnerHasMetadata.
type runnerMeta struct {
	Summary string
	Fails   []string
	Skips   []string
	Errors  []string
	// Composes lists registered metrics the runner builds at run time from
	// parts (e.g. "pcie" + class + "LinksDegraded"), so no single literal in
	// its source names them and the source scan cannot see them.
	Composes []string
}

// runners is keyed by directory under runners/.
var runners = map[string]runnerMeta{
	"clockprobe": {
		Summary: "Holds a clock-bound FMA load and samples SM clock against rated boost, to catch a GPU pinned at low clocks while reporting healthy utilization, such as a power-delivery wedge",
		Fails:   []string{"`sustainedClockPct` on any device falls below `CLOCKPROBE_MIN_SUSTAINED_CLOCK_PCT` (default 70)", "A hot, thermally throttled device falls below the lenient `CLOCKPROBE_MIN_THERMAL_CLOCK_PCT` floor (default 50) instead", "Enforced power limit, max SM clock or max memory clock is below `CLOCKPROBE_MIN_SPEC_PCT` (default 95) of the hardware catalog value", "Enforced power limit or applications clocks are below `CLOCKPROBE_MIN_SPEC_PCT` of the driver defaults or `CLOCKPROBE_EXPECT_POWER_LIMIT_W`"},
		Skips:   []string{"No accelerator is visible to the container", "MIG is enabled on a device, so the device-wide SM clock cannot be attributed to the load", "The driver reports no rated SM boost clock to use as the denominator"},
		Errors:  []string{"A `CLOCKPROBE_*` variable or `BURNIN_DURATION_SECONDS` is not a parseable number", "`BURNIN_RESOURCE_LIMITS` is malformed, names an unknown resource, or disagrees with the visible device count", "`libnvidia-ml.so.1` cannot be loaded, `nvmlInit` fails, or no NVML handle resolves for a device", "`cudaGetDeviceCount` fails, or a CUDA call, launch or load kernel fails during calibration, warm-up or sampling", "No clock samples are taken during the load window", "Mean GPU utilization under load is below 50%, so the sampled clock is not attributable to the test"},
	},
	"clockprobe-rocm": {
		Summary: "Holds a clock-bound FMA load and reads the amdgpu DPM clock from sysfs, to catch the idle-clock lock where a busy GPU stays at its lowest clock",
		Fails:   []string{"`sustainedClockPct` of the `pp_dpm_sclk` ladder top falls below `CLOCKPROBE_MIN_SUSTAINED_CLOCK_PCT` (default 60) on any device", "A device at or above `CLOCKPROBE_THERMAL_TEMP_C` (default 90) falls below the lenient `CLOCKPROBE_MIN_THERMAL_CLOCK_PCT` floor (default 40)", "Power cap or top DPM clocks are below `CLOCKPROBE_MIN_SPEC_PCT` (default 95) of the catalog, driver default or `CLOCKPROBE_EXPECT_POWER_LIMIT_W`"},
		Skips:   []string{"No accelerator is visible to the container, including when the image's uid cannot open `/dev/kfd`", "`pp_dpm_sclk` is unreadable, unparseable or has no positive level, so there is no rated clock"},
		Errors:  []string{"A `CLOCKPROBE_*` variable or `BURNIN_DURATION_SECONDS` is not a parseable number", "`BURNIN_RESOURCE_LIMITS` is malformed, names an unknown resource, or disagrees with the visible device count", "The image carries no device code for the part's gfx target, or coverage cannot be established", "No sysfs amdgpu card matches the device's PCI address", "A HIP call, kernel launch, mid-run kernel or final synchronize fails", "No post-warmup clock sample can be read from `pp_dpm_sclk`", "The part is slow, cool and under 25% busy, so the load never reached it"},
	},
	"compute-smoke": {
		Summary: "Runs one NVFP4 block-scaled GEMM through CUTLASS and checks it against a host reference, to catch Blackwell FP4 tensor cores that compute wrong answers",
		Fails:   []string{"The device output contains NaN or Inf (`nonfiniteCount` above 0)", "The device output is all zeros", "The maximum relative error against the host reference exceeds the 0.01 tolerance"},
		Skips:   []string{"No accelerator is visible to the container", "The compute capability is outside the 10.x and 12.x Blackwell families, so NVFP4 does not apply"},
		Errors:  []string{"`cudaGetDeviceCount`, `cudaSetDevice` or reading device properties fails", "`BURNIN_RESOURCE_LIMITS` is malformed, names an unknown resource, or disagrees with the visible device count", "A compute capability 10.x part needs the tcgen05 kernel path this image does not implement", "`builtCudaArch` does not match the part's compute capability, so the image has no usable cubin", "The binary was compiled without SM120/SM121 block-scaled MMA support", "A CUTLASS or CUDA runtime call fails during setup, launch or synchronize, including device-side asserts", "The host reference GEMM comes out all zeros, leaving no yardstick"},
	},
	"compute-smoke-rocm": {
		Summary: "Runs one bf16 and one fp16 matrix-core GEMM tile (WMMA or MFMA) against a host reference, to catch AMD matrix cores that compute wrong answers",
		Fails:   []string{"Either precision's output contains NaN or Inf", "Either precision's output still holds the pre-launch sentinel, so the kernel did not write it", "Either precision's maximum absolute error exceeds the 1e-3 tolerance"},
		Skips:   []string{"No accelerator is visible to the container", "The part has no matrix cores (RDNA1/2 or pre-CDNA GCN)"},
		Errors:  []string{"`hipGetDeviceCount`, `hipSetDevice` or `hipGetDeviceProperties` fails", "`BURNIN_RESOURCE_LIMITS` is malformed, names an unknown resource, or disagrees with the visible device count", "The gfx target cannot be parsed or its matrix-core scope cannot be determined", "The image does not implement the part's matrix family or carries no device code for its exact target", "The source has no matrix kernel for the part, such as gfx908 or gfx12", "The reported wavefront size does not match the WMMA (32) or MFMA (64) path", "A HIP allocation, copy, launch or synchronize fails while running either precision"},
	},
	"cpu-bench": {
		Summary: "Measures host CPU FMA throughput per core and in aggregate plus STREAM memory bandwidth, to catch slow, throttled or miscomputing cores and corrupting host memory",
		Fails:   []string{"STREAM's value check finds wrong results in the flat run or any per-NUMA-node run", "One or more cores return a different FMA result than most cores (`fmaCoreMismatches` above 0)"},
		Errors:  []string{"An amd64 CPU lacks the AVX2 and FMA the x86-64-v3 image needs", "`sched_getaffinity` fails or the affinity mask contains no CPU", "The STREAM arrays cannot be allocated", "An FMA phase (single-core, all-core or per-core) completes no sample"},
	},
	"dcgm-diag": {
		Summary: "Runs NVIDIA DCGM's `dcgmi diag` suite and samples health fields, to catch GPUs that fail DCGM's hardware diagnostics such as memory, PCIe or stress tests",
		Fails:   []string{"A DCGM subtest fails with at least one finding not classified as a node setting or unreadable field"},
		Skips:   []string{"The host engine discovers no supported GPUs", "`dcgmi` produces no subtest results and its output matches a known unsupported-part phrase", "DCGM skips every subtest it was asked to run"},
		Errors:  []string{"A `BURNIN_DCGM_*` or `BURNIN_DURATION_SECONDS` setting is invalid, or gated plugins are enabled with under 600 s", "`dcgmi` or `nv-hostengine` is not on PATH, or the host engine cannot be started or reached", "The diagnostic does not finish within the duration budget", "`dcgmi` cannot be executed, or returns no readable JSON result or no readable subtests", "Every finding against a failed subtest is a node setting or unreadable field, such as persistence mode off", "Some subtests did not run or were skipped while others executed", "Every subtest passed but `dcgmi` exited non-zero"},
	},
	"disk-io": {
		Summary: "Writes, reads back and randomly reads a file with O_DIRECT under a declared path, to catch NVMe drives that are slow, stall, error or corrupt data",
		Fails:   []string{"The sequential write fails after at least one byte reached the device", "The sequential read fails after at least one byte reached the device", "Read-back verification finds blocks that differ from what was written", "The random-read pass fails after reaching the device"},
		Skips:   []string{"`DISK_IO_PATH` is unset and no read-write NVMe-backed mount is found in the pod", "The platform has no O_DIRECT (a non-Linux build)"},
		Errors:  []string{"`DISK_IO_PATH` is relative, `DISK_IO_FILL_PCT` exceeds 90, or `DISK_IO_BLOCK_KB` is not a multiple of 4 KiB", "Free space cannot be read, or the write would not leave 2 GiB free", "The test file already exists, so the runner refuses to overwrite it", "The file cannot be opened or written at all, including on a filesystem that refuses O_DIRECT", "The read-back or random-read pass never reaches the device", "The write or read pass moves no data"},
	},
	"fabric-soak": {
		Summary: "Soaks an RDMA link between a node pair with repeated `ib_write_bw` windows across every rail and direction, to catch marginal optics, cables and transceivers that flap when warm",
		Fails:   []string{"At least one window completed and others failed, hung or returned unreadable perftest output (`soakFailedIterations` above 0)"},
		Skips:   []string{"`BURNIN_RANK` is set without `BURNIN_ROLE`, so this is a Group execution rather than a Pair", "`BURNIN_ROLE` is not set, so the pod is not half of a Pair"},
		Errors:  []string{"`BURNIN_ROLE` is invalid, the client has no `BURNIN_PEER_HOST`, or `FABRIC_SOAK_WINDOW_SECONDS` is not shorter than the soak", "No RDMA device is present, sysfs cannot be enumerated, or no ACTIVE port routes to the peer", "`RLIMIT_MEMLOCK` cannot be read, fits no message size, or a window fails creating its CQ", "The rendezvous fails: binding the health port, the peer handshake, or fetching the server's rails", "A rail cannot be exercised or paired, or the soak is too short to cover every rail and direction", "No window completes, or some rail and direction never ran a window", "A port error counter goes backwards or disappears at either end during the soak"},
	},
	"fingerprint-probe": {
		Summary: "Reads what the hardware reports about itself from host sysfs (PCI IDs, links, firmware), catching lost or driverless accelerators that device-plugin labels miss",
		Skips:   []string{"The host sysfs mount (`FINGERPRINT_PROBE_SYSFS`, default `/host/sys`) is missing or unreadable"},
		Composes: []string{
			"pcieGpuLinksDegraded", "pcieGpuLinkSpeedBelowMax",
			"pcieNicLinksDegraded", "pcieNicLinkSpeedBelowMax",
			"pcieNvmeLinksDegraded", "pcieNvmeLinkSpeedBelowMax",
		},
	},
	"gemm-sweep": {
		Summary: "Runs one GEMM per execution at the `precision` variant (fp4, fp8, bf16, tf32, fp64), checking every iteration against a host reference to catch silicon computing wrong answers",
		Fails: []string{
			"Device output contains NaN or Inf in any iteration",
			"Device output is all zeros while the host reference is not",
			"`max_relative_error` exceeds tolerance against the double-precision host reference (1e-6, or 1% for `fp4`)",
		},
		Skips: []string{
			"The part's compute capability is below the minimum for the requested precision, e.g. `fp4` on Hopper",
			"No accelerator is visible to the container",
		},
		Errors: []string{
			"`BURNIN_VARIANT_PRECISION` is unset or not one of `fp4`, `fp8`, `bf16`, `tf32`, `fp64`",
			"`cudaGetDeviceCount`, `cudaSetDevice` or the device-property query fails, or the compute capability is unreadable",
			"The image has no kernel for the part's architecture, or was built without SM120 tensor-core MMA support",
			"`BURNIN_RESOURCE_LIMITS` is malformed, names an unknown vendor resource, or its device count disagrees with the visible devices",
			"A CUDA or CUTLASS error stops the measurement",
			"The host reference GEMM comes out all zeros, leaving no yardstick",
		},
	},
	"gemm-sweep-rocm": {
		Summary: "AMD port of gemm-sweep: one GEMM per `precision` variant on the part's own MFMA, WMMA or SIMT path, checked against a host reference to catch wrong arithmetic",
		Fails: []string{
			"Device output contains NaN or Inf in any iteration",
			"Device output is all zeros while the host reference is not",
			"`max_relative_error` exceeds tolerance against the double-precision host reference",
		},
		Skips: []string{
			"The part's gfx target has no native instruction path for the requested precision, e.g. `fp8` on RDNA3",
			"No accelerator is visible to the container",
		},
		Errors: []string{
			"`BURNIN_VARIANT_PRECISION` is unset or not one of `fp4`, `fp8`, `bf16`, `tf32`, `fp64`",
			"The gfx target is not in the runner's table, or the image carries no device code for it",
			"The part has a native path this source does not implement, e.g. `fp4` on gfx950 or anything on gfx12",
			"The part's wave size differs from the one the kernel was written for",
			"A kernel body compiled out for the launched target is detected by its device-side flag",
			"A HIP call fails: device count, set device, properties, allocation, copy, launch or synchronize",
			"`BURNIN_RESOURCE_LIMITS` is malformed, names an unknown vendor resource, or its device count disagrees with the visible devices",
			"The host reference GEMM comes out all zeros, leaving no yardstick",
		},
	},
	"gpu-burn": {
		Summary: "Holds a sustained FP32 SGEMM load and bitwise-compares every result with the first, catching parts that silently return wrong answers under load",
		Fails: []string{
			"A result differs bitwise from the on-device reference (`miscompares` > 0)",
			"Non-finite values appear in a result whose operands are all finite (`nonfiniteCount` > 0)",
			"Uncorrected ECC errors accumulate during the burn (`eccUncorrected` > 0), when an ECC delta was computable",
			"A device stops responding after completing at least one iteration (`device_lost`)",
			"The kernel-log watch records a fatal signature on a device under test",
		},
		Skips: []string{
			"No accelerator is visible to the container",
			"Every allocated device has MIG enabled",
		},
		Errors: []string{
			"The CUDA driver is unusable from the container (`cudaGetDeviceCount` fails other than no device)",
			"NVML cannot be opened or initialised while an accelerator is visible",
			"`BURNIN_RESOURCE_LIMITS` is malformed, names an unknown vendor resource, or its device count disagrees with the visible devices",
			"`BURNIN_DURATION_SECONDS`, a `BURNIN_SOAK_*` setting or the load-ramp settings are malformed",
			"Device setup fails: properties, NVML handle, buffer allocation, operand fill or reference GEMM",
			"A kernel launch or completion fails before any iteration has completed",
			"No iterations complete on any device",
			"Mean GPU utilization under load is below 50%, so the samples are unattributable",
		},
	},
	"gpu-burn-rocm": {
		Summary: "AMD port of gpu-burn: sustained SGEMM with bitwise self-comparison plus amdgpu RAS ECC deltas, catching silent data corruption under load, notably on parts without ECC",
		Fails: []string{
			"A result differs bitwise from the on-device reference (`miscompares` > 0)",
			"Non-finite values appear in the result under load (`nonfiniteCount` > 0)",
			"amdgpu RAS counters report uncorrectable or deferred errors during the window (`eccErrors` > 0)",
			"A device stops responding after completing at least one iteration (`device_lost`)",
			"The kernel-log watch records a fatal signature on a device under test",
		},
		Skips: []string{"No accelerator is visible to the container"},
		Errors: []string{
			"`hipGetDeviceCount` fails for a reason other than no device",
			"`BURNIN_RESOURCE_LIMITS` is malformed, names an unknown vendor resource, or its device count disagrees with the visible devices",
			"`BURNIN_DURATION_SECONDS`, `SOAK_MATRIX_N`, `BURNIN_SOAK_MEMORY_FRACTION` or the load-ramp settings are malformed",
			"The image carries no device code for the part's gfx target",
			"Device setup fails: `hipSetDevice`, properties, buffer allocation or reference GEMM",
			"A kernel launch or completion fails before any iteration has completed",
			"No iterations complete on any device",
		},
	},
	"gpudirect-rdma": {
		Summary: "Measures RDMA write bandwidth into accelerator memory (`ib_write_bw --use_cuda`) across a node pair, catching GPUDirect RDMA paths that are misconfigured or broken",
		Fails: []string{
			"RDMA hardware is present but no port is ACTIVE with a usable GID, so there is no usable link",
			"The bandwidth test completes carrying no traffic (`bandwidthGbps` <= 0)",
		},
		Skips: []string{
			"`BURNIN_ROLE` is unset, so the run is not Pair scope",
			"No NVIDIA accelerator is visible to the pod",
			"No peer-memory provider is registered and `nvidia_peermem` is not loaded, as on GB10",
			"No RDMA device exists under `/sys/class/infiniband`",
		},
		Errors: []string{
			"`BURNIN_RANK` or `BURNIN_NRANKS` is set: a Group-scope run this runner cannot do",
			"`BURNIN_ROLE` is invalid, or `BURNIN_PEER_HOST` is empty or unusable on the client",
			"RDMA device enumeration or the `RLIMIT_MEMLOCK` read fails, or memlock is too small for a minimal test",
			"The rendezvous fails: port bind, peer never connects, protocol mismatch or refused peer address",
			"The peer aborts or the control channel fails mid-run",
			"`ib_write_bw --use_cuda` fails to start, run or allocate resources, or its output cannot be parsed",
		},
	},
	"host-health": {
		Summary: "Passively reads host and driver fault counters (Xid, ECC, row remap, PCIe replay, NIC link-down, AER) to catch parts failing before any benchmark notices",
		Fails: []string{
			"`xid_count` > 0: an Xid appears in the kernel log during the window",
			"`amdgpu_fatal_count` > 0: a classified amdgpu fatal signature, such as a ring timeout or RAS fault, in the kernel log",
			"`ecc_errors` > 0: NVML reports lifetime uncorrected ECC errors",
			"`remapped_rows_failure` or `remapped_rows_pending` > 0: a row remap failed or awaits a reset",
			"`pcie_replay_count` > 0 over the window, from NVML or else sysfs AER",
			"`nic_link_down` > 0: an Ethernet or InfiniBand link-down transition during the window",
		},
		Errors: []string{
			"No gated counter can be read: no NVML, kernel log, PCIe AER or NIC link counters",
			"NVIDIA GPUs are on the PCI bus but NVML cannot read them",
			"The second NVML sample fails after the first succeeded",
			"The node is in an accelerator mode (MIG, vGPU, CC, partition) not declared in `BURNIN_ACCELERATOR_MODES`",
			"`BURNIN_ACCELERATOR_MODES` is malformed",
			"The runner panics; it reports the stage reached in `HOST_HEALTH_ERROR`",
		},
	},
	"ib-write-bw": {
		Summary: "Measures RDMA write bandwidth and latency across a node pair with perftest `ib_write_bw` and `ib_write_lat`, catching down, degraded or slow fabric links",
		Fails: []string{
			"RDMA hardware is present but no port is ACTIVE with a usable GID, so there is no usable link",
			"The bandwidth test completes carrying no traffic (`bandwidthGbps` <= 0)",
		},
		Skips: []string{
			"`BURNIN_ROLE` is unset, so the run is not Pair scope",
			"No RDMA device exists under `/sys/class/infiniband`",
		},
		Errors: []string{
			"`BURNIN_RANK` or `BURNIN_NRANKS` is set: a Group-scope run this runner cannot do",
			"`BURNIN_ROLE` is invalid, or `BURNIN_PEER_HOST` is empty or unusable on the client",
			"`BURNIN_VARIANT_MEASURAND` or `BURNIN_VARIANT_MESSAGEBYTES` carries an unrecognised value",
			"RDMA device enumeration or the `RLIMIT_MEMLOCK` read fails, or memlock cannot fit the test",
			"The rendezvous fails: port bind, peer never connects, protocol mismatch or refused peer address",
			"The peer aborts or the control channel fails mid-run",
			"`ib_write_bw` fails to start, run or allocate resources, or its output cannot be parsed",
			"A latency-only run or a message-size sweep produces no reading",
		},
	},
	"memory-bw": {
		Summary: "Wraps nvbandwidth to measure host-to-device, device-to-host, device-local and peer copy bandwidth plus a managed-memory triad, catching downtrained links and copy corruption.",
		Fails: []string{
			"nvbandwidth exits non-zero and its output reports a post-copy data-verification mismatch",
			"The managed-memory triad exits 1 reporting `managed_triad_miscompare`: unified memory returned wrong data",
		},
		Skips: []string{
			"`libcuda.so.1` is absent, or the driver reports no CUDA device or zero devices",
			"nvbandwidth waives a host-device or device-local testcase as unsupported on this hardware",
		},
		Errors: []string{
			"`libcuda.so.1` lacks the expected symbols, or `cuInit`/`cuDeviceGetCount` fails for a reason other than no device",
			"`BURNIN_RESOURCE_LIMITS` is malformed, names an unknown resource, or its count differs from `devices_visible`",
			"nvbandwidth is missing from the image or cannot be started",
			"nvbandwidth exits non-zero without a data-verification failure",
			"A testcase exceeds the `BURNIN_DURATION_SECONDS` budget and is killed",
			"nvbandwidth exits 0 but no bandwidth figure can be read from its output",
		},
	},
	"memory-bw-rocm": {
		Summary: "Measures AMD host-device and device-local copy bandwidth plus a sustained STREAM triad per device via HIP, catching slow memory paths and data corruption.",
		Fails: []string{
			"A host-to-device-to-host round trip returns bytes that differ from what was sent, on any device",
			"The sustained triad result does not exactly match the host-computed reference",
		},
		Skips: []string{
			"No accelerator is visible to the container, including when `hipGetDeviceCount` itself fails",
		},
		Errors: []string{
			"`BURNIN_DURATION_SECONDS`, `MEMORY_BW_BUFFER_MIB` or `MEMORY_BW_COPY_PASSES` is not an integer",
			"`BURNIN_RESOURCE_LIMITS` is malformed, names an unknown resource, or disagrees with the visible device count",
			"The image carries no device code for the part's gfx target, or coverage cannot be determined",
			"A HIP call fails on a device: set-device, properties, allocation, copy, synchronize or triad launch",
			"Every copy and triad interval on a device falls under the timer's resolution, so nothing was measured",
			"The triad completes no iteration inside its per-device window",
		},
	},
	"memory-retention": {
		Summary: "Writes 0xFF then 0x00 into host memory, holds it untouched, then verifies it, catching DRAM bit-fade that continuous-access stress testing refreshes away.",
		Fails: []string{
			"Any byte reads back wrong after the hold (`retention_bit_flips` > 0), even if the run was later interrupted",
		},
		Skips: []string{
			"No cgroup memory limit is in force and usable host memory leaves less than the minimum region (`BURNIN_RETENTION_MIN_MB`)",
		},
		Errors: []string{
			"An environment variable is malformed or outside its accepted range",
			"`/proc/meminfo` cannot be read or lacks `MemTotal` or both `MemAvailable` and `MemFree`",
			"A cgroup memory limit leaves less than the minimum test region",
			"`BURNIN_DURATION_SECONDS` is too short to fill, verify and hold both patterns for the minimum hold",
			"`BURNIN_RETENTION_HOLD_SECONDS` is below the floor, or the explicit hold cannot finish within the duration plus grace",
			"A signal or the runner's own hard deadline interrupts the run before every pattern completes clean",
		},
	},
	"memory-stress": {
		Summary: "Runs stressapptest over most of host memory, per NUMA node where possible, with EDAC sampling, catching DIMM and memory-controller faults under heavy access.",
		Fails: []string{
			"stressapptest reports hardware incidents, miscompares or logged `Hardware Error:` events, even if the run was interrupted",
			"stressapptest prints `Status: FAIL` attributing it to hardware problems",
		},
		Skips: []string{
			"No cgroup memory limit is in force and usable host memory is below the minimum stress region",
		},
		Errors: []string{
			"An environment variable is malformed; values are refused rather than defaulted",
			"`/proc/meminfo` cannot be read or lacks the fields needed to size the region",
			"A cgroup memory limit leaves less than the minimum stress region",
			"The planned region covers less of available memory than `BURNIN_MEMORY_MIN_COVERAGE_PCT`",
			"stressapptest cannot start, its output cannot be read, or it exits non-zero without corruption evidence",
			"A signal or the runner's hard deadline kills stressapptest before it finishes",
			"stressapptest prints no completion summary or final status, or reports procedural errors",
		},
	},
	"nccl": {
		Summary: "Runs an NCCL collective across two nodes, a group of ranks, or every GPU in one node, measuring bus bandwidth and catching transport fallbacks and data corruption.",
		Fails: []string{
			"The collective returns incorrect elements (`wrong_count` > 0) in this rank's own buffers",
			"The collective completes but its peak bus bandwidth (`busbw`) is zero or less",
		},
		Skips: []string{
			"No NVIDIA accelerator is visible to the pod, at any scope",
			"At Node scope (no `BURNIN_ROLE`, no group rendezvous) the node has fewer than two GPUs",
		},
		Errors: []string{
			"`BURNIN_NCCL_EXPECT_TRANSPORT` is unknown or contradicts `NCCL_P2P_DISABLE`, `NCCL_P2P_LEVEL` or `NCCL_SHM_DISABLE`",
			"Rank variables are inconsistent: bad `BURNIN_RANK`/`BURNIN_NRANKS`, empty `BURNIN_ROOT_HOST`, unknown `BURNIN_ROLE`, or client without `BURNIN_PEER_HOST`",
			"`RLIMIT_MEMLOCK` cannot be read or is too low for cross-node NCCL buffer registration",
			"`BURNIN_VARIANT_COLLECTIVE`, the message-size sweep, or the configured ports are invalid",
			"The rendezvous fails: port bind, peer never arrives or aborts, or the bootstrap handle is not published or resolved",
			"The harness fails before printing results, including transport-buffer registration failures",
			"The harness output yields no usable measurement, or rank 0 never reports its miscompare count",
		},
	},
	"nccl-rocm": {
		Summary: "Runs an RCCL all-reduce across two nodes or a group over TCP, or a chosen collective across a node's GPUs, measuring bus bandwidth and checking correctness.",
		Fails: []string{
			"The cross-node all-reduce returns an element not equal to the rank count at any swept message size",
			"The Node-scope collective returns any element differing from its expected value on any device",
		},
		Skips: []string{
			"Node scope (no `BURNIN_ROLE`, no `BURNIN_NRANKS`) on a node with fewer than two HIP devices",
		},
		Errors: []string{
			"A `BURNIN_*` or `NCCL_PAIR_*` integer variable is malformed, or `BURNIN_NCCL_EXPECT_TRANSPORT` is unknown",
			"The message-size sweep or `BURNIN_VARIANT_COLLECTIVE` is invalid",
			"Fewer than two ranks, a rank out of range, or a non-root rank with no root host",
			"No usable HIP device at Pair or Group scope",
			"The readiness listener cannot open, or the bootstrap handle cannot be published or fetched",
			"Any HIP or RCCL API call fails",
			"No message size produces a timed result in the cross-node sweep",
		},
	},
	"node-cycle": {
		Summary: "Performs one disruptive action per pod (BMC power cycle, systemd reboot, or repeated link flap) to catch parts that fail to re-enumerate or retrain afterwards.",
		Fails: []string{
			"A flapped interface does not return to `operstate=up` with carrier within the link timeout (`linkFlapFailures` > 0)",
		},
		Errors: []string{
			"`BURNIN_CYCLE_ACTION` is not `power-cycle`, `reboot` or `link-flap`, or the runner panics",
			"Power cycle: `BURNIN_CYCLE_RESET_TYPE` is invalid, the endpoint is not plain https, or Redfish credentials are missing",
			"Power cycle: the BMC is unreachable, refuses credentials, lists zero or several systems, or lacks the reset action",
			"Power cycle: the BMC does not advertise the requested ResetType, or rejects the reset POST",
			"Reboot: the host's PID 1 cannot be read or is not systemd, or signalling it fails",
			"Reboot: systemd accepted the signal but the host is still up a day later",
			"Link flap: the interface is `lo`, absent, not up with carrier, carries the default route, or holds a protected node IP",
			"Link flap: `BURNIN_CYCLE_PROTECTED_IPS` is empty or invalid, setting the link fails, or the run is interrupted",
		},
	},
	"power-swing": {
		Summary: "Swings a correctness-checked GPU load on and off, or in synchronised millisecond pulses, to expose VRM and PSU power-delivery transients after load steps.",
		Fails: []string{
			"Soak mode: the GEMM returns miscompares or non-finite values under the duty-cycled load",
			"Soak mode: a device is lost mid-soak after completing iterations",
			"Soak mode: a fatal kernel-log Xid event names a device under test",
			"Pulse mode: a device is lost or needs a reset, or an Xid names a device under test",
			"Pulse mode: an uncorrectable ECC error occurs during the load steps",
			"Pulse mode: the enforced power limit drops below its idle value",
			"Pulse mode: a hardware-slowdown or power-brake throttle asserts that was not asserted at idle",
			"Pulse mode: the self-checking FMA kernel returns a miscompare or non-finite result",
		},
		Skips: []string{
			"No accelerator is visible to the container",
			"A device has MIG enabled (soak mode: only when no other device fails or errors)",
		},
		Errors: []string{
			"`BURNIN_POWER_SWING_MODE` is neither `soak` nor `pulse`, or an environment variable is malformed",
			"`BURNIN_DURATION_SECONDS` is too short for two full on+off cycles",
			"A `BURNIN_SYNC_*` schedule is invalid, conflicts with per-node on/off settings, or its start has already passed",
			"`BURNIN_RESOURCE_LIMITS` is malformed or disagrees with the visible device count, or `cudaGetDeviceCount` fails",
			"NVML (`libnvidia-ml.so.1`) is missing or `nvmlInit` fails while an accelerator is visible",
			"Device setup, allocation, reference GEMM or first kernel launch fails",
			"No iterations complete, or mean utilization under load falls below the credible floor",
			"Pulse mode: an uncorroborated CUDA error, fewer than the minimum steps, or a failed group start barrier",
		},
	},
	"power-swing-rocm": {
		Summary: "Alternates a correctness-checked SGEMM on and off on AMD parts and watches each ramp for clock dips or power spikes from a VRM or PSU that cannot keep up",
		Fails: []string{
			"A result element miscompares against the reference or is non-finite under load (`miscompares`, `nonfinite_count`)",
			"A device stops responding after completing at least one iteration; the soak stops at that fault (`device_lost`)",
			"A fatal kernel-log event (amdgpu reset or uncorrectable RAS) is attributed to a device under test",
		},
		Skips: []string{"No accelerator is visible to the container (`POWER_SWING_SKIP`)"},
		Errors: []string{
			"`BURNIN_NRANKS` is set: a Group-scope run, and this image has no rack start barrier",
			"An environment variable such as `BURNIN_POWER_SWING_ON_SECONDS`, `BURNIN_LOAD_RAMP_SECONDS` or `BURNIN_SOAK_MEMORY_FRACTION` is malformed",
			"`BURNIN_DURATION_SECONDS` is shorter than two full on+off cycles",
			"`hipGetDeviceCount` fails, or `BURNIN_RESOURCE_LIMITS` is malformed or disagrees with the visible device count",
			"The image carries no device code for the part's gfx target",
			"HIP setup fails: device properties, allocation, stream or event creation, operand fill or reference GEMM",
			"A launch or kernel fails before the device's first completed iteration, or no device completes any iteration",
		},
	},
	"redfish-oob": {
		Summary: "Polls a BMC or rack manager over Redfish for PSU, fan, sensor, leak, CDU and coolant health, firmware and event logs that no in-band runner can see",
		Errors: []string{
			"`BURNIN_REDFISH_ENDPOINT` is not a bare `https://host[:port]` URL",
			"`BURNIN_REDFISH_USERNAME` or `BURNIN_REDFISH_PASSWORD` is empty, or `BURNIN_REDFISH_CA_BUNDLE` holds no PEM certificate",
			"The service root cannot be read: TLS verification failure, credentials refused with HTTP 401/403, or a network error",
			"Discovery is incomplete: a resource the service links cannot be read or points to another host",
			"No sample in the window reads any class",
			"The runner panics",
		},
	},
	"tcp-baseline": {
		Summary: "Measures plain TCP throughput, retransmits and RTT between a node pair with iperf3, telling fabric faults apart from node networking or RDMA configuration faults",
		Fails:   []string{"iperf3 completes but measures no throughput (`tcpThroughputGbps` of zero)"},
		Skips: []string{
			"`BURNIN_RANK` is set without `BURNIN_ROLE`, so this is a Group execution (`TCP_BASELINE_SKIP`)",
			"`BURNIN_ROLE` is unset, so the pod is not half of a Pair",
			"The only route to the peer is the default-route interface, confirmed in the host network namespace",
			"The server reports that the client's connection landed on its management interface",
		},
		Errors: []string{
			"`BURNIN_ROLE` is neither `server` nor `client`, a client has no `BURNIN_PEER_HOST`, or `iperf3` is missing",
			"`/proc/net/route` is unreadable, there is no default route, or the interface reaching the peer cannot be determined",
			"`TCP_BASELINE_INTERFACE` names the management interface, or the management route is seen outside the host network namespace",
			"The guard handshake on `TCP_BASELINE_GUARD_PORT` fails, or the server refuses its path with an error",
			"No listener appears on the iperf3 port within 120 s",
			"iperf3 fails, times out, writes unparsable JSON or reports an error in its JSON",
			"The iperf3 server fails to start or exits badly",
		},
	},
	"thermal-soak": {
		Summary: "Holds a correctness-checked GEMM on every NVIDIA device for the whole window, catching cooling faults that throttle the part and silicon that miscomputes once hot",
		Fails: []string{
			"A result element miscompares against the reference or is non-finite; the soak stops at the first fault (`miscompares`, `nonfinite_count`)",
			"A device stops responding after completing at least one iteration (`device_lost`)",
			"A fatal kernel-log event (Xid) is attributed to a device under test",
			"The part throttled to protect itself at least once (`throttle_count`)",
			"Sustained SM clock falls below `THERMAL_SOAK_MIN_CLOCK_PCT` (default 60) percent of rated boost",
			"Peak temperature exceeds `THERMAL_SOAK_MAX_TEMP_C`, when that ceiling is set (off by default)",
		},
		Skips: []string{
			"No accelerator is visible to the container (`THERMAL_SOAK_SKIP`)",
			"A device has MIG enabled and no other device fails or errors",
		},
		Errors: []string{
			"An environment variable such as `BURNIN_DURATION_SECONDS`, `THERMAL_SOAK_MIN_CLOCK_PCT` or `BURNIN_LOAD_RAMP_SECONDS` is malformed",
			"`cudaGetDeviceCount` fails for a reason other than no device, such as a missing driver or `--gpus`",
			"`BURNIN_RESOURCE_LIMITS` is malformed or disagrees with the visible device count",
			"`libnvidia-ml.so.1` cannot be opened or `nvmlInit` fails while an accelerator is visible",
			"Device setup fails: properties, NVML handle, memory allocation, stream, operand fill or reference GEMM",
			"A launch or kernel fails before the device's first completed iteration, or no device completes any iteration",
			"Mean device utilization under load is below 50 percent, so readings are not attributable to the test",
		},
	},
	"thermal-soak-rocm": {
		Summary: "Holds a correctness-checked SGEMM on every AMD device for the whole window, catching parts that overheat against their class ceiling, collapse in clock or miscompute",
		Fails: []string{
			"A result element miscompares against the reference or is non-finite under load (`miscompares`, `nonfinite_count`)",
			"A device stops responding after completing at least one iteration; the soak stops at that fault (`device_lost`)",
			"A fatal kernel-log event (amdgpu reset or uncorrectable RAS) is attributed to a device under test",
			"Peak edge, junction or memory temperature exceeds its class ceiling; `THERMAL_SOAK_MAX_TEMP_C` overrides the edge ceiling only",
			"Sustained clock falls below `THERMAL_SOAK_MIN_CLOCK_PCT` (default 40) percent of the DPM ladder top",
		},
		Skips: []string{"No accelerator is visible to the container (`THERMAL_SOAK_SKIP`)"},
		Errors: []string{
			"An environment variable such as `BURNIN_DURATION_SECONDS`, `SOAK_MATRIX_N`, `THERMAL_SOAK_MAX_TEMP_C` or `BURNIN_LOAD_RAMP_SECONDS` is malformed",
			"`hipGetDeviceCount` fails, or `BURNIN_RESOURCE_LIMITS` is malformed or disagrees with the visible device count",
			"The image carries no device code for the part's gfx target",
			"HIP setup fails: device properties, allocation, stream or event creation, operand fill or reference GEMM",
			"A launch or kernel fails before the device's first completed iteration, or no device completes any iteration",
			"A device that ran yields no temperature reading from hwmon",
			"A device that ran yields no clock reading from `pp_dpm_sclk`",
		},
	},
	"vram-pattern": {
		Summary: "Writes known patterns over nearly all free device memory on each NVIDIA accelerator and reads every word back, catching stuck bits, coupling faults and address-line aliasing",
		Fails: []string{
			"Any word reads back wrong under any pattern in any round (`vram_miscompares`), including faults injected by `BURNIN_VRAM_INJECT_FAULTS`",
			"An uncorrectable ECC error (`cudaErrorECCUncorrectable`) surfaces during a fill or verify pass",
		},
		Skips: []string{
			"No accelerator is visible to the container (`VRAM_PATTERN_SKIP`)",
			"A device is integrated, so its memory is host RAM, and no other device fails or errors",
		},
		Errors: []string{
			"`BURNIN_DURATION_SECONDS`, `BURNIN_VRAM_RETENTION_S`, `BURNIN_VRAM_SEED` or `BURNIN_VRAM_INJECT_FAULTS` is malformed, or `BURNIN_VRAM_FRACTION` is not a number",
			"`cudaGetDeviceCount` fails for a reason other than no device",
			"`BURNIN_RESOURCE_LIMITS` is malformed or disagrees with the visible device count",
			"Device properties, context creation or `cudaMemGetInfo` fails",
			"Free memory is no more than the 512 MiB reserve",
			"No range of the working set, nor the counter block or stream, can be allocated",
			"A CUDA error other than uncorrectable ECC stops a fill or verify pass",
		},
	},
	"vram-pattern-rocm": {
		Summary: "Writes known patterns over nearly all free device memory on each AMD accelerator and reads every word back, catching stuck bits, coupling faults and address-line aliasing",
		Fails: []string{
			"Any word reads back wrong under any pattern in any round (`vram_miscompares`), including faults injected by `BURNIN_VRAM_INJECT_FAULTS`",
			"An uncorrectable ECC error (`hipErrorECCNotCorrectable`) surfaces during a fill or verify pass",
		},
		Skips: []string{
			"No accelerator is visible to the container (`VRAM_PATTERN_SKIP`)",
			"A device is an integrated APU, so its memory is host RAM, and no other device fails or errors",
		},
		Errors: []string{
			"`BURNIN_DURATION_SECONDS`, `BURNIN_VRAM_RETENTION_S`, `BURNIN_VRAM_SEED` or `BURNIN_VRAM_INJECT_FAULTS` is malformed, or `BURNIN_VRAM_FRACTION` is not a number",
			"`hipGetDeviceCount` fails, or `BURNIN_RESOURCE_LIMITS` is malformed or disagrees with the visible device count",
			"The image carries no device code for the part's gfx target",
			"Device properties, context creation or `hipMemGetInfo` fails",
			"Free memory is no more than the 512 MiB reserve",
			"No range of the working set, nor the counter block or stream, can be allocated",
			"A HIP error other than uncorrectable ECC stops a fill or verify pass",
		},
	},
	"xpu-diag": {
		Summary: "Runs Intel XPU Manager's `xpu-smi diag` on one device and judges its per-component JSON results itself, catching parts the vendor diagnostic reports as failed",
		Fails:   []string{"Any entry in the diagnostic's `component_list` reports FAIL (`tests_failed`)"},
		Errors: []string{
			"`xpu-smi diag` runs past `BURNIN_DURATION_SECONDS` (default 600)",
			"`xpu-smi diag` writes nothing to stdout, for example because the binary is missing or crashed",
			"The output is not valid JSON",
			"The JSON carries a non-zero top-level `errno`, a machinery failure such as a bad device or level",
			"The JSON lists no components",
			"A component is unfinished or reports UNKNOWN, and no component reports FAIL",
		},
	},
}

// operatorDerived are registered metrics no runner prints: the operator
// computes them from what runners reported, or from the run itself. Each value
// says where.
var operatorDerived = map[string]string{
	"biosVersionConformant":           "pkg/verdict (manifest conformance)",
	"bmcFirmwareVersionConformant":    "pkg/verdict (manifest conformance)",
	"gpuInforomVersionsConformant":    "pkg/verdict (manifest conformance)",
	"gpuVbiosVersionsConformant":      "pkg/verdict (manifest conformance)",
	"nicFirmwareVersionsConformant":   "pkg/verdict (manifest conformance)",
	"nvmeFirmwareRevisionsConformant": "pkg/verdict (manifest conformance)",
	"manifestNonConformant":           "pkg/verdict (manifest conformance)",
	"manifestDetail":                  "pkg/verdict (manifest conformance)",
	"cycleFailures":                   "internal/controller (node cycling)",
	"cycleReadyMaxS":                  "internal/controller (node cycling)",
	"cyclesCompleted":                 "internal/controller (node cycling)",
	"fingerprintDrifted":              "internal/controller (fingerprint manifest)",
	"inventoryChangeDetail":           "internal/controller (fingerprint manifest)",
	"inventoryChangedComponents":      "internal/controller (fingerprint manifest)",
}
