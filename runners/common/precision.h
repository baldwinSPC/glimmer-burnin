// precision.h — which precision this execution runs, and whether the part in
// front of us can run it.
//
// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.
//
// CUDA-FREE ON PURPOSE, and this is the same lesson compute-smoke's arch_match.h
// records: the part of a GPU runner worth unit-testing is never the part that
// needs a GPU. Every decision that can produce a wrong VERDICT lives here —
// which precision was asked for, whether this part supports it, and what to say
// when it does not — so it can be driven exhaustively by a plain C++ test under
// `make test`, on a laptop, with no accelerator anywhere.
//
// The GEMM itself is in gemm_sweep.cu and needs silicon. The judgements do not.

#ifndef BURNIN_GEMM_SWEEP_PRECISION_H
#define BURNIN_GEMM_SWEEP_PRECISION_H

#include <cstddef>
#include <string>
#include <vector>

namespace burnin {

// Precision is what this execution measures. One cell of the sweep.
enum class Precision {
  Unknown,  // the axis value was not recognised — never guessed at
  FP4,      // block-scaled NVFP4, tensor core
  FP8,      // e4m3, tensor core
  BF16,     // tensor core
  TF32,     // tensor core, fed by FP32 inputs
  FP64,     // CUDA core on most parts, and a different unit entirely
};

// Scope is what this binary should do about the part it landed on.
//
// The three outcomes map onto the runner contract exactly, and the mapping is
// the whole reason this header exists as a separate testable unit:
//
//   Run    -> measure, then exit 0 or 1 on what was measured
//   Skip   -> exit 2 WITH a GEMM_SWEEP_SKIP marker: the test does not apply
//   Refuse -> exit 3: we cannot measure, so the part is UNJUDGED
enum class Scope {
  Run,
  Skip,
  Refuse,
};

// The exit contract, written where a test can reach it and gemm_sweep.cu can
// consume it. The full mapping, and why each row is what it is:
//
//   | exit | meaning                                                        |
//   |------|----------------------------------------------------------------|
//   |  0   | measured, and the part met the bar                             |
//   |  1   | MEASURED AND FELL SHORT — a hardware verdict, NEVER retried    |
//   |  2   | does not apply, ONLY with a GEMM_SWEEP_SKIP: marker on stdout  |
//   |  3   | the measurement did not happen; the part is UNJUDGED, retried  |
//
// Exit 1 permanently indicts a node with the retry budget unspent, so it
// belongs ONLY to something this test measured about the silicon: NaN/Inf in
// the device output, an all-zero device output, a result outside tolerance.
// Everything that stopped the measurement from happening — no usable device, a
// wrong-arch image, a CUDA runtime error, an allocation failure, a failure to
// build the reference — is exit 3, or a DECLARED exit 2 where the shortfall is
// a positively established property of the part. compute-smoke shipped v0.1.0
// reporting three failures-to-measure as exit 1; a sweep has strictly more
// error surface per precision, so the mapping is pinned here where collapsing
// it means editing a table rather than mis-picking a return in one call site.
constexpr int kExitPass = 0;
constexpr int kExitFail = 1;
constexpr int kExitSkip = 2;
constexpr int kExitError = 3;

// parsePrecision reads the `precision` variant axis.
//
// It NEVER guesses. An unrecognised value returns Unknown, which the caller
// turns into exit 3 — because running some other precision would produce a
// measurement gated by thresholds written for the one that was asked for, and
// an FP4 tolerance applied to an FP64 result accepts a broken part while an
// FP64 tolerance applied to FP4 condemns a working one.
//
// Case-insensitive and whitespace-tolerant: how an author capitalises a YAML
// value is not a reason to leave hardware unmeasured.
inline Precision parsePrecision(const std::string& raw) {
  // Trimmed at the ENDS only, and lower-cased. Internal whitespace is not a
  // formatting variation — "f p 4" is a different string from "fp4", and
  // collapsing it would let a typo resolve silently to a real precision. A first
  // version stripped every space and the exhaustive test caught it.
  auto isSpace = [](char c) { return c == ' ' || c == '\t' || c == '\n' || c == '\r'; };
  std::size_t begin = 0, end = raw.size();
  while (begin < end && isSpace(raw[begin])) ++begin;
  while (end > begin && isSpace(raw[end - 1])) --end;

  std::string v;
  v.reserve(end - begin);
  for (std::size_t i = begin; i < end; ++i) {
    const char c = raw[i];
    v += static_cast<char>(c >= 'A' && c <= 'Z' ? c - 'A' + 'a' : c);
  }
  if (v == "fp4" || v == "nvfp4") return Precision::FP4;
  if (v == "fp8" || v == "e4m3") return Precision::FP8;
  if (v == "bf16" || v == "bfloat16") return Precision::BF16;
  if (v == "tf32") return Precision::TF32;
  if (v == "fp64" || v == "double") return Precision::FP64;
  return Precision::Unknown;
}

inline const char* precisionName(Precision p) {
  switch (p) {
    case Precision::FP4: return "fp4";
    case Precision::FP8: return "fp8";
    case Precision::BF16: return "bf16";
    case Precision::TF32: return "tf32";
    case Precision::FP64: return "fp64";
    case Precision::Unknown: return "unknown";
  }
  return "unknown";
}

// everyPrecision is the closed list, for a test that means to be exhaustive.
//
// Unknown is deliberately absent: it is not a precision, it is the absence of
// one, and a test sweeping "every precision" should not have to special-case it.
inline std::vector<Precision> everyPrecision() {
  return {Precision::FP4, Precision::FP8, Precision::BF16,
          Precision::TF32, Precision::FP64};
}

// minimumComputeCapability is the first architecture whose TENSOR CORES
// implement this precision natively, as (major * 10 + minor).
//
// These are the thresholds that decide a Skip, so each is a claim about NVIDIA
// silicon rather than a preference:
//
//   FP4  — block-scaled NVFP4 arrives with Blackwell: SM100 (B200/GB200) and
//          SM120/SM121 (consumer Blackwell, GB10). CC 10.0.
//   FP8  — Hopper, CC 9.0.
//   BF16 — Ampere, CC 8.0.
//   TF32 — Ampere, CC 8.0.
//   FP64 — every CUDA-capable part this project will ever see has doubles. The
//          RATE varies enormously between datacentre and consumer parts, which
//          is a threshold-authoring problem and not a support question: the
//          instruction exists, so the test applies and must not skip.
//
// Returning 0 means "every part supports this", which is why FP64 is 0 rather
// than some low number that could drift.
inline int minimumComputeCapability(Precision p) {
  switch (p) {
    case Precision::FP4: return 100;
    case Precision::FP8: return 90;
    case Precision::BF16: return 80;
    case Precision::TF32: return 80;
    case Precision::FP64: return 0;
    case Precision::Unknown: return 0;
  }
  return 0;
}

// scopeOf decides what to do, from the axis value and the part's compute
// capability.
//
// The ORDER of these checks is load-bearing. An unrecognised precision is
// refused BEFORE the capability is consulted, because "we do not know what you
// asked for" is true whatever silicon is in the box — and reporting Skip for it
// would tell the operator the test does not apply to this hardware, which is a
// claim about the part that nobody established.
inline Scope scopeOf(Precision p, int computeCapability) {
  if (p == Precision::Unknown) return Scope::Refuse;
  // A capability we could not read is not a capability of zero. Refusing is the
  // honest outcome: a zero would compare below every minimum and report a Skip
  // on every part, which reads as "this fleet does not support FP8" when what
  // actually happened is that the runtime query failed.
  if (computeCapability <= 0) return Scope::Refuse;
  if (computeCapability < minimumComputeCapability(p)) return Scope::Skip;
  return Scope::Run;
}

// skipMessage is what the operator stores when this part is out of scope.
//
// It names the precision, what the part reports, and what the precision needs —
// because the reader of a stored Skip months later has none of that context, and
// "not supported" alone cannot be acted on.
inline std::string skipMessage(Precision p, int computeCapability) {
  const int need = minimumComputeCapability(p);
  return std::string("GEMM_SWEEP_SKIP: ") + precisionName(p) +
         " needs compute capability " + std::to_string(need / 10) + "." +
         std::to_string(need % 10) + " or newer for a native tensor-core path, and this part " +
         "reports " + std::to_string(computeCapability / 10) + "." +
         std::to_string(computeCapability % 10) +
         " — the test does not apply to this hardware and the part is NOT failed";
}

// refuseMessage is what the operator stores when we could not measure at all.
inline std::string refuseMessage(Precision p, const std::string& raw, int computeCapability) {
  if (p == Precision::Unknown) {
    return std::string("GEMM_SWEEP_ERROR: BURNIN_VARIANT_PRECISION=\"") + raw +
           "\" is not a precision this runner knows (fp4, fp8, bf16, tf32, fp64). "
           "Refusing rather than measuring something else: a result gated by thresholds "
           "written for a different precision is worse than no result — an fp4 tolerance "
           "accepts a broken part at fp64, and an fp64 tolerance condemns a working one at fp4";
  }
  return std::string("GEMM_SWEEP_ERROR: could not read this device's compute capability (got ") +
         std::to_string(computeCapability) +
         "), so whether " + precisionName(p) +
         " applies to it is unknown — the part is UNJUDGED rather than skipped";
}

// ── the verdict over a measured window ───────────────────────────────────────
//
// Pure and CUDA-free so it can be driven without a GPU: this is the ONE place
// exit 0 and exit 1 are told apart, which makes it the most expensive logic in
// the runner to get wrong — and the .cu it would otherwise live in cannot be
// executed by any test in this repository.
enum class Judgement {
  Pass,
  FailNonfinite,     // NaN/Inf in the device output — needs no reference at all
  ErrorNoYardstick,  // the HOST reference came out degenerate: nothing measured
  FailAllZeros,      // the device wrote nothing but zeros
  FailMismatch,      // outside tolerance against the reference
};

// judgeWindow orders its checks deliberately, and the order is load-bearing:
//
//   1. Nonfinite device output is a self-contained measurement of the part, so
//      it is judged before anything that could go wrong with the yardstick.
//   2. A degenerate reference is OUR failure, not the part's — max relative
//      error is INFINITY by construction off the back of it, so the tolerance
//      check below would fire and condemn a node because the harness could not
//      build a comparison. It is an Error, checked before both verdicts that
//      rely on the reference.
//   3. The tolerance check is written !(x <= tol) rather than (x > tol) so a
//      NaN relative error FAILS CLOSED: NaN compares false against everything,
//      and the other spelling would wave it through as a pass.
inline Judgement judgeWindow(long long nonfiniteCount, double maxAbsRef, double sumAbsFirst,
                             double maxRelError, double tolerance) {
  if (nonfiniteCount != 0) return Judgement::FailNonfinite;
  if (maxAbsRef <= 0.0) return Judgement::ErrorNoYardstick;
  if (sumAbsFirst <= 0.0) return Judgement::FailAllZeros;
  if (!(maxRelError <= tolerance)) return Judgement::FailMismatch;
  return Judgement::Pass;
}

// ── does the arch this binary was built for cover the part in front of it? ───
//
// The CUDA runtime does not answer this reliably, and the direction it misses
// is the dangerous one. The loader refuses an sm_121a cubin on a CC 12.0 part
// outright — that direction was always caught. But SM121 is binary-compatible
// with SM120, so an sm_120a image LOADS on a CC 12.1 GB10 and trips a
// device-side assert inside the kernel, which reaches the operator as a bare
// "device-side assert triggered" under several hundred lines of CUTLASS
// template text. compute-smoke measured exactly that on real hardware, which is
// why the question is answered HERE, from the arch string baked in at build
// time and the capability the device reported, BEFORE anything is launched.
//
// Mismatch is an ERROR, never a Skip: reporting it as out-of-scope hardware
// would tell a whole fleet that acceptance does not apply to it when the truth
// is that somebody pinned the wrong tag.
enum class ArchCover {
  Covers,
  Mismatch,  // positively established: this binary has no code for this part
  Unknown,   // the arch string is not one we can reason about; run on and let
             // the runtime speak, exactly as a hand-built binary always did
};

// archCovers reads a gencode string ("sm_121a", "sm_120f", "sm_90") against a
// compute capability as (major*10 + minor).
//
//   sm_NNNa  — a cubin for that capability ONLY, no PTX: exact match required.
//   sm_NNNf  — the family form: same major, that minor or newer.
//   sm_NNN   — a plain cubin: binary-compatible forward within the major.
//
// Conservative by construction: a string it cannot parse, or a capability that
// was never read, answers Unknown rather than Mismatch — this gate may only
// refuse on what it positively established.
inline ArchCover archCovers(const std::string& builtArch, int computeCapability) {
  if (computeCapability <= 0) return ArchCover::Unknown;
  if (builtArch.rfind("sm_", 0) != 0) return ArchCover::Unknown;
  std::size_t i = 3;
  int built = 0, digits = 0;
  while (i < builtArch.size() && builtArch[i] >= '0' && builtArch[i] <= '9') {
    built = built * 10 + (builtArch[i] - '0');
    ++i;
    ++digits;
  }
  // A capability below 2 digits ("sm_9") names no real part; do not guess.
  if (digits < 2 || digits > 3) return ArchCover::Unknown;
  const std::string suffix = builtArch.substr(i);
  if (suffix == "a") {
    return computeCapability == built ? ArchCover::Covers : ArchCover::Mismatch;
  }
  if (suffix == "f" || suffix.empty()) {
    const bool sameMajor = computeCapability / 10 == built / 10;
    return (sameMajor && computeCapability >= built) ? ArchCover::Covers : ArchCover::Mismatch;
  }
  return ArchCover::Unknown;
}

// ── which KERNEL family this source implements (#651) ────────────────────────
//
// gemm_sweep.cu is one source built into two images. Its fp4 and fp8 cells are
// CUTLASS 3.x collective kernels, and those are a different INSTRUCTION PATH per
// family, not a different gencode of one kernel:
//
//   | image            | BURNIN_GEMM_KERNEL_FAMILY | fp4 / fp8 kernel           | parts      |
//   |------------------|---------------------------|----------------------------|------------|
//   | gemm-sweep       | 12 (the default)          | arch::Sm120, mma.sync      | CC 12.0/.1 |
//   | gemm-sweep-sm10x | 10                        | arch::Sm100, tcgen05 + TMEM| CC 10.0/.3 |
//
// The bf16, tf32 and fp64 cells are CUTLASS 2.x Sm80 kernels whose instructions
// exist on both families, so they have no family: whether THIS binary can run
// them on a part is only the cubin question archCovers answers.
//
// The family gate runs BEFORE archCovers for the same reason compute-smoke's
// kernelCovers does: a CC 10.x part fails both against the SM12x image, and only
// this one is actionable. archCovers alone would tell the operator to rebuild
// with CUDA_ARCH=sm_100a, which compiles the Sm120 kernel for a part that cannot
// run it — a loop with no exit.
enum class FamilyCover {
  Covers,
  WrongFamily,  // positively established: this source's kernel is for another family
  NoFamily,     // the cell is not family-specific (bf16, tf32, fp64)
};

// familySpecific names the cells whose kernel is chosen per family.
inline bool familySpecific(Precision p) { return p == Precision::FP4 || p == Precision::FP8; }

// kernelFamilyCovers answers "does this source's kernel for p implement the
// part's tensor-core path". familyMajor is the compute-capability major the
// binary's fp4/fp8 kernels were compiled for (BURNIN_GEMM_KERNEL_FAMILY).
// Called only after scopeOf answered Run, so computeCapability is positive.
inline FamilyCover kernelFamilyCovers(Precision p, int familyMajor, int computeCapability) {
  if (!familySpecific(p)) return FamilyCover::NoFamily;
  return computeCapability / 10 == familyMajor ? FamilyCover::Covers : FamilyCover::WrongFamily;
}

// imageForFamily names the gemm-sweep image whose fp4/fp8 kernels implement a
// compute-capability major, or "" where neither does (Hopper's fp8 would be an
// Sm90 warpgroup kernel, which no gemm-sweep image carries).
inline std::string imageForFamily(int major) {
  if (major == 10) return "gemm-sweep-sm10x";
  if (major == 12) return "gemm-sweep";
  return "";
}

// imageHint is the clause a refusal ends with, naming the image that covers the
// part when one exists. It only ever adds words to a message that is already an
// Error; no verdict depends on it.
inline std::string imageHint(int computeCapability) {
  const std::string img = imageForFamily(computeCapability / 10);
  if (img.empty()) return "";
  return std::string(". For compute capability ") + std::to_string(computeCapability / 10) +
         ".x that is the " + img + " image";
}

// wrongFamilyMessage names the precision, the kernel this image carries, what
// the part reports, and which image (if any) implements the part's path — and
// says plainly that no CUDA_ARCH fixes it, because the tempting rebuild is the
// loop described above.
inline std::string wrongFamilyMessage(Precision p, int familyMajor, int computeCapability) {
  const int devMajor = computeCapability / 10;
  std::string msg = std::string("GEMM_SWEEP_ERROR: this image's ") + precisionName(p) +
                    " kernel is cutlass::arch::Sm" + std::to_string(familyMajor) +
                    "0, for compute capability " + std::to_string(familyMajor) +
                    ".x, and the device reports " + std::to_string(devMajor) + "." +
                    std::to_string(computeCapability % 10) +
                    " — a different tensor-core instruction path, not a different gencode, so "
                    "rebuilding this image with another CUDA_ARCH would not help. Nothing was "
                    "measured and the part is UNJUDGED";
  const std::string img = imageForFamily(devMajor);
  if (!img.empty()) {
    msg += "; run the " + img + " image on it";
  } else {
    msg += std::string("; no gemm-sweep image implements ") + precisionName(p) +
           " for this family yet";
  }
  return msg;
}

// mismatchMessage names the image, the part, and the fix — because the reader
// of a stored Error months later has none of that context, and the runtime's
// own "no kernel image" (or worse, a device-side assert) names neither.
inline std::string mismatchMessage(const std::string& builtArch, int computeCapability) {
  return std::string("GEMM_SWEEP_ERROR: this image was built for ") + builtArch +
         " and the device reports compute capability " +
         std::to_string(computeCapability / 10) + "." + std::to_string(computeCapability % 10) +
         " — this binary has no kernel for that part, so nothing was measured and the part is "
         "UNJUDGED. Pin the gemm-sweep tag built for this part (or rebuild with the matching "
         "CUDA_ARCH); this is a statement about which image was pinned, never about the hardware" +
         imageHint(computeCapability);
}

// problemScale says how many times the verified base problem is replicated along
// M and along N so the timed GEMM fills THIS device (#657). The verification
// problem stays small on purpose — its reference is computed on the host in
// double, O(M*N*K) — so the big problem is the base one with its rows of A and
// columns of B repeated `scale` times. Every element of the big output then
// equals an element of the base reference, which is what lets a device-side
// reduction check ALL of it against a reference that was never computed at the
// big size.
//
// The target is kTilesPerSm waves of 128x128 output tiles per SM: a 1024x1024
// output is 64 tiles, which leaves most of a 132- or 188-SM part idle and makes
// the TFLOP/s figure a statement about launch overhead. The scale is capped
// (kMaxScale) and by memory: the footprint must fit in half of what the device
// reports free, because an allocation failure here would be an Error that says
// nothing about the part. Returns 1 when nothing larger fits — the base problem
// is always valid.
constexpr int kTilesPerSm = 8;
constexpr int kMaxScale = 8;

inline unsigned long long problemFootprintBytes(int scale, long m, long n, long k,
                                                std::size_t abBytes, std::size_t cdBytes) {
  const unsigned long long s = static_cast<unsigned long long>(scale);
  const unsigned long long ab = abBytes;
  const unsigned long long cd = cdBytes;
  return s * (static_cast<unsigned long long>(m) * k + static_cast<unsigned long long>(k) * n) * ab +
         2ULL * s * s * static_cast<unsigned long long>(m) * n * cd +
         static_cast<unsigned long long>(m) * n * sizeof(double);  // the device-side reference
}

inline int problemScale(int smCount, unsigned long long freeBytes, long m, long n, long k,
                        std::size_t abBytes, std::size_t cdBytes) {
  if (smCount <= 0) return 1;
  const long baseTiles = (m / 128) * (n / 128);
  if (baseTiles <= 0) return 1;
  int scale = 1;
  while (scale < kMaxScale && static_cast<long>(scale) * scale * baseTiles <
                                  static_cast<long>(kTilesPerSm) * smCount) {
    ++scale;
  }
  while (scale > 1 && problemFootprintBytes(scale, m, n, k, abBytes, cdBytes) > freeBytes / 2) {
    --scale;
  }
  return scale;
}

// independentSets is how many independent copies of the base problem to run
// concurrently for a cell that cannot be scaled by replication (fp4: its
// block-scale layout is an atom-interleaved blob). The same wave target as
// problemScale — kTilesPerSm waves of 128x128 tiles per SM across all sets —
// capped at kMaxScale*kMaxScale sets (the tile count of a fully scaled
// problem) and by memory: every set's footprint must fit in half of what is
// free. Always at least one.
inline int independentSets(int smCount, unsigned long long freeBytes, long m, long n,
                           unsigned long long perSetBytes) {
  if (smCount <= 0) return 1;
  const long baseTiles = (m / 128) * (n / 128);
  if (baseTiles <= 0) return 1;
  long sets = (static_cast<long>(kTilesPerSm) * smCount + baseTiles - 1) / baseTiles;
  if (sets < 1) sets = 1;
  if (sets > static_cast<long>(kMaxScale) * kMaxScale) sets = static_cast<long>(kMaxScale) * kMaxScale;
  while (sets > 1 && static_cast<unsigned long long>(sets) * perSetBytes > freeBytes / 2) --sets;
  return static_cast<int>(sets);
}

}  // namespace burnin

#endif  // BURNIN_GEMM_SWEEP_PRECISION_H
