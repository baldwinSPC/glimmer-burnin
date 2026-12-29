# Qualification coverage

What the suite stresses, what it measures while it does, what can fail a node,
and what is still missing. This covers each component class of a GPU node and
rack, per vendor where the two paths differ.

The target platforms are RTX PRO 6000 Blackwell, HGX H100/H200, HGX B300,
GB300 NVL72, Instinct MI300X/MI325X/MI355X, and AMD Helios.

**Snapshot.** This page describes `main`. It names no open pull request: when
one merges, update the row it changed in the same change. The gap column links
the issue that owns each gap. A gap with no issue is a bug in this page.

**How to read the tables.**

- **Stress**: the runners that put load on the component (`runners/<name>`).
  *Observe* means read without load.
- **Telemetry**: the source and when it is read: **B** before, **D** sampled
  during (with the interval), **A** after. *B/A* means a delta across the
  test window with nothing in between.
- **Gates**: what can turn a node Failed.
  - *Runner* means the runner itself exits 1.
  - *Sample* means a shipped `config/samples/*.yaml` threshold.
  - *Recorded* means emitted as a metric or evidence that nothing gates by
    default. A site can still gate it in its own profile.
- **Verification**: almost every runner README still says "not verified on
  hardware" for the data-centre parts, and most kinds added since v0.10 have
  no published image. The coverage below is what the code does, not what has
  been proven on a B300 or an MI355X.

Two things span every row. A profile's `spec.faultWatch` runs `host-health`
in its run-scoped mode for the **whole run**, so kernel-log faults, AER, NIC
and InfiniBand link state, AMD RAS, EDAC and NVML counters are windowed over
every test, not just read at idle ([concepts](concepts.md#burninprofile)).
Under `burnin run`, one node sampler reads CPU, DRAM, NVMe, NIC and thermal
zones under every test and files a `node-telemetry.jsonl` beside its results
([node telemetry](node-telemetry.md)). The operator merges the same `node*`
metrics only when the profile sets `spec.nodeAgent` and the node agent runs on
the node ([node agent](node-agent.md#test-windows-node-metrics-in-a-cluster)).

---

## Summary: the biggest gaps

1. **Nothing here is proven on data-centre hardware.** The link soaks, the
   SM10x compute-smoke image, hpl-mxp, rvs-diag and most `-rocm` runners are
   built in CI and unpublished. The five published `-rocm` images (`v0.1.0`)
   were qualified on a Strix Halo APU only ([AMD](vendors/amd.md)). Tracked per platform in #648, #661, #772 and
   #773.
2. **NVSwitch and the scale-up domain are only partially observed.** `p2p-link-soak` holds
   every peer link of a node and reads NVLink or XGMI error counters, and runner
   source (`p2p-link-soak`, `gpu-burn`, `power-swing`, `thermal-soak`) watches
   for fatal NVSwitch SXids in the kernel log, but nothing reads a switch tray
   or an NVL72 domain yet. Tracked in #679, #660 and #675.
3. **In a cluster the node series needs the node agent.** The operator does
   not sample the node itself. Without `spec.nodeAgent` and the agent
   (`burnin agent`) on the node, its CPU, DRAM, NVMe and NIC have no series
   under load, and a profile gating a `node*` metric fails closed there. No
   shipped sample gates one. Tracked in #949 and #647.
4. **Scale-out congestion and optics are recorded, not gated.** Every fabric
   runner reads port counters before and after, and `fabric-soak` per window,
   but only the error class gates by default. FEC, BER, DOM and PFC/ECN have no
   default ceiling. Tracked in #948.
5. **Corrected errors have no ceiling.** Corrected ECC, corrected EDAC and
   machine checks, and the node-level counters are evidence only, because no
   fleet here has measured one ([fault gates](thresholds.md#fault-gates-what-fails-a-node-and-where)).
   Without the node agent (`spec.nodeAgent`), NVMe SMART still needs
   `CAP_SYS_ADMIN`, which a BurnInTest cannot grant; with the node agent,
   `host-health` reads SMART unprivileged through `/v1/nvme/smart`
   ([node agent](node-agent.md)).
6. **Rack power and cooling are read but not yet run under rack load.** Shelf
   power and phase balance, supply input, fans and sensors against their own
   thresholds are read; coolant floors and phase limits are site-set with no
   default, and a rack manager is read from every tray's pod rather than once
   per rack. Tracked in #954 and #686.

---

## Component matrix

### GPU compute: SMs/CUs, tensor and matrix cores

| | NVIDIA | AMD |
|---|---|---|
| Stress | `gpu-burn`, `thermal-soak`, `power-swing`: FP32 SGEMM N=8192 on CUDA cores, every GPU, full window. `clockprobe`: register FMA chain. `compute-smoke`: NVFP4 tensor-core burst, SM12x; the `compute-smoke-sm10x` image covers B200/B300/GB200/GB300. `gemm-sweep`: fp4/fp8/bf16/tf32/fp64, duration-bounded (`gemm-sweep-sm10x` adds the SM10x FP4/FP8 path in tree). `dcgm-diag` r1–r4. Sustained tensor-core load: `hpl-mxp`. | `gpu-burn-rocm` family: fp32 SGEMM, no MFMA. `clockprobe-rocm`: FMA chain. `compute-smoke-rocm`: MFMA (CDNA) or WMMA (gfx11) burst. `gemm-sweep-rocm`: MFMA, with fp64 on VALU. `rvs-diag`: the ROCm Validation Suite. Sustained matrix load: `hpl-mxp` (rocHPL-MxP). |
| Telemetry | NVML every 250 ms in the soak (SM/mem clock, GPU and memory temperature, power, T.limit margin, fan, violation time, utilisation, throttle mask), 100 ms in clockprobe. compute-smoke reads none. dcgm-diag runs `dcgmi dmon` every 5 s. | sysfs every 250 ms (`pp_dpm_sclk`, hwmon by label, `power1_average`, `gpu_metrics` throttle). compute-smoke-rocm reads none. |
| Gates | Runner: miscompare, non-finite, device lost (a kernel hung past the hang watchdog is an Error, not a Fail). thermal-soak also fails on throttle and clock below 60%. clockprobe fails on clock floor, rated memory clock and catalog mismatch. Sample: `miscompares`, `nonfiniteCount`, `sustainedClockPct`, `throttleEvents`, `diagTestsFailed`. | Runner: miscompare, non-finite, kmsg fatal, an amdgpu RAS ue or de rise. thermal-soak-rocm also fails on a per-class temperature ceiling and clock below 40%. Sample (`predicted-mi3*-8`): `miscompares`, `deviceCount`. |
| Recorded | `tflops`, `achieved_tflops`, throttle classification, `pd_wedge_suspected`. | TFLOPS, throttle counts (never gated). |
| Gaps | `gemm-sweep-sm10x` hardware verification (#651). DCGM levels 3–4 (#659). | No MFMA soak. FP64 MFMA untested. Throttle residency (#663). |

### HBM / VRAM

| | NVIDIA | AMD |
|---|---|---|
| Stress | `vram-pattern`: about 90% of free VRAM, walking, checkerboard, address and random patterns, a 30 s hold, 300 s rounds. `memory-bw`: nvbandwidth copy engines plus a managed triad. The soak touches about 1 GiB, or most of HBM with `BURNIN_SOAK_MEMORY_FRACTION` (full-HBM mode). | `vram-pattern-rocm`. `memory-bw-rocm`: h2d/d2h/d2d, a STREAM triad and an all-pairs peer matrix. The soak core takes the same `BURNIN_SOAK_MEMORY_FRACTION`. |
| Telemetry | Soak: volatile ECC B, then every 15 s, then A, and memory temperature. vram-pattern, memory-bw, clockprobe and gemm-sweep: ECC, row remap, PCIe link and Xid around the window (`mem_health.h`). `host-health` (idle, B/A within 15–30 s): ECC lifetime and volatile, retired pages, remapped rows. dcgm-diag: aggregate SBE/DBE and remapped-row deltas. | Every `-rocm` runner: amdgpu RAS ue/ce/de per block around the run, or per soak window (`amd_ras.h`). host-health: per-card RAS, deferred errors, `gpu_vram_bad_pages` against the driver's threshold. HBM temperature only if hwmon exposes `mem`. |
| Gates | Runner: pattern miscompare, uncorrected ECC and fatal Xid around the four runners above. Sample: `vramMiscompares`, `vramCoveragePct`, `eccErrors`, `eccUncorrected`, `eccUncorrectedLifetime`, `remappedRowsFailure`, `remappedRowsPending`, `soakMemoryCoveragePct` (`nvidia-memory-coverage`), memory-bw bandwidth floors. | Runner: pattern miscompare, RAS ue or de rise. gpu-burn-rocm: `eccUncorrected`. host-health: `eccUncorrectedLifetime`. Sample: `memoryBandwidthGBs` floors (predicted). |
| Recorded | Corrected ECC (an opt-in ceiling is commented in `nvidia-memory-coverage`), dcgm-diag remap delta. | Corrected RAS, bad pages. |
| Gaps | No measured corrected-ECC ceiling (#952). | HBM coverage on real parts (#667). Per-block RAS signatures in the kernel log (#665). |

### GPU clocks, power and thermals

| | NVIDIA | AMD |
|---|---|---|
| Stress | `thermal-soak` (sustained), `power-swing` (10 s/10 s duty, or a 100 ms pulse train synchronised across devices and racks), `clockprobe`. A segmented soak with `soak.thermalCycle` alternates load, cool-down and a health test, optionally with a power cycle ([soaks](soaks.md#thermal-and-power-cycling)). | `thermal-soak-rocm`, `power-swing-rocm` (duty cycle), `clockprobe-rocm`, and the same thermal cycling. |
| Telemetry | NVML every 250 ms (20 ms in pulse mode): SM/mem clock, GPU and memory temperature, power, enforced and default limit, T.limit margin, fan, violation time, PCIe link and replay, throttle mask with per-reason counts. clockprobe checks max clocks and limits against the hardware catalog. | hwmon temperatures by label (edge, junction, mem), `power1_average`/`_input`, `pp_dpm_sclk`, `gpu_metrics` throttle mask and residency (v1.x/v3.0), and in clockprobe-rocm `power1_cap` vs default. No fan. |
| Gates | Runner: thermal-soak throttle and clock floor, and an optional temperature ceiling. clockprobe clock floor and spec check. power-swing pulse mode: power-cap drops, HW slowdown, lost devices. Sample: `sustainedClockPct`, `throttleEvents`, `gpuTempC`, `pulse*`. Baseline-free gates compare a node's devices with each other and with the limits they report (`burnin profile generate`). Thermal cycling: `thermalSwingMinC`, `thermalCyclesCompleted`, and any device or ECC change between cycles. | Runner: thermal-soak-rocm per-class ceilings (gfx942/950/90a: edge 90, junction 100, mem 95) and clock below 40%. clockprobe-rocm clock floor. Sample: none for thermal-soak-rocm. |
| Recorded | All power-swing duty-mode `swing_*` metrics, `power_limit_ratio_pct`. | power-swing-rocm swing figures. `swing_new_throttle_events` is hard-coded to `n/a`. |
| Gaps | Power limit vs model (#655). Rack transients on hardware (#686). | gpu_metrics temperatures, throttle residency, power cap, per-model thresholds (#663). AMD catalog has no clock or power values (#775). |

### NVLink / XGMI (scale-up links)

| | NVIDIA | AMD |
|---|---|---|
| Stress | `p2p-link-soak`: every directed peer link for the whole window, every word verified. `memory-bw` peer read/write copy engines. `nccl` at Node scope. | `p2p-link-soak-rocm` over XGMI. `memory-bw-rocm` all-pairs peer matrix. `nccl-rocm` at Node scope. |
| Telemetry | p2p-link-soak: NVML NVLink replay, recovery, CRC and ECC counters B/A (`p2pLinkErrors`), per-link bandwidth per window. `ncclTransport` is parsed from the NCCL log. | p2p-link-soak-rocm: `xgmi_wafl_err_count` ue/de/ce B/A. `collective_bw.h` recognises an XGMI transport in the RCCL log. |
| Gates | Runner: a corrupted word or a fatal kernel event (Xid 74); a pair with no peer path is an Error. Sample: `peerRead/WriteBandwidthGBs` (predicted HGX/GB300), `ncclTransportMatches`, `miscompares`. | Runner: a corrupted word. `p2pLinkUncorrectedErrors` is opt-in. Sample: `miscompares`. |
| Gaps | Switch-side counters and hardware verification of SXid capture (#679, #660). Collectives with every GPU per rank on hardware (#677). Hardware runs (#941). | Hardware runs (#941, #667). |

### NVSwitch, switch trays and the scale-up domain

| | NVIDIA (HGX, NVL72) | AMD (Helios) |
|---|---|---|
| Stress | Indirect only, through NCCL and peer copies on a node. Across an NVL72 domain only through `config/samples/dra-imex-group.yaml` (DRA claims and an IMEX channel, #675), not yet run on hardware. | None (UALink). |
| Telemetry | Kernel-log fatal SXid capture in soak and `p2p-link-soak` source; switch-tray firmware and health are not read in-band. | None. |
| Gaps | Switch tray health through NMX or Redfish, and SXid hardware verification (#679). NVSwitch and tray firmware inventory (#955). ComputeDomains are referenced, not created by the operator (#675). | Vendor-neutral scale-up link reader (#685). |

### PCIe: GPU and NIC root ports, switches, retimers

| Row | Coverage |
|---|---|
| Stress | `pcie-link-soak` (both vendors): host-to-device and device-to-host copies on every device for the whole window. `memory-bw`/`memory-bw-rocm` h2d/d2h (short). `gpudirect-rdma` (NIC to GPU). `gpudirect-storage` (NVMe to GPU, NVIDIA). |
| Telemetry | pcie-link-soak: speed and width at both ends of each link, read while a copy is in flight, and AER at both ends. `host-health` (idle, or run-scoped under `faultWatch`): AER counters, NVIDIA PCIe replay, link width and generation deficit. NVML link gen/width and replay in the soak and around memory-bw. `fingerprint-probe` (one-shot): link width current vs max for GPU, NIC, NVMe and upstream ports, plus per-device AER. dcgm-diag: replay counter every 5 s. |
| Gates | Runner and sample (`pcie-link-soak`): `pcieLinkDowngrades`, `pcieAerUncorrectable`, `pcieCopyMiscompares`. Sample: `pcieReplayErrors` (host-health), `pcieAerFatal`, `pcieLinkWidthDeficit`, `pcie<Class>LinksDegraded` and `pcie<Class>LinksUnknown` for GPU (width only), NIC and NVMe (fingerprint-probe), `h2d`/`d2h` floors. |
| Recorded | AER correctable totals, dcgm-diag replay delta, gen deficit, pcie-link-soak bandwidth floor and correctable rate (calibrate, then gate). |
| Gaps | Retimers and PCIe switches are visible only as upstream ports; nothing reads switch-port counters beyond AER. Hardware runs (#942). |

### CPU cores and caches

| Row | Coverage |
|---|---|
| Stress | `cpu-bench`: an 8-chain FMA, run single-core, all-core, per core and per NUMA node, with AVX-512 if present. Results are compared across cores. `cpu-soak` holds the load for a window. |
| Telemetry | `k10temp`/`coretemp` peak every 1 s, or the ACPI thermal zone on arm64. RAPL or `amd_energy` B/A. `thermal_throttle` core and package counts B/A. Machine checks in the kernel log during the run (`pkg/kernsig`). `fingerprint-probe`: microcode, governor, SMT, boost (one-shot). |
| Gates | Runner and sample: `fmaCoreMismatches`, STREAM verification, an uncorrected machine check. Platform gates (`smtActive`, `cpuMicrocodeMin`, and others) are commented out in `fingerprint-probe.yaml`. |
| Recorded | Every GFLOPS figure, per-core spread, `cpuPackagePowerW`, `cpuPackageTempPeakC`, throttle deltas, corrected machine checks. |
| Gaps | Grace sensors on hardware (#951). Slow-core and cache sizing (#721). |

### DRAM, ECC and NUMA bandwidth

| Row | Coverage |
|---|---|
| Stress | `memory-stress`: stressapptest over 70% of available memory, per NUMA node. `memory-retention`: 0xFF/0x00 hold for about 30 min per pattern. `cpu-bench`: STREAM flat and per node. |
| Telemetry | memory-stress and memory-retention: EDAC `mc*/{ce,ue}_count` and per-DIMM counts B/A (one `edac.go`, shared with host-health). EDAC is windowed over the whole run under `faultWatch`. cpu-bench: DIMM population from EDAC or SMBIOS (one-shot). `fingerprint-probe`: SMBIOS type 17 (count, speed). |
| Gates | Runner: stressapptest incidents and miscompares, `retentionBitFlips`, a SIGBUS with an uncorrected error. Sample: `memoryErrors`, `miscompares`, coverage, `dimmUncorrectedDelta` (`node-acceptance`; fails closed with no EDAC driver), `dimmsBelowRatedSpeed`. `dimmCount` is commented out. |
| Recorded | `edacCeDelta`, per-DIMM corrected deltas, bandwidth. |
| Gaps | Unpopulated channel (#721). An EDAC series under the operator without the node agent (#949). |

### NICs, InfiniBand and RoCE, including optics

| Row | Coverage |
|---|---|
| Stress | `ib-write-bw` (60 s, Pair). `gpudirect-rdma` (Pair, every GPU with a NUMA-local NIC, dma-buf preferred over `nvidia_peermem`). `fabric-soak`: repeated `ib_write_bw`, 3600 s in 20 s windows, rotating rails and directions. `fabric-bw`: libfabric bandwidth over any provider. `nccl`: Pair or Group AllReduce over IB/RoCE, a size sweep lasting seconds. `tcp-baseline`: iperf3 on non-management interfaces. |
| Telemetry | Every fabric runner (`ib-write-bw`, `gpudirect-rdma`, `nccl`, `fabric-bw`, `fabric-soak`) reads the shared fabric counters B/A: RDMA port and `hw_counters`, ethtool statistics (per-priority pause, FEC, PHY errors) and module DOM. fabric-soak also reads them per window and files a bandwidth `telemetry.jsonl`. `host-health` (idle): netdev errors, NIC hwmon temperature, devlink health, 14 IB PMA counters. `fingerprint-probe` (one-shot): port state and rate, FEC/BER, optic DOM alarms (needs `CAP_NET_ADMIN`), LLDP cabling, NIC firmware. |
| Gates | Runner: fabric-soak `soakFailedIterations`; a counter that went backwards or vanished is an Error. Sample: `fabricErrorDelta` (`fabric-soak`, `pair-network-acceptance`), `linkErrorEvents`, `serverLinkErrorEvents`, `bandwidthGbps`, `busBandwidthGBs`, `p99LatencyUs`, `fecUncorrectableBlocksDelta` and `opticAlarms` (fingerprint-probe). Runner: host-health `nicLinkDownEvents`. `ibPortsNotActive`, `ibPortRateMinGbps` and `preFecBer` are commented out. |
| Recorded | Congestion, FEC and DOM figures, every gpudirect-rdma and tcp-baseline metric, fabric-soak min, spread and imbalance. |
| Gaps | Default ceilings for congestion, FEC/BER and DOM (#948). NCCL with RoCE and multi-node on AMD (#345). dma-buf GPUDirect is implemented and not yet verified on hardware (#656). Helios NIC and Ultra Ethernet (#685). |

### Storage and NVMe

| Row | Coverage |
|---|---|
| Stress | `disk-io`: O_DIRECT sequential write with fsync and verified read-back, then 4 KiB random reads at QD32. `disk-soak` holds the load for a window. `gpudirect-storage`: NVMe-to-GPU writes and reads through the host's cuFile, every word verified (NVIDIA). |
| Telemetry | disk-io: SMART log B/A (critical_warning, media_errors, percentage_used, spare, unsafe shutdowns, error log, temperature), unreadable without `CAP_SYS_ADMIN`. Firmware revision and hwmon temperature. `host-health` reads NVMe SMART unprivileged through `burnin agent` (`/v1/nvme/smart`) when `spec.nodeAgent` is configured. `fingerprint-probe`: NVMe firmware and link width. |
| Gates | Runner and sample: `ioErrors`, read-back mismatch. gpudirect-storage: `gdsMiscompares`, `gdsHostMiscompares`, `gdsIoErrors`; no direct path is an Error. `nvmeCriticalWarning` and `nvmeMediaErrorsDelta` are opt-in. |
| Recorded | Every SMART value, bandwidth, latency, the GDS bandwidth floor. |
| Gaps | An AMD GDS path (hipFile, #944). |

### BMC, Redfish sensors, PSUs and fans

| Row | Coverage |
|---|---|
| Stress | Observe, out of band: `redfish-oob`, polled every 30 s (minimum 5 s), optionally `concurrentWith` a load test. |
| Telemetry | Chassis `PowerSubsystem`/`Power` (PSU health, redundancy, output watts, giving an imbalance figure). `ThermalSubsystem`/`Thermal` (fan health, intake temperature). `Sensors` (Critical, intake). `LogServices` entries (new Critical/Warning). `UpdateService/FirmwareInventory` B/A. Since #954: PSU `LineInputStatus` and input voltage, PSU firmware, fans against their own sensor's lower thresholds, every sensor against its own critical thresholds, `ThermalMetrics` intake, `EnvironmentMetrics` power. Tested against DMTF mockups only. |
| Gates | Sample: `redfishSampleFailures`, `psuUnhealthy`, `psuRedundancyDegraded`, `fanUnhealthy`, `sensorsCritical`, `selCriticalNew`, `psuInputOutOfRange`, `fanBelowLowerThreshold`, `sensorsBeyondThreshold`. `inletTempMaxC` and `psuImbalancePct` are opt-in. |
| Recorded | `selWarningNew`, `chassisPowerMaxW`, `psuFirmwareVersions`, the `rack-oob.jsonl` series. |
| Gaps | A run on a real BMC (#954). |

### Liquid cooling: CDU, cold plates, leak detection

| Row | Coverage |
|---|---|
| Stress | Indirect, through GPU soaks run concurrently with `redfish-oob`. |
| Telemetry | redfish-oob: `ThermalEquipment/CDUs` (status, coolant flow, supply temperature, delta-T), `LeakDetection` and `LeakDetectors`, chassis `CoolantConnectors`. Per-GPU cold-plate temperature is GPU or junction temperature only. |
| Gates | Sample: `leakDetectorsTriggered`, `leakDetectorFaults`, `cduUnhealthy`. Flow, delta-T and supply ceilings are opt-in with no default. |
| Recorded | `coolantFlowMinLpm`, `coolantDeltaTMaxC`, `coolantSupplyTempMaxC`; per tray `trayCoolantSupplyTempMaxC`, `trayCoolantReturnTempMaxC` (opt-in, site-set). |
| Gaps | Rack-manager CDUs on NVL72 and Helios, read on hardware; a once-per-rack mode (#954). |

### Power shelves and rack power

| Row | Coverage |
|---|---|
| Stress | `power-swing` pulse mode, synchronised across a rack on a shared clock (`power-pulse-rack.yaml`). Rack limits, a per-rack ramp and `BurnInFacilityCeiling` (node, watt and ramp bounds per power domain, waiters served oldest first) bound concurrent load ([concepts](concepts.md#per-rack-limits)). |
| Telemetry | redfish-oob: `PowerEquipment/PowerShelves` Status, `Metrics.PowerWatts` (timed, `power-shelf.jsonl`), the shelves' `PowerSupplies` and `Mains` phase balance (`rack-oob.jsonl`). Per-GPU NVML power at 20 ms in pulse mode. |
| Gates | Sample: `pulse*` (GPU side), `powerShelfUnhealthy`. |
| Gaps | Phase limits are site-set (none published); a once-per-rack read (#954). Correlation with transients on hardware (#686). |

### Firmware, BIOS, VBIOS, OS, kernel and driver

| Row | Coverage |
|---|---|
| Stress | Observe: `fingerprint-probe`, plus `node-cycle` (Redfish power cycle, reboot, link flap) for the boot and training paths. |
| Telemetry | fingerprint-probe (one-shot): BIOS, board, BMC firmware, VBIOS, InfoROM, GPU serials and part numbers, driver and CUDA version, kernel release, amdgpu driver and ROCm version, NIC and NVMe firmware, microcode, kernel taint, cmdline, Secure Boot, IOMMU. host-health: AMD firmware and VBIOS versions. redfish-oob: `FirmwareInventory`, and PSU, power-shelf, NVSwitch and CPLD firmware as manifest keys. The operator's NodeFingerprint records drift between runs. node-cycle compares the full post-cycle probe with its baseline: counts, slots, DIMMs, PCIe link width, AER, fabric and Ethernet ports, and manifest conformance. |
| Gates | `pkg/verdict.ApplyManifest` against `spec.manifestRef` (`manifestNonConformant`, `*Conformant`) when a profile asks for it. Sample: `gpuVbiosMixed`, `nicFirmwareMixed`, `nvmeFirmwareMixed`. node-cycle `cycleFailures`. Every manifest gate is commented out in the sample. |
| Recorded | Everything else, and `fingerprintDrifted`. |
| Gaps | NVSwitch, CPLD and switch-tray firmware checked against a live HGX baseboard and NVL72 tray; BMC SEL entries across a cycle (#955). |

### Kernel log and platform faults (cross-cutting)

| Row | Coverage |
|---|---|
| Telemetry | One kernel-signature table (`pkg/kernsig`) matches every kmsg reader: the GPU soaks and link soaks for their load window, the Go load runners, cpu-bench, and `host-health` at idle or, under `faultWatch`, for the whole run (Xid, MCE, AER, EDAC, amdgpu RAS, GHES, panic). Privileged or `/dev/kmsg`-granted pods only. The soaks' hang watchdog ends a run whose kernel stays in flight too long, as an Error. With `spec.nodeAgent`, host-health reads the kernel log through the node agent instead, unprivileged, and the agent's record of boots that ended without a clean stop is gateable as `nodeUncleanStops` ([node agent](node-agent.md#a-lock-up-as-run-evidence-nodeuncleanstops)). |
| Gates | Sample: `xidEvents`, `xidWindowsWatched`, `kernelFatalErrors` (`node-acceptance`), `amdgpuFatalEvents` (runner). |
| Gaps | Verification against real faults (#418, #665). |

---

## Per-platform notes

| Platform | Runs today | Missing on this platform specifically |
|---|---|---|
| RTX PRO 6000 Blackwell (sm_120) | Every CUDA runner, including compute-smoke and gemm-sweep (SM12x). | Bare-metal qualification on one 4-GPU node is committed: the calibrated profile `config/samples/measured-rtx-pro-6000.yaml` and sanitised runs in `testdata/hardware/rtx-pro-6000/`. Still open: the operator half and `dcgm-diag` (#648), verified publishes of the images it ran (#597). No NVLink; Node-scope NCCL over PCIe (#598). |
| HGX H100/H200 (sm_90) | Soak family, clockprobe, memory-bw, vram-pattern, dcgm-diag, nccl, fabric runners, link soaks. compute-smoke is a Skip; gemm-sweep is partial. | NVLink switch counters (#660, #679). Captures (#772). |
| HGX B300 (sm_103) | Soak family through the sm_100 family cubins. compute-smoke through the `compute-smoke-sm10x` image; `gemm-sweep-sm10x` is in tree for SM10x FP4/FP8. memory-bw, link soaks. dcgm-diag depends on the site's DCGM. | `gemm-sweep-sm10x` hardware verification (#651). NVLink (#660). Captures (#773). |
| GB300 NVL72 (sm_103, Grace) | As B300 per tray. Fabric runners. | Scale-up domain and IMEX (#675). Switch trays (#679). Rack power and CDU (#954). Grace CPU sensors (#951). |
| MI300X/MI325X (gfx942) | Every `-rocm` runner is built. The published `memory-bw`, `clockprobe`, `gpu-burn` and `thermal-soak` ROCm images carry gfx942 code; none is hardware-verified on gfx942 (#661, #531). | RAS signatures (#665). gpu_metrics (#663). |
| MI355X (gfx950) | Every `-rocm` runner is built for gfx950; no published image carries gfx950 code, and none is hardware-verified. | Everything above. |
| Helios | None specific. | libfabric and Ultra Ethernet runner, UALink reader, neutral metric names (#685). Rack OOB (#954). |

---

## Maintaining this page

When a runner gains a telemetry source or a gate, update its row in the same
PR. When an issue linked here closes, move its row from *Gaps* to the
*Telemetry* or *Gates* row it filled.
