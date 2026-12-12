# power-swing-rocm — load-transient test for AMD accelerators

The AMD runner image for the **`power-swing`** TestKind, selected per node with
`imagesByVendor`. It alternates a heavy, correctness-checked SGEMM between ON
and OFF on a period and watches the seconds right after each OFF → ON ramp for
a clock dip or a power spike: the signature of a VRM that cannot slew fast
enough, or a PSU that sags when the board ramps. A sustained soak is not aimed
at that instant at all. [`../power-swing/README.md`](../power-swing/README.md)
is the full design; this image is its port.

Its engine is `soak_core_rocm.h`, shared **byte-identically** with
`thermal-soak-rocm` and `gpu-burn-rocm` (`runners/sharedsource_test.go` fails
if the copies drift). The duty cycle was added to that engine the same way it
was added to the NVIDIA one: a trailing `DutyCycle *` defaulting to null, so
the two kinds that never pass one take none of its branches and print none of
its keys.

## Configuration

| variable | default | meaning |
|---|---|---|
| `BURNIN_POWER_SWING_ON_SECONDS` | 10 | length of each ON phase |
| `BURNIN_POWER_SWING_OFF_SECONDS` | 10 | length of each OFF phase (nothing in flight) |
| `BURNIN_POWER_SWING_RAMP_WINDOW_S` | 3 | how long after each ramp counts as post-ramp; clamped to the ON phase |
| `SOAK_MATRIX_N` | 8192 | SGEMM size, as thermal-soak-rocm |
| `BURNIN_DEVICE_CONCURRENCY` | `all` | `sequential` is accepted, with a warning that no two devices then ramp together |

A `BURNIN_DURATION_SECONDS` shorter than two full ON+OFF cycles is **refused**
(exit 3) rather than raised, for the reason the NVIDIA runner gives: silently
running several times longer than asked would outlive the pod deadline the
operator derived from the request.

## Group scope: one step across a rack

At `scope: Group` every target node is one rank and the ranks meet at the
start barrier in `rack_barrier.h`, a byte-identical copy of the CUDA image's
(`runners/thermal-soak/soak_contract_test.go` and
`runners/sharedsource_test.go` fail if the copies drift). Each rank sets its
devices up and holds them idle; rank 0 measures every rank's clock against its
own and releases them all at one instant on each rank's own clock. The duty
cycle then starts there, and its later edges are counted from that grid rather
than from each observed flip, so every node's ramps land together and the
rack's feed sees their sum. [`../power-swing/README.md`](../power-swing/README.md#across-a-rack-group-scope)
describes the protocol, the knobs (`BURNIN_SYNC_BARRIER_PORT`, `_TIMEOUT_S`,
`_LEAD_MS`) and the operator's power-budget guard, which applies here too.

| key | canonical | notes |
|---|---|---|
| `sync_barrier_wait_ms` | `syncBarrierWaitMs` | every rank: time spent in the barrier |
| `sync_barrier_ranks`, `sync_barrier_skew_bound_ms`, `sync_barrier_clock_offset_max_ms` | `syncBarrierRanks`, `syncBarrierSkewBoundMs`, `syncBarrierClockOffsetMaxMs` | rank 0 only: the group's own figures |

A rank that cannot meet the others is an **Error**: it stepped nothing.
`BURNIN_DEVICE_CONCURRENCY=sequential` is an Error at Group scope, because only
the first device would start on the grid.

## Pulse mode

`BURNIN_POWER_SWING_MODE=pulse` runs the millisecond step train
(`pulse_train_rocm.h`), the CUDA image's pulse mode ported: the same
`BURNIN_POWER_PULSE_*` variables, the same grid, the same start barrier at
Group scope and the same verdict order, all from a byte-identical
`pulse_core.h`. Each step is a kernel that holds every compute unit in an FMA
chain, timed on the device's wall clock (`wall_clock64`). Any mode but `soak`
or `pulse` is an Error.

It prints the CUDA image's `pulse_*` keys, with these AMD readings:

| key | read from |
|---|---|
| `pulse_xid_events` / `_unattributed` | fatal amdgpu kernel-log lines (the shared signature table), attributed by PCI address; the NVIDIA name, so one series charts both |
| `pulse_ecc_uncorrected` | RAS `ue + de` delta over the run; `n/a` when the part has no RAS counters |
| `pulse_power_cap_drops` | hwmon `power1_cap` below its idle value |
| `pulse_power_*_w`, `pulse_min_clock_pct` | hwmon power, `pp_dpm_sclk` |
| `pulse_lost_devices`, `pulse_hw_slowdown_events` | always `n/a`: HIP has no lost-device status and amdgpu no hardware-slowdown reason bit |

A lost AMD device shows up as a fatal kernel-log line (GPU reset, ring
timeout), so gate `pulseXidEvents`; gates on the two `n/a` figures should be
`RequiredIfMeasurable`. The rack-alignment figures (`pulse_onset_lag_ms`,
`pulse_window_*_unix_ms`, `pulse_power_peak_w`) are as in the CUDA README.

**Not verified:** this mode has not run on an AMD part, and its first compile
is the CI image build.

## Metrics

The NVIDIA image's spellings, so both vendors land on the same canonical
names:

| key | canonical | notes |
|---|---|---|
| `swing_transitions` | `swingTransitions` | OFF → ON ramps completed; Once across devices |
| `swing_worst_post_ramp_clock_pct` | `swingWorstPostRampClockPct` | lowest DPM level seen inside any ramp window, % of the ladder top; omitted when no ramp sample read a clock |
| `swing_peak_ramp_power_w` | `swingPeakRampPowerW` | highest hwmon power inside any ramp window; omitted when unread |
| `swing_new_throttle_events` | `swingNewThrottleEvents` | **`n/a`**: amdgpu publishes no throttle-reason mask to diff |
| `swing_on_seconds`, `swing_off_seconds`, `swing_ramp_window_s` | — | the configuration, echoed before the run |

Plus thermal-soak-rocm's whole block (`sustained_clock_pct`, `peak_temp_c`,
`peak_power_w`, `miscompares`, `nonfinite_count`, `throttle_count=n/a`,
`ecc_errors=n/a`, the kmsg fault watch, and the multi-device fold).

**What the clock figure can and cannot see.** It is `pp_dpm_sclk`'s active DPM
level, sampled every 250 ms — a dip shows as a step down the ladder. A droop
shorter than one DPM transition, or one between two samples, is below what
this can resolve. NVML's instantaneous SM clock on the NVIDIA image has the
same sampling limit but not the quantisation.

## Verdicts

Thresholdless on every swing figure, exactly as on NVIDIA: **Fail (1)** only for
a bitwise miscompare or a non-finite value under load, an uncorrectable or
deferred RAS error (ue + de) during the window (`ecc_gate.h`, #950), or a
kernel-log line the signature table (`kmsg/kernsig_table.h`) classes as
**fatal** naming a device this run exercised (`xid_fatal_count`; the
`xidEvents` count itself never changes the exit code). Nobody has observed a
real transient on this project's hardware, so there is no calibrated floor to
gate on. It is also a Fail when the node is known to carry more accelerators
(`BURNIN_EXPECTED_ACCELERATORS`) than the runtime shows (`ExpectedHardwareAbsent`).
**Error (3)** for a HIP failure, a duration that cannot hold two cycles, an image
with no code for the part, or zero iterations. **Skip (2)** only when no
accelerator is visible and none is expected, with the `POWER_SWING_SKIP:` marker.

## Status

**Not verified on hardware.** Never built with a real device under it, no
published image, no registered default; amd64-only (#319). Covers gfx1151,
gfx1100, gfx90a, gfx942 and gfx950 (the shared `rocm_targets` list) — the load is plain fp32 with no matrix-instruction
dependency. What a hardware pass must establish:

- that the duty cycle really idles the part in its OFF phase (power and DPM
  level should fall) and that ramps land inside the window — on Strix Halo
  and on an Instinct part (MI300X), since an APU's shared power budget and a
  discrete board's VRMs are different questions;
- that a multi-GPU Instinct node correlates each HIP device to its own sysfs
  card (the unverified piece thermal-soak-rocm's README describes) — a wrong
  match here would attribute one card's ramp to another.
