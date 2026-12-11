// tile_layout.h — where each lane of a wave reads its operands and writes its
// results, for the matrix instructions gemm_sweep_rocm.cc issues.
//
// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.
//
// HIP-free, like compute-smoke-rocm's wmma_tile.h and for the same reason: the
// layout is the part that fails QUIETLY — a wrong lane mapping does not crash,
// it multiplies the wrong elements and reports a mismatch that reads as a
// hardware fault. So the index arithmetic lives here, where tile_layout_test.cc
// replays a whole GEMM on the host through exactly these functions and checks
// the answer, with no GPU anywhere. The builtin calls themselves are in the .cc.
//
// What the test CANNOT establish is that the hardware's layout is the one
// written down here; that is a claim from AMD's published matrix-instruction
// layouts, and the first run on each family is what confirms it.
//
// STORAGE (all three paths): A is row-major M x K, B is stored TRANSPOSED as
// N x K (B column-major), D is row-major M x N. One wave computes one 16 x 16
// output tile, stepping through K one instruction at a time.
//
// WMMA, gfx11, wave32, v_wmma_f32_16x16x16_bf16 (compute-smoke-rocm's layout):
//   A: lane l, element e in 0..15   -> row l%16, k e
//   B: lane l, element e in 0..15   -> col l%16, k e
//   D: lane l, element e in 0..7    -> row 2e + l/16, col l%16
//   Lanes 0-15 and 16-31 load the same fragments; that is what the wave32 form
//   expects.
//
// MFMA, CDNA, wave64, v_mfma_f32_16x16xKI_*, E = KI/4 elements per lane:
//   A: lane l, element e in 0..E-1  -> row l%16, k E*(l/16) + e
//   B: lane l, element e in 0..E-1  -> col l%16, k E*(l/16) + e
//   D: lane l, element i in 0..3    -> row 4*(l/16) + i, col l%16
//   E is 4 for bf16_1k (KI 16), 8 for fp8 (KI 32), 2 for xf32 (KI 8).

#pragma once

#include <cstdint>

#ifndef BURNIN_HD
#if defined(__HIPCC__) || defined(__CUDACC__)
#define BURNIN_HD __host__ __device__
#else
#define BURNIN_HD
#endif
#endif

namespace burnin {
namespace tile {

constexpr int kTile = 16;

// ── WMMA, gfx11, wave32 ─────────────────────────────────────────────────────
constexpr int kWmmaK = 16;
constexpr int kWmmaFragElems = 16;
constexpr int kWmmaAccElems = 8;

BURNIN_HD inline long wmmaA(int tileRow, int k0, int lane, int e, int K) {
	return static_cast<long>(tileRow * kTile + lane % 16) * K + (k0 + e);
}
BURNIN_HD inline long wmmaB(int tileCol, int k0, int lane, int e, int K) {
	return static_cast<long>(tileCol * kTile + lane % 16) * K + (k0 + e);
}
BURNIN_HD inline long wmmaD(int tileRow, int tileCol, int lane, int e, int N) {
	return static_cast<long>(tileRow * kTile + 2 * e + lane / 16) * N + (tileCol * kTile + lane % 16);
}

// ── MFMA 16x16xKI, CDNA, wave64 ─────────────────────────────────────────────
constexpr int kMfmaAccElems = 4;
constexpr int kMfmaBf16PerLane = 4;  // v_mfma_f32_16x16x16bf16_1k
constexpr int kMfmaFp8PerLane = 8;   // v_mfma_f32_16x16x32_fp8_fp8
constexpr int kMfmaXf32PerLane = 2;  // v_mfma_f32_16x16x8_xf32

// The K each MFMA instruction consumes is the per-lane count times the four
// lane groups of a wave64.
BURNIN_HD constexpr int mfmaK(int perLane) { return 4 * perLane; }

BURNIN_HD inline long mfmaA(int tileRow, int k0, int lane, int e, int perLane, int K) {
	return static_cast<long>(tileRow * kTile + lane % 16) * K + (k0 + perLane * (lane / 16) + e);
}
BURNIN_HD inline long mfmaB(int tileCol, int k0, int lane, int e, int perLane, int K) {
	return static_cast<long>(tileCol * kTile + lane % 16) * K + (k0 + perLane * (lane / 16) + e);
}
BURNIN_HD inline long mfmaD(int tileRow, int tileCol, int lane, int i, int N) {
	return static_cast<long>(tileRow * kTile + 4 * (lane / 16) + i) * N + (tileCol * kTile + lane % 16);
}

// bf16Bits truncates a float to bfloat16. EXACT for this runner's operands
// only — integers in [-2, 2], whose significands fit in bf16's 8 bits — and
// not a general conversion.
BURNIN_HD inline std::uint16_t bf16Bits(float f) {
	std::uint32_t u = 0;
	__builtin_memcpy(&u, &f, sizeof(u));
	return static_cast<std::uint16_t>(u >> 16);
}

}  // namespace tile
}  // namespace burnin
