// gemm_index.h — the ROCm soak GEMM's matrix-size limits and its element
// offset, in 64 bits.
//
// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.
//
// Free of HIP, so a plain C++ compiler checks it (gemm_index_test.cc, run by
// runners/cxxtests_test.go under `make test`). BYTE-IDENTICAL across
// thermal-soak-rocm, gpu-burn-rocm and power-swing-rocm, which each carry
// soak_core_rocm.h: each runner is its own Docker build context, so COPY cannot
// share one file, and runners/sharedsource_test.go refuses drift.
//
// WHY 64 BITS. sgemmKernel addresses an n x n row-major matrix as row * n + col.
// In `int` that product overflows at n > 46340 (46341^2 > 2^31 - 1), and an
// overflowed offset is either an out-of-bounds read or a silently wrong element
// — a soak that miscompares on healthy hardware, or one that compares the wrong
// bytes and agrees with itself. kMaxMatrixN keeps today's offsets below 2^30,
// so `int` did not overflow at any size the soak accepts; the offset is 64-bit
// anyway, so raising kMaxMatrixN for a larger part cannot reintroduce it.
// Device memory is scaled by OPERAND SETS (vram_budget.h), each a separate
// allocation, never by a larger matrix, so a part's memory size does not
// change the largest offset either.

#ifndef BURNIN_GEMM_INDEX_H
#define BURNIN_GEMM_INDEX_H

#include <cstddef>
#include <cstdint>

#if defined(__HIP__) || defined(__HIPCC__) || defined(__CUDACC__)
#define BURNIN_GEMM_INDEX_HD __host__ __device__
#else
#define BURNIN_GEMM_INDEX_HD
#endif

namespace burnin {
namespace gemmindex {

// The soak's matrix order: the default, and the range SOAK_MATRIX_N is clamped
// into.
constexpr int kDefaultMatrixN = 8192;
constexpr int kMinMatrixN = 512;
constexpr int kMaxMatrixN = 32768;

// elemOffset is element (row, col) of an n x n row-major matrix. The operands
// are widened BEFORE the multiply: widening the product afterwards would keep
// the overflow.
BURNIN_GEMM_INDEX_HD constexpr std::size_t elemOffset(std::size_t row, std::size_t col, std::size_t n) {
	return row * n + col;
}

// maxOffset is the largest offset sgemmKernel computes for order n: the last
// element, (n-1, n-1). Every load is bounds-guarded, so no offset past it is
// ever formed into an address.
constexpr std::uint64_t maxOffset(std::uint64_t n) { return n == 0 ? 0 : (n - 1) * n + (n - 1); }

static_assert(sizeof(std::size_t) >= 8, "the GEMM offset needs a 64-bit size_t");

}  // namespace gemmindex
}  // namespace burnin

#endif  // BURNIN_GEMM_INDEX_H
