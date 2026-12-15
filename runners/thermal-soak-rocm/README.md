# thermal-soak-rocm — thermal soak for AMD accelerators

The AMD runner image for the **`thermal-soak`** TestKind, selected per node with
`imagesByVendor`. It holds a heavy, correctness-checked SGEMM for the whole
duration budget and asks: **did the part stay at clock, and cool enough not to
trip a protective throttle?**

Its engine is `soak_core_rocm.h`, one copy in `runners/common` shared with
`gpu-burn-rocm` and `power-swing-rocm` (#693). power-swing-rocm's duty cycle is an optional trailing
parameter this runner never passes, so none of its branches or `swing_*` keys
apply here.
Two kinds, two assertion sets, one implementation — so both kinds'
`sustainedThroughputTflops` is the same quantity, on both vendors, and a fleet
charts them as one series.

## The temperature ceiling is per device class, and Halo is not Instinct

**Strix Halo runs hot by design.** Community measurement puts ordinary sustained
inference at **87–91 °C** edge, and a Framework board has been observed holding
**98.8 °C for hours without throttling**.

The NVIDIA runner's ceiling would therefore fail every healthy Halo in a fleet,
continuously, and every failure would arrive in the shape of a hardware verdict.
The default here is **100 °C** — above normal operation, below the junction
limit where the driver itself intervenes.

That is a **starting point from published behaviour, not a measured threshold.**
Issue #320 is where it gets replaced by a number this fleet actually observed.
Do not tighten it on intuition: the intuitive value is the discrete-GPU one, and
it is wrong here. This is the same calibration question GEP-0753 raises for the
thermal watchdog itself.

**The 100 °C is the Halo (gfx1151) row, not a global.** It is far too lenient for
an Instinct part, which is already throttling by then, so `thermal_ceiling.h`
carries a row per class and the runner judges edge, junction and memory against the row
for the devices it runs on (`temp_ceiling_class` and `temp_ceiling_source` are
echoed with `temp_ceiling_c`):

| arch | part | edge | junction | memory |
|---|---|---|---|---|
| gfx90a | MI200 | 90 | 100 | 95 |
| gfx942 | MI300X/MI325X | 90 | 100 | 95 |
| gfx950 | MI350X/MI355X | 90 | 100 | 95 |
| gfx1151 | Strix Halo | 100 | n/a | n/a |

Every figure is **predicted, not measured**: the CDNA rows follow the MI300X
sample slowdown limits (hotspot 100, memory 95; edge is reported N/A there), and
the datasheets publish no per-sensor limit. The card's own value is
`amd-smi static --limit` or the hwmon `tempN_crit` files, and the Instinct
campaign's measured junction baselines replace these rows. A mixed pod is judged
against its strictest class; an arch with no row (gfx1100) keeps the old 100 °C
and says `temp_ceiling_source=fallback`. `THERMAL_SOAK_MAX_TEMP_C` overrides all
of it. Sensors are read **by hwmon label**
(`hwmon_labels.h`: `edge`, `junction`, `mem`), because an MI300-class part may
expose no edge sensor at all. The run reports `temp_junction_max_c` and
`temp_mem_max_c` (`tempJunctionMaxC`, `tempMemMaxC`) beside `peak_temp_c`, and
fails if ANY readable sensor is over its ceiling. A part with no readable
sensor — CDNA or Halo — is an **Error** (exit 3, hardware unjudged), never a
pass and never a skip: an unread temperature is not evidence that a thermal
soak does not apply.

## The clock floor is looser than clockprobe's, deliberately

40% of the DPM ladder's top, against clockprobe-rocm's 60%. A soak is long
enough that ordinary thermal management legitimately pulls clocks down — that is
the part working, not failing — so this floor exists only to catch a *collapse*.
clockprobe is the kind that judges sustained clock precisely, on a short window,
before heat is a factor.

## What AMD cannot measure here

Throttle status is read from `device/gpu_metrics` (`throttle_status`, and
`indep_throttle_status` where the revision has it) on every sample.
`throttleEvents` counts transitions into a throttled state, `throttled_samples`
the samples spent throttled, `throttle_reasons_mask` the union of reason bits.
Every upstream `gpu_metrics` revision is parsed, with offsets recomputed in the
host test from a verbatim copy of the kernel structs (`gpu_metrics_upstream.h`):
mask revisions (v1_0-v1_3, v2_0-v2_4) read `throttle_status` /
`indep_throttle_status`; residency revisions (MI300-class v1_6-v1_8 and the v1_9
attribute stream, APU v3_0) count a sample as throttled when any firmware
throttler-residency counter advanced since the previous one. v1_4/v1_5 are
**omitted**: the MI300 driver writes a constant 0 into their throttle field.
Any unknown revision or size mismatch is also **omitted**, never reported as
zero. A card with no `gpu_metrics` file at all is `n/a`. `eccErrors` follows the same
discipline, reading amdgpu's RAS counters — see gpu-burn-rocm's README. Both
need every device on the node to answer; see `amd_health.h`.

## The kernel-log fault watch (`xidEvents`)

What AMD **can** measure is a driver-logged catastrophic fault. This runner
reads its own `/dev/kmsg` over exactly the window it is soaking — the shared
[`kmsg/kmsg_watch.h`](../common/kmsg/kmsg_watch.h), the same copy both NVIDIA
soak runners take from `runners/common`, positioned at the ring buffer's tail at start so nothing from before
the window is counted — and reports the count as `xid_count` → `xidEvents`.
"Xid" is NVIDIA's word; the *severity class* the metric name means is
vendor-independent, and on this hardware the count is of **amdgpu GPU-reset and
uncorrectable-RAS lines**.

The pattern is deliberately **narrower** than
[`../host-health`](../host-health)'s own amdgpu heuristic (`amdgpu` +
`reset`/`ras`): that one feeds `kernelHwErrors`, which is Evidence-only and
never gates, while this feeds an Acceptance metric a profile is expected to
write `xidEvents Equal 0` against — and a bare `ras` substring matches
informational lines about the feature merely being present, which would turn a
healthy fleet's boot chatter into hardware verdicts. This match requires
`amdgpu` plus `reset` or `uncorrectable`. There is no `last_xid_code` here:
amdgpu's fault lines carry no single canonical numeric field the way
`NVRM: Xid: NN` does, and inventing one would declare a measurement nobody
took.

**Opt-in, honest degradation** — same contract as everywhere else in this
project: the pod needs `/dev/kmsg` mounted (`hostPaths`, `type: CharDevice`)
plus `privileged: true` and `runAsUser: 0`; without the grant the runner
reports `xid_source=none` with an actionable `xid_source_detail` and **omits**
`xid_count`, so a gate on it fails closed rather than certifying a node on a
zero nobody measured. The full three-part-grant write-up is in
[`../thermal-soak/README.md`](../thermal-soak/README.md#the-xid-watch-and-what-the-pod-needs-for-it).

## Verdicts

**Fail (1)** — peak temperature above the ceiling, sustained clock below the
floor, a bitwise miscompare/non-finite value under load, or an uncorrectable or
deferred RAS error (ue + de) during the window — gpu-burn-rocm's rule, shared
through `ecc_gate.h` (#950). Correctness failures
fail this kind too: a part that changed its answer during a soak has failed the
soak, and staying silent because another kind owns that question would let a run
pass on evidence of corruption it had in hand. Before anything runs, it is also
a Fail when the node is known (`BURNIN_EXPECTED_ACCELERATORS`, from its fingerprint) to carry more accelerators than this pod can see — `ExpectedHardwareAbsent`, decided before anything launches.

A kernel-log line the signature table (`kmsg/kernsig_table.h`) classes as
**fatal**, naming a device this run exercised, is also a Fail
(`xid_fatal_count`); the `xidEvents` count itself never changes the exit code.

**Error (3)** — HIP failure, zero iterations completed, or no temperature or
clock readable on a device that ran. Hardware unjudged.

**Skip (2)** — only when no accelerator is visible (`THERMAL_SOAK_SKIP`).

## Multi-device

This runner measures **every device the pod was allocated**, not device 0
(docs/dev/multi-device.md), mirroring the NVIDIA soak family's mechanism:
request the node's whole board (`amd.com/gpu: "N"`), concurrent iteration by
default, `sustainedClockPct`/`gpuTempC`/`powerDrawW`/`miscompares` fold across
devices exactly as on NVIDIA.

**The one piece with no NVIDIA precedent, and NOT VERIFIED AGAINST REAL
MULTI-GPU AMD HARDWARE**: correlating a HIP device ordinal to its own sysfs
`hwmon` directory. CUDA gets this for free (`cudaDeviceGetPCIBusId` +
`nvmlDeviceGetHandleByPciBusId`); sysfs has no HIP-provided equivalent, so
this runner reads the PCI domain/bus/device HIP reports for each device and
matches it against each sysfs card's own resolved PCI address (the target of
its `device` symlink) — never on directory enumeration order, which has no
documented relationship to HIP's device ordering. This project's ROCm fleet
(gfx1151/Strix Halo) is one iGPU per box, so the correlation has never had a
second device to prove itself against. A wrong match would silently sample
one device's temperature while loading another's — the hardware pass (#402)
must confirm the addresses actually agree before this is trusted on a real
multi-GPU AMD node.

The reference digest is per device here too: `referenceDigest` is the node
digest, combined across devices in device order, and each device's own 52-bit
digest is printed as `referenceDeviceDigests` (`0:<digest>,1:<digest>,…`) and
as `reference_digest` in its `per-device.json` row, only when every planned
device produced one. On a segmented soak the operator compares them per device
across segments of the same seed and names the device that drifted
(`referenceDriftWorstDeviceIndex`, `referenceDriftDevices`;
`docs/soaks.md`).

## Status

The published Linux amd64 image at `v0.1.0` was built from the source qualified on a single gfx1151 GPU. [AMD coverage and qualification](../../docs/vendors/amd.md)

Calibrate thermal and clock thresholds on the target SKU.

Builds for gfx1151, gfx1100, gfx90a, gfx942 and gfx950 (the shared `rocm_targets` list) — the
load is plain fp32 with no matrix-instruction dependency.

The amdgpu fault patterns are likewise **built from the driver's published
log-message vocabulary, not from a capture**: this project's ROCm fleet has
never produced a GPU reset or an uncorrectable RAS event to record the real
message shape from. The window mechanics are unit-tested against fixtures
(`kmsg/kmsg_watch_test.cc`); the pattern text is what the hardware pass must
confirm.

The per-device sysfs correlation above is unverified for the same reason: no
second AMD device to test it against.

## Load ramp (#761)

`BURNIN_LOAD_RAMP_SECONDS` and `BURNIN_LOAD_RAMP_STEPS` (default 4) bring each
device up to full load in equal steps instead of at once, with the same
stepping as the NVIDIA soak engine (`load_ramp.h`, shared byte for byte). The
operator stamps them from a run's `burnin.glimmer.ai/load-shaping` annotation.
The ramp is inside the window, shortened to half of it if longer; nothing is
sampled and no kernel is timed during it, so every reported figure is about
full load. Echoed as `load_ramp_s` and `load_ramp_steps`. A malformed value is
an Error.
