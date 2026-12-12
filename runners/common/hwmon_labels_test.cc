// hwmon_labels_test.cc — label-based hwmon reads against sysfs fixtures.
//
// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.
//
// Build and run (the runners package does this under `go test ./runners/`):
//   c++ -std=c++17 -O1 -Wall -Wextra -o /tmp/hl hwmon_labels_test.cc && /tmp/hl

#include <cstdio>
#include <cstdlib>
#include <filesystem>
#include <fstream>
#include <string>
#include <unistd.h>

#include "hwmon_labels.h"

namespace fs = std::filesystem;
static int failures = 0;
static void check(bool ok, const char *what) {
	if (!ok) {
		std::printf("FAIL: %s\n", what);
		failures++;
	}
}
static void put(const fs::path &p, const std::string &body) {
	std::ofstream(p) << body << "\n";
}
static fs::path fixture(const char *name) {
	const fs::path d = fs::temp_directory_path() / (std::string("hwmonlabels-") + name + "-" +
	                                                std::to_string(static_cast<long>(getpid())));
	fs::remove_all(d);
	fs::create_directories(d);
	return d;
}
static bool near(const std::optional<double> &v, double want) {
	return v && *v > want - 0.001 && *v < want + 0.001;
}

int main() {
	// MI300-style: junction and mem, NO edge sensor at all. A fixed temp1_input
	// read would have found nothing.
	{
		const fs::path d = fixture("mi300");
		put(d / "temp2_label", "junction");
		put(d / "temp2_input", "87500");
		put(d / "temp3_label", "mem");
		put(d / "temp3_input", "71000");
		const auto t = hwmonlabels::read(d);
		check(!t.edge, "MI300-style: no edge");
		check(near(t.junction, 87.5), "MI300-style: junction in degrees C");
		check(near(t.mem, 71.0), "MI300-style: mem in degrees C");
		check(t.any(), "MI300-style: any()");
		fs::remove_all(d);
	}
	// gfx1151-style: edge only.
	{
		const fs::path d = fixture("halo");
		put(d / "temp1_label", "edge");
		put(d / "temp1_input", "91000");
		const auto t = hwmonlabels::read(d);
		check(near(t.edge, 91.0) && !t.junction && !t.mem, "Halo-style: edge only");
		fs::remove_all(d);
	}
	// The label decides, not the number: junction at temp1.
	{
		const fs::path d = fixture("renumbered");
		put(d / "temp1_label", "Junction");
		put(d / "temp1_input", "60000");
		const auto t = hwmonlabels::read(d);
		check(near(t.junction, 60.0) && !t.edge, "label is matched case-insensitively and by name");
		fs::remove_all(d);
	}
	// Unlabelled, unknown-label, unreadable and non-numeric sensors read nothing.
	{
		const fs::path d = fixture("junk");
		put(d / "temp1_input", "50000");  // no label file
		put(d / "temp2_label", "vrm");
		put(d / "temp2_input", "50000");
		put(d / "temp3_label", "junction");  // label but no input
		put(d / "temp4_label", "mem");
		put(d / "temp4_input", "N/A");
		const auto t = hwmonlabels::read(d);
		check(!t.any(), "nothing usable reads as absent, not zero");
		fs::remove_all(d);
	}
	check(!hwmonlabels::read(fs::path()).any(), "empty path");
	check(!hwmonlabels::read("/nonexistent/hwmon9").any(), "missing directory");

	if (failures == 0) std::printf("hwmon_labels_test: all checks passed\n");
	return failures == 0 ? EXIT_SUCCESS : EXIT_FAILURE;
}
