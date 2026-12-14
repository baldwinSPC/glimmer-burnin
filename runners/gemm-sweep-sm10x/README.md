# `gemm-sweep-sm10x` runner — NVIDIA datacentre Blackwell

The SM10x image for the `gemm-sweep` [`TestKind`](../../api/v1alpha1/burnintest_types.go)
(issue #651): the same one-GEMM-per-precision sweep as
[`gemm-sweep`](../gemm-sweep/README.md), for **B200 / GB200 (compute capability
10.0) and B300 / GB300 (10.3)**.

It is the same kind with the same output contract, metrics, exit codes, window,
multi-device fold and memory-health wrap. Read the `gemm-sweep` README for all of
that; this file only records what is different.

## Why this is a second image and not a build arg

`gemm_sweep.cu` here is **byte-identical** to `runners/gemm-sweep/gemm_sweep.cu`
(`runners/gemmsweep_sm10x_test.go` fails if they drift). This image compiles it
with `-DBURNIN_GEMM_KERNEL_FAMILY=10`, and that is the only difference:

| cell | `gemm-sweep` (family 12) | `gemm-sweep-sm10x` (family 10) |
|---|---|---|
| `fp4` | CUTLASS `arch::Sm120` block-scaled, `mma.sync` | CUTLASS `arch::Sm100` block-scaled, `tcgen05.mma` into TMEM, 128x128x256 tile (compute-smoke-sm10x's) |
| `fp8` | CUTLASS `arch::Sm120` dense e4m3 | CUTLASS `arch::Sm100` dense e4m3, 128x128x128 tile |
| `bf16`, `tf32` | CUTLASS 2.x Sm80 `mma.sync` | the same |
| `fp64` | CUTLASS SIMT (the vector FP64 path) | the same |

Building `runners/gemm-sweep` with an `sm_100` `CUDA_ARCH` would compile its
Sm120 kernels for a part that cannot run them, so that Dockerfile refuses it and
this one refuses anything that is not `sm_100a`, `sm_100f`, `sm_103a` or
`sm_103f`.

Both clusters are 1x1x1 and the schedules are the builder's defaults: a
correctness-checked sweep cell has no use for the 2-SM pair or the multicast a
peak-throughput configuration buys. **`achievedTflops` from this image is not a
peak figure**, and must not be compared with the datasheet peaks in
`pkg/hwcatalog`. Gate it only against a baseline measured with this image.

On SM10x the `fp64` cell is SIMT, so it measures the vector FP64 path and not
the FP64 tensor core. B300 and GB300 have almost no FP64 at all
(`pkg/hwcatalog`: 1.25 and 1.39 TFLOPS per GPU, from the HGX and GB300 NVL72
pages), so a low `fp64` figure on those parts is the part, not a fault.

## Which image a part gets

| part | compute capability | `fp4`/`fp8` against `gemm-sweep` | against `gemm-sweep-sm10x` |
|---|---|---|---|
| GB10, RTX PRO 6000 | 12.1, 12.0 | runs | **Error**, names `gemm-sweep` |
| B200, GB200 | 10.0 | **Error**, names `gemm-sweep-sm10x` | runs |
| B300, GB300 | 10.3 | **Error**, names `gemm-sweep-sm10x` | runs (`sm_100f`) |
| H100, H200 | 9.0 | `fp4` Skip; `fp8` **Error**, no image implements it | the same |

`bf16`, `tf32` and `fp64` have no kernel family, so on the wrong image they stop
at the cubin gate (`archCovers`) instead, as an Error that names the covering
image. Every wrong-image outcome is an **Error, exit 3, hardware unjudged**:
never a Skip, never a Fail.

There is no entry in `pkg/runnerimages/images.go`. `imagesByVendor` cannot tell
two NVIDIA images apart, so select this one with `spec.runner.image`, and run a
mixed SM10x/SM12x fleet as one BurnInTest per family:

```yaml
spec:
  kind: gemm-sweep
  runner:
    image: ghcr.io/baldwinspc/glimmer-burnin-gemm-sweep-sm10x:<tag>
  variants:
    - axes: {precision: fp4}
    - axes: {precision: fp8}
    - axes: {precision: bf16}
    - axes: {precision: tf32}
    - axes: {precision: fp64}
```

## Arch target

`sm_100f` on both host platforms: the family-specific target, a real cubin for
CC 10.0 and every later 10.x minor with no PTX fallback. `sm_100a` is accepted
but only runs on CC 10.0; on a B300 the runtime gate refuses it before launching
(an `a` cubin loads on 10.3 and fails inside the kernel). The build runs
`cuobjdump --list-elf` and fails unless an `sm_100`/`sm_103` cubin is present and
no other family's is.

## Not yet verified on hardware

**This image has not run on a B200, B300 or GB300.** The image build is the only
thing that has compiled the Sm100 cells. Before it is published or pinned it
needs, on real silicon, every cell's `GEMM_SWEEP_PASS` on a CC 10.0 **and** a CC
10.3 part (the `sm_100f` claim to run on both is exactly what the 10.3 run
establishes), `fp4`'s `max_relative_error` near GB10's (0.00196 in
`runners/gemm-sweep/testdata`), and a `cuobjdump -sass` showing `tcgen05` MMA
instructions in the fp4 and fp8 kernels. The steps are B3.3 in
[`docs/hardware/b300.md`](../../docs/hardware/b300.md) and G3.5 in
[`docs/hardware/gb300.md`](../../docs/hardware/gb300.md).

## Licensing

As `gemm-sweep`: our source is Apache-2.0, CUTLASS is BSD-3-Clause and
header-only, the published image is our binary on a distroless base with no
NVIDIA-licensed redistributable libraries, and the build fails if `ldd` finds a
`libcuda*`/`libcudart*`/`libnv*` dependency.
