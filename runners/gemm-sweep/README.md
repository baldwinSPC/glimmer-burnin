# gemm-sweep

One GEMM, **one precision per execution**, selected by the `precision` variant
axis (`BURNIN_VARIANT_PRECISION`). compute-smoke proves the NVFP4 block-scaled
path executes and computes correctly; this runner asks the same question of the
rest of the compute surface. A part can pass FP4 and fail FP64 — tensor-core
paths and CUDA-core paths are different silicon and fail independently.

The sweep itself is the profile's variant list, not a loop in this binary: each
cell is an ordinary execution with its own verdict, its own retry budget and its
own (per-variant) thresholds. `config/samples/variant-sweep.yaml` is the worked
example.

## What each cell measures

| cell | silicon exercised | kernel |
|---|---|---|
| `fp4`  | block-scaled NVFP4 tensor cores | CUTLASS Sm120 block-scaled (as compute-smoke) |
| `fp8`  | dense e4m3 tensor cores, fp32 accumulate | CUTLASS Sm120 dense |
| `bf16` | `mma.sync` BF16 tensor cores | CUTLASS 2.x Sm80-vintage (native on every part this image targets) |
| `tf32` | `mma.sync` TF32 tensor cores | CUTLASS 2.x Sm80-vintage |
| `fp64` | **the CUDA cores** | CUTLASS SIMT |

`fp64` is SIMT on purpose: the SM12x consumer parts this image targets have no
FP64 tensor pipe, so the CUDA cores *are* the native double path — a tensor-op
double kernel would measure an emulation, not the part.

A **pass** claims: the cell's instruction path executed on this part and its
output matched an independent host reference computed in double precision from
the exact operand values the device saw. Operands are integer grid points, so
for `fp8`/`bf16`/`tf32`/`fp64` a healthy result matches the reference
**exactly** in any accumulation order; the tolerance (1e-6) is a bound, not a
budget. The `fp4` cell's output element is BF16, whose rounding is real, and
carries compute-smoke's measured 1% bound.

## Exit codes, precisely

| exit | meaning here |
|---|---|
| 0 | measured, correct |
| 1 | **measured and wrong**: NaN/Inf in device output, all-zero device output, or mismatch beyond tolerance. Besides those, only one thing, before anything launches: the node is known (`BURNIN_EXPECTED_ACCELERATORS`, from its fingerprint) to carry more accelerators than this pod can see — `ExpectedHardwareAbsent`, decided before anything launches. Never retried. |
| 2 | the PART lacks this precision (e.g. `fp4` on Hopper), declared with a `GEMM_SWEEP_SKIP:` marker |
| 3 | the measurement did not happen — no usable device, unreadable compute capability, a wrong-arch image, a CUDA/CUTLASS error, an unrecognised precision, `BURNIN_VARIANT_PRECISION` unset. The part is UNJUDGED and the attempt retryable. |

Two refusals worth naming because they are easy to get backwards, and
`precision.h` (unit-tested without a GPU) pins both:

- A **B200** with this image is exit 3, never 2: the part supports every
  precision here; the *image* has no SM10x code. Reporting Skip would certify a
  fleet as out of scope for the very capability it has (issue #10's lesson).
- An **unreadable compute capability** is exit 3, never 2: zero would compare
  below every minimum and read as "this fleet does not support fp8" when the
  truth is that a runtime query failed.

## Duration

Not burst-only. `BURNIN_DURATION_SECONDS` bounds a window in which the same
GEMM is launched repeatedly and **every iteration is checked** against the host
reference — a transient miscompute at minute nine is not overwritten by a clean
minute ten. The window buys repeated correctness trials and a stable TFLOP/s
figure. Every iteration is verified **on the device**: a reduction kernel
compares the whole output with the host reference (uploaded once), so only a
24-byte accumulator returns to the host and the GPU is not left idle between
launches. The timed problem is sized to the device: the verified 1024^3 problem
replicated along M and N (the operands repeat, so output element (i, j) must
equal reference element (i mod 1024, j mod 1024)) until it has about eight
waves of output tiles per SM, capped at 8x and at half of free device memory.
`fp4` cannot be replicated into one bigger GEMM (its scale-factor layout cannot
be repeated by copying rows), so it runs k independent 1024^3 GEMMs, one per
stream, each with its own separately allocated operands, scale factors and
output (same seeds, so one host reference serves all), up to the same wave and
memory caps; every set is verified in full every iteration and `gemm_shape`
reads `k x (1024x1024x1024)`. This is a heavy
load, but still a correctness-and-throughput kind, not a thermal soak:
thermal-soak / gpu-burn own sustained thermal behaviour. One kind, one job.

## Metrics

| key | canonical name | notes |
|---|---|---|
| `achieved_tflops` | `achievedTflops` | iterations × 2MNK over event-timed GEMM kernel seconds (verification excluded); omitted if the clock measured nothing |
| `wall_tflops` | `wallTflops` | the same work over the whole timed loop, verification included (Evidence) |
| `kernel_duty_pct` | `kernelDutyPct` | GEMM kernel time as a share of the loop's wall time (Evidence) |
| `samples_taken`, `throttled_samples`, `throttle_events` | same names as the soak family | NVML samples read; samples with a protective reason latched (hwSlowdown, thermal, power brake); transitions into that state. A power cap is **not** throttling here |
| `power_cap_samples` | `powerCapSamples` | samples with the software power cap latched (Evidence) |
| `max_relative_error` | `maxRelativeError` | worst deviation across all iterations, normalised by max\|ref\| |
| `nonfinite_count` | `nonfiniteCount` | NaN/Inf across all iterations |
| `gemm_precision` | `gemmPrecision` | label (Evidence — a word, never gate on it) |
| `gemm_shape` | `gemmShape` | label (Evidence), the TIMED problem, e.g. `5120x5120x1024`; sized per device, a mismatch across devices is flagged in `config_warnings` |
| `built_cuda_arch`, `gpu_name`, `compute_cap` | identity | as compute-smoke |
| `gemm_iterations`, `total_kernel_ms`, `window_seconds` | — | unregistered diagnostics |

Thresholds are **per variant** and this runner ships with **none**: no measured
baselines exist yet for these precisions on any SKU in the fleet, and this
repository has been bitten by spec-sheet thresholds before. Measure first, then
pin — and an FP4 floor is not an edited FP64 floor.

`burnin predict --kind gemm-sweep` writes `provenance: predicted` floors for
parts nobody has measured, scaled down (never up) from this directory's GB10
captures; a pass against them is reported as provisional. Those captures are
therefore the reference those floors are held to (`pkg/hwcatalog/predict`
tests read them): replace them only with another healthy GB10 capture.

### Memory health (#952)

As in vram-pattern, memory-bw and clockprobe, every device is read immediately before the sweep and after it, and the
kernel log is watched in between, by `mem_health.h` (byte-identical with
vram-pattern's; the full key table and rules are in
[`runners/vram-pattern/README.md`](../vram-pattern/README.md#memory-health-952)).
It adds the ECC window counts (`eccCorrected`, `eccUncorrected`, split by
DRAM/SRAM), the lifetime totals, the row remapper's state
(`remappedRowsPending`, `remappedRowsFailure`), the PCIe link deficits
(`pcieLinkGenDeficit`, `pcieLinkWidthDeficit`) and the soak family's Xid keys
(`xidEvents`, `xidFatalEvents`, ...). An uncorrected ECC error during the
window, or a fatal Xid on a device under test, fails the run (exit 1) whatever
the GEMMs said. The Xid watch needs `/dev/kmsg` mounted with
`privileged: true` and `runAsUser: 0`; without it `xid_source=none`.

Without NVML (no `utility` capability) the NVML keys are omitted and the
GEMM verdict is unchanged.

## Arch targets

Per-platform defaults, both "a" targets with no PTX fallback, exactly as
compute-smoke: arm64 → `sm_121a` (GB10 / DGX Spark), amd64 → `sm_120a` (RTX PRO
6000 Blackwell and the other x86 SM120 parts). `--build-arg CUDA_ARCH=…`
overrides both platforms.

The runtime refuses a part the image was not built for **before launching**
(`precision.h`'s `archCovers`): the loader does not refuse the
`sm_120a`-on-CC-12.1 direction on its own — it loads and trips a sticky
device-side assert under several hundred lines of CUTLASS spew, which would
overwrite the diagnosis in the stored result.

## Multi-device

This runner measures **every device the pod was allocated**, not device 0
(docs/dev/multi-device.md). Request the node's whole board
(`nvidia.com/gpu: "8"`); sequential iteration is the default, since this kind
isolates ONE device's throughput and dividing `BURNIN_DURATION_SECONDS` across
devices is what that isolation requires — `BURNIN_DEVICE_CONCURRENCY=all`
overrides it, running every device's full window at once in its own thread
rather than dividing it. A `BURNIN_DURATION_SECONDS` of zero (or unset) keeps
its single-device meaning — one untimed correctness pass — on every device,
rather than being divided down into a bogus one-second window.

`nonfiniteCount` and `iterationsCompleted` (Sum), `maxAbsError` and
`maxRelativeError` (Max), `totalKernelMs` (Sum) and `achievedTflops` (Min, the
throughput floor — omitted on a device where no kernel timing was measured)
are the fold across devices. PASS/FAIL is decided per device from its own
window and then combined (Fail > Error > Skip > Pass), so a healthy device is
never un-passed by another device's number — but a device whose scope, kernel
or arch gate refused it leaves the whole test unjudged for that device, and a
board with an unlaunched device is not soundly certified by the others
passing. `worstDeviceIndex`/`worstDevicePciBusId` are named from
`maxRelativeError`, the precision-specific Acceptance gate this kind is built
around and the one metric every device always reports (`achievedTflops` is
conditional on a nonzero kernel timing). `built_cuda_arch`,
`gemm_precision` and `window_seconds` are whole-run constants printed once;
`gemm_shape` is device 0's timed shape.
`gemmThroughputSpreadPct` is `achievedTflops`' spread across devices in one
window of the same GEMM at the same precision — an ABSOLUTE figure (TFLOP/s,
not a percentage of a per-part rating) — and reports `n/a` on a
single-device node or a heterogeneous board, and is omitted entirely on a
device where `achievedTflops` itself was never measured (a probe failure is
an omission, never a claim of 0% spread). New keys: `deviceCount`,
`devicesVisible`, `deviceWindowS`, `deviceConcurrency`,
`worstDeviceIndex`/`worstDevicePciBusId`, `gemmThroughputSpreadPct`. When more
than one device reported, a `per-device.json` artifact carries every device's
own reading.

**Not verified on multi-GPU hardware** — this project's only NVIDIA
accelerator is a single GB10 per node, same limitation as the single-device
engine below.

## Host requirements

A GPU, via the NVIDIA Container Toolkit's driver injection
(`NVIDIA_VISIBLE_DEVICES` / `NVIDIA_DRIVER_CAPABILITIES` are set in the image —
on the GB10 fleet this is what keeps the pod alive at all, see issue #52). No
`hostPaths`, no privileges, nothing else.

## Status

Built and unit-tested (the decision layer exhaustively, without a GPU); **not
yet verified on real hardware**, and therefore unpublished — no tag exists and
`pkg/runnerimages` deliberately carries no default image for this kind, so a
BurnInTest must name `spec.runner.image` explicitly. The hardware-verification
checklist, including what to capture for the parser tests, is issue #265.
