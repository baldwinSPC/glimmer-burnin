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

#include <cstdio>
#include <cstdlib>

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

// A gpu_metrics table: size/format/content header plus zeros, with 32/64-bit
// fields poked in at the revision's offsets.
std::string metrics(int format, int content, size_t size, size_t off32, uint32_t v32, size_t off64,
                    uint64_t v64) {
	std::string b(size, '\0');
	const uint16_t sz = static_cast<uint16_t>(size);
	std::memcpy(&b[0], &sz, 2);
	b[2] = static_cast<char>(format);
	b[3] = static_cast<char>(content);
	if (off32) std::memcpy(&b[off32], &v32, 4);
	if (off64) std::memcpy(&b[off64], &v64, 8);
	return b;
}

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

	// ── gpu_metrics ──
	ThrottleSample t = ParseGpuMetrics(metrics(1, 3, 120, 68, 0, 112, 0));
	check(t.state == State::Value && !t.throttled, "v1_3 with zero masks is Value, not throttled");
	t = ParseGpuMetrics(metrics(1, 3, 120, 68, 0, 112, 1ULL << 36));
	check(t.state == State::Value && t.throttled && t.mask == (1ULL << 36),
	      "v1_3 indep_throttle_status bit 36 (hotspot) is throttled and kept as the mask");
	t = ParseGpuMetrics(metrics(1, 3, 120, 68, 0x4, 112, 0));
	check(t.throttled, "v1_3 legacy throttle_status alone counts");
	t = ParseGpuMetrics(metrics(1, 1, 96, 68, 0x2, 0, 0));
	check(t.state == State::Value && t.throttled && t.mask == 2, "v1_1 throttle_status at byte 68");
	t = ParseGpuMetrics(metrics(2, 2, 128, 108, 0, 120, 1ULL << 4));
	check(t.state == State::Value && t.throttled && t.mask == (1ULL << 4), "v2_2 indep at byte 120");
	t = ParseGpuMetrics(metrics(2, 1, 120, 108, 0, 0, 0));
	check(t.state == State::Value && !t.throttled, "v2_1 zero status is Value");
	t = ParseGpuMetrics(metrics(3, 0, 200, 0, 0, 0, 0));
	check(t.state == State::Unknown && t.why == "rev3.0", "v3_0 is Unknown, never 'not throttled'");
	t = ParseGpuMetrics(metrics(1, 5, 200, 0, 0, 0, 0));
	check(t.state == State::Unknown && t.why == "rev1.5", "v1_5 is Unknown");
	t = ParseGpuMetrics(metrics(1, 3, 64, 0, 0, 0, 0));
	check(t.state == State::Unknown, "structure_size shorter than the layout is Unknown");
	std::string cut = metrics(1, 3, 120, 68, 0, 112, 1);
	cut.resize(100);
	check(ParseGpuMetrics(cut).state == State::Unknown, "file shorter than structure_size is Unknown");
	check(ParseGpuMetrics("ab").state == State::Unknown, "tiny file is Unknown");

	const fs::path gm = root / "gm";
	write(gm / "gpu_metrics", metrics(1, 3, 120, 68, 0, 112, 8));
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
