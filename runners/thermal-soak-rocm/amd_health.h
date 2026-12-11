// amd_health.h — amdgpu RAS (ECC) counters and gpu_metrics throttle status,
// read from sysfs, with an honest answer for "this part does not have it".
//
// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.
//
// SHARED FILE. Byte-identical in runners/thermal-soak-rocm/ and
// runners/gpu-burn-rocm/; runners/sharedsource_test.go fails if the copies
// drift. Free of HIP so amd_health_test.cc compiles with any C++17 compiler.
//
// THE THREE ANSWERS. Every read here ends in one of
//
//   Value    the counters were read and parsed. A number.
//   Absent   the kernel interface is positively not there on a device the
//            driver is bound to (no `ras/` directory; no `gpu_metrics` file).
//            The ONLY state a runner may print as `n/a`.
//   Unknown  the interface exists (or could not be checked) and we could not
//            get an answer: unreadable, unparseable, an unrecognised
//            gpu_metrics revision, a counter that went backwards. The runner
//            OMITS the metric, so a gate on it fails closed. Absence of a
//            measurement is never a declaration, and never zero.
//
// ECC. The amdgpu RAS interface is documented in the kernel's amdgpu_ras.c
// ("RAS sysfs Error Count Interface"): one file per IP block,
// /sys/class/drm/cardN/device/ras/<block>_err_count, each holding
//
//     ue: <uncorrectable>
//     ce: <correctable>
//   [ de: <deferred> ]       (newer kernels; deferred errors are uncorrectable
//                             errors that were poisoned rather than consumed)
//
// The counts are lifetime counters, so the soak reports the DELTA over its own
// window. ecc_errors = ue + de (every uncorrectable event, because
// `eccErrors Equal 0` must not pass on a part that logged a deferred one);
// ecc_corrected = ce, which is wear evidence rather than a fault. A part
// without RAS has no `ras/` directory at all, which is Absent. LIMITATION: a
// RAS-capable ASIC booted with RAS disabled (amdgpu.ras_enable=0) also has no
// `ras/` directory and reads as Absent; the driver offers nothing to tell the
// two apart here.
//
// THROTTLE. /sys/class/drm/cardN/device/gpu_metrics is a binary table whose
// first four bytes are metrics_table_header { u16 structure_size; u8
// format_revision; u8 content_revision; } (kgd_pp_interface.h). The layout is
// per revision, natural alignment, little-endian. Only revisions whose layout
// was checked against that header are parsed:
//
//   format 1, content 1..3   discrete (Vega20/Arcturus era through RDNA3):
//                            u32 throttle_status at byte 68; content 3 adds
//                            u64 indep_throttle_status (ASIC independent bits,
//                            SMU_THROTTLER_*_BIT) at byte 112.
//   format 2, content 1..4   APU: u32 throttle_status at byte 108; content >= 2
//                            adds u64 indep_throttle_status at byte 120.
//
// Every bit in those masks is a throttle REASON (there is no idle bit), so any
// nonzero value is a throttled sample. Everything else — v1_0 and v2_0 (other
// layouts), v1_4 and later (MI300-class parts report residency accumulators,
// not a mask), v3_0 (throttle residency counters) — is Unknown, never
// "not throttled". Extending the table is a deliberate act, one revision at a
// time, with the layout read from the header.

#pragma once

#include <cctype>
#include <cstdint>
#include <cstring>
#include <filesystem>
#include <fstream>
#include <iterator>
#include <sstream>
#include <string>
#include <system_error>
#include <utility>
#include <vector>

namespace amdhealth {

enum class State { Unknown, Absent, Value };

// ── RAS ─────────────────────────────────────────────────────────────────────

struct RasCounts {
	State state = State::Unknown;
	unsigned long long uncorrected = 0;  // ue + de
	unsigned long long corrected = 0;    // ce
	int blocks = 0;
};

namespace detail {

inline bool ParseCount(const std::string &s, unsigned long long *out) {
	size_t i = 0;
	while (i < s.size() && std::isspace(static_cast<unsigned char>(s[i]))) i++;
	if (i == s.size() || !std::isdigit(static_cast<unsigned char>(s[i]))) return false;
	unsigned long long v = 0;
	for (; i < s.size() && std::isdigit(static_cast<unsigned char>(s[i])); i++) {
		const unsigned d = static_cast<unsigned>(s[i] - '0');
		if (v > (~0ULL - d) / 10) return false;
		v = v * 10 + d;
	}
	while (i < s.size() && std::isspace(static_cast<unsigned char>(s[i]))) i++;
	if (i != s.size()) return false;
	*out = v;
	return true;
}

// ParseErrCount reads one block's file. ue and ce are both required: a file
// with only one is a format we do not recognise, and guessing the other half
// as zero would understate the damage while looking complete. de is optional
// (older kernels do not print it) but must parse when present.
inline bool ParseErrCount(const std::string &body, unsigned long long *ue, unsigned long long *ce) {
	bool haveUe = false, haveCe = false;
	unsigned long long u = 0, c = 0, d = 0;
	std::istringstream in(body);
	std::string line;
	while (std::getline(in, line)) {
		const size_t colon = line.find(':');
		if (colon == std::string::npos) continue;
		std::string key = line.substr(0, colon);
		while (!key.empty() && std::isspace(static_cast<unsigned char>(key.back()))) key.pop_back();
		while (!key.empty() && std::isspace(static_cast<unsigned char>(key.front()))) key.erase(0, 1);
		unsigned long long v = 0;
		if (key != "ue" && key != "ce" && key != "de") continue;
		if (!ParseCount(line.substr(colon + 1), &v)) return false;
		if (key == "ue") {
			u = v;
			haveUe = true;
		} else if (key == "ce") {
			c = v;
			haveCe = true;
		} else {
			d = v;
		}
	}
	if (!haveUe || !haveCe) return false;
	*ue = u + d;
	*ce = c;
	return true;
}

inline bool ReadAll(const std::filesystem::path &p, std::string *out) {
	// libstdc++ throws from underflow when the "file" is a directory or the
	// read fails with EIO; an unreadable counter is Unknown, not a crash.
	try {
		std::ifstream f(p, std::ios::binary);
		if (!f) return false;
		std::string s((std::istreambuf_iterator<char>(f)), std::istreambuf_iterator<char>());
		if (f.bad()) return false;
		*out = std::move(s);
		return true;
	} catch (...) {
		return false;
	}
}

}  // namespace detail

// ReadRas sums every <block>_err_count under device/ras. `device` is the
// card's `device` directory. See the header comment for the three states.
inline RasCounts ReadRas(const std::filesystem::path &device) {
	RasCounts r;
	std::error_code ec;
	if (device.empty() || !std::filesystem::is_directory(device, ec)) return r;  // Unknown
	const auto ras = device / "ras";
	const bool exists = std::filesystem::exists(ras, ec);
	if (ec) return r;  // cannot tell: Unknown
	if (!exists) {
		r.state = State::Absent;
		return r;
	}
	std::vector<std::filesystem::path> files;
	for (std::filesystem::directory_iterator it(ras, ec), end; !ec && it != end; it.increment(ec)) {
		const auto &e = *it;
		const std::string name = e.path().filename().string();
		const std::string suffix = "_err_count";
		if (name.size() > suffix.size() &&
		    name.compare(name.size() - suffix.size(), suffix.size(), suffix) == 0) {
			files.push_back(e.path());
		}
	}
	// A ras/ directory we cannot list, or one holding no counter files, is a
	// layout we do not understand, not a zero.
	if (ec || files.empty()) return r;
	for (const auto &f : files) {
		std::string body;
		unsigned long long ue = 0, ce = 0;
		if (!detail::ReadAll(f, &body) || !detail::ParseErrCount(body, &ue, &ce)) return r;
		r.uncorrected += ue;
		r.corrected += ce;
		r.blocks++;
	}
	r.state = State::Value;
	return r;
}

struct RasDelta {
	State state = State::Unknown;
	unsigned long long uncorrected = 0;
	unsigned long long corrected = 0;
};

// RasWindow is the change between two reads. Absent needs both ends Absent.
// A counter that went DOWN (a reset mid-window) or a different block count is
// Unknown rather than clamped to zero: the interesting thing happened, and a
// zero would hide it.
inline RasDelta RasWindow(const RasCounts &start, const RasCounts &end) {
	RasDelta d;
	if (start.state == State::Absent && end.state == State::Absent) {
		d.state = State::Absent;
		return d;
	}
	if (start.state != State::Value || end.state != State::Value) return d;
	if (start.blocks != end.blocks) return d;
	if (end.uncorrected < start.uncorrected || end.corrected < start.corrected) return d;
	d.state = State::Value;
	d.uncorrected = end.uncorrected - start.uncorrected;
	d.corrected = end.corrected - start.corrected;
	return d;
}

// ── gpu_metrics throttle ────────────────────────────────────────────────────

struct ThrottleSample {
	State state = State::Unknown;
	bool throttled = false;
	unsigned long long mask = 0;
	std::string why;  // for Unknown: what stopped us, e.g. "rev3.0"
};

namespace detail {

struct MetricsLayout {
	int format, content;
	size_t throttleOff;   // u32 throttle_status
	size_t indepOff;      // u64 indep_throttle_status, 0 if the revision has none
	size_t minSize;       // bytes the layout needs
};

// Offsets follow natural alignment of the structs in kgd_pp_interface.h.
inline const MetricsLayout *FindLayout(int format, int content) {
	static const MetricsLayout kLayouts[] = {
	    {1, 1, 68, 0, 96},    {1, 2, 68, 0, 104},   {1, 3, 68, 112, 120},
	    {2, 1, 108, 0, 120},  {2, 2, 108, 120, 128}, {2, 3, 108, 120, 152},
	    {2, 4, 108, 120, 164},
	};
	for (const auto &l : kLayouts)
		if (l.format == format && l.content == content) return &l;
	return nullptr;
}

}  // namespace detail

// ParseGpuMetrics decodes the throttle fields from a raw gpu_metrics table.
inline ThrottleSample ParseGpuMetrics(const std::string &raw) {
	ThrottleSample s;
	if (raw.size() < 4) {
		s.why = "short";
		return s;
	}
	uint16_t size = 0;
	std::memcpy(&size, raw.data(), 2);
	const int format = static_cast<unsigned char>(raw[2]);
	const int content = static_cast<unsigned char>(raw[3]);
	const detail::MetricsLayout *l = detail::FindLayout(format, content);
	if (!l) {
		s.why = "rev" + std::to_string(format) + "." + std::to_string(content);
		return s;
	}
	if (size < l->minSize || raw.size() < size) {
		s.why = "truncated";
		return s;
	}
	uint32_t legacy = 0;
	std::memcpy(&legacy, raw.data() + l->throttleOff, 4);
	uint64_t indep = 0;
	if (l->indepOff) std::memcpy(&indep, raw.data() + l->indepOff, 8);
	s.state = State::Value;
	s.throttled = legacy != 0 || indep != 0;
	s.mask = l->indepOff ? indep : legacy;
	return s;
}

// ReadThrottle reads device/gpu_metrics. A missing file on a bound device is
// Absent; any other trouble is Unknown.
inline ThrottleSample ReadThrottle(const std::filesystem::path &device) {
	ThrottleSample s;
	std::error_code ec;
	if (device.empty() || !std::filesystem::is_directory(device, ec)) return s;
	const auto f = device / "gpu_metrics";
	const bool exists = std::filesystem::exists(f, ec);
	if (ec) return s;
	if (!exists) {
		s.state = State::Absent;
		return s;
	}
	std::string raw;
	if (!detail::ReadAll(f, &raw)) {
		s.why = "unreadable";
		return s;
	}
	return ParseGpuMetrics(raw);
}

// ThrottleAcc folds one device's samples over its window.
struct ThrottleAcc {
	long samples = 0;     // Value samples
	long throttled = 0;   // of those, throttled
	long events = 0;      // transitions into throttled (the first sample counts)
	unsigned long long mask = 0;
	long absent = 0;
	long unknown = 0;
	bool inThrottle = false;
	std::string why;      // first Unknown reason

	void Add(const ThrottleSample &s) {
		if (s.state == State::Absent) {
			absent++;
			return;
		}
		if (s.state != State::Value) {
			unknown++;
			if (why.empty()) why = s.why;
			return;
		}
		samples++;
		mask |= s.mask;
		if (s.throttled) {
			throttled++;
			if (!inThrottle) events++;
		}
		inThrottle = s.throttled;
	}

	// A device is Value only when it has samples and no sample failed: a window
	// partly unread cannot vouch for the part of it we did not see. Absent only
	// when EVERY sample was Absent.
	State state() const {
		if (unknown == 0 && absent == 0 && samples > 0) return State::Value;
		if (unknown == 0 && samples == 0 && absent > 0) return State::Absent;
		return State::Unknown;
	}
};

// FoldStates combines per-device answers into the node's. Absent only if every
// device is Absent, Value only if every device is Value; any mixture is
// Unknown, because a partial answer is not a smaller answer — the device that
// did not answer is the one most likely to be broken. An empty list is Unknown.
inline State FoldStates(const std::vector<State> &states) {
	if (states.empty()) return State::Unknown;
	bool allAbsent = true, allValue = true;
	for (State s : states) {
		if (s != State::Absent) allAbsent = false;
		if (s != State::Value) allValue = false;
	}
	return allAbsent ? State::Absent : allValue ? State::Value : State::Unknown;
}

}  // namespace amdhealth
