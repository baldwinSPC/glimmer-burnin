# clockprobe-rocm — sustained-clock probe for AMD accelerators

The AMD runner image for the **`clockprobe`** TestKind. It is not a kind of
its own: a profile selects it per node with `imagesByVendor`, so one profile
serves a mixed fleet and the verdict vocabulary stays identical across
vendors.

```yaml
apiVersion: burnin.glimmer.ai/v1alpha1
kind: BurnInTest
metadata:
  name: clockprobe
spec:
  kind: clockprobe
  scope: Node
  durationSeconds: 60
  resources:
    limits:
      amd.com/gpu: 1
  thresholds:
    - metric: sustainedClockPct
      comparison: GreaterThanOrEqual
      value: "60"
```

## What it catches

The amdgpu **idle-clock lock** ([ROCm issue #5750](https://github.com/ROCm/ROCm/issues/5750),
reported on gfx1151 / Strix Halo): under a compute load the GPU stays pinned
at the **bottom** of its DPM ladder while `gpu_busy_percent` reads high. The
node looks busy, every health check passes, and the part runs at a fraction of
its speed — the same fault family as clockprobe's GB10 USB-C PD wedge, in its
AMD form. This is the platform's "reports healthy while running slow" failure
mode, and nothing else in the suite asserts speed.

## How it reads the hardware

**sysfs, not amdsmi.** On the APUs this variant exists for, AMD's management
library reports essentially every monitoring field as N/A while the kernel
exposes clocks, temperature, power and utilization through documented sysfs
the whole time ([ROCm issue #6035](https://github.com/ROCm/ROCm/issues/6035)).
The probe reads:

| File | Meaning |
|---|---|
| `pp_dpm_sclk` | the DPM clock ladder; the `*`-marked level is the current clock, the **top level is the rated clock** (the judgement denominator) |
| `pp_dpm_mclk` | the memory clock ladder, read the same way: the top level is `rated_mem_clock_mhz`, and the mean `*`-marked level under load is `mem_clock_mhz`, so `mem_clock_pct` is the memory-domain analog of `sustained_clock_pct` (#301) |
| `gpu_busy_percent` | utilization — what makes "busy while slow" observable |
| `hwmon/*/temp1_input` | edge temperature, millidegree C |
| `hwmon/*/power1_average` (fallback `power1_input`) | power, microwatt |

There is no NVML-style nameplate boost on an APU; the ladder top is the
driver's own declared ceiling for the part as configured, which keeps the
denominator honest when a BIOS or power-mode change lowers the ladder.

The load is a register-resident FP32 FMA chain — clock-bound, no memory
traffic, exact FLOP count — kept queued for the whole window while the sampler
reads sysfs. "Queued" is the part that matters, and the first version got it
wrong: it timed a COLD first launch for calibration (module load counted as
kernel time, so every launch was sized at about a millisecond) and then issued
one launch per 200 ms poll, only when the stream was empty. The part sat idle
~99% of the window — measured on gfx1151: 0.99% busy, 10 W, 22% of the ladder
top — and the runner condemned the idle clock. It now calibrates after an
untimed warm-up launch, with events, to ~100 ms per launch, and keeps two
batches in flight, each at least twice the sample interval long, so the queue
never drains between polls. `gpu_utilization_pct`, `mean_power_w` and
`sustained_fma_throughput_tflops` are the evidence that the load was applied.

## Judgement

Same rules as clockprobe, with the vocabulary sysfs supports:

- `sustainedClockPct` (mean post-warmup clock / ladder top) must clear
  `CLOCKPROBE_MIN_SUSTAINED_CLOCK_PCT` (default **60**).
- **Thermal evidence buys the lenient floor**: at or above
  `CLOCKPROBE_THERMAL_TEMP_C` (default **90** — gfx1151 parts run 87–91 °C
  edge under ordinary sustained load by design, so clockprobe's 80 would
  misclassify healthy parts) the floor drops to
  `CLOCKPROBE_MIN_THERMAL_CLOCK_PCT` (default **40**). An unreadable
  temperature never buys leniency.
- `idle_clock_lock_suspected` is **tri-state** (`true|false|unknown`): `true`
  only for slow + cool + busy (≥80% mean utilization); `unknown` whenever the
  temperature or utilization needed to establish the signature could not be
  read. Unknown never reads as all-clear.
- **Slow and mostly idle → error** (exit 3), not fail: when the part was slow
  AND `gpu_busy_percent` averaged under 25%, the load never reached it, and
  the clock that was read is an idle clock that says nothing about the part
  under load. Only a slow part the driver reports as working is judged.
- **APU with a shared power budget → error** (exit 3), not fail. On an APU
  (HIP `integrated`, or gfx1151) the GPU and CPU draw on one package power
  budget, so concurrent CPU load collapses sclk on healthy silicon (measured on
  Strix Halo with this runner's current load: 83–87% of the ladder top under
  GPU-only load, 26–33% with all cores busy at 47–49 °C and 100% GPU busy, back
  to 83–87% once the CPU load stopped; see
  [measured on hardware](#measured-on-hardware)). The
  runner samples host CPU utilization from `/proc/stat` (`BURNIN_PROC_ROOT`
  overrides `/proc`) over the post-warmup window; when a slow, cool, busy APU
  saw at least 50% CPU, it reports `power_shared_suspected=true`,
  `idle_clock_lock_suspected=unknown`, withdraws `sustained_clock_pct` and
  `min_sm_clock_pct` (n/a, so a `RequiredIfMeasurable` gate is not evaluated;
  the raw figure stays as `contended_clock_pct`) and exits 3 so the run is
  retried. If the CPU cannot be read on an APU the lock is `unknown` but the
  floor still fails. Discrete GPUs are unchanged. On an APU `power_draw_w` is
  socket power, not GFX power. Keep CPU-side and GPU-side kinds in separate
  plan steps on APU profiles.
- **Compute units.** HIP's `multiProcessorCount` counts workgroup processors
  on RDNA (20 on a gfx1151 that amd-smi reports as 40 CUs). The runner reports
  `hip_multiprocessor_count`, `compute_unit_count` (the architecture's CU count,
  two per WGP on gfx10/11/12) and `hip_count_unit` (`wgp`|`cu`), and sizes its
  load from the CU count. Nothing is judged on either figure.
- **Profile ordering.** Tests in a profile already run one at a time, so a
  CPU-load kind never overlaps this runner within one run; the contention the
  APU rule above detects comes from other workloads on the socket, which is
  why it is measured at run time rather than planned away.
- **Spec checks (#655)**: `power_limit_ratio_pct` is hwmon `power1_cap` over
  `power1_cap_default` (the cap the driver enforces against the one it ships
  with), so an operator-lowered cap is caught on any part. The top states of
  `pp_dpm_sclk` and `pp_dpm_mclk` become `sm_clock_catalog_pct` and
  `mem_clock_catalog_pct` against the [hardware
  catalog](../../docs/hardware-catalog.md) by PCI ID, and `power1_cap` becomes
  `power_limit_catalog_pct`; the catalog has no AMD clock or default-power
  values yet, so those report `n/a`. A device below `CLOCKPROBE_MIN_SPEC_PCT`
  (default **95**; 0 reports without failing) fails, judged against
  `CLOCKPROBE_EXPECT_POWER_LIMIT_W` instead when a low cap is deliberate. The
  catalog is compiled in as `hwcatalog_gen.h` and the check as `spec_check.h`,
  both byte-identical to clockprobe's. Not compiled or run on hardware here.
- No readable `pp_dpm_sclk` ladder → **error** (exit 3): a part with no rated
  clock is unjudged, not slow, and an unreadable ladder is missing evidence,
  not evidence the test does not apply (#969). The power-shared APUs this
  variant targets publish a ladder. An amdgpu device visible in sysfs that HIP
  cannot use → **error** (exit 3): hardware present, unjudged.
- `pp_dpm_mclk` present but unreadable, unparseable or with no positive level
  → **error** (exit 3), by the same rule (#301): `memClockPct` is a gateable
  floor, and its denominator is missing evidence. A card with **no**
  `pp_dpm_mclk` at all, while it does expose `pp_dpm_sclk`, is the driver
  saying there is no memory ladder: `rated_mem_clock_mhz` and `mem_clock_pct`
  report `n/a`. Which of the two a Strix Halo APU shows is not yet measured.

## Measured on hardware

The expectations for a healthy part, the way clockprobe records its 69.9 %
asymptote. One AI Halo (Ryzen AI MAX+ 395 / Radeon 8060S, gfx1151, kernel
6.18.44, host ROCm 7.14), `clockprobe-rocm` built from `main`, run natively
with only the `render` group, December 2026 (#534, #320):

| Load | Runs | Expected | Measured |
|---|---|---|---|
| GPU only, CPU idle | 140 s, 140 s, 180 s | `sustainedClockPct` about **83–87 %** of 2900 MHz, exit 0 | 87.12 %, 82.77 %, 86.70 %; lowest single sample 81.1 % |
| GPU plus all cores busy | 140 s, 180 s | exit 3, `power_shared_suspected=true`, `contended_clock_pct` about **26–33 %** | 33.00 %, 26.11 % |

- **The GPU-only clock is power-limited, not thermal-limited and not faulty.**
  The load holds the socket near 59 W. `amd-smi metric --throttle` shows
  `SPL`/`SPPT` residency rising during the runs and flat at idle, while
  `THM_*` and `PROCHOT` stay 0; mean temperature is 57–58 °C.
- **These figures replace the earlier "about 100 %" (GPU only) and "about
  41 %" (contended).** Those came from the September pass, which used the
  lighter pre-#569 load (one launch per poll, about 11.5 W GFX); the committed
  [`testdata/gfx1151-node-a/`](testdata/gfx1151-node-a/README.md) capture is
  from that pass. The current load is heavier, so the socket's power limit,
  not the ladder top, sets the clock.
- **The 60 % default floor is unchanged.** It sits more than 20 points under
  every healthy GPU-only reading, and the contended 26–33 % never reaches it:
  the power-shared rule above reports that case as exit 3, not Fail. The
  floor is calibrated from one unit; a second unit is still to be run (#320).

## Multi-device

This runner measures **every device the pod was allocated**, not device 0
(docs/dev/multi-device.md), mirroring clockprobe's NVIDIA engine — see its
README's fuller write-up. **The one piece with no NVIDIA precedent**: sysfs
has no HIP-provided device<->telemetry correlation, so `sysfs_clocks.h`'s
`FindAmdgpuCardForDevice` matches each HIP device's own reported PCI
domain/bus/device against each sysfs card's resolved PCI address — never
sysfs enumeration order, which has no documented relationship to HIP's device
ordering. **NOT VERIFIED AGAINST REAL MULTI-GPU AMD HARDWARE** for the same
reason as the rest of this runner: no second AMD device to prove the
correlation against.

## Status — read before pinning

The published Linux amd64 image at `v0.1.0` was built from the source qualified on a single gfx1151 GPU. [AMD coverage and qualification](../../docs/vendors/amd.md)

- **Runtime prerequisites**: `/dev/kfd` and `/dev/dri` from the device plugin
  (`amd.com/gpu: 1`). The image runs as uid 65532, which cannot open a
  group-restricted `/dev/kfd` — measured on a Strix Halo as `0660 root:render`,
  `other::---` — and then reports `no accelerator visible` and skips. The
  least-privilege grant is the device's own group, not root: read it off the
  target (`stat -c %g /dev/kfd`; 992 on that unit) and set
  `spec.runner.supplementalGroups: [<gid>]` (#535). `burnin run` passes the same
  list as `--group-add`, and warns before running when a device it is about to
  hand the container is group-only and the group is missing.
- **Hardware evidence**: `hwverify.sh` captures the sysfs surface this runner
  reads and samples it at 1 Hz under a load. The capture from the first Strix
  Halo unit is committed in
  [`testdata/gfx1151-node-a/`](testdata/gfx1151-node-a/README.md), and
  `sysfs_clocks_test.cc` runs the parsers and `Judge` against it. A second
  unit is still to be run (#320).

## Build notes

**Build from AMD's devel image, not from apt.** The build stage is
`rocm/dev-ubuntu-24.04:7.14.0-full`, matching how every NVIDIA runner here
builds against `nvcr.io/nvidia/cuda:*-devel`. The first two CI builds of this
image assembled the toolchain from apt instead, and both failed on package
archaeology rather than on anything about this runner:

1. Ubuntu noble/universe ships its **own** `hipcc` (5.7.1-3, `/usr/bin`), and
   apt preferred it while every other ROCm package came from
   `repo.radeon.com` at 6.4.4 — the compile died on `/opt/rocm/bin/hipcc: not
   found`.
2. With the origin pinned, the hand-picked package set still lacked what
   `amdgcn-link` needs, so device-code linking failed.

The current Dockerfile builds on `rocm/dev-ubuntu-24.04:7.14.0-full` and copies
the ROCm runtime libraries directly from the devel stage into the runtime stage
(no ROCm apt repo or origin pin), keeping both `ldd` assertions: one proves the
built binary links the HIP runtime, and the other proves the runtime stage
actually resolves it.

**Why 7.x and not 6.4.4** (#531; now 7.14, one line for every `-rocm` runner, and its offload targets come from the shared `rocm_targets` list): this runner pinned 6.4.4, the first release
train listing gfx1151, until a hardware pass could measure both. It did. On a
Strix Halo with kernel 6.18.44 and host ROCm 7.14, every image built on 6.4.4
found the device and selected its gfx1151 code object, then could not finalise
it (`HSA_STATUS_ERROR_OUT_OF_RESOURCES`, reported by HIP as
`hipErrorNoBinaryForGpu`). 7.2.x was the userland other workloads
already ran on that host; the move to 7.14 (so every `-rocm` runner shares
`nccl-rocm`'s 7.12+ RCCL floor) has not been re-measured on Strix Halo.
