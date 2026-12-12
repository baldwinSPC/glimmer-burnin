// vram_budget.h — how much device memory a runner may claim, decided from what
// the device said was FREE when the runner started.
//
// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.
//
// Host-only and free of CUDA and HIP, so a plain C++ compiler checks every
// decision here (vram_budget_test.cc, run by runners/cxxtests_test.go under
// `make test`). BYTE-IDENTICAL across every runner that carries it — vram-pattern
// and the five soak runners (gpu-burn, thermal-soak, power-swing and both
// -rocm siblings) — because each runner is its own Docker build context and
// COPY cannot leave one. runners/sharedsource_test.go refuses drift. Edit it in
// one place and copy.
//
// The question it answers is the one #649 found nobody was asking: the soak
// touched about 1 GiB by default and 16 GiB at most, about 1% of a 96 GB part,
// and no kind wrote to the rest. Both vram-pattern and the soak's optional
// operand fill size themselves from cudaMemGetInfo/hipMemGetInfo through this
// one function, so "how much of the device did this test cover" has one answer.
//
// THE BUDGET is the smaller of
//
//   free × fraction                  the configured share of what was free, and
//   free − kHeadroomBytes            what was free less a fixed reserve,
//
// aligned down to kAlignBytes. The reserve is what the runtime still needs after
// the runner has claimed its share — kernel launch state, the runner's own small
// counter buffers, the driver's lazily-allocated internals — and running a
// device to its last byte turns a memory test into an out-of-memory error that
// reads as a hardware fault. 512 MiB is generous on every discrete part this
// project targets and is a fixed constant on purpose: a knob here would be a
// knob for making coverage look better than it was.

#ifndef BURNIN_VRAM_BUDGET_H
#define BURNIN_VRAM_BUDGET_H

#include <cmath>
#include <cstdint>
#include <cstdio>
#include <cstdlib>
#include <string>

namespace burnin {
namespace vram {

constexpr std::uint64_t kMiB = 1ull << 20;
constexpr std::uint64_t kGiB = 1ull << 30;

// The fixed reserve left free after the runner's claim. See the file comment.
constexpr std::uint64_t kHeadroomBytes = 512 * kMiB;

// Allocations are rounded down to this. 2 MiB is the large-page granularity on
// every current NVIDIA and AMD datacentre part, so a budget on this boundary
// wastes nothing to internal fragmentation.
constexpr std::uint64_t kAlignBytes = 2 * kMiB;

// The range a configured fraction is clamped into. Below 5% the test is not a
// full-memory test by any reading; above 98% the reserve, not the fraction,
// decides the budget on every part, so a larger value would only mislead.
constexpr double kMinFraction = 0.05;
constexpr double kMaxFraction = 0.98;

// FractionChoice is a parsed fraction. ok == false means the value was not a
// number at all, and `message` is the configuration error — never guessed
// around, because a test run with a fraction nobody asked for would report
// success about a different test. ok == true with a non-empty message is a
// warning (the value was clamped), which the runner must surface.
struct FractionChoice {
  bool ok;
  double value;
  std::string message;
};

// parseFraction reads one fraction-valued variable.
//
// zeroMeansOff is the soak's case: BURNIN_SOAK_MEMORY_FRACTION=0 (and unset,
// when the default is 0) means "the soak's historical single operand set",
// which is a real choice and not a fraction to clamp up to 5%.
inline FractionChoice parseFraction(const char *name, const char *env, double dflt, bool zeroMeansOff) {
  if (env == nullptr || *env == '\0') return {true, dflt, ""};
  char *end = nullptr;
  const double v = std::strtod(env, &end);
  if (end == env || *end != '\0' || !std::isfinite(v) || v < 0.0) {
    return {false, 0.0, std::string(name) + "=\"" + env + "\" is not a fraction in [0,1]"};
  }
  if (zeroMeansOff && v == 0.0) return {true, 0.0, ""};
  if (v < kMinFraction || v > kMaxFraction) {
    const double c = v < kMinFraction ? kMinFraction : kMaxFraction;
    char buf[160];
    std::snprintf(buf, sizeof(buf), "%s=%s clamped to %.2f (allowed range %.2f..%.2f)", name, env, c,
                  kMinFraction, kMaxFraction);
    return {true, c, buf};
  }
  return {true, v, ""};
}

// budgetBytes is the claim: min(free × fraction, free − kHeadroomBytes),
// aligned down. Zero when the device has no more than the reserve free, which
// the caller must treat as "could not measure", never as "measured nothing".
inline std::uint64_t budgetBytes(std::uint64_t freeBytes, double fraction) {
  if (freeBytes <= kHeadroomBytes || !(fraction > 0.0)) return 0;
  if (fraction > 1.0) fraction = 1.0;
  std::uint64_t byFraction = static_cast<std::uint64_t>(static_cast<double>(freeBytes) * fraction);
  const std::uint64_t byReserve = freeBytes - kHeadroomBytes;
  std::uint64_t b = byFraction < byReserve ? byFraction : byReserve;
  return b - (b % kAlignBytes);
}

// The soak's operand sets. Each set is an independent A, B and reference
// matrix (three matrices); one result matrix C is shared by every set because
// it is overwritten on every iteration anyway. So a budget of B bytes holds
// (B − matrixBytes) / (3 × matrixBytes) sets.
//
// Never fewer than one — one set is the soak as it always was, and a budget too
// small for a second set is simply that — and never more than kMaxOperandSets,
// because every set costs one reference GEMM at setup and an unbounded count
// would let a very large part spend its whole window before the first timed
// iteration. 512 sets of the default 8192² FP32 matrices is 384 GiB, more than
// any single accelerator this project targets.
constexpr long kMaxOperandSets = 512;

inline long operandSets(std::uint64_t budget, std::uint64_t matrixBytes) {
  if (matrixBytes == 0 || budget <= matrixBytes) return 1;
  const std::uint64_t sets = (budget - matrixBytes) / (3 * matrixBytes);
  if (sets < 1) return 1;
  if (sets > static_cast<std::uint64_t>(kMaxOperandSets)) return kMaxOperandSets;
  return static_cast<long>(sets);
}

// coveragePct is the share of the device's TOTAL memory a run actually tested.
// Total, not free: the question a fleet asks is "how much of this part's
// memory was written and read back", and a denominator that shrank with
// whatever else happened to be resident would let a run that tested little
// report a high figure.
inline double coveragePct(std::uint64_t testedBytes, std::uint64_t totalBytes) {
  if (totalBytes == 0) return 0.0;
  return 100.0 * static_cast<double>(testedBytes) / static_cast<double>(totalBytes);
}

}  // namespace vram
}  // namespace burnin

#endif  // BURNIN_VRAM_BUDGET_H
