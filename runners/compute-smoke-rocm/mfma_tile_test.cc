// mfma_tile_test.cc — the CDNA MFMA path's lane layout, replayed on the host
// against compute-smoke-rocm's own reference.
//
// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.
//
// Plain C++17, no framework, no HIP, no hardware — compiled and run by
// runners/cxxtests_test.go with:
//
//   c++ -std=c++17 -O1 -Wall -Wextra -o mfma_tile_test mfma_tile_test.cc
//
// compute_smoke_rocm.cc's gemmTileF16Mfma / gemmTileBf16Mfma gather their
// fragments with tile_layout.h's mfmaA/mfmaB, issue one
// v_mfma_f32_16x16x16 instruction and scatter with mfmaD. This does the same,
// lane by lane across a wave64, with the instruction EMULATED from its
// documented operand layout, on the runner's own inputs (exactInputValue) and
// against the runner's own referenceGemm — so a wrong lane group or a swapped
// row/column shows up here, not as a FAIL verdict on someone's MI300X.
//
// What this cannot establish is that the silicon's layout is the documented one;
// only a run on a CDNA part does.

#include "gfx_gate.h"
#include "tile_layout.h"
#include "wmma_tile.h"

#include <cstdio>
#include <vector>

namespace tl = burnin::tile;

namespace {

int failures = 0;

void check(bool ok, const char *what) {
	if (!ok) {
		std::fprintf(stderr, "FAIL: %s\n", what);
		failures++;
	}
}

constexpr int kDim = 16;

struct Inputs {
	std::vector<float> a, b, ref;
};

// The runner's own inputs and reference (compute_smoke_rocm.cc).
Inputs makeInputs() {
	Inputs in;
	in.a.resize(kDim * kDim);
	in.b.resize(kDim * kDim);
	in.ref.resize(kDim * kDim);
	for (int i = 0; i < kDim * kDim; i++) in.a[static_cast<size_t>(i)] = burnin::exactInputValue(i);
	for (int i = 0; i < kDim * kDim; i++) in.b[static_cast<size_t>(i)] = burnin::exactInputValue(i + 3);
	burnin::referenceGemm(in.a.data(), in.b.data(), in.ref.data(), kDim, kDim, kDim);
	return in;
}

// emulateMfma replays the wave64 kernel: every lane gathers E elements of A and
// B, the instruction multiplies them as documented (A[row][k] sits in lane
// row + 16*(k/E), element k%E; likewise B by column), and every lane scatters
// its four accumulators.
void testMfmaReplay() {
	const Inputs in = makeInputs();
	constexpr int E = tl::kMfmaBf16PerLane;
	check(tl::mfmaK(E) == kDim, "one 16x16x16 MFMA consumes the whole K");

	float fa[64][E], fb[64][E];
	for (int l = 0; l < 64; l++)
		for (int e = 0; e < E; e++) {
			fa[l][e] = in.a[static_cast<size_t>(tl::mfmaA(0, 0, l, e, E, kDim))];
			fb[l][e] = in.b[static_cast<size_t>(tl::mfmaB(0, 0, l, e, E, kDim))];
		}

	std::vector<float> got(kDim * kDim, burnin::kUnwrittenSentinel);
	std::vector<int> writes(got.size(), 0);
	for (int l = 0; l < 64; l++)
		for (int i = 0; i < tl::kMfmaAccElems; i++) {
			const int row = 4 * (l / 16) + i, col = l % 16;
			float s = 0;
			for (int k = 0; k < kDim; k++) s += fa[row + 16 * (k / E)][k % E] * fb[col + 16 * (k / E)][k % E];
			const size_t idx = static_cast<size_t>(tl::mfmaD(0, 0, l, i, kDim));
			got[idx] = s;
			writes[idx]++;
		}

	bool once = true;
	for (int w : writes) once = once && w == 1;
	check(once, "every output element is written by exactly one lane");

	// The verdict the runner itself would reach.
	const burnin::GemmCheck c = burnin::checkGemm(got.data(), in.ref.data(), got.size(), 1e-3);
	check(c.ok && c.unwritten == 0 && c.nonfinite == 0, "replayed MFMA tile matches referenceGemm");
}

// A layout bug must be detectable by this test, or it proves nothing: swap the
// lane groups' K ranges and the same check must fail.
void testReplayCatchesALayoutBug() {
	const Inputs in = makeInputs();
	constexpr int E = tl::kMfmaBf16PerLane;
	float fa[64][E], fb[64][E];
	for (int l = 0; l < 64; l++)
		for (int e = 0; e < E; e++) {
			// A: lane groups reversed. B: correct.
			const int lr = (l % 16) + 16 * (3 - l / 16);
			fa[l][e] = in.a[static_cast<size_t>(tl::mfmaA(0, 0, lr, e, E, kDim))];
			fb[l][e] = in.b[static_cast<size_t>(tl::mfmaB(0, 0, l, e, E, kDim))];
		}
	std::vector<float> got(kDim * kDim, 0.0f);
	for (int l = 0; l < 64; l++)
		for (int i = 0; i < tl::kMfmaAccElems; i++) {
			const int row = 4 * (l / 16) + i, col = l % 16;
			float s = 0;
			for (int k = 0; k < kDim; k++) s += fa[row + 16 * (k / E)][k % E] * fb[col + 16 * (k / E)][k % E];
			got[static_cast<size_t>(tl::mfmaD(0, 0, l, i, kDim))] = s;
		}
	const burnin::GemmCheck c = burnin::checkGemm(got.data(), in.ref.data(), got.size(), 1e-3);
	check(!c.ok, "a layout with swapped lane groups is rejected by the reference check");
}

// tile_layout.h is shared with gemm-sweep-rocm and carries its own WMMA
// functions; this runner's wmma_tile.h is the one its WMMA kernels use. They
// must agree for tile (0,0), or the two copies of "the" gfx11 layout have
// drifted apart.
void testWmmaLayoutsAgree() {
	bool same = true;
	for (int l = 0; l < burnin::kWave32; l++)
		for (int e = 0; e < burnin::kFragElems; e++) {
			same = same && tl::wmmaA(0, 0, l, e, kDim) == burnin::aIndex(l, e) &&
			       tl::wmmaB(0, 0, l, e, kDim) == burnin::bIndex(l, e);
		}
	for (int l = 0; l < burnin::kWave32; l++)
		for (int e = 0; e < burnin::kAccElems; e++)
			same = same && tl::wmmaD(0, 0, l, e, kDim) == burnin::dIndex(l, e);
	check(same, "tile_layout.h's WMMA indices equal wmma_tile.h's for the 16x16x16 tile");
}

// The two exact conversions agree, so the MFMA bf16 kernel feeds the same
// operands the WMMA one does.
void testBf16Agrees() {
	for (int i = 0; i < 8; i++) {
		const float v = burnin::exactInputValue(i);
		check(tl::bf16Bits(v) == burnin::bf16Bits(v), "bf16 truncation agrees between headers");
		check(burnin::bf16ToFloat(tl::bf16Bits(v)) == v, "bf16 truncation is exact on the runner's inputs");
	}
}

}  // namespace

int main() {
	testMfmaReplay();
	testReplayCatchesALayoutBug();
	testWmmaLayoutsAgree();
	testBf16Agrees();
	if (failures > 0) {
		std::fprintf(stderr, "%d check(s) failed\n", failures);
		return 1;
	}
	std::printf("mfma_tile_test: all checks passed\n");
	return 0;
}
