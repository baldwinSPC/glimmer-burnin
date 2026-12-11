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
| `cpuPackagePowerW` | average package power over the run from the energy counters (powercap `intel-rapl:N` `package-*` zones, else hwmon `amd_energy` `Esocket*`). `n/a` when unreadable, which is the default for an unprivileged pod |
| `cpuPackageTempPeakC` | hottest `k10temp`/`coretemp` hwmon sensor (matched by name) sampled each second; `n/a` when none |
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
| 1 | `CPU_BENCH_FAIL` | STREAM produced wrong values: host memory, or the core computing through it, is corrupting data. Metrics are printed before the verdict |
| 3 | `CPU_BENCH_ERROR` | could not measure (no CPU in the mask, an amd64 part without AVX2/FMA, allocation failed); unjudged |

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

## Resources

The operator gives a cpu-bench pod a default CPU **request** of 1 when the test
sets no CPU request or limit, and deliberately no limit: a CFS quota below the
number of pinned threads throttles them and reads as a slow core. Set
`spec.resources` for a Guaranteed pod (exclusive cores under the static CPU
manager policy) if you want a controlled run. Per-NUMA-node STREAM and FMA were
added with host sensors and NUMA support; each node's arrays are first-touched by
that node's pinned threads.
