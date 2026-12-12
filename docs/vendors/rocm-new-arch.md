# Enabling a new ROCm architecture

Use this checklist when a new AMD GPU target (a new `gfx` name) has to be
covered by the ROCm runners. Each item names the file that decides it and the
test that catches a miss. The first part (build targets) is what makes the
images run on the new part. The other items decide whether what they report is
right.

The [AMD page](amd.md) covers what is shipped and how to run it.

## 1. Build targets

Every ROCm image compiles device code only for the targets in its Dockerfile's
`GPU_TARGETS`. AMD has no JIT fallback between targets: `gfx1151` code does not
run on `gfx1100`.

- [ ] Add the target to `ARG GPU_TARGETS` in each image that should cover it:
  `runners/clockprobe-rocm`, `compute-smoke-rocm`, `gpu-burn-rocm`,
  `memory-bw-rocm`, `nccl-rocm`, `thermal-soak-rocm`. Update the comment above
  each list, which says what part each target is.
- [ ] Check the base image's ROCm version supports the target. For each target
  the compiler must emit code (`--offload-arch=<gfx>`) and the runtime must load
  it. If it does not, raise the `ROCM_IMAGE`/`ROCM_VERSION` pin for that runner
  alone. Never re-pin every runner at once.
- [ ] `nccl-rocm`: RCCL ships its own code objects, separately from the
  runner's. The Dockerfile greps `librccl.so` for each target's name and fails
  the build if one is missing. A new target can therefore need a newer RCCL than
  the compiler does. `gfx1151` needed ROCm 7.12, for example.
- [ ] The images bake `GPU_TARGETS` into the binary as `BURNIN_BUILT_TARGETS`.
  `gfx_offload.h` checks it against the target the device reports before the
  first launch. A part missing from the list therefore gets exit 3 naming the
  rebuild, rather than a segfault inside `hipLaunchKernel`. Nothing to change
  here unless the target's name does not parse; see step 2.

## 2. Target parsing and capability tables

- [ ] `runners/compute-smoke-rocm/gfx_gate.h`. `parse` reads `gfx<major><minor><step>`,
  with minor and step in hex. Add the new name to `gfx_gate_test.cc`'s parse
  cases, especially if it is a new major or uses a hex step (`gfx90a`).
- [ ] `scopeOf`: can the part do matrix-core GEMM at all? RDNA3+ (WMMA) and
  CDNA (`gfx908` and later, MFMA) are in scope. A new family needs a branch and
  a test case.
- [ ] `kernelCovers`: does this image's kernel implement that matrix path? The
  WMMA tile in `wmma_tile.h` is gfx11 builtins. A new family is out of scope for
  compute-smoke-rocm until its kernel exists. That is an honest skip, not a pass.
- [ ] `gfx_offload.h` is byte-identical across clockprobe-rocm, gpu-burn-rocm,
  memory-bw-rocm and thermal-soak-rocm, and `runners/sharedsource_test.go`
  enforces that. Change all four together.

## 3. sysfs readers

The ROCm runners read amdgpu's sysfs directly. On some parts the management
library reports N/A where the driver's files answer.

- [ ] `runners/clockprobe-rocm/sysfs_clocks.h` reads `pp_dpm_sclk`,
  `gpu_busy_percent`, hwmon `temp1_input` and `power1_average` (falling back to
  `power1_input`). Check which files the new part exposes, and whether its DPM
  table has the format the parser expects. APUs and discrete parts differ.
  Capture real files into the header's tests. Do not write fixtures from the
  documentation.
- [ ] `runners/host-health/amd.go` reads RAS counters from
  `/sys/class/drm/card*/device/ras/<block>_err_count`. A part with no `ras/`
  directory reports the counters as `n/a`, never 0. Confirm which blocks the
  new part exposes.
- [ ] `runners/fingerprint-probe` and `pkg/hostinfo` identify AMD by PCI vendor
  ID `0x1002`. That needs no change per architecture. The NodeFingerprint
  records the architecture from the device plugin's `gpu.family` /
  `gpu-arch` labels. Check the plugin publishes them for the new part.

## 4. Fault signature tables

- [ ] The soak family's kernel-log watch (`soak_core_rocm.h` in gpu-burn-rocm
  and thermal-soak-rocm) counts lines matching its amdgpu pattern list
  (`amdgpu` + `reset`, `amdgpu` + `uncorrectable`). It reports them under the
  canonical `xidEvents`, which thresholds may also call `acceleratorFaultEvents`.
  Check the new part's reset and RAS messages still match it. Take the message
  shapes from a real fault log, not from the driver source alone.
- [ ] `runners/host-health/kernlog.go` has a broader heuristic,
  `(?i)amdgpu.*(gpu reset|ras)`. Check it against the same captured lines.

## 5. Thresholds and verification

- [ ] Thresholds do not port across SKUs ([vendors README](README.md)). Run
  the profile with no thresholds on the new part first, then pin from what the
  fleet measured.
- [ ] Do not change a runner's state in `docs/roadmap.md` or `amd.md` until it
  has run on the new part. Until then, the new target is "in tree" for that
  runner.
- [ ] Rebuild and republish only the images whose `GPU_TARGETS` changed, each
  with its own pin bump in `pkg/runnerimages/images.go`.
