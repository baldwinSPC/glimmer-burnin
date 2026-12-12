// gfx_precision_test.cc — the AMD precision table and its four-question order.
//
// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.
//
// Compiled and run by runners/cxxtests_test.go under `make test`:
//   c++ -std=c++17 -O1 -Wall -Wextra -o gfx_precision_test gfx_precision_test.cc
//
// Every branch here decides between Skip (the test does not apply), Error (the
// part is unjudged) and Run — and the expensive mistake is a Skip for a part
// that HAS the precision, which certifies a fleet as exempt from something
// nobody measured.

#include "gfx_precision.h"

#include <cstdio>
#include <set>
#include <string>

using burnin::Precision;
using burnin::gfxprec::Outcome;
using burnin::gfxprec::Path;

static int failures = 0;

static void check(bool ok, const std::string &what) {
	if (!ok) {
		std::printf("FAIL: %s\n", what.c_str());
		++failures;
	}
}

static const char *kMainTargets = "gfx1151 gfx1100 gfx942";
static const char *kWideTargets = "gfx90a gfx942 gfx950 gfx1151 gfx1100 gfx1201";

static void expect(Precision p, const char *arch, const char *built, Outcome want, Path wantPath,
                   const std::string &why) {
	const auto d = burnin::gfxprec::decide(p, arch, built);
	check(d.outcome == want, std::string(burnin::precisionName(p)) + " on " + arch + ": " + why);
	if (want == Outcome::Run) {
		check(d.path == wantPath, std::string(burnin::precisionName(p)) + " on " + arch +
		                              " ran " + burnin::gfxprec::pathName(d.path) + ", want " +
		                              burnin::gfxprec::pathName(wantPath));
		check(d.reason.empty(), std::string("a Run carries no reason: ") + arch);
	} else {
		check(!d.reason.empty(), std::string("a non-Run must say why: ") + arch);
	}
}

static void testNamedCells() {
	// MI300X, the CDNA part this image is built for today.
	expect(Precision::BF16, "gfx942:sramecc+:xnack-", kMainTargets, Outcome::Run, Path::MfmaBf16, "bf16 MFMA");
	expect(Precision::FP8, "gfx942:sramecc+:xnack-", kMainTargets, Outcome::Run, Path::MfmaFp8, "fp8 MFMA");
	expect(Precision::TF32, "gfx942", kMainTargets, Outcome::Run, Path::MfmaXf32, "xf32 MFMA");
	expect(Precision::FP64, "gfx942", kMainTargets, Outcome::Run, Path::Simt, "fp64 SIMT");
	expect(Precision::FP4, "gfx942", kMainTargets, Outcome::Skip, Path::None, "MI300 has no fp4");

	// Strix Halo and RDNA3.
	expect(Precision::BF16, "gfx1151", kMainTargets, Outcome::Run, Path::WmmaGfx11, "bf16 WMMA");
	expect(Precision::BF16, "gfx1100", kMainTargets, Outcome::Run, Path::WmmaGfx11, "bf16 WMMA");
	expect(Precision::FP64, "gfx1151", kMainTargets, Outcome::Run, Path::Simt, "fp64 SIMT");
	expect(Precision::FP8, "gfx1151", kMainTargets, Outcome::Skip, Path::None, "RDNA3.5 has no fp8 WMMA");
	expect(Precision::TF32, "gfx1151", kMainTargets, Outcome::Skip, Path::None, "no tf32 on RDNA");
	expect(Precision::FP4, "gfx1100", kMainTargets, Outcome::Skip, Path::None, "no fp4 on RDNA3");

	// MI200: the part question outranks the image question.
	expect(Precision::FP8, "gfx90a", kMainTargets, Outcome::Skip, Path::None,
	       "fp8 on MI200 is a Skip even though the image also lacks gfx90a");
	expect(Precision::BF16, "gfx90a", kMainTargets, Outcome::NotBuilt, Path::None,
	       "bf16 on MI200 with no gfx90a code is an Error, never a Skip");
	expect(Precision::BF16, "gfx90a:sramecc+:xnack-", kWideTargets, Outcome::Run, Path::MfmaBf16,
	       "bf16 on MI200 once the image carries gfx90a");

	// MI355: fp4 is a capability the part HAS.
	expect(Precision::FP4, "gfx950", kMainTargets, Outcome::NotBuilt, Path::None,
	       "fp4 on MI355 without gfx950 code is an Error");
	expect(Precision::FP4, "gfx950", kWideTargets, Outcome::Unimplemented, Path::None,
	       "fp4 on MI355 is unimplemented here — an Error, never a Skip");
	expect(Precision::TF32, "gfx950", kWideTargets, Outcome::Skip, Path::None, "CDNA4 removed xf32");
	expect(Precision::FP8, "gfx950", kWideTargets, Outcome::Run, Path::MfmaFp8, "fp8 MFMA on CDNA4");

	// RDNA4 has fp8 and bf16 WMMA in a builtin family this source does not use.
	expect(Precision::FP8, "gfx1201", kWideTargets, Outcome::Unimplemented, Path::None, "gfx12 fp8 WMMA");
	expect(Precision::BF16, "gfx1201", kWideTargets, Outcome::Unimplemented, Path::None, "gfx12 bf16 WMMA");

	// MI100's bf16 MFMA is the pre-_1k form, which this source does not issue.
	expect(Precision::BF16, "gfx908", "gfx908", Outcome::Unimplemented, Path::None, "gfx908 bf16");

	// Targets the table does not know are refused, never guessed at.
	expect(Precision::BF16, "gfx1250", kWideTargets, Outcome::UnknownTarget, Path::None, "unlisted target");
	expect(Precision::FP64, "", kWideTargets, Outcome::UnknownTarget, Path::None, "empty target");
	expect(Precision::FP64, "sm_90", kWideTargets, Outcome::UnknownTarget, Path::None, "not an AMD target");
	expect(Precision::Unknown, "gfx942", kMainTargets, Outcome::UnknownPrecision, Path::None, "unknown precision");

	// A hand-built binary with no offload list is refused, not launched.
	expect(Precision::BF16, "gfx942", "", Outcome::NotBuilt, Path::None, "no baked-in offload list");
}

// Exhaustive over the table: the invariants every row must hold.
static void testEveryRow() {
	std::set<std::string> seen;
	for (const auto &a : burnin::gfxprec::kArchs) {
		const std::string name = a.name;
		check(gfxoffload::parse(a.name).valid, name + " does not parse as a target");
		check(seen.insert(name).second, name + " is listed twice");
		const int major = gfxoffload::parse(a.name).major;

		for (Precision p : burnin::everyPrecision()) {
			const std::string cell = std::string(burnin::precisionName(p)) + " on " + name;
			// Built for exactly this target, so question 3 always passes.
			const auto d = burnin::gfxprec::decide(p, a.name, a.name);
			const bool has = burnin::gfxprec::partHas(a, p);
			if (!has) {
				check(d.outcome == Outcome::Skip, cell + ": a part without the precision must Skip");
				continue;
			}
			check(d.outcome != Outcome::Skip, cell + ": a part WITH the precision must never Skip");
			check(d.outcome == Outcome::Run || d.outcome == Outcome::Unimplemented,
			      cell + ": a built, known part either runs or is unimplemented");
			if (d.outcome != Outcome::Run) continue;

			// A kernel is only ever chosen for the family whose instructions it issues.
			const int wave = burnin::gfxprec::waveSize(d.path);
			if (d.path == Path::Simt) continue;
			if (major == 11) {
				check(d.path == Path::WmmaGfx11 && wave == 32, cell + ": gfx11 runs only the wave32 WMMA path");
			} else if (major == 9) {
				check(wave == 64 && d.path != Path::WmmaGfx11, cell + ": gfx9 runs only wave64 MFMA paths");
			} else {
				check(false, cell + ": a matrix path was chosen for a family with no kernel");
			}
		}
		check(burnin::gfxprec::decide(Precision::FP64, a.name, a.name).outcome == Outcome::Run,
		      name + ": fp64 runs on every listed part");
	}
}

int main() {
	testNamedCells();
	testEveryRow();
	if (failures != 0) {
		std::printf("%d failure(s)\n", failures);
		return 1;
	}
	std::printf("gfx_precision: every cell decided as documented\n");
	return 0;
}
