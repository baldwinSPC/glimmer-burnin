// hplmxp_core.h — the mathematics of the NVIDIA hpl-mxp solver, free of CUDA.
//
// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.
//
// What lives here and why
// -----------------------
// hpl_mxp.cu is an in-house HPL-MxP class solver: a blocked right-looking LU
// with partial pivoting whose panels are factored in FP32 and whose trailing
// update runs as an FP16 (or BF16) tensor-core GEMM accumulating in FP32,
// followed by FP64 iterative refinement and HPL's own scaled-residual check.
// It exists because every HPL-MxP implementation for NVIDIA parts computes
// through cuBLAS/cuSOLVER, which a runner image here may not redistribute
// (README.md).
//
// Everything in that solver that decides an ANSWER — which matrix is solved,
// which rank owns which column, how a rounding to 16 bits behaves, how the
// distributed triangular solves combine partial sums, when refinement stops,
// what the residual is and whether it passes — is in this header, written so
// that a plain C++ compiler builds it. cxxtest/hplmxp_core_test.cc drives it at
// small N with no GPU, under `make test` (runners/cxxtests_test.go). The CPU
// reference factorisation below is the SAME algorithm the GPU runs — the same
// inner blocking, the same pivot rule, the same place the operands are rounded
// to 16 bits — so a test that the reference converges to HPL accuracy is a
// test of the method the image ships, not of a textbook one.
//
// HPLMXP_HD marks the few functions the CUDA kernels call too (the matrix
// generator above all: the FP64 residual regenerates A element by element, and
// a generator that differed between host and device would make every residual
// a comparison against a different matrix).

#ifndef GLIMMER_BURNIN_HPLMXP_CORE_H
#define GLIMMER_BURNIN_HPLMXP_CORE_H

#include <algorithm>
#include <cmath>
#include <cstdint>
#include <cstdio>
#include <cstring>
#include <string>
#include <vector>

#if defined(__CUDACC__)
#define HPLMXP_HD __host__ __device__ __forceinline__
#else
#define HPLMXP_HD inline
#endif

namespace hplmxp {

// ── the matrix ───────────────────────────────────────────────────────────────
//
// A is generated, never stored in FP64: element (i, j) is a pure function of
// (seed, i, j), so any rank can regenerate any part of it for the residual.
// Off-diagonal entries are uniform in [-0.5, 0.5); the diagonal is the row's
// off-diagonal absolute sum, which makes A diagonally dominant and well
// conditioned — the HPL-MxP construction, and the property that lets a
// 16-bit factorisation be refined to FP64 accuracy at all. b is uniform in
// [-0.5, 0.5) from a different stream of the same generator.

// splitmix64's finaliser: a bijection on 64 bits with full avalanche.
HPLMXP_HD uint64_t mix64(uint64_t z) {
  z ^= z >> 30;
  z *= 0xBF58476D1CE4E5B9ULL;
  z ^= z >> 27;
  z *= 0x94D049BB133111EBULL;
  z ^= z >> 31;
  return z;
}

// uniformAt is the off-diagonal generator: a double in [-0.5, 0.5) with 53
// random bits, identical on host and device.
HPLMXP_HD double uniformAt(uint64_t seed, uint64_t i, uint64_t j) {
  const uint64_t h = mix64(seed ^ mix64(i * 0x9E3779B97F4A7C15ULL + 0x632BE59BD9B4E019ULL) ^
                           (j * 0xC2B2AE3D27D4EB4FULL));
  return static_cast<double>(h >> 11) * (1.0 / 9007199254740992.0) - 0.5;
}

// rhsAt is b. A distinct salt keeps it independent of every column of A.
HPLMXP_HD double rhsAt(uint64_t seed, uint64_t i) {
  return uniformAt(seed ^ 0x5DEECE66DULL, i, 0xFFFFFFFFFFFFFFFFULL);
}

// entryAt is A(i, j) given the row's diagonal, which is a row sum and so has
// to be computed (and, across ranks, reduced) before it can be known.
HPLMXP_HD double entryAt(uint64_t seed, uint64_t i, uint64_t j, double diagI) {
  return i == j ? diagI : uniformAt(seed, i, j);
}

// ── the 1D block-cyclic column layout ────────────────────────────────────────
//
// N columns in blocks of NB, block k owned by rank k % ranks and stored as
// that rank's local block k / ranks. A rank holds WHOLE columns, so the panel
// a step factors, and the pivoting inside it, never leave one rank; and the
// columns of L and U a triangular solve needs at step k are all on the owner
// of block k.
struct Layout {
  long n = 0;
  int nb = 0;
  int ranks = 1;
  int rank = 0;

  HPLMXP_HD long blocks() const { return n / nb; }
  HPLMXP_HD int ownerOf(long blk) const { return static_cast<int>(blk % ranks); }
  HPLMXP_HD long localIndexOf(long blk) const { return blk / ranks; }
  HPLMXP_HD long globalBlockOf(long localBlk) const { return localBlk * ranks + rank; }
  HPLMXP_HD long localBlocks() const {
    const long b = blocks();
    return b / ranks + (rank < b % ranks ? 1 : 0);
  }
  // How many of this rank's blocks have a global index <= blk: the first
  // local block of the trailing matrix after step blk.
  HPLMXP_HD long localBlocksThrough(long blk) const { return blk < rank ? 0 : (blk - rank) / ranks + 1; }
};

// layoutProblem says why (n, nb, ranks) cannot be laid out, or "" if it can.
// nb is a multiple of 32 because the panel's inner blocking is 32 and the
// tensor-core GEMM needs 16-bit operands aligned to eight elements; nb is at
// most 1024 because the triangular-solve kernels give a block one thread per
// row of a diagonal block.
inline std::string layoutProblem(long n, int nb, int ranks) {
  if (ranks < 1) return "no ranks";
  if (nb < 64 || nb > 1024 || nb % 32 != 0) return "NB must be a multiple of 32 in [64, 1024]";
  if (n < nb) return "N must be at least NB";
  if (n % nb != 0) return "N must be a multiple of NB";
  return "";
}

// ── 16-bit rounding, for the CPU reference ───────────────────────────────────
//
// The GPU converts with __float2half_rn / __float2bfloat16_rn. These are the
// same IEEE round-to-nearest-even conversions, done in software so the
// reference factorisation loses exactly the precision the tensor-core
// operands lose.
enum class Low { FP32, FP16, BF16 };

inline const char *lowName(Low l) {
  switch (l) {
    case Low::FP32: return "fp32";
    case Low::FP16: return "fp16";
    case Low::BF16: return "bf16";
  }
  return "?";
}

// parseLow accepts the two precisions the image ships. FP32 is the reference's
// exact path and is deliberately not offered to the solver: an FP32 trailing
// update is not an HPL-MxP class load.
inline bool parseLow(const std::string &s, Low *out) {
  if (s == "fp16") { *out = Low::FP16; return true; }
  if (s == "bf16") { *out = Low::BF16; return true; }
  return false;
}

inline float roundToBf16(float x) {
  if (std::isnan(x)) return x;
  uint32_t bits;
  std::memcpy(&bits, &x, sizeof(bits));
  bits += 0x7FFFu + ((bits >> 16) & 1u);
  bits &= 0xFFFF0000u;
  float out;
  std::memcpy(&out, &bits, sizeof(out));
  return out;
}

inline float roundToHalf(float x) {
  if (!std::isfinite(x) || x == 0.0f) return x;
  const double ax = std::fabs(static_cast<double>(x));
  int e = 0;
  std::frexp(ax, &e);  // ax = m * 2^e, m in [0.5, 1): its binade is 2^(e-1)
  // A half has 10 fraction bits in the normal range and a fixed quantum of
  // 2^-24 below it (the subnormals).
  const int exp2 = std::max(e - 1, -14);
  const double q = std::ldexp(1.0, exp2 - 10);
  double r = std::nearbyint(ax / q) * q;  // ties to even under the default mode
  if (r > 65504.0) r = INFINITY;
  return static_cast<float>(x < 0 ? -r : r);
}

inline float roundLow(float x, Low l) {
  switch (l) {
    case Low::FP16: return roundToHalf(x);
    case Low::BF16: return roundToBf16(x);
    case Low::FP32: break;
  }
  return x;
}

// ── the residual ─────────────────────────────────────────────────────────────

// absMax folds |v| into a running infinity norm WITHOUT dropping a NaN:
// std::max(acc, NaN) returns acc, so a NaN anywhere in x or in the residual
// would otherwise vanish from the norm and a solve that computed garbage could
// report a finite, passing residual.
inline double absMax(double acc, double v) {
  if (std::isnan(acc) || std::isnan(v)) return NAN;
  return std::max(acc, std::fabs(v));
}

// HPL's eps is the unit roundoff of IEEE double, 2^-53 (HPL_dlamch's
// HPL_MACH_EPS), not DBL_EPSILON.
inline double hplEps() { return std::ldexp(1.0, -53); }

// scaledResidual is HPL's  ||Ax-b||_oo / (eps * (||A||_oo * ||x||_oo + ||b||_oo) * N).
inline double scaledResidual(double rNorm, double aNorm, double xNorm, double bNorm, long n) {
  return rNorm / (hplEps() * (aNorm * xNorm + bNorm) * static_cast<double>(n));
}

// residualPasses is the verdict. A residual that is not a finite number
// passes nothing: a NaN compares false against every threshold, and the
// solve that produced it computed garbage somewhere in the collective.
inline bool residualPasses(double resid, double threshold) {
  return std::isfinite(resid) && resid < threshold;
}

// hplFlops is the count HPL scores a solve by, refinement included in the
// time and excluded from the count, as HPL-MxP does.
inline double hplFlops(long n) {
  const double d = static_cast<double>(n);
  return 2.0 / 3.0 * d * d * d + 1.5 * d * d;
}

// ── iterative refinement: when to stop ───────────────────────────────────────
//
// Classic refinement: x += LU \ (b - A x), the residual in FP64 from the
// regenerated A. On a diagonally dominant A each correction shrinks the error
// by roughly cond(A) times the factorisation's precision, so a healthy solve
// reaches the FP64 floor in a handful of steps. stopAt is far below HPL's
// threshold of 16, so a pass is never a borderline one; a solve that stops
// improving, or runs out of corrections, is judged on the residual it reached.
struct IrPolicy {
  int maxCorrections = 50;
  double stopAt = 1.0;
  int minBeforeStall = 5;
  double stallRatio = 0.9;
};

enum class IrState { Continue, Converged, Stalled, Exhausted };

inline const char *irStateName(IrState s) {
  switch (s) {
    case IrState::Continue: return "continue";
    case IrState::Converged: return "converged";
    case IrState::Stalled: return "stalled";
    case IrState::Exhausted: return "exhausted";
  }
  return "?";
}

// irNext decides after `corrections` corrections have been applied and the
// residual of the current x is resid (prev: the one before, or NaN).
inline IrState irNext(int corrections, double resid, double prev, const IrPolicy &p) {
  if (!std::isfinite(resid)) return IrState::Stalled;
  if (resid <= p.stopAt) return IrState::Converged;
  if (corrections >= p.maxCorrections) return IrState::Exhausted;
  if (corrections >= p.minBeforeStall && std::isfinite(prev) && resid > p.stallRatio * prev) {
    return IrState::Stalled;
  }
  return IrState::Continue;
}

// ── the report line ──────────────────────────────────────────────────────────
//
// One line per solve, from rank 0, read by the wrapper (report.go). It is
// relayed into the container log behind a prefix, so its '=' never reaches
// pkg/runner as a metric; the wrapper re-emits what it parsed.
struct SolveReport {
  long n = 0;
  int nb = 0;
  int ranks = 0;
  Low low = Low::FP16;
  double seconds = 0;
  double gflops = 0;
  double residual = 0;
  double threshold = 16.0;
  int corrections = 0;
  IrState state = IrState::Continue;
};

inline int formatSolveLine(char *buf, size_t len, const SolveReport &r) {
  return std::snprintf(buf, len,
                       "HPLMXP_SOLVE n=%ld nb=%d ranks=%d precision=%s seconds=%.6f gflops=%.3f "
                       "residual=%.9e threshold=%.4f corrections=%d refinement=%s verdict=%s",
                       r.n, r.nb, r.ranks, lowName(r.low), r.seconds, r.gflops, r.residual,
                       r.threshold, r.corrections, irStateName(r.state),
                       residualPasses(r.residual, r.threshold) ? "PASSED" : "FAILED");
}

// ── the CPU reference: the same algorithm, at small N ────────────────────────
//
// Column-major, lda >= n. These mirror the GPU kernels step for step; each
// names the kernel it stands for.

constexpr int kInnerBlock = 32;  // the panel's inner blocking; hpl_mxp.cu uses the same

// C(m x n) -= A(m x k) * B(k x n), FP32 (the panel's and the TRSM's SIMT GEMM).
inline void gemmSubF32(long m, long n, long k, const float *a, long lda, const float *b, long ldb, float *c,
                       long ldc) {
  for (long col = 0; col < n; ++col) {
    for (long row = 0; row < m; ++row) {
      float acc = 0.0f;
      for (long kk = 0; kk < k; ++kk) acc += a[kk * lda + row] * b[col * ldb + kk];
      c[col * ldc + row] -= acc;
    }
  }
}

// B(rows x ncols) = L^-1 B for L unit lower (rows x rows): k_trsm_small.
inline void trsmSmallLowerUnit(const float *l, long ldl, float *b, long ldb, int rows, long ncols) {
  for (long col = 0; col < ncols; ++col) {
    float *x = b + col * ldb;
    for (int i = 0; i < rows; ++i) {
      for (int kk = 0; kk < i; ++kk) x[i] -= l[kk * ldl + i] * x[kk];
    }
  }
}

// B(nb x ncols) = L11^-1 B, blocked by kInnerBlock: trsmLowerUnit in hpl_mxp.cu.
inline void trsmLowerUnit(const float *l11, long ldl, float *b, long ldb, int nb, long ncols) {
  for (int jb = 0; jb < nb; jb += kInnerBlock) {
    const int ib = std::min(kInnerBlock, nb - jb);
    trsmSmallLowerUnit(l11 + jb * ldl + jb, ldl, b + jb, ldb, ib, ncols);
    if (jb + ib < nb) {
      gemmSubF32(nb - jb - ib, ncols, ib, l11 + jb * ldl + jb + ib, ldl, b + jb, ldb, b + jb + ib, ldb);
    }
  }
}

// panelFactor factors an m x nb panel in place with partial pivoting:
// k_pivot_swap, k_scale_rank1, then the inner block's TRSM and SIMT GEMM.
// piv[j] is the panel-relative row swapped with row j. The pivot is the
// largest magnitude, the LOWEST index on a tie, exactly as the GPU's
// reduction resolves it.
inline void panelFactor(float *p, long ld, long m, int nb, int *piv) {
  for (int jb = 0; jb < nb; jb += kInnerBlock) {
    const int je = std::min(jb + kInnerBlock, nb);
    for (int j = jb; j < je; ++j) {
      long best = j;
      float bestV = std::fabs(p[static_cast<long>(j) * ld + j]);
      for (long i = j + 1; i < m; ++i) {
        const float v = std::fabs(p[static_cast<long>(j) * ld + i]);
        if (v > bestV) {
          bestV = v;
          best = i;
        }
      }
      piv[j] = static_cast<int>(best);
      if (best != j) {
        for (int c = 0; c < nb; ++c) std::swap(p[c * ld + j], p[c * ld + best]);
      }
      const float d = p[static_cast<long>(j) * ld + j];
      for (long i = j + 1; i < m; ++i) {
        const float l = p[static_cast<long>(j) * ld + i] / d;
        p[static_cast<long>(j) * ld + i] = l;
        for (int c = j + 1; c < je; ++c) p[c * ld + i] -= l * p[c * ld + j];
      }
    }
    if (je < nb) {
      trsmSmallLowerUnit(p + jb * ld + jb, ld, p + je * ld + jb, ld, je - jb, nb - je);
      gemmSubF32(m - je, nb - je, je - jb, p + jb * ld + je, ld, p + je * ld + jb, ld, p + je * ld + je, ld);
    }
  }
}

// factor is the whole right-looking LU on one process. Distribution does not
// change it: every operation is column-wise, and a rank's share of a step is
// its own columns of the same update. gpiv[i] is the GLOBAL row swapped with
// row i, applied in increasing i (LAPACK's ipiv, zero-based).
//
// The trailing update is the one place precision is lost on purpose: L21 and
// U12 are rounded to `low` and their product accumulated in FP32, which is
// what an FP16/BF16 tensor-core GEMM with an FP32 accumulator computes (each
// 16-bit product is exact in FP32; only the summation order differs).
inline void factor(float *a, long n, long lda, int nb, Low low, std::vector<long> *gpiv) {
  gpiv->assign(n, 0);
  std::vector<int> piv(nb);
  std::vector<float> l21, u12;
  for (long r0 = 0; r0 < n; r0 += nb) {
    const long m = n - r0;
    float *p = a + r0 * lda + r0;
    panelFactor(p, lda, m, nb, piv.data());
    for (int j = 0; j < nb; ++j) (*gpiv)[r0 + j] = r0 + piv[j];

    // k_laswp: every column but the panel's own.
    for (long c = 0; c < n; ++c) {
      if (c >= r0 && c < r0 + nb) continue;
      for (int j = 0; j < nb; ++j) {
        if (piv[j] != j) std::swap(a[c * lda + r0 + j], a[c * lda + r0 + piv[j]]);
      }
    }

    const long c0 = r0 + nb, nt = n - c0, mb = m - nb;
    if (nt == 0) continue;
    float *a12 = a + c0 * lda + r0;
    trsmLowerUnit(p, lda, a12, lda, nb, nt);
    if (mb == 0) continue;

    // k_round_l21 / k_round_u12, then the low-precision GEMM.
    l21.assign(static_cast<size_t>(mb) * nb, 0.0f);
    u12.assign(static_cast<size_t>(nb) * nt, 0.0f);
    for (int kk = 0; kk < nb; ++kk) {
      for (long i = 0; i < mb; ++i) l21[kk * mb + i] = roundLow(p[kk * lda + nb + i], low);
    }
    for (long c = 0; c < nt; ++c) {
      for (int kk = 0; kk < nb; ++kk) u12[c * nb + kk] = roundLow(a12[c * lda + kk], low);
    }
    gemmSubF32(mb, nt, nb, l21.data(), mb, u12.data(), nb, a + c0 * lda + r0 + nb, lda);
  }
}

// trsvLowerUnit / trsvUpper are k_trsv_lower_unit / k_trsv_upper: the
// diagonal block's solve, column-oriented, in FP32.
inline void trsvLowerUnit(const float *l, long ld, float *x, int nb) {
  for (int j = 0; j < nb; ++j) {
    for (int t = j + 1; t < nb; ++t) x[t] -= l[static_cast<long>(j) * ld + t] * x[j];
  }
}

inline void trsvUpper(const float *u, long ld, float *x, int nb) {
  for (int j = nb - 1; j >= 0; --j) {
    x[j] /= u[static_cast<long>(j) * ld + j];
    for (int t = 0; t < j; ++t) x[t] -= u[static_cast<long>(j) * ld + t] * x[j];
  }
}

// solve applies the factors to r: P r, then L y = P r, then U x = y — with
// the FAN-IN the distributed solver uses. Each rank keeps an accumulator of
// its own blocks' contributions; at step k the partial sums for block k are
// reduced to block k's owner (MPI_Reduce), which solves its diagonal block
// and folds its column of L (or U) into ITS accumulator. `ranks` virtual
// ranks reproduce exactly which rank adds what; the reduction sums them in
// rank order. Returns x (only blocks are written; every block has an owner).
inline std::vector<double> solve(const float *a, long n, long lda, int nb, int ranks,
                                 const std::vector<long> &gpiv, std::vector<double> r) {
  for (long i = 0; i < n; ++i) std::swap(r[i], r[gpiv[i]]);
  std::vector<float> rf(r.begin(), r.end());
  const long blocks = n / nb;
  std::vector<std::vector<float>> acc(ranks, std::vector<float>(n, 0.0f));
  std::vector<float> y(n), seg(nb);

  for (long k = 0; k < blocks; ++k) {
    const int owner = static_cast<int>(k % ranks);
    const long r0 = k * nb;
    for (int i = 0; i < nb; ++i) {
      float sum = 0.0f;
      for (int q = 0; q < ranks; ++q) sum += acc[q][r0 + i];
      seg[i] = rf[r0 + i] - sum;
    }
    const float *blk = a + r0 * lda + r0;
    trsvLowerUnit(blk, lda, seg.data(), nb);
    std::copy(seg.begin(), seg.end(), y.begin() + r0);
    for (long i = r0 + nb; i < n; ++i) {  // k_gemv_acc over L's column block
      float s = 0.0f;
      for (int c = 0; c < nb; ++c) s += a[(r0 + c) * lda + i] * seg[c];
      acc[owner][i] += s;
    }
  }

  for (auto &v : acc) std::fill(v.begin(), v.end(), 0.0f);
  std::vector<double> x(n);
  for (long k = blocks - 1; k >= 0; --k) {
    const int owner = static_cast<int>(k % ranks);
    const long r0 = k * nb;
    for (int i = 0; i < nb; ++i) {
      float sum = 0.0f;
      for (int q = 0; q < ranks; ++q) sum += acc[q][r0 + i];
      seg[i] = y[r0 + i] - sum;
    }
    trsvUpper(a + r0 * lda + r0, lda, seg.data(), nb);
    for (int i = 0; i < nb; ++i) x[r0 + i] = seg[i];
    for (long i = 0; i < r0; ++i) {  // k_gemv_acc over U's column block
      float s = 0.0f;
      for (int c = 0; c < nb; ++c) s += a[(r0 + c) * lda + i] * seg[c];
      acc[owner][i] += s;
    }
  }
  return x;
}

// diagonal returns each row's off-diagonal absolute sum: A's diagonal.
inline std::vector<double> diagonal(uint64_t seed, long n) {
  std::vector<double> d(n, 0.0);
  for (long i = 0; i < n; ++i) {
    for (long j = 0; j < n; ++j) {
      if (j != i) d[i] += std::fabs(uniformAt(seed, i, j));
    }
  }
  return d;
}

// generate fills the FP32 copy of A that the factorisation works on.
inline std::vector<float> generate(uint64_t seed, long n, long lda, const std::vector<double> &diag) {
  std::vector<float> a(static_cast<size_t>(lda) * n, 0.0f);
  for (long j = 0; j < n; ++j) {
    for (long i = 0; i < n; ++i) a[j * lda + i] = static_cast<float>(entryAt(seed, i, j, diag[i]));
  }
  return a;
}

struct Outcome {
  std::vector<double> x;
  double residual = NAN;
  int corrections = 0;
  IrState state = IrState::Continue;
  std::vector<double> history;  // the residual after each correction count
};

// residualOf computes HPL's scaled residual of x against the generated A, in
// FP64. ||A||_oo is 2·max(diag): each row's absolute sum is its off-diagonal
// sum plus a diagonal equal to it.
inline double residualOf(uint64_t seed, long n, const std::vector<double> &diag, const std::vector<double> &x,
                         std::vector<double> *rOut) {
  std::vector<double> &r = *rOut;
  r.assign(n, 0.0);
  double aNorm = 0, xNorm = 0, bNorm = 0, rNorm = 0;
  for (long i = 0; i < n; ++i) {
    double ax = 0;
    for (long j = 0; j < n; ++j) ax += entryAt(seed, i, j, diag[i]) * x[j];
    const double b = rhsAt(seed, i);
    r[i] = b - ax;
    aNorm = absMax(aNorm, 2.0 * diag[i]);
    bNorm = absMax(bNorm, b);
    xNorm = absMax(xNorm, x[i]);
    rNorm = absMax(rNorm, r[i]);
  }
  return scaledResidual(rNorm, aNorm, xNorm, bNorm, n);
}

// refine is the reference solve end to end: x0 = LU \ b, then corrections
// until irNext says stop. The GPU host loop in hpl_mxp.cu is this loop.
inline Outcome refine(uint64_t seed, long n, int nb, int ranks, const float *lu, long lda,
                      const std::vector<long> &gpiv, const std::vector<double> &diag, const IrPolicy &policy) {
  Outcome o;
  std::vector<double> b(n);
  for (long i = 0; i < n; ++i) b[i] = rhsAt(seed, i);
  o.x = solve(lu, n, lda, nb, ranks, gpiv, b);
  std::vector<double> r;
  double prev = NAN;
  for (;;) {
    o.residual = residualOf(seed, n, diag, o.x, &r);
    o.history.push_back(o.residual);
    o.state = irNext(o.corrections, o.residual, prev, policy);
    if (o.state != IrState::Continue) break;
    const std::vector<double> d = solve(lu, n, lda, nb, ranks, gpiv, r);
    for (long i = 0; i < n; ++i) o.x[i] += d[i];
    ++o.corrections;
    prev = o.residual;
  }
  return o;
}

}  // namespace hplmxp

#endif  // GLIMMER_BURNIN_HPLMXP_CORE_H
