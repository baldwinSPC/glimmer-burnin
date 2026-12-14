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
// window. The uncorrected count is ue + de (every uncorrectable event, because
// `eccUncorrected Equal 0` must not pass on a part that logged a deferred one);
// the corrected count is ce, which is wear evidence rather than a fault. The
// soak prints them as ecc_uncorrected and ecc_corrected, and their sum as
// ecc_errors, the registry's meaning of eccErrors (#752). A part
// without RAS has no `ras/` directory at all, which is Absent. LIMITATION: a
// RAS-capable ASIC booted with RAS disabled (amdgpu.ras_enable=0) also has no
// `ras/` directory and reads as Absent; the driver offers nothing to tell the
// two apart here.
//
// THROTTLE. /sys/class/drm/cardN/device/gpu_metrics is a binary table whose
// first four bytes are metrics_table_header { u16 structure_size; u8
// format_revision; u8 content_revision; }. The layout is per revision. Offsets
// below were derived from drivers/gpu/drm/amd/include/kgd_pp_interface.h (Linux
// master, last touched by commit ad6eb088a508d927641c8a76d1ca7911dfb7c80b,
// 2026-10-15; natural alignment, no packing, LP64 little-endian) and are
// RECOMPUTED by amd_health_test.cc from a verbatim copy of those structs
// (gpu_metrics_upstream.h), so a hand-typed number cannot drift. The table
// requires structure_size to equal sizeof() of the revision exactly.
//
// There are three kinds of revision, and they answer differently:
//
//   MASK       (v1_0..v1_3, v2_0..v2_4) u32 throttle_status, and from v1_3 /
//              v2_2 a u64 indep_throttle_status. Every bit is a throttle
//              REASON (no idle bit), so any nonzero is a throttled sample.
//              Populated by Arcturus/Aldebaran (MI100/MI200), Navi3x and the
//              APUs through v2_x (kernel smu11/13/12 ppt files).
//   RESIDENCY  (v1_6..v1_8 for MI300-class, v3_0 for the Strix-class APUs, and
//              the v1_9 attribute stream that replaced v1_8 in the kernel after
//              v6.17) there is no mask, only counters the firmware increments
//              while a throttler is engaged: prochot / ppt / socket thermal /
//              VR thermal / HBM thermal ("accumulated throttler residencies",
//              *_residency_acc) and, per XCP partition in v1_7/v1_8,
//              gfx_below_host_limit_*_acc; v3_0 has throttle_residency_*
//              ("Counter that is incremented on every metrics table update when
//              <throttler> was engaged", smu14_driver_if_v14_0_0.h). A sample is
//              throttled when any counter ADVANCED since the previous sample, so
//              the first sample is only a baseline and an interval needs two.
//              The counters wrap, so the difference is taken modulo their width;
//              an all-ones value is the driver's "not populated" marker and is
//              ignored. A reading where no counter is populated is Unknown.
//   UNPOPULATED (v1_4, v1_5) the table has a throttle_status field but the
//              MI300 driver sets it to a constant 0 (smu_v13_0_6_ppt.c,
//              `gpu_metrics->throttle_status = 0;` through v6.12), so reading
//              it as "not throttled" would be exactly the fabricated zero this
//              file exists to avoid. Unknown.
//
// v1_9 is a self-describing attribute stream: { header; int attr_count; then
// attr_count x { u64 encoding; value[inst] } } packed, with the encoding
// (unit<<24 | type<<20 | id<<10 | inst) from kgd_pp_interface.h. It is parsed by
// walking it, keyed on attribute id, so it needs no per-revision offsets.
//
// Anything else — an unknown revision, a size that does not match, a malformed
// stream — is Unknown, never "not throttled".

#pragma once

#include <cctype>
#include <cstdint>
#include <cstring>
#include <filesystem>
#include <fstream>
#include <iterator>
#include <optional>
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

struct Counter {
	unsigned long long value = 0;
	int width = 4;      // bytes: 4 or 8, for the modular difference
	bool avail = true;  // false when the driver left the all-ones marker
};

struct ThrottleSample {
	State state = State::Unknown;
	bool throttled = false;          // MASK revisions
	unsigned long long mask = 0;     // MASK revisions
	bool residency = false;          // RESIDENCY revisions: counters below
	std::vector<Counter> counters;
	std::string why;  // for Unknown: what stopped us, e.g. "rev3.0"
};

namespace detail {

enum class Kind { Mask, Residency, Unpopulated };

struct Range {
	size_t off;
	int width;
	int count;
};

struct MetricsLayout {
	int format, content;
	Kind kind;
	size_t size;         // sizeof(struct gpu_metrics_vF_C): structure_size must equal it
	size_t throttleOff;  // Mask: u32 throttle_status
	size_t indepOff;     // Mask: u64 indep_throttle_status, 0 if none
	std::vector<Range> ranges;  // Residency: counter arrays
};

// Per-XCP partition stats inside gpu_metrics_v1_7 / v1_8: NUM_XCP (8) entries,
// each with MAX_XCC (8) u64 counters per field.
constexpr int kNumXcp = 8;
constexpr int kMaxXcc = 8;

inline void AddXcp(std::vector<Range> *r, size_t base, size_t stride, size_t field) {
	for (int i = 0; i < kNumXcp; i++) r->push_back({base + i * stride + field, 8, kMaxXcc});
}

// Offsets and sizes: see the header comment; recomputed by amd_health_test.cc.
inline const std::vector<MetricsLayout> &Layouts() {
	static const std::vector<MetricsLayout> kLayouts = [] {
		std::vector<MetricsLayout> v;
		v.push_back({1, 0, Kind::Mask, 80, 68, 0, {}});
		v.push_back({1, 1, Kind::Mask, 96, 68, 0, {}});
		v.push_back({1, 2, Kind::Mask, 104, 68, 0, {}});
		v.push_back({1, 3, Kind::Mask, 120, 68, 112, {}});
		v.push_back({1, 4, Kind::Unpopulated, 288, 40, 0, {}});
		v.push_back({1, 5, Kind::Unpopulated, 360, 104, 0, {}});
		v.push_back({1, 6, Kind::Residency, 1664, 0, 0, {{36, 4, 5}}});
		{
			MetricsLayout l{1, 7, Kind::Residency, 2208, 0, 0, {{44, 4, 5}}};
			AddXcp(&l.ranges, 344, 232, 168);  // gfx_below_host_limit_acc
			v.push_back(l);
		}
		{
			MetricsLayout l{1, 8, Kind::Residency, 3872, 0, 0, {{44, 4, 5}}};
			AddXcp(&l.ranges, 344, 440, 184);  // gfx_below_host_limit_ppt_acc
			AddXcp(&l.ranges, 344, 440, 248);  // gfx_below_host_limit_thm_acc
			AddXcp(&l.ranges, 344, 440, 376);  // gfx_below_host_limit_total_acc
			v.push_back(l);
		}
		v.push_back({2, 0, Kind::Mask, 120, 112, 0, {}});
		v.push_back({2, 1, Kind::Mask, 120, 108, 0, {}});
		v.push_back({2, 2, Kind::Mask, 128, 108, 120, {}});
		v.push_back({2, 3, Kind::Mask, 152, 108, 120, {}});
		v.push_back({2, 4, Kind::Mask, 168, 108, 120, {}});
		v.push_back({3, 0, Kind::Residency, 264, 0, 0, {{228, 4, 7}}});
		return v;
	}();
	return kLayouts;
}

inline const MetricsLayout *FindLayout(int format, int content) {
	for (const auto &l : Layouts())
		if (l.format == format && l.content == content) return &l;
	return nullptr;
}

// amdgpu_metrics_attr_id values for the throttle counters in a v1_9 stream
// (enum amdgpu_metrics_attr_id; the test pins them to the upstream enum).
constexpr int kAttrProchotResidencyAcc = 10;
constexpr int kAttrPptResidencyAcc = 11;
constexpr int kAttrSocketThmResidencyAcc = 12;
constexpr int kAttrVrThmResidencyAcc = 13;
constexpr int kAttrHbmThmResidencyAcc = 14;
constexpr int kAttrGfxBelowHostLimitPptAcc = 44;
constexpr int kAttrGfxBelowHostLimitThmAcc = 45;
constexpr int kAttrGfxBelowHostLimitTotalAcc = 47;

inline bool IsThrottleAttr(int id) {
	return (id >= kAttrProchotResidencyAcc && id <= kAttrHbmThmResidencyAcc) ||
	       id == kAttrGfxBelowHostLimitPptAcc || id == kAttrGfxBelowHostLimitThmAcc ||
	       id == kAttrGfxBelowHostLimitTotalAcc;
}

inline bool ReadLE(const std::string &raw, size_t off, int width, unsigned long long *out) {
	if (off + static_cast<size_t>(width) > raw.size()) return false;
	unsigned long long v = 0;
	for (int i = width - 1; i >= 0; i--) v = (v << 8) | static_cast<unsigned char>(raw[off + i]);
	*out = v;
	return true;
}

inline Counter MakeCounter(unsigned long long v, int width) {
	Counter c;
	c.value = v;
	c.width = width;
	c.avail = v != (width == 8 ? ~0ULL : 0xFFFFFFFFULL);
	return c;
}

// ParseAttrStream walks a v1_9 table. Every length is checked before it is
// used; any inconsistency is a failure (Unknown), never a partial answer.
inline bool ParseAttrStream(const std::string &raw, std::vector<Counter> *out) {
	unsigned long long n = 0;
	if (!ReadLE(raw, 4, 4, &n) || n > 4096) return false;
	size_t off = 8;
	static const int kTypeBytes[] = {1, 1, 2, 2, 4, 4, 8, 8};
	for (unsigned long long i = 0; i < n; i++) {
		unsigned long long enc = 0;
		if (!ReadLE(raw, off, 8, &enc)) return false;
		const int type = static_cast<int>((enc >> 20) & 0xF);
		const int id = static_cast<int>((enc >> 10) & 0x3FF);
		const unsigned long long inst = enc & 0x3FF;
		if (type >= 8 || inst == 0) return false;
		const int w = kTypeBytes[type];
		const size_t bytes = static_cast<size_t>(w) * static_cast<size_t>(inst);
		off += 8;
		if (off + bytes > raw.size()) return false;
		if (IsThrottleAttr(id)) {
			if (w != 4 && w != 8) return false;
			for (unsigned long long k = 0; k < inst; k++) {
				unsigned long long v = 0;
				if (!ReadLE(raw, off + k * w, w, &v)) return false;
				out->push_back(MakeCounter(v, w));
			}
		}
		off += bytes;
	}
	return off == raw.size();
}

}  // namespace detail

// ParseGpuMetrics decodes the throttle state from a raw gpu_metrics table.
inline ThrottleSample ParseGpuMetrics(const std::string &raw) {
	ThrottleSample s;
	if (raw.size() < 4) {
		s.why = "short";
		return s;
	}
	unsigned long long size = 0;
	detail::ReadLE(raw, 0, 2, &size);
	const int format = static_cast<unsigned char>(raw[2]);
	const int content = static_cast<unsigned char>(raw[3]);
	const std::string rev = "rev" + std::to_string(format) + "." + std::to_string(content);

	if (format == 1 && content == 9) {
		if (size != raw.size()) {
			s.why = rev + "-size";
			return s;
		}
		std::vector<Counter> c;
		if (!detail::ParseAttrStream(raw, &c)) {
			s.why = rev + "-malformed";
			return s;
		}
		s.residency = true;
		s.counters = std::move(c);
		bool any = false;
		for (const auto &x : s.counters) any = any || x.avail;
		if (!any) {
			s.why = rev + "-no-counters";
			return s;
		}
		s.state = State::Value;
		return s;
	}

	const detail::MetricsLayout *l = detail::FindLayout(format, content);
	if (!l) {
		s.why = rev;
		return s;
	}
	if (size != l->size || raw.size() < l->size) {
		s.why = rev + "-size";
		return s;
	}
	switch (l->kind) {
	case detail::Kind::Unpopulated:
		s.why = rev + "-throttle-unpopulated";
		return s;
	case detail::Kind::Mask: {
		unsigned long long legacy = 0, indep = 0;
		detail::ReadLE(raw, l->throttleOff, 4, &legacy);
		if (l->indepOff) detail::ReadLE(raw, l->indepOff, 8, &indep);
		s.state = State::Value;
		s.throttled = legacy != 0 || indep != 0;
		s.mask = l->indepOff ? indep : legacy;
		return s;
	}
	case detail::Kind::Residency: {
		s.residency = true;
		for (const auto &r : l->ranges) {
			for (int k = 0; k < r.count; k++) {
				unsigned long long v = 0;
				if (!detail::ReadLE(raw, r.off + static_cast<size_t>(k) * r.width, r.width, &v)) {
					s.residency = false;
					s.counters.clear();
					s.why = rev + "-truncated";
					return s;
				}
				s.counters.push_back(detail::MakeCounter(v, r.width));
			}
		}
		bool any = false;
		for (const auto &x : s.counters) any = any || x.avail;
		if (!any) {
			s.why = rev + "-no-counters";
			return s;
		}
		s.state = State::Value;
		return s;
	}
	}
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

// ── gpu_metrics telemetry (#663) ────────────────────────────────────────────
//
// Beyond throttle status, gpu_metrics carries voltage-regulator temperatures and
// per-rail power that hwmon does not expose. Only the revisions whose UNITS the
// kernel header states are decoded; a figure whose unit is a guess is not a
// measurement. From kgd_pp_interface.h (the same blob as gpu_metrics_upstream.h,
// commit ad6eb088a508d927641c8a76d1ca7911dfb7c80b):
//
//   v1_4..v1_8 (MI300-class, smu_v13_0_6/12): "Temperature (Celsius)"
//              temperature_vrsoc (u16) at offset 8; "Power (Watts)"
//              curr_socket_power (u16) at offset 10. No fan field, no per-rail
//              power, no fclk.
//   v1_9       self-describing attributes, each carrying its unit in the
//              encoding (AMDGPU_METRICS_UNIT_TEMP_1 = Celsius, POWER_1 = Watts).
//              TEMPERATURE_VRSOC (id 2) and the VR_TEMP_* rails (ids 60..80)
//              are VR temperatures; CURR_SOCKET_POWER (id 3) is socket power.
//              An attribute whose unit is not the one expected is skipped.
//   v2_4       "Power/Energy (unit: mW)": average_socket_power, _cpu_power,
//              _soc_power, _gfx_power (u16) at 40, 42, 44, 46.
//   v3_0       "[mW]": average_socket_power (u32) at 112, average_gfx_power
//              (u32) at 124, average_all_core_power (u32, "sum of core power
//              across all cores") at 132.
//
// v1_0..v1_3 and v2_0..v2_3 carry VR temperatures and power too, but their
// header states no unit, so they are Unknown here, never a number. The offsets
// are recomputed from the verbatim structs by amd_telemetry_test.cc. An all-ones
// field is the driver's "not populated" marker and is left out, not zeroed.

struct Telemetry {
	State state = State::Unknown;  // Value: a revision decoded here was read
	std::optional<double> vrTempMaxC;  // hottest VR sensor in this table
	std::optional<double> socketPowerW;
	std::optional<double> gfxPowerW;
	std::optional<double> socPowerW;
	std::optional<double> cpuPowerW;
	std::string why;  // for Unknown
};

namespace detail {

// enum amdgpu_metrics_attr_id / amdgpu_metrics_attr_unit values (the test pins
// them to the upstream enums).
constexpr int kAttrTemperatureVrsoc = 2;
constexpr int kAttrCurrSocketPower = 3;
constexpr int kAttrVrTempFirst = 60;  // AMDGPU_METRICS_ATTR_ID_VR_TEMP_VDDCR_SOCIO_A
constexpr int kAttrVrTempLast = 80;   // AMDGPU_METRICS_ATTR_ID_VR_TEMP_VDDAN_075
constexpr int kUnitTemp1 = 2;         // AMDGPU_METRICS_UNIT_TEMP_1, degrees Celsius
constexpr int kUnitPower1 = 3;        // AMDGPU_METRICS_UNIT_POWER_1, watts

inline void MaxInto(std::optional<double> *dst, double v) {
	if (!*dst || v > **dst) *dst = v;
}

// Field reads one little-endian field and drops the all-ones marker.
inline bool Field(const std::string &raw, size_t off, int width, double scale, std::optional<double> *dst) {
	unsigned long long v = 0;
	if (!ReadLE(raw, off, width, &v)) return false;
	const unsigned long long ones = width == 8 ? ~0ULL : ((1ULL << (8 * width)) - 1);
	if (v != ones) *dst = static_cast<double>(v) * scale;
	return true;
}

inline bool TelemetryAttrStream(const std::string &raw, Telemetry *t) {
	unsigned long long n = 0;
	if (!ReadLE(raw, 4, 4, &n) || n > 4096) return false;
	size_t off = 8;
	static const int kTypeBytes[] = {1, 1, 2, 2, 4, 4, 8, 8};
	for (unsigned long long i = 0; i < n; i++) {
		unsigned long long enc = 0;
		if (!ReadLE(raw, off, 8, &enc)) return false;
		const int unit = static_cast<int>((enc >> 24) & 0xFF);
		const int type = static_cast<int>((enc >> 20) & 0xF);
		const int id = static_cast<int>((enc >> 10) & 0x3FF);
		const unsigned long long inst = enc & 0x3FF;
		if (type >= 8 || inst == 0) return false;
		const int w = kTypeBytes[type];
		const size_t bytes = static_cast<size_t>(w) * static_cast<size_t>(inst);
		off += 8;
		if (off + bytes > raw.size()) return false;
		const bool signedType = (type % 2) == 1;
		const bool vr = id == kAttrTemperatureVrsoc || (id >= kAttrVrTempFirst && id <= kAttrVrTempLast);
		const bool power = id == kAttrCurrSocketPower;
		if (!signedType && ((vr && unit == kUnitTemp1) || (power && unit == kUnitPower1))) {
			for (unsigned long long k = 0; k < inst; k++) {
				std::optional<double> v;
				if (!Field(raw, off + k * w, w, 1.0, &v)) return false;
				if (!v) continue;
				if (vr) MaxInto(&t->vrTempMaxC, *v);
				else MaxInto(&t->socketPowerW, *v);
			}
		}
		off += bytes;
	}
	return off == raw.size();
}

}  // namespace detail

// ParseGpuMetricsTelemetry decodes VR temperatures and rail power from a raw
// gpu_metrics table. See the section comment for which revisions are read.
inline Telemetry ParseGpuMetricsTelemetry(const std::string &raw) {
	Telemetry t;
	if (raw.size() < 4) {
		t.why = "short";
		return t;
	}
	unsigned long long size = 0;
	detail::ReadLE(raw, 0, 2, &size);
	const int format = static_cast<unsigned char>(raw[2]);
	const int content = static_cast<unsigned char>(raw[3]);
	const std::string rev = "rev" + std::to_string(format) + "." + std::to_string(content);
	if (size != raw.size()) {
		t.why = rev + "-size";
		return t;
	}
	bool ok = false;
	if (format == 1 && content == 9) {
		ok = detail::TelemetryAttrStream(raw, &t);
		if (!ok) t.why = rev + "-malformed";
	} else if (format == 1 && content >= 4 && content <= 8) {
		const detail::MetricsLayout *l = detail::FindLayout(format, content);
		ok = l != nullptr && size == l->size && detail::Field(raw, 8, 2, 1.0, &t.vrTempMaxC) &&
		     detail::Field(raw, 10, 2, 1.0, &t.socketPowerW);
		if (!ok) t.why = rev + "-size";
	} else if (format == 2 && content == 4) {
		ok = size == 168 && detail::Field(raw, 40, 2, 1e-3, &t.socketPowerW) &&
		     detail::Field(raw, 42, 2, 1e-3, &t.cpuPowerW) && detail::Field(raw, 44, 2, 1e-3, &t.socPowerW) &&
		     detail::Field(raw, 46, 2, 1e-3, &t.gfxPowerW);
		if (!ok) t.why = rev + "-size";
	} else if (format == 3 && content == 0) {
		ok = size == 264 && detail::Field(raw, 112, 4, 1e-3, &t.socketPowerW) &&
		     detail::Field(raw, 124, 4, 1e-3, &t.gfxPowerW) && detail::Field(raw, 132, 4, 1e-3, &t.cpuPowerW);
		if (!ok) t.why = rev + "-size";
	} else {
		t.why = rev + "-units-not-stated";
	}
	if (!ok) {
		t = Telemetry{State::Unknown, {}, {}, {}, {}, {}, t.why};
		return t;
	}
	t.state = State::Value;
	return t;
}

// ReadGpuMetrics reads device/gpu_metrics ONCE and decodes both the throttle
// state and the telemetry from it: reading the file asks the SMU for a fresh
// table, so the soak should not do it twice per sample. A missing file on a
// bound device is Absent for both.
inline void ReadGpuMetrics(const std::filesystem::path &device, ThrottleSample *thr, Telemetry *tel) {
	*thr = ThrottleSample{};
	*tel = Telemetry{};
	std::error_code ec;
	if (device.empty() || !std::filesystem::is_directory(device, ec)) return;
	const auto f = device / "gpu_metrics";
	const bool exists = std::filesystem::exists(f, ec);
	if (ec) return;
	if (!exists) {
		thr->state = State::Absent;
		tel->state = State::Absent;
		return;
	}
	std::string raw;
	if (!detail::ReadAll(f, &raw)) {
		thr->why = tel->why = "unreadable";
		return;
	}
	*thr = ParseGpuMetrics(raw);
	*tel = ParseGpuMetricsTelemetry(raw);
}

// ── hwmon fan and DPM clocks (#663) ─────────────────────────────────────────

// FanReading is the fan's commanded level as a percentage of its maximum. The
// kernel's amdgpu hwmon interface (docs.kernel.org/gpu/amdgpu/thermal.html)
// documents pwm1 as the "pulse width modulation fan level (0-255)" and pwm1_max
// as its maximum; the percentage is pwm1 / pwm1_max, with 255 when pwm1_max is
// not there. A card with no pwm1 (a passively cooled OAM or an APU) is Absent.
struct FanReading {
	State state = State::Unknown;
	double pct = 0;
};

inline FanReading ReadFanPct(const std::filesystem::path &hwmon) {
	FanReading r;
	std::error_code ec;
	if (hwmon.empty() || !std::filesystem::is_directory(hwmon, ec)) return r;
	const auto f = hwmon / "pwm1";
	const bool exists = std::filesystem::exists(f, ec);
	if (ec) return r;
	if (!exists) {
		r.state = State::Absent;
		return r;
	}
	std::string body;
	unsigned long long level = 0, max = 255;
	if (!detail::ReadAll(f, &body) || !detail::ParseCount(body, &level)) return r;
	const auto mf = hwmon / "pwm1_max";
	if (std::filesystem::exists(mf, ec)) {
		std::string mb;
		if (!detail::ReadAll(mf, &mb) || !detail::ParseCount(mb, &max)) return r;
	}
	if (max == 0 || level > max) return r;
	r.state = State::Value;
	r.pct = 100.0 * static_cast<double>(level) / static_cast<double>(max);
	return r;
}

// DpmReading is one pp_dpm_<clock> ladder: the level marked active ("1:
// 1600Mhz *") and the ladder's top, in MHz. The kernel documents pp_dpm_fclk
// ("Vega20 and later") and pp_dpm_socclk ("Vega10 and later") beside
// pp_dpm_sclk; the soak's sclk reader already relies on the same active-level
// marker. A file that is not there is Absent; one with no active level, or a
// line that does not parse, is Unknown.
struct DpmReading {
	State state = State::Unknown;
	double currentMHz = 0;
	double topMHz = 0;
};

inline DpmReading ParseDpm(const std::string &text) {
	DpmReading r;
	bool active = false, any = false;
	std::istringstream in(text);
	std::string line;
	while (std::getline(in, line)) {
		while (!line.empty() && std::isspace(static_cast<unsigned char>(line.back()))) line.pop_back();
		if (line.empty()) continue;
		const auto colon = line.find(':');
		if (colon == std::string::npos) return DpmReading{};
		size_t i = colon + 1;
		while (i < line.size() && line[i] == ' ') i++;
		size_t j = i;
		while (j < line.size() && std::isdigit(static_cast<unsigned char>(line[j]))) j++;
		if (j == i) return DpmReading{};
		const std::string unit = line.substr(j, 3);
		if (unit != "Mhz" && unit != "MHz") return DpmReading{};
		const double mhz = std::stod(line.substr(i, j - i));
		any = true;
		if (mhz > r.topMHz) r.topMHz = mhz;
		if (line.back() == '*') {
			active = true;
			r.currentMHz = mhz;
		}
	}
	if (!any || !active) return DpmReading{};
	r.state = State::Value;
	return r;
}

inline DpmReading ReadDpm(const std::filesystem::path &device, const char *file) {
	std::error_code ec;
	if (device.empty() || !std::filesystem::is_directory(device, ec)) return DpmReading{};
	const auto f = device / file;
	const bool exists = std::filesystem::exists(f, ec);
	if (ec) return DpmReading{};
	if (!exists) {
		DpmReading r;
		r.state = State::Absent;
		return r;
	}
	std::string body;
	if (!detail::ReadAll(f, &body)) return DpmReading{};
	return ParseDpm(body);
}

// ThrottleAcc folds one device's samples over its window.
struct ThrottleAcc {
	long samples = 0;     // Value samples (intervals, for residency revisions)
	long throttled = 0;   // of those, throttled
	long events = 0;      // transitions into throttled (the first sample counts)
	unsigned long long mask = 0;
	bool usedMask = false;       // some sample came from a MASK revision
	bool usedResidency = false;  // some sample came from a RESIDENCY revision
	long absent = 0;
	long unknown = 0;
	bool inThrottle = false;
	bool havePrev = false;
	std::vector<Counter> prev;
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
		bool isThrottled = false;
		if (s.residency) {
			usedResidency = true;
			const bool hadPrev = havePrev;
			const std::vector<Counter> before = prev;
			prev = s.counters;
			havePrev = true;
			if (!hadPrev) return;  // baseline only
			if (before.size() != s.counters.size()) {
				unknown++;
				if (why.empty()) why = "counter-shape";
				return;
			}
			for (size_t i = 0; i < before.size(); i++) {
				if (!before[i].avail || !s.counters[i].avail) continue;
				const unsigned long long m =
				    before[i].width == 8 ? ~0ULL : 0xFFFFFFFFULL;
				if (((s.counters[i].value - before[i].value) & m) != 0) isThrottled = true;
			}
		} else {
			usedMask = true;
			mask |= s.mask;
			isThrottled = s.throttled;
		}
		samples++;
		if (isThrottled) {
			throttled++;
			if (!inThrottle) events++;
		}
		inThrottle = isThrottled;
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
