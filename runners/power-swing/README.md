# `power-swing` runner — the transient a sustained soak cannot see

Runner image for the `power-swing` [`TestKind`](../../pkg/contract/vocabulary.go):
alternate a heavy, correctness-checked compute load between "on" and "off" on a
period, and report what happens in the seconds right after each ramp.

Implements TestKind `power-swing`. Shares its entire engine with
[`../thermal-soak`](../thermal-soak) and [`../gpu-burn`](../gpu-burn) — same
GEMM, same NVML sampler, same reporting engine (`soak_core.cuh`) — and differs
only in its duty cycle, its stdout vocabulary, and in gating on correctness
alone. See [Shares its engine with thermal-soak](#shares-its-engine-with-thermal-soak-and-gpu-burn).

> **Hardware verification status: one part, both modes.** Built by CI and run
> on a 4-GPU NVIDIA RTX PRO 6000 Blackwell Server Edition node (driver
> 595.112.07, image `v0.11.2-unverified` from main, 2026-12-16):
> - **duty** 10 s/10 s for 600 s passed: 29 transitions, 0 miscompares, 0 Xid,
>   0 uncorrected ECC; `swing_peak_ramp_power_w` 614.6 W per device;
>   `swing_worst_post_ramp_clock_pct` 87.33% against 94.49% sustained;
>   116 new throttle events (29 ramps × 4 devices), all `swPowerCap`.
> - **pulse** at a 20 ms period: every fault counter 0 over 14975 steps, but
>   `pulse_power_step_w` read 0.0 W. `NVML_FI_DEV_POWER_INSTANT` is present on
>   that driver but does not resolve 20 ms phases, so the Required gate fails
>   closed (#1149).
>
> No external power meter or PSU/BMC log was available. Nothing else is
> verified on hardware: see [What is not verified](#what-is-not-verified).

---

## Why this test exists

[`thermal-soak`](../thermal-soak) holds a **sustained** load and catches a
cooling fault: the die reaches its steady state in seconds, the heatsink in
minutes, the chassis in tens of minutes, and a part that cannot hold its clock
or stay out of protective throttling once all three have caught up is unwell.

That tells you nothing about a **power-delivery transient** — a VRM that
cannot slew fast enough to keep up with a sudden load step, or a PSU that sags
for a few hundred milliseconds when several GPUs ramp together. Neither shows
up in a figure averaged, or even sampled at its worst, over a multi-minute
sustained hold: both show up only in the instant right after the load
changes, which a sustained soak's own sampling cadence is not aimed at
catching.

So this kind does the opposite of holding load. It alternates the load on a
period (`BURNIN_POWER_SWING_ON_SECONDS` / `_OFF_SECONDS`) and watches the
seconds right after each OFF → ON transition
(`BURNIN_POWER_SWING_RAMP_WINDOW_S`) for:

- the worst instantaneous SM clock seen in that window, as a percentage of
  rated boost (`swingWorstPostRampClockPct`) — a VRM that cannot keep up shows
  up as a clock dip concentrated in the ramp;
- the peak instantaneous board power seen in that window
  (`swingPeakRampPowerW`);
- any throttle-reason bit that appears during the ramp that was **not**
  already latched during the steady OFF phase immediately before it
  (`swingNewThrottleEvents`, `swingNewThrottleReasons`) — a reason that shows
  up specifically at the moment of the ramp, rather than one already present
  beforehand.

## Shares its engine with thermal-soak and gpu-burn

`soak_core.cuh`, `nvml_dynamic.h` and `kmsg/kmsg_watch.h` live once, in
[`../common`](../common), and all three runners take them with
`COPY --from=common` through the named build context `common=runners/common`
(#693); `kmsg/kmsg_watch.h` is also shared with the `-rocm` counterparts.
[`../thermal-soak/soak_contract_test.go`](../thermal-soak/soak_contract_test.go)
fails if any of them stops taking the shared copy. Edit the one copy in
`runners/common`.

The duty cycle itself lives in the shared engine, threaded through as an
**additive, defaulted** `DutyCycle*` parameter: `thermal_soak.cu` and
`gpu_burn.cu` call `soak::run(kKeys, kDeviceFold, &m)` exactly as before —
unchanged, unaffected, and covered by the shared contract test — while
`power_swing.cu` is the one caller that passes `&duty`.

---

## Output contract

| Result | stdout | Exit |
|---|---|---|
| Pass | `POWER_SWING_PASS` | 0 |
| Fail | `POWER_SWING_FAIL: <reason>` | 1 |
| Not applicable | `POWER_SWING_SKIP: <reason>` | 2 |
| Unjudged | `POWER_SWING_ERROR: <reason>` | 3 |

Metrics are `key=value` lines on stdout, printed **before** the decision and
**re-printed periodically** during the run (every
`BURNIN_SOAK_PROGRESS_INTERVAL_S`, default 15 s) — the identical discipline
`thermal-soak` documents, for the identical reason: a log truncated at any
point still parses into a complete, coherent snapshot.

### Skip (exit 2) / Error (exit 3)

Identical causes to [`thermal-soak`'s own list](../thermal-soak/README.md#skip-exit-2--the-test-does-not-apply):
no accelerator visible or MIG enabled on every device (Skip — a MIG device
beside measured ones is counted in `devices_unjudged` instead, and the
measured ones are judged); the CUDA driver unusable from
the container, `libnvidia-ml.so.1` absent while an accelerator is visible,
allocation or launch failures, no iterations completed, mean utilization
under load below 50% (averaged over the load-on phases only, so the off time
does not count against it), or a malformed environment variable (Error).

**One error is specific to this kind**: `BURNIN_DURATION_SECONDS` too short to
complete two full on+off cycles. See
[The duration-vs-cycle refusal](#the-duration-vs-cycle-refusal) below.

### Fail (exit 1) — correctness only

Checked in this order:

1. `miscompares > 0` — silent data corruption.
2. `nonfiniteCount > 0` — a NaN or Inf in a result whose operands are all
   finite.
3. `eccUncorrected > 0` — an uncorrected ECC error during the window, gpu-burn's
   rule (`ecc_gate.h`, #950). Judged only when the counter was read; an unread
   counter is omitted, so a profile's `eccUncorrected` gate fails closed.

Before any of those, it is a Fail when the node is known (`BURNIN_EXPECTED_ACCELERATORS`, from its fingerprint) to carry more accelerators than this pod can see — `ExpectedHardwareAbsent`, decided before anything launches (both modes).

**That is the whole list.** Unlike `thermal-soak`, there is no throttle check
and no clock-floor check here — see the next section.

---

## What is deliberately not asserted — thresholdless by design

**This kind gates on correctness only.** It does not fail on
`throttleEvents`, and it does not fail on any `swing_*` field — those are
evidence, always reported, never gating. The issue this kind was filed
against says so explicitly: *"Thresholdless until measured on the fleet."*

Nobody has yet watched a real VRM/PSU transient on this project's own
hardware, so there is no calibrated floor for `swingWorstPostRampClockPct` or
ceiling for `swingPeakRampPowerW` to gate on. Publishing an uncalibrated one
would fail healthy nodes on noise, or pass a genuine transient on a floor set
too low — the exact trap `thermal_soak.cu`'s own `kDefaultMinClockPct` comment
documents deriving 60% (not the intuitive 90%) from **measured** fleet data
before it was safe to ship. Once a fleet has run this kind and a real
transient has been observed and characterised, a future revision can propose
a threshold from that data.

### The duration-vs-cycle refusal

A run shorter than two full on+off cycles never completes even one clean
ramp-to-ramp comparison, so `power_swing.cu` refuses (`POWER_SWING_ERROR`)
rather than running a truncated, meaningless duty cycle.

This is a **refusal**, not a raise-and-warn — a deliberate difference from
`thermal-soak`'s own duration floor, which silently raises a too-short
request to 15 s. That floor compares ONE value (`BURNIN_DURATION_SECONDS`)
against its own small, bounded minimum. Here TWO independently configured
knobs are involved (the requested duration, and the on/off cycle length a
site chooses separately), and the gap between what was asked for and what
the configured cycle needs can be large — silently running several times
longer than requested risks running past the pod deadline the operator
computed from the original, unraised duration, turning a configuration
mismatch into a pod eviction partway through rather than an immediate,
legible refusal.

---

## Configuration

| env | default | meaning |
|---|---|---|
| `BURNIN_DURATION_SECONDS` | 900 | total wall time; must be at least `2 * (BURNIN_POWER_SWING_ON_SECONDS + BURNIN_POWER_SWING_OFF_SECONDS)` or the run refuses (see above) |
| `BURNIN_POWER_SWING_ON_SECONDS` | 10 | how long the load is held on, per cycle. Raised to a 1 s floor if configured lower |
| `BURNIN_POWER_SWING_OFF_SECONDS` | 10 | how long the device idles (no kernel in flight), per cycle. Raised to a 1 s floor if configured lower |
| `BURNIN_POWER_SWING_RAMP_WINDOW_S` | 3 | how long after a ramp starts counts as "post-ramp". Raised to a 1 s floor, and clamped down to the on-phase length — a ramp window longer than the on-phase itself is nonsensical |

Every other engine knob (`BURNIN_SOAK_MATRIX_N`, `BURNIN_SOAK_SAMPLE_INTERVAL_MS`,
`BURNIN_SOAK_PROGRESS_INTERVAL_S`, `BURNIN_SOAK_INJECT_MISCOMPARES`) is the
same shared engine and behaves identically to
[`thermal-soak`'s own table](../thermal-soak/README.md#configuration).

A value that cannot be parsed is a configuration Error, not a default:
guessing would run a different test than the one that was asked for while
reporting success.

**`BURNIN_DEVICE_CONCURRENCY=sequential` defeats this kind's whole point.**
This engine's shared `BURNIN_DEVICE_CONCURRENCY` knob (default `all`) decides
whether a multi-device node's devices ramp together or one at a time. Under
`sequential`, each device duty-cycles on its own schedule while every other
device sits untouched — so no two devices are ever ramping at the same
wall-clock moment, and a board-wide PSU sag when *several* GPUs ramp together
(the failure this kind exists to catch) can never be observed. It still
measures something real per device, just not that; the engine warns at
runtime if you select it anyway. Leave this at the default on a multi-device
node.

---

## Metrics

### Correctness (the acceptance gate)

| raw key | canonical | |
|---|---|---|
| `miscompares` | `miscompares` | count of computed values that differed from the reference |
| `nonfinite_count` | `nonfiniteCount` | count of NaN/Inf values |

### Duty-cycle evidence — never gated on

| raw key | canonical | |
|---|---|---|
| `swing_transitions` | `swingTransitions` | count of OFF→ON transitions (ramps) completed |
| `swing_worst_post_ramp_clock_pct` | `swingWorstPostRampClockPct` | lowest instantaneous SM clock, % of rated boost, seen inside any post-ramp window. Omitted if no ramp sample was taken or the rated clock could not be read |
| `swing_peak_ramp_power_w` | `swingPeakRampPowerW` | highest instantaneous board power seen inside any post-ramp window. Omitted if no ramp sample with a working power read was taken |
| `swing_new_throttle_events` | `swingNewThrottleEvents` | count of post-ramp windows during which a throttle-reason bit appeared that was not already latched during the steady OFF phase before it. Omitted on a device whose throttle reasons could never be read at all |
| `swing_new_throttle_reasons` | `swingNewThrottleReasons` | human-readable, comma-separated names of those bits ("none" when none appeared) |
| `swing_on_seconds`, `swing_off_seconds`, `swing_ramp_window_s` | (unregistered; generic normalisation) | the resolved (post-clamp) duty-cycle configuration, echoed before the run so a pod killed at its deadline still records what it was going to be judged against |

### Load, thermal, power and identity evidence

Everything [`thermal-soak` reports](../thermal-soak/README.md#load-thermal-and-power-evidence)
from the shared engine — `sustainedClockPct`, `smClockMHz`, `gpuTempC`,
`powerDrawW`, `throttleEvents`, `throttleReasons`, `eccErrors` (or `n/a` on a
part with no ECC subsystem, e.g. GB10), `xidEvents`, `sustainedThroughputTflops`
— is reported here too, from the identical GEMM+verify load. None of it gates
this kind; correctness is the only acceptance decision it makes, with one
exception from the shared engine: a kernel-log line the signature table
(`kmsg/kernsig_table.h`) classes as **fatal**, naming a device this run
exercised, is exit 1 (`POWER_SWING_FAIL`, counted as `xid_fatal_count`), as in
[thermal-soak](../thermal-soak/README.md#the-xid-watch-and-what-the-pod-needs-for-it).
The `xidEvents` count itself never changes the exit code.
A fatal NVSwitch SXid is exit 1 the same way (`sxid_fatal_count`), and the
shared engine prints the NVLink node figures and `nvlink-links.jsonl` over the
run, as in [thermal-soak](../thermal-soak/README.md) (#679).

### Multi-device

This runner measures **every device the pod was allocated**, not device 0
(`docs/dev/multi-device.md`), through the same shared `device_fold.h` every
converted runner in this repository carries. The correctness and thermal/power
figures fold exactly as `thermal-soak`'s do (worst device for a floor, sum for
a windowed count). The four `swing_*` figures fold the same way:
`swingTransitions` is identical across devices by construction — every device
follows the same wall-clock schedule — so it folds `Once`;
`swingWorstPostRampClockPct` is `Min` (a floor), `swingPeakRampPowerW` is `Max`
(a ceiling), `swingNewThrottleEvents` is `Sum` (a windowed count).

---

## Rack synchronisation (#686)

One node stepping its load tells you about that node's VRMs and PSU. A power
shelf or busbar sees the SUM of every tray's step, which only has an edge if
the trays step together. Synchronised mode makes them, with **no network
channel**: the operator stamps one wall-clock schedule into every pod of the
test and each runner derives the same edges from it and its own clock.

**Requesting it.** Annotate the `BurnInRun` (experimental; a typed API field is
a follow-up once a rack has run it):

```yaml
metadata:
  annotations:
    burnin.glimmer.ai/power-sync: '{"periodMs":30000,"dutyPct":20,"leadSeconds":90,"maxHighNodes":1}'
```

Every field is optional (defaults: `periodMs` 20000, `dutyPct` 50,
`leadSeconds` 90, `maxHighNodes` 1); unknown fields are refused. It is
validated and pinned at start, so editing it mid-run changes nothing. It
applies to every Node-scope `power-swing` test in the profile, and the run is
refused before any node is touched when:

- the profile has no such test, or a test's `runner.env` sets `BURNIN_SYNC_*`
  or `BURNIN_POWER_SWING_ON_SECONDS`/`_OFF_SECONDS` (the schedule is the only
  source of the phases);
- `maxConcurrentNodes` is below the number of targets (every target must be
  loaded at once);
- **the facility ceiling does not fit.** `maxHighNodes` is how many nodes may
  be in the high phase at once, and it **defaults to 1** because the operator
  knows nothing about a site's power budget. Targets are split into cohorts of
  at most `maxHighNodes` (in target order), each given an equal slice of the
  period; a slice must hold the on-phase plus a 1 s guard (a device steps down
  when its in-flight kernel completes, not at the scheduled instant). Stage
  the amplitude up by raising `maxHighNodes` run by run — the first run is never
  the full-rack step;
- `leadSeconds + periodMs` exceeds 240 s (a pod may not wait longer than the
  operator's own overdue reaper allows).

**What each pod gets.**

| env | meaning |
|---|---|
| `BURNIN_SYNC_START_UNIX_NS` | the grid origin, shared by every node (wall clock, ns) |
| `BURNIN_SYNC_PERIOD_MS` | one on+off cycle |
| `BURNIN_SYNC_DUTY_PCT` | share of the cycle the load is on, 1-99 |
| `BURNIN_SYNC_PHASE_OFFSET_MS` | where this node's cohort's on-phase starts in the cycle |

The first pod of a test gets start = now + `leadSeconds`; every later pod (the
rest of the wave, a retry, the next segment) reads the grid off a pod already
carrying it and joins it at a grid point still reachable, so a retry steps in
phase with the nodes still running. The pod deadline grows by the wait.

**What the runner does.** It refuses (`POWER_SWING_ERROR`, exit 3) if the
planned start has already passed when it comes up, or if the schedule is
partial, malformed, or gives an on/off phase under 1 s (refused, not raised:
raising would move the node off the schedule the ceiling was checked against).
Otherwise it sleeps until 15 s before the start, brings its devices up, holds
them OFF until its first edge, then steps on the grid. The duration window
starts at the shared start, not at pod start.

| raw key | canonical | |
|---|---|---|
| `sync_steps` | `syncSteps` | OFF->ON steps taken against the schedule |
| `sync_step_lag_max_ms` / `_mean_ms` | `syncStepLagMaxMs` / `syncStepLagMeanMs` | how late steps landed after their scheduled edge, on this node's clock (host-side poll lateness; worst device) |
| `sync_clock_est_error_ms` / `sync_clock_max_error_ms` | `syncClockEstErrorMs` / `syncClockMaxErrorMs` | the error the host's time daemon (chrony/ntpd; phc2sys marks the clock synced) published to the kernel via `adjtimex(2)`. `n/a` when the kernel says the clock is UNSYNCHRONISED; omitted when it could not be read |
| `sync_period_ms`, `sync_on_ms`, `sync_phase_offset_ms`, `sync_wait_s` | (unregistered echoes) | the schedule as resolved, printed before the run |

All are evidence, never gated. Cross-node alignment is step lag PLUS clock
error; the clock figure is the daemon's claim, not a measurement — a node
cannot measure its offset from its peers without talking to them, and this
design deliberately does not.

Pulse mode's rack-level alignment, and its correlation with the power
shelf, is in "Rack alignment" below. **`burnin run` is single-host**: it has no host-list path
(multi-machine runs are one invocation per machine), so it stamps no schedule
and enforces no ceiling; a single host may still be driven on a schedule by
setting the `BURNIN_SYNC_*` variables in the suite's `runner.env`.

---

## Build

```sh
docker build --build-context common=runners/common -t power-swing runners/power-swing
docker run --rm --gpus all \
  -e BURNIN_DURATION_SECONDS=60 \
  -e BURNIN_POWER_SWING_ON_SECONDS=10 \
  -e BURNIN_POWER_SWING_OFF_SECONDS=10 \
  power-swing
```

Multi-stage: the CUDA toolchain is used at build time only, `nvcc` links no
NVIDIA-owned redistributable library (`-lnvidia-ml` never appears; NVML is
`dlopen`ed at runtime), and the build **fails** if `ldd` finds
`libcuda`/`libcudart`/`libcublas`/`libnv` in the shipped binary — the same
assertion `thermal-soak`'s Dockerfile makes, over the same reasoning. See its
[Licensing section](../thermal-soak/README.md#licensing) for the full
argument; nothing about it differs here.

Arch targets are the same fleet-wide list `thermal-soak` ships (`sm_80`,
`sm_90`, `sm_100`, `sm_120`, `sm_121`, plus PTX), for the same reason: this
kind's claim — the part held its clock and kept agreeing with itself, this
time through a duty cycle rather than a sustained hold — does not depend on
which real instruction path ran, so a PTX-JIT fallback cannot fake it.

---

## What is not verified

*Since written: the image is now built by CI and both modes have run on one
part (see the status note at the top); the list below still holds for every
other part and for the transient-detection premise.*

**Nothing about this runner has been verified on real hardware, and its CUDA
source has not even been compiled.** This session had no CUDA toolchain (no
`nvcc`) and no GPU available. The precedent for how to say this plainly is
[`../clockprobe`](../clockprobe)'s own #301 change: `go build`/`go vet`/`gofmt`
and the Go-side unit and contract tests are clean, but `power_swing.cu` and
its additions to the shared `soak_core.cuh` engine were checked by careful
manual review against the existing, working `thermal-soak`/`gpu-burn` code
they were modelled on — never compiled, never run.

Specifically unverified:

- that `power_swing.cu` and the modified `soak_core.cuh` compile at all under
  `nvcc`;
- that the duty cycle actually produces the alternating on/off load pattern
  it is designed to (the launch-gating and idle-relaunch logic in
  `runActiveDevices`);
- every `swing_*` metric's value, on any hardware;
- that this kind's whole premise — a VRM or PSU transient is detectable this
  way at all — holds on any real board. No power-delivery transient has ever
  been observed by this project; this kind exists to let someone start
  looking.

Before publishing a tag: build the image, run it against real hardware with
a short duty cycle, and confirm the alternating load is visible in the
reported `swing_*` evidence and (ideally) in an external power meter or the
node's own telemetry. File the hardware-verification issue this playbook
calls for (the shape of #237, #242, #265: what to run, what to capture, what
would falsify the design) before publishing.

---

## Licensing

Identical to [`thermal-soak`'s own table](../thermal-soak/README.md#licensing):
`power_swing.cu`, `soak_core.cuh` and `nvml_dynamic.h` are Apache-2.0
(this project), no third-party source is shipped, the CUDA toolchain is a
build-time-only dependency, and `libcuda.so.1`/`libnvidia-ml.so.1` are
injected at runtime by the NVIDIA Container Toolkit rather than baked in.

---

## Requirements on the node

Identical to [`thermal-soak`'s](../thermal-soak/README.md#requirements-on-the-node):
an NVIDIA accelerator, the NVIDIA Container Toolkit with driver injection
declared (this Dockerfile sets `NVIDIA_VISIBLE_DEVICES=all` and
`NVIDIA_DRIVER_CAPABILITIES=compute,utility`), and — for the `xidEvents`
window-scoped watch — `/dev/kmsg` reachable via `spec.runner.hostPaths`, which
degrades honestly (`xid_source=none`, `xidEvents` omitted) rather than
fabricating a zero when it is not mounted.

## Pulse mode — synchronised millisecond load steps

`BURNIN_POWER_SWING_MODE=pulse` replaces the seconds-scale GEMM swing with a
step train: every device on the node goes idle → full → idle on one shared
millisecond grid, so the board's power path sees the SUM of the steps at the
same instant. The default mode (`soak`, or unset) is unchanged.

**This mode is built to provoke a power-delivery fault.** A VRM that cannot
slew, a PSU that sags, or a rail that trips when every GPU steps together is
what it is looking for. `maxConcurrentNodes` (and #861's `maxHighNodes`, once
merged) decides how many nodes on one feed step at once; start with one.

### How a step is made

One host thread per device. Each computes the same grid from one anchor
(edge *k* = anchor + *k* × period), sleeps to 200 µs before the edge, spins
the rest, and launches an in-house FMA kernel on every SM that runs until
`edge + on-phase` on the device's global timer and then exits. The off-phase
has no kernel in flight. Each step's host-side lateness against its edge is
measured and reported; every device targets the same edges, so the worst
lateness also bounds the skew between devices.

The kernel checks itself: each thread runs eight fused-multiply-add chains
whose end values the host computes in advance with `std::fmaf` (IEEE 754 makes
a correctly rounded FMA exact), and any other result is a miscompare.

**Across nodes.** When `BURNIN_SYNC_START_UNIX_NS` is set (#861's power-sync
annotation injects it), the grid is anchored to that epoch on `CLOCK_REALTIME`
and every node steps in phase. A node that starts late joins at the next grid
point. Phase offsets are not applied in this mode, so every node steps
together. Alignment is only as good as the nodes' clock agreement, which must
be well under the period. Without the variable the grid is node-local
(`CLOCK_MONOTONIC`).

### Configuration

| env | default | meaning |
|---|---|---|
| `BURNIN_POWER_SWING_MODE` | `soak` | `pulse` selects this mode; anything else but `soak` is an Error |
| `BURNIN_POWER_PULSE_PERIOD_MS` | 100 | one idle→full→idle step; 2 to 10000 |
| `BURNIN_POWER_PULSE_DUTY_PCT` | 50 | share of the period at full load; 1 to 99 |
| `BURNIN_POWER_PULSE_SAMPLE_INTERVAL_MS` | 20 | NVML is read at most this often, once late in an on-phase and once late in the following off-phase |
| `BURNIN_DURATION_SECONDS` | 900 | wall-time budget, counted from start, or from the shared start when it is still ahead |
| `BURNIN_SYNC_START_UNIX_NS` | unset | shared grid anchor (see above) |
| `BURNIN_SYNC_BARRIER_PORT` | 29411 | Group scope: the port rank 0's start barrier listens on |
| `BURNIN_SYNC_BARRIER_TIMEOUT_S` | 240 | Group scope: how long a rank waits at the barrier for the rest; 10 to 280 |
| `BURNIN_SYNC_BARRIER_LEAD_MS` | 2000 | Group scope: how far ahead of the release the shared start is set; 500 to 15000 |

Out-of-range values are **refused** (Error), not clamped: the period and duty
are the test. Both phases must be at least 1 ms, and the duration must fit at
least 10 steps after a 500 ms lead and one period of waiting.

At short periods the NVML reads themselves can make the next edge late; that
lateness is reported, not hidden. Raise the sample interval if
`pulseStepLagMaxMs` is dominated by it.

### Verdict

Fail (exit 1), in this order, stopping every device at the first:

1. a device NVML reports lost or needing a reset (`pulseLostDevices`)
2. a kernel-log Xid whose PCI address names a device under test
   (`pulseXidEvents`; needs `/dev/kmsg`, see thermal-soak's README)
3. an uncorrectable volatile ECC error during the steps (`pulseEccUncorrected`)
4. the enforced power limit falling below its idle value: the platform
   capping the board (`pulsePowerCapDrops`)
5. a hardware-slowdown or power-brake throttle bit asserting that was not
   asserted at idle (`pulseHwSlowdownEvents`). Software power capping is not
   counted.
6. a miscompare or non-finite result from the self-checking kernel

Each of these is an event the run observed, so this mode needs no fleet
baseline to fail a node. The default mode stays thresholdless.

Error (exit 3): a CUDA error that nothing corroborates (no lost device, no
attributed Xid), fewer than 10 completed steps, or a configuration problem.
Skip (exit 2, `POWER_SWING_SKIP`): no accelerator visible, or every device in
MIG mode. A MIG device beside measured ones is counted in `devices_unjudged`
rather than skipping the whole run.

### Metrics

| raw key | canonical | gate? | |
|---|---|---|---|
| `pulse_lost_devices` | `pulseLostDevices` | Equal 0 | devices lost or needing reset |
| `pulse_xid_events` | `pulseXidEvents` | Equal 0 | Xids attributed to a device under test; omitted without `/dev/kmsg` |
| `pulse_ecc_uncorrected` | `pulseEccUncorrected` | Equal 0, `RequiredIfMeasurable` | `n/a` on a part with no ECC (GB10) |
| `pulse_power_cap_drops` | `pulsePowerCapDrops` | Equal 0, `RequiredIfMeasurable` | `n/a` where no power limit is reported (GB10) |
| `pulse_hw_slowdown_events` | `pulseHwSlowdownEvents` | Equal 0, `RequiredIfMeasurable` | `n/a` where throttle reasons are unsupported |
| `miscompares`, `nonfinite_count` | `miscompares`, `nonfiniteCount` | Equal 0 | the kernel's self-check |
| `pulse_steps` | `pulseSteps` | evidence | steps completed by every device |
| `pulse_missed_steps` | `pulseMissedSteps` | evidence | grid steps skipped because the host was over half an on-phase late |
| `pulse_edges_per_second` | `pulseEdgesPerSecond` | evidence | achieved edges per second |
| `pulse_step_lag_max_ms`, `pulse_step_lag_mean_ms` | `pulseStepLagMaxMs`, `pulseStepLagMeanMs` | evidence | host-side lateness against the grid |
| `pulse_power_on_w`, `pulse_power_off_w`, `pulse_power_delta_w` | `pulsePowerOnW`, `pulsePowerOffW`, `pulsePowerDeltaW` | evidence | node power late in each phase, summed over devices, and the step between them |
| `pulse_power_delta_min_device_w` | `pulsePowerDeltaMinDeviceW` | evidence | smallest single-device step; near 0 means a device is not stepping |
| `pulse_power_step_w` | `pulsePowerStepW` | GreaterThanOrEqual, Required | smallest single-device on−off step in NVML's **instantaneous** power (`NVML_FI_DEV_POWER_INSTANT`), read at the same sample points; `n/a` where any device's driver lacks the field |
| `pulse_min_clock_pct` | `pulseMinClockPct` | evidence | lowest on-phase SM clock, % of rated boost |
| `pulse_cuda_errors`, `pulse_xid_unattributed` | `pulseCudaErrors`, `pulseXidUnattributed` | evidence | |
| `power_swing_mode`, `pulse_sync`, `pulse_period_ms`, `pulse_duty_pct` | | evidence | configuration, echoed before the run |
| `sync_barrier_ranks`, `sync_barrier_skew_bound_ms`, `sync_barrier_clock_offset_max_ms` | `syncBarrierRanks`, `syncBarrierSkewBoundMs`, `syncBarrierClockOffsetMaxMs` | evidence | Group scope, rank 0 only: ranks that met, the worst start skew between any two, and the largest clock offset the barrier corrected |
| `sync_barrier_wait_ms` | `syncBarrierWaitMs` | evidence | Group scope: time this rank waited at the barrier |

**`pulsePowerDeltaW` is a lower bound.** NVML averages board power over a
window longer than a millisecond phase on most parts, so the delta shrinks
toward zero as the period shortens. On a 4x RTX PRO 6000 node with a 20 ms
period both phases read exactly 683.0 W: delta 0, and the run would still have
passed on its fault counters, having shown nothing about a swing it could not
see.

**`pulsePowerStepW` is the step a profile gates.** The same two sample points
also read NVML's instantaneous power field, and the smallest single-device
on−off step in those readings is reported. Where any device's driver lacks the
field it is `n/a`, never the averaged figure, so a Required gate on it fails
as unmeasurable rather than passing. `config/samples/power-pulse.yaml` gates
it at 50 W, a loose judgement. Whether the instantaneous field resolves a
millisecond phase on a given part, and from what period down it stops doing
so, needs hardware (see below). `power-swing-rocm` reads only amdgpu's
averaged power and declares it `n/a`.

Metrics are re-emitted every `BURNIN_SOAK_PROGRESS_INTERVAL_S` (default 15 s)
and at the end, so a log cut off partway through still parses into a
snapshot. Pulse mode reports node-level folds only. It does not write the soak
engine's per-device artifact or telemetry series.

### Across a rack: Group scope

At `scope: Group` every target node is one rank, and the ranks start the grid
together. Each rank sets its devices up and holds them idle, then checks in
with rank 0 over TCP (`BURNIN_ROOT_HOST`, port `BURNIN_SYNC_BARRIER_PORT`).
Rank 0 pings each rank eight times and keeps the exchange with the smallest
round trip, which gives that rank's clock offset to within half the round
trip. Once **every** rank has checked in, rank 0 picks a start
`BURNIN_SYNC_BARRIER_LEAD_MS` ahead and sends each rank that instant on the
rank's own clock. So no rank steps until all are present, and the alignment
does not depend on NTP: `syncBarrierSkewBoundMs` is the measured worst start
skew between any two ranks (the two largest per-rank bounds added). Host-side
step lateness (`pulseStepLagMaxMs`) comes on top.

`BURNIN_SYNC_START_UNIX_NS` set on a Group rank is an Error: the barrier picks
the start, and two anchors would split the grid. A rank that cannot reach rank
0, or a rank 0 that does not see every rank within
`BURNIN_SYNC_BARRIER_TIMEOUT_S`, exits Error and names the missing ranks.

The soak swing (the default mode) meets at the same barrier at Group scope:
once every rank's devices are set up and idle, the duty cycle starts at the
agreed instant and its later edges stay on that grid, so every node's OFF to ON
ramp lands together. It reports the same `syncBarrier*` figures, plus
`syncSteps` and `syncStepLag*` against the grid. `power-swing-rocm` takes the
same `rack_barrier.h` and `pulse_core.h` from `runners/common`, and does the same in both
its soak swing and its pulse mode, so a mixed rack can run as one group.
Sequential device
concurrency is an Error at Group scope, because only one device per node would
start on the grid.

The operator refuses a Group-scope power-swing at start, before any cordon or
pod, unless:

- the runner mode is `soak` (or unset) or `pulse`;
- the BurnInRun carries `burnin.glimmer.ai/rack-power-budget-watts`, a positive
  whole number of watts;
- every target Node carries `burnin.glimmer.ai/power-watts`, whole watts, and
  the targets' draws sum to no more than the budget.

Stage the amplitude through the target list: two nodes first, then more, run by
run, while the budget allows. `config/samples/power-pulse-rack.yaml` is a
worked example.

**Verdict.** Each rank judges its own devices exactly as at Node scope (the
Fail list above). The Group fold is the rack's result: Fail if any rank failed,
with a message naming each rank's node and verdict, and the metrics combined
across ranks. The fault counters and the power figures are summed, so
`pulsePowerDeltaW` is the rack's step as NVML saw it, lateness takes the
maximum, and clocks and step counts the minimum. The result names every node,
as every Group result does.

### What needs hardware

Nothing in pulse mode has run on a GPU. CI compiles it with `nvcc`, and the
grid, attribution, self-check reference and verdict order are unit-tested in
`pulse_core_test.cc`. Still to do on real parts:

- **GB300 / B300 (HGX and NVL72)**: run a 100 ms and a 10 ms period on a full
  board and line the step train up against the PSU and BMC power logs
  (Redfish `PowerSubsystem` / power-shelf telemetry). Confirm that the
  platform's response to a step (EDPp, power brake) shows up in
  `pulsePowerCapDrops` or `pulseHwSlowdownEvents` when it happens, and that a
  healthy board passes.
- Measure the real step amplitude against `pulsePowerDeltaW` and
  `pulsePowerStepW` to find the period below which NVML stops seeing the
  steps on each part, and whether its instantaneous field is available and
  resolves a 10-20 ms phase.
- Confirm the FMA load draws enough power to make a step worth having. It is
  lighter than the GEMM, by design: it starts and stops within microseconds.
- **MI355**: power-swing-rocm now has this mode (same grid and verdicts, an
  amdgpu power-cap, RAS and kernel-log read). It needs its own hardware pass;
  nothing in it has run on an AMD part.
- Cross-node: check a Group-scope run's alignment across a rack against BMC
  or power-shelf timestamps, and that `syncBarrierSkewBoundMs` holds against
  them. The barrier is tested on loopback only (`rack_barrier_test.cc`).

## Rack alignment

In pulse mode every rank also reports where its step train sat in time:

| key | canonical | notes |
|---|---|---|
| `pulse_onset_lag_ms` | `pulseOnsetLagMs` | latest device's first launch after the shared start (Group) or its own first edge |
| `pulse_window_start_unix_ms` / `_end_unix_ms` | `pulseWindowStartUnixMs` / `pulseWindowEndUnixMs` | the train on the node's realtime clock |
| `pulse_power_peak_w` | `pulsePowerPeakW` | sum over devices of each one's highest on-phase sample |

Each is omitted unless every device contributed. The Group fold sums the peaks,
spans the windows and, when every rank gave an onset, sets
`pulseOnsetSpreadMs` (max − min across ranks).

At the end of the run the operator lines the window up with what the power
shelf saw: every `redfish-oob` result in the same run that carries a
`power-shelf.jsonl` artifact contributes its readings inside the window, and
the rack result gains `rackPulseShelfPeakW` (each shelf's highest reading,
summed across shelves), `rackPulseShelfToNodePeakPct` (shelf ÷ node sum ×
100), `rackPulseShelfSamples` and `rackPulseAlignment`
(`evidence-only`, `pass`, `fail` or `unjudged`).

All of it is evidence: nothing has been measured on a rack, so there is no
default bar. A BurnInRun sets one with the annotation
`burnin.glimmer.ai/rack-pulse-alignment`, a JSON object of
`maxOnsetSpreadMs`, `minShelfToNodePeakPct`, `maxShelfToNodePeakPct`
(validated at start). With a bar set, a missed bar fails the rack result, and
**a missing figure — no shelf reading in the window, no onset spread — makes
it an Error, never a pass**. The shelf readings are polled (seconds apart),
so the shelf peak is a sample of the step, not its true peak.

## Telemetry series and clock drift

This runner shares `soak_core.cuh` and `soak_series.h` with thermal-soak, so it
emits the same `telemetry.jsonl` artifact (#546), from which `burnin compare
--drift` fits the clock's drift. See `runners/thermal-soak/README.md`.
