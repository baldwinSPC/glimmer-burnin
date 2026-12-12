# `compute-smoke-sm10x` runner — NVIDIA datacenter Blackwell NVFP4

The SM10x image for the `compute-smoke` [`TestKind`](../../api/v1alpha1/burnintest_types.go)
(issue #10): the same fast, architecture-correct tensor-core check as
[`compute-smoke`](../compute-smoke/README.md), for **B200 / GB200 (compute
capability 10.0) and B300 / GB300 (10.3)**.

It is the same kind with the same output contract, metrics and exit codes. Read
the `compute-smoke` README for the contract, the three-questions arch gates, the
burst semantics and the multi-device fold; this file only records what is
different.

## Why this is a second image and not a build arg

NVFP4 block-scaled GEMM is not one instruction path:

| parts | CUTLASS tag | instruction path | image |
|---|---|---|---|
| GB10 / DGX Spark, RTX PRO 6000 (CC 12.0 / 12.1) | `arch::Sm120` | warp-level block-scaled `mma.sync` | `compute-smoke` |
| B200 / GB200 (CC 10.0), B300 / GB300 (CC 10.3) | `arch::Sm100` | `tcgen05.mma`, accumulating in TMEM | **this image** |

A different gencode does not make a different kernel. Building `compute-smoke`'s
source with `-arch=sm_100a` compiles an `Sm120` kernel and emits it for a part
that cannot run it, which is why `compute-smoke` reports a B200 as `Error`
(unjudged) and why this source is separate. The Dockerfile refuses any
`CUDA_ARCH` that is not an `sm_100`/`sm_103` target for the mirror-image reason.

## Image selection

There is deliberately **no entry in `pkg/runnerimages/images.go`**: this image is
published unpinned, like the `-rocm` runners, until it has been verified on a
B200 and a B300/GB300 (see below), and a pin is a hardware-verification claim.

`spec.runner.imagesByVendor` is keyed by *vendor*, and a B200 and a GB10 are both
`nvidia`, so it cannot choose between the two NVIDIA images. Select this image
for a BurnInTest whose nodes are all SM10x with `spec.runner.image`:

```yaml
spec:
  kind: compute-smoke
  runner:
    image: ghcr.io/baldwinspc/glimmer-burnin-compute-smoke-sm10x:<tag>
  # target the B200/B300 nodes with the BurnInTest's node selector
```

A mixed SM10x/SM12x fleet runs one BurnInTest per family. Handing a node the
wrong one of the two compute-smoke images is an **`Error`, exit 3, hardware
unjudged** in either direction — never a `Skip`, never a `Fail` — and the message
names the image that covers the part.

## Arch target

| host | default `CUDA_ARCH` | covers |
|---|---|---|
| `linux/amd64` (x86 HGX B200 / B300) | `sm_100f` | CC 10.0 **and** 10.3 |
| `linux/arm64` (Grace GB200 / GB300) | `sm_100f` | CC 10.0 **and** 10.3 |

Unlike `compute-smoke`, the GPU target does not vary with the host. `sm_100f` is
the family-specific target: a real cubin (no PTX fallback to an unrelated family,
so a pass still proves the `tcgen05` path ran) for CC 10.0 and every later 10.x
minor. It is the default rather than `sm_100a` because an `a` target covers
exactly its own capability, and an `sm_100a` cubin **loads** on a CC 10.3 B300
and then fails inside the kernel — the same wrong-image trap `compute-smoke`
documents for `sm_120a` on a GB10. `arch_match.h` establishes that mismatch from
the baked-in arch string before launching, so it is an `Error` naming the rebuild
(`CUDA_ARCH=sm_103a`, or `sm_100f`), not a device-side assert.

`CUDA_ARCH` accepts `sm_100a`, `sm_100f`, `sm_103a`, `sm_103f`. The build also
runs `cuobjdump --list-elf` on the result and fails unless an `sm_100`/`sm_103`
cubin is present and no other family's is.

## What differs in the source

`fp4_smoke.cu` is `compute-smoke/fp4_smoke.cu` with the kernel swapped
(`ArchTag = cutlass::arch::Sm100`, a single-SM `128x128x256` tile, `1x1x1`
cluster, the builder's auto kernel schedule) and the kernel family constant
flipped (`kKernelFamilyMajor = 10` in `arch_match.h`). The reference comparison,
tolerance, exit contract and multi-device iteration are unchanged.
`arch_match.h` is a declared divergence in `runners/sharedsource_test.go`;
`device_fold.h` is byte-identical to every other copy. `compute-smoke` itself is
untouched, so its pinned image still matches its source.

`arch_match_test.cc` runs under `make test` with no Docker, CUDA or GPU, and
covers the SM10x cases specifically: B200 and B300 as `InScope` + `Covers`, a
GB10 as `InScope` + `WrongFamily` (the `Error`), and `sm_100a` on a B300 as an
established `Mismatch`.

## Memory health (#952)

The same `mem_health.h` wrap as `compute-smoke` (see its README's "Memory
health"): ECC, the row remapper, the PCIe link and the kernel log's Xid lines
are read before the first GEMM and after the last. An uncorrected ECC error or
a fatal Xid on a device under test during the run fails it (exit 1). So
does, before anything launches, the node is known (`BURNIN_EXPECTED_ACCELERATORS`, from its fingerprint) to carry more accelerators than this pod can see — `ExpectedHardwareAbsent`, decided before anything launches. This
image's parts all have HBM with ECC and a row remapper, so these keys are
numbers rather than `n/a` here; that too is unverified on hardware.

## Not yet verified on hardware

**This image has not been run on a B200, B300 or GB300.** The kernel was written
against CUTLASS's own NVFP4 example (`72a_blackwell_nvfp4_bf16_gemm`) and the
only thing that has compiled it is the image build. Before publishing it needs,
on real silicon: `FP4_GEMM_PASS` with a plausible `max_rel_error` (the SM12x
reference is ~0.002), a `cuobjdump -sass` confirming `tcgen05` block-scaled MMA
instructions, and the same on a **CC 10.3** part, because the family target's
claim to run on both is exactly what a B300/GB300 run establishes. Do not pin it
in `images.go` before then.

## Licensing

Our source is **Apache-2.0**. [CUTLASS](https://github.com/NVIDIA/cutlass) is
**BSD-3-Clause** and header-only: it compiles into the binary and no CUTLASS
source is redistributed. The build is multi-stage, the published image is our
binary on a distroless base with **no NVIDIA-licensed redistributable
libraries** (`libcuda.so.1` is injected by the NVIDIA Container Toolkit), and the
build fails if `ldd` finds any `libcuda*`/`libcudart*`/`libnv*` dependency.

## Requirements on the node

- NVIDIA Container Toolkit **>= 1.17** with the `nvidia` runtime registered.
- A GPU of compute capability 10.0 or 10.3, and a driver that supports it.
