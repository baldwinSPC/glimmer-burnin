// cuda_arch_gate.h — "does this image carry device code that runs on this
// part?", asked BEFORE the first kernel or collective is launched.
//
// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.
//
// Why a runner asks it itself: an image built for sm_80/sm_90 that meets a
// B300 (CC 10.3) does not fail in any way an operator can act on. Depending on
// where the first launch happens it is cudaErrorNoKernelImageForDevice from
// somewhere inside a template, or an NCCL kernel-image error under a hundred
// lines of transport logging. Asking from the list the image was BUILT with,
// against the compute capability the device reports, turns that into exit 3
// with one sentence naming the device and the list.
//
// The list is the build's own: each Dockerfile writes built_targets.h from the
// same gencode string it hands nvcc (so the two cannot drift), and the build
// step assert-cuda-arch.sh separately proves the binary really carries it.
//
// What "covers" means is assert-cuda-arch.sh's rule, restated for one device:
//   - a cubin sm_XY runs on CC X.Z for Z >= Y (minor-version compatibility), and
//     never on another major;
//   - an arch-specific cubin (sm_120a) runs on exactly that CC;
//   - PTX compute_XY is JIT-compiled UPWARD onto any CC >= X.Y, never down.
//
// Byte-identical in every CUDA runner directory that includes it (held by
// runners/sharedsource_test.go) and host-only, so it is tested under `make test`
// without CUDA; see cuda_arch_gate_test.cc.

#pragma once

#include <cctype>
#include <cstdio>
#include <cstdlib>
#include <string>

#if defined(__has_include)
#if __has_include("built_targets.h")
#include "built_targets.h"
#endif
#endif

#ifndef BURNIN_BUILT_TARGETS
#define BURNIN_BUILT_TARGETS ""
#endif

namespace cudaarch {

// kBuiltTargets is a space/comma separated list such as "sm_80 sm_90 sm_100
// compute_121". Empty means this binary was not built through a Dockerfile that
// records it (a developer's nvcc); the gate then has nothing to compare against.
constexpr const char *kBuiltTargets = BURNIN_BUILT_TARGETS;

enum class Coverage {
	Covered,      // some built target runs on this CC
	Unsupported,  // none does: a launch would find no kernel image
	Unknown,      // the list or the CC could not be read; nothing is claimed
};

struct Token {
	bool valid = false;
	bool ptx = false;      // compute_XY rather than sm_XY
	bool specific = false; // "a": runs on exactly this CC
	int num = 0;           // 120 for 12.0, 103 for 10.3
};

// parseToken reads "sm_120a", "sm_80", "compute_121" or a bare "90".
inline Token parseToken(const std::string &s) {
	Token t;
	std::size_t i = 0;
	if (s.compare(0, 3, "sm_") == 0) {
		i = 3;
	} else if (s.compare(0, 8, "compute_") == 0) {
		t.ptx = true;
		i = 8;
	}
	std::size_t j = i;
	int n = 0;
	while (j < s.size() && std::isdigit(static_cast<unsigned char>(s[j]))) {
		n = n * 10 + (s[j] - '0');
		j++;
	}
	if (j == i || j - i < 2 || j - i > 3) return t;
	if (j < s.size()) {
		if (j + 1 != s.size()) return t;
		if (s[j] == 'a') {
			t.specific = true;
		} else if (s[j] != 'f') {
			return t;
		}
	}
	t.num = n;
	t.valid = true;
	return t;
}

// covers answers for one device. A malformed token makes the whole list
// Unknown rather than being skipped: dropping a token we cannot read could turn
// a Covered into an Unsupported, or the reverse.
inline Coverage covers(const char *built, int major, int minor) {
	if (built == nullptr || *built == '\0' || major <= 0 || minor < 0 || minor > 9) return Coverage::Unknown;
	const int cc = major * 10 + minor;
	bool any = false;
	const char *p = built;
	while (*p != '\0') {
		while (*p == ' ' || *p == ',' || *p == ';') p++;
		if (*p == '\0') break;
		const char *start = p;
		while (*p != '\0' && *p != ' ' && *p != ',' && *p != ';') p++;
		const Token t = parseToken(std::string(start, static_cast<std::size_t>(p - start)));
		if (!t.valid) return Coverage::Unknown;
		any = true;
		if (t.ptx) {
			if (!t.specific && t.num <= cc) return Coverage::Covered;
		} else if (t.specific) {
			if (t.num == cc) return Coverage::Covered;
		} else if (t.num / 10 == major && t.num % 10 <= minor) {
			return Coverage::Covered;
		}
	}
	return any ? Coverage::Unsupported : Coverage::Unknown;
}

// refusal is the error sentence for an Unsupported device, or "" otherwise.
// Unknown is NOT refused: unlike HIP, CUDA reports a missing kernel image as an
// error rather than crashing, and a binary built outside the Dockerfiles has no
// list to hold it to. `rebuildHint` names the knob that fixes it.
inline std::string refusal(const char *built, int major, int minor, const char *deviceName,
                           const char *rebuildHint) {
	if (covers(built, major, minor) != Coverage::Unsupported) return "";
	char cc[16];
	std::snprintf(cc, sizeof(cc), "%d.%d", major, minor);
	return std::string("unsupported device: ") + (deviceName ? deviceName : "?") +
	       " reports compute capability " + cc + " (sm_" + std::to_string(major) +
	       std::to_string(minor) + ") and this image carries device code only for '" + built +
	       "' (cubins run on the same major with an equal or higher minor, PTX only JITs upward), "
	       "so nothing was launched; rebuild with " + (rebuildHint ? rebuildHint : "a gencode") +
	       " including sm_" + std::to_string(major) + std::to_string(minor);
}

} // namespace cudaarch
