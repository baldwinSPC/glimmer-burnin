# hpl-mxp-rocm — rack-level sustained mixed load on AMD accelerators

The AMD runner image for the **`hpl-mxp`** TestKind (#684), at Node and Group
scope. It runs [rocHPL-MxP](https://github.com/ROCm/rocHPL-MxP) — an HPL-MxP
class benchmark: a low-precision LU factorisation followed by FP64 iterative
refinement and a residual check — over **every accelerator of every target
node**, one MPI rank per accelerator, and repeats the solve until the duration
budget is spent.

**Status: UNVERIFIED.** The image builds in CI. It has never run on hardware,
no tag is published, and `pkg/runnerimages` has no default for the kind, so a
test must name `spec.runner.image`. See *What the first hardware session must
establish* below.

## What a pass claims

Every solve in the window completed and passed the benchmark's own residual
check (`||Ax-b||_oo / (eps·(||A||_oo·||x||_oo + ||b||_oo)·N) < 16`). Nothing
about speed: `hplMxpGflops` is reported for a profile's thresholds to judge,
and no calibrated floor exists yet.

| exit | meaning here |
|---|---|
| 0 | every solve passed the residual check |
| 1 | **a solve's residual check FAILED** — the collective computed a wrong answer. Whatever mpirun's own exit status was; the solve ran and was checked |
| 3 | anything that stopped a solve from being judged: no render node, a budget the visible devices do not match, a part the image has no kernels for, a rank that never joined, mpirun failing before a residual was printed, or exiting non-zero after a PASSED one |

There is no skip path. A node with no accelerator is exit 3, not a skip.

## Metrics

Rank 0 alone reports the solve (one answer about the whole collective, so
every `hplMxp*` metric combines **Collective** across ranks):

| key | meaning |
|---|---|
| `hplMxpGflops` | the SLOWEST solve in the window (the floor; `Min` across soak segments) |
| `hplMxpPeakGflops` | the fastest solve (evidence) |
| `hplMxpScaledResidual` | the largest finite scaled residual |
| `hplMxpResidualThreshold` | the threshold the benchmark compared against (16.0) |
| `hplMxpResidualFailures` | solves whose residual check failed (any one is already exit 1) |
| `hplMxpSolves`, `hplMxpMatrixN`, `hplMxpGridRanks` | how much evidence, and at what size |

**Every** rank reports its own node's power and temperature over the window,
worst device on the node: `powerDrawW` (peak board power, hwmon
`power1_average` or `power1_input`), `gpuTempC` (peak edge temperature) and
`meanTempUnderLoadC`. Those combine **Max** across ranks, and the group result
keeps every rank's reading — which tray ran hottest is the question a
rack-level run exists to answer. A node whose hwmon is unreadable OMITS them
rather than reporting a zero.

## How one MPI job spans N pods without sshd

The operator's Group contract (`BURNIN_RANK`, `BURNIN_NRANKS`,
`BURNIN_ROOT_HOST`) is all this uses; nothing in the operator changed. Workers
**dial** rank 0's control port (29620) and say hello. Rank 0 starts `mpirun`
with Open MPI's remote-launch agent set to this same binary under the name
`burnin-mpi-agent`; where mpirun would run `ssh <host> <prted command>`, the
agent hands the command to rank 0's runner, which forwards it down the
connection that worker opened. The worker runs it only if it starts
`/opt/ompi/bin/prted` by absolute path and contains no command substitution.
`control.go` has the full argument, including the trust model: a worker runs
what rank 0 sends, which is what every MPI launcher means.

Point the readiness probe at port 29620 (the sample does). Rank 0 binds it
first and keeps accepting-and-dropping on it for the whole run.

## Sizing

N defaults to `floor(sqrt(ranks · 0.5 · VRAM / 4) / NB) · NB` from the smallest
accelerator's `mem_info_vram_total`, which reproduces upstream's own default
(N=61440) for the 32 GB part its README pairs it with. It is a conservative
GUESS, not a measured footprint. Override with `HPL_MXP_N` / `HPL_MXP_NB` in
`spec.runner.env`. The grid is the most nearly square P×Q with an identical
p×q block on every node, chosen by the runner because upstream's own default
local grid has no solution for shapes as ordinary as 3 nodes × 8 GPUs.

Every node must have the same number of accelerators; a mismatch is exit 3.

## Offload targets

`gfx90a gfx942 gfx950` (MI200, MI300, MI350 class) — the Instinct members
of upstream's hard-coded list that the shared AMD thermal-ceiling table
(`thermal-soak-rocm/thermal_ceiling.h`) has a row for. Upstream also compiles
gfx900 and gfx906, Vega-era parts, and gfx908 (MI100), which this image does
not claim until the table carries MI100's limits; whether ROCm 7.2.3's rocBLAS
still carries kernels for the Vega parts was not checked. RDNA and
the Strix Halo APU are **not** supported: upstream does not build for them,
and whether its kernels assume a 64-wide wavefront is untested. Any part in
the box not on the list is exit 3 before launch.

## Why there is no NVIDIA image

No permissively licensed HPL-MxP implementation has a CUDA backend an image
here could ship:

- NVIDIA's own (`xhpl_mxp`, HPC-Benchmarks container) is under NVIDIA's
  licence and is binary-only.
- OpenMxP (MIT, with RIKEN BSD-2 and Higham BSD files) nominally has one, but
  it is abandoned at commit 7beec06. CMake enables CUDA only on ppc64le, and
  `device_macros.h` hard-codes `ROCM_OLCF_PLATFORM`. `cuda_device_macros.h`
  lacks about twenty macros the solver now uses (events, daxpy, dscal, dtrsv,
  setValue, ...). The solver files also call the HIP API directly. Like every
  other GPU path, it computes through cuBLAS and cuSOLVER.
- The HPL-AI forks with a cuBLAS path (wu-kan, schuangs) are built on hpl-2.3,
  so they carry HPL's advertising clause. The ICL reference is CPU-only.

cuBLAS and cuSOLVER are CUDA toolkit redistributables, and a runner image here
may not ship one. That is the same rule that has gemm-sweep, gpu-burn and
power-swing use their own kernels. An NVIDIA image therefore needs a solver
over a GEMM and an LU this project can ship. CUTLASS is the GEMM candidate.
That is its own piece of work.

Netlib HPL and rocHPL were also rejected: both carry HPL's licence, whose
third clause is an advertising clause, which is not on the allow-list.

## What the first hardware session must establish

1. A Node-scope run on one Instinct node passes, and the captured stdout
   replaces the format-derived fixtures in `solve_test.go`.
2. A two-node Group run launches: PRRTE accepts the agent, the worker's
   `prted` reports back, and a daemon whose hostname differs from its
   `burnin-rank-N` label is accepted.
3. Device-buffer collectives work over this Open MPI + UCX build
   (`accelerator/rocm`, `pml ucx`), within the pod's default `/dev/shm` —
   if not, the sample needs a memory-backed `/dev/shm`.
4. The default N fits and is not wastefully small.
5. Power/thermal readings appear for every device, on both `power1_average`
   and `power1_input` parts.
