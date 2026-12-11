// hwmon_temp_test.cc — unit tests for hwmon_temp.h.
//
// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.
//
// Plain C++17, no framework, no HIP, no hardware — compiled and run by
// runners/cxxtests_test.go with:
//
//   c++ -std=c++17 -O1 -Wall -Wextra -o hwmon_temp_test hwmon_temp_test.cc
//
// Builds fake hwmon directories in a temp directory. The cases that matter are
// the ones where the old temp1_input-only read returned "unknown" and the
// thermal-soak runner then skipped its temperature ceiling.

#include "hwmon_temp.h"

#include <cstdio>
#include <fstream>

namespace fs = std::filesystem;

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
	std::ofstream(p) << body;
}

bool is(const std::optional<double> &v, double want) { return v.has_value() && *v == want; }

}  // namespace

int main() {
	const fs::path root = fs::temp_directory_path() / "hwmon-temp-test";
	fs::remove_all(root);

	// Discrete layout: edge/junction/mem as temp1/2/3. Junction wins.
	const fs::path discrete = root / "discrete";
	write(discrete / "temp1_label", "edge\n");
	write(discrete / "temp1_input", "61000\n");
	write(discrete / "temp2_label", "junction\n");
	write(discrete / "temp2_input", "78000\n");
	write(discrete / "temp3_label", "mem\n");
	write(discrete / "temp3_input", "70000\n");
	check(is(hwmontemp::ReadTempC(discrete), 78.0), "junction is preferred over edge and mem");

	// temp1 absent, temp2/temp3 present: the case temp1_input-only read missed.
	const fs::path noTemp1 = root / "no-temp1";
	write(noTemp1 / "temp2_label", "junction\n");
	write(noTemp1 / "temp2_input", "83000\n");
	write(noTemp1 / "temp3_label", "mem\n");
	write(noTemp1 / "temp3_input", "70000\n");
	check(is(hwmontemp::ReadTempC(noTemp1), 83.0), "temp1 absent: junction read from temp2");

	// Only edge and mem labelled, in unusual slots, with unusual case.
	const fs::path edgeMem = root / "edge-mem";
	write(edgeMem / "temp2_label", "MEM\n");
	write(edgeMem / "temp2_input", "70000\n");
	write(edgeMem / "temp3_label", "Edge\n");
	write(edgeMem / "temp3_input", "55000\n");
	check(is(hwmontemp::ReadTempC(edgeMem), 55.0), "edge preferred over mem, label case ignored");

	// Only mem: some sensor beats none.
	const fs::path memOnly = root / "mem-only";
	write(memOnly / "temp3_label", "mem\n");
	write(memOnly / "temp3_input", "70000\n");
	check(is(hwmontemp::ReadTempC(memOnly), 70.0), "mem alone is still a reading");

	// A preferred label whose input is unreadable falls through to the next.
	const fs::path unreadable = root / "unreadable";
	write(unreadable / "temp1_label", "junction\n");
	write(unreadable / "temp1_input", "garbage\n");
	write(unreadable / "temp2_label", "edge\n");
	write(unreadable / "temp2_input", "64000\n");
	check(is(hwmontemp::ReadTempC(unreadable), 64.0), "unreadable junction falls through to edge");

	// No labels at all: temp1_input is the last resort.
	const fs::path unlabelled = root / "unlabelled";
	write(unlabelled / "temp1_input", "91000\n");
	check(is(hwmontemp::ReadTempC(unlabelled), 91.0), "unlabelled driver falls back to temp1_input");

	// Nothing present: unknown, never a number.
	const fs::path nothing = root / "nothing";
	fs::create_directories(nothing);
	check(!hwmontemp::ReadTempC(nothing).has_value(), "empty hwmon directory reads nothing");
	check(!hwmontemp::ReadTempC(fs::path()).has_value(), "no hwmon directory reads nothing");
	check(!hwmontemp::ReadTempC(root / "does-not-exist").has_value(), "missing hwmon directory reads nothing");

	// Labels with no inputs behind them: still nothing.
	const fs::path labelsOnly = root / "labels-only";
	write(labelsOnly / "temp1_label", "edge\n");
	write(labelsOnly / "temp2_label", "junction\n");
	check(!hwmontemp::ReadTempC(labelsOnly).has_value(), "labels without inputs read nothing");

	fs::remove_all(root);
	if (failures > 0) {
		std::printf("%d check(s) failed\n", failures);
		return 1;
	}
	std::printf("ok\n");
	return 0;
}
