// sysfs_clocks.h — amdgpu sysfs reading and clock judgement for clockprobe-rocm.
//
// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.
//
// This header is deliberately free of HIP and of every ROCm header, for the
// same reason clockprobe keeps NVML behind nvml_dynamic.h and memory-bw keeps
// its scanner in a plain header: the part of a runner worth unit-testing is
// never the part that needs a GPU. Everything here reads ordinary files under
// a caller-supplied root and decides things, so sysfs_clocks_test.cc compiles
// with any C++17 compiler and runs on any machine — including CI, via
// runners/cxxtests_test.go.
//
// WHY SYSFS AND NOT A LIBRARY. On AMD APUs (Strix Halo / gfx1151) the vendor
// management library is the gap, not the kernel: amdsmi reports essentially
// every monitoring field as N/A on gfx1151 while the amdgpu driver exposes
// clocks, temperature, power and utilization through sysfs the whole time
// (ROCm issue #6035). rocm-smi itself reads these same files. So this runner
// goes to the source that actually answers, which also keeps the shipped image
// free of a library dependency that would misreport on exactly the hardware
// this variant exists for.
//
// The files read, all documented sysfs ABI of the amdgpu driver:
//
//   class/drm/card*/device/vendor           PCI vendor id; 0x1002 is AMD
//   class/drm/card*/device/pp_dpm_sclk      DPM levels, "N: <mhz>Mhz [*]"
//   class/drm/card*/device/gpu_busy_percent utilization, integer percent
//   .../device/hwmon/hwmon*/temp*_input     temperature by tempN_label (junction,
//                                           edge, mem), else temp1_input; milli-C
//   .../device/hwmon/hwmon*/power1_average  board/package power, microwatt
//   .../device/hwmon/hwmon*/power1_input    fallback for power1_average
//   <procRoot>/stat                         aggregate CPU jiffies, APU contention

#pragma once

#include <algorithm>
#include <cctype>
#include <filesystem>
#include <fstream>
#include <optional>
#include <sstream>
#include <string>
#include <vector>

#include "hwmon_temp.h"

namespace sysfsclocks {

// DpmTable is one parse of pp_dpm_sclk: the driver's own clock ladder.
//
// The TOP level is this part's rated clock for judgement purposes. It is the
// driver's declared ceiling for the part in this machine as configured, which
// is the honest denominator on an APU: there is no NVML-style nameplate boost
// to read, and a BIOS or power-mode change that lowers the ladder lowers the
// denominator with it rather than failing the part against a ceiling it was
// never allowed to reach.
struct DpmTable {
	std::vector<double> levelsMHz;
	// currentIndex is the level the driver marked active with '*', or -1 when
	// no line carried the marker (seen on some kernels between DPM updates).
	int currentIndex = -1;

	double ratedMHz() const {
		return levelsMHz.empty() ? 0.0 : *std::max_element(levelsMHz.begin(), levelsMHz.end());
	}
	double currentMHz() const {
		if (currentIndex < 0 || currentIndex >= static_cast<int>(levelsMHz.size())) return 0.0;
		return levelsMHz[static_cast<size_t>(currentIndex)];
	}
};

// ParseDpmSclk parses the pp_dpm_sclk format: one level per line,
// "0: 400Mhz" with " *" appended to the active level. The unit spelling is
// the driver's own ("Mhz"), matched case-insensitively because it has changed
// case across kernels before and a unit-spelling change must not read as a
// zero-level ladder.
inline bool ParseDpmSclk(const std::string &text, DpmTable *out, std::string *err) {
	DpmTable t;
	std::istringstream in(text);
	std::string line;
	while (std::getline(in, line)) {
		// Trim trailing CR/space so the '*' check is positional, not fragile.
		while (!line.empty() && (line.back() == '\r' || line.back() == ' ' || line.back() == '\t')) {
			line.pop_back();
		}
		if (line.empty()) continue;
		bool active = false;
		if (line.size() >= 1 && line.back() == '*') {
			active = true;
			line.pop_back();
			while (!line.empty() && (line.back() == ' ' || line.back() == '\t')) line.pop_back();
		}
		const auto colon = line.find(':');
		if (colon == std::string::npos) {
			if (err) *err = "pp_dpm_sclk line has no level index: '" + line + "'";
			return false;
		}
		const std::string value = line.substr(colon + 1);
		size_t i = 0;
		while (i < value.size() && std::isspace(static_cast<unsigned char>(value[i]))) i++;
		size_t start = i;
		while (i < value.size() &&
		       (std::isdigit(static_cast<unsigned char>(value[i])) || value[i] == '.')) {
			i++;
		}
		if (start == i) {
			if (err) *err = "pp_dpm_sclk line has no clock value: '" + line + "'";
			return false;
		}
		// The unit must be megahertz, whatever its case. A future driver that
		// reports a different unit here must fail the parse rather than be
		// silently read as MHz — a ladder in the wrong unit would misjudge
		// every node it touches.
		std::string unit = value.substr(i);
		std::transform(unit.begin(), unit.end(), unit.begin(),
		               [](unsigned char c) { return std::tolower(c); });
		while (!unit.empty() && std::isspace(static_cast<unsigned char>(unit.front()))) {
			unit.erase(unit.begin());
		}
		if (unit.rfind("mhz", 0) != 0) {
			if (err) *err = "pp_dpm_sclk level is not in Mhz: '" + line + "'";
			return false;
		}
		t.levelsMHz.push_back(std::stod(value.substr(start, i - start)));
		if (active) t.currentIndex = static_cast<int>(t.levelsMHz.size()) - 1;
	}
	if (t.levelsMHz.empty()) {
		if (err) *err = "pp_dpm_sclk is empty";
		return false;
	}
	*out = t;
	return true;
}

// Card is one discovered amdgpu device: its sysfs device directory, its hwmon
// directory (empty when the driver exposed no sensors), and its PCI address —
// the target of the `device` symlink, e.g. "0000:c1:00.0" — which is what lets
// a specific card be matched to a specific HIP device ordinal. See
// FindAmdgpuCardForDevice.
struct Card {
	std::filesystem::path device; // <root>/class/drm/cardN/device
	std::filesystem::path hwmon;  // <device>/hwmon/hwmonM, or empty
	std::string pciAddress;
};

inline std::optional<std::string> ReadFileTrim(const std::filesystem::path &p) {
	std::ifstream f(p);
	if (!f) return std::nullopt;
	std::stringstream ss;
	ss << f.rdbuf();
	std::string s = ss.str();
	while (!s.empty() && std::isspace(static_cast<unsigned char>(s.back()))) s.pop_back();
	return s;
}

// AllAmdgpuCards scans <root>/class/drm for every card whose PCI vendor is
// AMD (0x1002) and which exposes pp_dpm_sclk, in name order for determinism.
//
// The pp_dpm_sclk requirement is part of the selection, not a later failure:
// a display-only device or a partially initialised driver directory is not a
// part this probe can judge.
//
// FindAmdgpuCard (single-device callers) takes the first; multi-device
// callers use FindAmdgpuCardForDevice to match a SPECIFIC card to a specific
// HIP device ordinal by PCI address, never by this list's order — HIP's
// device enumeration and sysfs's directory order have no documented
// relationship.
inline std::vector<Card> AllAmdgpuCards(const std::filesystem::path &root) {
	const auto drm = root / "class" / "drm";
	std::error_code ec;
	std::vector<std::filesystem::path> entries;
	for (const auto &e : std::filesystem::directory_iterator(drm, ec)) {
		entries.push_back(e.path());
	}
	std::vector<Card> out;
	if (ec) return out;
	std::sort(entries.begin(), entries.end());
	for (const auto &p : entries) {
		const std::string name = p.filename().string();
		// cardN only; card0-DP-1 style connector entries also live here.
		if (name.rfind("card", 0) != 0 || name.find('-') != std::string::npos) continue;
		const auto device = p / "device";
		const auto vendor = ReadFileTrim(device / "vendor");
		if (!vendor || *vendor != "0x1002") continue;
		if (!std::filesystem::exists(device / "pp_dpm_sclk", ec)) continue;
		Card c;
		c.device = device;
		std::error_code linkEc;
		const auto resolved = std::filesystem::canonical(device, linkEc);
		if (!linkEc) c.pciAddress = resolved.filename().string();
		std::vector<std::filesystem::path> hwmons;
		for (const auto &h : std::filesystem::directory_iterator(device / "hwmon", ec)) {
			hwmons.push_back(h.path());
		}
		if (!hwmons.empty()) {
			std::sort(hwmons.begin(), hwmons.end());
			c.hwmon = hwmons.front();
		}
		out.push_back(c);
	}
	return out;
}

// FindAmdgpuCard is the single-device convenience: the first card
// AllAmdgpuCards finds, deterministic on a machine with more than one.
inline std::optional<Card> FindAmdgpuCard(const std::filesystem::path &root) {
	const auto all = AllAmdgpuCards(root);
	if (all.empty()) return std::nullopt;
	return all.front();
}

// FindAmdgpuCardForDevice matches a HIP device's own reported PCI
// domain/bus/device against every card sysfs shows — the same cross-check
// CUDA gets for free via cudaDeviceGetPCIBusId + nvmlDeviceGetHandleByPciBusId.
// Returns nullopt if nothing matches; callers treat that as "no sysfs
// telemetry for this device" rather than silently sampling the wrong one.
inline std::optional<Card> FindAmdgpuCardForDevice(const std::filesystem::path &root, int domain,
                                                   int bus, int device) {
	char want[16];
	std::snprintf(want, sizeof(want), "%04x:%02x:%02x.0", domain, bus, device);
	for (auto &c : AllAmdgpuCards(root)) {
		if (c.pciAddress == want) return c;
	}
	return std::nullopt;
}

inline std::optional<double> ReadNumber(const std::filesystem::path &p) {
	const auto s = ReadFileTrim(p);
	if (!s || s->empty()) return std::nullopt;
	try {
		size_t pos = 0;
		const double v = std::stod(*s, &pos);
		if (pos == 0) return std::nullopt;
		return v;
	} catch (...) {
		return std::nullopt;
	}
}

// ReadTempC reads the part's temperature by hwmon label (junction, edge, mem),
// falling back to temp1_input; see hwmon_temp.h.
inline std::optional<double> ReadTempC(const Card &c) { return hwmontemp::ReadTempC(c.hwmon); }

// ReadPowerW reads hwmon power1_average (microwatt), falling back to
// power1_input — the same order Glimmer's own sysfs probe uses.
inline std::optional<double> ReadPowerW(const Card &c) {
	if (c.hwmon.empty()) return std::nullopt;
	if (const auto v = ReadNumber(c.hwmon / "power1_average")) return *v / 1e6;
	if (const auto v = ReadNumber(c.hwmon / "power1_input")) return *v / 1e6;
	return std::nullopt;
}

// ReadPowerCapW and ReadPowerCapDefaultW read hwmon power1_cap (the limit the
// driver is enforcing) and power1_cap_default (the limit it ships with), both
// microwatt. A part that does not expose them answers nothing, and the caller
// reports the ratio as omitted rather than inventing a limit (#655).
inline std::optional<double> ReadPowerCapW(const Card &c) {
	if (c.hwmon.empty()) return std::nullopt;
	const auto v = ReadNumber(c.hwmon / "power1_cap");
	if (!v || *v <= 0) return std::nullopt;
	return *v / 1e6;
}
inline std::optional<double> ReadPowerCapDefaultW(const Card &c) {
	if (c.hwmon.empty()) return std::nullopt;
	const auto v = ReadNumber(c.hwmon / "power1_cap_default");
	if (!v || *v <= 0) return std::nullopt;
	return *v / 1e6;
}

// MclkRating is the memory clock ladder's top (pp_dpm_mclk, the same grammar
// as pp_dpm_sclk): memClockPct's denominator (#301), and the catalog check's.
//
// Three states, under the rule the SM ladder follows (#969). Known: the top
// level, in MHz. NotApplicable: the driver exposes NO pp_dpm_mclk at all on a
// card whose pp_dpm_sclk it does expose — the driver's own statement that this
// part has no memory clock ladder to rate, so memClockPct is declared n/a.
// Unreadable: the file is there and could not be read or parsed, or has no
// positive level — missing evidence, which leaves the part unjudged (Error).
struct MclkRating {
	enum State { Known, NotApplicable, Unreadable };
	State state = Unreadable;
	double mhz = 0;
	std::string why; // Unreadable only
};

inline MclkRating ReadMclkRating(const Card &c) {
	MclkRating r;
	const auto path = c.device / "pp_dpm_mclk";
	std::error_code ec;
	const bool present = std::filesystem::exists(path, ec);
	if (ec) {
		r.why = "pp_dpm_mclk could not be checked: " + ec.message();
		return r;
	}
	if (!present) {
		r.state = MclkRating::NotApplicable;
		return r;
	}
	const auto text = ReadFileTrim(path);
	if (!text) {
		r.why = "pp_dpm_mclk is present but unreadable";
		return r;
	}
	DpmTable t;
	std::string err;
	if (!ParseDpmSclk(*text, &t, &err)) {
		r.why = "pp_dpm_mclk does not parse: " + err;
		return r;
	}
	if (!(t.ratedMHz() > 0)) {
		r.why = "pp_dpm_mclk ladder has no positive level";
		return r;
	}
	r.state = MclkRating::Known;
	r.mhz = t.ratedMHz();
	return r;
}

// ReadMclkCurrentMHz is the memory clock level the driver marked active in
// pp_dpm_mclk. Nullopt when it cannot be read, does not parse, or no level
// carries the marker: one missed sample, never a zero.
inline std::optional<double> ReadMclkCurrentMHz(const Card &c) {
	const auto text = ReadFileTrim(c.device / "pp_dpm_mclk");
	if (!text) return std::nullopt;
	DpmTable t;
	std::string err;
	if (!ParseDpmSclk(*text, &t, &err) || t.currentIndex < 0) return std::nullopt;
	return t.currentMHz();
}

inline std::optional<double> ReadBusyPct(const Card &c) {
	return ReadNumber(c.device / "gpu_busy_percent");
}

// ComputeUnits reconciles HIP's multiProcessorCount with the vendor tool's
// compute-unit count. On RDNA (gfx10, gfx11, gfx12) HIP reports WORKGROUP
// PROCESSORS and the architecture documents two compute units per WGP, so a
// gfx1151 reports 20 to HIP and 40 to amd-smi (#534); on GCN/CDNA (gfx9) the two
// are the same thing. Both figures are reported; the CU count is the one the
// architecture documents and the one the load is sized from, so the runner and
// the vendor tool no longer disagree about the part.
struct ComputeUnits {
	int hipCount = 0;       // multiProcessorCount as HIP reported it
	int computeUnits = 0;   // the architecture's compute-unit count
	bool hipCountIsWgp = false;
};

inline bool IsRdnaTarget(const std::string &gfxTarget) {
	// "gfx1151", "gfx1100:sramecc-:xnack-": gfx10/11/12 are RDNA; gfx9xx is not.
	if (gfxTarget.rfind("gfx", 0) != 0 || gfxTarget.size() < 6) return false;
	const std::string major = gfxTarget.substr(3, 2);
	return major == "10" || major == "11" || major == "12";
}

inline ComputeUnits ResolveComputeUnits(const std::string &gfxTarget, int hipCount) {
	ComputeUnits c;
	c.hipCount = hipCount;
	if (hipCount <= 0) return c;
	c.hipCountIsWgp = IsRdnaTarget(gfxTarget);
	c.computeUnits = c.hipCountIsWgp ? hipCount * 2 : hipCount;
	return c;
}

// CpuTimes is one snapshot of the aggregate "cpu" line of /proc/stat. The
// counters are host-wide (a container's /proc/stat is not cgroup-scoped), which
// is exactly what an APU needs: the cores that share the GPU's power budget are
// the socket's, not the pod's.
struct CpuTimes {
	unsigned long long busy = 0;
	unsigned long long total = 0;
};

// ParseProcStatCpu reads the aggregate line: "cpu user nice system idle iowait
// irq softirq steal ...". Idle time is idle + iowait; everything else counts
// as busy. guest/guest_nice are already inside user/nice and are not re-added.
inline bool ParseProcStatCpu(const std::string &text, CpuTimes *out) {
	std::istringstream in(text);
	std::string line;
	while (std::getline(in, line)) {
		if (line.rfind("cpu ", 0) != 0) continue;
		std::istringstream f(line.substr(4));
		unsigned long long v[8] = {0, 0, 0, 0, 0, 0, 0, 0};
		int n = 0;
		while (n < 8 && (f >> v[n])) n++;
		if (n < 4) return false;
		const unsigned long long idle = v[3] + (n > 4 ? v[4] : 0);
		unsigned long long total = 0;
		for (int i = 0; i < n; i++) total += v[i];
		out->total = total;
		out->busy = total - std::min(total, idle);
		return true;
	}
	return false;
}

inline std::optional<CpuTimes> ReadCpuTimes(const std::filesystem::path &procRoot) {
	const auto text = ReadFileTrim(procRoot / "stat");
	if (!text) return std::nullopt;
	CpuTimes t;
	if (!ParseProcStatCpu(*text, &t)) return std::nullopt;
	return t;
}

// CpuBusyPct is the mean CPU utilization between two snapshots, nullopt when
// the counters did not advance (no interval to average over) or went backwards.
inline std::optional<double> CpuBusyPct(const CpuTimes &a, const CpuTimes &b) {
	if (b.total <= a.total || b.busy < a.busy) return std::nullopt;
	return 100.0 * static_cast<double>(b.busy - a.busy) / static_cast<double>(b.total - a.total);
}

// Judgement is the runner's decision, separated from I/O so the truth table in
// sysfs_clocks_test.cc can exercise every row without hardware.
struct Judgement {
	bool pass = false;
	// floorBasis is "general" or "thermal" — which floor the run was judged
	// against, mirroring clockprobe's clock_floor_basis.
	const char *floorBasis = "general";
	double floorAppliedPct = 0.0;
	// throttleClassification: "none" at speed; "thermal" with thermal evidence;
	// "unknown" when slow without it. sysfs has no NVML-style reason mask, so
	// this vocabulary is deliberately smaller than clockprobe's and never
	// guesses a cause it cannot observe.
	const char *throttleClassification = "none";
	// idleClockLock is TRI-STATE ("true"|"false"|"unknown") for the same
	// reason clockprobe's pd_wedge_suspected is: without a temperature the
	// lock cannot be told from a thermal throttle, and without a utilization
	// reading "busy while slow" cannot be established. An unknown must never
	// collapse into an all-clear.
	const char *idleClockLock = "false";
	// loadNotApplied: the part was slow AND the driver says it was mostly
	// idle, so the clock that was read is an idle clock and says nothing about
	// the part under load. That is not a measurement, so the runner reports
	// it as an ERROR (unjudged, retried), never a Fail. Measured on a Strix
	// Halo: a load loop feeding the GPU ~1% of the time read 22% of the
	// ladder top, which the general floor would otherwise have condemned.
	bool loadNotApplied = false;
	// powerShared: an APU, slow, cool and busy WHILE the CPU cores were busy
	// too. The GPU and CPU share one package power budget there, so a clock
	// collapse is the SoC handing power to the cores, not a lock: measured on
	// a Strix Halo, 100% of ladder top under GPU-only load fell to 41% with
	// all cores busy, at 43.8 C and 98% GPU busy, and recovered to 100% when
	// the CPU load stopped. The clock says nothing about the silicon, so the
	// runner reports an ERROR (unjudged, retried), never a Fail.
	bool powerShared = false;
};

// kLoadAppliedBusyPct is the utilization below which a slow part is judged
// unloaded rather than slow. A saturating load reads 90%+; an idle part reads
// ~0-1%. The bar is low on purpose: between it and the lock signature's 80%
// the slow part is still judged, just without a lock verdict.
constexpr double kLoadAppliedBusyPct = 25.0;

// kSharedCpuBusyPct is the mean CPU utilization at or above which an APU's
// package power budget is treated as contended. The bar is deliberately well
// under the all-cores-busy case that was measured (it collapsed sclk by 59%):
// the runner's own CPU cost is a few percent of one core, so anything near
// this is other work on the socket.
constexpr double kSharedCpuBusyPct = 50.0;

// Judge applies the same fail-closed rules clockprobe applies, with the amdgpu
// idle-clock lock (ROCm issue #5750) in the role the PD wedge plays on GB10:
// the part reports healthy — busy, cool — and simply runs at a fraction of its
// ladder's top. The signature is slow + cool + busy.
//
// The lenient thermal floor is bought ONLY by thermal evidence: a part whose
// temperature could not be read is judged on the strict general floor, because
// an unknown measurement must never buy leniency.
inline Judgement Judge(double sustainedPct,
                       bool tempKnown, double maxTempC,
                       bool busyKnown, double meanBusyPct,
                       double floorPct, double thermalFloorPct, double thermalTempC,
                       bool apu = false, bool cpuKnown = false, double meanCpuPct = 0.0) {
	Judgement j;
	const bool thermal = tempKnown && maxTempC >= thermalTempC;

	j.floorAppliedPct = floorPct;
	if (thermal) {
		j.floorAppliedPct = std::min(floorPct, thermalFloorPct);
		j.floorBasis = "thermal";
	}
	j.pass = sustainedPct >= j.floorAppliedPct;

	if (thermal) {
		j.throttleClassification = "thermal";
	} else if (!j.pass) {
		j.throttleClassification = "unknown";
	}

	if (j.pass) {
		j.idleClockLock = "false";
	} else if (!tempKnown || thermal) {
		// Hot and slow is a throttle, not a lock; unknown temperature cannot
		// distinguish the two.
		j.idleClockLock = thermal ? "false" : "unknown";
	} else if (!busyKnown) {
		j.idleClockLock = "unknown";
	} else if (meanBusyPct < kLoadAppliedBusyPct) {
		j.idleClockLock = "unknown";
		j.loadNotApplied = true;
	} else if (apu && !cpuKnown) {
		// Shared power budget and no reading of the other consumer: the
		// signature cannot be told from power sharing, so it is not claimed.
		j.idleClockLock = "unknown";
	} else if (apu && meanCpuPct >= kSharedCpuBusyPct) {
		j.idleClockLock = "unknown";
		j.powerShared = true;
	} else {
		// Slow, cool, and the driver says the part is working: the #5750
		// signature. 80% is a deliberately high bar — the load this runner
		// applies saturates a healthy part, so anything busier than that
		// while cool and slow is the lock, not an idle machine.
		j.idleClockLock = meanBusyPct >= 80.0 ? "true" : "unknown";
	}
	return j;
}

// DeviceKey is one device's answer for a clock key the device fold combines
// (sustained_clock_pct, min_sm_clock_pct): whether it reported a value, and
// whether its Judgement was powerShared, which withdraws both keys.
struct DeviceKey {
	bool reported = false;
	bool powerShared = false;
};

// WithdrawnForPowerSharing decides whether the node prints a fold key the fold
// has no value for as "n/a". It is n/a only when at least one device did not
// report the key and EVERY such device withdrew it because the APU's package
// power was shared: the runner looked, and the clock it read is a statement
// about the SoC's power arbitration, not the part, so a RequiredIfMeasurable
// gate on it is not evaluated. Any other absence — a device whose probe failed
// before it sampled, a device that simply did not report, or a mix of those
// with power sharing — stays an OMISSION, so a gate on the key fails closed
// (device_fold.h: absence is not a declaration). A key the fold has a value
// for is printed as that value and never reaches here.
inline bool WithdrawnForPowerSharing(bool foldHasValue, const std::vector<DeviceKey> &devices) {
	if (foldHasValue) return false;
	bool anyWithdrawn = false;
	for (const auto &d : devices) {
		if (d.reported) continue;
		if (!d.powerShared) return false;
		anyWithdrawn = true;
	}
	return anyWithdrawn;
}

} // namespace sysfsclocks
