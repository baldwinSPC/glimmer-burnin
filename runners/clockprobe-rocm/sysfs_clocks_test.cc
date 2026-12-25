// sysfs_clocks_test.cc — unit tests for sysfs_clocks.h.
//
// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.
//
// Plain C++17, no framework, no HIP, no hardware — compiled and run by
// runners/cxxtests_test.go with:
//
//   c++ -std=c++17 -O1 -Wall -Wextra -o sysfs_clocks_test sysfs_clocks_test.cc
//
// It builds a fake sysfs tree in a temp directory for the discovery and reader
// tests, reads the real gfx1151 capture in testdata/gfx1151-node-a/ (made by
// hwverify.sh) through the same parsers and Judge, and drives Judge through
// the truth table the runner's verdict rests on. Every row that matters is one the GPU-free header can be wrong about:
// the pp_dpm_sclk grammar, the vendor filter, the millidegree/microwatt
// scaling, and the fail-closed rules around unknown temperature and unknown
// utilization.

#include "sysfs_clocks.h"

#include <cstdio>
#include <cstdlib>
#include <cstring>
#include <cmath>
#include <fstream>
#include <sstream>
#include <vector>

namespace fs = std::filesystem;
using namespace sysfsclocks;

namespace {

int failures = 0;

void check(bool ok, const char *what) {
	if (!ok) {
		std::fprintf(stderr, "FAIL: %s\n", what);
		failures++;
	}
}

void write(const fs::path &p, const std::string &content) {
	fs::create_directories(p.parent_path());
	std::ofstream f(p);
	f << content;
}

void testParseDpmSclk() {
	DpmTable t;
	std::string err;

	// The ordinary Strix Halo shape: several levels, star on the active one.
	check(ParseDpmSclk("0: 400Mhz\n1: 1100Mhz\n2: 2900Mhz *\n", &t, &err),
	      "parse of a normal ladder");
	check(t.levelsMHz.size() == 3, "three levels parsed");
	check(t.currentIndex == 2, "star marks level 2");
	check(t.ratedMHz() == 2900.0, "rated is the top level");
	check(t.currentMHz() == 2900.0, "current follows the star");

	// Star mid-ladder, trailing CRLF, and the unit's case shifted — all seen
	// in the wild across kernel versions.
	check(ParseDpmSclk("0: 400MHz *\r\n1: 2900MHz\r\n", &t, &err),
	      "parse with CRLF and MHz casing");
	check(t.currentIndex == 0, "star on the lowest level");
	check(t.ratedMHz() == 2900.0, "rated unaffected by star position");

	// No star at all: levels are still a ladder, current is unknown.
	check(ParseDpmSclk("0: 400Mhz\n1: 2900Mhz\n", &t, &err), "parse without a star");
	check(t.currentIndex == -1, "no star means unknown current");
	check(t.currentMHz() == 0.0, "unknown current reads as zero");

	// The shapes the kernel prints for a fine-grained DPM table, which is what
	// the Instinct MI300/MI350 SMU (smu_v13_0_6) sets up for gfxclk: only min
	// and max exist, and while the clock sits between them the driver inserts
	// the CURRENT clock as the starred middle line. The format string is
	// "%d: %uMhz %s\n", so an unstarred line ends in a space. Quoted from
	// drivers/gpu/drm/amd/pm/swsmu/smu_cmn.c, smu_cmn_print_dpm_clk_levels
	// (https://github.com/torvalds/linux/blob/master/drivers/gpu/drm/amd/pm/swsmu/smu_cmn.c).
	// Not yet read off an Instinct card; the numbers are illustrative (2100 is
	// the MI300X data sheet's peak engine clock).
	check(ParseDpmSclk("0: 500Mhz \n1: 1432Mhz *\n2: 2100Mhz \n", &t, &err),
	      "parse of a fine-grained ladder with the current clock in the middle");
	check(t.ratedMHz() == 2100.0, "fine-grained: rated is max, not the starred current clock");
	check(t.currentMHz() == 1432.0, "fine-grained: current is the inserted middle line");
	check(ParseDpmSclk("0: 500Mhz \n1: 2100Mhz *\n", &t, &err),
	      "parse of a fine-grained ladder at max");
	check(t.ratedMHz() == 2100.0 && t.currentMHz() == 2100.0, "fine-grained at max");

	// Deep sleep: current below min/2 prints "S: <cur>Mhz *" first and the
	// levels are renumbered from 1, with no star on any of them (same source).
	// The S line is a level the parser keeps; it can never be the top, so the
	// rated clock is unaffected, and the current clock is the deep-sleep one.
	check(ParseDpmSclk("S: 19Mhz *\n1: 500Mhz \n2: 2100Mhz \n", &t, &err),
	      "parse of a deep-sleep ladder");
	check(t.ratedMHz() == 2100.0, "deep sleep: rated is still the top level");
	check(t.currentMHz() == 19.0, "deep sleep: current is the S: clock");

	// Garbage must fail the parse, not read as a ladder.
	check(!ParseDpmSclk("", &t, &err), "empty input refused");
	check(!ParseDpmSclk("not a ladder\n", &t, &err), "no-colon line refused");
	check(!ParseDpmSclk("0: fastMhz\n", &t, &err), "no-number line refused");
	// A future driver reporting a different unit must fail rather than be
	// silently misread as MHz.
	check(!ParseDpmSclk("0: 400Ghz\n", &t, &err), "wrong unit refused");
}

void testDiscoveryAndReaders() {
	const fs::path root = fs::temp_directory_path() / "clockprobe-rocm-test-sysfs";
	fs::remove_all(root);

	// card0: an NVIDIA device — must be passed over, not merely tolerated.
	write(root / "class/drm/card0/device/vendor", "0x10de\n");
	// card0-DP-1: a connector entry whose name would match a naive "card*".
	write(root / "class/drm/card0-DP-1/status", "connected\n");
	// card1: the AMD APU, with a ladder, utilization and sensors.
	write(root / "class/drm/card1/device/vendor", "0x1002\n");
	write(root / "class/drm/card1/device/pp_dpm_sclk", "0: 400Mhz\n1: 2900Mhz *\n");
	write(root / "class/drm/card1/device/gpu_busy_percent", "97\n");
	write(root / "class/drm/card1/device/hwmon/hwmon3/temp1_input", "91000\n");
	write(root / "class/drm/card1/device/hwmon/hwmon3/power1_average", "119000000\n");
	write(root / "class/drm/card1/device/hwmon/hwmon3/power1_cap", "300000000\n");
	write(root / "class/drm/card1/device/hwmon/hwmon3/power1_cap_default", "750000000\n");
	write(root / "class/drm/card1/device/pp_dpm_mclk", "0: 400Mhz\n1: 1300Mhz *\n");

	auto card = FindAmdgpuCard(root);
	check(card.has_value(), "discovery finds the AMD card");
	if (card) {
		check(card->device.filename() == "device", "device dir returned");
		check(card->device.parent_path().filename() == "card1", "card1 selected, card0 skipped");

		const auto temp = ReadTempC(*card);
		check(temp.has_value() && *temp == 91.0, "millidegree temperature scaled to C");
		const auto power = ReadPowerW(*card);
		check(power.has_value() && *power == 119.0, "microwatt power scaled to W");
		const auto cap = ReadPowerCapW(*card);
		const auto capDef = ReadPowerCapDefaultW(*card);
		check(cap.has_value() && *cap == 300.0, "power1_cap microwatt scaled to W");
		check(capDef.has_value() && *capDef == 750.0, "power1_cap_default microwatt scaled to W");
		const auto mclk = ReadMclkRating(*card);
		check(mclk.state == MclkRating::Known && mclk.mhz == 1300.0, "pp_dpm_mclk top state read");
		const auto mclkNow = ReadMclkCurrentMHz(*card);
		check(mclkNow.has_value() && *mclkNow == 1300.0, "pp_dpm_mclk active level read");
		check(ReadPowerCapW(Card{card->device, fs::path(), ""}) == std::nullopt, "no hwmon, no power cap");
		const auto busy = ReadBusyPct(*card);
		check(busy.has_value() && *busy == 97.0, "gpu_busy_percent read");
	}

	// temp1 absent but labelled temp2/temp3 present: still a reading, by label.
	write(root / "class/drm/card2/device/vendor", "0x1002\n");
	write(root / "class/drm/card2/device/pp_dpm_sclk", "0: 400Mhz\n1: 2900Mhz *\n");
	write(root / "class/drm/card2/device/hwmon/hwmon4/temp2_label", "junction\n");
	write(root / "class/drm/card2/device/hwmon/hwmon4/temp2_input", "84000\n");
	write(root / "class/drm/card2/device/hwmon/hwmon4/temp3_label", "mem\n");
	write(root / "class/drm/card2/device/hwmon/hwmon4/temp3_input", "70000\n");
	// card3: a ladder but no hwmon at all — temperature is unknown, not zero.
	write(root / "class/drm/card3/device/vendor", "0x1002\n");
	write(root / "class/drm/card3/device/pp_dpm_sclk", "0: 400Mhz\n1: 2900Mhz *\n");
	// #301: the memory ladder's three states. card3 has no pp_dpm_mclk at all:
	// the driver says there is no memory ladder, so n/a. A present but
	// malformed or empty ladder is missing evidence, never n/a.
	{
		const Card noMclk{root / "class/drm/card3/device", fs::path(), ""};
		check(ReadMclkRating(noMclk).state == MclkRating::NotApplicable,
		      "no pp_dpm_mclk is a declaration, not a failed read");
		check(ReadMclkCurrentMHz(noMclk) == std::nullopt, "no pp_dpm_mclk, no active level");

		write(root / "badmclk/device/pp_dpm_mclk", "0: fastMhz\n");
		const Card bad{root / "badmclk/device", fs::path(), ""};
		const auto r = ReadMclkRating(bad);
		check(r.state == MclkRating::Unreadable && !r.why.empty(), "an unparseable pp_dpm_mclk is unreadable");

		write(root / "zeromclk/device/pp_dpm_mclk", "0: 0Mhz *\n");
		const Card zero{root / "zeromclk/device", fs::path(), ""};
		check(ReadMclkRating(zero).state == MclkRating::Unreadable, "a ladder with no positive level is unreadable");

		write(root / "nostarmclk/device/pp_dpm_mclk", "0: 400Mhz\n1: 1300Mhz\n");
		const Card noStar{root / "nostarmclk/device", fs::path(), ""};
		check(ReadMclkRating(noStar).state == MclkRating::Known, "the rating needs no active marker");
		check(ReadMclkCurrentMHz(noStar) == std::nullopt, "no active marker is a missed sample, not a zero");
	}
	{
		const auto all = AllAmdgpuCards(root);
		check(all.size() == 3, "three AMD cards discovered");
		if (all.size() == 3) {
			const auto t2 = ReadTempC(all[1]);
			check(t2.has_value() && *t2 == 84.0, "junction read by label when temp1 is absent");
			check(!ReadTempC(all[2]).has_value(), "no hwmon means unknown temperature");
		}
	}

	// A tree with no AMD accelerator answers nothing — the runner's skip path.
	const fs::path empty = root / "no-amd";
	write(empty / "class/drm/card0/device/vendor", "0x10de\n");
	check(!FindAmdgpuCard(empty).has_value(), "no AMD card means no discovery");

	// An AMD display device without pp_dpm_sclk is not a judgeable part.
	const fs::path noladder = root / "no-ladder";
	write(noladder / "class/drm/card0/device/vendor", "0x1002\n");
	check(!FindAmdgpuCard(noladder).has_value(), "AMD device without a ladder is passed over");

	fs::remove_all(root);
}

void testJudge() {
	const double floor = 60.0, thermalFloor = 40.0, thermalTemp = 90.0;

	// Fast and cool: pass on the general floor, nothing suspected.
	auto j = Judge(95.0, true, 70.0, true, 99.0, floor, thermalFloor, thermalTemp);
	check(j.pass, "fast+cool passes");
	check(std::strcmp(j.floorBasis, "general") == 0, "fast+cool judged on the general floor");
	check(std::strcmp(j.throttleClassification, "none") == 0, "fast+cool classifies none");
	check(std::strcmp(j.idleClockLock, "false") == 0, "fast+cool suspects nothing");

	// Slow and hot, above the lenient floor: a thermal throttle doing its job.
	j = Judge(50.0, true, 95.0, true, 99.0, floor, thermalFloor, thermalTemp);
	check(j.pass, "slow+hot above the thermal floor passes");
	check(std::strcmp(j.floorBasis, "thermal") == 0, "thermal evidence buys the thermal floor");
	check(std::strcmp(j.throttleClassification, "thermal") == 0, "slow+hot classifies thermal");
	check(std::strcmp(j.idleClockLock, "false") == 0, "hot and slow is a throttle, not a lock");

	// Slow and hot, below even the lenient floor: fail, still thermal.
	j = Judge(30.0, true, 95.0, true, 99.0, floor, thermalFloor, thermalTemp);
	check(!j.pass, "slow+hot below the thermal floor fails");
	check(std::strcmp(j.floorBasis, "thermal") == 0, "failure judged on the thermal floor");

	// Slow, cool, busy: the #5750 idle-clock-lock signature.
	j = Judge(15.0, true, 55.0, true, 97.0, floor, thermalFloor, thermalTemp);
	check(!j.pass, "slow+cool fails");
	check(std::strcmp(j.floorBasis, "general") == 0, "no thermal evidence, strict floor");
	check(std::strcmp(j.throttleClassification, "unknown") == 0,
	      "slow without thermal evidence classifies unknown, never guesses");
	check(std::strcmp(j.idleClockLock, "true") == 0, "slow+cool+busy is the lock signature");

	// Slow and cool but utilization unreadable: the lock cannot be established.
	j = Judge(15.0, true, 55.0, false, 0.0, floor, thermalFloor, thermalTemp);
	check(!j.pass, "slow+cool without busy still fails");
	check(std::strcmp(j.idleClockLock, "unknown") == 0,
	      "no utilization reading means unknown, not true and not false");

	// Slow with no temperature at all: strict floor, and unknown everywhere —
	// an unknown measurement never buys leniency and never reads as all-clear.
	j = Judge(50.0, false, 0.0, true, 99.0, floor, thermalFloor, thermalTemp);
	check(!j.pass, "unknown temperature is judged on the strict floor");
	check(std::strcmp(j.floorBasis, "general") == 0, "no thermal evidence, no thermal floor");
	check(std::strcmp(j.idleClockLock, "unknown") == 0,
	      "without a temperature the lock cannot be told from a throttle");

	// Slow, cool, and only moderately busy: suspicious but not the signature.
	j = Judge(15.0, true, 55.0, true, 40.0, floor, thermalFloor, thermalTemp);
	check(std::strcmp(j.idleClockLock, "unknown") == 0,
	      "cool+slow but not busy stays unknown");
	check(!j.loadNotApplied, "40% busy is a loaded part, still judged");

	// Slow, cool and essentially IDLE: the load never reached the part, so the
	// clock read is an idle clock. Not a verdict on the part — the runner
	// reports it as an error. Measured: 22% of ladder top at 0.99% busy.
	j = Judge(22.0, true, 32.0, true, 0.99, floor, thermalFloor, thermalTemp);
	check(!j.pass, "an idle clock is not a pass");
	check(j.loadNotApplied, "slow at ~1% busy means the load was not applied");
	check(std::strcmp(j.idleClockLock, "unknown") == 0, "an unloaded part cannot show the lock");

	// Neither a fast part nor an unreadable utilization is ever called unloaded.
	check(!Judge(95.0, true, 70.0, true, 1.0, floor, thermalFloor, thermalTemp).loadNotApplied,
	      "a pass is never reinterpreted as unloaded");
	check(!Judge(15.0, true, 55.0, false, 0.0, floor, thermalFloor, thermalTemp).loadNotApplied,
	      "an unknown utilization never declares the load absent");
}

void testProcStat() {
	CpuTimes a, b;
	// user nice system idle iowait irq softirq steal guest guest_nice
	check(ParseProcStatCpu("cpu  100 0 100 700 100 0 0 0 0 0\ncpu0 1 1 1 1 1 0 0 0 0 0\n", &a),
	      "aggregate cpu line parses (and cpu0 is not mistaken for it)");
	check(a.total == 1000 && a.busy == 200, "idle+iowait are idle, the rest busy");
	check(ParseProcStatCpu("intr 1\ncpu  300 0 300 800 100 0 0 0\n", &b), "cpu line need not be first");
	// 400 busy of 500 elapsed.
	const auto pct = CpuBusyPct(a, b);
	check(pct.has_value() && *pct == 80.0, "interval utilization is the busy delta over the total delta");
	check(!CpuBusyPct(a, a).has_value(), "no elapsed jiffies means no reading");
	check(!CpuBusyPct(b, a).has_value(), "counters going backwards mean no reading");
	check(!ParseProcStatCpu("cpu0 1 1 1 1\n", &a), "per-core lines alone are refused");
	check(!ParseProcStatCpu("cpu  1 2 3\n", &a), "a truncated cpu line is refused");

	const fs::path root = fs::temp_directory_path() / "clockprobe-rocm-test-proc";
	fs::remove_all(root);
	check(!ReadCpuTimes(root).has_value(), "a missing stat file is no reading");
	write(root / "stat", "cpu  10 0 10 70 10 0 0 0\n");
	const auto t = ReadCpuTimes(root);
	check(t.has_value() && t->total == 100 && t->busy == 20, "stat read from the supplied root");
	fs::remove_all(root);
}

void testJudgeApu() {
	const double floor = 60.0, thermalFloor = 40.0, thermalTemp = 90.0;

	// The measured case (#534): 41% of ladder top, 43.8 C, 98% GPU busy, all
	// cores busy. On an APU that is power sharing, not the lock, and not a Fail.
	auto j = Judge(41.0, true, 43.8, true, 98.0, floor, thermalFloor, thermalTemp, true, true, 95.0);
	check(!j.pass, "the collapsed clock is still below the floor");
	check(j.powerShared, "slow+cool+busy with busy CPUs on an APU is power sharing");
	check(std::strcmp(j.idleClockLock, "unknown") == 0, "power sharing never claims the lock");
	check(!j.loadNotApplied, "the GPU load was applied");

	// Same GPU numbers with the CPU quiet: the lock signature, as before.
	j = Judge(41.0, true, 43.8, true, 98.0, floor, thermalFloor, thermalTemp, true, true, 3.0);
	check(!j.powerShared, "a quiet CPU leaves nothing to blame on sharing");
	check(std::strcmp(j.idleClockLock, "true") == 0, "APU with quiet CPU still shows the lock");

	// APU but the CPU could not be read: cannot establish the lock, cannot
	// excuse the part either.
	j = Judge(41.0, true, 43.8, true, 98.0, floor, thermalFloor, thermalTemp, true, false, 0.0);
	check(!j.powerShared, "an unreadable CPU never excuses a slow part");
	check(std::strcmp(j.idleClockLock, "unknown") == 0, "an unreadable CPU on an APU is unknown");

	// A DISCRETE part is unchanged by CPU load, whatever it reads.
	j = Judge(41.0, true, 43.8, true, 98.0, floor, thermalFloor, thermalTemp, false, true, 99.0);
	check(!j.powerShared, "discrete GPUs never read as power shared");
	check(std::strcmp(j.idleClockLock, "true") == 0, "discrete slow+cool+busy is still the lock");

	// Hot and slow on an APU stays a thermal throttle; a pass stays a pass.
	j = Judge(50.0, true, 95.0, true, 98.0, floor, thermalFloor, thermalTemp, true, true, 99.0);
	check(!j.powerShared && j.pass, "thermal throttle on an APU is judged thermally");
	j = Judge(95.0, true, 60.0, true, 98.0, floor, thermalFloor, thermalTemp, true, true, 99.0);
	check(j.pass && !j.powerShared, "a healthy clock passes under CPU load");

	// An idle GPU is still a missing load, not sharing.
	j = Judge(22.0, true, 32.0, true, 0.99, floor, thermalFloor, thermalTemp, true, true, 99.0);
	check(j.loadNotApplied && !j.powerShared, "unloaded GPU stays loadNotApplied on an APU");
}

// #534, found on an AI Halo (gfx1151) under CPU contention: the power-shared
// branch withdrew sustained_clock_pct and min_sm_clock_pct and the runner
// printed neither, so the "n/a" the README promises never reached the record.
void testWithdrawnForPowerSharing() {
	const DeviceKey shared{false, true}, unreported{false, false}, measured{true, false};

	check(WithdrawnForPowerSharing(false, {shared}),
	      "one APU that withdrew the key for power sharing declares it n/a");
	check(WithdrawnForPowerSharing(false, {measured, shared}),
	      "every device without the key withdrew it for power sharing: n/a");
	check(!WithdrawnForPowerSharing(false, {unreported}),
	      "a device that simply did not report the key is an omission, never n/a");
	check(!WithdrawnForPowerSharing(false, {shared, unreported}),
	      "a mix of power sharing and a missing reading stays an omission");
	check(!WithdrawnForPowerSharing(false, {}), "no device at all declares nothing");
	check(!WithdrawnForPowerSharing(false, {measured}),
	      "a key every device reported is not withdrawn, whatever the fold says");
	check(!WithdrawnForPowerSharing(true, {shared}), "a folded value is printed as a value, not n/a");

	// The judgement that withdraws the keys and this decision agree on the
	// measured case: 41% of ladder top, cool, GPU busy, every core busy.
	const auto j = Judge(41.0, true, 43.8, true, 98.0, 60.0, 40.0, 90.0, true, true, 95.0);
	check(WithdrawnForPowerSharing(false, {{false, j.powerShared}}),
	      "the measured power-shared case is declared n/a");
}

void testComputeUnits() {
	// Measured on a Strix Halo: HIP says 20, amd-smi says 40 CUs.
	auto c = ResolveComputeUnits("gfx1151", 20);
	check(c.hipCount == 20 && c.computeUnits == 40 && c.hipCountIsWgp, "gfx1151: 20 WGPs are 40 CUs");
	c = ResolveComputeUnits("gfx1100:sramecc-:xnack-", 48);
	check(c.computeUnits == 96 && c.hipCountIsWgp, "feature suffix on an RDNA target is ignored");
	c = ResolveComputeUnits("gfx1201", 32);
	check(c.computeUnits == 64, "gfx12 is RDNA");
	c = ResolveComputeUnits("gfx942", 304);
	check(c.computeUnits == 304 && !c.hipCountIsWgp, "CDNA counts are already CUs");
	c = ResolveComputeUnits("gfx90a", 110);
	check(c.computeUnits == 110 && !c.hipCountIsWgp, "gfx9 is not RDNA");
	c = ResolveComputeUnits("gfx1151", 0);
	check(c.computeUnits == 0, "an unreported count stays unknown");
	check(!IsRdnaTarget("") && !IsRdnaTarget("gfx9"), "short or empty targets are not RDNA");
}

// Rows of a captured CSV or TSV, header dropped, each split on sep. An
// unreadable file returns nothing, which every caller below checks for.
std::vector<std::vector<std::string>> readRows(const fs::path &p, char sep) {
	std::vector<std::vector<std::string>> rows;
	std::ifstream f(p);
	std::string line;
	bool header = true;
	while (std::getline(f, line)) {
		if (header) {
			header = false;
			continue;
		}
		if (line.empty()) continue;
		std::vector<std::string> cols;
		std::stringstream ss(line);
		std::string col;
		while (std::getline(ss, col, sep)) cols.push_back(col);
		rows.push_back(cols);
	}
	return rows;
}

// Phase statistics, in the units the runner judges in.
struct PhaseStats {
	int n = 0;
	double meanPct = 0.0;  // mean of sclk / rated, percent
	double maxTempC = 0.0;
	double meanBusyPct = 0.0;
};

// testCapturedGfx1151 runs the parsers and Judge against bytes read off a real
// Strix Halo (gfx1151) during the #320 hardware pass, in
// testdata/gfx1151-node-a/. Every other test in this file feeds the header
// strings somebody typed; this one feeds it what the driver actually printed,
// so a parser change that stops reading the real part fails here.
void testCapturedGfx1151() {
	const fs::path dir = "testdata/gfx1151-node-a";
	const fs::path dev = dir / "sysfs/class/drm/card0/device";

	// The real ladder, read raw: unstarred lines end in a space, as the
	// kernel's "%d: %uMhz %s\n" prints them, and ReadFileTrim would hide that.
	std::string ladder;
	{
		std::ifstream f(dev / "pp_dpm_sclk");
		std::stringstream ss;
		ss << f.rdbuf();
		ladder = ss.str();
	}
	check(ladder == "0: 600Mhz *\n1: 1100Mhz \n2: 2900Mhz \n", "captured: pp_dpm_sclk bytes as the driver printed them");
	DpmTable t;
	std::string err;
	check(ParseDpmSclk(ladder, &t, &err), "captured: gfx1151 pp_dpm_sclk parses");
	check(t.levelsMHz == std::vector<double>({600.0, 1100.0, 2900.0}), "captured: three levels 600/1100/2900");
	check(t.currentIndex == 0 && t.currentMHz() == 600.0, "captured: idle star on level 0");
	check(t.ratedMHz() == 2900.0, "captured: rated is the 2900 MHz ladder top");

	// Discovery and the hwmon readers over the captured tree.
	const auto cards = AllAmdgpuCards(dir / "sysfs");
	check(cards.size() == 1, "captured: exactly one amdgpu card selected");
	if (!cards.empty()) {
		const Card &c = cards.front();
		check(c.device.parent_path().filename() == "card0", "captured: card0 selected");
		const auto temp = ReadTempC(c);
		check(temp.has_value() && *temp == 31.0, "captured: temp1_input 31000 millidegrees is 31 C");
		// power1_average is absent on this part: the power1_input fallback is
		// the only path, and it reads socket power.
		check(!fs::exists(c.hwmon / "power1_average"), "captured: no power1_average on gfx1151");
		const auto power = ReadPowerW(c);
		check(power.has_value() && std::fabs(*power - 12.008) < 1e-9, "captured: power1_input fallback reads 12.008 W");
	}

	const double floor = 60.0, thermalFloor = 40.0, thermalTemp = 90.0;

	// GPU-only load, 1 Hz: every sample at the ladder top the parser read.
	{
		const auto rows = readRows(dir / "gpu-only-samples.tsv", '\t');
		check(rows.size() == 135, "captured: 135 GPU-only samples");
		PhaseStats st;
		double sum = 0.0, busy = 0.0;
		bool ratedAgrees = true;
		for (const auto &r : rows) {
			if (r.size() < 8) continue;
			const double cur = std::stod(r[2]), rated = std::stod(r[3]);
			ratedAgrees = ratedAgrees && rated == t.ratedMHz();
			sum += 100.0 * cur / rated;
			busy += std::stod(r[5]);
			st.maxTempC = std::max(st.maxTempC, std::stod(r[6]) / 1000.0);
			st.n++;
		}
		check(st.n == 135 && ratedAgrees, "captured: every sample's rated clock is the parsed ladder top");
		if (st.n > 0) {
			st.meanPct = sum / st.n;
			st.meanBusyPct = busy / st.n;
		}
		check(st.meanPct == 100.0, "captured: GPU-only load holds 100% of rated");
		const auto j = Judge(st.meanPct, true, st.maxTempC, true, st.meanBusyPct, floor, thermalFloor, thermalTemp,
		                     true, false, 0.0);
		check(j.pass && std::strcmp(j.floorBasis, "general") == 0, "captured: healthy GPU-only run passes");
	}

	// The #534 control run: load, contend (every core busy), release.
	{
		const auto rows = readRows(dir / "control.csv", ',');
		check(rows.size() == 24, "captured: 24 control samples");
		auto phase = [&](const std::string &name) {
			PhaseStats st;
			double sum = 0.0, busy = 0.0;
			for (const auto &r : rows) {
				if (r.size() < 5 || r[0] != name) continue;
				sum += 100.0 * std::stod(r[1]) / t.ratedMHz();
				busy += std::stod(r[2]);
				st.maxTempC = std::max(st.maxTempC, std::stod(r[3]) / 1000.0);
				st.n++;
			}
			if (st.n > 0) {
				st.meanPct = sum / st.n;
				st.meanBusyPct = busy / st.n;
			}
			return st;
		};
		const auto a = phase("A_gpu_only"), b = phase("B_gpu_plus_cpu"), c = phase("C_cpu_removed");
		check(a.n == 8 && b.n == 8 && c.n == 8, "captured: eight samples per control phase");
		check(b.meanPct > 40.0 && b.meanPct < 41.0, "captured: contended clock is about 41% of rated");
		check(b.maxTempC < 50.0 && b.meanBusyPct > 95.0, "captured: contended part is cool and busy");

		// The capture has no CPU column; phase B ran with every core busy.
		auto j = Judge(b.meanPct, true, b.maxTempC, true, b.meanBusyPct, floor, thermalFloor, thermalTemp, true, true,
		               100.0);
		check(!j.pass && j.powerShared, "captured: contended APU is power sharing, not a Fail");
		check(std::strcmp(j.idleClockLock, "unknown") == 0, "captured: contended APU never claims the lock");
		j = Judge(a.meanPct, true, a.maxTempC, true, a.meanBusyPct, floor, thermalFloor, thermalTemp, true, true, 3.0);
		check(j.pass, "captured: phase A passes");
		j = Judge(c.meanPct, true, c.maxTempC, true, c.meanBusyPct, floor, thermalFloor, thermalTemp, true, true, 3.0);
		check(j.pass && c.meanPct > 99.0, "captured: the clock recovers once the CPU load stops");
	}
}

} // namespace

int main() {
	testParseDpmSclk();
	testDiscoveryAndReaders();
	testJudge();
	testProcStat();
	testJudgeApu();
	testWithdrawnForPowerSharing();
	testComputeUnits();
	testCapturedGfx1151();
	if (failures > 0) {
		std::fprintf(stderr, "%d check(s) failed\n", failures);
		return 1;
	}
	std::printf("sysfs_clocks_test: all checks passed\n");
	return 0;
}
