// hplmxp_core_test.cc — the LU + iterative-refinement maths of the NVIDIA
// hpl-mxp solver, on the CPU, at small N.
//
// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.
//
// Build and run:
//
//   c++ -std=c++17 -O1 -Wall -Wextra -o /tmp/hplmxp_core_test hplmxp_core_test.cc && /tmp/hplmxp_core_test
//
// runners/cxxtests_test.go does exactly that under `make test`, with no Docker,
// no CUDA toolchain and no GPU. It lives in a subdirectory of runners/hpl-mxp
// because that directory holds the Go wrapper, and `go build` refuses a
// package directory containing C++ sources.
//
// What is proven here, and what is not. The reference in hplmxp_core.h is the
// algorithm hpl_mxp.cu runs — same inner blocking, pivot rule, rounding point
// and fan-in — so these tests establish that THE METHOD is right: that the
// pivoted factorisation reconstructs P·A, that 16-bit trailing updates refined
// in FP64 reach HPL accuracy, that the distributed solve's partial sums add up
// to the serial one, and that a wrong answer fails the residual check. Whether
// the CUDA kernels implement the method faithfully is what the image's own
// residual check decides on hardware, every solve.

#include "../hplmxp_core.h"

#include <cmath>
#include <cstdio>
#include <cstring>
#include <random>
#include <string>
#include <vector>

namespace {

int failures = 0;

void check(bool ok, const std::string &what) {
  if (!ok) {
    std::printf("FAIL: %s\n", what.c_str());
    ++failures;
  }
}

std::string fmt(const char *f, double a, double b = 0) {
  char buf[256];
  std::snprintf(buf, sizeof(buf), f, a, b);
  return buf;
}

// ── the layout ──────────────────────────────────────────────────────────────

void testLayout() {
  // Every block has exactly one owner, local indices are dense per rank, and
  // localBlocksThrough agrees with counting.
  for (int ranks = 1; ranks <= 7; ++ranks) {
    for (long blocks = 1; blocks <= 23; ++blocks) {
      std::vector<long> seen(ranks, 0);
      for (int rank = 0; rank < ranks; ++rank) {
        hplmxp::Layout L{blocks * 64, 64, ranks, rank};
        long count = 0;
        for (long k = 0; k < blocks; ++k) {
          if (L.ownerOf(k) != rank) continue;
          check(L.localIndexOf(k) == count, "local indices are dense and ordered");
          check(L.globalBlockOf(L.localIndexOf(k)) == k, "globalBlockOf inverts localIndexOf");
          ++count;
        }
        check(count == L.localBlocks(), "localBlocks counts the owned blocks");
        for (long k = -1; k < blocks; ++k) {
          long upTo = 0;
          for (long j = 0; j <= k; ++j) upTo += (L.ownerOf(j) == rank);
          check(L.localBlocksThrough(k) == upTo, "localBlocksThrough counts owned blocks <= k");
        }
        seen[rank] = count;
      }
      long total = 0;
      for (long c : seen) total += c;
      check(total == blocks, "every block has exactly one owner");
    }
  }
  check(hplmxp::layoutProblem(1024, 256, 4).empty(), "a regular layout is accepted");
  check(!hplmxp::layoutProblem(1000, 256, 4).empty(), "N not a multiple of NB is refused");
  check(!hplmxp::layoutProblem(1024, 48, 4).empty(), "NB below 64 is refused");
  check(!hplmxp::layoutProblem(1024, 100, 4).empty(), "NB not a multiple of 32 is refused");
  check(!hplmxp::layoutProblem(4096, 2048, 4).empty(), "NB above 1024 is refused");
  check(!hplmxp::layoutProblem(128, 256, 1).empty(), "N below NB is refused");
}

// ── the generator ───────────────────────────────────────────────────────────

void testGenerator() {
  double lo = 1, hi = -1, sum = 0;
  const int n = 200;
  for (int i = 0; i < n; ++i) {
    for (int j = 0; j < n; ++j) {
      const double v = hplmxp::uniformAt(7, i, j);
      lo = std::min(lo, v);
      hi = std::max(hi, v);
      sum += v;
    }
  }
  check(lo >= -0.5 && hi < 0.5, "entries are in [-0.5, 0.5)");
  check(hi - lo > 0.99, "entries span the interval");
  check(std::fabs(sum / (n * n)) < 0.01, fmt("entries are centred (mean %g)", sum / (n * n)));
  check(hplmxp::uniformAt(7, 3, 4) != hplmxp::uniformAt(7, 4, 3), "A is not symmetric");
  check(hplmxp::uniformAt(7, 3, 4) != hplmxp::uniformAt(8, 3, 4), "the seed changes the matrix");
  check(hplmxp::uniformAt(7, 3, 4) == hplmxp::uniformAt(7, 3, 4), "the generator is a pure function");
  check(hplmxp::rhsAt(7, 3) != hplmxp::uniformAt(7, 3, 0), "b is not a column of A");

  const auto d = hplmxp::diagonal(11, 64);
  for (long i = 0; i < 64; ++i) {
    double off = 0;
    for (long j = 0; j < 64; ++j) {
      if (j != i) off += std::fabs(hplmxp::entryAt(11, i, j, d[i]));
    }
    check(std::fabs(hplmxp::entryAt(11, i, i, d[i]) - off) < 1e-12, "the diagonal is the off-diagonal row sum");
  }
}

// ── 16-bit rounding ─────────────────────────────────────────────────────────

void testRounding() {
  using hplmxp::roundToBf16;
  using hplmxp::roundToHalf;
  check(roundToHalf(1.0f) == 1.0f, "1 is exact in fp16");
  check(roundToHalf(65504.0f) == 65504.0f, "65504 is fp16's largest finite value");
  check(std::isinf(roundToHalf(65520.0f)), "65520 rounds to infinity in fp16");
  check(roundToHalf(65519.0f) == 65504.0f, "65519 rounds down to 65504");
  check(roundToHalf(1.0f + 1.0f / 2048) == 1.0f, "a tie at 1 + 2^-11 rounds to even (down)");
  check(roundToHalf(1.0f + 3.0f / 2048) == 1.0f + 2.0f / 1024, "a tie at 1 + 3*2^-11 rounds to even (up)");
  check(roundToHalf(std::ldexp(1.0f, -24)) == std::ldexp(1.0f, -24), "the smallest subnormal is exact");
  check(roundToHalf(std::ldexp(1.0f, -26)) == 0.0f, "below half the smallest subnormal flushes to zero");
  check(roundToHalf(std::ldexp(3.0f, -25)) == std::ldexp(1.0f, -23), "subnormal ties round to even");
  check(roundToHalf(-0.1f) == -roundToHalf(0.1f), "rounding is sign-symmetric");
  check(std::fabs(roundToHalf(0.1f) - 0.0999755859375f) == 0.0f, "0.1 rounds to fp16's nearest value");

  check(roundToBf16(1.0f) == 1.0f, "1 is exact in bf16");
  check(roundToBf16(1.0f + 1.0f / 256) == 1.0f, "a bf16 tie rounds to even (down)");
  check(roundToBf16(1.0f + 3.0f / 256) == 1.0f + 2.0f / 128, "a bf16 tie rounds to even (up)");
  check(std::isfinite(roundToBf16(3.0e38f)) &&
            std::fabs(roundToBf16(3.0e38f) / 3.0e38f - 1.0f) <= std::ldexp(1.0f, -8),
        "bf16 keeps fp32's range");
  check(std::isnan(roundToBf16(NAN)), "NaN stays NaN");

  // The relative error is what the trailing update loses on purpose.
  std::mt19937 rng(5);
  std::uniform_real_distribution<float> u(-4.0f, 4.0f);
  double worstH = 0, worstB = 0;
  for (int i = 0; i < 100000; ++i) {
    const float x = u(rng);
    if (std::fabs(x) < 1e-3f) continue;
    worstH = std::max(worstH, std::fabs(static_cast<double>(roundToHalf(x) - x) / x));
    worstB = std::max(worstB, std::fabs(static_cast<double>(roundToBf16(x) - x) / x));
  }
  check(worstH <= std::ldexp(1.0, -11), fmt("fp16 relative error %g is within 2^-11", worstH));
  check(worstB <= std::ldexp(1.0, -8), fmt("bf16 relative error %g is within 2^-8", worstB));
  check(worstH > std::ldexp(1.0, -13), "fp16 rounding really loses precision");
}

// ── the factorisation ───────────────────────────────────────────────────────

// reconstructionError returns max |(P·A0 - L·U)_ij| / max |A0| for a factored a.
double reconstructionError(const std::vector<float> &a0, const std::vector<float> &lu, long n,
                           const std::vector<long> &gpiv) {
  std::vector<double> pa(a0.begin(), a0.end());
  for (long i = 0; i < n; ++i) {
    for (long c = 0; c < n; ++c) std::swap(pa[c * n + i], pa[c * n + gpiv[i]]);
  }
  double worst = 0, scale = 0;
  for (float v : a0) scale = std::max(scale, std::fabs(static_cast<double>(v)));
  for (long i = 0; i < n; ++i) {
    for (long j = 0; j < n; ++j) {
      double s = 0;
      for (long k = 0; k <= std::min(i, j); ++k) {
        const double l = (k == i) ? 1.0 : lu[k * n + i];
        s += l * lu[j * n + k];
      }
      worst = std::max(worst, std::fabs(pa[j * n + i] - s));
    }
  }
  return worst / scale;
}

void testFactorisationReconstructs() {
  // A general matrix — not diagonally dominant — so pivoting really happens.
  // In the FP32 path the factors reconstruct P·A to FP32 accuracy.
  for (int nb : {64, 96}) {
    const long n = nb * 4;
    std::vector<float> a0(n * n);
    for (long j = 0; j < n; ++j) {
      for (long i = 0; i < n; ++i) a0[j * n + i] = static_cast<float>(hplmxp::uniformAt(3, i, j));
    }
    std::vector<float> lu = a0;
    std::vector<long> gpiv;
    hplmxp::factor(lu.data(), n, n, nb, hplmxp::Low::FP32, &gpiv);

    long swaps = 0;
    for (long i = 0; i < n; ++i) {
      check(gpiv[i] >= i && gpiv[i] < n, "a pivot comes from at or below its row");
      swaps += gpiv[i] != i;
    }
    check(swaps > n / 2, "a general matrix is pivoted (the pivoting path is exercised)");
    for (long j = 0; j < n; ++j) {
      for (long i = j + 1; i < n; ++i) {
        check(std::fabs(lu[j * n + i]) <= 1.0f, "partial pivoting bounds every multiplier by 1");
      }
    }
    const double err = reconstructionError(a0, lu, n, gpiv);
    check(err < 2e-4, fmt("FP32 factors reconstruct P·A (relative error %g)", err));
  }

  // A zero in the leading position must be pivoted away, not divided by.
  const long n = 128;
  const int nb = 64;
  std::vector<float> a0(n * n);
  for (long j = 0; j < n; ++j) {
    for (long i = 0; i < n; ++i) a0[j * n + i] = static_cast<float>(hplmxp::uniformAt(9, i, j));
  }
  a0[0] = 0.0f;
  std::vector<float> lu = a0;
  std::vector<long> gpiv;
  hplmxp::factor(lu.data(), n, n, nb, hplmxp::Low::FP32, &gpiv);
  check(gpiv[0] != 0, "a zero leading entry is pivoted away");
  bool finite = true;
  for (float v : lu) finite = finite && std::isfinite(v);
  check(finite, "the factors are finite after pivoting past a zero");
}

void testMixedPrecisionLosesPrecisionThatRefinementRecovers(hplmxp::Low low) {
  const long n = 384;
  const int nb = 64;
  const uint64_t seed = 42;
  const auto diag = hplmxp::diagonal(seed, n);
  const auto a = hplmxp::generate(seed, n, n, diag);

  std::vector<long> gpiv;
  std::vector<float> lu = a;
  hplmxp::factor(lu.data(), n, n, nb, low, &gpiv);

  hplmxp::IrPolicy policy;
  for (int ranks : {1, 3, 4}) {
    const auto o = hplmxp::refine(seed, n, nb, ranks, lu.data(), n, gpiv, diag, policy);
    const std::string tag = std::string(hplmxp::lowName(low)) + " ranks=" + std::to_string(ranks);
    // The first solve is only as good as a 16-bit factorisation...
    check(o.history.front() > 1e3, tag + fmt(": the unrefined solve is far from FP64 accuracy (%g)", o.history.front()));
    // ...and refinement takes it to HPL accuracy, well inside the threshold.
    check(o.state == hplmxp::IrState::Converged, tag + ": refinement converges, state " + hplmxp::irStateName(o.state));
    check(hplmxp::residualPasses(o.residual, 16.0), tag + fmt(": the scaled residual %g passes HPL's check", o.residual));
    check(o.residual <= policy.stopAt, tag + fmt(": the residual %g is under the stopping target", o.residual));
    check(o.corrections >= 1 && o.corrections <= 12,
          tag + fmt(": refinement takes a handful of corrections (%g)", o.corrections));
    for (size_t i = 1; i < o.history.size(); ++i) {
      check(o.history[i] < o.history[i - 1], tag + ": every correction reduces the residual");
    }
  }
}

void testFanInMatchesTheSerialSolve() {
  // The distributed solve's partial sums, reduced to each block's owner, give
  // the serial solve's answer whatever the rank count — the property every
  // multi-GPU and multi-node solve depends on.
  const long n = 320;
  const int nb = 64;
  const uint64_t seed = 17;
  const auto diag = hplmxp::diagonal(seed, n);
  auto lu = hplmxp::generate(seed, n, n, diag);
  std::vector<long> gpiv;
  hplmxp::factor(lu.data(), n, n, nb, hplmxp::Low::FP16, &gpiv);
  std::vector<double> b(n);
  for (long i = 0; i < n; ++i) b[i] = hplmxp::rhsAt(seed, i);
  const auto serial = hplmxp::solve(lu.data(), n, n, nb, 1, gpiv, b);
  for (int ranks : {2, 3, 5, 8}) {
    const auto dist = hplmxp::solve(lu.data(), n, n, nb, ranks, gpiv, b);
    double worst = 0, scale = 0;
    for (long i = 0; i < n; ++i) {
      worst = std::max(worst, std::fabs(dist[i] - serial[i]));
      scale = std::max(scale, std::fabs(serial[i]));
    }
    check(worst / scale < 1e-5, fmt("the fan-in over %g ranks matches the serial solve (rel %g)", ranks, worst / scale));
  }
}

// ── the residual is the verdict ─────────────────────────────────────────────

void testAWrongAnswerFailsTheResidualCheck() {
  const long n = 256;
  const int nb = 64;
  const uint64_t seed = 5;
  const auto diag = hplmxp::diagonal(seed, n);
  auto lu = hplmxp::generate(seed, n, n, diag);
  std::vector<long> gpiv;
  hplmxp::factor(lu.data(), n, n, nb, hplmxp::Low::FP16, &gpiv);
  const auto o = hplmxp::refine(seed, n, nb, 2, lu.data(), n, gpiv, diag, hplmxp::IrPolicy{});
  check(hplmxp::residualPasses(o.residual, 16.0), "precondition: the clean solve passes");

  // One element of the answer off by one part in a million — the size of a
  // single flipped low mantissa bit's effect — fails HPL's check by orders of
  // magnitude: the check is FP64-tight, which is what makes it a verdict.
  auto x = o.x;
  x[n / 2] *= 1.0 + 1e-6;
  std::vector<double> r;
  const double bad = hplmxp::residualOf(seed, n, diag, x, &r);
  check(!hplmxp::residualPasses(bad, 16.0), fmt("a perturbed answer fails the check (residual %g)", bad));

  // A factorisation corrupted mid-way — a wrong value written into U, as a
  // faulty multiply would — is NOT rescued by refinement into a pass: the
  // corrections stop improving, and the solve is judged on what it reached.
  auto broken = lu;
  broken[(n - 1) * n + 3] += 50.0f;  // U(3, n-1)
  broken[(n / 2) * n + n / 2 + 7] = -broken[(n / 2) * n + n / 2 + 7] * 40.0f;  // L below the diagonal
  const auto ob = hplmxp::refine(seed, n, nb, 2, broken.data(), n, gpiv, diag, hplmxp::IrPolicy{});
  check(ob.state != hplmxp::IrState::Converged || ob.corrections > o.corrections,
        "a corrupted factorisation needs more refinement, or never converges");

  // A NaN anywhere is a FAILED solve, never a pass and never a crash.
  auto nan = lu;
  nan[10 * n + 10] = NAN;
  const auto on = hplmxp::refine(seed, n, nb, 1, nan.data(), n, gpiv, diag, hplmxp::IrPolicy{});
  check(!hplmxp::residualPasses(on.residual, 16.0), "a NaN in the factors fails the residual check");
  check(on.state == hplmxp::IrState::Stalled, "a non-finite residual stops refinement at once");
}

void testResidualFormulaAndPolicy() {
  // HPL's formula, with HPL's eps.
  check(hplmxp::hplEps() == std::ldexp(1.0, -53), "eps is 2^-53");
  const double r = hplmxp::scaledResidual(1e-9, 100, 2, 0.5, 1000);
  check(std::fabs(r - 1e-9 / (std::ldexp(1.0, -53) * (100 * 2 + 0.5) * 1000)) < 1e-6, "the scaled residual is HPL's");
  check(hplmxp::residualPasses(15.999, 16), "below the threshold passes");
  check(!hplmxp::residualPasses(16.0, 16), "the threshold itself fails, as in HPL");
  check(!hplmxp::residualPasses(NAN, 16), "NaN fails");
  check(!hplmxp::residualPasses(INFINITY, 16), "infinity fails");
  check(std::isnan(hplmxp::absMax(1.0, NAN)) && std::isnan(hplmxp::absMax(NAN, 1.0)),
        "a NaN is never dropped from a norm");
  check(hplmxp::absMax(1.0, -3.0) == 3.0, "the norm is of magnitudes");
  check(std::fabs(hplmxp::hplFlops(1000) - (2.0 / 3.0 * 1e9 + 1.5e6)) < 1, "the flop count is HPL's");

  hplmxp::IrPolicy p;
  check(hplmxp::irNext(0, 0.5, NAN, p) == hplmxp::IrState::Converged, "under stopAt converges");
  check(hplmxp::irNext(0, 1e6, NAN, p) == hplmxp::IrState::Continue, "far above continues");
  check(hplmxp::irNext(2, 1e3, 1e3, p) == hplmxp::IrState::Continue, "no stall judged before minBeforeStall");
  check(hplmxp::irNext(6, 1e3, 1e3, p) == hplmxp::IrState::Stalled, "no progress after minBeforeStall stalls");
  check(hplmxp::irNext(6, 1e2, 1e3, p) == hplmxp::IrState::Continue, "progress continues");
  check(hplmxp::irNext(50, 1e2, 1e3, p) == hplmxp::IrState::Exhausted, "the correction budget ends it");
  check(hplmxp::irNext(1, NAN, 1e3, p) == hplmxp::IrState::Stalled, "NaN stops at once");
}

void testReportLine() {
  hplmxp::SolveReport r;
  r.n = 245760;
  r.nb = 512;
  r.ranks = 8;
  r.low = hplmxp::Low::FP16;
  r.seconds = 12.5;
  r.gflops = 7.89e5;
  r.residual = 1.25e-3;
  r.corrections = 4;
  r.state = hplmxp::IrState::Converged;
  char buf[512];
  hplmxp::formatSolveLine(buf, sizeof(buf), r);
  const std::string line(buf);
  check(line.rfind("HPLMXP_SOLVE ", 0) == 0, "the line starts with its tag");
  for (const char *want : {"n=245760", "nb=512", "ranks=8", "precision=fp16", "residual=1.250000000e-03",
                           "threshold=16.0000", "corrections=4", "refinement=converged", "verdict=PASSED"}) {
    check(line.find(want) != std::string::npos, std::string("the line carries ") + want + ": " + line);
  }
  r.residual = NAN;
  hplmxp::formatSolveLine(buf, sizeof(buf), r);
  check(std::string(buf).find("verdict=FAILED") != std::string::npos, "a NaN residual is reported FAILED");
  r.residual = 16.0;
  hplmxp::formatSolveLine(buf, sizeof(buf), r);
  check(std::string(buf).find("verdict=FAILED") != std::string::npos, "a residual at the threshold is FAILED");

  hplmxp::Low low;
  check(hplmxp::parseLow("fp16", &low) && low == hplmxp::Low::FP16, "fp16 parses");
  check(hplmxp::parseLow("bf16", &low) && low == hplmxp::Low::BF16, "bf16 parses");
  check(!hplmxp::parseLow("fp32", &low), "fp32 is not an HPL-MxP precision");
  check(!hplmxp::parseLow("FP16", &low), "precision names are exact");
}

}  // namespace

int main() {
  testLayout();
  testGenerator();
  testRounding();
  testFactorisationReconstructs();
  testMixedPrecisionLosesPrecisionThatRefinementRecovers(hplmxp::Low::FP16);
  testMixedPrecisionLosesPrecisionThatRefinementRecovers(hplmxp::Low::BF16);
  testFanInMatchesTheSerialSolve();
  testAWrongAnswerFailsTheResidualCheck();
  testResidualFormulaAndPolicy();
  testReportLine();
  if (failures != 0) {
    std::printf("%d failure(s)\n", failures);
    return 1;
  }
  std::printf("hplmxp_core: all checks passed\n");
  return 0;
}
