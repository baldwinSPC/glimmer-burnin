# hpl-mxp — rack-level sustained mixed load on NVIDIA accelerators

The NVIDIA runner image for the **`hpl-mxp`** TestKind (#684), at Node and
Group scope. It runs an HPL-MxP class solve — a low-precision LU
factorisation, FP64 iterative refinement, and HPL's scaled-residual check —
over **every accelerator of every target node**, one MPI rank per GPU, and
repeats the solve until the duration budget is spent. The AMD image is
[`hpl-mxp-rocm`](../hpl-mxp-rocm/README.md); the two share the Group launcher
(`control.go`, byte-identical), the verdict rules and the metric names.

**Status: UNVERIFIED.** The image builds in CI and the solver's maths is
unit-tested on the CPU. Nothing here has run on a GPU, no tag is published, and
`pkg/runnerimages` has no default for the kind, so a test must name
`spec.runner.image`. See *What the first hardware session must establish*.

## Why the solver is our own

Every HPL-MxP implementation for NVIDIA parts computes through cuBLAS and
cuSOLVER, which are NVIDIA redistributables a runner image here may not ship
(the same rule that has gemm-sweep, gpu-burn and power-swing use their own
kernels). NVIDIA's own `xhpl_mxp` is binary-only under NVIDIA's licence;
OpenMxP's CUDA path is abandoned and does not build (the AMD README has the
detail). So `hpl_mxp.cu` is this project's own, over
[CUTLASS](https://github.com/NVIDIA/cutlass) (BSD-3-Clause, header-only, the
same v4.6.1 pin as gemm-sweep and compute-smoke). The Dockerfile's ldd guard
refuses a solver that links libcublas, libcusolver or any other NVIDIA library.

## The method

`hplmxp_core.h` holds every decision that produces an answer, free of CUDA, with
a CPU reference of the same algorithm; `cxxtest/hplmxp_core_test.cc` runs it
under `make test`.

1. **The matrix** is generated from a seed (a different one per solve): uniform
   off-diagonals in [-0.5, 0.5), a diagonal equal to the row's off-diagonal
   absolute sum — diagonally dominant, the HPL-MxP construction — stored in
   FP32. Nothing stores A in FP64: the residual regenerates it.
2. **The factorisation** is a blocked right-looking LU with partial pivoting
   over a 1D block-cyclic column layout (NB = 512). The owner of each panel
   factors it in FP32 (inner blocking 32, CUTLASS SIMT GEMM inside) and
   broadcasts the pivots, L11 in FP32 and L21 rounded to **FP16** (or BF16 with
   `HPL_MXP_PRECISION=bf16`). Every rank swaps its rows, solves its block of U12
   in FP32, and runs the trailing update **A22 -= L21·U12 as a CUTLASS
   tensor-core GEMM** with 16-bit operands and FP32 accumulation — almost all of
   the flops, and the load.
3. **Iterative refinement** in FP64: r = b - A·x with A regenerated in FP64,
   x += LU \ r through a distributed triangular solve (each rank's partial sums
   reduced to the owner of each diagonal block), until the scaled residual is
   under 1.0, stops improving, or 50 corrections are spent.
4. **The verdict** is HPL's scaled residual
   `||Ax-b||_oo / (eps·(||A||_oo·||x||_oo + ||b||_oo)·N)` against 16, with
   eps = 2^-53. A NaN anywhere fails it; it is never dropped from a norm.

MPI carries host buffers only, so Open MPI is built with no CUDA, no UCX and no
NVIDIA library: ob1 over shared memory within a node and TCP between nodes.

## What a pass claims

Every solve in the window completed and passed the residual check. Nothing
about speed: `hplMxpGflops` is reported for a profile's thresholds to judge,
and no calibrated floor exists.

| exit | meaning here |
|---|---|
| 0 | every solve passed the residual check |
| 1 | **a solve's residual check FAILED** — the collective computed a wrong answer, whatever mpirun's own exit status was. Also, before anything launches, a node the operator knows carries more accelerators (`BURNIN_EXPECTED_ACCELERATORS`, from its fingerprint) than this pod can see: `ExpectedHardwareAbsent` |
| 3 | anything that stopped a solve from being judged: no device, a budget the visible devices do not match, a part the image has no code for, a rank that never joined, a CUDA or allocation error (`HPLMXP_ERROR`), mpirun failing before a residual was printed, or exiting non-zero after a PASSED one |

There is no skip path: a node with no accelerator is exit 3, unless the node
is known to carry accelerators, which makes it exit 1.

## Metrics

Rank 0 alone reports the solve, and every `hplMxp*` metric combines
**Collective** across ranks: `hplMxpGflops` (the slowest solve),
`hplMxpPeakGflops`, `hplMxpScaledResidual` (the largest finite one),
`hplMxpResidualThreshold`, `hplMxpResidualFailures`, `hplMxpSolves`,
`hplMxpMatrixN`, `hplMxpGridRanks`, and — this image only —
`hplMxpRefinementSteps`, the most corrections any solve needed: a count that
climbs between runs at the same N is low-precision arithmetic going wrong before
it fails the check.

**Every** rank reports its own node's power and temperature over the window,
read through NVML (dlopen()ed) by the solver binary's `watch` mode and folded to
the worst device by `device_fold.h`: `powerDrawW`, `gpuTempC`,
`meanTempUnderLoadC`, plus the multi-device bookkeeping (`deviceCount`,
`devicesVisible`, `worstDeviceIndex`, …). A node whose NVML is unreadable omits
the thermal metrics rather than reporting a zero.

## Group launch

Exactly the AMD runner's: workers dial rank 0's control port (29620), and
mpirun's ssh agent is this same binary under the name `burnin-mpi-agent`, which
relays the `prted` launch down the connection the worker opened. See
`control.go` for the trust model, and point the readiness probe at 29620.

## Sizing and devices

N defaults to `sqrt(ranks · 0.5 · memory / 4)`, rounded down to a whole number
of panels per rank, from the smallest device's memory — a conservative guess
that leaves room for the 16-bit panel buffers and the context. Override with
`HPL_MXP_N` / `HPL_MXP_NB`. Every node must contribute the same number of GPUs.

The device code is real cubins for sm_80, sm_90, sm_100 and sm_120 (A100/L40S,
H100/H200/GH200, B200/B300/GB200/GB300, RTX PRO 6000 Blackwell and GB10) plus
compute_120 PTX; the build asserts each is in the binary, and
`assert-cuda-arch.sh` (shared by every CUDA runner) that the list covers the
catalog. Before anything launches, the probe holds each device to the list the
image was built with (`cuda_arch_gate.h`), then asks the loader whether it can
run this binary, and refuses (exit 3) if not.

## Known limits

- **No look-ahead.** One GPU factors each panel while the others wait, and the
  panel's per-column kernels are launch-latency bound; GPU load therefore dips
  once per panel. A burn-in load, not a record-setting HPL-MxP.
- **TCP between nodes.** No RDMA transport is built in; a multi-node run
  exercises the fabric over TCP.
- **Host-staged broadcasts** cost a device↔host copy each.
- Classic refinement, not GMRES-IR: sufficient for the diagonally dominant
  HPL-MxP matrix, which is the only matrix this solves.

## What the first hardware session must establish

1. A Node-scope run on one multi-GPU node passes, and the captured stdout
   replaces the illustrative fixtures in `outcome_test.go`.
2. The default N fits (no `HPLMXP_ERROR` allocation failure) and is not
   wastefully small; the GFLOP/s is plausible for the part.
3. Refinement converges in a handful of steps at full N, in FP16 and BF16.
4. A two-node Group run launches through the relay, exactly as the AMD
   runner's first session must show.
5. NVML power and temperature appear for every device, matched by PCI bus id.
