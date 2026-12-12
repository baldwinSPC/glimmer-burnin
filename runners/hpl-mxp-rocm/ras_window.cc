//go:build ignore

// ras_window.cc — the amdgpu RAS window around hpl-mxp-rocm's solve.
//
// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.
//
// Every other -rocm runner is one C++ process that opens amd_ras.h's window at
// the start of main and judges it on its pass path. This runner is a Go wrapper
// around rocHPL-MxP, so the window lives in this small helper instead: the
// wrapper starts it before the first solve and closes its stdin after the last,
// on every rank, and each rank judges its own node's cards.
//
// The go:build line above keeps the Go toolchain from refusing a C++ file in a
// package that does not use cgo; to a C++ compiler it is a comment. The image
// builds this with the distro g++ (host-only C++17, no HIP).
//
// Protocol, on stdout (line-buffered):
//   open                              once the start counters are read
//   amd_ras_<block>_<c>_window=N ...  the deltas, printed by Close (relayed)
//   amd_bad_pages_window=N|n/a        retired-page growth, printed by Close (relayed)
//   RAS_WINDOW_FAIL: <why>            last, only when a ue or de rose or a page was retired
// Exit 0: none did. Exit 1: one did, and the wrapper Fails the run.
// Anything else means the window could not be read.

#include <cstdio>
#include <string>

#include "amd_ras.h"

int main() {
	std::setvbuf(stdout, nullptr, _IOLBF, 0);
	amdras::process().Open();
	std::puts("open");

	// The wrapper closes our stdin when the solve is over (or when it dies).
	while (std::fgetc(stdin) != EOF) {
	}

	std::string why;
	if (amdras::process().Close(stdout, &why)) {
		std::printf("RAS_WINDOW_FAIL: %s\n", why.c_str());
		std::fflush(stdout);
		return 1;
	}
	std::fflush(stdout);
	return 0;
}
