// hpl_mxp.cu — the NVIDIA solver for the "hpl-mxp" TestKind: an in-house
// HPL-MxP class mixed-precision dense solve.
//
// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.
//
// Why this exists. Every HPL-MxP implementation for NVIDIA parts computes
// through cuBLAS and cuSOLVER, which are NVIDIA redistributables a runner
// image here may not ship (CLAUDE.md, runner images). NVIDIA's own xhpl_mxp is
// binary-only under NVIDIA's licence. So the solver is written here, over
// CUTLASS (BSD-3-Clause, header-only, compiled in) for the GEMMs and a handful
// of plain kernels for everything else. It links no NVIDIA library: the
// runtime is static, libcuda.so.1 arrives from the host driver, and NVML is
// dlopen()ed — the Dockerfile's ldd guard refuses anything else.
//
// The method (hplmxp_core.h has the maths and its CPU reference):
//
//   1. A is generated from a seed: uniform off-diagonals, a diagonal equal to
//      each row's off-diagonal absolute sum. Stored in FP32.
//   2. Blocked right-looking LU with partial pivoting over a 1D block-cyclic
//      column layout, one MPI rank per GPU. The owner of each NB-wide panel
//      factors it in FP32 and broadcasts its pivots, L11 (FP32) and L21
//      (rounded to FP16 or BF16). Every rank applies the row swaps to its
//      columns, solves for its block of U12 in FP32, and runs the trailing
//      update A22 -= L21·U12 as a CUTLASS 16-bit tensor-core GEMM accumulating
//      in FP32 — the HPL-MxP class load, and almost all of the flops.
//   3. Classic iterative refinement in FP64: r = b - A·x with A REGENERATED in
//      FP64 (never the FP32 copy, which the factorisation has overwritten),
//      x += LU \ r, until hplmxp::irNext says stop.
//   4. HPL's scaled residual ||Ax-b||_oo/(eps·(||A||_oo·||x||_oo+||b||_oo)·N)
//      against the threshold (16) is the verdict. Rank 0 prints one
//      HPLMXP_SOLVE line; the wrapper parses it.
//
// MPI carries HOST buffers only, so the Open MPI in the image needs no CUDA
// support of its own. That costs a device↔host copy per broadcast and buys an
// MPI with no NVIDIA library anywhere in it.
//
// Modes, one binary:
//   probe   how many devices this pod was allocated (device_fold.h's budget
//           rule), whether the node is short of the accelerators the
//           operator knows it carries (BURNIN_EXPECTED_ACCELERATORS: a
//           probe_fail line and exit 1), and whether this image carries code
//           for each device (cuda_arch_gate.h, then the loader); printed for
//           the wrapper, never for the operator.
//   watch   NVML power and temperature of every device until stdin closes;
//           the worst device folded through device_fold.h, as key=value.
//   solve   the MPI solve above (started by mpirun, one rank per GPU).

#include <cuda_bf16.h>
#include <cuda_fp16.h>
#include <cuda_runtime.h>
#include <mpi.h>
#include <unistd.h>

#include <algorithm>
#include <atomic>
#include <chrono>
#include <cmath>
#include <csignal>
#include <cstdarg>
#include <cstdint>
#include <cstdio>
#include <cstdlib>
#include <cstring>
#include <iterator>
#include <string>
#include <thread>
#include <vector>

#include "cutlass/cutlass.h"
#include "cutlass/gemm/device/gemm.h"
#include "cutlass/numeric_types.h"

#include "cuda_arch_gate.h"
#include "device_fold.h"
#include "hplmxp_core.h"
#include "nvml_dynamic.h"

namespace {

namespace devices = burnin::devices;

constexpr int kIB = hplmxp::kInnerBlock;

// The per-device fold of what `watch` measures. Every entry is a ceiling —
// the hottest, most power-hungry device describes the node — which is the
// registry's Aggregation for all three (runners/devicefold_test.go checks).
static const burnin::devices::FoldRule kDeviceFold[] = {
    {"power_draw_w", burnin::devices::Fold::Max},
    {"gpu_temp_c", burnin::devices::Fold::Max},
    {"mean_temp_under_load_c", burnin::devices::Fold::Max},
};

unsigned blocksFor(long n, int threads) { return static_cast<unsigned>((n + threads - 1) / threads); }

// ── failure ──────────────────────────────────────────────────────────────────
//
// Anything that stops a solve from being judged — a CUDA error, an allocation
// that does not fit, a CUTLASS refusal — ends the whole job with exit 3, and
// rank 0 then never prints an HPLMXP_SOLVE line. The wrapper reads exactly
// that as "unjudged", never as a verdict about the part.
[[noreturn]] void die(const char *fmt, ...) {
  char buf[1024];
  va_list ap;
  va_start(ap, fmt);
  std::vsnprintf(buf, sizeof(buf), fmt, ap);
  va_end(ap);
  int inited = 0, finalized = 0, rank = -1;
  MPI_Initialized(&inited);
  MPI_Finalized(&finalized);
  if (inited && !finalized) MPI_Comm_rank(MPI_COMM_WORLD, &rank);
  std::fprintf(stdout, "HPLMXP_ERROR rank %d: %s\n", rank, buf);
  std::fflush(stdout);
  if (inited && !finalized) MPI_Abort(MPI_COMM_WORLD, 3);
  std::exit(3);
}

#define CK(call)                                                                                   \
  do {                                                                                             \
    cudaError_t e_ = (call);                                                                       \
    if (e_ != cudaSuccess) die("%s: %s (%s:%d)", #call, cudaGetErrorString(e_), __FILE__, __LINE__); \
  } while (0)

#define CKLAUNCH() CK(cudaGetLastError())

// ── kernels: the matrix ──────────────────────────────────────────────────────

// globalCol maps a local column to its global index under the 1D layout.
__device__ __forceinline__ long globalCol(long lc, int nb, int ranks, int rank) {
  return ((lc / nb) * ranks + rank) * static_cast<long>(nb) + lc % nb;
}

// One thread per row: write this rank's columns of A in FP32 (the diagonal
// left for k_set_diag) and this rank's share of the row's absolute sum.
__global__ void k_generate(float *a, long lda, long n, long localCols, int nb, int ranks, int rank, uint64_t seed,
                           double *rowPart) {
  const long i = blockIdx.x * static_cast<long>(blockDim.x) + threadIdx.x;
  if (i >= n) return;
  double s = 0;
  for (long lc = 0; lc < localCols; ++lc) {
    const long j = globalCol(lc, nb, ranks, rank);
    if (j == i) {
      a[lc * lda + i] = 0.0f;
      continue;
    }
    const double v = hplmxp::uniformAt(seed, static_cast<uint64_t>(i), static_cast<uint64_t>(j));
    a[lc * lda + i] = static_cast<float>(v);
    s += fabs(v);
  }
  rowPart[i] = s;
}

__global__ void k_set_diag(float *a, long lda, long localCols, int nb, int ranks, int rank, const double *diag) {
  const long lc = blockIdx.x * static_cast<long>(blockDim.x) + threadIdx.x;
  if (lc >= localCols) return;
  const long j = globalCol(lc, nb, ranks, rank);
  a[lc * lda + j] = static_cast<float>(diag[j]);
}

// One thread per row: this rank's columns of A (regenerated in FP64) times its
// part of x. The FP32 copy is never used here — it holds the factors.
__global__ void k_matvec(double *out, long n, long localCols, int nb, int ranks, int rank, uint64_t seed,
                         const double *diag, const double *xloc) {
  const long i = blockIdx.x * static_cast<long>(blockDim.x) + threadIdx.x;
  if (i >= n) return;
  double s = 0;
  for (long lc = 0; lc < localCols; ++lc) {
    const long j = globalCol(lc, nb, ranks, rank);
    const double v = (j == i) ? diag[i] : hplmxp::uniformAt(seed, static_cast<uint64_t>(i), static_cast<uint64_t>(j));
    s += v * xloc[lc];
  }
  out[i] = s;
}

// ── kernels: the panel (FP32) ────────────────────────────────────────────────

// One block: the pivot of column j (largest magnitude in rows j..m-1, the
// lowest index on a tie), then the swap of rows j and the pivot across the
// panel's nb columns. One block, so the swap cannot race the search.
__global__ void k_pivot_swap(float *p, long ld, long m, int nb, int j, int *piv) {
  __shared__ float sv[1024];
  __shared__ long si[1024];
  const int t = threadIdx.x;
  const float *col = p + static_cast<long>(j) * ld;
  float best = -1.0f;
  long bi = j;
  for (long i = j + t; i < m; i += blockDim.x) {
    const float v = fabsf(col[i]);
    if (v > best) {
      best = v;
      bi = i;
    }
  }
  sv[t] = best;
  si[t] = bi;
  __syncthreads();
  for (int s = blockDim.x / 2; s > 0; s >>= 1) {
    if (t < s) {
      const float ov = sv[t + s];
      const long oi = si[t + s];
      if (ov > sv[t] || (ov == sv[t] && oi < si[t])) {
        sv[t] = ov;
        si[t] = oi;
      }
    }
    __syncthreads();
  }
  const long pr = si[0];
  if (t == 0) piv[j] = static_cast<int>(pr);
  if (pr != j) {
    for (int c = t; c < nb; c += blockDim.x) {
      const float tmp = p[static_cast<long>(c) * ld + j];
      p[static_cast<long>(c) * ld + j] = p[static_cast<long>(c) * ld + pr];
      p[static_cast<long>(c) * ld + pr] = tmp;
    }
  }
}

// One thread per row below j: the multiplier, and the rank-1 update of the
// inner block's remaining columns. Row j is only read.
__global__ void k_scale_rank1(float *p, long ld, long m, int j, int je) {
  const long i = j + 1 + blockIdx.x * static_cast<long>(blockDim.x) + threadIdx.x;
  if (i >= m) return;
  const float d = p[static_cast<long>(j) * ld + j];
  const float l = p[static_cast<long>(j) * ld + i] / d;
  p[static_cast<long>(j) * ld + i] = l;
  for (int c = j + 1; c < je; ++c) p[static_cast<long>(c) * ld + i] -= l * p[static_cast<long>(c) * ld + j];
}

// One thread per column: B(IB x ncols) = L^-1 B for L unit lower (IB x IB).
template <int IB>
__global__ void k_trsm_small(const float *l, long ldl, float *b, long ldb, long ncols) {
  const long c = blockIdx.x * static_cast<long>(blockDim.x) + threadIdx.x;
  if (c >= ncols) return;
  float *col = b + c * ldb;
  float x[IB];
#pragma unroll
  for (int i = 0; i < IB; ++i) x[i] = col[i];
#pragma unroll
  for (int i = 0; i < IB; ++i) {
#pragma unroll
    for (int k = 0; k < i; ++k) x[i] -= l[static_cast<long>(k) * ldl + i] * x[k];
  }
#pragma unroll
  for (int i = 0; i < IB; ++i) col[i] = x[i];
}

// ── kernels: the step's data movement ────────────────────────────────────────

__global__ void k_copy_block(const float *p, long ld, int nb, float *out) {
  const long idx = blockIdx.x * static_cast<long>(blockDim.x) + threadIdx.x;
  if (idx >= static_cast<long>(nb) * nb) return;
  const long c = idx / nb, r = idx % nb;
  out[idx] = p[c * ld + r];
}

// L21 rounded to 16 bits, ROW-major (mb x nb): the GEMM's B operand read as
// column-major nb x mb (see lowGemmSub).
template <typename LowT>
__global__ void k_round_l21(const float *p, long ld, long mb, int nb, LowT *out) {
  const long idx = blockIdx.x * static_cast<long>(blockDim.x) + threadIdx.x;
  if (idx >= mb * nb) return;
  const long i = idx / nb, c = idx % nb;
  out[idx] = LowT(p[c * ld + nb + i]);
}

// U12 rounded to 16 bits, column-major (nb x nt, ld nb): the GEMM's A operand
// read as row-major nt x nb.
template <typename LowT>
__global__ void k_round_u12(const float *a12, long ld, int nb, long nt, LowT *out) {
  const long idx = blockIdx.x * static_cast<long>(blockDim.x) + threadIdx.x;
  if (idx >= static_cast<long>(nb) * nt) return;
  const long c = idx / nb, r = idx % nb;
  out[idx] = LowT(a12[c * ld + r]);
}

// One thread per local column: the step's nb row swaps, in order. The
// owner's panel columns are skipped; the panel swapped its own rows.
__global__ void k_laswp(float *a, long lda, long localCols, long skipBegin, long skipEnd, long r0, int nb,
                        const int *piv) {
  const long c = blockIdx.x * static_cast<long>(blockDim.x) + threadIdx.x;
  if (c >= localCols || (c >= skipBegin && c < skipEnd)) return;
  float *col = a + c * lda + r0;
  for (int j = 0; j < nb; ++j) {
    const int p = piv[j];
    if (p != j) {
      const float t = col[j];
      col[j] = col[p];
      col[p] = t;
    }
  }
}

// ── kernels: the triangular solves ───────────────────────────────────────────

// One block of nb threads: x = L^-1 x for the unit-lower diagonal block.
__global__ void k_trsv_lower_unit(const float *l, long ld, float *x, int nb) {
  extern __shared__ float s[];
  const int t = threadIdx.x;
  s[t] = x[t];
  __syncthreads();
  for (int j = 0; j < nb; ++j) {
    if (t > j) s[t] -= l[static_cast<long>(j) * ld + t] * s[j];
    __syncthreads();
  }
  x[t] = s[t];
}

// One block of nb threads: x = U^-1 x for the upper diagonal block.
__global__ void k_trsv_upper(const float *u, long ld, float *x, int nb) {
  extern __shared__ float s[];
  const int t = threadIdx.x;
  s[t] = x[t];
  __syncthreads();
  for (int j = nb - 1; j >= 0; --j) {
    if (t == j) s[j] = s[j] / u[static_cast<long>(j) * ld + j];
    __syncthreads();
    if (t < j) s[t] -= u[static_cast<long>(j) * ld + t] * s[j];
    __syncthreads();
  }
  x[t] = s[t];
}

// One thread per row: acc += A(rows x nb) · seg, a column block's contribution.
__global__ void k_gemv_acc(float *acc, const float *a, long lda, long rows, int nb, const float *seg) {
  const long i = blockIdx.x * static_cast<long>(blockDim.x) + threadIdx.x;
  if (i >= rows) return;
  float s = 0.0f;
  for (int c = 0; c < nb; ++c) s += a[static_cast<long>(c) * lda + i] * seg[c];
  acc[i] += s;
}

__global__ void k_probe(int *out) {
  if (out != nullptr) *out = 1;
}

// ── the GEMMs (CUTLASS) ──────────────────────────────────────────────────────

// FP32 SIMT, all column-major: the panel's inner update and the blocked TRSM.
using SimtGemm = cutlass::gemm::device::Gemm<float, cutlass::layout::ColumnMajor, float, cutlass::layout::ColumnMajor,
                                             float, cutlass::layout::ColumnMajor>;

// C(m x n) -= A(m x k) · B(k x n).
void sgemmSub(long m, long n, long k, const float *a, long lda, const float *b, long ldb, float *c, long ldc) {
  if (m <= 0 || n <= 0 || k <= 0) return;
  SimtGemm gemm;
  SimtGemm::Arguments args({static_cast<int>(m), static_cast<int>(n), static_cast<int>(k)}, {a, lda}, {b, ldb},
                           {c, ldc}, {c, ldc}, {-1.0f, 1.0f});
  const cutlass::Status st = gemm(args);
  if (st != cutlass::Status::kSuccess) die("CUTLASS SIMT GEMM (%ld x %ld x %ld): %s", m, n, k, cutlassGetStatusString(st));
  CKLAUNCH();
}

// The trailing update: FP16/BF16 operands on the tensor cores (mma.sync, the
// Sm80 instruction path every target from sm_80 to sm_120 executes), FP32
// accumulation and FP32 C. The tile shapes are gemm-sweep's bf16 cell, which
// stay inside the ~99 KB of shared memory the SM12x consumer parts have.
template <typename LowT>
using TensorGemm =
    cutlass::gemm::device::Gemm<LowT, cutlass::layout::RowMajor, LowT, cutlass::layout::ColumnMajor, float,
                                cutlass::layout::RowMajor, float, cutlass::arch::OpClassTensorOp, cutlass::arch::Sm80,
                                cutlass::gemm::GemmShape<128, 128, 32>, cutlass::gemm::GemmShape<64, 64, 32>,
                                cutlass::gemm::GemmShape<16, 8, 16>>;

// A22 -= L21 · U12, computed as its transpose so every operand is in the
// layout it already has: with A22 column-major (ld lda), A22^T is row-major
// nt x mb at the same address, and A22^T -= U12^T · L21^T, where U12^T is
// row-major nt x nb (U12 column-major, ld nb) and L21^T is column-major
// nb x mb (L21 row-major, ld nb).
template <typename LowT>
void lowGemmSub(long nt, long mb, int nb, const LowT *u12, const LowT *l21, float *a22, long lda) {
  using G = TensorGemm<LowT>;
  typename G::Arguments args({static_cast<int>(nt), static_cast<int>(mb), nb}, {u12, static_cast<long>(nb)},
                             {l21, static_cast<long>(nb)}, {a22, lda}, {a22, lda}, {-1.0f, 1.0f});
  if (G::can_implement(args) != cutlass::Status::kSuccess) {
    die("CUTLASS tensor-core GEMM refused a %ld x %ld x %d problem", nt, mb, nb);
  }
  G gemm;
  const cutlass::Status st = gemm(args);
  if (st != cutlass::Status::kSuccess) die("CUTLASS tensor-core GEMM: %s", cutlassGetStatusString(st));
  CKLAUNCH();
}

// ── host: the panel and the blocked TRSM (hplmxp::panelFactor / trsmLowerUnit) ─

void panelFactor(float *p, long ld, long m, int nb, int *dPiv) {
  for (int jb = 0; jb < nb; jb += kIB) {
    const int je = jb + kIB;
    for (int j = jb; j < je; ++j) {
      k_pivot_swap<<<1, 1024>>>(p, ld, m, nb, j, dPiv);
      const long below = m - j - 1;
      if (below > 0) k_scale_rank1<<<blocksFor(below, 256), 256>>>(p, ld, m, j, je);
    }
    CKLAUNCH();
    if (je < nb) {
      k_trsm_small<kIB><<<blocksFor(nb - je, 128), 128>>>(p + static_cast<long>(jb) * ld + jb, ld,
                                                           p + static_cast<long>(je) * ld + jb, ld, nb - je);
      CKLAUNCH();
      sgemmSub(m - je, nb - je, kIB, p + static_cast<long>(jb) * ld + je, ld, p + static_cast<long>(je) * ld + jb, ld,
               p + static_cast<long>(je) * ld + je, ld);
    }
  }
}

void trsmLowerUnit(const float *l11, long ldl, float *b, long ldb, int nb, long ncols) {
  for (int jb = 0; jb < nb; jb += kIB) {
    k_trsm_small<kIB><<<blocksFor(ncols, 128), 128>>>(l11 + static_cast<long>(jb) * ldl + jb, ldl, b + jb, ldb, ncols);
    CKLAUNCH();
    if (jb + kIB < nb) {
      sgemmSub(nb - jb - kIB, ncols, kIB, l11 + static_cast<long>(jb) * ldl + jb + kIB, ldl, b + jb, ldb, b + jb + kIB,
               ldb);
    }
  }
}

// ── host: the solver's state ─────────────────────────────────────────────────

void bcastBytes(void *buf, size_t bytes, int root) {
  char *p = static_cast<char *>(buf);
  while (bytes > 0) {
    const int chunk = static_cast<int>(std::min<size_t>(bytes, size_t(1) << 30));
    MPI_Bcast(p, chunk, MPI_BYTE, root, MPI_COMM_WORLD);
    p += chunk;
    bytes -= static_cast<size_t>(chunk);
  }
}

template <typename T>
T *deviceAlloc(size_t count, const char *what) {
  if (count == 0) count = 1;
  void *p = nullptr;
  const cudaError_t e = cudaMalloc(&p, count * sizeof(T));
  if (e != cudaSuccess) {
    die("cannot allocate %zu bytes of device memory for %s: %s — set HPL_MXP_N smaller", count * sizeof(T), what,
        cudaGetErrorString(e));
  }
  return static_cast<T *>(p);
}

template <typename T>
T *hostAlloc(size_t count, const char *what) {
  if (count == 0) count = 1;
  void *p = nullptr;
  const cudaError_t e = cudaMallocHost(&p, count * sizeof(T));
  if (e != cudaSuccess) die("cannot allocate %zu bytes of pinned host memory for %s: %s", count * sizeof(T), what, cudaGetErrorString(e));
  return static_cast<T *>(p);
}

struct Solver {
  hplmxp::Layout L;
  hplmxp::Low low = hplmxp::Low::FP16;
  uint64_t seed = 0;
  long n = 0, lda = 0, localCols = 0;
  int nb = 0, rank = 0, ranks = 1;

  float *dA = nullptr;       // this rank's columns, FP32, then the factors
  double *dDiag = nullptr;   // A's diagonal (every row)
  double *dVecN = nullptr;   // scratch: row sums, then A·x
  double *dXloc = nullptr;   // this rank's part of x
  int *dPiv = nullptr;       // the step's panel-relative pivots
  float *dL11 = nullptr;     // the step's L11, packed nb x nb
  void *dLh = nullptr;       // the step's L21, 16-bit
  void *dUh = nullptr;       // this rank's U12, 16-bit
  float *dAcc = nullptr;     // the solve's fan-in accumulator
  float *dSeg = nullptr;     // one diagonal block's right-hand side

  int *hPiv = nullptr;
  float *hL11 = nullptr;
  void *hLh = nullptr;

  std::vector<double> diag, b;
  std::vector<long> gpiv;
  double aNorm = 0, bNorm = 0;
};

void allocate(Solver &s) {
  const size_t lowBytes = 2;  // half_t and bfloat16_t are both two bytes
  s.dA = deviceAlloc<float>(static_cast<size_t>(s.lda) * s.localCols, "A");
  s.dDiag = deviceAlloc<double>(s.n, "the diagonal");
  s.dVecN = deviceAlloc<double>(s.n, "A·x");
  s.dXloc = deviceAlloc<double>(s.localCols, "x");
  s.dPiv = deviceAlloc<int>(s.nb, "pivots");
  s.dL11 = deviceAlloc<float>(static_cast<size_t>(s.nb) * s.nb, "L11");
  s.dLh = deviceAlloc<char>(static_cast<size_t>(s.n) * s.nb * lowBytes, "L21");
  s.dUh = deviceAlloc<char>(static_cast<size_t>(s.nb) * s.localCols * lowBytes, "U12");
  s.dAcc = deviceAlloc<float>(s.n, "the solve accumulator");
  s.dSeg = deviceAlloc<float>(s.nb, "a diagonal block");
  s.hPiv = hostAlloc<int>(s.nb, "pivots");
  s.hL11 = hostAlloc<float>(static_cast<size_t>(s.nb) * s.nb, "L11");
  s.hLh = hostAlloc<char>(static_cast<size_t>(s.n) * s.nb * lowBytes, "L21");
}

void release(Solver &s) {
  cudaFree(s.dA);
  cudaFree(s.dDiag);
  cudaFree(s.dVecN);
  cudaFree(s.dXloc);
  cudaFree(s.dPiv);
  cudaFree(s.dL11);
  cudaFree(s.dLh);
  cudaFree(s.dUh);
  cudaFree(s.dAcc);
  cudaFree(s.dSeg);
  cudaFreeHost(s.hPiv);
  cudaFreeHost(s.hL11);
  cudaFreeHost(s.hLh);
}

// generate builds this rank's FP32 columns of A and every rank's copy of the
// diagonal (an all-reduce of the row sums), b, and the norms.
void generate(Solver &s) {
  if (s.localCols > 0 || s.n > 0) {
    k_generate<<<blocksFor(s.n, 256), 256>>>(s.dA, s.lda, s.n, s.localCols, s.nb, s.ranks, s.rank, s.seed, s.dVecN);
    CKLAUNCH();
  }
  s.diag.assign(s.n, 0.0);
  CK(cudaMemcpy(s.diag.data(), s.dVecN, s.n * sizeof(double), cudaMemcpyDeviceToHost));
  if (s.ranks > 1) {
    MPI_Allreduce(MPI_IN_PLACE, s.diag.data(), static_cast<int>(s.n), MPI_DOUBLE, MPI_SUM, MPI_COMM_WORLD);
  }
  CK(cudaMemcpy(s.dDiag, s.diag.data(), s.n * sizeof(double), cudaMemcpyHostToDevice));
  if (s.localCols > 0) {
    k_set_diag<<<blocksFor(s.localCols, 256), 256>>>(s.dA, s.lda, s.localCols, s.nb, s.ranks, s.rank, s.dDiag);
    CKLAUNCH();
  }
  s.b.assign(s.n, 0.0);
  s.aNorm = s.bNorm = 0;
  for (long i = 0; i < s.n; ++i) {
    s.b[i] = hplmxp::rhsAt(s.seed, static_cast<uint64_t>(i));
    s.aNorm = hplmxp::absMax(s.aNorm, 2.0 * s.diag[i]);
    s.bNorm = hplmxp::absMax(s.bNorm, s.b[i]);
  }
  CK(cudaDeviceSynchronize());
}

// factor is hplmxp::factor, distributed (see the file comment).
template <typename LowT>
void factor(Solver &s) {
  LowT *dLh = static_cast<LowT *>(s.dLh);
  LowT *dUh = static_cast<LowT *>(s.dUh);
  const long blocks = s.L.blocks();
  s.gpiv.assign(s.n, 0);
  for (long k = 0; k < blocks; ++k) {
    const int owner = s.L.ownerOf(k);
    const long r0 = k * s.nb, m = s.n - r0, mb = m - s.nb;
    long lc0 = -1;
    if (s.rank == owner) {
      lc0 = s.L.localIndexOf(k) * s.nb;
      float *p = s.dA + lc0 * s.lda + r0;
      panelFactor(p, s.lda, m, s.nb, s.dPiv);
      k_copy_block<<<blocksFor(static_cast<long>(s.nb) * s.nb, 256), 256>>>(p, s.lda, s.nb, s.dL11);
      CKLAUNCH();
      if (mb > 0) {
        k_round_l21<LowT><<<blocksFor(mb * s.nb, 256), 256>>>(p, s.lda, mb, s.nb, dLh);
        CKLAUNCH();
      }
      CK(cudaMemcpy(s.hPiv, s.dPiv, s.nb * sizeof(int), cudaMemcpyDeviceToHost));
      if (s.ranks > 1) {
        CK(cudaMemcpy(s.hL11, s.dL11, static_cast<size_t>(s.nb) * s.nb * sizeof(float), cudaMemcpyDeviceToHost));
        if (mb > 0) CK(cudaMemcpy(s.hLh, dLh, static_cast<size_t>(mb) * s.nb * sizeof(LowT), cudaMemcpyDeviceToHost));
      }
    } else {
      // The previous step's copies out of these host buffers have to be done
      // before the broadcast overwrites them.
      CK(cudaDeviceSynchronize());
    }
    if (s.ranks > 1) {
      MPI_Bcast(s.hPiv, s.nb, MPI_INT, owner, MPI_COMM_WORLD);
      bcastBytes(s.hL11, static_cast<size_t>(s.nb) * s.nb * sizeof(float), owner);
      if (mb > 0) bcastBytes(s.hLh, static_cast<size_t>(mb) * s.nb * sizeof(LowT), owner);
      if (s.rank != owner) {
        CK(cudaMemcpy(s.dPiv, s.hPiv, s.nb * sizeof(int), cudaMemcpyHostToDevice));
        CK(cudaMemcpy(s.dL11, s.hL11, static_cast<size_t>(s.nb) * s.nb * sizeof(float), cudaMemcpyHostToDevice));
        if (mb > 0) CK(cudaMemcpy(dLh, s.hLh, static_cast<size_t>(mb) * s.nb * sizeof(LowT), cudaMemcpyHostToDevice));
      }
    }
    for (int j = 0; j < s.nb; ++j) s.gpiv[r0 + j] = r0 + s.hPiv[j];

    if (s.localCols > 0) {
      k_laswp<<<blocksFor(s.localCols, 128), 128>>>(s.dA, s.lda, s.localCols, lc0, lc0 < 0 ? -1 : lc0 + s.nb, r0, s.nb,
                                                     s.dPiv);
      CKLAUNCH();
    }

    const long lt = s.L.localBlocksThrough(k) * s.nb, nt = s.localCols - lt;
    if (nt <= 0) continue;
    float *a12 = s.dA + lt * s.lda + r0;
    trsmLowerUnit(s.dL11, s.nb, a12, s.lda, s.nb, nt);
    if (mb <= 0) continue;
    k_round_u12<LowT><<<blocksFor(static_cast<long>(s.nb) * nt, 256), 256>>>(a12, s.lda, s.nb, nt, dUh);
    CKLAUNCH();
    lowGemmSub<LowT>(nt, mb, s.nb, dUh, dLh, s.dA + lt * s.lda + r0 + s.nb, s.lda);
  }
  CK(cudaDeviceSynchronize());
}

// reduceToOwner sums every rank's partial block onto the owner's.
void reduceToOwner(Solver &s, const std::vector<float> &part, std::vector<float> &sum, int owner) {
  if (s.ranks == 1) {
    sum = part;
    return;
  }
  MPI_Reduce(part.data(), sum.data(), s.nb, MPI_FLOAT, MPI_SUM, owner, MPI_COMM_WORLD);
}

// luSolve is hplmxp::solve, distributed: x (this rank's blocks, FP64) for r.
void luSolve(Solver &s, const std::vector<double> &rIn, std::vector<double> &xloc) {
  std::vector<double> r = rIn;
  for (long i = 0; i < s.n; ++i) std::swap(r[i], r[s.gpiv[i]]);
  std::vector<float> rf(r.begin(), r.end()), y(s.n, 0.0f), part(s.nb), sum(s.nb), seg(s.nb);
  xloc.assign(s.localCols, 0.0);
  const long blocks = s.L.blocks();
  const size_t segBytes = s.nb * sizeof(float);

  CK(cudaMemset(s.dAcc, 0, s.n * sizeof(float)));
  for (long k = 0; k < blocks; ++k) {
    const int owner = s.L.ownerOf(k);
    const long r0 = k * s.nb, mb = s.n - r0 - s.nb;
    CK(cudaMemcpy(part.data(), s.dAcc + r0, segBytes, cudaMemcpyDeviceToHost));
    reduceToOwner(s, part, sum, owner);
    if (s.rank != owner) continue;
    const long lc0 = s.L.localIndexOf(k) * s.nb;
    for (int i = 0; i < s.nb; ++i) seg[i] = rf[r0 + i] - sum[i];
    CK(cudaMemcpy(s.dSeg, seg.data(), segBytes, cudaMemcpyHostToDevice));
    const float *blk = s.dA + lc0 * s.lda + r0;
    k_trsv_lower_unit<<<1, s.nb, segBytes>>>(blk, s.lda, s.dSeg, s.nb);
    CKLAUNCH();
    if (mb > 0) {
      k_gemv_acc<<<blocksFor(mb, 256), 256>>>(s.dAcc + r0 + s.nb, blk + s.nb, s.lda, mb, s.nb, s.dSeg);
      CKLAUNCH();
    }
    CK(cudaMemcpy(y.data() + r0, s.dSeg, segBytes, cudaMemcpyDeviceToHost));
  }

  CK(cudaMemset(s.dAcc, 0, s.n * sizeof(float)));
  for (long k = blocks - 1; k >= 0; --k) {
    const int owner = s.L.ownerOf(k);
    const long r0 = k * s.nb;
    CK(cudaMemcpy(part.data(), s.dAcc + r0, segBytes, cudaMemcpyDeviceToHost));
    reduceToOwner(s, part, sum, owner);
    if (s.rank != owner) continue;
    const long lc0 = s.L.localIndexOf(k) * s.nb;
    for (int i = 0; i < s.nb; ++i) seg[i] = y[r0 + i] - sum[i];
    CK(cudaMemcpy(s.dSeg, seg.data(), segBytes, cudaMemcpyHostToDevice));
    k_trsv_upper<<<1, s.nb, segBytes>>>(s.dA + lc0 * s.lda + r0, s.lda, s.dSeg, s.nb);
    CKLAUNCH();
    if (r0 > 0) {
      k_gemv_acc<<<blocksFor(r0, 256), 256>>>(s.dAcc, s.dA + lc0 * s.lda, s.lda, r0, s.nb, s.dSeg);
      CKLAUNCH();
    }
    CK(cudaMemcpy(seg.data(), s.dSeg, segBytes, cudaMemcpyDeviceToHost));
    for (int i = 0; i < s.nb; ++i) xloc[lc0 + i] = seg[i];
  }
}

// residual is hplmxp::residualOf, distributed: every rank's columns times its
// part of x, summed across ranks. Returns the scaled residual (identical on
// every rank) and leaves b - A·x in r.
double residual(Solver &s, const std::vector<double> &xloc, std::vector<double> &r) {
  std::vector<double> ax(s.n, 0.0);
  if (s.localCols > 0) {
    CK(cudaMemcpy(s.dXloc, xloc.data(), s.localCols * sizeof(double), cudaMemcpyHostToDevice));
    k_matvec<<<blocksFor(s.n, 128), 128>>>(s.dVecN, s.n, s.localCols, s.nb, s.ranks, s.rank, s.seed, s.dDiag, s.dXloc);
    CKLAUNCH();
    CK(cudaMemcpy(ax.data(), s.dVecN, s.n * sizeof(double), cudaMemcpyDeviceToHost));
  }
  if (s.ranks > 1) MPI_Allreduce(MPI_IN_PLACE, ax.data(), static_cast<int>(s.n), MPI_DOUBLE, MPI_SUM, MPI_COMM_WORLD);

  // ||x||: MPI_MAX may drop a NaN the way std::max does, so whether any rank
  // holds one travels separately.
  double local = 0;
  for (double v : xloc) local = hplmxp::absMax(local, v);
  double pair[2] = {std::isnan(local) ? 0.0 : local, std::isnan(local) ? 1.0 : 0.0};
  if (s.ranks > 1) MPI_Allreduce(MPI_IN_PLACE, pair, 2, MPI_DOUBLE, MPI_MAX, MPI_COMM_WORLD);
  const double xNorm = pair[1] > 0 ? NAN : pair[0];

  r.assign(s.n, 0.0);
  double rNorm = 0;
  for (long i = 0; i < s.n; ++i) {
    r[i] = s.b[i] - ax[i];
    rNorm = hplmxp::absMax(rNorm, r[i]);
  }
  return hplmxp::scaledResidual(rNorm, s.aNorm, xNorm, s.bNorm, s.n);
}

// ── solve mode ───────────────────────────────────────────────────────────────

struct SolveOpts {
  long n = 0;
  int nb = 512;
  hplmxp::Low low = hplmxp::Low::FP16;
  double threshold = 16.0;
  uint64_t seed = 1;
  hplmxp::IrPolicy policy;
};

bool parseSolveOpts(int argc, char **argv, SolveOpts *o, std::string *err) {
  for (int i = 2; i < argc; ++i) {
    const std::string a = argv[i];
    if (i + 1 >= argc) {
      *err = "flag " + a + " has no value";
      return false;
    }
    const char *v = argv[++i];
    char *end = nullptr;
    if (a == "--n") {
      o->n = std::strtol(v, &end, 10);
    } else if (a == "--nb") {
      o->nb = static_cast<int>(std::strtol(v, &end, 10));
    } else if (a == "--precision") {
      if (!hplmxp::parseLow(v, &o->low)) {
        *err = std::string("unknown precision ") + v + " (fp16 or bf16)";
        return false;
      }
      continue;
    } else if (a == "--threshold") {
      o->threshold = std::strtod(v, &end);
    } else if (a == "--seed") {
      o->seed = std::strtoull(v, &end, 10);
    } else if (a == "--max-corrections") {
      o->policy.maxCorrections = static_cast<int>(std::strtol(v, &end, 10));
    } else {
      *err = "unknown flag " + a;
      return false;
    }
    if (end == nullptr || *end != '\0') {
      *err = "flag " + a + " has a malformed value " + v;
      return false;
    }
  }
  if (o->n <= 0) {
    *err = "--n is required";
    return false;
  }
  if (!(o->threshold > 0)) {
    *err = "--threshold must be positive";
    return false;
  }
  return true;
}

int runSolve(int argc, char **argv) {
  MPI_Init(&argc, &argv);
  SolveOpts o;
  std::string err;
  if (!parseSolveOpts(argc, argv, &o, &err)) die("%s", err.c_str());

  Solver s;
  MPI_Comm_rank(MPI_COMM_WORLD, &s.rank);
  MPI_Comm_size(MPI_COMM_WORLD, &s.ranks);
  MPI_Comm local;
  MPI_Comm_split_type(MPI_COMM_WORLD, MPI_COMM_TYPE_SHARED, s.rank, MPI_INFO_NULL, &local);
  int lrank = 0, lsize = 1;
  MPI_Comm_rank(local, &lrank);
  MPI_Comm_size(local, &lsize);

  int visible = 0;
  CK(cudaGetDeviceCount(&visible));
  if (lsize > visible) die("%d ranks share this node but it shows %d device(s)", lsize, visible);
  CK(cudaSetDevice(lrank));
  cudaDeviceProp prop;
  CK(cudaGetDeviceProperties(&prop, lrank));
  char host[256] = {0};
  gethostname(host, sizeof(host) - 1);
  std::fprintf(stderr, "[hpl-mxp] rank %d/%d on %s device %d: %s (CC %d.%d, %04x:%02x:%02x.0)\n", s.rank, s.ranks, host,
               lrank, prop.name, prop.major, prop.minor, prop.pciDomainID, prop.pciBusID, prop.pciDeviceID);

  const std::string bad = hplmxp::layoutProblem(o.n, o.nb, s.ranks);
  if (!bad.empty()) die("N=%ld NB=%d over %d rank(s): %s", o.n, o.nb, s.ranks, bad.c_str());

  s.n = o.n;
  s.nb = o.nb;
  s.lda = o.n;
  s.low = o.low;
  s.seed = o.seed;
  s.L = hplmxp::Layout{o.n, o.nb, s.ranks, s.rank};
  s.localCols = s.L.localBlocks() * o.nb;

  allocate(s);
  generate(s);

  MPI_Barrier(MPI_COMM_WORLD);
  const double t0 = MPI_Wtime();
  if (s.low == hplmxp::Low::BF16) {
    factor<cutlass::bfloat16_t>(s);
  } else {
    factor<cutlass::half_t>(s);
  }

  std::vector<double> xloc, d, r;
  luSolve(s, s.b, xloc);
  int corrections = 0;
  double resid = NAN, prev = NAN;
  hplmxp::IrState state = hplmxp::IrState::Continue;
  for (;;) {
    resid = residual(s, xloc, r);
    // Rank 0 decides and every rank follows, so no rank can loop on a
    // residual that differed from rank 0's in its last bit.
    int st = static_cast<int>(hplmxp::irNext(corrections, resid, prev, o.policy));
    MPI_Bcast(&st, 1, MPI_INT, 0, MPI_COMM_WORLD);
    state = static_cast<hplmxp::IrState>(st);
    if (state != hplmxp::IrState::Continue) break;
    luSolve(s, r, d);
    for (long i = 0; i < s.localCols; ++i) xloc[i] += d[i];
    ++corrections;
    prev = resid;
  }
  double elapsed = MPI_Wtime() - t0;
  MPI_Allreduce(MPI_IN_PLACE, &elapsed, 1, MPI_DOUBLE, MPI_MAX, MPI_COMM_WORLD);

  if (s.rank == 0) {
    hplmxp::SolveReport rep;
    rep.n = s.n;
    rep.nb = s.nb;
    rep.ranks = s.ranks;
    rep.low = s.low;
    rep.seconds = elapsed;
    rep.gflops = elapsed > 0 ? hplmxp::hplFlops(s.n) / elapsed / 1e9 : 0;
    rep.residual = resid;
    rep.threshold = o.threshold;
    rep.corrections = corrections;
    rep.state = state;
    char line[512];
    hplmxp::formatSolveLine(line, sizeof(line), rep);
    std::printf("%s\n", line);
    std::fflush(stdout);
  }
  release(s);
  MPI_Comm_free(&local);
  MPI_Finalize();
  return 0;
}

// ── probe mode ───────────────────────────────────────────────────────────────

int runProbe() {
  int visible = 0;
  const cudaError_t e = cudaGetDeviceCount(&visible);
  // Only cudaErrorNoDevice means "no device". An insufficient driver on a node
  // whose pod was handed GPUs is a broken node, and a Skip would certify it.
  if (e == cudaErrorNoDevice) {
    visible = 0;
  } else if (e != cudaSuccess) {
    std::printf("probe_error=cudaGetDeviceCount: %s\n", cudaGetErrorString(e));
    return 3;
  }
  std::printf("probe_visible=%d\n", visible);
  const devices::Budget budget = devices::parseBudget(std::getenv("BURNIN_RESOURCE_LIMITS"), devices::nvidiaResources());
  const devices::Plan plan =
      devices::planIteration(visible, budget, devices::parseExpected(std::getenv(devices::kExpectedEnv)));
  // A node known to carry accelerators this pod cannot see is a fault on the
  // node, judged here before anything launches: the wrapper reports it as a
  // Fail, never folded into the Error below.
  if (plan.outcome == devices::Plan::Fail) {
    std::printf("probe_fail=%s\n", plan.message.c_str());
    return 1;
  }
  if (plan.outcome != devices::Plan::Iterate) {
    std::printf("probe_error=%s\n", plan.message.c_str());
    return 3;
  }
  size_t minMem = 0;
  int code = 0;
  for (int d = 0; d < plan.count; ++d) {
    cudaDeviceProp prop;
    cudaError_t pe = cudaGetDeviceProperties(&prop, d);
    if (pe != cudaSuccess) {
      std::printf("probe_error=device %d: cudaGetDeviceProperties: %s\n", d, cudaGetErrorString(pe));
      return 3;
    }
    // Whether this binary carries code the device can run, asked first of
    // the list the image was built with (cuda_arch_gate.h) and then of the
    // loader, before anything is launched: a missing image is the image's
    // fault (exit 3), never a verdict about the part.
    if (const std::string why =
            cudaarch::refusal(cudaarch::kBuiltTargets, prop.major, prop.minor, prop.name, "CUDA_GENCODE");
        !why.empty()) {
      std::printf("probe_error=device %d: %s\n", d, why.c_str());
      code = 3;
      continue;
    }
    cudaFuncAttributes fa;
    pe = cudaSetDevice(d);
    if (pe == cudaSuccess) pe = cudaFuncGetAttributes(&fa, k_probe);
    if (pe != cudaSuccess) {
      std::printf("probe_nokernel=%d.%d %s\n", prop.major, prop.minor, cudaGetErrorString(pe));
      code = 3;
      continue;
    }
    std::printf("probe_device=%d cc=%d.%d mem=%zu bus=%04x:%02x:%02x.0 name=%s\n", d, prop.major, prop.minor,
                prop.totalGlobalMem, prop.pciDomainID, prop.pciBusID, prop.pciDeviceID, prop.name);
    if (minMem == 0 || prop.totalGlobalMem < minMem) minMem = prop.totalGlobalMem;
  }
  std::printf("probe_min_mem_bytes=%zu\n", minMem);
  return code;
}

// ── watch mode ───────────────────────────────────────────────────────────────

std::atomic<bool> gStop{false};

void onSignal(int) { gStop.store(true); }

struct Watched {
  nvmlrt::Device handle = nullptr;
  double peakPowerW = 0;
  bool havePower = false;
  double peakTempC = 0, sumTempC = 0;
  long tempN = 0;
};

int runWatch(int argc, char **argv) {
  long periodMs = 1000, windowS = 0;
  for (int i = 2; i + 1 < argc; i += 2) {
    if (std::strcmp(argv[i], "--period-ms") == 0) periodMs = std::strtol(argv[i + 1], nullptr, 10);
    if (std::strcmp(argv[i], "--window-s") == 0) windowS = std::strtol(argv[i + 1], nullptr, 10);
  }
  if (periodMs < 50) periodMs = 50;
  std::signal(SIGTERM, onSignal);
  std::signal(SIGINT, onSignal);
  // The wrapper ends the window by closing stdin, and a wrapper that dies
  // closes it too, so the watcher can never outlive its reason to exist.
  std::thread([] {
    char buf[256];
    while (read(0, buf, sizeof(buf)) > 0) {
    }
    gStop.store(true);
  }).detach();

  int visible = 0;
  if (cudaGetDeviceCount(&visible) != cudaSuccess) visible = 0;
  const devices::Budget budget = devices::parseBudget(std::getenv("BURNIN_RESOURCE_LIMITS"), devices::nvidiaResources());
  // The probe has already judged the expectation before any solve; the
  // watcher plans with it too so the two cannot disagree about the devices.
  const devices::Plan plan =
      devices::planIteration(visible, budget, devices::parseExpected(std::getenv(devices::kExpectedEnv)));
  if (plan.outcome != devices::Plan::Iterate) {
    std::fprintf(stderr, "[hpl-mxp] watch: %s\n", plan.message.c_str());
    return 3;
  }

  std::vector<devices::DeviceReport> reps(plan.count);
  std::vector<Watched> w(plan.count);
  nvmlrt::Library nvml;
  std::string nvmlErr;
  bool haveNvml = nvml.open(&nvmlErr);
  if (haveNvml && nvml.init() != nvmlrt::kSuccess) {
    nvmlErr = "nvmlInit failed";
    haveNvml = false;
  }
  if (!haveNvml) std::fprintf(stderr, "[hpl-mxp] watch: %s; power and temperature are omitted, not zero\n", nvmlErr.c_str());
  for (int d = 0; d < plan.count; ++d) {
    reps[d].index = d;
    cudaDeviceProp prop;
    if (cudaGetDeviceProperties(&prop, d) == cudaSuccess) {
      reps[d].name = prop.name;
      reps[d].computeCap = std::to_string(prop.major) + "." + std::to_string(prop.minor);
      reps[d].identityRead = true;
    }
    char bus[32] = {0};
    if (cudaDeviceGetPCIBusId(bus, sizeof(bus), d) == cudaSuccess) reps[d].busId = bus;
    // By PCI bus id, never by index: NVML's order and CUDA's need not agree.
    if (haveNvml && nvml.deviceGetHandleByPciBusId != nullptr && !reps[d].busId.empty()) {
      if (nvml.deviceGetHandleByPciBusId(reps[d].busId.c_str(), &w[d].handle) != nvmlrt::kSuccess) w[d].handle = nullptr;
    }
  }

  const auto sampleAll = [&]() {
    for (auto &x : w) {
      if (x.handle == nullptr) continue;
      unsigned v = 0;
      if (nvml.deviceGetPowerUsage != nullptr && nvml.deviceGetPowerUsage(x.handle, &v) == nvmlrt::kSuccess) {
        const double watts = v / 1000.0;
        if (!x.havePower || watts > x.peakPowerW) x.peakPowerW = watts;
        x.havePower = true;
      }
      if (nvml.deviceGetTemperature != nullptr &&
          nvml.deviceGetTemperature(x.handle, nvmlrt::kTemperatureGpu, &v) == nvmlrt::kSuccess) {
        const double c = static_cast<double>(v);
        if (x.tempN == 0 || c > x.peakTempC) x.peakTempC = c;
        x.sumTempC += c;
        ++x.tempN;
      }
    }
  };
  sampleAll();
  while (!gStop.load()) {
    for (long slept = 0; slept < periodMs && !gStop.load(); slept += 50) {
      std::this_thread::sleep_for(std::chrono::milliseconds(50));
    }
    sampleAll();
  }

  for (int d = 0; d < plan.count; ++d) {
    if (w[d].havePower) reps[d].values["power_draw_w"] = w[d].peakPowerW;
    if (w[d].tempN > 0) {
      reps[d].values["gpu_temp_c"] = w[d].peakTempC;
      reps[d].values["mean_temp_under_load_c"] = w[d].sumTempC / static_cast<double>(w[d].tempN);
    }
  }
  const std::vector<devices::FoldRule> rules(std::begin(kDeviceFold), std::end(kDeviceFold));
  const devices::Folded f = devices::fold(reps, rules, "gpu_temp_c");
  for (const auto &kv : f.values) std::printf("%s=%.1f\n", kv.first.c_str(), kv.second);
  devices::printFold(stdout, reps, visible, windowS, devices::Concurrency::All, f, {}, false);
  std::fflush(stdout);
  if (haveNvml) nvml.close();
  return 0;
}

}  // namespace

int main(int argc, char **argv) {
  const std::string mode = argc > 1 ? argv[1] : "";
  if (mode == "probe") return runProbe();
  if (mode == "watch") return runWatch(argc, argv);
  if (mode == "solve") return runSolve(argc, argv);
  std::fprintf(stderr, "usage: %s probe | watch [--period-ms P] [--window-s S] | solve --n N [--nb NB] "
                       "[--precision fp16|bf16] [--threshold T] [--seed S] [--max-corrections K]\n",
               argv[0]);
  return 3;
}
