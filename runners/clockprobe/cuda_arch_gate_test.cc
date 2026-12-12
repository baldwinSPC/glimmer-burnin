// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.
//
// Unit test for cuda_arch_gate.h. No CUDA, no GPU:
//   c++ -std=c++17 -O1 -Wall -Wextra -o /tmp/cuda_arch_gate_test cuda_arch_gate_test.cc && /tmp/cuda_arch_gate_test
// run by `make test` through runners/cxxtests_test.go.

#include <cstdio>
#include <string>

#include "cuda_arch_gate.h"

using cudaarch::Coverage;
using cudaarch::covers;

static int failures = 0;

static void expect(const char *what, Coverage got, Coverage want) {
	if (got != want) {
		std::printf("FAIL %s: got %d want %d\n", what, static_cast<int>(got), static_cast<int>(want));
		failures++;
	}
}

int main() {
	const char *soak = "sm_80 sm_90 sm_100 sm_120 sm_121 compute_121";
	// Minor-version compatibility: 8.9 runs the sm_80 cubin, 10.3 the sm_100 one.
	expect("L40S on sm_80", covers(soak, 8, 9), Coverage::Covered);
	expect("H100", covers(soak, 9, 0), Coverage::Covered);
	expect("B300 on sm_100", covers(soak, 10, 3), Coverage::Covered);
	expect("RTX PRO 6000", covers(soak, 12, 0), Coverage::Covered);
	expect("GB10", covers(soak, 12, 1), Coverage::Covered);
	// A cubin never serves another major, nor a lower minor.
	expect("8.6 vs sm_90 only", covers("sm_90", 8, 6), Coverage::Unsupported);
	expect("12.0 vs sm_121 only", covers("sm_121", 12, 0), Coverage::Unsupported);
	expect("10.3 vs sm_90 + sm_120", covers("sm_90 sm_120", 10, 3), Coverage::Unsupported);
	// PTX JITs upward only.
	expect("PTX 8.0 serves 12.0", covers("compute_80", 12, 0), Coverage::Covered);
	expect("PTX 12.1 does not serve 10.3", covers("sm_90 compute_121", 10, 3), Coverage::Unsupported);
	expect("PTX 9.0 serves 9.0", covers("compute_90", 9, 0), Coverage::Covered);
	expect("PTX 9.0 does not serve 8.9", covers("compute_90", 8, 9), Coverage::Unsupported);
	// Arch-specific cubins are exact.
	expect("sm_120a on 12.0", covers("sm_120a", 12, 0), Coverage::Covered);
	expect("sm_120a on 12.1", covers("sm_120a", 12, 1), Coverage::Unsupported);
	expect("sm_121a on 12.0", covers("sm_121a", 12, 0), Coverage::Unsupported);
	expect("sm_120f on 12.1", covers("sm_120f", 12, 1), Coverage::Covered);
	expect("compute_120a is not JIT-able", covers("compute_120a", 12, 1), Coverage::Unsupported);
	// Separators and the bare form the CMake list uses.
	expect("commas", covers("sm_80,sm_90", 9, 0), Coverage::Covered);
	expect("bare", covers("80 90", 8, 9), Coverage::Covered);
	// Nothing is claimed when the list or the device is unreadable.
	expect("empty list", covers("", 9, 0), Coverage::Unknown);
	expect("null list", covers(nullptr, 9, 0), Coverage::Unknown);
	expect("garbage token", covers("hopper sm_90", 9, 0), Coverage::Unknown);
	expect("device unread", covers("sm_90", 0, 0), Coverage::Unknown);

	// refusal: empty unless Unsupported, and the sentence names everything an
	// operator needs.
	if (!cudaarch::refusal("sm_90", 9, 0, "H100", "CUDA_ARCH_FLAGS").empty()) {
		std::printf("FAIL refusal for a covered device\n");
		failures++;
	}
	if (!cudaarch::refusal("", 10, 3, "B300", "CUDA_ARCH_FLAGS").empty()) {
		std::printf("FAIL refusal with no list\n");
		failures++;
	}
	const std::string why = cudaarch::refusal("sm_80 sm_90", 10, 3, "NVIDIA B300", "CUDA_ARCH_FLAGS");
	for (const char *want : {"NVIDIA B300", "10.3", "sm_80 sm_90", "sm_103", "CUDA_ARCH_FLAGS", "nothing was launched"}) {
		if (why.find(want) == std::string::npos) {
			std::printf("FAIL refusal lacks '%s': %s\n", want, why.c_str());
			failures++;
		}
	}

	if (failures != 0) return 1;
	std::printf("cuda_arch_gate_test: OK\n");
	return 0;
}
