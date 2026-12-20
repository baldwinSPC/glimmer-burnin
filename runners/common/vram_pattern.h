// vram_pattern.h — the patterns vram-pattern writes, and the bookkeeping that
// turns per-range device counters into a verdict and a report.
//
// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.
//
// CUDA-free so a plain C++ compiler checks it (vram_pattern_test.cc, run by
// runners/cxxtests_test.go). The one function the device also runs,
// expectedWord, is marked VRAM_HD, which is __host__ __device__ under nvcc or
// hipcc and nothing otherwise — so the kernel and the unit test compute the
// SAME expected value from the SAME source, and a pattern cannot be tested on
// the host and written differently on the device.
//
// The unit is a 32-bit word. A fault is reported as the word's byte offset
// within the device's working set and the XOR of what was read against what
// was written, so "which bit" is exact rather than inferred.

#ifndef BURNIN_VRAM_PATTERN_H
#define BURNIN_VRAM_PATTERN_H

#include <cstdint>
#include <cstdio>
#include <string>
#include <vector>

#if defined(__CUDACC__) || defined(__HIPCC__)
#define VRAM_HD __host__ __device__
#else
#define VRAM_HD
#endif

namespace burnin {
namespace vrampattern {

// ── the patterns ───────────────────────────────────────────────────────────
//
// Each one targets a different way memory fails:
//
//   WalkingOnes / WalkingZeros  a single set (or clear) bit that moves one
//                               position per word and per pass, so every bit
//                               of every word is driven to both states against
//                               neighbours in the opposite state: stuck-at and
//                               bit-to-bit coupling faults.
//   Checkerboard                0x55555555 / 0xAAAAAAAA alternating per word,
//                               then inverted: adjacent-cell coupling.
//   AddressInAddress            each word holds (a fold of) its own index, then
//                               its inverse: address-line faults, where two
//                               addresses alias and the later write wins. No
//                               constant pattern can see that.
//   Random                      a seeded hash of the index: data-dependent
//                               faults no structured pattern happens to hit.
//   Retention                   Random, then held untouched for a pause before
//                               it is read: cells that leak charge between
//                               accesses, which continuous traffic refreshes
//                               as a side effect and therefore hides.
enum class Pattern : int {
  WalkingOnes = 0,
  WalkingZeros = 1,
  Checkerboard = 2,
  AddressInAddress = 3,
  Random = 4,
  Retention = 5,
};

inline const char *patternName(Pattern p) {
  switch (p) {
    case Pattern::WalkingOnes: return "walking-ones";
    case Pattern::WalkingZeros: return "walking-zeros";
    case Pattern::Checkerboard: return "checkerboard";
    case Pattern::AddressInAddress: return "address-in-address";
    case Pattern::Random: return "random";
    case Pattern::Retention: return "retention";
  }
  return "unknown";
}

// mix32 is the splitmix64 finaliser, truncated: cheap, stateless, and well
// enough distributed that adjacent indices share no visible structure.
VRAM_HD inline std::uint32_t mix32(std::uint64_t x) {
  x += 0x9E3779B97F4A7C15ull;
  x = (x ^ (x >> 30)) * 0xBF58476D1CE4E5B9ull;
  x = (x ^ (x >> 27)) * 0x94D049BB133111EBull;
  x ^= x >> 31;
  return static_cast<std::uint32_t>(x);
}

// expectedWord is what word `index` of the working set holds under one pass.
// `param` is the walking offset, the checkerboard/address phase, or the seed.
VRAM_HD inline std::uint32_t expectedWord(Pattern p, std::uint32_t param, std::uint64_t index) {
  switch (p) {
    case Pattern::WalkingOnes:
      return 1u << static_cast<std::uint32_t>((index + param) & 31u);
    case Pattern::WalkingZeros:
      return ~(1u << static_cast<std::uint32_t>((index + param) & 31u));
    case Pattern::Checkerboard:
      return ((index ^ param) & 1u) ? 0xAAAAAAAAu : 0x55555555u;
    case Pattern::AddressInAddress: {
      // Folded so a working set over 16 GiB (2^32 words) still gives every
      // word a value that depends on its high address bits.
      const std::uint32_t a = static_cast<std::uint32_t>(index) ^ static_cast<std::uint32_t>(index >> 32);
      return (param & 1u) ? ~a : a;
    }
    case Pattern::Random:
    case Pattern::Retention:
      return mix32(index ^ (static_cast<std::uint64_t>(param) << 40));
  }
  return 0;
}

struct Pass {
  Pattern pattern;
  std::uint32_t param;
};

// roundPasses is one round, in order: 32 walking-ones offsets, 32
// walking-zeros offsets, both checkerboard phases, both address phases, one
// random pass, and — when a pause was asked for — one retention pass. The
// seed changes every round so a long run does not write the same random data
// into the same cells forever.
inline std::vector<Pass> roundPasses(std::uint32_t seed, bool retention) {
  std::vector<Pass> out;
  for (std::uint32_t b = 0; b < 32; ++b) out.push_back({Pattern::WalkingOnes, b});
  for (std::uint32_t b = 0; b < 32; ++b) out.push_back({Pattern::WalkingZeros, b});
  out.push_back({Pattern::Checkerboard, 0});
  out.push_back({Pattern::Checkerboard, 1});
  out.push_back({Pattern::AddressInAddress, 0});
  out.push_back({Pattern::AddressInAddress, 1});
  out.push_back({Pattern::Random, seed});
  if (retention) out.push_back({Pattern::Retention, seed ^ 0xA5A5A5A5u});
  return out;
}

// anotherRoundFits says whether a round may start at `now`, given that the
// last one took `lastRound` seconds: only when one more at that pace ends by
// `deadline`. The first round is never asked (it always runs). Starting a
// round that cannot finish overran the window by up to a whole round — 40 s on
// a 4-GPU GB300 tray with ~279 GB HBM per GPU — and past the pod's fixed
// deadline grace, which killed the run before it printed its report.
inline bool anotherRoundFits(double now, double lastRound, double deadline) {
  if (now >= deadline) return false;
  return now + (lastRound > 0.0 ? lastRound : 0.0) <= deadline;
}

// ── fault keys ─────────────────────────────────────────────────────────────
//
// The verify kernel records the FIRST fault in a range with one atomicMin on a
// packed key: the word's index within the range in the high 32 bits, the XOR
// mask in the low 32. The minimum is then the lowest faulting address, and its
// mask travels with it — no second, racy write. That is why a range may hold
// at most 2^32 words (16 GiB); kRangeBytes is far below it.
constexpr std::uint64_t kNoFault = ~0ull;
constexpr std::uint64_t kRangeBytes = 1ull << 30;  // 1 GiB per range
static_assert(kRangeBytes / 4 <= (1ull << 32), "a range must fit the packed fault key");

VRAM_HD inline std::uint64_t packFault(std::uint64_t wordInRange, std::uint32_t mask) {
  return (wordInRange << 32) | mask;
}
inline std::uint64_t faultWord(std::uint64_t key) { return key >> 32; }
inline std::uint32_t faultMask(std::uint64_t key) { return static_cast<std::uint32_t>(key); }

// lowestBit is the index of the lowest set bit of a non-zero mask, -1 for zero.
inline int lowestBit(std::uint32_t mask) {
  if (mask == 0) return -1;
  int b = 0;
  while ((mask & 1u) == 0) {
    mask >>= 1;
    ++b;
  }
  return b;
}

// The counter slots one range carries on the device.
enum : int {
  kSlotMiscompares = 0,  // words that read back wrong
  kSlotBitFlips = 1,     // bits that read back wrong
  kSlotFirstFault = 2,   // packed key, kNoFault when clean
  kSlots = 3,
};

// rangeSizes splits a working set into kRangeBytes ranges, the last one
// shorter. Each range is one allocation and one row of the report.
inline std::vector<std::uint64_t> rangeSizes(std::uint64_t budget) {
  std::vector<std::uint64_t> out;
  while (budget >= kRangeBytes) {
    out.push_back(kRangeBytes);
    budget -= kRangeBytes;
  }
  if (budget > 0) out.push_back(budget);
  return out;
}

// ── per-range tallies and the summary ──────────────────────────────────────

struct RangeTally {
  std::uint64_t offsetBytes = 0;  // within the device's working set
  std::uint64_t lengthBytes = 0;
  std::uint64_t miscompares = 0;
  std::uint64_t bitFlips = 0;
  // The first fault SEEN in time: the earliest pass that faulted, and within
  // it the lowest address. Later passes never overwrite it.
  bool haveFirst = false;
  std::uint64_t firstOffsetBytes = 0;  // within the working set
  std::uint32_t firstMask = 0;
  Pattern firstPattern = Pattern::WalkingOnes;
};

// absorb folds one pass's counters for one range into its tally.
inline void absorb(RangeTally *t, const std::uint64_t counters[kSlots], const Pass &p) {
  t->miscompares += counters[kSlotMiscompares];
  t->bitFlips += counters[kSlotBitFlips];
  if (!t->haveFirst && counters[kSlotFirstFault] != kNoFault) {
    t->haveFirst = true;
    t->firstOffsetBytes = t->offsetBytes + faultWord(counters[kSlotFirstFault]) * 4;
    t->firstMask = faultMask(counters[kSlotFirstFault]);
    t->firstPattern = p.pattern;
  }
}

struct Summary {
  std::uint64_t miscompares = 0;
  std::uint64_t bitFlips = 0;
  int faultyRanges = 0;
  bool haveFirst = false;
  std::uint64_t firstOffsetBytes = 0;
  std::uint32_t firstMask = 0;
  Pattern firstPattern = Pattern::WalkingOnes;
};

// summarize totals the ranges. The first fault reported is the lowest-address
// range's first fault — ranges are verified in address order within a pass,
// so across ranges "first" means lowest offset, which is the stable answer two
// runs on the same part can agree on.
inline Summary summarize(const std::vector<RangeTally> &ranges) {
  Summary s;
  for (const auto &r : ranges) {
    s.miscompares += r.miscompares;
    s.bitFlips += r.bitFlips;
    if (r.miscompares > 0) s.faultyRanges++;
    if (r.haveFirst && (!s.haveFirst || r.firstOffsetBytes < s.firstOffsetBytes)) {
      s.haveFirst = true;
      s.firstOffsetBytes = r.firstOffsetBytes;
      s.firstMask = r.firstMask;
      s.firstPattern = r.firstPattern;
    }
  }
  return s;
}

// rangeLine is the human-readable report of one faulty range.
//
// It contains NO '=' character, deliberately: pkg/runner splits every stdout
// line on its first '=' with last-occurrence-wins, so a diagnostic line shaped
// like key=value would be stored as a metric — or overwrite one. The test
// asserts it.
inline std::string rangeLine(int device, const RangeTally &r) {
  char buf[320];
  if (r.haveFirst) {
    std::snprintf(buf, sizeof(buf),
                  "# vram-pattern device %d range [0x%llx, 0x%llx): %llu word(s) miscompared, %llu bit(s) "
                  "flipped; first at +0x%llx, xor mask 0x%08x (bit %d), under %s",
                  device, static_cast<unsigned long long>(r.offsetBytes),
                  static_cast<unsigned long long>(r.offsetBytes + r.lengthBytes),
                  static_cast<unsigned long long>(r.miscompares), static_cast<unsigned long long>(r.bitFlips),
                  static_cast<unsigned long long>(r.firstOffsetBytes), r.firstMask, lowestBit(r.firstMask),
                  patternName(r.firstPattern));
  } else {
    std::snprintf(buf, sizeof(buf),
                  "# vram-pattern device %d range [0x%llx, 0x%llx): %llu word(s) miscompared, %llu bit(s) flipped",
                  device, static_cast<unsigned long long>(r.offsetBytes),
                  static_cast<unsigned long long>(r.offsetBytes + r.lengthBytes),
                  static_cast<unsigned long long>(r.miscompares), static_cast<unsigned long long>(r.bitFlips));
  }
  return buf;
}

}  // namespace vrampattern
}  // namespace burnin

#endif  // BURNIN_VRAM_PATTERN_H
