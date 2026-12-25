# Node telemetry

One sampler reads the node during every test: CPU, DRAM (EDAC), host machine
checks, NVMe, NIC, thermal zones, the RDMA fabric, the accelerators' hwmon
devices, amdgpu RAS counters and NVIDIA memory health. Each test's window of that
series is filed with its results, and window aggregates join the test's metrics
so a profile can gate them (#949).

The GPU soak runners still sample their own devices every 250 ms into their
`telemetry.jsonl` artifact. This is the node's series beside it, and it runs
under every test, including the Go soaks (`memory-stress`, `memory-retention`,
`fabric-soak`) that keep no series of their own.

## Where it runs

| Dispatcher | Status |
|---|---|
| `burnin run` | One sampler per run, every `--node-telemetry-interval` (default `1s`; `0` disables it). Each attempt's window is appended to `raw/<test>/node-telemetry.jsonl`. |
| Node agent (#647) | `burnin agent` runs the same sampler every `--node-telemetry-interval` (default `1s`) and serves per-test windows of it on its socket. See [node-agent.md](node-agent.md#test-windows-node-metrics-in-a-cluster). |
| Operator | With the profile's `spec.nodeAgent` set, each runner pod's window sidecar reads its window from the node agent, and the `node*` metrics join the attempt's metrics before the verdict. Without it, or with the agent absent or unreachable, no `node*` metric is published and a gate on one fails closed. |

## Record format, version 2

`node-telemetry.jsonl` holds one or more windows. A retry or a soak's next
segment appends another window. Each window has three parts.

**Header.** One line:

```json
{"schema":"glimmer.node-telemetry","version":2,"test":"thermal-soak","attempt":1,
 "sampleIntervalS":1,"start":"2026-12-11T10:00:00Z",
 "fields":[{"name":"cpu.packageTempC","kind":"gauge","instance":"package","fold":"Max","metric":"nodeCpuPackageTempC"}, ...]}
```

**Samples.** One line per sample:

```json
{"seq":42,"ts":"2026-12-11T10:00:41.000Z","t":41.0,
 "v":{"cpu.packageTempC[package=0]":71,"edac.correctedErrors[mc=0]":4},"omitted":3}
```

- `seq` counts the sampler's samples across the whole run. A gap in `seq`
  between two windows is time no test was running.
- `ts` is wall-clock time. Every window open at the same moment shares it,
  which is the one time base concurrent runners need.
- `t` is seconds since this window opened.
- `v` holds the values read. A per-instance value is keyed
  `field[label=id]`, the shape `compare` uses for per-device series.
- `omitted` is how many readings this sample did not take: failed reads plus
  fields absent by design.

**Summary.** One line at the end of the window:

```json
{"summary":{"samples":300,"metrics":{"nodeCpuPackageTempC":"78.5","nodeNvmeTempC":"n/a", ...},
 "reasons":{"nodeNvmeTempC":"not on this node: no NVMe controller on this node",
            "nodeThermalZoneTempC":"omitted, so a gate on it fails closed: .../thermal_zone0/temp: permission denied"},
 "unreadable":{"thermal.zoneTempC[zone=acpitz-0]":{"count":300,"reason":".../thermal_zone0/temp: permission denied"}},
 "absent":{"nvme.compositeTempC":"no NVMe controller on this node"}}}
```

**Absent and unreadable are never zero, and never each other.** A field is
left out of `v` in one of two ways, and the two are kept apart (#1133):

- **Absent by design.** The node does not have the source: no NVMe drive, no
  EDAC driver, no RDMA port, an AMD CPU without Intel's throttle counters, a
  sensor the part does not carry. Listed once in the summary's `absent` with
  its reason.
- **Unreadable.** The source exists and the read failed: permission denied, a
  value that does not parse, a driver that stopped answering. Listed in the
  summary's `unreadable` with its reason and how many samples missed it.

A zero temperature would pass every ceiling, so a missing reading is never
written as a value. Version 2 split the two; in version 1 every omitted field
was `unreadable`.

**Versioning.** `version` changes when a field changes meaning or a record
changes shape. Adding a field does not change it. A reader keys values by
name and ignores names it does not know.

## Fields

| Field | Kind | Instance | Source | Window metric |
|---|---|---|---|---|
| `cpu.packageTempC` | gauge | package | hwmon `coretemp` "Package id N", or `k10temp` Tdie (else Tctl) | `nodeCpuPackageTempC` (Max) |
| `cpu.coreThrottleEvents` | counter | cpu | `cpuN/thermal_throttle/core_throttle_count` (Intel) | `nodeCpuCoreThrottleEvents` (Sum of increase) |
| `cpu.packageThrottleEvents` | counter | package | `package_throttle_count`, first CPU of each package | `nodeCpuPackageThrottleEvents` (Sum of increase) |
| `cpu.freqMinMHz` | gauge | — | lowest `cpufreq/scaling_cur_freq` | `nodeCpuFreqMinMHz` (Min) |
| `cpu.freqMedianMHz` | gauge | — | median `scaling_cur_freq` | series only |
| `cpu.packagePowerW` | gauge | package | powercap `intel-rapl:N/energy_uj` increase over the interval, wrap-corrected | `nodeCpuPackagePowerW` (Max) |
| `edac.correctedErrors` | counter | mc | `edac/mc/mcN/ce_count` | `nodeEdacCorrectedErrors` (Sum of increase) |
| `edac.uncorrectedErrors` | counter | mc | `edac/mc/mcN/ue_count` | `nodeEdacUncorrectedErrors` (Sum of increase) |
| `nvme.compositeTempC` | gauge | nvme | `nvme` hwmon, label Composite (no `CAP_SYS_ADMIN`) | `nodeNvmeTempC` (Max) |
| `nvme.tempAlarm` | gauge | nvme | `nvme` hwmon `temp1_alarm` | `nodeNvmeTempAlarm` (Max) |
| `nic.tempC` | gauge | netdev | hwmon under `/sys/class/net/<dev>/device` | `nodeNicTempC` (Max) |
| `thermal.zoneTempC` | gauge | zone | `/sys/class/thermal/thermal_zoneN/temp` | `nodeThermalZoneTempC` (Max) |
| `gpu.edgeTempC` | gauge | device | `amdgpu` hwmon, label edge; NVIDIA: the NVML GPU die temperature, else `nvidia-smi` `temperature.gpu` | series only |
| `gpu.junctionTempC` | gauge | device | `amdgpu` hwmon, label junction; NVIDIA: NVML `NVML_TEMPERATURE_GPU_MAX` (hotspot), NVML only | `nodeGpuJunctionTempC` (Max) |
| `gpu.memTempC` | gauge | device | `amdgpu` hwmon, label mem | `nodeGpuMemTempC` (Max) |
| `gpu.powerW` | gauge | device | `amdgpu` hwmon `power1_average`, else `power1_input`; NVIDIA: NVML power usage, else `nvidia-smi` `power.draw` | `nodeGpuPowerW` (Max) |
| `mce.correctedErrors`, `mce.uncorrectedErrors` | counter | — | `/dev/kmsg` lines classified by `pkg/kernsig` | `nodeMceCorrectedErrors`, `nodeMceUncorrectedErrors` (Sum of increase) |
| `powermeter.gracePowerW` | gauge | package | ACPI power meter "Grace Power Socket N" | `nodeGracePowerW` (Max) |
| `fabric.errors` | counter | port | error-class counters of every ACTIVE RDMA port (`internal/fabriccounters`) | `nodeFabricErrors` (Sum of increase) |
| `fabric.opticTempC` | gauge | port | pluggable module EEPROM (needs `CAP_NET_ADMIN`) | `nodeFabricOpticTempC` (Max) |
| `amdras.<block><Ue\|Ce\|De>` | counter | device | amdgpu `ras/<block>_err_count` | `nodeAmdRas<Block><Ue\|Ce\|De>` (Sum of increase) |
| `nvidiamem.eccCorrected`, `nvidiamem.eccUncorrected` | counter | device | NVML in process, else one `nvidia-smi` query: volatile ECC totals | `nodeGpuEccCorrectedErrors`, `nodeGpuEccUncorrectedErrors` (Sum of increase) |
| `nvidiamem.remapPending`, `nvidiamem.remapFailure` | gauge | device | NVML `nvmlDeviceGetRemappedRows`, else `nvidia-smi` `remapped_rows.*` | `nodeGpuRemapPending`, `nodeGpuRemapFailure` (Max) |

Which AMD display-class device is an accelerator for the `gpu` and `amdras`
sources is `pkg/hostinfo`'s rule, the one fingerprint-probe and host-health
apply: an `amdgpu` display GPU with no `ras/` directory beside an NVIDIA GPU is
the CPU's integrated GPU and is not sampled, so `nodeGpu*` never reports it in
place of the accelerators (#1133); on a node without NVIDIA it is the APU and is
sampled; where neither is established its fields are absent.

The fabric source's congestion, FEC and other optic fields, and the
`nvidiamem` PCIe link fields, are series only.

A port whose module EEPROM read fails is asked again at most once a minute
(#1280): some drivers log a kernel error on every refused read, and at one
sample a second that fills the kernel ring and pushes real errors out of the
node agent's records. Between tries the optic fields are unread, with the
error the kernel returned as the reason. A readable module is read on every
sample, and every port's counters on every sample.

Every window also publishes `nodeTelemetrySamples` (the heartbeat: how many
samples fell in the window), `nodeTelemetryUnreadable` (how many reads failed,
summed over samples; 0 when every source the node has answered every time) and
`nodeTelemetryAbsent` (how many distinct fields the node does not have).

NVIDIA devices fill `gpu.edgeTempC`, `gpu.junctionTempC` and `gpu.powerW`.
NVML's GPU temperature (`NVML_TEMPERATURE_GPU`, nvidia-smi `temperature.gpu`)
is the die sensor, not the hotspot `nodeGpuJunctionTempC` promises, so it fills
`gpu.edgeTempC` and is never copied into `gpu.junctionTempC`.

`gpu.junctionTempC` is `NVML_TEMPERATURE_GPU_MAX`, the temperature of the
hottest part of the die. NVIDIA added that sensor in NVML v615 (the NVML API
change log, "Changes between NVML v610 and v615"), so only a driver whose NVML
is v615 or later can answer it. The 240 RTX PRO 6000 readings this project
holds are from driver 595.112.07, which predates it, and none of them include
a hotspot. No reading on hand yet shows which parts answer on a v615 driver.
The rules:

- a part that answers `NOT_SUPPORTED`, or a driver whose NVML predates the
  sensor (it answers `INVALID_ARGUMENT` for an unknown sensor type), is n/a,
  with that reason, never the die temperature;
- any other error (a lost GPU, an unknown error) is unreadable, with NVML's
  reason, so a gate on `nodeGpuJunctionTempC` fails closed;
- it is read through NVML only. `nvidia-smi` has no hotspot column, so on a
  node where NVML has never answered (a binary built without cgo, or no
  `libnvidia-ml`) it is n/a. Once NVML has answered on a node, a sample
  without an NVML answer (NVML hung, or the cache is stale) is unreadable,
  not n/a.

`gpu.memTempC` stays absent for NVIDIA devices, with that reason. Their memory
health is in the `nvidiamem` fields.

A binary built with cgo, such as the node agent, reads NVIDIA devices through
NVML in process (`pkg/nvml`). Any other binary, or one on a node without
`libnvidia-ml`, reads them with `nvidia-smi`. Both paths apply the same rules:
only NVML's `NOT_SUPPORTED` (nvidia-smi's `[N/A]` or `[Not Supported]`) is
n/a, and when both fail every NVIDIA value is unreadable with both reasons.

`nvmlInit` can take seconds on a large node, and a sample must not. So the
`gpu` source never reads an NVIDIA device inside a sample. It reports a cache,
and each sample starts the next read on its own goroutine when none is running.
NVML is initialised once, by the first read, in the background. Until a read
has finished, the NVIDIA fields are unreadable with that reason. If NVML has
not answered within 5 s, that read uses `nvidia-smi`. A cached read older than
three sampling periods (15 s at least) is unreadable, not reported, so a hung
driver cannot keep publishing its last temperature.

## How the verdict reads it

At the end of each attempt, the window is folded and merged into the attempt's
metrics before thresholds are evaluated. The result is attributed to the test
whose window the samples fell in.

- **Counters** count their increase inside the window, summed over instances.
  A counter that goes down was reset, and only what it counted after the reset
  is added. A counter read fewer than twice in a window has no increase to
  measure, so it is `n/a`.
- **Temperatures and power** take the window's maximum. Frequency takes its
  minimum.
- **Absent fields.** A metric whose source this node does not have is `n/a`,
  and is listed among the test's unmeasurable metrics. Gate node metrics with
  `applicability: RequiredIfMeasurable` unless every node in the fleet has the
  source. The default, `Required`, fails closed on `n/a`.
- **Failed reads.** A metric with no value in the window because a read of
  its source failed is not `n/a`: it is omitted, so every gate on it fails
  closed, `RequiredIfMeasurable` included. A node that has the sensor and could
  not read it has not shown the reading to be within limits.
- **Runner metrics take precedence.** A runner that reported nothing is not
  given node metrics. Its attempt stays unmeasured. A metric the runner
  reported itself is never overwritten.
- **Segmented soaks.** Each segment's aggregates fold across segments by the
  metric's registered aggregation (`Max`, `Min` or `Sum`), like any other
  metric.

```yaml
thresholds:
  - metric: nodeEdacUncorrectedErrors
    comparison: Equal
    value: "0"
    applicability: RequiredIfMeasurable
  - metric: nodeCpuPackageTempC
    comparison: LessThanOrEqual
    value: "95"
    applicability: RequiredIfMeasurable
```

## Adding a source

`pkg/nodetelemetry/registry.go` is the extension point:

```go
type Collector interface {
	Name() string
	Collect(ctx context.Context, env Env, s *Sample)
}
```

A source adds three files and edits no shared table:

1. `pkg/nodetelemetry/<source>.go`. Its `init` calls `RegisterField` for each
   field and `RegisterCollector` once. `Collect` reports every field once per
   instance, with `s.Set(field, id, value)`, `s.Unread(field, id, reason)`
   for a failed read, or `s.Absent(field, id, reason)` for a source absent by
   design. A source the node does not have is one `Absent` with `id ""`.
2. `pkg/contract/metrics_node_<source>.go`. Its `init` calls
   `registerNodeMetrics` for each field's window metric.
3. `pkg/contract/metrics_node_<source>_test.go`. It calls `promiseNodeMetrics`
   with each metric's unit, threshold use and aggregation.

`TestFieldMetricsAreRegistered`, `TestEveryFieldHasACollector`,
`TestEmptyNodeIsUnreadableNeverZero` and `TestNodeMetricsConsumersDependOn`
check that the three files agree.
