# gpu-burn-rocm — sustained-load correctness for AMD accelerators

The AMD runner image for the **`gpu-burn`** TestKind, selected per node with
`imagesByVendor`. It holds a heavy SGEMM for the whole duration budget and asks:
**does the part still get the RIGHT ANSWER while it is that hot?**

Its engine is `soak_core_rocm.h`, shared **byte-identically** with
`thermal-soak-rocm` and `power-swing-rocm` (`runners/sharedsource_test.go`
fails if the copies drift; the duty cycle is a trailing parameter this runner
never passes).

## ECC where there is some, `n/a` where there is none

The runner reads amdgpu's RAS counters (`/sys/class/drm/cardN/device/ras/<block>_err_count`,
`ue`/`ce`/`de` lines) at the start and end of each device's window and reports
the delta: `eccErrors` is uncorrectable plus deferred, `ecc_corrected` is the
correctable count. A positive `eccErrors` fails the run. Three states, never
conflated:

- **read**: a number.
- **no `ras/` directory** on the card (gfx1151's LPDDR5X has no ECC): `n/a`,
  the driver positively saying this ASIC has no RAS block, which
  `RequiredIfMeasurable` exists for. A RAS-capable part booted with RAS
  disabled also has no `ras/` directory and reads the same; the driver offers
  nothing to tell them apart.
- **could not be read** (unreadable or unparseable file, a counter that went
  backwards): the key is omitted, so a gate on it fails closed, and
  `nvml_unsupported` names `eccCounters`.

On a multi-device node the node's answer needs every device's: all `n/a` is
`n/a`, a mixture is omitted. The parsing lives in `amd_health.h`, shared
byte-identically with `thermal-soak-rocm` and unit-tested without hardware.
Not yet verified on an Instinct part.

The arithmetic half is untouched, and it carries **more** weight here than on a
part with ECC: with no ECC to catch a flipped bit in memory, the bitwise
self-comparison is the only thing in the entire suite that would notice. A
miscompare found on a Halo is something nothing else can see.

## The kernel-log fault watch (`xidEvents`)

The one *other* thing that can corroborate a miscompare here is the kernel log.
This runner reads its own `/dev/kmsg` over exactly the window it is burning and
counts **amdgpu GPU-reset and uncorrectable-RAS lines** as `xid_count` →
`xidEvents` — a miscompare *with* a concurrent driver fault is
driver-acknowledged damage, and a miscompare with `xid_count=0` is the true
silent-corruption case, which on an ECC-less part is worth being able to state
precisely.

Shared implementation ([`kmsg/kmsg_watch.h`](kmsg/kmsg_watch.h), byte-identical
across all four soak-family runners), same opt-in grant (`/dev/kmsg` mount +
`privileged: true` + `runAsUser: 0`), same honest degradation
(`xid_source=none`, `xid_count` **omitted**, never a fabricated zero). The
pattern-narrowness reasoning and the no-`last_xid_code` decision are in
[`../thermal-soak-rocm/README.md`](../thermal-soak-rocm/README.md#the-kernel-log-fault-watch-xidevents);
the pod-grant write-up is in
[`../thermal-soak/README.md`](../thermal-soak/README.md#the-xid-watch-and-what-the-pod-needs-for-it).

## The comparison is bitwise, and a tolerance would be wrong

The first GEMM's output is the reference; every later GEMM is compared against
it bitwise on the device. The kernel's accumulation order is fixed by its
schedule, so a healthy part recomputes the identical bit pattern every time —
any difference is the hardware changing its answer between two runs of the same
arithmetic. That is silent data corruption, and it is invisible to every other
test: the part reports success, the driver logs nothing, the clocks look fine,
and the wrong number flows into a training run.

The reference is computed on the part under test, which bounds the claim: this
detects a part that **stops agreeing with itself**, not one that was wrong from
the first instruction. `compute-smoke-rocm` is the test that asserts the
arithmetic is right at all.

## Verdicts

**Fail (1)** — a bitwise miscompare or a non-finite value under load, or a
kernel-log line the signature table (`kmsg/kernsig_table.h`) classes as
**fatal** naming a device this run exercised (`xid_fatal_count`), or, before
anything launches, the node is known (`BURNIN_EXPECTED_ACCELERATORS`, from its fingerprint) to carry more accelerators than this pod can see — `ExpectedHardwareAbsent`, decided before anything launches. Nothing else: the `xidEvents` count itself never
changes the exit code.

Temperature and clock are reported as **evidence and deliberately not gated
here** — they are thermal-soak's verdict, and two kinds failing a node for the
same fault would double-count it while sending an engineer to look in two
places.

**Error (3)** — HIP failure, or zero iterations completed. Hardware unjudged.

## Multi-device

This runner measures **every device the pod was allocated**, not device 0
(docs/dev/multi-device.md) — see [thermal-soak-rocm's fuller
write-up](../thermal-soak-rocm/README.md#multi-device), including the
NOT-VERIFIED-ON-MULTI-GPU-HARDWARE caveat on the per-device sysfs
correlation; the two kinds share this engine and the mechanism is identical.
`miscompares` and `nonfinite_count` sum across devices, so this kind's gate
fires if ANY device returned a wrong answer, not just device 0.

## Status

The published Linux amd64 image at `v0.1.0` was built from the source qualified on a single gfx1151 GPU. [AMD coverage and qualification](../../docs/vendors/amd.md)

Builds for gfx1151, gfx1100, gfx90a, gfx942 and gfx950 (the shared `rocm_targets` list).

## Load ramp (#761)

`BURNIN_LOAD_RAMP_SECONDS` and `BURNIN_LOAD_RAMP_STEPS` (default 4) bring each
device up to full load in equal steps instead of at once, with the same
stepping as the NVIDIA soak engine (`load_ramp.h`, shared byte for byte). The
operator stamps them from a run's `burnin.glimmer.ai/load-shaping` annotation.
The ramp is inside the window, shortened to half of it if longer; nothing is
sampled and no kernel is timed during it, so every reported figure is about
full load. Echoed as `load_ramp_s` and `load_ramp_steps`. A malformed value is
an Error.
