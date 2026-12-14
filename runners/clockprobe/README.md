# `clockprobe` runner — sustained clock under load

Runner image for the `clockprobe` [`TestKind`](../../api/v1alpha1/burnintest_types.go):
hold a known, steady, clock-bound load and assert the accelerator actually
**sustains** its rated clocks.

## Why this test exists

The fault it catches is a GPU pinned in a low P-state that reports perfectly
healthy utilization. The node looks busy, `nvidia-smi` shows 100% utilization,
every liveness and readiness check passes, and the part simply runs at a
fraction of its rated clock. On GB10 (DGX Spark) this is the **USB-C
Power-Delivery wedge**: an under-spec supply, a degraded cable, or a PD contract
that negotiated a lower wattage silently caps the board power budget, and the
part clocks down and stays down.

A fleet with this fault delivers correct results, slowly, forever. The loss
shows up only in training-job wall-clock, usually months later and attributed to
the model rather than the hardware.

Most of the suite really is blind to it — every one of these asserts correctness
or health, and none of them asserts speed:

| test | why it passes anyway |
|------|----------------------|
| `compute-smoke` | the arithmetic is still exactly right, just slower |
| `dcgm-diag` | nothing is faulty; no counter moves |
| `memory-bw` | the memory path is not what was capped |
| `host-health` | it counts faults, and a wedge latches none; it reports `powerDrawW` as evidence but reads no clock |

**`thermal-soak` is the exception, and this runner does not claim otherwise.**
It applies its own sustained-clock floor — `THERMAL_SOAK_MIN_CLOCK_PCT`, default
**60 %** of rated boost — and returns `THERMAL_SOAK_FAIL` below it
([`thermal_soak.cu`](../thermal-soak/thermal_soak.cu)). That floor is set ten
points under the **measured** 69.9 % sustained-clock asymptote of a healthy
Spark, not against a wedge — but this project's **estimate** of where a wedge
lands, near **20 %** of rated boost, is far enough under 60 that a wedged part
put through a soak should fail the soak. Estimate, not measurement; see
[what is not verified](#what-is-not-verified) below.

So `clockprobe` earns its place on **cost and attribution**, not on exclusive
coverage:

- **Cost.** This probe defaults to **60 s** (10 s floor) against `thermal-soak`'s
  **900 s**, and the sample acceptance profile soaks for 1800 s. That is the
  difference between a gate you can afford to run on every node at enrollment
  and on every reboot, and one you run overnight. A wedge that only a 15-minute
  soak would have caught is a wedge that ships.
- **Attribution.** `thermal-soak`'s clock floor is explicitly a **backstop**, not
  its verdict — a soak failure says "this part was slow *or* hot *or* throttling"
  and hands a human a soak log to disentangle. This runner isolates the clock
  signal: it holds a clock-bound load with no memory traffic and no thermal
  agenda, then reports `pdWedgeSuspected`, `throttleClassification`,
  `powerLimitRatioPct` and `tempAtMinClockC`. A wedge comes back named as a
  wedge, pointing at a cable or a supply, rather than as a soak that did not
  pass.

### What is not verified

That `thermal-soak` actually fires on a genuinely wedged part is **inferred from
reading its source**, not observed. Its floor logic and its default were read out
of `thermal_soak.cu`; no wedged Spark was available to run either test against.
Three things follow that a reader should not have to guess at:

- The soak's floor is only applied when the clock could be read at all
  (`m.clockKnown`). A part whose clock NVML will not report is not judged against
  the floor by that runner.
- **Where a wedge actually lands has never been measured by this project.** The
  20 % figure is an ESTIMATE: a researched pin point of ~611 MHz over the 3003 MHz
  rated boost this fleet reports (611/3003 = 20.3 %), corroborated only in order
  of magnitude by GEP-0178's independent "~4× slow while reporting 96 %
  utilization". Neither this runner nor `thermal-soak` has produced a number from
  wedged silicon. A 30–50 % figure appeared in earlier revisions of this file and
  of `thermal_soak.cu`, each citing the other and neither citing a measurement;
  it has been dropped rather than reconciled, because it had no derivation to
  reconcile.
- The 60 % floor is calibrated per hardware class **and per soak duration**, and
  from healthy parts only. On other parts, or at a duration the floor was not
  calibrated for, the margin between a wedge and a healthy soak is not
  established.

**What IS established, so a reader does not treat everything here as unknown.**
The healthy-hardware side is measured, on two GB10 Sparks: a healthy part holds
83.22 % of its 3003 MHz rated boost at 25 s and decays to 69.90 % by 600 s, on a
discrete P-state, with **zero throttle reasons latched** — which is why
`throttleEvents` is the thermal verdict and the clock floor is a backstop rather
than a performance gate. The 60 % default is derived from that number and from
nothing else: ten points of headroom under the 69.9 % asymptote this fleet
produced. What is missing is only the other end of the scale — where a wedged
part lands — and that is what issue #61 exists to measure.

Confirming both runners against a deliberately under-powered Spark is the
outstanding piece of work here, and is tracked as
[#61](https://github.com/baldwinSPC/glimmer-burnin/issues/61). Until that lands,
no threshold in this repository should be tightened on the strength of the 20 %
estimate.

## Workload

A register-resident FP32 FMA chain: eight independent `fmaf` chains per thread,
looped, with no loads, no stores and no shared memory. `blocks = SMs × 8`,
256 threads per block.

That shape is chosen for two properties:

- **Clock-bound.** Nothing else can make it slower. Achieved throughput moves in
  lockstep with achieved clock, which gives an independent cross-check on the
  clock the driver reports — if `sustainedClockPct` and the throughput ratio
  disagree, one of them is lying.
- **Exactly countable.** FLOPs are `threads × iterations × 8 × 2`, so
  `sustainedThroughputTflops` is a measurement, not a figure derived from a
  nameplate constant.

The iteration count is **calibrated on the live part** so one launch takes about
50 ms, after a throwaway launch that pays for CUDA context creation. Work is
issued in ~1-second windows; NVML is sampled (default every 100 ms) only while
the stream is demonstrably busy, so no idle sample can dilute the mean.

`BURNIN_DURATION_SECONDS` is honoured: the first `warmup_s` seconds run the same
load with sampling **disabled**, and the remainder is the measurement window. The
warm-up is not optional — an unwarmed part sits at idle clocks legitimately, and
sampling through the ramp would fail healthy nodes.

## Telling a thermal throttle from a PD wedge

Both present as a low clock. Treating them alike would make the test useless:
thermal throttling under sustained heat is expected behaviour and is
`thermal-soak`'s business, while a PD wedge is a broken node.

| | sustained clock | temperature | throttle reason mask | power limits |
|---|---|---|---|---|
| **thermal** | low | **high** | `swThermalSlowdown` / `hwThermalSlowdown` / `hwSlowdown` | enforced ≈ default |
| **PD wedge** | low | **low** | `swPowerCap` / `hwPowerBrake`, or nothing at all | enforced **well below** default |

The runner emits all four columns, plus `temp_at_min_clock_c` — the temperature
at the *slowest observed sample*, which is the single most legible number for a
human triaging the difference.

**If temperature cannot be read, the shortfall is not attributed to heat.** An
unknown measurement must never buy the more lenient floor; that is the same
fail-closed rule `pkg/verdict` follows.

## Output contract

| Result | stdout | Exit |
|--------|--------|------|
| Pass | `CLOCKPROBE_PASS` | 0 |
| Fail | `CLOCKPROBE_FAIL: <reason>` | 1 |
| Not applicable | `CLOCKPROBE_SKIP: <reason>` | 2 |
| Unjudged | `CLOCKPROBE_ERROR: <reason>` | 3 |

Metrics are `key=value` lines on stdout and are **always printed before the
decision**, so a failing, skipping or erroring run still leaves its full
evidence behind.

### Skip (exit 2) — the test does not apply

- **No accelerator visible to the container.** Nothing whose clock could be
  probed.
- **MIG is enabled.** SM clock is a device-wide property; a clock sampled from
  inside one MIG instance cannot be attributed to that instance's load.
### Error (exit 3) — we do not know, and will not guess

`Error` is not `Fail`. These paths mean the runner could not produce a verdict;
none of them condemns the hardware.

- **No rated SM boost clock.** Without a nameplate denominator there is no
  portable percentage. A missing nameplate is an *unjudged* part, not a slow
  one — and not a Skip either: a Skip needs positive evidence that the test
  does not apply ([runner contract](../../docs/runner-contract.md)), and an
  unreadable clock is missing evidence. No part is known not to report one
  (#969).
- **No rated memory clock** (#301), by the same rule: `memClockPct` is a
  gateable floor, so a part whose memory-clock denominator could not be read is
  unjudged. The one exception is positive evidence that there is nothing to
  rate: NVML answering `NOT_SUPPORTED` for `NVML_CLOCK_MEM` (a unified-memory
  part such as GB10), which reports `rated_mem_clock_mhz=n/a` and
  `mem_clock_pct=n/a` instead. Any other failed read is `Error`, and the reason
  names the NVML return code.

- An accelerator is visible but **`libnvidia-ml.so.1` cannot be loaded**. That
  is a container misconfiguration (`NVIDIA_DRIVER_CAPABILITIES` must include
  `utility`), not a property of the node. Skipping here would quietly report
  "not applicable" for an entire fleet whose toolkit was set up wrong.
- `nvmlInit` fails, the device handle cannot be resolved, or the load kernel
  fails to launch or run.
- **No clock samples were taken.** The probe measured nothing.
- **Mean GPU utilization under load is below 50%.** The load did not land, so
  the sampled clock is not attributable to this test. Reporting a low clock here
  would condemn a node for the runner's own problem.
- A `CLOCKPROBE_*` environment variable or `BURNIN_DURATION_SECONDS` is not
  parseable as a number. Guessing a default would silently run a different test
  than the one that was asked for.

An `Error` run still prints everything it established — identity, configuration,
power limits, `elapsedS`, `samplesTaken`, `loadLaunches` — but deliberately does
**not** publish a derived `sustainedClockPct`. A percentage computed over a
window that was cut short is not the measurement that metric name promises, and
charting it beside real ones would make a broken run look like a slow node.

### Fail (exit 1)

Also a Fail, before anything is measured: the node is known (`BURNIN_EXPECTED_ACCELERATORS`, from its fingerprint) to carry more accelerators than this pod can see — `ExpectedHardwareAbsent`, decided before anything launches.

`sustainedClockPct` below the applied floor. Two floors exist, and which one was
applied is reported as `clockFloorBasis`:

- `general` — `CLOCKPROBE_MIN_SUSTAINED_CLOCK_PCT`, default **70**.
- `thermal` — `CLOCKPROBE_MIN_THERMAL_CLOCK_PCT`, default **50**, applied only
  when the shortfall is attributable to heat: mean temperature at or above
  `CLOCKPROBE_THERMAL_TEMP_C` (default 80) **and** a thermal reason latched in
  the mask. It is clamped so it can never be stricter than the general floor —
  a thermal allowance exists to excuse an expected shortfall, not to invent a
  second way to fail.

The runner's own floors are a backstop for a probe run with no thresholds at
all. A fleet gate belongs in the `BurnInTest`, on `sustainedClockPct`, where the
number is visible and reviewable.

## Metrics

Keys below are what the runner prints; the second column is the canonical name
[`pkg/runner`](../../pkg/runner/parse.go) normalises it to and a threshold is
written against.

### Identity and configuration

| key | canonical |
|-----|-----------|
| `gpu_name`, `compute_cap`, `pci_bus_id`, `driver_version`, `mig_mode` | `gpuName`, `computeCap`, `pciBusId`, `driverVersion`, `migMode` |
| `duration_requested_s`, `warmup_s`, `sample_window_s`, `elapsed_s` | `durationRequestedS`, `warmupS`, `sampleWindowS`, `elapsedS` |
| `clock_floor_pct`, `thermal_clock_floor_pct`, `thermal_temp_threshold_c` | `clockFloorPct`, `thermalClockFloorPct`, `thermalTempThresholdC` |
| `load_threads`, `load_iters_per_launch`, `load_launches`, `samples_taken` | `loadThreads`, `loadItersPerLaunch`, `loadLaunches`, `samplesTaken` |

### The measurement

| key | canonical | notes |
|-----|-----------|-------|
| `sustained_clock_pct` | `sustainedClockPct` | **the acceptance metric.** Mean SM clock over the window as a percentage of rated boost |
| `sm_clock_mhz` | `smClockMHz` | mean SM clock, absolute; SKU-specific, so a fleet gate belongs on the percentage |
| `mem_clock_mhz` | `memClockMHz` | mean memory clock |
| `rated_boost_clock_mhz` | `ratedBoostClockMHz` | the denominator, read back from the driver so the ratio can be audited |
| `mem_clock_pct` | `memClockPct` | mean memory clock as a percentage of rated memory clock, the memory-domain analog of `sustainedClockPct` and the floor a memory-side clock pin is gated on (#301); the worst device's on a multi-device node. **Gateable, with no default threshold**: nobody has yet watched a wedged part's memory clock and confirmed whether it moves, so measure a healthy fleet before pinning a floor (see [thresholds](../../docs/thresholds.md#a-memory-clock-floor)). `n/a` where NVML answered `NOT_SUPPORTED` for the rated or the achieved memory clock; omitted when the achieved clock was never sampled for any other reason, which fails a gate closed |
| `rated_mem_clock_mhz` | `ratedMemClockMHz` | the denominator for `memClockPct`, read back from the driver (`nvmlDeviceGetMaxClockInfo`, `NVML_CLOCK_MEM`) the same way `ratedBoostClockMHz` is. `n/a` on `NOT_SUPPORTED`; any other failed read is `Error` |
| `power_limit_catalog_pct`, `sm_clock_catalog_pct`, `mem_clock_catalog_pct` | `powerLimitCatalogPct`, `smClockCatalogPct`, `memClockCatalogPct` | the driver's enforced power limit, max SM clock and max memory clock as a percentage of what the [hardware catalog](../../docs/hardware-catalog.md) records for this PCI device ID (read from sysfs). **The runner fails a device whose ratio is below `CLOCKPROBE_MIN_SPEC_PCT` (default 95; 0 reports without failing)**: a 600 W card enforced at 300 W, or a part whose driver describes slower clocks than its ID should have. Above 100 never fails. `n/a` when the catalog has no value for this part (today most parts: only the RTX PRO 6000 Server Edition has catalogued max clocks, and only it and H100 PCIe have a default power limit); omitted when the PCI ID or the driver reading was unavailable. The catalog is compiled in as `hwcatalog_gen.h`, generated by `go run ./hack/genclockprobecatalog` |
| `sm_app_clock_default_pct`, `mem_app_clock_default_pct` | `smAppClockDefaultPct`, `memAppClockDefaultPct` | the applications clock currently set (`nvmlDeviceGetApplicationsClock`) as a percentage of its default (`nvmlDeviceGetDefaultApplicationsClock`). Needs no catalog entry, so it catches an operator-lowered ceiling on any part; failed below `CLOCKPROBE_MIN_SPEC_PCT` like the catalog ratios. Both NVML calls are deprecated since NVML 13.0 and resolved with `dlsym`: omitted where absent |
| `min_sm_clock_pct`, `max_sm_clock_pct` | `minSmClockPct`, `maxSmClockPct` | the spread; a part that dips and recovers is different from one pinned flat |
| `sustained_fma_throughput_tflops` | `sustainedFmaThroughputTflops` | FP32 FMA, whole window. Deliberately **not** `sustainedThroughputTflops` — see below |
| `peak_fma_throughput_tflops` | `peakFmaThroughputTflops` | best single window |
| `throughput_consistency_pct` | `throughputConsistencyPct` | sustained ÷ peak. Catches a part that starts fast and collapses even when the mean still clears the floor |
| `gpu_utilization_pct`, `mem_utilization_pct` | `gpuUtilizationPct`, `memUtilizationPct` | the headline symptom: this reads healthy while the clock does not |

### Thermal and power

| key | canonical |
|-----|-----------|
| `gpu_temp_c` (peak), `mean_temp_under_load_c`, `temp_at_min_clock_c` | `gpuTempC`, `meanTempUnderLoadC`, `tempAtMinClockC` |
| `power_draw_w` (peak), `mean_power_w` | `powerDrawW`, `meanPowerW` |
| `enforced_power_limit_w`, `default_power_limit_w`, `power_limit_ratio_pct` | `enforcedPowerLimitW`, `defaultPowerLimitW`, `powerLimitRatioPct` |

`powerLimitRatioPct` is the PD contract made visible where the driver exposes
it (since #655 a device below `CLOCKPROBE_MIN_SPEC_PCT` of it fails, unless `CLOCKPROBE_EXPECT_POWER_LIMIT_W` says the cap is deliberate): an enforced limit well below the board's default is the wedge signature.

> **It is not available on GB10**, which is the part this project actually has.
> The driver reports `power.limit` as `[N/A]` there — a MEASURED fact, recorded
> in `pkg/contract`'s registry entry and by this runner in `nvmlUnsupported` —
> so both limits are missing and the ratio is omitted rather than computed. An
> omitted metric fails its threshold closed, so a gate on this must be scoped to
> parts known to answer.
>
> An earlier revision of this line said flatly that "on a wedged GB10 the
> enforced limit sits well below the board's default". That promised a reading
> the part cannot produce, on the one signal a reader would reach for first when
> hunting a wedge. On GB10 the evidence is `sustainedClockPct` with
> `throttleClassification` and `pdWedgeSuspected` beside it — which is why those
> exist.

### Throttle evidence

| key | canonical |
|-----|-----------|
| `throttle_events` | `throttleEvents` — *transitions into* a capped state, not a sample count |
| `throttled_samples` | `throttledSamples` — samples with any capping reason latched |
| `throttle_reasons_mask`, `throttle_reasons` | `throttleReasonsMask` (decimal OR across samples), `throttleReasons` (labels) |
| `gpu_idle_samples`, `applications_clocks_setting_samples`, `sw_power_cap_samples`, `hw_slowdown_samples`, `sync_boost_samples`, `sw_thermal_slowdown_samples`, `hw_thermal_slowdown_samples`, `hw_power_brake_samples`, `display_clock_setting_samples` | per-reason sample counts |
| `throttle_classification` | `throttleClassification` — `none` \| `thermal` \| `powerCap` \| `applicationClocks` \| `unknown` |
| `pd_wedge_suspected` | `pdWedgeSuspected` — `true` \| `false` \| `unknown`. `true` when slow **and** cool **and** not thermally throttled; `unknown` when the part is slow but no temperature could be read, since without one a wedge and a thermal throttle are indistinguishable |
| `clock_floor_applied_pct`, `clock_floor_basis` | `clockFloorAppliedPct`, `clockFloorBasis` |

`gpuIdle` is deliberately excluded from what counts as a throttle: an idle GPU is
not throttled, it is unloaded, and counting it would turn a broken load into a
hardware verdict.

### Metrics that are absent rather than zero

A read the driver refuses is **omitted**, listed in `nvml_unsupported`
(`nvmlUnsupported`) and counted in `unsupported_reads` (`unsupportedReads`).

This matters more than it looks. Emitting `throttle_events=0` for a node whose
throttle state was never read would satisfy a `throttleEvents == 0` threshold —
a missing measurement silently passing acceptance, the exact failure
[`pkg/verdict`](../../pkg/verdict/verdict.go) exists to prevent. Omitting
the metric makes that threshold fail instead.

### Memory health (#952)

As in vram-pattern, memory-bw and gemm-sweep, every device is read immediately before the load and after it, and the
kernel log is watched in between, by `mem_health.h` (byte-identical with
vram-pattern's; the full key table and rules are in
[`runners/vram-pattern/README.md`](../vram-pattern/README.md#memory-health-952)).
It adds the ECC window counts (`eccCorrected`, `eccUncorrected`, split by
DRAM/SRAM), the lifetime totals, the row remapper's state
(`remappedRowsPending`, `remappedRowsFailure`), the PCIe link deficits
(`pcieLinkGenDeficit`, `pcieLinkWidthDeficit`) and the soak family's Xid keys
(`xidEvents`, `xidFatalEvents`, ...). An uncorrected ECC error during the
window, or a fatal Xid on a device under test, fails the run (exit 1) whatever
the clock said. The Xid watch needs `/dev/kmsg` mounted with
`privileged: true` and `runAsUser: 0`; without it `xid_source=none`.

### Why the throughput metric has its own name

`sustainedThroughputTflops` is registered in `pkg/contract` and marked safe to
threshold on, and reusing it here would have been the obvious move. It is the
wrong move. That name belongs to `gpu-burn`'s heavy GEMM burn; this runner's
load is a register-resident FMA chain with no memory traffic, and on the same
healthy part the two figures differ by a large factor.

`pkg/contract`'s own rule is that sharing a name across two differently-obtained
figures is precisely the failure the convention exists to prevent. A profile
author whose threshold was calibrated against `gpu-burn` would silently condemn
every node this runner touched, and a fleet's stored history would interleave
two different quantities under one series.

So the name is `sustainedFmaThroughputTflops`, now registered in `pkg/contract`
with a description that says which load produced it — thresholdable, and
honestly distinguishable from the GEMM figure.

### Which of these can decide acceptance

Every canonical name above is registered in
[`pkg/contract/metrics.go`](../../pkg/contract/metrics.go), and each one states
whether a profile may gate a fleet on it. The short version:

| may gate on it (`Acceptance`) | why |
|---|---|
| `sustainedClockPct`, `minSmClockPct` | the mean and the worst single sample; the mean is the verdict, the minimum catches a dropout the mean hides |
| `memClockPct` | the memory-domain floor (#301). No default threshold: measure first, and gate it `RequiredIfMeasurable` on a fleet with unified-memory parts |
| `smClockMHz`, `memClockMHz` | absolute clocks; SKU-specific, so a fleet-wide gate belongs on the percentage |
| `sustainedFmaThroughputTflops`, `throughputConsistencyPct` | the clock-bound throughput and the collapse detector |
| `gpuTempC`, `meanTempUnderLoadC`, `powerDrawW`, `meanPowerW` | peak and mean of the two things a wedge moves |
| `enforcedPowerLimitW`, `powerLimitRatioPct` | the PD contract, absolute and SKU-portable |
| `throttleEvents`, `throttledSamples` | transitions into a capped state, and how long it lasted |

Everything else is `Evidence` — recorded, delivered and chartable, but refused
by `pkg/verdict.ValidateThresholds` as a basis for acceptance. Three groups:

- **Denominators and nameplate constants** — `ratedBoostClockMHz`,
  `ratedMemClockMHz`, `defaultPowerLimitW`, `peakFmaThroughputTflops`,
  `maxSmClockPct`. Each is published so the ratio computed from it can be
  audited; gating on one gates on the SKU, or on the single best sample, rather
  than on the part's health.
- **Configuration echoed back** — `durationRequestedS`, `warmupS`,
  `sampleWindowS`, `clockFloorPct`, `thermalClockFloorPct`,
  `thermalTempThresholdC`, `clockFloorAppliedPct`, `loadThreads`,
  `loadItersPerLaunch`, `loadLaunches`, `samplesTaken`. Inputs and probe
  bookkeeping; a threshold on one asserts something about this runner's
  configuration, not about the accelerator.
- **Labels, which are the load-bearing ones** — `pdWedgeSuspected`,
  `throttleClassification`, `clockFloorBasis`, `throttleReasons`,
  `nvmlUnsupported`, `configWarnings`, `gpuName`, `computeCap`, `pciBusId`,
  `driverVersion`, `migMode`. **Their values are not numbers.** A threshold is
  compared as a float64, so a gate on one of these fails closed on *every* node
  forever and the failure reads as a hardware verdict on healthy hardware — and
  before they were registered, nothing caught it: the names are valid, they
  carry no unit suffix, and an unregistered name is assumed thresholdable
  because the registry is deliberately an open world. Registering them is what
  makes the linter refuse the gate.

  `pdWedgeSuspected` and `throttleClassification` are the two most exposed,
  because they are what this runner presents as its wedge verdict and so the two
  a profile author reaches for first. **They do not need a gate.** The runner
  already fails the node itself (exit 1) with the classification in the message;
  these metrics exist to send an engineer to a cable rather than to a die.

The nine per-reason counters (`gpu_idle_samples` and friends) are deliberately
**not** registered. They are the mask's decomposition — the vendor's own enum,
scaled by the sample interval so they do not compare across profiles, and
already summarised for acceptance by `throttledSamples` and `throttleEvents`.
They carry none of the label metrics' danger, because they are ordinary
integers: a gate on one evaluates and means what it says.

They are not invisible, though. `clockprobe` is a kind whose runner this project
ships, so `verdict.ValidateThresholdsForKind` reports a gate on an unregistered
one and tells the author to register it — which is exactly the right moment to
ask, since writing a threshold is what promotes a name from incidental evidence
to something a fleet is accepted on. The finding is advisory and does not block
a run.

### A note for anyone adding a metric here

Only four `*_mhz` keys are aliased in `pkg/runner`'s `clockprobe` table
(`sm_clock_mhz`, `mem_clock_mhz`, `rated_boost_clock_mhz`,
`rated_mem_clock_mhz`). Generic
snake_case→lowerCamelCase folds `mhz` to `Mhz`, which is **not** the registered
`MHz` suffix, so any new unaliased `*_mhz` key lands as a name that declares no
unit — a clock recorded as a bare number that charts happily and compares
against nothing. That is why `min_sm_clock_pct` / `max_sm_clock_pct` are
percentages here rather than the MHz they were measured in. Add the alias first,
or use a unit whose lowercase spelling survives the fold.

And if the new metric's value is a **label** rather than a number — a state, a
name, a version, a comma-separated list — register it in `pkg/contract` with
`ThresholdUse: Evidence` in the same change. An unregistered label-valued metric
is assumed thresholdable, and the gate someone writes against it will fail every
node in their fleet and look like bad silicon.

## Configuration

| env | default | meaning |
|-----|---------|---------|
| `BURNIN_DURATION_SECONDS` | 60 | total probe wall time; set by the operator. Raised to a 10 s floor, with a `configWarnings` note, because a shorter probe cannot separate clock ramp from steady state |
| `CLOCKPROBE_MIN_SUSTAINED_CLOCK_PCT` | 70 | general floor |
| `CLOCKPROBE_MIN_THERMAL_CLOCK_PCT` | 50 | floor when the shortfall is attributable to heat |
| `CLOCKPROBE_EXPECT_POWER_LIMIT_W` | 0 (off) | a deliberately lowered power limit: the enforced limit is judged against this instead of the driver default and the catalog default, so a low-power mode passes while a limit below it still fails |
| `CLOCKPROBE_MIN_SPEC_PCT` | 95 | a device whose enforced power limit or max clocks are below this percentage of the catalogued values fails; 0 reports the ratios without failing (a deliberately lowered power mode needs it) |
| `CLOCKPROBE_THERMAL_TEMP_C` | 80 | mean temperature at or above which heat is a candidate explanation |
| `CLOCKPROBE_SAMPLE_INTERVAL_MS` | 100 | NVML sampling cadence, clamped to [10, 5000] |

An unparseable value is an `Error`, never a silent fallback to the default.

## Build

```sh
docker build --build-context common=../common -t glimmer-burnin-clockprobe:dev .
```

Build args: `CUDA_IMAGE`, `CUDA_ARCH_FLAGS`.

### Host architecture vs GPU architecture

These are two different axes and the image is published on both:

| axis | value | what it selects |
|---|---|---|
| host (CPU) | `linux/amd64` **and** `linux/arm64` | the machine the container runs on |
| GPU | `CUDA_ARCH_FLAGS` | the device code nvcc emits |

The image is a manifest list covering both host architectures, so an x86 node
and a Grace node pull the same tag. Nothing about the gencode list changes
between them — an `sm_90` cubin is the same device code either way.

### The gencode list

The default `CUDA_ARCH_FLAGS` builds real cubins for sm_80, sm_90, **sm_100**,
sm_120 and sm_121 plus a compute_121 PTX fallback. With CUDA's minor-version
binary compatibility (a cubin for CC X.Y runs on CC X.Z where Z ≥ Y) that covers:

| cubin | compute capability | parts |
|---|---|---|
| `sm_80` | 8.0 – 8.9 | A100, A10/A40, L4/L40S |
| `sm_90` | 9.0 | H100, H200, GH200 |
| `sm_100` | 10.0 – 10.x | B200, B300, GB200, GB300 |
| `sm_120` | 12.0 | RTX PRO 6000 Blackwell, RTX 50xx |
| `sm_121` | 12.1 | GB10 / DGX Spark |
| PTX | ≥ 12.1 | JIT fallback for anything newer |

`sm_100` was the one gap that mattered for x86 adopters: `compute_121` PTX
cannot JIT **down** onto CC 10.x, so before it a B200 had no code in this image
at all. An L40S (CC 8.9) runs the `sm_80` cubin rather than an `sm_89`-tuned
one, which is fine here — the measurands are achieved clock and FFMA throughput,
and a fleet declares its own thresholds against its own baseline.

That list is a **deliberate** contrast with
`compute-smoke`, which pins `sm_121a` with no fallback, and it is not a
relaxation of the "do not widen an arch target" rule:

- `compute-smoke` claims *"the real block-scaled FP4 instruction path executed"*.
  A JIT or emulation fallback could produce a passing result without ever
  touching the FP4 units, so the narrow target **is** the proof.
- `clockprobe` makes no claim about which instructions ran. Its measurands are
  achieved clock and the throughput of an ordinary FP32 FMA chain, and PTX JIT
  compiles FFMA one-to-one — a JIT'd loop runs on the same SMs at the same clock
  and can fake neither number. Meanwhile the fault it detects is a fleet-wide
  power-delivery problem, so refusing to run anywhere but GB10 would be the
  actual failure.

## Licensing

Everything in this directory is **Apache-2.0** original work
(`clockprobe.cu`, `nvml_dynamic.h`). This runner links **no third-party library
at all** — the load kernel is plain FP32 FMA and needs no math library, and
`nvml_dynamic.h` declares the ~15 NVML entry points it uses rather than
including the vendor's `nvml.h`. There is no GPL, LGPL, MPL or otherwise
copyleft component, and nothing here is dual-licensed.

The build is multi-stage specifically so the NVIDIA CUDA toolchain is used at
**build time only**. The published image contains our binary on a distroless
base and **no NVIDIA-licensed redistributable libraries**. The build asserts it:
it fails if `ldd` finds any `libcuda*` / `libcudart*` / `libnv*` dependency.

NVML is resolved at runtime by `dlopen`, never linked. That is what makes the
assertion satisfiable — `libnvidia-ml` has no static form, so `-lnvidia-ml`
would put a `DT_NEEDED` entry for an NVIDIA redistributable into the shipped
binary. The driver's own `libnvidia-ml.so.1` and `libcuda.so.1` are injected
into the container at runtime by the NVIDIA Container Toolkit.

## Multi-device

This runner measures **every device the pod was allocated**, not device 0
(docs/dev/multi-device.md). Request the node's whole board
(`nvidia.com/gpu: "8"`); sequential iteration is the default, since this kind
isolates ONE device's clock behaviour and dividing `BURNIN_DURATION_SECONDS`
across devices is what that isolation requires — `BURNIN_DEVICE_CONCURRENCY=all`
overrides it, running every device's full pipeline at once in its own thread
rather than dividing the window. `sustainedClockPct`, `minSmClockPct` and
`gpuTempC` are the fold across devices (worst clock, worst floor, peak
temperature); PASS/FAIL is decided per device from its OWN samples and then
combined (Fail > Error > Skip > Pass), so a healthy device is never un-passed
by another device's number. New keys: `deviceCount`, `devicesVisible`,
`deviceWindowS`, `deviceConcurrency`, `worstDeviceIndex`/`worstDevicePciBusId`,
`sustainedClockSpreadPct` and `fmaThroughputSpreadPct` (both n/a on a
single-device node). When more than one device reported, a `per-device.json`
artifact carries every device's own reading.

## Requirements on the node

- NVIDIA Container Toolkit **≥ 1.17** with the `nvidia` runtime registered
  (`nvidia-ctk runtime configure --runtime=docker`).
- `NVIDIA_DRIVER_CAPABILITIES` must include **`utility`** as well as `compute`.
  The image sets both; a pod that overrides the variable and drops `utility`
  gets no NVML, and this runner exits `Error` rather than pretending the
  hardware is fine.
- The pod must request a GPU (`nvidia.com/gpu`) — a `clockprobe` pod without one
  skips.
