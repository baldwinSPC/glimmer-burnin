# gemm-sweep-rocm

The AMD runner image for the **`gemm-sweep`** TestKind, selected per node with
`imagesByVendor`. One GEMM, **one precision per execution** (the `precision`
variant axis, `BURNIN_VARIANT_PRECISION`), on the part's own matrix
instructions. It is a port of [`../gemm-sweep`](../gemm-sweep/README.md) and
keeps that runner's contract: the same axis values, the same 1024×1024×1024
problem with integer operands in [-2, 2], every iteration checked against a
double-precision host reference, the same window, the same verdict function and
the same metric names, so a mixed fleet's cells chart as one series.

Shared byte-for-byte (`runners/sharedsource_test.go` holds them): `precision.h`
and `load_envelope.h` with `gemm-sweep`; `device_fold.h` and `gfx_offload.h`
with the other runners that carry them.

## What each cell measures

| cell | gfx11 (RDNA3/3.5, wave32) | gfx942 (MI300, wave64) | other targets |
|---|---|---|---|
| `bf16` | `v_wmma_f32_16x16x16_bf16` | `v_mfma_f32_16x16x16_bf16` | gfx90a, gfx950: same MFMA |
| `fp8`  | **Skip**: RDNA3 has no fp8 | `v_mfma_f32_16x16x32_fp8_fp8` | gfx950: same MFMA (OCP e4m3); gfx12: Error (unimplemented) |
| `tf32` | **Skip** | `v_mfma_f32_16x16x8_xf32` | gfx950 removed xf32: **Skip** |
| `fp64` | vector ALU (SIMT) | vector ALU (SIMT) | every target |
| `fp4`  | **Skip** | **Skip** | gfx950 has MX fp4: **Error**, unimplemented here |

No rocBLAS, hipBLASLt or rocWMMA. A library picks its own kernel per part and
can fall back to a path other than the one a cell names; this runner issues the
compiler's AMDGPU builtins directly, and the Dockerfile refuses to build unless
each target's device assembly actually contains the instruction its cells
claim.

**fp8** operands are converted on the device with `v_cvt_pk_fp8_f32`, so each
part uses its own encoding (FNUZ e4m3 on gfx942, OCP e4m3 on gfx950); the
operands are exact in both.

**tf32** on AMD is `xf32`: a reduced-mantissa fp32 matrix path, the nearest
equivalent. It exists on CDNA3 only.

**fp64 is SIMT, as on NVIDIA.** On CDNA that is the vector FP64 path, not the
FP64 MFMA path (`v_mfma_f64_16x16x4f64`), which is the one HPC codes on an
MI300 actually reach. A separate cell for it is follow-up work; the SIMT cell
still answers "does the part get doubles right".

## Exit codes

As `gemm-sweep`, with the per-target table in `gfx_precision.h` (unit-tested in
`gfx_precision_test.cc`) deciding before anything is launched, in this order:

1. a target the table does not list → **Error** (unjudged, never guessed at);
2. the part has no native path for the precision → **Skip**, `GEMM_SWEEP_SKIP:`;
3. the image carries no device code for the part → **Error**;
4. the part has the path and this source has no kernel for it (fp4 on gfx950,
   anything on gfx12 or gfx908) → **Error**, never Skip.

A kernel whose body was compiled out for the target it is launched on is
caught by a device-side flag and reported as Error, not as an all-zeros Fail.
As in `gemm-sweep`, it is a Fail before anything launches when the node is known (`BURNIN_EXPECTED_ACCELERATORS`, from its fingerprint) to carry more accelerators than this pod can see — `ExpectedHardwareAbsent`, decided before anything launches.

## Metrics

`gemm-sweep`'s names: `max_relative_error`, `max_abs_error`, `nonfinite_count`,
`achieved_tflops`, `total_kernel_ms`, `gemm_iterations`, `gemm_precision`,
`gemm_shape`, `window_seconds`, plus the multi-device block. Identity is
`gpu_name`, `gfx_target`, `pci_bus_id` and `built_gfx_targets` (in place of
`compute_cap` and `built_cuda_arch`).

The load envelope (`sm_clock_mhz`, `gpu_temp_c`, `power_draw_w`,
`enforced_power_limit_w`) comes from the amdgpu sysfs card matched to each HIP
device by PCI address, sampled every 250 ms during the timed loop. amdgpu has
no throttle-reason mask, so `throttle_reasons` is never printed — absent, not
"none". `sm_clock_mhz` is the active DPM level.

`achieved_tflops` is evidence about THIS kernel, one wave per 16×16 tile with
operands read straight from global memory — it is far below a library GEMM's
rate and is not a statement of the part's peak. Thresholdless, as on NVIDIA.

## Multi-device

As `gemm-sweep`: every allocated device (`amd.com/gpu`), sequential by default,
`BURNIN_DEVICE_CONCURRENCY=all` for one thread per device. Each device's sysfs
card is matched by PCI address, never by enumeration order — the same
unverified-on-multi-GPU caveat as thermal-soak-rocm.

## Status

**Not verified on hardware.** Never run on a real device, no published image,
no registered default; amd64-only (#319). The lane layouts in `tile_layout.h`
are replayed against a host reference in `tile_layout_test.cc`, which proves the
index arithmetic matches the documented layout; only real hardware proves the
documented layout is the instruction's. A wrong layout would report a FAIL on a
healthy part, so a hardware pass is required before any tag is published:

- **Strix Halo (gfx1151)**: `bf16` (WMMA) and `fp64`; `fp8`/`tf32`/`fp4` must Skip.
- **MI300X (gfx942)**: `bf16`, `fp8`, `tf32` (MFMA) and `fp64`; `fp4` must Skip.
- **MI355 (gfx950)**: `bf16` and `fp8` (MFMA, OCP fp8), `tf32` Skip, `fp4`
  Error until an MX kernel exists.
