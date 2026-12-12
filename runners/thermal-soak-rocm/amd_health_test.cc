// amd_health_test.cc — unit tests for amd_health.h.
//
// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.
//
// Plain C++17, no framework, no HIP, no hardware — compiled and run by
// runners/cxxtests_test.go with:
//
//   c++ -std=c++17 -O1 -Wall -Wextra -o amd_health_test amd_health_test.cc
//
// Builds fake sysfs card directories in a temp directory. The cases that
// matter: no ras/ is Absent (n/a), an unreadable counter is Unknown (omitted),
// a positive delta is visible, and an unrecognised gpu_metrics revision is
// never read as "not throttled".

#include "amd_health.h"
#include "gpu_metrics_upstream.h"

#include <cstddef>
#include <cstdio>
#include <cstdlib>
#include <initializer_list>
#include <set>
#include <utility>

namespace fs = std::filesystem;
using namespace amdhealth;

namespace {

int failures = 0;

void check(bool ok, const char *what) {
	if (!ok) {
		std::printf("FAIL: %s\n", what);
		failures++;
	}
}

void write(const fs::path &p, const std::string &body) {
	fs::create_directories(p.parent_path());
	std::ofstream(p, std::ios::binary) << body;
}

// zeroed upstream struct of type T as raw bytes, header filled in the way the
// kernel does (structure_size = sizeof, revisions).
template <typename T>
std::string table(int format, int content) {
	T t;
	std::memset(&t, 0, sizeof(t));
	t.common_header.structure_size = static_cast<uint16_t>(sizeof(T));
	t.common_header.format_revision = static_cast<uint8_t>(format);
	t.common_header.content_revision = static_cast<uint8_t>(content);
	return std::string(reinterpret_cast<const char *>(&t), sizeof(t));
}

template <typename W>
void poke(std::string *b, size_t off, W v) {
	std::memcpy(&(*b)[off], &v, sizeof(v));
}

// One upstream revision: the numbers the test recomputes from the real struct
// definitions and compares with amd_health.h's hand-written table.
struct Upstream {
	int format, content;
	size_t size;
	amdhealth::detail::Kind kind;
	size_t throttleOff, indepOff;
	std::set<std::pair<size_t, int>> counters;  // (offset, width) of every u32/u64 counter
};

std::set<std::pair<size_t, int>> flatten(const amdhealth::detail::MetricsLayout &l) {
	std::set<std::pair<size_t, int>> out;
	for (const auto &r : l.ranges)
		for (int k = 0; k < r.count; k++) out.insert({r.off + static_cast<size_t>(k) * r.width, r.width});
	return out;
}

template <typename S, typename E>
void xcp(std::set<std::pair<size_t, int>> *out, size_t base, size_t field) {
	for (size_t i = 0; i < NUM_XCP; i++)
		for (size_t k = 0; k < MAX_XCC; k++) out->insert({base + i * sizeof(E) + field + k * 8, 8});
}

#define MASK(S, C, F, THR, INDEP) \
	{F, C, sizeof(S), amdhealth::detail::Kind::Mask, offsetof(S, THR), INDEP, {}}

}  // namespace

int main() {
	const fs::path root = fs::temp_directory_path() / ("amd_health_test_" + std::to_string(std::rand()));
	fs::remove_all(root);

	// ── RAS ──
	const fs::path nodev = root / "none";  // device dir missing entirely
	check(ReadRas(nodev).state == State::Unknown, "missing device dir is Unknown, not Absent");

	const fs::path noras = root / "noras";
	fs::create_directories(noras);
	check(ReadRas(noras).state == State::Absent, "no ras/ on a device is Absent");
	check(ReadThrottle(noras).state == State::Absent, "no gpu_metrics on a device is Absent");

	const fs::path emptyras = root / "emptyras";
	fs::create_directories(emptyras / "ras");
	check(ReadRas(emptyras).state == State::Unknown, "ras/ with no counter files is Unknown");

	const fs::path ok = root / "ok";
	write(ok / "ras" / "umc_err_count", "ue: 1\nce: 4\n");
	write(ok / "ras" / "gfx_err_count", "ue: 0\nce: 2\nde: 3\n");
	write(ok / "ras" / "features", "feature mask: 0x1\n");  // not a counter file
	const RasCounts a = ReadRas(ok);
	check(a.state == State::Value && a.blocks == 2, "two blocks read");
	check(a.uncorrected == 4, "ue + de summed (1 + 0 + 3)");
	check(a.corrected == 6, "ce summed");

	const fs::path bad = root / "bad";
	write(bad / "ras" / "umc_err_count", "ue: 0\nce: 0\n");
	write(bad / "ras" / "gfx_err_count", "ue: 0\n");  // ce missing
	check(ReadRas(bad).state == State::Unknown, "a block missing ce makes the device Unknown");

	const fs::path junk = root / "junk";
	write(junk / "ras" / "umc_err_count", "ue: lots\nce: 0\n");
	check(ReadRas(junk).state == State::Unknown, "non-numeric count is Unknown");

	const fs::path unreadable = root / "unreadable";
	fs::create_directories(unreadable / "ras" / "umc_err_count");  // a directory, not a file
	check(ReadRas(unreadable).state == State::Unknown, "unreadable counter is Unknown");

	// window deltas
	RasCounts s0 = a, s1 = a;
	check(RasWindow(s0, s1).state == State::Value && RasWindow(s0, s1).uncorrected == 0,
	      "unchanged counters give a Value of 0");
	s1.uncorrected += 2;
	s1.corrected += 5;
	const RasDelta d = RasWindow(s0, s1);
	check(d.state == State::Value && d.uncorrected == 2 && d.corrected == 5, "positive delta reported");
	RasCounts reset = a;
	reset.uncorrected = 0;
	check(RasWindow(s0, reset).state == State::Unknown, "counter that went backwards is Unknown");
	RasCounts none;
	check(RasWindow(s0, none).state == State::Unknown, "end read failed makes the window Unknown");
	RasCounts absent;
	absent.state = State::Absent;
	check(RasWindow(absent, absent).state == State::Absent, "Absent at both ends is Absent");
	check(RasWindow(absent, s0).state == State::Unknown, "Absent then Value is Unknown");

	// ── gpu_metrics: the hand table against the upstream struct definitions ──
	using amdhealth::detail::Kind;
	std::vector<Upstream> up;
	up.push_back(MASK(gpu_metrics_v1_0, 0, 1, throttle_status, 0));
	up.push_back(MASK(gpu_metrics_v1_1, 1, 1, throttle_status, 0));
	up.push_back(MASK(gpu_metrics_v1_2, 2, 1, throttle_status, 0));
	up.push_back(MASK(gpu_metrics_v1_3, 3, 1, throttle_status, offsetof(gpu_metrics_v1_3, indep_throttle_status)));
	up.push_back({1, 4, sizeof(gpu_metrics_v1_4), Kind::Unpopulated, offsetof(gpu_metrics_v1_4, throttle_status), 0, {}});
	up.push_back({1, 5, sizeof(gpu_metrics_v1_5), Kind::Unpopulated, offsetof(gpu_metrics_v1_5, throttle_status), 0, {}});
	{
		Upstream u{1, 6, sizeof(gpu_metrics_v1_6), Kind::Residency, 0, 0, {}};
		const size_t o[] = {offsetof(gpu_metrics_v1_6, prochot_residency_acc), offsetof(gpu_metrics_v1_6, ppt_residency_acc),
		                    offsetof(gpu_metrics_v1_6, socket_thm_residency_acc), offsetof(gpu_metrics_v1_6, vr_thm_residency_acc),
		                    offsetof(gpu_metrics_v1_6, hbm_thm_residency_acc)};
		for (size_t x : o) u.counters.insert({x, 4});
		up.push_back(u);
	}
	{
		Upstream u{1, 7, sizeof(gpu_metrics_v1_7), Kind::Residency, 0, 0, {}};
		const size_t o[] = {offsetof(gpu_metrics_v1_7, prochot_residency_acc), offsetof(gpu_metrics_v1_7, ppt_residency_acc),
		                    offsetof(gpu_metrics_v1_7, socket_thm_residency_acc), offsetof(gpu_metrics_v1_7, vr_thm_residency_acc),
		                    offsetof(gpu_metrics_v1_7, hbm_thm_residency_acc)};
		for (size_t x : o) u.counters.insert({x, 4});
		xcp<gpu_metrics_v1_7, amdgpu_xcp_metrics_v1_1>(&u.counters, offsetof(gpu_metrics_v1_7, xcp_stats),
		                                               offsetof(amdgpu_xcp_metrics_v1_1, gfx_below_host_limit_acc));
		up.push_back(u);
	}
	{
		Upstream u{1, 8, sizeof(gpu_metrics_v1_8), Kind::Residency, 0, 0, {}};
		const size_t o[] = {offsetof(gpu_metrics_v1_8, prochot_residency_acc), offsetof(gpu_metrics_v1_8, ppt_residency_acc),
		                    offsetof(gpu_metrics_v1_8, socket_thm_residency_acc), offsetof(gpu_metrics_v1_8, vr_thm_residency_acc),
		                    offsetof(gpu_metrics_v1_8, hbm_thm_residency_acc)};
		for (size_t x : o) u.counters.insert({x, 4});
		const size_t base = offsetof(gpu_metrics_v1_8, xcp_stats);
		xcp<gpu_metrics_v1_8, amdgpu_xcp_metrics_v1_2>(&u.counters, base, offsetof(amdgpu_xcp_metrics_v1_2, gfx_below_host_limit_ppt_acc));
		xcp<gpu_metrics_v1_8, amdgpu_xcp_metrics_v1_2>(&u.counters, base, offsetof(amdgpu_xcp_metrics_v1_2, gfx_below_host_limit_thm_acc));
		xcp<gpu_metrics_v1_8, amdgpu_xcp_metrics_v1_2>(&u.counters, base, offsetof(amdgpu_xcp_metrics_v1_2, gfx_below_host_limit_total_acc));
		up.push_back(u);
	}
	up.push_back(MASK(gpu_metrics_v2_0, 0, 2, throttle_status, 0));
	up.push_back(MASK(gpu_metrics_v2_1, 1, 2, throttle_status, 0));
	up.push_back(MASK(gpu_metrics_v2_2, 2, 2, throttle_status, offsetof(gpu_metrics_v2_2, indep_throttle_status)));
	up.push_back(MASK(gpu_metrics_v2_3, 3, 2, throttle_status, offsetof(gpu_metrics_v2_3, indep_throttle_status)));
	up.push_back(MASK(gpu_metrics_v2_4, 4, 2, throttle_status, offsetof(gpu_metrics_v2_4, indep_throttle_status)));
	{
		Upstream u{3, 0, sizeof(gpu_metrics_v3_0), Kind::Residency, 0, 0, {}};
		const size_t o[] = {offsetof(gpu_metrics_v3_0, throttle_residency_prochot), offsetof(gpu_metrics_v3_0, throttle_residency_spl),
		                    offsetof(gpu_metrics_v3_0, throttle_residency_fppt), offsetof(gpu_metrics_v3_0, throttle_residency_sppt),
		                    offsetof(gpu_metrics_v3_0, throttle_residency_thm_core), offsetof(gpu_metrics_v3_0, throttle_residency_thm_gfx),
		                    offsetof(gpu_metrics_v3_0, throttle_residency_thm_soc)};
		for (size_t x : o) u.counters.insert({x, 4});
		up.push_back(u);
	}
	// A layout that exists upstream and not in the table fails here; so does a
	// table row that exists only in the table.
	check(up.size() == amdhealth::detail::Layouts().size(), "every table row has an upstream struct and vice versa");
	for (const Upstream &u : up) {
		const auto *l = amdhealth::detail::FindLayout(u.format, u.content);
		const std::string tag = "rev" + std::to_string(u.format) + "." + std::to_string(u.content);
		check(l != nullptr, (tag + " is in the table").c_str());
		if (!l) continue;
		check(l->size == u.size, (tag + " sizeof matches").c_str());
		check(l->kind == u.kind, (tag + " kind matches").c_str());
		if (u.kind == Kind::Mask || u.kind == Kind::Unpopulated) {
			check(l->throttleOff == u.throttleOff, (tag + " throttle_status offset").c_str());
			check(l->indepOff == u.indepOff, (tag + " indep_throttle_status offset").c_str());
		}
		if (u.kind == Kind::Residency) {
			check(flatten(*l) == u.counters, (tag + " residency counter offsets").c_str());
		}
	}
	// The attribute ids the v1_9 walk keys on, against the upstream enum.
	check(amdhealth::detail::kAttrProchotResidencyAcc == AMDGPU_METRICS_ATTR_ID_PROCHOT_RESIDENCY_ACC, "attr prochot id");
	check(amdhealth::detail::kAttrPptResidencyAcc == AMDGPU_METRICS_ATTR_ID_PPT_RESIDENCY_ACC, "attr ppt id");
	check(amdhealth::detail::kAttrSocketThmResidencyAcc == AMDGPU_METRICS_ATTR_ID_SOCKET_THM_RESIDENCY_ACC, "attr socket thm id");
	check(amdhealth::detail::kAttrVrThmResidencyAcc == AMDGPU_METRICS_ATTR_ID_VR_THM_RESIDENCY_ACC, "attr vr thm id");
	check(amdhealth::detail::kAttrHbmThmResidencyAcc == AMDGPU_METRICS_ATTR_ID_HBM_THM_RESIDENCY_ACC, "attr hbm thm id");
	check(amdhealth::detail::kAttrGfxBelowHostLimitPptAcc == AMDGPU_METRICS_ATTR_ID_GFX_BELOW_HOST_LIMIT_PPT_ACC, "attr ppt host limit id");
	check(amdhealth::detail::kAttrGfxBelowHostLimitThmAcc == AMDGPU_METRICS_ATTR_ID_GFX_BELOW_HOST_LIMIT_THM_ACC, "attr thm host limit id");
	check(amdhealth::detail::kAttrGfxBelowHostLimitTotalAcc == AMDGPU_METRICS_ATTR_ID_GFX_BELOW_HOST_LIMIT_TOTAL_ACC, "attr total host limit id");
	check(AMDGPU_METRICS_ATTR_ID_PROCHOT_RESIDENCY_ACC + 4 == AMDGPU_METRICS_ATTR_ID_HBM_THM_RESIDENCY_ACC,
	      "the five throttler attr ids are contiguous (IsThrottleAttr relies on it)");

	// ── gpu_metrics: parsing ──
	ThrottleSample t = ParseGpuMetrics(table<gpu_metrics_v1_3>(1, 3));
	check(t.state == State::Value && !t.throttled, "v1_3 with zero masks is Value, not throttled");
	{
		std::string b = table<gpu_metrics_v1_3>(1, 3);
		poke<uint64_t>(&b, offsetof(gpu_metrics_v1_3, indep_throttle_status), 1ULL << 36);
		t = ParseGpuMetrics(b);
		check(t.state == State::Value && t.throttled && t.mask == (1ULL << 36),
		      "v1_3 indep_throttle_status bit 36 (hotspot) is throttled and kept as the mask");
		b = table<gpu_metrics_v1_3>(1, 3);
		poke<uint32_t>(&b, offsetof(gpu_metrics_v1_3, throttle_status), 4);
		check(ParseGpuMetrics(b).throttled, "v1_3 legacy throttle_status alone counts");
		b = table<gpu_metrics_v1_1>(1, 1);
		poke<uint32_t>(&b, offsetof(gpu_metrics_v1_1, throttle_status), 2);
		t = ParseGpuMetrics(b);
		check(t.state == State::Value && t.throttled && t.mask == 2, "v1_1 throttle_status");
		b = table<gpu_metrics_v2_2>(2, 2);
		poke<uint64_t>(&b, offsetof(gpu_metrics_v2_2, indep_throttle_status), 1ULL << 4);
		t = ParseGpuMetrics(b);
		check(t.state == State::Value && t.throttled && t.mask == (1ULL << 4), "v2_2 indep_throttle_status");
		check(ParseGpuMetrics(table<gpu_metrics_v2_1>(2, 1)).state == State::Value, "v2_1 zero status is Value");
	}
	// v1_4 / v1_5: the driver writes a constant 0, which is no information.
	t = ParseGpuMetrics(table<gpu_metrics_v1_5>(1, 5));
	check(t.state == State::Unknown && t.why == "rev1.5-throttle-unpopulated", "v1_5 is Unknown (throttle_status never populated)");
	t = ParseGpuMetrics(table<gpu_metrics_v1_4>(1, 4));
	check(t.state == State::Unknown && t.why == "rev1.4-throttle-unpopulated", "v1_4 is Unknown");
	// fail closed
	t = ParseGpuMetrics(table<gpu_metrics_v1_3>(1, 10));
	check(t.state == State::Unknown && t.why == "rev1.10", "unknown content revision is Unknown");
	t = ParseGpuMetrics(table<gpu_metrics_v1_3>(4, 0));
	check(t.state == State::Unknown && t.why == "rev4.0", "unknown format revision is Unknown");
	{
		std::string b = table<gpu_metrics_v1_3>(1, 3);
		poke<uint16_t>(&b, 0, static_cast<uint16_t>(sizeof(gpu_metrics_v1_3) + 8));
		check(ParseGpuMetrics(b).why == "rev1.3-size", "structure_size that is not sizeof(revision) is Unknown");
		b = table<gpu_metrics_v1_3>(1, 3);
		b.resize(100);
		check(ParseGpuMetrics(b).state == State::Unknown, "file shorter than structure_size is Unknown");
	}
	check(ParseGpuMetrics("ab").state == State::Unknown, "tiny file is Unknown");

	// residency revisions: v1_8 (MI300-class partitions) and v3_0 (APU)
	{
		std::string a = table<gpu_metrics_v3_0>(3, 0), b = a;
		ThrottleAcc acc;
		acc.Add(ParseGpuMetrics(a));  // baseline
		check(acc.samples == 0 && acc.state() == State::Unknown, "one residency sample is only a baseline");
		acc.Add(ParseGpuMetrics(b));
		check(acc.state() == State::Value && acc.throttled == 0, "unchanged v3_0 counters: not throttled");
		poke<uint32_t>(&b, offsetof(gpu_metrics_v3_0, throttle_residency_thm_gfx), 7);
		acc.Add(ParseGpuMetrics(b));
		check(acc.throttled == 1 && acc.events == 1 && !acc.usedMask && acc.usedResidency,
		      "a v3_0 counter that advanced is a throttled interval");
		acc.Add(ParseGpuMetrics(b));  // no change since
		check(acc.throttled == 1 && acc.samples == 3, "no further advance ends the throttle");
	}
	{
		std::string a = table<gpu_metrics_v1_8>(1, 8);
		ThrottleAcc acc;
		acc.Add(ParseGpuMetrics(a));
		std::string b = a;
		// a counter in the LAST partition's thm field advances
		poke<uint64_t>(&b, offsetof(gpu_metrics_v1_8, xcp_stats) + 7 * sizeof(amdgpu_xcp_metrics_v1_2) +
		                       offsetof(amdgpu_xcp_metrics_v1_2, gfx_below_host_limit_thm_acc) + 7 * 8,
		               5);
		acc.Add(ParseGpuMetrics(b));
		check(acc.throttled == 1, "v1_8 per-partition below-host-limit counter advancing is a throttle");
		// ppt residency wraps around 2^32 and still counts
		ThrottleAcc w;
		std::string c = table<gpu_metrics_v1_8>(1, 8), d = c;
		poke<uint32_t>(&c, offsetof(gpu_metrics_v1_8, ppt_residency_acc), 0xFFFFFFF0u);
		poke<uint32_t>(&d, offsetof(gpu_metrics_v1_8, ppt_residency_acc), 4u);
		w.Add(ParseGpuMetrics(c));
		w.Add(ParseGpuMetrics(d));
		check(w.throttled == 1, "a wrapped u32 residency counter still counts as advanced");
	}
	{
		// all-ones is "not populated": not a counter, and not a throttle when it changes
		std::string a = table<gpu_metrics_v1_6>(1, 6);
		for (int i = 0; i < 5; i++) poke<uint32_t>(&a, offsetof(gpu_metrics_v1_6, prochot_residency_acc) + 4 * i, 0xFFFFFFFFu);
		check(ParseGpuMetrics(a).state == State::Unknown && ParseGpuMetrics(a).why == "rev1.6-no-counters",
		      "no populated residency counter is Unknown");
		std::string b = a;
		poke<uint32_t>(&b, offsetof(gpu_metrics_v1_6, prochot_residency_acc), 0);
		ThrottleAcc acc;
		acc.Add(ParseGpuMetrics(b));
		poke<uint32_t>(&b, offsetof(gpu_metrics_v1_6, ppt_residency_acc), 0xFFFFFFFFu);
		acc.Add(ParseGpuMetrics(b));
		check(acc.state() == State::Value && acc.throttled == 0, "unpopulated counters are skipped");
	}

	// v1_9: the attribute stream, built with the upstream encoding macro
	{
		auto attr = [](std::string *out, int id, int type, int inst, std::initializer_list<uint64_t> vals, int width) {
			const uint64_t enc = AMDGPU_METRICS_ENC_ATTR(AMDGPU_METRICS_UNIT_NONE, type, id, inst);
			out->append(reinterpret_cast<const char *>(&enc), 8);
			for (uint64_t v : vals) out->append(reinterpret_cast<const char *>(&v), width);
		};
		auto stream = [&](uint32_t prochot, uint32_t ppt, bool badCount) {
			std::string body;
			attr(&body, AMDGPU_METRICS_ATTR_ID_TEMPERATURE_HOTSPOT, AMDGPU_METRICS_TYPE_U16, 1, {55}, 2);
			attr(&body, AMDGPU_METRICS_ATTR_ID_PROCHOT_RESIDENCY_ACC, AMDGPU_METRICS_TYPE_U32, 1, {prochot}, 4);
			attr(&body, AMDGPU_METRICS_ATTR_ID_PPT_RESIDENCY_ACC, AMDGPU_METRICS_TYPE_U32, 1, {ppt}, 4);
			attr(&body, AMDGPU_METRICS_ATTR_ID_GFX_BELOW_HOST_LIMIT_PPT_ACC, AMDGPU_METRICS_TYPE_U64, 2, {1, 2}, 8);
			std::string b(8, '\0');
			const uint16_t sz = static_cast<uint16_t>(8 + body.size());
			std::memcpy(&b[0], &sz, 2);
			b[2] = 1;
			b[3] = 9;
			const int32_t n = badCount ? 5 : 4;
			std::memcpy(&b[4], &n, 4);
			return b + body;
		};
		ThrottleSample s0 = ParseGpuMetrics(stream(10, 20, false));
		check(s0.state == State::Value && s0.residency && s0.counters.size() == 4, "v1_9 walk finds the 4 throttle counters");
		ThrottleAcc acc;
		acc.Add(s0);
		acc.Add(ParseGpuMetrics(stream(10, 20, false)));
		check(acc.state() == State::Value && acc.throttled == 0, "v1_9 unchanged counters: not throttled");
		acc.Add(ParseGpuMetrics(stream(10, 21, false)));
		check(acc.throttled == 1, "v1_9 ppt residency advancing is a throttle");
		check(ParseGpuMetrics(stream(1, 1, true)).state == State::Unknown, "v1_9 with attr_count past the data is Unknown");
		std::string trunc = stream(1, 1, false);
		trunc.resize(trunc.size() - 3);
		check(ParseGpuMetrics(trunc).state == State::Unknown, "v1_9 truncated is Unknown");
	}

	const fs::path gm = root / "gm";
	write(gm / "gpu_metrics", [] {
		std::string b = table<gpu_metrics_v1_3>(1, 3);
		poke<uint64_t>(&b, offsetof(gpu_metrics_v1_3, indep_throttle_status), 8);
		return b;
	}());
	check(ReadThrottle(gm).state == State::Value && ReadThrottle(gm).throttled, "file read end to end");

	// accumulation
	ThrottleAcc acc;
	ThrottleSample on, off;
	on.state = off.state = State::Value;
	on.throttled = true;
	on.mask = 8;
	acc.Add(off);
	acc.Add(on);
	acc.Add(on);
	acc.Add(off);
	acc.Add(on);
	check(acc.state() == State::Value && acc.samples == 5 && acc.throttled == 3 && acc.events == 2 &&
	          acc.mask == 8,
	      "events count transitions, samples count throttled samples");
	ThrottleAcc partial = acc;
	partial.Add(ThrottleSample{});
	check(partial.state() == State::Unknown, "one failed sample makes the window Unknown");
	ThrottleAcc gone;
	ThrottleSample ab;
	ab.state = State::Absent;
	gone.Add(ab);
	check(gone.state() == State::Absent, "all-Absent window is Absent");
	check(ThrottleAcc{}.state() == State::Unknown, "no samples at all is Unknown");

	// node fold
	check(FoldStates({State::Absent, State::Absent}) == State::Absent, "all Absent folds to Absent");
	check(FoldStates({State::Value, State::Value}) == State::Value, "all Value folds to Value");
	check(FoldStates({State::Value, State::Absent}) == State::Unknown, "mixture folds to Unknown");
	check(FoldStates({State::Value, State::Unknown}) == State::Unknown, "one Unknown poisons the node");
	check(FoldStates({}) == State::Unknown, "no devices is Unknown");

	fs::remove_all(root);
	if (failures) {
		std::printf("%d failure(s)\n", failures);
		return 1;
	}
	std::printf("amd_health_test: ok\n");
	return 0;
}
