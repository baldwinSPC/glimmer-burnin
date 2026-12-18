# `thermal-soak` runner — sustained load, sustained correctness

Holds a heavy, correctness-checked compute load on the accelerator for the whole
requested duration and asserts that the part neither **throttles to protect
itself** nor **starts returning different answers**.

Implements TestKind `thermal-soak`. Shares its entire implementation with
[`../gpu-burn`](../gpu-burn) — same load, same sampler, same reporting engine —
and differs only in its stdout vocabulary and in which question decides the exit
code. See [Two kinds, one implementation](#two-kinds-one-implementation).

---

## Why this test exists

Heat takes time to move. The die reaches steady state in seconds, the heatsink in
minutes, and the chassis in tens of minutes — so a cooling fault is invisible to
every short test in the suite:

| fault | why the short tests miss it |
|---|---|
| dry or misapplied thermal interface | the die is fine for the first 30 s |
| blocked intake, or a chassis racked too close to its neighbour | the air is still cool when a smoke test finishes |
| a fan that spins but moves no air | fan RPM reads healthy; nothing reads airflow |
| marginal silicon that computes correctly cold and not hot | every cold test passes, by construction |

The node then throttles under real work, months later, and looks like a
scheduling problem.

The last row is the one that matters most, and it is why this runner keeps
checking results the whole way through. **A soak that stops checking results is
just a heater.** The interesting failure is not "it got hot", it is "it got hot
*and* started returning different answers".

---

## Two kinds, one implementation

`thermal-soak` and `gpu-burn` are two verdicts over ONE experiment, not two
experiments:

| | asks |
|---|---|
| `thermal-soak` | did it stay at clock, and stay out of protective throttling, for the whole window? |
| `gpu-burn` | did it still get the RIGHT ANSWER while it was that hot? |

Both run the identical GEMM through the identical NVML sampler, so
`sustainedThroughputTflops` from one is the same quantity as from the other and
a fleet can chart them as a single series. Two independently written heaters
would have produced two different numbers under one metric name, which is the
exact failure `pkg/contract`'s naming rules exist to prevent.

`soak_core.cuh` and `nvml_dynamic.h` live once, in
[`../common`](../common), and both runners take them with `COPY --from=common`
through the named build context `common=runners/common` (#693). Edit the one
copy there; [`soak_contract_test.go`](soak_contract_test.go) checks that every
soak runner still takes it.

---

## Workload

A square FP32 SGEMM, `C = A × B`, tiled 64×64 with a 4×4 register micro-tile over
16-deep K slices, run back to back until the deadline. Default `N` is 8192
(four 256 MiB buffers), shrunk automatically if the device has less free memory.

Chosen over the register-resident FMA chain that [`../clockprobe`](../clockprobe)
uses because a soak has a different job: an FMA chain heats the ALUs and nothing
else, while a GEMM also drives shared memory, the register file, the L2 and the
memory controller — which is where a marginal part actually fails.

### The correctness check

The first GEMM's output is kept as a reference. Every later GEMM is compared
against it **bitwise, on the GPU**, and every element that differs is counted.

Bitwise is the right comparison and a tolerance would be wrong. The kernel's
accumulation order is fixed by its schedule, so a healthy part recomputes the
identical bit pattern every time; any difference at all is the hardware changing
its answer between two runs of the same arithmetic. A tolerance would hide
exactly the single-bit flips this exists to catch.

The reference is computed **on the part under test**, which bounds what this can
prove: it detects a part that stops agreeing with *itself*, not one that was
wrong from the first instruction. That is deliberate — a host-computed FP32
reference would differ in the last bits for reasons that have nothing to do with
hardware health, and every node in the fleet would fail.
[`../compute-smoke`](../compute-smoke) is the test that asserts the arithmetic is
right at all.

---

## Output contract

| Result | stdout | Exit |
|---|---|---|
| Pass | `THERMAL_SOAK_PASS` | 0 |
| Fail | `THERMAL_SOAK_FAIL: <reason>` | 1 |
| Not applicable | `THERMAL_SOAK_SKIP: <reason>` | 2 |
| Unjudged | `THERMAL_SOAK_ERROR: <reason>` | 3 |

Metrics are `key=value` lines on stdout, printed **before** the decision, so a
failing or erroring run still yields its evidence.

They are also **re-printed periodically during the run** (every
`BURNIN_SOAK_PROGRESS_INTERVAL_S`, default 15 s). Parsing is
last-occurrence-wins, so a log truncated at any point — a pod killed at its
deadline, a mid-run checkpoint delivery, an engineer tailing stdout — still
parses into a complete, coherent snapshot of the soak so far instead of into
nothing at all. A soak that only reports at the end has no evidence for the case
where it never reaches the end, which is precisely the case worth having
evidence for.

### Skip (exit 2) — the test does not apply

- no accelerator is visible to the container
- MIG is enabled on **every** allocated device: clock, temperature and power
  are device-wide properties and cannot be attributed to one instance's load

A MIG-enabled device beside devices that were measured does **not** make the
test a Skip: the measured devices are judged as usual, and the MIG device is
set aside, named on stderr and counted in `devices_unjudged` (→
`devicesUnjudged`, always printed when the run is not a Skip, `0` included).
`deviceCount` counts only the measured devices, so a `deviceCount Equal N`
gate still fails a board measured short.

### Error (exit 3) — we do not know, and will not guess

- the CUDA driver is not usable from this container at all — no `--gpus`, or a
  broken container toolkit. The message is
  `cudaGetDeviceCount: CUDA driver version is insufficient for CUDA runtime
  version`. This is Error and **not** Skip on purpose, and it is the same
  behaviour as [`../clockprobe`](../clockprobe): the operator only schedules this
  pod onto a node that advertises an accelerator, so "the driver is missing" is a
  fleet-wide misconfiguration. Reporting Skip would let that read as "not
  applicable" on every node at once, silently. Only `cudaErrorNoDevice` — the
  driver answering that there is no accelerator — is a Skip.
- `libnvidia-ml.so.1` is absent while an accelerator IS visible. That is a
  container/driver misconfiguration (`NVIDIA_DRIVER_CAPABILITIES` must include
  `utility`), not a property of the hardware. Skipping here would quietly report
  "not applicable" for every node in a fleet whose toolkit was set up wrong.
- device memory could not be allocated, or a kernel launch failed
- the soak completed no iterations
- mean GPU utilization under load came out below 50 %. The load did not land, so
  the sampled clock and temperature are not attributable to this test. Calling
  that a hardware failure would condemn a node for the runner's own problem.
- a malformed environment variable

### Fail (exit 1) — a verdict about the hardware

Before anything runs, it is a Fail when the node is known (`BURNIN_EXPECTED_ACCELERATORS`, from its fingerprint) to carry more accelerators than this pod can see — `ExpectedHardwareAbsent`, decided before anything launches.

**The burn stops at the first fault.** The first iteration that returns a wrong
or non-finite element, or a device that stops responding after it has completed
an iteration (off the bus, an uncorrectable ECC error, a kernel that dies
mid-soak), ends every device's window at once. The runner prints a `fault:` line
naming the device, flushes it, and exits 1 with the fault as its reason. Waiting
for the window to end would lose the fault if anything ended the pod first, and
the operator would record a retryable `Error`. A device that fails before its
first iteration completes is still exit 3, below: that is a runner or driver
problem until proven otherwise.

Otherwise, checked in this order, so the most serious finding is the one reported:

1. `miscompares > 0` — silent data corruption. Reported first because a part
   that got the wrong answer has failed regardless of how cool it stayed.
2. `nonfiniteCount > 0` — a NaN or Inf in a result whose operands are all finite.
3. `eccUncorrected > 0` — an uncorrected ECC error during the window, gpu-burn's
   rule (`ecc_gate.h`, #950). Judged only when the counter was read; an unread
   counter is omitted, so a profile's `eccUncorrected` gate fails closed.
4. `throttleEvents > 0` — the part had to protect itself. **This is the thermal
   verdict proper.**
5. `sustainedClockPct` below `THERMAL_SOAK_MIN_CLOCK_PCT`.
6. peak temperature above `THERMAL_SOAK_MAX_TEMP_C`, **only if that variable is
   set** — see [What is deliberately not asserted](#what-is-deliberately-not-asserted).

---

## What is deliberately not asserted

**A temperature ceiling, by default.** There is no portable "too hot". The safe
steady-state temperature of a part depends on its SKU, its cooling class, its
firmware fan curve and the inlet temperature of the room, and the driver already
enforces the only limit that is a property of the silicon. A hard-coded ceiling
would either fail healthy dense nodes or pass nothing at all in a warm aisle.

What IS portable is *did the part have to protect itself* — `throttleEvents` —
and that is what this runner decides on. Set `THERMAL_SOAK_MAX_TEMP_C` (and the
matching `gpuTempC` threshold) only once you have a baseline for **one hardware
class in one room**, and re-measure it for any other class.

**`swPowerCap` is not counted as a throttle.** `throttleEvents` counts
transitions into a *protective* state only — `hwSlowdown`, `swThermalSlowdown`,
`hwThermalSlowdown`, `hwPowerBrake`. Sitting at the board power limit under a
heavy GEMM is what a healthy accelerator *does*; it is power management working,
not the part protecting itself. Counting it would make `throttleEvents Equal 0`
fail on every healthy node under real load, which is the same class of mistake as
gating GB10 on a 90 % sustained clock. It is still reported, as
`power_cap_events` and `sw_power_cap_samples`, because a part that spends its
whole soak power-capped is worth seeing.

---

## Metrics

Runner keys on the left, the canonical name `pkg/runner` maps them to on the
right. The mapping for this kind lives in `pkg/runner/parse.go` under
`"thermal-soak"`.

### The acceptance metrics

| key | canonical | notes |
|---|---|---|
| `throttle_count` | `throttleEvents` | **the thermal verdict.** Transitions into a protective throttle, not a sample count |
| `miscompares` | `miscompares` | elements whose bit pattern changed between two runs of identical arithmetic |
| `sdc_detections` | `sdcDetections` | iterations in which at least one element differed. One corrupted region gives many miscompares and one detection |
| `nonfinite_count` | `nonfiniteCount` | NaN/Inf in the result |
| `sustained_clock_pct` | `sustainedClockPct` | mean SM clock over the window, as a percentage of rated boost |
| `peak_temp_c` | `gpuTempC` | peak GPU temperature during the soak |
| `soak_seconds` | `elapsedS` | wall time the soak body ran |
| `iterations_completed` | `iterationsCompleted` | GEMM+verify iterations, including warm-up |
| `ecc_errors` | `eccErrors` | delta over the soak window, **or the `n/a` sentinel** — see [ECC](#ecc-and-the-unmeasurable-sentinel) |
| `xid_count` | `xidEvents` | NVIDIA Xid errors the driver logged **during this soak's own window**, from `/dev/kmsg`. **Opt-in**: emitted only when the pod can read `/dev/kmsg` — see [The Xid watch](#the-xid-watch-and-what-the-pod-needs-for-it) |

### Load, thermal and power evidence

| key | canonical |
|---|---|
| `peak_power_w`, `mean_power_w` | `powerDrawW` (peak), `meanPowerW` |
| `mean_temp_c` | `meanTempC` |
| `sustained_throughput_tflops` | `sustainedThroughputTflops` — whole-window average; the same measurand gpu-burn reports as `tflops` |
| `gemm_active_s` | `gemmActiveS` — time the timed GEMM was actually executing |
| `gpu_utilization_pct`, `mem_utilization_pct` | `gpuUtilizationPct`, `memUtilizationPct` |
| `smClockMHz`, `memClockMHz`, `ratedBoostClockMHz` | passed through unchanged |
| `min_sm_clock_pct`, `max_sm_clock_pct` | `minSmClockPct`, `maxSmClockPct` — the spread; a part that dips and recovers differs from one pinned flat |

The three clock keys are emitted in **lowerCamelCase**, not `..._mhz`. That is
not a style inconsistency: `pkg/runner` passes an already-camelCase key through
unchanged, whereas `rated_boost_clock_mhz` would normalise to
`ratedBoostClockMhz` — and `Mhz` is not the registered `MHz` suffix, so the clock
would be stored as a dimensionless number that charts happily and compares
against nothing. Only the `clockprobe` kind has alias-table entries for the
snake_case spelling.

### Throttle evidence

| key | canonical |
|---|---|
| `throttled_samples` | `throttledSamples` — samples with a protective reason latched |
| `throttle_reasons_mask`, `throttle_reasons` | `throttleReasonsMask` (decimal OR across samples), `throttleReasons` (labels) |
| `power_cap_events`, `sw_power_cap_samples` | `powerCapEvents`, `swPowerCapSamples` — reported, but not counted as throttling |
| `gpu_idle_samples`, `applications_clocks_setting_samples`, `hw_slowdown_samples`, `sync_boost_samples`, `sw_thermal_slowdown_samples`, `hw_thermal_slowdown_samples`, `hw_power_brake_samples`, `display_clock_setting_samples` | per-reason sample counts |
| `thermal_throttle_latched` | `thermalThrottleLatched` — `true` \| `false` |

### Identity, configuration and self-audit

| key | canonical |
|---|---|
| `gpu_name`, `compute_cap`, `pci_bus_id`, `driver_version`, `mig_mode`, `ecc_mode` | `gpuName`, `computeCap`, `pciBusId`, `driverVersion`, `migMode`, `eccMode` |
| `duration_requested_s`, `warmup_s`, `sample_interval_ms`, `progress_interval_s`, `matrix_n` | `durationRequestedS`, `warmupS`, `sampleIntervalMs`, `progressIntervalS`, `matrixN` |
| `clock_floor_pct`, `temp_ceiling_c` | `clockFloorPct`, `tempCeilingC` — emitted **before** the soak, so a run killed at its pod deadline still records what it was going to be judged against |
| `samples_taken`, `snapshot_seq` | `samplesTaken`, `snapshotSeq` |
| `first_miscompare_index` | `firstMiscompareIndex` — only when there was one |
| `faults_injected` | `faultsInjected` — always emitted; see [Proving the detector works](#proving-the-detector-works) |
| `nvml_unsupported`, `unsupported_reads`, `config_warnings` | `nvmlUnsupported`, `unsupportedReads`, `configWarnings` |
| `xid_source`, `xid_source_detail`, `xid_windows_watched`, `last_xid_code`, `xid_log_dropped` | `xidSource`, `xidSourceDetail`, `xidWindowsWatched`, `lastXidCode`, `xidLogDropped` — the Xid watch's provenance, coverage and evidence; see [below](#the-xid-watch-and-what-the-pod-needs-for-it) |

### Metrics that are absent rather than zero

Every counter above is printed **only if the driver actually answered**. A
fabricated `throttle_count=0` would satisfy a `throttleEvents Equal 0` threshold
on a node whose throttle state was never read — a missing measurement silently
passing acceptance. Omitting the key makes such a threshold fail instead, which
is the fail-closed rule `pkg/verdict` is built on.

On GB10 the memory clock is one of these: NVML answers `NOT_SUPPORTED` for the
memory domain on a unified-memory part, so `memClockMHz` is absent and
`nvml_unsupported=memClock` records why.

### ECC and the unmeasurable sentinel

ECC is the one counter a runner may **declare unmeasurable** rather than omit,
and only when the part itself said it has no ECC subsystem. The runner reads
`nvmlDeviceGetEccMode` first and follows the same three-state logic as
[`../host-health`](../host-health):

| `nvmlDeviceGetEccMode` | meaning | what is emitted |
|---|---|---|
| `NOT_SUPPORTED` | the part has no ECC subsystem to have counters | `ecc_errors=n/a` — the sentinel, which lands in `Result.Unmeasurable` and never in `Result.Metrics` |
| success (`enabled` or `disabled`) | ECC hardware exists | the volatile corrected+uncorrected **delta over the soak window** — or, if the counters could not be read, the key is **omitted** so the gate fails closed |
| any other error | we could not look | the key is omitted |

The middle row is the important one: on a part that HAS ECC, an unreadable
counter means either that ECC was switched off or that our read failed. Both
leave the node unproven. Collapsing that into the sentinel would hand every fleet
a way to pass an ECC gate by turning ECC off.

**Verified on GB10:** `ecc_mode=unsupported`, and the runner emits
`ecc_errors=n/a`. GB10's unified LPDDR5X has on-die ECC that NVML cannot see, so
a bare `eccErrors Equal 0` fails every healthy Spark — pair it with
`applicability: RequiredIfMeasurable` (below).

### The Xid watch, and what the pod needs for it

"Zero Xids **during** a one-hour load" is the commonest pass criterion in every
operator's own burn-in write-up, and an Xid is the one fault signal this
runner's NVML sampler can never see: the driver reports it only to the kernel
log. So the soak reads its own `/dev/kmsg`, in-process, over exactly the window
it is already measuring clock and temperature over — no companion pod, no
second schedule. [`../host-health`](../host-health) reads the same source over
its *own* (usually 30-second) window; this is the same measurement scoped to
**this test's own load window**, which is what lets a profile finally say "the
part logged nothing while I was hammering it" about the test doing the
hammering.

At open, the descriptor is positioned at the ring buffer's **current tail**
(`lseek(fd, 0, SEEK_END)`, the same "start from now" operation `dmesg` uses),
so an Xid that happened *before* this soak — last week, or during the previous
test in the profile — is never counted against this soak's window.
[`kmsg/kmsg_watch.h`](../common/kmsg/kmsg_watch.h) is the implementation, one
copy in `runners/common` shared by all four soak-family runners and unit-tested
without a GPU in [`kmsg/kmsg_watch_test.cc`](../common/kmsg/kmsg_watch_test.cc).

**Fatal events are classified and attributed by PCI address.** Beyond counting,
the watch classifies each line with the signature table in
[`kmsg/kernsig_table.h`](../common/kmsg/kernsig_table.h), generated from `pkg/kernsig` by
`go run ./hack/kernsigstamp` (the same table host-health uses). A line the table
classes fatal (for example Xid 48, 79 or 95, an amdgpu ring timeout, RAS poison,
critical temperature) on a device this run exercised is a **runner-level Fail**.
`xid_fatal_count` is that number; `xid_fatal_other_devices` counts fatal lines on
other PCI devices, which are recorded and never attributed to this test;
`kernel_fatal_devices` names each by address. A fatal line that names no device
cannot be ruled out and counts against the devices under test. A watch that read
nothing can never fail a node: only a line that was actually read can.

**It is opt-in, and it degrades honestly.** `/dev/kmsg` is not in a container's
default `/dev`, and this image runs as uid 65532 with no privileges. The pod
needs the same three things host-health's README documents at length
(measured, issues #134/#302): the **mount**, **`privileged: true`** for the
device-cgroup grant, and **`runAsUser: 0`** because a capability does nothing
for a non-root uid:

```yaml
  runner:
    privileged: true
    runAsUser: 0
    hostPaths:
      - path: /dev/kmsg
        mountPath: /dev/kmsg
        type: CharDevice # readOnly defaults to true
```

Without the grant the runner reports `xid_source=none` plus an actionable
`xid_source_detail`, and **omits** `xid_count` rather than printing a zero it
never measured — so an `xidEvents Equal 0` gate on an ungranted pod **fails the
node** instead of certifying it, exactly the fail-closed rule every other
counter here follows. A site that declines root soak pods simply leaves the
gate off this kind and keeps it on `host-health`.

**The Xid count never changes this runner's own exit code; a fatal kernel-log
event does.** Like `eccErrors` (the corrected-plus-uncorrected total), `xidEvents` is a metric for a *profile* to gate
via `spec.thresholds`, because a verdict baked into the binary would depend on
whether an optional host grant was remembered. The one exception is a line the shared signature table (`kmsg/kernsig_table.h`) classes as **fatal** — hardware damage, such as a GPU fallen off the bus — naming a device this run exercised: that is exit 1 (`THERMAL_SOAK_FAIL`), counted as `xid_fatal_count`, and it outranks an Error, because a GPU that fell off the bus also makes its own measurement fail and reporting that as "could not measure" would hide the cause. A fatal line naming a device not under test is only recorded (`xid_fatal_other_devices`), and a watch that read nothing cannot reach this verdict.

**NVLink and NVSwitch (#679).** The run reads every NVLink of each device just before the load and again after it, through the same per-link reader as `p2p-link-soak` (`common/nvlink_health.h`), and prints the node figures `nvlink_links_down`, `nvlink_links_slowed`, `nvlink_link_speed_min_mbs`, `nvlink_symbol_errors` and `nvlink_effective_errors`, with the per-link `nvlink-links.jsonl` artifact. They are for a profile to gate, as at `p2p-link-soak`: `n/a` on a part with no NVLink, and omitted (so a gate fails closed) when any device's links could not be read. A fatal NVSwitch SXid during the run (`pkg/kernsig` class `sxid_fatal`) is exit 1 (`THERMAL_SOAK_FAIL`), counted as `sxid_fatal_count` (`sxidFatalEvents`) with `xid_fatal_count`'s discipline: an SXid names a switch, not a GPU, but the fabric the load runs over is broken all the same. The Fabric Manager user guide says SXids no longer apply to HGX B200/B300, so there the count is always 0.

Three companion keys complete the story. `last_xid_code` says *which* Xid
arrived — window-scoped, unlike `dcgm-diag`'s lifetime-scoped reading of the
same name, and emitted **only when a code was actually extracted** from a
counted line (never a fabricated `0`). `xid_log_dropped=1` records a drain the
ring buffer wrapped past or that failed partway; `xid_count` is then **omitted**
rather than published — a tally over a window with unread gaps is not a
measurement a threshold can honestly be written against, the same rule
host-health applies. And `xid_windows_watched` is the coverage self-report (1
for a fully-watched window, 0 otherwise, summed across a segmented soak's
segments): pair `xidEvents Equal 0` with a floor on `xidWindowsWatched` at the
segment count, as `config/samples/segmented-soak.yaml` does, so a segment whose
watch was lost cannot hide inside the other segments' honest zeros.

---

## Recommended thresholds

```yaml
apiVersion: burnin.glimmer.ai/v1alpha1
kind: BurnInTest
metadata:
  name: thermal-soak
spec:
  kind: thermal-soak
  scope: Node
  durationSeconds: 1800
  thresholds:
    # The thermal verdict. Exact, because it is a dimensionless counter and a
    # tolerance around zero protective throttles is a tolerance for throttling.
    - metric: throttleEvents
      comparison: Equal
      value: "0"

    # Correctness under heat. A soak that stops checking results is just a
    # heater, and these are the two metrics that make it a test.
    - metric: nonfiniteCount
      comparison: Equal
      value: "0"
    - metric: miscompares
      comparison: Equal
      value: "0"

    # The clock floor. A BACKSTOP against a wedged part, not a performance
    # gate — and the number depends on how long the soak runs. 60 is right for
    # a 30-minute soak on GB10; see below before reusing it.
    - metric: sustainedClockPct
      comparison: GreaterThanOrEqual
      value: "60"

    # A soak that exited early has not proven what its duration claims. Set this
    # slightly below spec.durationSeconds.
    - metric: elapsedS
      comparison: GreaterThanOrEqual
      value: "1750"

    # RequiredIfMeasurable, not Required: GB10 declares ECC unmeasurable, and
    # under Required that declaration fails the node exactly like a missing
    # metric. This value relaxes the gate ONLY for the runner's explicit
    # declaration — a metric that merely goes missing still fails closed.
    - metric: eccErrors
      comparison: Equal
      value: "0"
      applicability: RequiredIfMeasurable

    # "Zero Xids DURING the load" — the gate this runner's Xid watch exists
    # for. ADD THIS ONLY WITH THE /dev/kmsg GRANT (privileged + runAsUser: 0 +
    # the hostPaths mount; see "The Xid watch" above): without the grant the
    # runner omits xid_count and this gate fails every node, in the shape of a
    # hardware verdict, for a measurement nobody took. That direction is
    # deliberate — the alternative would certify a fleet on a zero nobody
    # measured — but it means this gate and the grant must travel together.
    #- metric: xidEvents
    #  comparison: Equal
    #  value: "0"
```

### The clock floor: 60, not 90 — and it depends on how long you soak

Measured on a DGX Spark (GB10, rated boost **3003 MHz** read back from the
driver, driver 580.82.09) running this exact load, 2026-08-03. Every row is the
same healthy part:

| elapsed into the soak | sustained | peak temp | peak power | throttle events |
|---|---|---|---|---|
| 25 s | 82.21 % | 72 °C | 89.98 W | 0 |
| 45 s | 80.50 % | 80 °C | 87.31 W | 0 |
| 60 s | 78.13 % | 82 °C | 86.17 W | 0 |
| 120 s | 72.32 % | 82 °C | 86.17 W | 0 |
| 240 s | 70.66 % | 82 °C | 86.17 W | 0 |
| **600 s** | **69.90 %** | 83 °C | 86.17 W | **0** |

The asymptote is not a fuzzy average — it is a **discrete P-state**. The minimum
sampled clock in every long run is 69.26 % of rated boost, which is 2080 MHz
exactly, and the 600 s mean of 69.90 % is that state plus the ramp it took to get
there. A confirmation soak started from an already-hot part reported 69.46 % at
two minutes and 69.48 % at ten, with `smClockMHz=2087`: the part finds 2080 MHz
and stays there.

Three things fall out of that table, and each one kills a plausible threshold.

**1. `>= 90` fails a healthy part instantly.** Rated boost is a short-burst
number; nothing sustains it under a dense GEMM. A gate at 90 fires on everything,
and a gate that fires on everything gets disabled — and then it is not watching
when something really does wedge.

**2. The sustained clock is a function of soak DURATION, not just of the part.**
A floor calibrated on a 60-second run (78 %) condemns every node in a 30-minute
run (70 %). This is not drift or noise: it is thermal mass reaching steady state,
asymptotic, settling near 69.9 % from about the four-minute mark. **Calibrate
against a soak of the duration you intend to run.** It is also load-dependent —
[`../clockprobe`](../clockprobe)'s register-resident FMA chain holds ~83 % on the
same part because it never touches memory — so a floor calibrated against one
runner does not transfer to the other either.

**3. It happens with ZERO throttle events.** Across the whole 600 s the reason
mask stayed `0`: no thermal slowdown, no hardware slowdown, not even
`swPowerCap`. The part is managed down to hold ~83 °C and ~86 W without anything
being latched for NVML to report.

Point 3 is the one to carry away: **on this hardware `sustainedClockPct` is a
backstop, not the thermal verdict.** The verdict is `throttleEvents`. The floor
exists to catch a part wedged far below its class, not to grade performance.

**60 is derived from the measured side alone:** ten points of headroom under the
69.9 % asymptote in the table above. The wedge is *not* an input to it. No
power-delivery-wedged part has ever been put through this runner
([#61](https://github.com/baldwinSPC/glimmer-burnin/issues/61)) — this project
**estimates** a wedged GB10 sits near **20 %** of rated boost, from a researched
pin point of ~611 MHz against the 3003 MHz rated boost this fleet reports
(611/3003 = 20.3 %), which agrees in order of magnitude with GEP-0178's
independent "~4× slow while reporting 96 % utilization". Earlier revisions of
this file said 30–50 % and described 60 as "ten points above the wedge ceiling";
that figure had no derivation behind it, so the gap it appeared to split was not
real. What the estimate does support is only the weak claim that the floor
clears a wedge comfortably: a part at 20 % misses this floor by forty points,
and would have missed it under the discarded figure too. Do not tighten the
floor towards a wedge estimate — measure one first.

This was not theoretical. The default shipped in the first draft of this runner
was 75, chosen from the 25-second measurement, and the 600-second calibration run
failed a perfectly healthy Spark with
`THERMAL_SOAK_FAIL: sustained SM clock 69.9% of rated boost … below the 75.0%
floor`. **Recalibrate per hardware class and per duration from your own fleet's
distribution rather than inheriting this number for a part it was not measured
on.**

---

## Configuration

| env | default | meaning |
|---|---|---|
| `BURNIN_DURATION_SECONDS` | 900 | total soak wall time; set by the operator from `spec.durationSeconds`. Raised to a 15 s floor, with a `config_warnings` note, because a shorter soak cannot reach a steady thermal or clock state |
| `THERMAL_SOAK_MIN_CLOCK_PCT` | 60 | sustained-clock floor, as a percentage of the part's own rated boost clock. A wedge backstop, not a performance gate — and duration-dependent; see above |
| `THERMAL_SOAK_MAX_TEMP_C` | 0 (off) | peak-temperature ceiling. Off by default; only meaningful against a per-class fleet baseline |
| `BURNIN_SOAK_MATRIX_N` | 8192 | GEMM dimension. Rounded down to a multiple of 64 and shrunk to fit free device memory |
| `BURNIN_SOAK_SAMPLE_INTERVAL_MS` | 250 | NVML sampling cadence, clamped to [10, 5000] |
| `BURNIN_SOAK_PROGRESS_INTERVAL_S` | 15 | how often the full metric block is re-emitted, clamped to [5, 3600] |
| `BURNIN_SOAK_HANG_FLOOR_S` | 300 | the kernel-hang watchdog's floor: a kernel in flight longer than max(floor, 50 x the device's mean kernel time) — 2 x floor before the first completes — ends the run `_ERROR: KernelHang` (exit 3); clamped to [30, 86400], `0` turns it off (`hang_watch.h`) |
| `BURNIN_SOAK_INJECT_MISCOMPARES` | 0 | **self-test only** — see below |
| `BURNIN_LOAD_RAMP_SECONDS` | 0 (off) | bring each device up to full load in steps over this many seconds instead of at once (#761); the operator stamps it from a run's `burnin.glimmer.ai/load-shaping` annotation. The ramp is inside the window, counted as warm-up and not sampled, and is shortened to half the device window. Echoed as `load_ramp_s` |
| `BURNIN_LOAD_RAMP_STEPS` | 4 | how many equal steps the ramp takes, in [1, 20]. Each step's share of full load is applied as a duty cycle over a 1 s period, each device on its own phase so a node's devices fill the period between them (`load_ramp.h`). Echoed as `load_ramp_steps` |

A value that cannot be parsed is a configuration Error, not a default: guessing
would run a different test than the one that was asked for while reporting
success.

Warm-up is `clamp(duration/10, 5 s, 30 s)` and is excluded from the clock,
temperature and throughput windows — an unwarmed part sits at idle clock
legitimately. Correctness **is** checked during warm-up.

### Proving the detector works

`BURNIN_SOAK_INJECT_MISCOMPARES=N` corrupts N elements of the reference on
purpose, so the compare path fires on known-good hardware.

A silent-data-corruption check that has never once fired is an assertion nobody
has tested: if the compare kernel were mis-launched or the counter never read
back, the runner would report `miscompares=0` for the rest of its life and every
node in the fleet would pass a test that was measuring nothing.

A run with injection enabled is **not a hardware verdict**, and it says so twice
— `faults_injected` is emitted on every run (0 when the knob is unset, so its
absence from a stored envelope is itself informative), and an injected run also
carries a `config_warnings` entry. Never set it in a profile.

---

## Build

```sh
docker build --build-context common=runners/common -t ghcr.io/baldwinspc/glimmer-burnin-thermal-soak:vX.Y.Z runners/thermal-soak
```

Build args: `CUDA_IMAGE` (default `nvcr.io/nvidia/cuda:13.0.1-devel-ubuntu24.04`)
and `CUDA_ARCH_FLAGS`.

**Host architecture is a separate axis from GPU architecture.** The image is
published as a manifest list for `linux/amd64` **and** `linux/arm64`; the gencode
list below is the same on both, because an `sm_90` cubin is the same device code
whether the host is x86 or Grace.

The default arch list ships real cubins for sm_80 / sm_90 / **sm_100** / sm_120 /
sm_121 plus a PTX fallback. With CUDA's minor-version binary compatibility (a
cubin for CC X.Y runs on CC X.Z where Z ≥ Y) that covers A100/A10/L40S (`sm_80`),
H100/H200/GH200 (`sm_90`), B200/B300/GB200/GB300 (`sm_100`), RTX PRO 6000
Blackwell (`sm_120`) and GB10 (`sm_121`). `sm_100` was the one gap that mattered
for x86 adopters: `compute_121` PTX cannot JIT **down** onto CC 10.x, so before
it a B200 had no code in this image at all, and a soak that cannot launch on the
part it was sent to is an `Error` on every node of a Blackwell fleet.

The list is deliberately wider than `compute-smoke`'s single `sm_121a`
target. `compute-smoke` pins one arch with no fallback because its claim is "the
real block-scaled FP4 instruction path executed", so the narrow target IS the
proof. A soak claims something else: that the part held its clock and kept
agreeing with itself under ordinary FP32 FMA. PTX JIT compiles FFMA one-to-one,
so a JIT-compiled GEMM runs on the same SMs at the same clock and produces the
same bit patterns — it cannot fake any of the three measurands. Meanwhile the
faults this catches are fleet-wide, so an image that refuses to run on anything
but GB10 would be the actual failure.

The `publish-runner` workflow's `CUDA_ARCH` input is deliberately **not**
consumed by this Dockerfile, for that reason. Override `CUDA_ARCH_FLAGS` to trim
or extend the list for your fleet.

### Prerequisites for publishing

Both were outside this directory and are **now done**; they are kept here as the
record of what a new runner still owes.

1. `thermal-soak` is in the `runner` choice list in
   `.github/workflows/publish-runner.yml`. Without it the image cannot be built
   by the workflow at all, and `runners/pins_test.go` fails a runner that is
   missing from that list.
2. `pkg/runnerimages/images.go` pins a `defaults` entry. Before a tag
   existed the kind deliberately had none, so it failed fast at plan time asking
   for an explicit `spec.runner.image` rather than pull-failing on every node —
   which is still the correct state for a kind whose runner has not been
   published.

---

## Verified on hardware

Built and run on a DGX Spark (`spark-85a9`, aarch64, NVIDIA GB10, compute
capability 12.1, driver 580.82.09, Docker 28.3.3, native arm64 build) on
2026-08-03, via `docker run --gpus all`:

**Pass.** A 45 s soak and a 600 s soak both reported `THERMAL_SOAK_PASS`, exit 0.
The 600 s run: 3984 iterations, `miscompares=0`, `sdc_detections=0`,
`nonfinite_count=0`, `throttle_count=0`, `throttle_reasons=none`,
`sustained_clock_pct=69.48`, `smClockMHz=2087`, peak 83 °C, `ecc_errors=n/a`.

**Fail.** Exercised with a deliberately impossible floor
(`THERMAL_SOAK_MIN_CLOCK_PCT=99`):
`THERMAL_SOAK_FAIL: sustained SM clock 78.5% of rated boost over the soak, below
the 99.0% floor (peak 82C)`, exit 1, with every metric still on stdout. The
miscompare path was proven separately with `BURNIN_SOAK_INJECT_MISCOMPARES` —
see [`../gpu-burn`](../gpu-burn#verified-on-hardware) for that transcript; it is
the same shared code.

**Error.** Started without `--gpus`: `THERMAL_SOAK_ERROR: cudaGetDeviceCount:
CUDA driver version is insufficient for CUDA runtime version`, exit 3, with the
pre-soak configuration lines already on stdout.

**What could not be exercised on healthy hardware**: a real protective throttle,
a real miscompare, a real non-finite result, a real ECC event (GB10 has none to
report), a temperature-ceiling failure, and the MIG skip path. The clock-floor
and miscompare decision paths were proven by forcing them; the throttle branch
has never fired on this fleet, because nothing in it has ever throttled.

---

## Licensing

| component | licence | shipped? |
|---|---|---|
| `thermal_soak.cu`, `soak_core.cuh`, `nvml_dynamic.h` | Apache-2.0 (this project) | yes |
| third-party source | **none** | — |
| CUDA toolchain | NVIDIA CUDA EULA | **no** — build stage only, multi-stage |
| `libcuda.so.1`, `libnvidia-ml.so.1` | NVIDIA driver | **no** — injected at runtime by the NVIDIA Container Toolkit |

The load is a hand-written SGEMM, so unlike a cuBLAS-based burn there is no
NVIDIA toolkit library to ship and no site mount to arrange. See
[`../gpu-burn`](../gpu-burn) for the full reasoning; it is the same decision.

The build **fails** rather than shipping an image that drags in an NVIDIA `.so`:

```dockerfile
RUN ldd /out/thermal_soak | tee /out/ldd.txt \
    && ! grep -qiE 'libcud(art|a)|libcublas|libnv' /out/ldd.txt
```

Verified: the shipped binary links `libc.so.6` and nothing else.

---

## Multi-device

This runner measures **every device the pod was allocated**, not device 0
(docs/dev/multi-device.md). Request the node's whole board —
`nvidia.com/gpu: "8"` on an 8-GPU node — in `spec.resources.limits`; the
operator injects that as `BURNIN_RESOURCE_LIMITS`, and a pod handed fewer
devices than the runtime shows is refused (Error), never silently measured
partially.

Concurrent is the default: every device runs the load at once for the whole
window, because the measurement IS the board — a soak sliced into eight
consecutive `duration/8` windows is not a soak.
`BURNIN_DEVICE_CONCURRENCY=sequential` overrides it, giving each device
`duration / deviceCount` alone. `sustainedClockPct`, `gpuTempC`, `throttleEvents`
and `miscompares` are the fold across every device (worst clock, peak
temperature, summed throttle events, summed miscompares) — the gates above did
not have to change to mean "every device instead of one".

New keys: `deviceCount` (Acceptance — gate `deviceCount Equal 8` so a pod
handed one card fails instead of certifying it), `devicesVisible`,
`deviceWindowS`, `deviceConcurrency`, `worstDeviceIndex`/`worstDevicePciBusId`,
`deviceHomogeneous`, and `sustainedClockSpreadPct` (n/a on a single-device
node, under MIG, or on a heterogeneous board — gate it `RequiredIfMeasurable`).
When more than one device reported, a `per-device.json` artifact carries every
device's own reading. Across a segmented soak, `worstDeviceIndex` and
`worstDevicePciBusId` travel with `sustainedClockPct`: they name the slowest
device of the window whose reading the aggregate kept, not of the last window.

### The reference digest, per device

Each device digests its reference GEMM, and the soak prints one node digest,
`referenceDigest`, combined across the devices in device order: the value the
operator carries into the next segment (`docs/soaks.md`). Beside it, each
device's own 52-bit digest is printed as `referenceDeviceDigests`
(`0:<digest>,1:<digest>,…`) and as `reference_digest` in that device's
`per-device.json` row, so a node digest that moved can be traced to the device
that moved it. Both are printed only when every planned device produced a
digest. On a segmented soak the operator compares the per-device values across
segments of the same seed and names the device in
`referenceDriftWorstDeviceIndex`, with each device's count in
`referenceDriftDevices`. The node digest's value is unchanged by this, so a
golden recorded from an earlier image still applies.

## Requirements on the node

- an NVIDIA accelerator, and the NVIDIA Container Toolkit
- `NVIDIA_DRIVER_CAPABILITIES` must include **`compute`** (mounts
  `libcuda.so.1`) and **`utility`** (mounts `libnvidia-ml.so.1`). The image sets
  both. Without `utility` there is no temperature, clock or throttle telemetry
  and the runner exits Error rather than pretending the hardware is fine.
- device memory for four `N × N` float buffers (1 GiB at the default `N=8192`),
  shrunk automatically if less is free
- runs as non-root (`65532:65532`); no privileges, no host mounts — **unless**
  the profile opts into the Xid watch, which needs `/dev/kmsg` mounted plus
  `privileged: true` and `runAsUser: 0` (see [The Xid
  watch](#the-xid-watch-and-what-the-pod-needs-for-it)). Declining the grant
  costs only that evidence: `xid_source=none`, `xid_count` omitted, every other
  measurement unchanged

## The series, and whether the clock settled

The soak samples clocks, temperature, power and throttle reasons every
`BURNIN_SOAK_SAMPLE_INTERVAL_MS` (250 ms by default). The whole series now
leaves the runner as a fenced `telemetry.jsonl` artifact (#546): one line per
sample per device, a field omitted on any sample where the driver did not
return it, bounded to 200 KiB and thinned evenly with a header saying so. It is
evidence about the verdict and never part of it.

Whether the clock settled is answered from that artifact, not printed:
`burnin compare --drift --telemetry <telemetry.jsonl>` cuts each device's
post-warm-up SM clock into 16 window means and fits a Theil-Sen slope with its
interval and a Holm-corrected trend test (docs/bare-metal.md). It replaced
`smClockSteadyStateDeltaPct` (#547), the signed split-half drift this runner
used to print (on a GB10 at 90 s it read −4.43 % while the soak passed); images
built before that still print it. Drift is evidence and cannot be gated: how
long a soak runs is a scheduling choice, not a property of the part.

Shared byte-for-byte with gpu-burn and power-swing through `soak_series.h`,
whose unit test lives in `runners/common/soak_series_test.cc`.

## The device log: buckets and events, in UTC

Beside `telemetry.jsonl`, every soak engine (this one, gpu-burn, power-swing
and both ROCm soaks) emits a fenced `devlog.ndjson` artifact (#755), bounded to
96 KiB. Its first line is a header carrying `"schema":1`; every other line is
either

- a **bucket**: one device's count and `[min, mean, max]` of temperature,
  power, SM clock and per-kernel throughput (`tflops`: the slowest, mean and
  fastest kernel that completed in the window), with the OR of the throttle
  masks seen in it and the window's first and last reading as UTC timestamps;
  or
- an **event**: a throttle-mask transition, a gap in the sampler, new data
  miscompares, a rise in the ECC error count (NVIDIA), or a kernel fault line
  verbatim (NVIDIA Xid; amdgpu reset and uncorrectable-RAS lines on ROCm,
  matched with the same patterns the ROCm verdict counts), each with the UTC
  time it was observed.

When a device's buckets fill, neighbours merge and the width doubles, so a
week-long soak keeps the whole run at a coarser resolution, and a short
excursion is still the max of whatever bucket now covers it, which plain
subsampling cannot promise. Events keep the first and the last of the run and
count what was dropped between them; throttle transitions are kept apart so a
chattering power cap cannot push a miscompare out. A field the driver did not
return is omitted, never written as zero. ROCm buckets carry no throttle mask.

fabric-soak, memory-stress and memory-retention emit the same artifact from a
Go copy (`devlog.go`, byte-identical in the three): per-window bandwidth and
failed or refused windows with port-counter rises; stressapptest's hardware
errors and final status; per-pattern bit flips and verify time.

In-cluster, a run's artifacts share one 900 KiB ConfigMap. When a pod's
evidence would not fit, the operator evicts the MIDDLE of the record first:
the first and latest segment of each result, every non-passing segment and
the one before it are never evicted, and an evicted ref keeps its name, size
and digest with a note saying it was given up for space.

Shared byte-for-byte through `devlog.h`, unit-tested by
`runners/common/devlog_test.cc` and, through the real `pkg/runner` parser and
a JSON decoder, by `runners/devlog_test.go`.
