// thermal_ceiling.h — per-device-class thermal ceilings for thermal-soak-rocm.
//
// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.
//
// One global ceiling cannot be right for both tiers this image serves. Strix
// Halo (gfx1151) runs hot by design and the 100 C it was calibrated to is above
// what a healthy Instinct part ever reaches, so judging a CDNA run against it
// would pass a part that is already throttling. Each class therefore carries
// its own edge / junction / memory ceilings, and the runner judges against the
// class of the device it is actually running on.
//
// EVERY NUMBER BELOW IS A STARTING POINT, NOT A MEASUREMENT. `measured` is
// false for all rows and the `basis` string says what the number was derived
// from. The campaign's measured junction baselines replace them (the #320
// pattern: published behaviour first, fleet data afterwards). Sources:
//   - amdgpu hwmon: temp1 = edge, temp2 = junction (hotspot), temp3 = memory,
//     each with a tempN_crit limit (kernel docs, "GPU Power/Thermal Controls
//     and Monitoring"; temp2/temp3 exist on SOC15 dGPUs only).
//   - AMD SMI thermal domains EDGE / HOTSPOT / VRAM, and AMD's guidance to watch
//     HOTSPOT on MI300-series parts.
//   - Instinct MI300X sample limits (secondary reference, read from
//     `amd-smi static --limit`): hotspot slowdown 100 C / shutdown 110 C,
//     memory slowdown 95 C / shutdown 105 C, edge reported N/A. The datasheets
//     do not publish per-sensor limits, so these were NOT taken from one.
//   - Kernel source (drivers/gpu/drm/amd/pm/amdgpu_pm.c,
//     hwmon_attributes_visible): on multi-AID parts (adev->aid_mask set:
//     MI300 gfx942; MI350 gfx950 has two I/O dies too, not yet confirmed on a
//     card) temp1 (edge) is HIDDEN, and temp2/temp3 with _crit and _emergency
//     are shown. So the edge column of those rows is expected never to be
//     judged there; junction and memory are. On smu_v13_0_6
//     tempN_crit comes from the firmware's GetThermalLimit and tempN_emergency
//     from GetCTFLimit (swsmu/smu13/smu_v13_0_6_ppt.c), i.e. per card, not a
//     table value.
//   - Disagreeing secondary reference: the AMD SMI changelog's ROCm 7.2.0
//     `amd-smi static --limit --csv` example (model not named) shows hotspot
//     slowdown 110 C / shutdown 115 C and VRAM slowdown 100 C / shutdown
//     105 C (https://rocm.docs.amd.com/projects/amdsmi/en/docs-7.2.4/reference/changelog.html).
//     The rows keep the lower MI300X figures (100 / 95): for a ceiling the
//     stricter value is the conservative one, and an unnamed example cannot
//     outrank a reading taken from the part class.
// The authoritative value is the card's own: `amd-smi static --limit` or the
// hwmon tempN_crit files. The hardware pass should read those and replace the
// rows.
//
// Byte-identical copies are not needed: only thermal-soak-rocm judges
// temperature (gpu-burn-rocm reports it as evidence). The file is host-only,
// no HIP, and tested under `make test` (thermal_ceiling_test.cc).

#pragma once

#include <cstddef>
#include <cstdio>
#include <optional>
#include <string>

#include "gfx_offload.h"

namespace thermalceil {

// kNone marks a sensor the class does not have or has no meaningful limit for.
constexpr double kNone = -1.0;

struct Class {
	const char *arch;      // gfx target identity, no feature flags
	const char *product;   // what the class is
	double edgeC;          // temp1: what the runner reads today
	double junctionC;      // temp2: the sensor AMD says to watch on Instinct
	double memoryC;        // temp3
	bool measured;         // true only once a fleet baseline replaced the row
	const char *basis;
};

// The CDNA rows are predicted by analogy to the MI300X sample limits above:
// the ceiling sits at the slowdown threshold, not the shutdown one, because a
// part that has reached slowdown is already being throttled and a soak that
// ends there has found what it exists to find. Edge is set 10 C under junction
// because no limit is published for it.
constexpr Class kClasses[] = {
    {"gfx90a", "Instinct MI200 (MI210/MI250/MI250X)", 90.0, 100.0, 95.0, false,
     "predicted: by analogy to MI300X sample limits; no MI200 limit read"},
    {"gfx942", "Instinct MI300X/MI325X", 90.0, 100.0, 95.0, false,
     "predicted: MI300X sample slowdown limits (hotspot 100, memory 95); edge N/A there"},
    {"gfx950", "Instinct MI350X/MI355X", 90.0, 100.0, 95.0, false,
     "predicted: by analogy to MI300X sample limits; no MI350 limit read"},
    {"gfx1151", "Strix Halo / Ryzen AI Max (APU)", 100.0, kNone, kNone, false,
     "predicted: published behaviour, 98.8 C held for hours without throttling; "
     "shared system memory has no separate sensor"},
};
constexpr std::size_t kClassCount = sizeof(kClasses) / sizeof(kClasses[0]);

// kFallbackEdgeC is what an arch with no row is judged against: the ceiling this
// runner used for every part before classes existed, so an unlisted part (gfx1100
// is built into the image and is not listed) behaves exactly as it did.
constexpr double kFallbackEdgeC = 100.0;

// find returns the row for a device's gcnArchName ("gfx942:sramecc+:xnack-"
// matches "gfx942"), or nullptr.
inline const Class *find(const char *gcnArch) {
	const gfxoffload::Target dev = gfxoffload::parse(gcnArch);
	if (!dev.valid) return nullptr;
	for (std::size_t i = 0; i < kClassCount; i++) {
		if (gfxoffload::parse(kClasses[i].arch).sameAs(dev)) return &kClasses[i];
	}
	return nullptr;
}

struct Pick {
	double edgeC = kFallbackEdgeC;
	double junctionC = kNone;  // strictest junction ceiling among the classes, or kNone
	double memoryC = kNone;    // likewise for memory
	bool cdna = false;     // any device is a CDNA (gfx9) part
	bool known = false;    // every device had a row
	std::string classes;   // "gfx942" / "gfx942,gfx1151" / with "?name" for unlisted
};

// forDevices picks the ceiling for a pod's devices. A pod with mixed classes is
// judged against the STRICTEST edge ceiling among them: the folded peak is the
// worst device's, so the lenient ceiling could pass a hot Instinct that sits
// beside a Halo. An unlisted device contributes the fallback, and `known` is
// false so the runner says so rather than implying a class was matched.
inline Pick forDevices(const std::string *archs, std::size_t n) {
	Pick p;
	if (n == 0) return p;
	p.known = true;
	bool first = true;
	for (std::size_t i = 0; i < n; i++) {
		const Class *c = find(archs[i].c_str());
		if (gfxoffload::parse(archs[i].c_str()).major == 9) p.cdna = true;
		if (c != nullptr) {
			if (c->junctionC != kNone && (p.junctionC == kNone || c->junctionC < p.junctionC))
				p.junctionC = c->junctionC;
			if (c->memoryC != kNone && (p.memoryC == kNone || c->memoryC < p.memoryC))
				p.memoryC = c->memoryC;
		}
		double edge = kFallbackEdgeC;
		std::string label;
		if (c != nullptr && c->edgeC != kNone) {
			edge = c->edgeC;
			label = c->arch;
		} else {
			p.known = false;
			label = "?" + archs[i];
		}
		if (first || edge < p.edgeC) p.edgeC = edge;
		if (p.classes.find(label) == std::string::npos) {
			if (!p.classes.empty()) p.classes += ",";
			p.classes += label;
		}
		first = false;
	}
	return p;
}

// Peaks are what the soak measured, per sensor; nullopt is "not readable".
struct Peaks {
	std::optional<double> edge, junction, mem;
};

enum class Outcome { Pass, Fail, Unjudged };

struct Judgement {
	Outcome outcome = Outcome::Pass;
	std::string reason;
};

// judge compares every readable sensor with its own class ceiling and Fails on
// ANY over its ceiling. A sensor with no ceiling for the class (a Halo has no
// junction row) is evidence only. A part with no readable sensor at all is
// Unjudged — exit 3 — never Pass and never Skip: it has produced no thermal
// evidence, and "the runner could not read a temperature" is not evidence that
// a thermal soak does not apply to it (on MI300 the edge sensor the runner
// used to rely on may simply not exist; the junction and mem labels are read
// for that reason). This used to be NotApplicable on a CDNA part, which the
// runner turned into a Skip — but the runner's own unread-sensor Error always
// fired first, so the Skip was unreachable, and it would have certified a part
// nobody took a temperature of if it ever had been.
inline Judgement judge(const Peaks &peaks, const Pick &pick) {
	Judgement j;
	auto over = [&](const char *name, const std::optional<double> &v, double ceil) {
		if (j.outcome == Outcome::Fail || !v || ceil == kNone || *v <= ceil) return;
		char buf[160];
		std::snprintf(buf, sizeof(buf), "peak %s temperature %.0fC exceeded the %.0fC ceiling", name,
		              *v, ceil);
		j.outcome = Outcome::Fail;
		j.reason = buf;
	};
	over("edge", peaks.edge, pick.edgeC);
	over("junction", peaks.junction, pick.junctionC);
	over("memory", peaks.mem, pick.memoryC);
	if (j.outcome == Outcome::Fail) return j;
	if (!peaks.edge && !peaks.junction && !peaks.mem) {
		j.outcome = Outcome::Unjudged;
		j.reason = "no temperature sensor (edge, junction, mem) was readable, so no ceiling was judged";
	}
	return j;
}

}  // namespace thermalceil
