// gemm_index_test.cc — unit tests for gemm_index.h. Plain C++17, no HIP.
//
// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.
//
//   c++ -std=c++17 -O1 -Wall -Wextra -o /tmp/gemm_index_test gemm_index_test.cc && /tmp/gemm_index_test
//
// runners/cxxtests_test.go runs exactly that under `make test`.
//
// The question: at the sizes the soak actually picks on the largest part this
// project targets (288 GB of HBM, MI355X-class), is any element offset the GEMM
// forms out of range? The soak's matrix order is clamped into
// [kMinMatrixN, kMaxMatrixN] and its memory fill adds operand SETS, each its own
// allocation, so the largest offset is that of the last element of one matrix.

#include "gemm_index.h"
#include "vram_budget.h"

#include <cstdint>
#include <cstdio>
#include <limits>
#include <string>

namespace {

int failures = 0;

void check(bool ok, const std::string &what) {
	if (!ok) {
		std::printf("FAIL: %s\n", what.c_str());
		++failures;
	}
}

using namespace burnin;

constexpr std::uint64_t kInt32Max = static_cast<std::uint64_t>(std::numeric_limits<std::int32_t>::max());

// The offset is computed in 64 bits. Past n = 46340 an `int` row * n wraps; the
// helper must not.
void testOffsetIsSixtyFourBit() {
	check(gemmindex::elemOffset(46341, 0, 46341) == 46341ull * 46341ull,
	      "46341 * 46341 (just past int32) is exact");
	check(gemmindex::elemOffset(46341, 0, 46341) > kInt32Max, "and is past int32");
	check(gemmindex::elemOffset(65535, 65535, 65536) == 0xFFFFFFFFull, "the last element of a 65536^2 matrix");
	check(gemmindex::elemOffset(100000, 7, 131072) == 100000ull * 131072ull + 7ull,
	      "an offset past 2^32 is exact");
	check(gemmindex::elemOffset(3, 5, 8) == 29, "row-major: row * n + col");
}

// maxOffset is the last element, n*n - 1, for every order the soak accepts.
void testMaxOffsetIsLastElement() {
	for (std::uint64_t n = gemmindex::kMinMatrixN; n <= static_cast<std::uint64_t>(gemmindex::kMaxMatrixN); ++n) {
		if (gemmindex::maxOffset(n) != n * n - 1 || gemmindex::elemOffset(n - 1, n - 1, n) != n * n - 1) {
			check(false, "maxOffset(" + std::to_string(n) + ") is n*n - 1");
			return;
		}
	}
	check(gemmindex::maxOffset(0) == 0, "maxOffset(0) does not wrap");
}

// The soak's own sizes on a 288 GB part, with the largest memory fraction
// allowed: every set fits, and no offset leaves its matrix.
void testSoakSizesAt288GB() {
	const std::uint64_t parts[] = {288ull * 1000 * 1000 * 1000, 288ull * vram::kGiB};
	const int orders[] = {gemmindex::kMinMatrixN, gemmindex::kDefaultMatrixN, gemmindex::kMaxMatrixN};
	for (const std::uint64_t freeBytes : parts) {
		const std::uint64_t budget = vram::budgetBytes(freeBytes, vram::kMaxFraction);
		check(budget > 0 && budget <= freeBytes, "a 288 GB part has a budget");
		for (const int order : orders) {
			const std::uint64_t n = static_cast<std::uint64_t>(order);
			const std::uint64_t elems = n * n;
			const std::uint64_t matrixBytes = elems * sizeof(float);
			const long sets = vram::operandSets(budget, matrixBytes);
			const std::uint64_t working = (1 + 3 * static_cast<std::uint64_t>(sets)) * matrixBytes;
			const std::uint64_t last = gemmindex::maxOffset(n);
			const std::string at = "n=" + std::to_string(n) + " free=" + std::to_string(freeBytes);

			check(sets >= 1 && sets <= vram::kMaxOperandSets, at + ": operand sets in range");
			check(sets == 1 || working <= budget, at + ": the working set fits the budget");
			check(last < elems, at + ": the largest offset is inside its matrix");
			check((last + 1) * sizeof(float) == matrixBytes, at + ": the last element ends the allocation");
			check(gemmindex::elemOffset(n - 1, n - 1, n) == last, at + ": elemOffset reaches exactly that element");
			std::printf("288GB-class: %s sets=%ld workingSet=%.1fGB largestOffset=%llu (int32 max %llu: %s)\n",
			            at.c_str(), sets, static_cast<double>(working) / 1e9, static_cast<unsigned long long>(last),
			            static_cast<unsigned long long>(kInt32Max), last > kInt32Max ? "past int32" : "inside int32");
		}
	}
	// The record of what the issue asked: at kMaxMatrixN the largest offset is
	// 2^30 - 1, so the old `int` arithmetic had not yet overflowed. The fix is
	// what keeps a larger kMaxMatrixN from overflowing it.
	check(gemmindex::maxOffset(gemmindex::kMaxMatrixN) == (1ull << 30) - 1, "kMaxMatrixN's largest offset is 2^30 - 1");
}

}  // namespace

int main() {
	testOffsetIsSixtyFourBit();
	testMaxOffsetIsLastElement();
	testSoakSizesAt288GB();
	if (failures != 0) {
		std::printf("%d failure(s)\n", failures);
		return 1;
	}
	std::printf("gemm_index_test: ok\n");
	return 0;
}
