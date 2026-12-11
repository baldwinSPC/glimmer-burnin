// thermal_ceiling_test.cc — the per-class table's invariants and the pick rule.
//
// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.
//
// Build and run (the runners package does this under `go test ./runners/`):
//   c++ -std=c++17 -O1 -Wall -Wextra -o /tmp/tc thermal_ceiling_test.cc && /tmp/tc

#include <cstdio>
#include <cstdlib>
#include <string>

#include "thermal_ceiling.h"

static int failures = 0;
static void check(bool ok, const char *what) {
	if (!ok) {
		std::printf("FAIL: %s\n", what);
		failures++;
	}
}

int main() {
	using namespace thermalceil;

	// Every catalogued CDNA arch (and the Halo) has a row with an edge ceiling.
	for (const char *a : {"gfx90a", "gfx942", "gfx950", "gfx1151"}) {
		const Class *c = find(a);
		check(c != nullptr, a);
		if (c != nullptr) check(c->edgeC > 0, "edge ceiling is set");
	}
	// CDNA rows carry all three sensors, ordered edge <= junction, and none is
	// claimed measured until a baseline replaces it.
	for (const char *a : {"gfx90a", "gfx942", "gfx950"}) {
		const Class *c = find(a);
		if (c == nullptr) continue;
		check(c->junctionC != kNone && c->memoryC != kNone, "CDNA has junction and memory ceilings");
		check(c->edgeC <= c->junctionC, "edge ceiling is not above junction");
		check(c->edgeC < 100.0, "a CDNA part is not judged against the Halo 100 C");
	}
	for (std::size_t i = 0; i < kClassCount; i++) {
		check(!kClasses[i].measured, "no row claims a measurement yet");
		check(kClasses[i].basis != nullptr && *kClasses[i].basis != '\0', "every row says its basis");
		check(std::string(kClasses[i].basis).rfind("predicted", 0) == 0, "unmeasured rows are marked predicted");
	}
	check(find("gfx1151")->edgeC == 100.0, "Halo keeps its calibrated ceiling");

	// Feature flags are not identity; gfx90a (step 10) is not gfx908.
	check(find("gfx942:sramecc+:xnack-") == find("gfx942"), "feature flags are dropped");
	check(find("gfx908") == nullptr, "gfx908 is not gfx90a");
	check(find("gfx1100") == nullptr && find("") == nullptr && find(nullptr) == nullptr, "unlisted and bad input");

	// The pick.
	std::string one[] = {"gfx942:sramecc+:xnack-"};
	Pick p = forDevices(one, 1);
	check(p.known && p.edgeC == 90.0 && p.classes == "gfx942", "an MI300 is judged against the CDNA ceiling");

	std::string halo[] = {"gfx1151"};
	p = forDevices(halo, 1);
	check(p.known && p.edgeC == 100.0, "a Halo is judged against 100 C");

	std::string eight[] = {"gfx942", "gfx942", "gfx942", "gfx942"};
	p = forDevices(eight, 4);
	check(p.known && p.classes == "gfx942", "a class is listed once");

	std::string mixed[] = {"gfx1151", "gfx942"};
	p = forDevices(mixed, 2);
	check(p.edgeC == 90.0 && p.classes == "gfx1151,gfx942", "mixed pod uses the strictest ceiling");

	std::string unlisted[] = {"gfx1100"};
	p = forDevices(unlisted, 1);
	check(!p.known && p.edgeC == kFallbackEdgeC && p.classes == "?gfx1100", "unlisted arch falls back and says so");

	std::string halfKnown[] = {"gfx950", "gfx1100"};
	p = forDevices(halfKnown, 2);
	check(!p.known && p.edgeC == 90.0, "one unlisted device does not hide the class of the others");

	p = forDevices(nullptr, 0);
	check(!p.known && p.edgeC == kFallbackEdgeC, "no devices: fallback, not a class");

	if (failures == 0) std::printf("thermal_ceiling_test: all checks passed\n");
	return failures == 0 ? EXIT_SUCCESS : EXIT_FAILURE;
}
