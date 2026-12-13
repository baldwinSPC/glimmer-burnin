# cpu-bench

Host CPU compute and host memory bandwidth (#542). Vendor-free: no accelerator
is touched.

| Metric | What |
|---|---|
| `fmaSingleCoreGflops` | double FMA, 8 independent chains, on ONE core: the highest `cpu_capacity` core the pod may use |
| `fmaAllCoreGflops` | the same kernel on every allowed core, one pinned thread each |
| `hostStreamCopyGBs`, `…ScaleGBs`, `…AddGBs`, `…TriadGBs` | McCalpin's STREAM, one pinned thread per core, first-touch placement |
| `fmaAvx512SingleCoreGflops`, `fmaAvx512AllCoreGflops` | the same chains over 512-bit vectors, only where cpuid reports AVX-512F (chosen at run time; the binary stays x86-64-v3). `cpuBenchIsa` reports `avx512`, `avx2` or `baseline` |
| `numaNodes`, `fmaNode<N>Gflops`, `hostStreamTriadNode<N>GBs` | with two or more NUMA nodes (`/sys/devices/system/node/node*/cpulist`, intersected with the pod's cpuset) one pinned worker set per node, each taking an equal slice of the flat phase's window; STREAM per node is first-touch local and verified |
| `fmaNode{Min,Max}Gflops`, `fmaNodeSpreadPct`, `hostStreamTriadNode{Min,Max}GBs`, `hostStreamTriadNodeSpreadPct` | min, max and (max-min)/max across nodes; `n/a` on a single-node part |
| `cpuPackagePowerW`, `cpuPackagePowerSource` | average package power over the run from the energy counters (powercap `intel-rapl:N` `package-*` zones, else hwmon `amd_energy` `Esocket*`: `energy_counter`); where those are unreadable, the mean of once-a-second ACPI power meter readings whose `power1_oem_info` is `Grace Power Socket <N>` (`acpi_power_meter`, NVIDIA Grace). `n/a` only when neither EXISTS (an x86 host has no Grace meter); **omitted** when one exists and could not be read for the whole run, which is the default for an unprivileged x86 pod (`energy_uj` is root-only) |
| `cpuPackageTempPeakC`, `cpuTempSource` | hottest `k10temp`/`coretemp` hwmon sensor (matched by name, `hwmon`), or on arm64 with neither the hottest ACPI thermal zone of type `acpitz` (`acpitz`, Grace; never looked for on x86), sampled each second; `n/a` when no such sensor exists; **omitted** when one exists and some sample could not read one of its inputs |
| `cpuThrottleEventsDelta`, `cpuCoreThrottleEventsDelta`, `cpuPackageThrottleEventsDelta` | `thermal_throttle/{core,package}_throttle_count` added between the start and the end of the run, core summed over the pod's CPUs and package read once per socket. `n/a` where no CPU has `thermal_throttle` (AMD, Arm); **omitted** when some CPUs have it and some do not, one is unreadable, or one went backwards |
| `cpuFreqMinMHz`, `cpuFreqMedianMHz`, `cpuFreqMedianOfMaxPct`, `cpuFreqSocket<N>{Min,Median}MHz`, `cpuFreqSamples` | `scaling_cur_freq` of the loaded cores, sampled once a second during the baseline-width all-core FMA phases (flat and per node; not AVX-512, which lowers the clock by design). Per socket: the lowest core seen, and the median over samples of each sample's median; the aggregate is the worst socket, and the percentage is of `cpuinfo_max_freq`. `n/a` without cpufreq; omitted when some loaded CPU's is unreadable |
| `cpuMceCorrected`, `cpuMceUncorrected`, `cpuMceSource` | kernel log lines during the run that report a hardware error, classified by `pkg/kernsig.MachineChecks` (x86 machine-check bank records and "events logged", GHES, EDAC CE/UE, memory_failure). Counted only with a readable `/dev/kmsg` (see below), the platform's error-reporting path present (`/sys/devices/system/machinecheck` on x86, the ACPI HEST table on arm64) and no dropped records; otherwise **omitted** and `cpuMceSource=none`. Any uncorrected line exits 1 |
| `cpuMceCorrectedPerHour`, `cpuMceSocket<N>{Corrected,Uncorrected}`, `cpuMceUnattributed` | the corrected count per hour of the run, for a ceiling that holds across run lengths; and the counts per socket. Only an x86 bank record names a CPU (`pkg/kernsig.MachineCheckCPU`), and that CPU's `physical_package_id` is its socket; every other line, and a record whose CPU has no readable package id, is unattributed rather than guessed. Every socket the pod's CPUs are on is printed, 0 when clean. Omitted with the counts |
| `fmaCoreMinGflops`, `fmaCoreMedianGflops`, `fmaCoreSpreadPct`, `fmaSlowestCore` | the FMA kernel on EACH allowed core alone, one after another; min and median over cores and (median-min)/median. One throttled core barely moves an all-core median and is the minimum here. Spread is `n/a` with a single core |
| `fmaCoreMismatches` | cores whose FMA result differed from the one most cores returned for the same input. The kernel is deterministic, so any is a core computing a wrong answer: exit 1 |
| `memoryDimmsPopulated`, `memoryChannelsPopulated`, `memoryChannelSource` | installed modules and populated channels from EDAC (`dimm_size`, `dimm_location`), modules only from SMBIOS type 17 where readable (root-only on most hosts). `n/a` where neither can be read, never 0; `memoryChannelSource` is `edac`, `smbios` or `none` |
| `hostStreamPerChannelGBs` | flat STREAM triad divided by `memoryChannelsPopulated`. `n/a` when the channel count is. A channel running slowly lowers it; an unpopulated channel lowers the count instead and leaves it unchanged, so gate both. Meaningful only for a pod whose cpuset covers every socket |
| `cpuBenchThreads`, `cpuBenchPerfCore`, `streamArrayBytes` | evidence: what it ran on and at |

Every figure is the median of its samples. `BURNIN_DURATION_SECONDS` (default
60, minimum 10) is split 20/30/50 between the three phases.

## Why these choices

Ported from an independent GB10 acceptance toolkit, which measured each trap:

- **The single-core figure picks its core by `cpu_capacity`.** On GB10, cpu0 is
  an efficiency core (Cortex-A725, capacity 718–731); the Cortex-X925 cores read
  997–1024. Measuring cpu0 would report the wrong cluster as the node's best.
- **STREAM arrays are 4× the largest single L3 instance, and at least 2× the
  sum of every distinct L3 the pod may use.** GB10 has two L3 instances (8 MiB
  and 16 MiB), so each array is 64 MiB (the sum rule is smaller there). On a
  many-CCX EPYC the largest instance is 32 MiB but the package holds far more,
  and a 128 MiB array would be partly cache-resident and read high.
- **The per-core sweep takes at least 50 ms per core**, so on a part with more
  than about 240 cores it runs longer than the 20% window it is nominally given.
  Every core is measured regardless, which is its purpose.
- **A RAM headroom guard**: three arrays may use at most three quarters of the
  memory the pod can actually get (the smaller of MemTotal and its cgroup
  limit). Refused, STREAM's metrics are omitted and `streamStatus` says why.
- **CPUs come from the pod's affinity mask**, not the host's list, because a
  pod's cpuset can be smaller than the machine.
- **Plain threads, not OpenMP**, so the image carries no GPL runtime.
- **STREAM uses s = √2 − 1**, not the classic 3. With 3 the values grow every
  pass and overflow after a few hundred iterations; with √2 − 1 a full
  copy/scale/add/triad pass is a fixed point, so the value check stays exact
  however long the phase runs.

## Exit codes

| Code | Marker | Meaning |
|---|---|---|
| 0 | `CPU_BENCH_PASS` | measured |
| 1 | `CPU_BENCH_FAIL` | STREAM produced wrong values: host memory, or the core computing through it, is corrupting data; a core computed a different FMA result; or the kernel logged an uncorrected machine check during the run. Metrics are printed before the verdict |
| 3 | `CPU_BENCH_ERROR` | could not measure (no CPU in the mask, an amd64 part without AVX2/FMA, STREAM's arrays could not be allocated — for the flat run or for any one NUMA node's); unjudged. A Fail found elsewhere in the same run outranks an unmeasured node |

There is no skip: every node has a CPU.

## Measured

spark-043a (GB10), 60 s, 2026-09-28:

```
cpuBenchThreads=20  cpuBenchPerfCore=19  streamArrayBytes=67108864
fmaSingleCoreGflops=15.60  fmaAllCoreGflops=93.45
hostStreamCopyGBs=144.79  hostStreamScaleGBs=137.50  hostStreamAddGBs=132.01  hostStreamTriadGBs=130.77
```

The independent toolkit reported 15.6 GFLOP/s for one X925 core. A throwaway
build that corrupted one array element exited 1 naming the element, which is how
the verification path was exercised on hardware.

**Never overlap this with a GPU test on an APU or a Grace part**: CPU load moves
the accelerator's clock (#534).

**amd64 is built but not yet run on hardware.** The image targets x86-64-v3 and
refuses, as an Error, a CPU without AVX2 and FMA.

## Host CPU under load (#951)

Throttle counters, frequency, temperature and power need nothing beyond the
read-only sysfs every pod has. Machine checks need the kernel log: mount
`/dev/kmsg` with `spec.runner.hostPaths`, and run the pod as uid 0 with the
device grant and `CAP_SYSLOG` that `runners/thermal-soak/README.md` describes.
Without it the counts are omitted, so a gate on `cpuMceUncorrected` fails
closed. The log is read through the soak family's `kmsg/kmsg_watch.h`
(byte-identical copy) and classified by `kmsg/machine_check_table.h`, both
written by `go run ./hack/kernsigstamp`.

**Not yet run on hardware.** The Grace sensors (`acpitz` thermal zones and
`Grace Power Socket` power meters) are identified from NVIDIA's platform
documentation, not from a captured Grace sysfs tree, and the matching is exact,
so a different layout reads as `n/a` or `none` rather than as a wrong sensor.
The fixtures under `testdata/load-*` are hand-written.

## Resources

The operator gives a cpu-bench pod a default CPU **request** of 1 when the test
sets no CPU request or limit, and deliberately no limit: a CFS quota below the
number of pinned threads throttles them and reads as a slow core. Set
`spec.resources` for a Guaranteed pod (exclusive cores under the static CPU
manager policy) if you want a controlled run. Per-NUMA-node STREAM and FMA were
added with host sensors and NUMA support; each node's arrays are first-touched by
that node's pinned threads.
