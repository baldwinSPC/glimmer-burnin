// vram_pattern_test.cc — unit tests for vram_pattern.h. Plain C++, no CUDA.
//
// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.
//
//   c++ -std=c++17 -O1 -Wall -Wextra -o /tmp/vram_pattern_test vram_pattern_test.cc && /tmp/vram_pattern_test
//
// runners/cxxtests_test.go runs exactly that under `make test`.
//
// The device kernels are three lines each around expectedWord and packFault;
// everything that decides what a fault IS, where it was, and what the report
// says is here, so this is where it is tested.

#include "vram_pattern.h"

#include <cstdio>
#include <set>
#include <string>

namespace {

int failures = 0;

void check(bool ok, const std::string &what) {
  if (!ok) {
    std::printf("FAIL: %s\n", what.c_str());
    ++failures;
  }
}

using namespace burnin::vrampattern;

// Every bit of every word must be driven to BOTH states by one round, or a
// stuck-at fault on that bit is invisible to the test.
void testEveryBitSeesBothStates() {
  const auto passes = roundPasses(1234, false);
  for (std::uint64_t idx : {0ull, 1ull, 31ull, 32ull, 12345ull, (1ull << 33) + 7}) {
    std::uint32_t everSet = 0, everClear = 0;
    for (const auto &p : passes) {
      const std::uint32_t w = expectedWord(p.pattern, p.param, idx);
      everSet |= w;
      everClear |= ~w;
    }
    check(everSet == 0xFFFFFFFFu, "every bit is set at least once at index " + std::to_string(idx));
    check(everClear == 0xFFFFFFFFu, "every bit is cleared at least once at index " + std::to_string(idx));
  }
}

void testWalkingPatterns() {
  for (std::uint32_t b = 0; b < 32; ++b) {
    for (std::uint64_t idx : {0ull, 5ull, 100ull}) {
      const std::uint32_t one = expectedWord(Pattern::WalkingOnes, b, idx);
      check(__builtin_popcount(one) == 1, "walking ones has exactly one bit set");
      check(expectedWord(Pattern::WalkingZeros, b, idx) == ~one, "walking zeros is the complement");
    }
  }
  // Adjacent words differ, so a coupling fault between neighbours is driven.
  check(expectedWord(Pattern::WalkingOnes, 0, 0) != expectedWord(Pattern::WalkingOnes, 0, 1),
        "walking ones differs between adjacent words");
}

void testCheckerboard() {
  check(expectedWord(Pattern::Checkerboard, 0, 0) == 0x55555555u, "checkerboard phase 0, even word");
  check(expectedWord(Pattern::Checkerboard, 0, 1) == 0xAAAAAAAAu, "checkerboard phase 0, odd word");
  check(expectedWord(Pattern::Checkerboard, 1, 0) == 0xAAAAAAAAu, "checkerboard phase 1 inverts");
}

// Address-in-address must give distinct words distinct values across the
// whole working set, including above 16 GiB where the index needs 33+ bits —
// or two aliased addresses would read back "correct".
void testAddressInAddressSeesHighBits() {
  const std::uint64_t lo = 7, hi = (1ull << 32) + 7;  // 16 GiB apart in words
  check(expectedWord(Pattern::AddressInAddress, 0, lo) != expectedWord(Pattern::AddressInAddress, 0, hi),
        "address-in-address distinguishes words 16 GiB apart");
  check(expectedWord(Pattern::AddressInAddress, 1, lo) == ~expectedWord(Pattern::AddressInAddress, 0, lo),
        "address-in-address phase 1 is the complement");
}

void testRandomIsSeededAndDeterministic() {
  check(expectedWord(Pattern::Random, 1, 99) == expectedWord(Pattern::Random, 1, 99), "random is deterministic");
  check(expectedWord(Pattern::Random, 1, 99) != expectedWord(Pattern::Random, 2, 99), "the seed changes the data");
  std::set<std::uint32_t> seen;
  for (std::uint64_t i = 0; i < 1000; ++i) seen.insert(expectedWord(Pattern::Random, 7, i));
  check(seen.size() > 990, "random words are not trivially repetitive");
}

void testRoundShape() {
  check(roundPasses(1, false).size() == 69, "a round is 32+32+2+2+1 passes");
  const auto withRetention = roundPasses(1, true);
  check(withRetention.size() == 70 && withRetention.back().pattern == Pattern::Retention,
        "retention is the last pass when asked for");
  check(roundPasses(1, false)[68].param != roundPasses(2, false)[68].param, "the random seed moves per round");
}

void testFaultKeys() {
  const std::uint64_t k = packFault(0x0FFFFFFFull, 0x00000020u);
  check(faultWord(k) == 0x0FFFFFFFull && faultMask(k) == 0x20u, "a fault key round-trips");
  check(packFault(1, 0xFFFFFFFFu) < packFault(2, 0x00000001u), "the lower address is the smaller key");
  check(lowestBit(0x20u) == 5 && lowestBit(1u) == 0 && lowestBit(0x80000000u) == 31 && lowestBit(0) == -1,
        "lowestBit");
}

void testRangeSizes() {
  check(rangeSizes(0).empty(), "no budget, no ranges");
  auto r = rangeSizes(kRangeBytes * 3 + 4096);
  check(r.size() == 4 && r[0] == kRangeBytes && r[3] == 4096, "full ranges then the remainder");
  r = rangeSizes(kRangeBytes * 2);
  check(r.size() == 2, "an exact multiple has no empty tail");
}

void testAbsorbAndSummarize() {
  std::vector<RangeTally> ranges(3);
  for (int i = 0; i < 3; ++i) {
    ranges[i].offsetBytes = static_cast<std::uint64_t>(i) * kRangeBytes;
    ranges[i].lengthBytes = kRangeBytes;
  }
  const std::uint64_t clean[kSlots] = {0, 0, kNoFault};
  const std::uint64_t bad2[kSlots] = {3, 4, packFault(16, 0x24u)};
  const std::uint64_t bad1later[kSlots] = {1, 1, packFault(0, 0x1u)};

  // Pass A: range 2 faults. Pass B: range 1 faults at a LOWER address.
  absorb(&ranges[0], clean, {Pattern::WalkingOnes, 0});
  absorb(&ranges[1], clean, {Pattern::WalkingOnes, 0});
  absorb(&ranges[2], bad2, {Pattern::WalkingOnes, 0});
  absorb(&ranges[1], bad1later, {Pattern::Random, 9});
  // Range 2 faults again in a later pass; its FIRST fault must not move.
  absorb(&ranges[2], bad1later, {Pattern::Retention, 9});

  check(ranges[2].firstOffsetBytes == 2 * kRangeBytes + 16 * 4, "first fault offset is range base + word*4");
  check(ranges[2].firstPattern == Pattern::WalkingOnes, "a later pass does not overwrite the first fault");
  check(ranges[2].miscompares == 4 && ranges[2].bitFlips == 5, "counts accumulate across passes");

  const Summary s = summarize(ranges);
  check(s.miscompares == 5 && s.bitFlips == 6, "summary totals every range");
  check(s.faultyRanges == 2, "two ranges faulted");
  check(s.haveFirst && s.firstOffsetBytes == kRangeBytes && s.firstPattern == Pattern::Random,
        "the summary's first fault is the lowest-address one");

  // The clean case declares no first fault at all.
  std::vector<RangeTally> cleanRanges(1);
  absorb(&cleanRanges[0], clean, {Pattern::WalkingOnes, 0});
  const Summary c = summarize(cleanRanges);
  check(c.miscompares == 0 && c.faultyRanges == 0 && !c.haveFirst, "a clean run reports no fault");
}

// A diagnostic line with '=' in it would be parsed as a metric.
void testRangeLineIsNotKeyValue() {
  RangeTally r;
  r.offsetBytes = kRangeBytes;
  r.lengthBytes = kRangeBytes;
  r.miscompares = 3;
  r.bitFlips = 4;
  const std::string plain = rangeLine(0, r);
  r.haveFirst = true;
  r.firstOffsetBytes = kRangeBytes + 64;
  r.firstMask = 0x20;
  r.firstPattern = Pattern::AddressInAddress;
  const std::string withFirst = rangeLine(7, r);
  for (const auto &line : {plain, withFirst}) {
    check(line.find('=') == std::string::npos, "range line has no '=': " + line);
    check(line.rfind("# ", 0) == 0, "range line is a comment: " + line);
  }
  check(withFirst.find("bit 5") != std::string::npos && withFirst.find("address-in-address") != std::string::npos,
        "range line names the bit and the pattern: " + withFirst);
}

// A later round starts only when one more at the last round's pace ends by the
// deadline. The shape that overran: 300 s, 40.2 s rounds, the seventh ending
// at 281.4 s — an eighth would end at 321.6 s, a whole round past the window.
void testAnotherRoundFits() {
  check(!anotherRoundFits(281.4, 40.2, 300.0), "a round ending past the deadline must not start");
  check(anotherRoundFits(241.2, 40.2, 300.0), "a round ending at 281.4 s fits a 300 s window");
  check(anotherRoundFits(259.8, 40.2, 300.0), "a round ending exactly at the deadline fits");
  check(!anotherRoundFits(300.0, 0.5, 300.0), "nothing starts at the deadline");
  check(!anotherRoundFits(310.0, 0.5, 300.0), "nothing starts past the deadline");
  check(anotherRoundFits(1.0, 0.0, 300.0), "an instant round still fits before the deadline");
}

}  // namespace

int main() {
  testEveryBitSeesBothStates();
  testWalkingPatterns();
  testCheckerboard();
  testAddressInAddressSeesHighBits();
  testRandomIsSeededAndDeterministic();
  testRoundShape();
  testFaultKeys();
  testRangeSizes();
  testAbsorbAndSummarize();
  testRangeLineIsNotKeyValue();
  testAnotherRoundFits();
  if (failures != 0) {
    std::printf("%d failure(s)\n", failures);
    return 1;
  }
  std::printf("vram_pattern_test: ok\n");
  return 0;
}
