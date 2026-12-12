// hwmon_labels.h — read an amdgpu hwmon directory's temperatures BY LABEL.
//
// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.
//
// amdgpu exposes up to three temperature sensors per card and names each in
// tempN_label: "edge", "junction" and "mem". The numbering is a driver detail
// and the set is not fixed. A Strix Halo exposes edge only. An Instinct part
// (MI300 and later) exposes junction and mem and may not expose edge at all, so
// reading a fixed temp1_input there either reads nothing or reads the wrong
// sensor. Reading by label is what lets a CDNA run be judged against its own
// junction and memory ceilings (thermal_ceiling.h).
//
// A sensor that is absent, unlabelled, or unreadable is nullopt: absence is not
// a zero. Host-only, no HIP; byte-identical in thermal-soak-rocm and
// gpu-burn-rocm (the shared engine includes it) and held there by
// runners/sharedsource_test.go.

#pragma once

#include <cctype>
#include <filesystem>
#include <fstream>
#include <optional>
#include <sstream>
#include <string>

namespace hwmonlabels {

struct Temps {
	std::optional<double> edge, junction, mem;  // degrees C
	bool any() const { return edge || junction || mem; }
};

namespace detail {
inline std::optional<std::string> slurp(const std::filesystem::path &p) {
	std::ifstream f(p);
	if (!f) return std::nullopt;
	std::stringstream ss;
	ss << f.rdbuf();
	std::string s = ss.str();
	while (!s.empty() && std::isspace(static_cast<unsigned char>(s.back()))) s.pop_back();
	return s;
}
}  // namespace detail

// read scans temp1..temp16 under an hwmon directory. The first sensor carrying
// each label wins; an unrecognised label is ignored rather than guessed at.
inline Temps read(const std::filesystem::path &hwmon) {
	Temps t;
	if (hwmon.empty()) return t;
	for (int i = 1; i <= 16; i++) {
		const std::string n = "temp" + std::to_string(i);
		auto label = detail::slurp(hwmon / (n + "_label"));
		if (!label) continue;
		for (auto &c : *label) c = static_cast<char>(std::tolower(static_cast<unsigned char>(c)));
		std::optional<double> *slot = nullptr;
		if (*label == "edge") slot = &t.edge;
		else if (*label == "junction") slot = &t.junction;
		else if (*label == "mem") slot = &t.mem;
		if (slot == nullptr || *slot) continue;
		const auto raw = detail::slurp(hwmon / (n + "_input"));
		if (!raw || raw->empty()) continue;
		try {
			std::size_t pos = 0;
			const double mC = std::stod(*raw, &pos);
			if (pos == 0) continue;
			*slot = mC / 1000.0;  // millidegrees
		} catch (...) {
		}
	}
	return t;
}

}  // namespace hwmonlabels
