// amd_telemetry_test.cc — unit tests for amd_health.h's gpu_metrics telemetry,
// hwmon fan and DPM clock readers (#663).
//
// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.
//
// Plain C++17, no framework, no HIP, no hardware — compiled and run by
// runners/cxxtests_test.go with:
//
//   c++ -std=c++17 -O1 -Wall -Wextra -I ../common -o amd_telemetry_test amd_telemetry_test.cc
//
// The fixtures are the kernel's own gpu_metrics layouts: every table is a
// zeroed instance of the verbatim upstream struct (gpu_metrics_upstream.h,
// kgd_pp_interface.h at ad6eb088a508d927641c8a76d1ca7911dfb7c80b) with fields
// set by NAME, so an offset typed into amd_health.h that disagrees with the
// real struct fails here. What matters:
//   - v1_4..v1_8 (MI300-class) give the VR temperature and socket power;
//   - v1_9 attributes are read by id AND unit, never by position;
//   - v2_4 / v3_0 (APU) per-rail power is scaled from mW;
//   - an all-ones field is "not populated", never a reading;
//   - a revision whose header states no unit (v1_0..v1_3) is Unknown;
//   - no pwm1 is Absent; pp_dpm_* without an active level is Unknown.

#include "amd_health.h"
#include "gpu_metrics_upstream.h"

#include <cstddef>
#include <cstdio>
#include <cstdlib>
#include <cstring>
#include <fstream>
#include <initializer_list>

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

template <typename T>
std::string bytes(const T &t) {
	return std::string(reinterpret_cast<const char *>(&t), sizeof(t));
}

template <typename T>
T zeroed(int format, int content) {
	T t;
	std::memset(&t, 0, sizeof(t));
	t.common_header.structure_size = static_cast<uint16_t>(sizeof(T));
	t.common_header.format_revision = static_cast<uint8_t>(format);
	t.common_header.content_revision = static_cast<uint8_t>(content);
	return t;
}

bool near(const std::optional<double> &v, double want) {
	return v && *v > want - 1e-9 && *v < want + 1e-9;
}

// One MI300-class revision: hotspot/mem set to decoys, VR and socket power to
// distinct values, read back through the parser.
template <typename T>
void mi300Revision(int content, const char *name) {
	T t = zeroed<T>(1, content);
	t.temperature_hotspot = 91;
	t.temperature_mem = 77;
	t.temperature_vrsoc = 63;
	t.curr_socket_power = 712;
	const Telemetry r = ParseGpuMetricsTelemetry(bytes(t));
	char what[160];
	std::snprintf(what, sizeof(what), "%s: vrsoc 63 C and socket 712 W, by field name", name);
	check(r.state == State::Value && near(r.vrTempMaxC, 63) && near(r.socketPowerW, 712) && !r.gfxPowerW &&
	          !r.socPowerW && !r.cpuPowerW,
	      what);
	// The offsets amd_health.h hard-codes, against the struct.
	std::snprintf(what, sizeof(what), "%s: vrsoc at 8 and socket power at 10", name);
	check(offsetof(T, temperature_vrsoc) == 8 && offsetof(T, curr_socket_power) == 10, what);
	// Not populated.
	t.temperature_vrsoc = 0xFFFF;
	const Telemetry u = ParseGpuMetricsTelemetry(bytes(t));
	std::snprintf(what, sizeof(what), "%s: an all-ones vrsoc is left out, not read as 65535", name);
	check(u.state == State::Value && !u.vrTempMaxC && near(u.socketPowerW, 712), what);
	// A size that is not the revision's.
	std::string shortTable = bytes(t).substr(0, sizeof(T) - 2);
	const uint16_t sz = static_cast<uint16_t>(shortTable.size());
	std::memcpy(&shortTable[0], &sz, 2);
	std::snprintf(what, sizeof(what), "%s: a table of the wrong size is Unknown", name);
	check(ParseGpuMetricsTelemetry(shortTable).state == State::Unknown, what);
}

void attr(std::string *out, int unit, int id, int type, std::initializer_list<uint64_t> vals, int width) {
	const uint64_t enc = AMDGPU_METRICS_ENC_ATTR(unit, type, id, static_cast<int>(vals.size()));
	out->append(reinterpret_cast<const char *>(&enc), 8);
	for (uint64_t v : vals) out->append(reinterpret_cast<const char *>(&v), width);
}

std::string stream(const std::string &body, int count) {
	std::string b(8, '\0');
	const uint16_t sz = static_cast<uint16_t>(8 + body.size());
	std::memcpy(&b[0], &sz, 2);
	b[2] = 1;
	b[3] = 9;
	const int32_t n = count;
	std::memcpy(&b[4], &n, 4);
	return b + body;
}

}  // namespace

int main() {
	// The ids and units amd_health.h keys on, against the upstream enums.
	check(detail::kAttrTemperatureVrsoc == AMDGPU_METRICS_ATTR_ID_TEMPERATURE_VRSOC, "attr vrsoc id");
	check(detail::kAttrCurrSocketPower == AMDGPU_METRICS_ATTR_ID_CURR_SOCKET_POWER, "attr socket power id");
	check(detail::kAttrVrTempFirst == AMDGPU_METRICS_ATTR_ID_VR_TEMP_VDDCR_SOCIO_A, "first VR_TEMP id");
	check(detail::kAttrVrTempLast == AMDGPU_METRICS_ATTR_ID_VR_TEMP_VDDAN_075, "last VR_TEMP id");
	check(AMDGPU_METRICS_ATTR_ID_VR_TEMP_VDDAN_075 + 1 == AMDGPU_METRICS_ATTR_ID_SYSTEM_TEMP_UBB_FPGA,
	      "the VR_TEMP_* rails end where the baseboard (system) sensors begin");
	check(detail::kUnitTemp1 == AMDGPU_METRICS_UNIT_TEMP_1, "unit TEMP_1 is Celsius");
	check(detail::kUnitPower1 == AMDGPU_METRICS_UNIT_POWER_1, "unit POWER_1 is watts");

	// MI300-class fixed layouts.
	mi300Revision<gpu_metrics_v1_4>(4, "v1_4");
	mi300Revision<gpu_metrics_v1_5>(5, "v1_5");
	mi300Revision<gpu_metrics_v1_6>(6, "v1_6");
	mi300Revision<gpu_metrics_v1_7>(7, "v1_7");
	mi300Revision<gpu_metrics_v1_8>(8, "v1_8");

	// v1_9: the hottest of vrsoc and every VR_TEMP_* rail; socket power in W.
	{
		std::string body;
		attr(&body, AMDGPU_METRICS_UNIT_TEMP_1, AMDGPU_METRICS_ATTR_ID_TEMPERATURE_HOTSPOT, AMDGPU_METRICS_TYPE_U16,
		     {99}, 2);
		attr(&body, AMDGPU_METRICS_UNIT_TEMP_1, AMDGPU_METRICS_ATTR_ID_TEMPERATURE_VRSOC, AMDGPU_METRICS_TYPE_U16,
		     {58}, 2);
		attr(&body, AMDGPU_METRICS_UNIT_POWER_1, AMDGPU_METRICS_ATTR_ID_CURR_SOCKET_POWER, AMDGPU_METRICS_TYPE_U16,
		     {1180}, 2);
		attr(&body, AMDGPU_METRICS_UNIT_TEMP_1, AMDGPU_METRICS_ATTR_ID_VR_TEMP_VDDCR_X0, AMDGPU_METRICS_TYPE_U16,
		     {61, 0xFFFF}, 2);
		attr(&body, AMDGPU_METRICS_UNIT_TEMP_1, AMDGPU_METRICS_ATTR_ID_VR_TEMP_VDDIO_HBM_B, AMDGPU_METRICS_TYPE_U16,
		     {66}, 2);
		// A baseboard VR is not this GPU's, and a VR attribute in an unexpected
		// unit is not read as Celsius.
		attr(&body, AMDGPU_METRICS_UNIT_TEMP_1, AMDGPU_METRICS_ATTR_ID_SYSTEM_TEMP_UBB_FPGA_0V72_VR,
		     AMDGPU_METRICS_TYPE_U16, {95}, 2);
		attr(&body, AMDGPU_METRICS_UNIT_NONE, AMDGPU_METRICS_ATTR_ID_VR_TEMP_VDDAN_075, AMDGPU_METRICS_TYPE_U16, {90},
		     2);
		const Telemetry r = ParseGpuMetricsTelemetry(stream(body, 7));
		check(r.state == State::Value && near(r.vrTempMaxC, 66), "v1_9: hottest VR rail 66 C, baseboard and unitless VRs skipped");
		check(near(r.socketPowerW, 1180), "v1_9: socket power 1180 W");
		check(ParseGpuMetricsTelemetry(stream(body, 8)).state == State::Unknown, "v1_9: attr_count past the data is Unknown");
	}

	// v2_4 (APU): per-rail power in mW.
	{
		auto t = zeroed<gpu_metrics_v2_4>(2, 4);
		t.average_socket_power = 54321;
		t.average_cpu_power = 12000;
		t.average_soc_power = 3500;
		t.average_gfx_power = 30250;
		const Telemetry r = ParseGpuMetricsTelemetry(bytes(t));
		check(r.state == State::Value && near(r.socketPowerW, 54.321) && near(r.cpuPowerW, 12.0) &&
		          near(r.socPowerW, 3.5) && near(r.gfxPowerW, 30.25) && !r.vrTempMaxC,
		      "v2_4: socket, cpu, soc and gfx power scaled from mW");
		check(offsetof(gpu_metrics_v2_4, average_socket_power) == 40 &&
		          offsetof(gpu_metrics_v2_4, average_cpu_power) == 42 &&
		          offsetof(gpu_metrics_v2_4, average_soc_power) == 44 &&
		          offsetof(gpu_metrics_v2_4, average_gfx_power) == 46 && sizeof(gpu_metrics_v2_4) == 168,
		      "v2_4 offsets and size");
	}

	// v3_0 (Strix-class APU): u32 mW rails.
	{
		auto t = zeroed<gpu_metrics_v3_0>(3, 0);
		t.average_socket_power = 98765;
		t.average_gfx_power = 70000;
		t.average_all_core_power = 21000;
		const Telemetry r = ParseGpuMetricsTelemetry(bytes(t));
		check(r.state == State::Value && near(r.socketPowerW, 98.765) && near(r.gfxPowerW, 70.0) &&
		          near(r.cpuPowerW, 21.0) && !r.socPowerW,
		      "v3_0: socket, gfx and all-core power scaled from mW");
		check(offsetof(gpu_metrics_v3_0, average_socket_power) == 112 &&
		          offsetof(gpu_metrics_v3_0, average_gfx_power) == 124 &&
		          offsetof(gpu_metrics_v3_0, average_all_core_power) == 132 && sizeof(gpu_metrics_v3_0) == 264,
		      "v3_0 offsets and size");
		t.average_gfx_power = 0xFFFFFFFFu;
		check(!ParseGpuMetricsTelemetry(bytes(t)).gfxPowerW, "v3_0: an all-ones u32 rail is left out");
	}

	// A revision whose header gives no unit is never a number.
	{
		auto t = zeroed<gpu_metrics_v1_3>(1, 3);
		t.temperature_vrgfx = 6100;
		t.average_socket_power = 300;
		const Telemetry r = ParseGpuMetricsTelemetry(bytes(t));
		check(r.state == State::Unknown && !r.vrTempMaxC && !r.socketPowerW, "v1_3: units not stated, so Unknown");
		check(ParseGpuMetricsTelemetry(std::string("\x04\x00", 2)).state == State::Unknown, "a short table is Unknown");
	}

	const fs::path root = fs::temp_directory_path() / ("amd_telemetry_test_" + std::to_string(std::rand()));

	// ReadGpuMetrics: one read feeds both parsers; a missing file is Absent.
	{
		const fs::path dev = root / "card0" / "device";
		fs::create_directories(dev);
		ThrottleSample thr;
		Telemetry tel;
		ReadGpuMetrics(dev, &thr, &tel);
		check(thr.state == State::Absent && tel.state == State::Absent, "no gpu_metrics file: both Absent");
		auto t = zeroed<gpu_metrics_v1_6>(1, 6);
		t.temperature_vrsoc = 70;
		t.curr_socket_power = 650;
		write(dev / "gpu_metrics", bytes(t));
		ReadGpuMetrics(dev, &thr, &tel);
		check(tel.state == State::Value && near(tel.vrTempMaxC, 70) && near(tel.socketPowerW, 650),
		      "gpu_metrics file read once for telemetry");
		check(thr.state == State::Value && thr.residency, "and for throttle residency from the same read");
		ReadGpuMetrics(root / "nope", &thr, &tel);
		check(thr.state == State::Unknown && tel.state == State::Unknown, "no device directory: Unknown, not Absent");
	}

	// Fan.
	{
		const fs::path hw = root / "hwmon0";
		fs::create_directories(hw);
		check(ReadFanPct(hw).state == State::Absent, "no pwm1: Absent (passively cooled)");
		write(hw / "pwm1", "128\n");
		FanReading f = ReadFanPct(hw);
		check(f.state == State::Value && f.pct > 50.19 && f.pct < 50.20, "pwm1 128 of the documented 0-255 is 50.2%");
		write(hw / "pwm1_max", "200\n");
		f = ReadFanPct(hw);
		check(f.state == State::Value && f.pct > 63.99 && f.pct < 64.01, "pwm1_max, when present, is the denominator");
		write(hw / "pwm1", "garbage\n");
		check(ReadFanPct(hw).state == State::Unknown, "an unparsable pwm1 is Unknown, never 0%");
		write(hw / "pwm1", "300\n");
		check(ReadFanPct(hw).state == State::Unknown, "pwm1 above pwm1_max is Unknown");
		check(ReadFanPct(root / "missing").state == State::Unknown, "no hwmon directory: Unknown");
	}

	// DPM clocks.
	{
		DpmReading d = ParseDpm("0: 1200Mhz\n1: 1400Mhz *\n2: 1600Mhz\n");
		check(d.state == State::Value && d.currentMHz == 1400 && d.topMHz == 1600, "pp_dpm_fclk active level and top");
		check(ParseDpm("0: 1200Mhz\n1: 1600Mhz\n").state == State::Unknown, "no active level: Unknown");
		check(ParseDpm("0: 1200Mhz *\nnonsense\n").state == State::Unknown, "a line that does not parse: Unknown");
		check(ParseDpm("").state == State::Unknown, "an empty ladder: Unknown");
		const fs::path dev = root / "card1" / "device";
		fs::create_directories(dev);
		check(ReadDpm(dev, "pp_dpm_fclk").state == State::Absent, "no pp_dpm_fclk: Absent");
		write(dev / "pp_dpm_socclk", "0: 500Mhz\n1: 1143Mhz *\n");
		d = ReadDpm(dev, "pp_dpm_socclk");
		check(d.state == State::Value && d.currentMHz == 1143 && d.topMHz == 1143, "pp_dpm_socclk read from sysfs");
	}

	fs::remove_all(root);
	if (failures) {
		std::printf("%d failure(s)\n", failures);
		return 1;
	}
	std::printf("amd_telemetry_test: ok\n");
	return 0;
}
