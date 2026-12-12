# Qualification coverage

What the suite stresses, what it measures while it does, what can fail a node,
and what is still missing. This covers each component class of a GPU node and
rack, per vendor where the two paths differ.

The target platforms are RTX PRO 6000 Blackwell, HGX H100/H200, HGX B300,
GB300 NVL72, Instinct MI300X/MI325X/MI355X, and AMD Helios.

**Snapshot.** This page describes `main` at the time of writing, plus the
open pull requests named in the tables. When a PR merges or an issue closes,
update the row it changed. The gap column links the issue that owns each gap.
A gap with no issue is a bug in this page.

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
  hardware" for the data-centre parts. The coverage below is what the code
  does, not what has been proven on a B300 or an MI355X.

---

## Summary: the biggest gaps

1. **Scale-up fabric is unobserved.** No runner reads an NVLink, NVSwitch or
   XGMI error counter, and nothing soaks GPU-to-GPU links. This is the
   central risk on HGX, NVL72, MI3xx and Helios. Tracked in #679, #941, #660,
   #667/#886.
2. **There is no shared sampler during load.** Each GPU soak samples its own
   GPUs. CPU, DRAM, NVMe, NIC and optics have no series under load, and the
   node agent (#906) is not read by anything yet. Tracked in #949, #647/#906
   and #717/#884.
3. **Scale-out fabric counters are read at the ends only, or not at all.**
   fabric-soak reads six IB counters before and after. The other fabric
   runners read none. FEC, BER, DOM and RoCE congestion are never sampled
   under load. Tracked in #948.
4. **Faults are measured and then not gated.** Examples: uncorrected ECC in
   thermal-soak and power-swing, dcgm-diag DBE and remap deltas, NVMe SMART,
   CDU flow, and almost every fingerprint gate. Tracked in #950.
5. **HBM is tested cold or barely.** The soak working set is about 1 GiB.
   vram-pattern sees only uncorrectable ECC. Remapped rows are read only at
   idle. Tracked in #952 (NVIDIA) and #953 and #667 (AMD).
6. **MI355X and gfx90a are not built.** Every `-rocm` runner except
   vram-pattern-rocm lacks gfx950. Tracked in #662/#876.
7. **Rack power and cooling have health bits only.** Shelf power, phase
   balance, fan RPM and coolant floors are not read or not gated, and nothing
   runs against a rack manager. Tracked in #954 and #686.

---

## Component matrix

### GPU compute: SMs/CUs, tensor and matrix cores

| | NVIDIA | AMD |
|---|---|---|
| Stress | `gpu-burn`, `thermal-soak`, `power-swing`: FP32 SGEMM N=8192 on CUDA cores, every GPU, full window. `clockprobe`: register FMA chain. `compute-smoke`: NVFP4 tensor-core burst, SM12x only (B200/B300 is an Error; #651, PR #890). `gemm-sweep`: fp4/fp8/bf16/tf32/fp64 at 1024³, low duty (#657). `dcgm-diag` r1–r4. Sustained tensor-core load: `hpl-mxp` (PR #922). | `gpu-burn-rocm` family: fp32 SGEMM, no MFMA. `clockprobe-rocm`: FMA chain. `compute-smoke-rocm`: MFMA (CDNA) or WMMA (gfx11) burst. `gemm-sweep-rocm`: MFMA, with fp64 on VALU. No RVS/AGFHC (#668, PR #887). Sustained matrix load: hpl-mxp AMD (#863). |
| Telemetry | NVML every 250 ms in the soak (SM/mem clock, GPU temp, power, utilisation, throttle mask), 100 ms in clockprobe. compute-smoke reads none. dcgm-diag runs `dcgmi dmon` every 5 s (fields 150, 202, 230, 312, 313, 393, 394). | sysfs every 250 ms (`pp_dpm_sclk`, hwmon by label, `power1_average`, `gpu_metrics` throttle). compute-smoke-rocm reads none. |
| Gates | Runner: miscompare, non-finite, device lost. thermal-soak also fails on throttle and clock below 60%. clockprobe fails on clock floor and catalog mismatch. Sample: `miscompares`, `nonfiniteCount`, `sustainedClockPct`, `throttleEvents`, `diagTestsFailed`. | Runner: miscompare, non-finite, kmsg fatal. thermal-soak-rocm also fails on a per-class temperature ceiling and clock below 40%. Sample (`predicted-mi3*-8`): `miscompares`, `deviceCount` only. |
| Recorded | `tflops`, `achieved_tflops`, throttle classification, `pd_wedge_suspected`. | TFLOPS, throttle counts (never gated). |
| Gaps | The soak never loads tensor cores (hpl-mxp, #684/#922). No FP4 path on SM10x (#651). Throughput is meaningless on large parts (#657). DCGM levels 3–4 (#659). | No MFMA soak. FP64 MFMA untested. gfx950/gfx90a not built (#662/#876). Throttle residency (#663). |

### HBM / VRAM

| | NVIDIA | AMD |
|---|---|---|
| Stress | `vram-pattern`: about 90% of free VRAM, walking, checkerboard, address and random patterns, a 30 s hold, 300 s rounds. `memory-bw`: nvbandwidth copy engines plus a managed triad. The soak touches about 1 GiB. | `vram-pattern-rocm` (gfx942/950/90a; never compiled with hipcc). `memory-bw-rocm`: h2d/d2h/d2d plus a STREAM triad. The soak touches about 1 GiB. |
| Telemetry | Soak: volatile ECC B, then every 15 s, then A. vram-pattern only sees `cudaErrorECCUncorrectable`. memory-bw reads none. `host-health` (idle, B/A within 15–30 s): ECC lifetime and volatile, retired pages, remapped rows. dcgm-diag: aggregate SBE/DBE and remapped-row deltas. Memory temperature comes with #859 (PR #939). | Soak: RAS `*_err_count` ue/ce/de B/A per device window. vram-pattern-rocm only sees `hipErrorECCNotCorrectable`. host-health: RAS and `gpu_vram_bad_pages` at idle. HBM temperature only if hwmon exposes `mem`. |
| Gates | Runner: pattern miscompare, uncorrectable ECC error. gpu-burn: uncorrected delta. Sample: `vramMiscompares`, `vramCoveragePct`, `eccErrors`, `eccUncorrected`, `eccUncorrectedLifetime`, `remappedRowsFailure`, `remappedRowsPending` (host-health), memory-bw bandwidth floors. | Runner: pattern miscompare. gpu-burn-rocm: ue+de delta. host-health: `eccUncorrectedLifetime`. Sample: `memoryBandwidthGBs` floors (predicted). |
| Recorded | Corrected ECC, dcgm-diag DBE and remap deltas. | Corrected ECC, window ue, bad pages. |
| Gaps | Corrected ECC and remap state around vram-pattern and memory-bw; no full-HBM soak (#952). thermal-soak does not fail on uncorrected ECC (#950). | RAS during the window and around every runner (#953). Soak footprint and XGMI (#667). Per-block RAS at idle (#664/#881). |

### GPU clocks, power and thermals

| | NVIDIA | AMD |
|---|---|---|
| Stress | `thermal-soak` (sustained), `power-swing` (10 s/10 s duty, or a 100 ms pulse train synchronised across devices and racks), `clockprobe`. | `thermal-soak-rocm`, `power-swing-rocm` (duty cycle), `clockprobe-rocm`. |
| Telemetry | NVML every 250 ms (20 ms in pulse mode): SM/mem clock, GPU temp, power, enforced and default limit, throttle mask with per-reason counts. clockprobe checks max clocks and limits against the hardware catalog. Not read on `main`: memory temperature, T.limit margin, fans, violation time, energy. Those are added by #652/#859 (PR #939). | hwmon temperatures by label (edge, junction, mem), `power1_average`/`_input`, `pp_dpm_sclk`, `gpu_metrics` throttle mask and residency (v1.x/v3.0), and in clockprobe-rocm `power1_cap` vs default. No fan. |
| Gates | Runner: thermal-soak throttle and clock floor, and an optional temperature ceiling. clockprobe clock floor and spec check. power-swing pulse mode: power-cap drops, HW slowdown, lost devices. Sample: `sustainedClockPct`, `throttleEvents`, `gpuTempC`, `pulse*`. | Runner: thermal-soak-rocm per-class ceilings (gfx942/950/90a: edge 90, junction 100, mem 95) and clock below 40%. clockprobe-rocm clock floor. Sample: none for thermal-soak-rocm. |
| Recorded | All power-swing duty-mode `swing_*` metrics, `power_limit_ratio_pct`. | power-swing-rocm swing figures. `swing_new_throttle_events` is hard-coded to `n/a`. |
| Gaps | Power limit vs model (#655). Baseline-free margin and limit gates (#768, PR #815). Rack transients (#686, #861). Thermal cycling (#943). | gpu_metrics temperatures, throttle residency, power cap, per-model thresholds (#663). AMD catalog has no clock or power values (#775). |

### NVLink / XGMI (scale-up links)

| | NVIDIA | AMD |
|---|---|---|
| Stress | `memory-bw` peer read/write copy engines (multi-GPU only). `nccl` at Node scope (`ncclCommInitAll`, seconds long). | `nccl-rocm` at Node scope. `memory-bw-rocm` has no peer path (#667, PR #886 adds an all-pairs matrix). |
| Telemetry | None. No NVML NVLink state, speed, or CRC, replay or recovery counter anywhere. `ncclTransport` is parsed from the NCCL log. | None. `collective_bw.h` only recognises an XGMI transport in the RCCL log. |
| Gates | Sample: `peerRead/WriteBandwidthGBs` (predicted HGX/GB300), `ncclTransportMatches`, `miscompares`. | `miscompares` only. |
| Gaps | Link counters and SXid (#679, #660). Sustained peer soak (#941). Collectives with every GPU per rank (#677). | XGMI counters and bandwidth matrix (#667/#886). Peer soak (#941). |

### NVSwitch, switch trays and the scale-up domain

| | NVIDIA (HGX, NVL72) | AMD (Helios) |
|---|---|---|
| Stress | Indirect only, through NCCL and peer copies on a node. Nothing spans an NVL72 domain (DRA/IMEX #675). | None (UALink). |
| Telemetry | None in-band. Switch-tray firmware and health are not read. | None. |
| Gaps | Switch tray health through NMX or Redfish, and SXid (#679). NVSwitch and tray firmware inventory (#955). ComputeDomain support (#675). | Vendor-neutral scale-up link reader (#685). |

### PCIe: GPU and NIC root ports, switches, retimers

| Row | Coverage |
|---|---|
| Stress | `memory-bw`/`memory-bw-rocm` h2d/d2h (short). `gpudirect-rdma` (NIC to GPU). Nothing sustains host-device traffic (#942). |
| Telemetry | `host-health` (idle): AER counters from sysfs `aer_dev_*`, NVIDIA PCIe replay. `fingerprint-probe` (one-shot): link width current vs max for GPU, NIC, NVMe and upstream ports, plus per-device AER. dcgm-diag: replay counter every 5 s. PR #939 adds NVML link gen/width and replay to the soak. PR #815 adds `pcieLinkWidthDeficit` to host-health. PR #884 windows AER over the whole run. |
| Gates | Sample: `pcieReplayErrors` (host-health), `h2d`/`d2h` floors. `pcieLinksDegraded` is commented out in `fingerprint-probe.yaml`. |
| Recorded | AER correctable and fatal totals, dcgm-diag replay delta, gen deficit. |
| Gaps | Sustained link soak (#942). Ungated AER and link gates (#950). memory-bw reads no link state (#952). AMD GPU link at idle (#664). Retimers and PCIe switches are visible only as upstream ports; nothing reads switch-port counters beyond AER (folded into #942's upstream-port watch). |

### CPU cores and caches

| Row | Coverage |
|---|---|
| Stress | `cpu-bench`: an 8-chain FMA, run single-core, all-core, per core and per NUMA node, with AVX-512 if present. Results are compared across cores. |
| Telemetry | `k10temp`/`coretemp` peak every 1 s (n/a on Grace). RAPL or `amd_energy` B/A. MCE only through `host-health`'s kernel-log regex at idle. No cpufreq, no `thermal_throttle` counters. `fingerprint-probe`: microcode, governor, SMT, boost (one-shot). |
| Gates | Runner and sample: `fmaCoreMismatches`, STREAM verification. Platform gates (`smtActive`, `cpuMicrocodeMin`, and others) are commented out in `fingerprint-probe.yaml`. |
| Recorded | Every GFLOPS figure, per-core spread, `cpuPackagePowerW`, `cpuPackageTempPeakC`. |
| Gaps | Throttle, frequency, MCE during load, Grace sensors, and AVX-512 and NUMA phases that run twice (#951). Slow-core and cache sizing (#721). |

### DRAM, ECC and NUMA bandwidth

| Row | Coverage |
|---|---|
| Stress | `memory-stress`: stressapptest over 70% of available memory, per NUMA node. `memory-retention`: 0xFF/0x00 hold for about 30 min per pattern. `cpu-bench`: STREAM flat and per node. |
| Telemetry | memory-stress: EDAC `mc*/{ce,ue}_count` B/A; per-DIMM counts go to stderr only. memory-retention: none. cpu-bench: DIMM population from EDAC or SMBIOS (one-shot). `fingerprint-probe`: SMBIOS type 17 (count, speed). PR #920 adds per-DIMM EDAC deltas and SIGBUS-with-MCE-is-Fail to both memory runners. PR #884 windows EDAC for the whole run. |
| Gates | Runner: stressapptest incidents and miscompares, `retentionBitFlips`. Sample: `memoryErrors`, `miscompares`, coverage. `dimmCount` and `dimmsBelowRatedSpeed` are commented out. |
| Recorded | `edacCeDelta`, `edacUeDelta`, bandwidth. |
| Gaps | EDAC gating and per DIMM (#719, PR #920). Unpopulated channel (#721). No EDAC series during load (#949). |

### NICs, InfiniBand and RoCE, including optics

| Row | Coverage |
|---|---|
| Stress | `ib-write-bw` (60 s, Pair). `gpudirect-rdma` (Pair, `--use_cuda`). `fabric-soak`: repeated `ib_write_bw`, 3600 s in 20 s windows, rotating rails and directions. `nccl`: Pair or Group AllReduce over IB/RoCE, a size sweep lasting seconds. `tcp-baseline`: iperf3 on non-management interfaces. `fabric-bw` (libfabric, PR #939/#864). |
| Telemetry | fabric-soak: six IB port counters (`symbol_error`, `link_error_recovery`, `link_downed`, `port_rcv_errors`, `local_link_integrity_errors`, `excessive_buffer_overrun_errors`) B/A on both ends. Per-window bandwidth goes to devlog, and PR #923 adds a bandwidth `telemetry.jsonl`. `host-health` (idle): netdev errors, NIC hwmon temperature, devlink health, RDMA `hw_counters`, 14 IB PMA counters. `fingerprint-probe` (one-shot): port state and rate, FEC/BER, optic DOM alarms (needs `CAP_NET_ADMIN`), LLDP cabling, NIC firmware. Other fabric runners read port state only. |
| Gates | Runner: fabric-soak `soakFailedIterations` (Error on a counter regression); zero bandwidth elsewhere. Sample: `linkErrorEvents`, `serverLinkErrorEvents`, `bandwidthGbps`, `busBandwidthGBs`, `p99LatencyUs`. Runner: host-health `nicLinkDownEvents`. `ibPortsNotActive`, `ibPortRateMinGbps`, `preFecBer`, `opticAlarms` and `fecUncorrectableBlocksDelta` are commented out. |
| Recorded | Every gpudirect-rdma and tcp-baseline metric, fabric-soak min, spread and imbalance. |
| Gaps | Counters, FEC/BER, DOM and PFC/ECN sampled under load, with deltas in every fabric runner (#948). NCCL with RoCE and multi-node on AMD (#345, #670). dma-buf GPUDirect (#656). Helios NIC and Ultra Ethernet (#685). |

### Storage and NVMe

| Row | Coverage |
|---|---|
| Stress | `disk-io`: O_DIRECT sequential write with fsync and verified read-back, then 4 KiB random reads at QD32. GPUDirect Storage: none (#944). |
| Telemetry | disk-io: SMART log B/A (critical_warning, media_errors, percentage_used, spare, unsafe shutdowns, error log, temperature), usually unreadable without `CAP_SYS_ADMIN` (#302). Firmware revision and hwmon temperature. `fingerprint-probe`: NVMe firmware and link width. |
| Gates | Runner and sample: `ioErrors`, read-back mismatch. |
| Recorded | Every SMART value, bandwidth, latency. |
| Gaps | SMART gates (#950). SMART in host-health, blocked on #302 (#539). Temperature under load (#949). GDS (#944). |

### BMC, Redfish sensors, PSUs and fans

| Row | Coverage |
|---|---|
| Stress | Observe, out of band: `redfish-oob`, polled every 30 s (minimum 5 s), optionally `concurrentWith` a load test. |
| Telemetry | Chassis `PowerSubsystem`/`Power` (PSU health, redundancy, output watts, giving an imbalance figure). `ThermalSubsystem`/`Thermal` (fan health, intake temperature). `Sensors` (Critical, intake). `LogServices` entries (new Critical/Warning). `UpdateService/FirmwareInventory` B/A. Fan RPM, PSU input and chassis power are not read. Tested against DMTF mockups only. |
| Gates | Sample: `redfishSampleFailures`, `psuUnhealthy`, `psuRedundancyDegraded`, `fanUnhealthy`, `sensorsCritical`, `selCriticalNew`. |
| Recorded | `psuImbalancePct`, `inletTempMaxC`, `selWarningNew`. |
| Gaps | Fan RPM vs threshold, PSU input, chassis power (#954). Imbalance and inlet gates (#950). |

### Liquid cooling: CDU, cold plates, leak detection

| Row | Coverage |
|---|---|
| Stress | Indirect, through GPU soaks run concurrently with `redfish-oob`. |
| Telemetry | redfish-oob: `ThermalEquipment/CDUs` (status, coolant flow, supply temperature, delta-T), `LeakDetection` and `LeakDetectors`, chassis `CoolantConnectors`. Per-GPU cold-plate temperature is GPU or junction temperature only. |
| Gates | Sample: `leakDetectorsTriggered`, `leakDetectorFaults`. |
| Recorded | `cduUnhealthy`, `coolantFlowMinLpm`, `coolantDeltaTMaxC`, `coolantSupplyTempMaxC`. |
| Gaps | Flow floor, delta-T and supply ceilings, gated (#950, #954). Rack-manager CDUs on NVL72 and Helios (#954). |

### Power shelves and rack power

| Row | Coverage |
|---|---|
| Stress | `power-swing` pulse mode, synchronised across a rack (`power-pulse-rack.yaml`). Rack-level sync and staged amplitude (#686, #861). `facility-ceiling.yaml` bounds concurrent power. |
| Telemetry | redfish-oob: `PowerEquipment/PowerShelves` Status only. Per-GPU NVML power at 20 ms in pulse mode. |
| Gates | Sample: `pulse*` (GPU side). `powerShelfUnhealthy` is recorded only. |
| Gaps | Shelf power, per-phase current, shelf PSUs, alignment with the load clock (#954). Correlation with transients (#686). Rack- and power-aware concurrency (#641). |

### Firmware, BIOS, VBIOS, OS, kernel and driver

| Row | Coverage |
|---|---|
| Stress | Observe: `fingerprint-probe`, plus `node-cycle` (Redfish power cycle, reboot, link flap) for the boot and training paths. |
| Telemetry | fingerprint-probe (one-shot): BIOS, board, BMC firmware, VBIOS, InfoROM, GPU serials and part numbers, driver and CUDA version, NIC and NVMe firmware, microcode, kernel taint, cmdline, Secure Boot, IOMMU. redfish-oob: `FirmwareInventory`. The operator's NodeFingerprint records drift between runs. node-cycle compares counts and PCI addresses after each cycle. |
| Gates | `pkg/verdict.ApplyManifest` against `spec.manifestRef` (`manifestNonConformant`, `*Conformant`) when a profile asks for it. `*Mixed` counts. node-cycle `cycleFailures`. Every manifest and mix gate is commented out in the sample. |
| Recorded | Everything else, and `fingerprintDrifted`. |
| Gaps | Kernel release, ROCm and amdgpu version, NVSwitch, CPLD, PSU and shelf firmware; full conformance after a cycle (#955). Default gates (#950). |

### Kernel log and platform faults (cross-cutting)

| Row | Coverage |
|---|---|
| Telemetry | GPU soaks (both vendors): `/dev/kmsg` for the whole load window, against `pkg/kernsig` tables (privileged pod only). `host-health`: kernel log at idle (Xid, MCE and AER regexes, GHES, panic). PR #884 adds a run-scoped fault watch (kmsg, AER, NIC, AMD RAS, EDAC, NVML snapshots) for the whole run. PR #906 adds the node agent (kmsg ring, inventory, accelerator temperature and power, heartbeat). PR #939 adds the heartbeat watchdog. |
| Gates | Sample: `xidEvents`, `xidWindowsWatched`, `amdgpuFatalEvents` (runner). `kernelFatalErrors` is recorded only. |
| Gaps | Shared matcher for every soak kind (#762, PR #852). Verification against real faults (#418, #665). Kernel signatures in non-soak runners (#952, #953). |

---

## Per-platform notes

| Platform | Runs today | Missing on this platform specifically |
|---|---|---|
| RTX PRO 6000 Blackwell (sm_120) | Every CUDA runner, including compute-smoke and gemm-sweep (SM12x). | Qualification captures (#648, #597). No NVLink; PCIe P2P and Node-scope NCCL over PCIe (#598). |
| HGX H100/H200 (sm_90) | Soak family, clockprobe, memory-bw, vram-pattern, dcgm-diag, nccl, fabric runners. compute-smoke is a Skip; gemm-sweep is partial. | NVLink counters (#660, #679). Captures (#772). |
| HGX B300 (sm_103) | Soak family through the sm_100 family cubins. memory-bw. dcgm-diag depends on the site's DCGM. | compute-smoke and gemm-sweep are an Error without an SM10x FP4 path (#651, PR #890). NVLink (#660). Captures (#773). |
| GB300 NVL72 (sm_103, Grace) | As B300 per tray. Fabric runners. | Scale-up domain and IMEX (#675). Switch trays (#679). Rack power and CDU (#954). Grace CPU sensors (#951). Rack mixed load (#684). |
| MI300X/MI325X (gfx942) | Every `-rocm` runner is built; none is published or hardware-verified (#661, #531). | XGMI (#667). RAS during load (#953). gpu_metrics (#663). RVS (#668). |
| MI355X (gfx950) | vram-pattern-rocm only. | gfx950 builds (#662/#876). Everything above. |
| Helios | None specific. | libfabric and Ultra Ethernet runner, UALink reader, neutral metric names (#685). Rack OOB (#954). |

---

## Maintaining this page

When a runner gains a telemetry source or a gate, update its row in the same
PR. When an issue linked here closes, move its row from *Gaps* to the
*Telemetry* or *Gates* row it filled.
