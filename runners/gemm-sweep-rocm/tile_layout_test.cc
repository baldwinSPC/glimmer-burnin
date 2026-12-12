// tile_layout_test.cc — replays whole GEMMs on the host through tile_layout.h.
//
// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.
//
// Compiled and run by runners/cxxtests_test.go under `make test`:
//   c++ -std=c++17 -O1 -Wall -Wextra -o tile_layout_test tile_layout_test.cc
//
// Each path's kernel gathers fragments with tile_layout.h's index functions,
// issues one instruction per K step, and scatters the accumulator. This test
// does the same, lane by lane, with the instruction EMULATED from its
// documented operand layout (the table at the top of tile_layout.h), over a
// problem with several tiles in each direction and several K steps — so a
// wrong stride, a swapped row/column, a tile offset or a lane-group slip shows
// up as a wrong answer here rather than as a FAIL verdict on somebody's node.

#include "tile_layout.h"

#include <cmath>
#include <cstdio>
#include <string>
#include <vector>

namespace tl = burnin::tile;

static int failures = 0;

static void check(bool ok, const std::string &what) {
	if (!ok) {
		std::printf("FAIL: %s\n", what.c_str());
		++failures;
	}
}

// Integers in [-2, 2], as the runner draws them, but from a pattern that makes
// every row and column distinguishable so a transposition cannot cancel out.
static float operand(int i, int salt) {
	unsigned h = static_cast<unsigned>(i) * 2654435761u + static_cast<unsigned>(salt) * 40503u;
	h ^= h >> 13;
	return static_cast<float>(static_cast<int>(h % 5u) - 2);
}

struct Problem {
	int M, N, K;
	std::vector<float> a, bt, want;
};

static Problem makeProblem(int M, int N, int K) {
	Problem p{M, N, K, {}, {}, {}};
	p.a.resize(static_cast<size_t>(M) * K);
	p.bt.resize(static_cast<size_t>(N) * K);
	for (size_t i = 0; i < p.a.size(); i++) p.a[i] = operand(static_cast<int>(i), 1);
	for (size_t i = 0; i < p.bt.size(); i++) p.bt[i] = operand(static_cast<int>(i), 7);
	p.want.assign(static_cast<size_t>(M) * N, 0.0f);
	for (int r = 0; r < M; r++)
		for (int c = 0; c < N; c++) {
			double s = 0;
			for (int k = 0; k < K; k++) s += double(p.a[size_t(r) * K + k]) * double(p.bt[size_t(c) * K + k]);
			p.want[size_t(r) * N + c] = static_cast<float>(s);
		}
	return p;
}

// verify compares, and also that every output element was written exactly
// once — a mapping that wrote one element twice and another never would
// otherwise pass wherever the unwritten value happened to match.
static void verify(const char *what, const Problem &p, const std::vector<float> &got,
                   const std::vector<int> &writes) {
	long wrong = 0, badWrites = 0;
	for (size_t i = 0; i < got.size(); i++) {
		if (writes[i] != 1) badWrites++;
		if (got[i] != p.want[i]) wrong++;
	}
	check(badWrites == 0, std::string(what) + ": " + std::to_string(badWrites) +
	                          " output element(s) not written exactly once");
	check(wrong == 0, std::string(what) + ": " + std::to_string(wrong) + " output element(s) wrong");
}

static void testWmma() {
	const Problem p = makeProblem(48, 32, 64);
	std::vector<float> d(size_t(p.M) * p.N, NAN);
	std::vector<int> writes(d.size(), 0);
	for (int tr = 0; tr < p.M / tl::kTile; tr++)
		for (int tc = 0; tc < p.N / tl::kTile; tc++) {
			float acc[32][tl::kWmmaAccElems] = {};
			for (int k0 = 0; k0 < p.K; k0 += tl::kWmmaK) {
				float fa[32][tl::kWmmaFragElems], fb[32][tl::kWmmaFragElems];
				for (int l = 0; l < 32; l++)
					for (int e = 0; e < tl::kWmmaFragElems; e++) {
						fa[l][e] = p.a[size_t(tl::wmmaA(tr, k0, l, e, p.K))];
						fb[l][e] = p.bt[size_t(tl::wmmaB(tc, k0, l, e, p.K))];
					}
				// The instruction, from its documented layout: lanes 0-15
				// carry A row l / B column l, element e is k.
				for (int l = 0; l < 32; l++)
					for (int e = 0; e < tl::kWmmaAccElems; e++) {
						const int row = 2 * e + l / 16, col = l % 16;
						float s = 0;
						for (int k = 0; k < tl::kWmmaK; k++) s += fa[row][k] * fb[col][k];
						acc[l][e] += s;
					}
			}
			for (int l = 0; l < 32; l++)
				for (int e = 0; e < tl::kWmmaAccElems; e++) {
					const size_t i = size_t(tl::wmmaD(tr, tc, l, e, p.N));
					d[i] = acc[l][e];
					writes[i]++;
				}
		}
	verify("wmma gfx11 wave32", p, d, writes);
}

static void testMfma(const char *name, int perLane) {
	const int KI = tl::mfmaK(perLane);
	const Problem p = makeProblem(32, 48, KI * 4);
	std::vector<float> d(size_t(p.M) * p.N, NAN);
	std::vector<int> writes(d.size(), 0);
	for (int tr = 0; tr < p.M / tl::kTile; tr++)
		for (int tc = 0; tc < p.N / tl::kTile; tc++) {
			float acc[64][tl::kMfmaAccElems] = {};
			for (int k0 = 0; k0 < p.K; k0 += KI) {
				std::vector<float> fa(size_t(64) * perLane), fb(size_t(64) * perLane);
				for (int l = 0; l < 64; l++)
					for (int e = 0; e < perLane; e++) {
						fa[size_t(l) * perLane + e] = p.a[size_t(tl::mfmaA(tr, k0, l, e, perLane, p.K))];
						fb[size_t(l) * perLane + e] = p.bt[size_t(tl::mfmaB(tc, k0, l, e, perLane, p.K))];
					}
				// The instruction, from its documented layout: A[row][k] is in
				// lane row + 16*(k / E), element k % E; B likewise by column.
				auto aAt = [&](int row, int k) { return fa[size_t(row + 16 * (k / perLane)) * perLane + k % perLane]; };
				auto bAt = [&](int col, int k) { return fb[size_t(col + 16 * (k / perLane)) * perLane + k % perLane]; };
				for (int l = 0; l < 64; l++)
					for (int i = 0; i < tl::kMfmaAccElems; i++) {
						const int row = 4 * (l / 16) + i, col = l % 16;
						float s = 0;
						for (int k = 0; k < KI; k++) s += aAt(row, k) * bAt(col, k);
						acc[l][i] += s;
					}
			}
			for (int l = 0; l < 64; l++)
				for (int i = 0; i < tl::kMfmaAccElems; i++) {
					const size_t idx = size_t(tl::mfmaD(tr, tc, l, i, p.N));
					d[idx] = acc[l][i];
					writes[idx]++;
				}
		}
	verify(name, p, d, writes);
}

static void testBf16Truncation() {
	for (int v = -2; v <= 2; v++) {
		const std::uint16_t bits = tl::bf16Bits(static_cast<float>(v));
		std::uint32_t u = static_cast<std::uint32_t>(bits) << 16;
		float back = 0;
		__builtin_memcpy(&back, &u, sizeof(back));
		check(back == static_cast<float>(v), "bf16 truncation is not exact for " + std::to_string(v));
	}
}

int main() {
	testWmma();
	testMfma("mfma bf16_1k (16x16x16)", tl::kMfmaBf16PerLane);
	testMfma("mfma fp8 (16x16x32)", tl::kMfmaFp8PerLane);
	testMfma("mfma xf32 (16x16x8)", tl::kMfmaXf32PerLane);
	testBf16Truncation();
	if (failures != 0) {
		std::printf("%d failure(s)\n", failures);
		return 1;
	}
	std::printf("tile_layout: all paths replay a multi-tile GEMM exactly\n");
	return 0;
}
