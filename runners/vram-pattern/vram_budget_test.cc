// vram_budget_test.cc — unit tests for vram_budget.h. Plain C++, no CUDA.
//
// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.
//
//   c++ -std=c++17 -O1 -Wall -Wextra -o /tmp/vram_budget_test vram_budget_test.cc && /tmp/vram_budget_test
//
// runners/cxxtests_test.go runs exactly that under `make test`.

#include "vram_budget.h"

#include <cstdio>
#include <string>

namespace {

int failures = 0;

void check(bool ok, const std::string &what) {
  if (!ok) {
    std::printf("FAIL: %s\n", what.c_str());
    ++failures;
  }
}

using namespace burnin::vram;

void testParseFraction() {
  // Unset and empty take the default.
  auto c = parseFraction("X", nullptr, 0.9, false);
  check(c.ok && c.value == 0.9 && c.message.empty(), "unset takes the default");
  c = parseFraction("X", "", 0.0, true);
  check(c.ok && c.value == 0.0 && c.message.empty(), "empty takes the default");

  // In range is taken as given.
  c = parseFraction("X", "0.75", 0.9, false);
  check(c.ok && c.value == 0.75 && c.message.empty(), "0.75 is taken as given");

  // Garbage is a configuration error, never a guess.
  for (const char *bad : {"abc", "0.5x", "-0.1", "nan", "inf"}) {
    c = parseFraction("X", bad, 0.9, false);
    check(!c.ok && c.message.find("X=") == 0, std::string("garbage refused: ") + bad);
  }

  // Zero means off only where the caller says so.
  c = parseFraction("X", "0", 0.9, true);
  check(c.ok && c.value == 0.0 && c.message.empty(), "0 is off for the soak");
  c = parseFraction("X", "0", 0.9, false);
  check(c.ok && c.value == kMinFraction && !c.message.empty(), "0 is clamped, with a warning, elsewhere");

  // Out of range is clamped and SAYS so.
  c = parseFraction("X", "1.0", 0.9, false);
  check(c.ok && c.value == kMaxFraction && !c.message.empty(), "1.0 is clamped to the max with a warning");
  c = parseFraction("X", "0.01", 0.9, true);
  check(c.ok && c.value == kMinFraction && !c.message.empty(), "0.01 is clamped to the min with a warning");
}

void testBudgetBytes() {
  // A 96 GB-class part with ~95 GiB free: the fraction decides.
  const std::uint64_t free96 = 95 * kGiB;
  const std::uint64_t b = budgetBytes(free96, 0.90);
  check(b % kAlignBytes == 0, "budget is aligned");
  check(b <= static_cast<std::uint64_t>(0.90 * static_cast<double>(free96)), "budget never exceeds free x fraction");
  check(b + kAlignBytes > static_cast<std::uint64_t>(0.90 * static_cast<double>(free96)),
        "budget is within one alignment step of free x fraction");

  // A high fraction on a small part: the reserve decides.
  const std::uint64_t free2 = 2 * kGiB;
  check(budgetBytes(free2, 0.98) == free2 - kHeadroomBytes, "the reserve caps a high fraction");
  check(free2 - budgetBytes(free2, 0.98) >= kHeadroomBytes, "the reserve is always left free");

  // Nothing to claim is zero, never a wrapped-around huge number.
  check(budgetBytes(kHeadroomBytes, 0.9) == 0, "free == reserve claims nothing");
  check(budgetBytes(kHeadroomBytes / 2, 0.9) == 0, "free < reserve claims nothing");
  check(budgetBytes(0, 0.9) == 0, "zero free claims nothing");
  check(budgetBytes(free96, 0.0) == 0, "a zero fraction claims nothing");
}

void testOperandSets() {
  const std::uint64_t m = 256 * kMiB;  // one 8192x8192 FP32 matrix
  check(operandSets(0, m) == 1, "no budget is still the one historical set");
  check(operandSets(m, m) == 1, "a budget of one matrix is one set");
  check(operandSets(m + 3 * m - 1, m) == 1, "just short of a second set is one set");
  check(operandSets(m + 3 * m, m) == 1, "C plus one set is one set");
  check(operandSets(m + 6 * m, m) == 2, "C plus two sets is two");
  // ~85 GiB: (85 GiB - 0.25) / 0.75 = 113 sets.
  check(operandSets(85 * kGiB, m) == 113, "85 GiB of 256 MiB matrices is 113 sets");
  check(operandSets(1000 * kGiB, m) == kMaxOperandSets, "the count is capped");
  check(operandSets(85 * kGiB, 0) == 1, "a zero matrix size cannot divide");
}

void testCoveragePct() {
  check(coveragePct(0, 0) == 0.0, "no total is zero coverage, not a division by zero");
  check(coveragePct(50, 100) == 50.0, "half is fifty percent");
  // The soak's historical default on a 96 GB part — the number #649 started from.
  const double soak = coveragePct(1 * kGiB, 96ull * 1000 * 1000 * 1000);
  check(soak > 1.0 && soak < 1.2, "1 GiB of 96 GB is about 1.1%");
}

}  // namespace

int main() {
  testParseFraction();
  testBudgetBytes();
  testOperandSets();
  testCoveragePct();
  if (failures != 0) {
    std::printf("%d failure(s)\n", failures);
    return 1;
  }
  std::printf("vram_budget_test: ok\n");
  return 0;
}
