// gfx_precision.h — which precision cells an AMD part can run, and which of
// them THIS image implements.
//
// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.
//
// HIP-FREE ON PURPOSE, for the reason precision.h gives: every decision that
// can produce a wrong VERDICT lives where a plain C++ test can drive it
// (gfx_precision_test.cc, run by runners/cxxtests_test.go under `make test`).
//
// precision.h is shared byte-for-byte with runners/gemm-sweep, so the two
// vendors parse the `precision` axis identically and judge a window with the
// same judgeWindow. What it cannot share is its compute-capability table: AMD
// names targets rather than numbering them, and the matrix instructions do not
// arrive in one ordered sequence the way NVIDIA's tensor-core generations do
// (gfx950 has fp4 and dropped tf32; gfx942 has tf32 and no fp4). So this file
// answers per TARGET, from an explicit list, and a target it does not list is
// refused rather than guessed at.
//
// FOUR QUESTIONS, NEVER COLLAPSED — the order is load-bearing:
//
//   1. Is the target one this table knows?        no  -> Refuse (Error, 3)
//   2. Does the PART have a native path for it?    no  -> Skip   (exit 2)
//   3. Does this IMAGE carry code for the part?    no  -> Error  (exit 3)
//      (gfx_offload.h, the shared offload-list gate)
//   4. Does this SOURCE implement that path?       no  -> Error  (exit 3)
//
// 2 comes before 3 and 4 for precision.h's reason: a shortfall of the silicon
// outranks any statement about the image. fp8 on an MI200 is a Skip even if the
// image was also built without gfx90a, because fp8 acceptance genuinely does
// not apply to that part. 3 and 4 are never a Skip: fp4 on an MI355 is a
// precision the part HAS, and reporting "does not apply" would certify a fleet
// as exempt from a capability nobody measured.

#ifndef BURNIN_GEMM_SWEEP_GFX_PRECISION_H
#define BURNIN_GEMM_SWEEP_GFX_PRECISION_H

#include <string>

#include "gfx_offload.h"
#include "precision.h"

namespace burnin {
namespace gfxprec {

// Path is the kernel this source runs for one (precision, target) cell.
enum class Path {
	None,        // this source has no kernel for the cell
	Simt,        // plain vector-ALU arithmetic, every target
	WmmaGfx11,   // RDNA3 / RDNA3.5 WMMA, wave32
	MfmaBf16,    // CDNA2+ v_mfma_f32_16x16x16_bf16 (the "_1k" form), wave64
	MfmaFp8,     // CDNA3+ v_mfma_f32_16x16x32_fp8_fp8, wave64
	MfmaXf32,    // CDNA3 v_mfma_f32_16x16x8_xf32, wave64
};

inline const char *pathName(Path p) {
	switch (p) {
	case Path::None: return "none";
	case Path::Simt: return "simt";
	case Path::WmmaGfx11: return "wmma_f32_16x16x16_bf16_w32";
	case Path::MfmaBf16: return "mfma_f32_16x16x16bf16_1k";
	case Path::MfmaFp8: return "mfma_f32_16x16x32_fp8_fp8";
	case Path::MfmaXf32: return "mfma_f32_16x16x8_xf32";
	}
	return "none";
}

// waveSize is the wavefront a Path's kernel is written for. The MFMA paths are
// wave64 (CDNA's only mode); the WMMA path is the gfx11 wave32 form; the SIMT
// kernel is written per thread and runs under either.
inline int waveSize(Path p) {
	switch (p) {
	case Path::WmmaGfx11: return 32;
	case Path::MfmaBf16:
	case Path::MfmaFp8:
	case Path::MfmaXf32: return 64;
	case Path::None:
	case Path::Simt: return 0;
	}
	return 0;
}

// Arch is one row of the table: what the part has, per precision, and which
// kernel this source runs for it. `has*` are claims about AMD SILICON — each
// one decides a Skip, so each is the documented ISA, not a preference.
struct Arch {
	const char *name;
	bool fp4, fp8, bf16, tf32;  // fp64 is native on every row: see below
	Path fp8Path, bf16Path, tf32Path;
	// No fp4Path: no row implements fp4 yet (see the gfx950 row).
};

// The table. FP64 is not a column because every part here executes doubles in
// its vector ALUs; the fp64 cell is SIMT everywhere, exactly as the NVIDIA cell
// is SIMT on the parts it targets (precision.h's minimumComputeCapability
// returns 0 for it for the same reason). On CDNA that measures the vector FP64
// path, not the FP64 MFMA path — see the README.
//
//   gfx900/906   Vega (GCN5): no matrix instructions at all
//   gfx908       MI100 (CDNA1): MFMA bf16 in its original, pre-"_1k" form only
//   gfx90a       MI200 (CDNA2): MFMA bf16_1k; no fp8, no xf32
//   gfx940-942   MI300 (CDNA3): MFMA bf16_1k, fp8 (FNUZ e4m3), xf32
//   gfx950       MI350/MI355 (CDNA4): bf16, fp8 (OCP e4m3), MX fp4; xf32 REMOVED
//   gfx10xx      RDNA1/2: no matrix instructions
//   gfx11xx      RDNA3/3.5: WMMA f16/bf16/iu8/iu4; no fp8
//   gfx120x      RDNA4: WMMA adds fp8; a different builtin family (_gfx12)
const Arch kArchs[] = {
    // name       fp4    fp8    bf16   tf32   fp8Path        bf16Path         tf32Path
    {"gfx900",  false, false, false, false, Path::None,    Path::None,      Path::None},
    {"gfx906",  false, false, false, false, Path::None,    Path::None,      Path::None},
    {"gfx908",  false, false, true,  false, Path::None,    Path::None,      Path::None},
    {"gfx90a",  false, false, true,  false, Path::None,    Path::MfmaBf16,  Path::None},
    {"gfx940",  false, true,  true,  true,  Path::MfmaFp8, Path::MfmaBf16,  Path::MfmaXf32},
    {"gfx941",  false, true,  true,  true,  Path::MfmaFp8, Path::MfmaBf16,  Path::MfmaXf32},
    {"gfx942",  false, true,  true,  true,  Path::MfmaFp8, Path::MfmaBf16,  Path::MfmaXf32},
    {"gfx950",  true,  true,  true,  false, Path::MfmaFp8, Path::MfmaBf16,  Path::None},
    {"gfx1010", false, false, false, false, Path::None,    Path::None,      Path::None},
    {"gfx1011", false, false, false, false, Path::None,    Path::None,      Path::None},
    {"gfx1012", false, false, false, false, Path::None,    Path::None,      Path::None},
    {"gfx1030", false, false, false, false, Path::None,    Path::None,      Path::None},
    {"gfx1031", false, false, false, false, Path::None,    Path::None,      Path::None},
    {"gfx1032", false, false, false, false, Path::None,    Path::None,      Path::None},
    {"gfx1034", false, false, false, false, Path::None,    Path::None,      Path::None},
    {"gfx1035", false, false, false, false, Path::None,    Path::None,      Path::None},
    {"gfx1036", false, false, false, false, Path::None,    Path::None,      Path::None},
    {"gfx1100", false, false, true,  false, Path::None,    Path::WmmaGfx11, Path::None},
    {"gfx1101", false, false, true,  false, Path::None,    Path::WmmaGfx11, Path::None},
    {"gfx1102", false, false, true,  false, Path::None,    Path::WmmaGfx11, Path::None},
    {"gfx1103", false, false, true,  false, Path::None,    Path::WmmaGfx11, Path::None},
    {"gfx1150", false, false, true,  false, Path::None,    Path::WmmaGfx11, Path::None},
    {"gfx1151", false, false, true,  false, Path::None,    Path::WmmaGfx11, Path::None},
    {"gfx1152", false, false, true,  false, Path::None,    Path::WmmaGfx11, Path::None},
    {"gfx1153", false, false, true,  false, Path::None,    Path::WmmaGfx11, Path::None},
    {"gfx1200", false, true,  true,  false, Path::None,    Path::None,      Path::None},
    {"gfx1201", false, true,  true,  false, Path::None,    Path::None,      Path::None},
};

// lookup finds the row for a target as HIP reports it ("gfx942:sramecc+:xnack-"
// included), comparing PARSED identities so feature flags never matter.
inline const Arch *lookup(const char *gcnArchName) {
	const gfxoffload::Target dev = gfxoffload::parse(gcnArchName);
	if (!dev.valid) return nullptr;
	for (const Arch &a : kArchs) {
		if (gfxoffload::parse(a.name).sameAs(dev)) return &a;
	}
	return nullptr;
}

// partHas answers question 2 for a known row.
inline bool partHas(const Arch &a, Precision p) {
	switch (p) {
	case Precision::FP4: return a.fp4;
	case Precision::FP8: return a.fp8;
	case Precision::BF16: return a.bf16;
	case Precision::TF32: return a.tf32;
	case Precision::FP64: return true;
	case Precision::Unknown: return false;
	}
	return false;
}

// pathFor answers question 4 for a known row.
inline Path pathFor(const Arch &a, Precision p) {
	switch (p) {
	case Precision::FP4: return Path::None;
	case Precision::FP8: return a.fp8Path;
	case Precision::BF16: return a.bf16Path;
	case Precision::TF32: return a.tf32Path;
	case Precision::FP64: return Path::Simt;
	case Precision::Unknown: return Path::None;
	}
	return Path::None;
}

enum class Outcome {
	Run,
	Skip,           // the part has no native path for this precision
	UnknownTarget,  // not a target this table lists — unjudged, never a Skip
	NotBuilt,       // the image carries no device code for this part
	Unimplemented,  // the part has it; this source has no kernel for it
	UnknownPrecision,
};

struct Decision {
	Outcome outcome = Outcome::UnknownTarget;
	Path path = Path::None;
	std::string reason;  // empty for Run; no marker prefix — main() owns that
};

// decide asks the four questions in order. builtTargets is the offload list
// baked in at build time (gfx_offload.h's kBuiltTargets).
inline Decision decide(Precision p, const char *gcnArchName, const char *builtTargets) {
	Decision d;
	const std::string arch = gcnArchName == nullptr ? "" : gcnArchName;
	if (p == Precision::Unknown) {
		d.outcome = Outcome::UnknownPrecision;
		d.reason = "the precision was not recognised; nothing was measured";
		return d;
	}
	const Arch *row = lookup(gcnArchName);
	if (row == nullptr) {
		d.outcome = Outcome::UnknownTarget;
		d.reason = std::string("this runner's precision table does not list the target '") + arch +
		           "', so whether " + precisionName(p) +
		           " applies to it is unknown — the part is UNJUDGED rather than skipped";
		return d;
	}
	if (!partHas(*row, p)) {
		d.outcome = Outcome::Skip;
		d.reason = std::string(precisionName(p)) + " has no native matrix or vector path on " +
		           row->name +
		           " — the test does not apply to this hardware and the part is NOT failed";
		return d;
	}
	if (const std::string why = gfxoffload::refusal(builtTargets, gcnArchName); !why.empty()) {
		d.outcome = Outcome::NotBuilt;
		d.reason = why + "; the part is UNJUDGED — this is a statement about which image was "
		                 "pinned, never about the hardware";
		return d;
	}
	const Path path = pathFor(*row, p);
	if (path == Path::None) {
		d.outcome = Outcome::Unimplemented;
		d.reason = std::string(row->name) + " has a native " + precisionName(p) +
		           " path and this image has no kernel for it, so nothing was measured and the "
		           "part is UNJUDGED — the cell is a gap in this runner, not a property of the part";
		return d;
	}
	d.outcome = Outcome::Run;
	d.path = path;
	return d;
}

}  // namespace gfxprec
}  // namespace burnin

#endif  // BURNIN_GEMM_SWEEP_GFX_PRECISION_H
