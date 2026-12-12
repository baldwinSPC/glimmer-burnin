// hwmon_temp.h — read an amdgpu temperature from a hwmon directory, by label.
//
// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.
//
// SHARED FILE. This header is byte-identical in runners/thermal-soak-rocm/,
// runners/gpu-burn-rocm/ and runners/clockprobe-rocm/, and
// runners/sharedsource_test.go fails if the copies ever drift.
//
// WHY BY LABEL. The amdgpu driver names its hwmon temperature channels in
// `tempN_label` ("edge", "junction", "mem"), and which N carries which label is
// the driver's choice, not a contract: a discrete part exposes edge/junction/mem
// as temp1/temp2/temp3, while an APU or a different kernel may expose no
// temp1 at all. Reading `temp1_input` only turns a renamed or absent node into
// "no temperature", and the callers used to treat "no temperature" as "no
// ceiling to enforce". So the channel is found by its label, in the order that
// best answers "how hot is the part": junction (the hottest point, and the one
// the driver throttles on), then edge, then mem. `temp1_input` stays as the
// last resort for a driver that publishes no labels.
//
// Free of HIP so hwmon_temp_test.cc compiles with any C++17 compiler.

#pragma once

#include <cctype>
#include <filesystem>
#include <fstream>
#include <optional>
#include <sstream>
#include <string>

namespace hwmontemp {

inline std::optional<std::string> ReadTrimmed(const std::filesystem::path &p) {
	std::ifstream f(p);
	if (!f) return std::nullopt;
	std::stringstream ss;
	ss << f.rdbuf();
	std::string s = ss.str();
	while (!s.empty() && std::isspace(static_cast<unsigned char>(s.back()))) s.pop_back();
	return s;
}

inline std::optional<double> ReadMilliC(const std::filesystem::path &p) {
	const auto s = ReadTrimmed(p);
	if (!s || s->empty()) return std::nullopt;
	try {
		size_t pos = 0;
		const double v = std::stod(*s, &pos);
		if (pos == 0) return std::nullopt;
		return v / 1000.0;  // sysfs reports millidegrees Celsius
	} catch (...) {
		return std::nullopt;
	}
}

// ReadTempC returns the part's temperature in Celsius, or nullopt when no
// channel could be read. nullopt means UNKNOWN, never "cool": callers that
// judge a ceiling must treat it as a missing measurement.
inline std::optional<double> ReadTempC(const std::filesystem::path &hwmon) {
	if (hwmon.empty()) return std::nullopt;
	static const char *const kPreferred[] = {"junction", "edge", "mem"};
	for (const char *want : kPreferred) {
		for (int n = 1; n <= 16; n++) {
			const std::string base = "temp" + std::to_string(n);
			const auto label = ReadTrimmed(hwmon / (base + "_label"));
			if (!label) continue;
			std::string l = *label;
			for (auto &c : l) c = static_cast<char>(std::tolower(static_cast<unsigned char>(c)));
			if (l != want) continue;
			if (const auto v = ReadMilliC(hwmon / (base + "_input"))) return v;
		}
	}
	return ReadMilliC(hwmon / "temp1_input");
}

}  // namespace hwmontemp
