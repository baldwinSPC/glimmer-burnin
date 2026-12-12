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
		const char *basis = kClasses[i].basis;
		check(basis != nullptr && *basis != '\0', "every row says its basis");
		check(basis != nullptr && std::string(basis).rfind("predicted", 0) == 0, "unmeasured rows are marked predicted");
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

	// ── judge: per-sensor ceilings ──────────────────────────────────────────
	auto pickOf = [](const char *arch) {
		std::string a[] = {arch};
		return forDevices(a, 1);
	};
	{
		// MI300-style: edge ABSENT, junction and mem read. Judged on those.
		const Pick mi = pickOf("gfx942");
		check(mi.cdna && mi.junctionC == 100.0 && mi.memoryC == 95.0, "CDNA pick carries all three ceilings");
		Peaks ok;
		ok.junction = 88.0;
		ok.mem = 80.0;
		check(judge(ok, mi).outcome == Outcome::Pass, "MI300 under its ceilings passes without an edge sensor");
		Peaks hotJ = ok;
		hotJ.junction = 101.0;
		Judgement j = judge(hotJ, mi);
		check(j.outcome == Outcome::Fail && j.reason.find("junction") != std::string::npos,
		      "junction over its ceiling fails and names junction");
		Peaks hotM = ok;
		hotM.mem = 96.0;
		j = judge(hotM, mi);
		check(j.outcome == Outcome::Fail && j.reason.find("memory") != std::string::npos,
		      "memory over its ceiling fails and names memory");
		Peaks hotE = ok;
		hotE.edge = 91.0;
		check(judge(hotE, mi).outcome == Outcome::Fail, "edge over the CDNA edge ceiling fails");
		Peaks atLimit;
		atLimit.junction = 100.0;
		check(judge(atLimit, mi).outcome == Outcome::Pass, "exactly at the ceiling is not over it");
		// No sensor at all on a CDNA part: unjudged (exit 3), never Pass, never Skip.
		check(judge(Peaks{}, mi).outcome == Outcome::Unjudged, "CDNA with no readable sensor is unjudged");
		// ...but a Fail elsewhere still wins: Unjudged needs NO reading.
		check(judge(hotJ, mi).outcome == Outcome::Fail, "a reading over its ceiling is a Fail");
	}
	{
		// gfx1151 edge-only: no junction/mem ceilings, so those are evidence only.
		const Pick halo = pickOf("gfx1151");
		check(!halo.cdna && halo.junctionC == kNone && halo.memoryC == kNone, "Halo has an edge ceiling only");
		Peaks e;
		e.edge = 95.0;
		check(judge(e, halo).outcome == Outcome::Pass, "Halo edge under 100 passes");
		e.edge = 101.0;
		check(judge(e, halo).outcome == Outcome::Fail, "Halo edge over 100 fails");
		Peaks j;
		j.junction = 120.0;
		check(judge(j, halo).outcome == Outcome::Pass, "a Halo junction reading has no ceiling and is evidence");
		check(judge(Peaks{}, halo).outcome == Outcome::Unjudged, "non-CDNA with no sensor is unjudged too, never a pass");
	}
	{
		// A mixed pod takes the strictest of each ceiling.
		std::string mixed2[] = {"gfx1151", "gfx950"};
		const Pick m = forDevices(mixed2, 2);
		check(m.cdna && m.junctionC == 100.0 && m.memoryC == 95.0 && m.edgeC == 90.0, "mixed pod strictest per sensor");
		const Pick unlisted = pickOf("gfx908");
		check(unlisted.cdna && !unlisted.known, "an unlisted CDNA arch is still CDNA, on the fallback edge");
		check(judge(Peaks{}, unlisted).outcome == Outcome::Unjudged, "unlisted CDNA with no sensor is unjudged");
	}

	if (failures == 0) std::printf("thermal_ceiling_test: all checks passed\n");
	return failures == 0 ? EXIT_SUCCESS : EXIT_FAILURE;
}
