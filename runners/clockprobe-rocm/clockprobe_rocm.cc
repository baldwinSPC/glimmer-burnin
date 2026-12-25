// clockprobe_rocm.cc — sustained-clock-under-load probe for AMD accelerators,
// the AMD runner image for the "clockprobe" TestKind (selected per node via
// spec.runner.imagesByVendor: {vendor: amd}).
//
// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.
//
// This file is original work licensed under Apache-2.0. The HIP toolchain
// compiles it at build time; the shipped image carries the MIT-licensed ROCm
// HIP runtime it links against (see the Dockerfile's licensing note).
//
// WHAT THIS CATCHES
// -----------------
// The same fault family clockprobe catches on NVIDIA — a part that reports
// healthy while running at a fraction of its rated speed — in its amdgpu form:
// the IDLE-CLOCK LOCK, where the GPU stays pinned at the BOTTOM of its DPM
// ladder under a compute load, with gpu_busy_percent reading high the whole
// time (ROCm issue #5750, reported on gfx1151 / Strix Halo). Correct results,
// slowly, forever; every correctness and health check passes; the loss shows
// up only in wall-clock.
//
// The evidence model mirrors clockprobe's thermal-vs-wedge split, with the
// vocabulary sysfs can actually support:
//
//   thermal     low clock, HIGH edge temperature — expected behaviour under
//               sustained heat; buys the more lenient thermal floor
//   idle lock   low clock, LOW temperature, HIGH gpu_busy_percent — a broken
//               node; reported as idle_clock_lock_suspected=true
//
// sysfs exposes no NVML-style throttle-reason mask, so the classification
// vocabulary here is deliberately smaller ("none"|"thermal"|"unknown") and
// never guesses a cause it cannot observe. If temperature cannot be read the
// shortfall is NOT attributed to heat: an unknown measurement never buys the
// lenient floor — the same fail-closed rule the verdict package follows.
//
// WHY SYSFS AND NOT AMDSMI. On the APUs this variant exists for, the amdsmi
// library reports essentially every monitoring field as N/A while the kernel
// exposes the data in sysfs the whole time (ROCm issue #6035). rocm-smi itself
// reads sysfs. The reading and judgement live in sysfs_clocks.h, which is
// HIP-free so sysfs_clocks_test.cc exercises all of it without hardware.
//
// THE DENOMINATOR. There is no NVML nameplate-boost read here: the rated clock
// is the TOP LEVEL of the driver's own pp_dpm_sclk ladder, the ceiling the
// part is configured to reach in this machine. A ladder that cannot be read or
// parsed is an ERROR (exit 3), not a failure — a part with no readable
// nameplate is an unjudged part, not a slow one — and not a Skip either: a
// Skip needs positive evidence that the test does not apply, and an unreadable
// ladder is missing evidence (#969). The power-shared APUs this variant exists
// for publish a ladder, so none is known to lack one.
//
// MULTI-DEVICE. Iterates every device the pod was allocated
// (docs/dev/multi-device.md), sequential by default. Concurrent mode
// (BURNIN_DEVICE_CONCURRENCY=all) is one std::thread per device, exactly as
// clockprobe.cu's NVIDIA engine: each device's pipeline is already
// self-contained and blocking, hipSetDevice scopes to the calling thread, and
// sysfs reads of DIFFERENT devices' files never touch shared state. Per-device
// telemetry is matched by PCI address (FindAmdgpuCardForDevice in
// sysfs_clocks.h), not by sysfs directory order, for the same reason CUDA
// resolves its NVML handle by PCI bus id rather than by enumeration order.
//
// NOT VERIFIED ON HARDWARE. No Strix Halo unit was available when this was
// written; the load kernel, the sampling loop and the DPM behaviour under load
// are exercised in CI (compile) and in the header's unit tests (logic), not on
// silicon — and the multi-device PCI-address correlation has never had a
// second AMD device to prove itself against, same caveat as the soak family's
// ROCm engine. The default floors below are chosen conservatively and are
// stated per metric in the README; do not tighten any of them until the
// hardware verification pass this runner is queued for has produced measured
// numbers.
//
// OUTPUT CONTRACT
//   metrics as key=value lines, ALWAYS printed before the decision, then one of
//     CLOCKPROBE_PASS               exit 0
//     CLOCKPROBE_FAIL: <reason>     exit 1
//     CLOCKPROBE_SKIP: <reason>     exit 2   not applicable to this hardware
//     CLOCKPROBE_ERROR: <reason>    exit 3   unjudged; NOT a hardware verdict

#include <hip/hip_runtime.h>

#include <algorithm>
#include <chrono>
#include <cmath>
#include <cstdio>
#include <cstdlib>
#include <cstring>
#include <map>
#include <optional>
#include <string>
#include <thread>
#include <vector>

#include "amd_ras.h"
#include "device_fold.h"
#include "gfx_offload.h"
#include "spec_check.h"
#include "sysfs_clocks.h"

namespace {

namespace devices = burnin::devices;

// CLOCKPROBE_MIN_SPEC_PCT and CLOCKPROBE_EXPECT_POWER_LIMIT_W (#655), set in
// main before any device thread starts and only read afterwards.
double gSpecFloorPct = 95.0;
double gExpectedPowerW = 0.0;

constexpr int kExitPass = 0;
constexpr int kExitFail = 1;
constexpr int kExitSkip = 2;
constexpr int kExitError = 3;

// A probe shorter than this cannot separate a DPM ramp from a steady state.
constexpr long kMinDurationSeconds = 10;
constexpr long kDefaultDurationSeconds = 60;

std::string configWarnings;
void warn(const std::string &w) {
	if (!configWarnings.empty()) configWarnings += "; ";
	configWarnings += w;
}

int emitMarker(const char *marker, const std::string &reason, int code) {
	// The RAS deltas as evidence on every path; a no-op once the pass path
	// has already printed and judged them.
	amdras::process().Close(stdout, nullptr);
	if (!configWarnings.empty()) std::printf("config_warnings=%s\n", burnin::devices::sanitizeValue(configWarnings).c_str());
	if (reason.empty()) {
		std::printf("%s\n", marker);
	} else {
		std::printf("%s: %s\n", marker, burnin::devices::sanitizeValue(reason).c_str());
	}
	return code;
}

int skip(const std::string &reason) { return emitMarker("CLOCKPROBE_SKIP", reason, kExitSkip); }
int fail(const std::string &reason) { return emitMarker("CLOCKPROBE_FAIL", reason, kExitFail); }
int errored(const std::string &reason) { return emitMarker("CLOCKPROBE_ERROR", reason, kExitError); }

// envLong/envDouble are strict about garbage: a value that does not parse is a
// configuration error, not a default — mirroring clockprobe.
bool envLong(const char *name, long dflt, long *out, std::string *err) {
	const char *v = std::getenv(name);
	if (v == nullptr || *v == '\0') {
		*out = dflt;
		return true;
	}
	char *end = nullptr;
	const long parsed = std::strtol(v, &end, 10);
	if (end == v || *end != '\0') {
		*err = std::string(name) + " is not an integer: '" + v + "'";
		return false;
	}
	*out = parsed;
	return true;
}

bool envDouble(const char *name, double dflt, double *out, std::string *err) {
	const char *v = std::getenv(name);
	if (v == nullptr || *v == '\0') {
		*out = dflt;
		return true;
	}
	char *end = nullptr;
	const double parsed = std::strtod(v, &end);
	if (end == v || *end != '\0') {
		*err = std::string(name) + " is not a number: '" + v + "'";
		return false;
	}
	*out = parsed;
	return true;
}

// The load: a register-resident FP32 FMA chain, the same shape clockprobe
// applies — no memory traffic, no cache effects, clock-bound by construction,
// with an exact FLOP count so throughput is a measurement.
__global__ void fmaLoad(float *sink, int iters) {
	float a = 1.000001f + static_cast<float>(threadIdx.x) * 1e-7f;
	float b = 0.999999f;
	float c = 0.000001f;
	for (int i = 0; i < iters; i++) {
		a = fmaf(a, b, c);
		b = fmaf(b, a, c);
	}
	if (a + b == 12345.678f) *sink = a; // unreachable in practice; defeats DCE
}

struct Samples {
	long n = 0;
	double clkSum = 0, clkMin = 1e18, clkMax = 0;
	long tempN = 0;
	double tempSum = 0, tempMax = 0;
	long powerN = 0;
	double powerSum = 0, powerMax = 0;
	long busyN = 0;
	double busySum = 0;
	long memN = 0;
	double memSum = 0;
};

// DeviceResult is one device's whole outcome — identity, raw values for
// device_fold.h, evidence, and this device's own exit code/reason. Mirrors
// clockprobe.cu's DeviceResult exactly.
struct DeviceResult {
	int index = 0;
	int exitCode = kExitPass;
	std::string reason;

	bool identityRead = false;
	std::string pciAddress, name, gfxTarget;

	std::map<std::string, double> values;

	double ratedMHz = 0;
	bool ratedKnown = false;
	// #301: the memory ladder's top (memClockPct's denominator), the mean
	// active memory level under load, and their ratio. memClockPctNA is the
	// driver's own statement that there is no memory ladder (no pp_dpm_mclk).
	double ratedMemMHz = 0;
	bool ratedMemKnown = false;
	double memClockMHz = 0;
	bool memClockKnown = false;
	bool memClockPctNA = false;
	double smClockMHz = 0;
	double maxSmClockPct = 0;
	long samplesTaken = 0;
	long loadLaunches = 0;
	int loadThreads = 0;
	int loadItersPerLaunch = 0;
	long warmupSeconds = 0;
	double elapsedS = 0;
	double meanTemp = 0;
	bool tempKnown = false;
	double meanPower = 0;
	double peakPower = 0;
	bool powerKnown = false;
	double meanBusy = 0;
	bool busyKnown = false;
	double sustainedTflops = 0;
	const char *throttleClassification = "none";
	const char *idleClockLock = "false";
	int hipMultiprocessors = 0;
	int computeUnits = 0;
	bool hipCountIsWgp = false;
	bool apu = false;
	bool cpuKnown = false;
	double meanCpu = 0;
	bool powerShared = false;
	double contendedClockPct = 0;
	double floorAppliedPct = 0;
	const char *floorBasis = "general";
	// #655: the enforced cap against the driver's default and the catalog, and
	// the DPM ladder tops against the catalog.
	speccheck::Result spec;

	std::string configWarnings; // merged into the process-global after this device finishes
};

// runOneDevice is TODAY's single-device pipeline — card discovery through the
// load, the sampling loop and the judgement — scoped to one HIP ordinal and
// one window. Unchanged in substance; parameterised by device index and
// window, returning a result instead of exiting the process.
void runOneDevice(int index, long windowSecondsTotal, long sampleIntervalMs, double clockFloorPct,
                  double thermalClockFloorPct, double thermalTempC,
                  const std::filesystem::path &sysfsRoot, const std::filesystem::path &procRoot,
                  DeviceResult *out) {
	out->index = index;

	if (hipSetDevice(index) != hipSuccess) {
		out->exitCode = kExitError;
		out->reason = "device " + std::to_string(index) + ": hipSetDevice failed";
		return;
	}
	hipDeviceProp_t props;
	std::memset(&props, 0, sizeof(props));
	hipError_t hs = hipGetDeviceProperties(&props, index);
	if (hs != hipSuccess) {
		out->exitCode = kExitError;
		out->reason = "device " + std::to_string(index) + ": hipGetDeviceProperties failed";
		return;
	}
	out->name = props.name;
	out->gfxTarget = props.gcnArchName;
	// An APU's GPU and CPU draw on one package power budget (#534). HIP's own
	// integrated flag is the primary signal; gfx1151 is named as well because
	// it is the part this was measured on and must not depend on one field.
	out->apu = props.integrated != 0 || std::strncmp(props.gcnArchName, "gfx1151", 7) == 0;
	// #564: refused BEFORE any launch — see gfx_offload.h for why after is too late.
	if (const std::string why = gfxoffload::refusal(gfxoffload::kBuiltTargets, props.gcnArchName);
	    !why.empty()) {
		out->exitCode = kExitError;
		out->reason = "device " + std::to_string(index) + ": " + why + "; hardware unjudged";
		return;
	}

	// PCI-address correlation, not sysfs enumeration order — see the file
	// header. props.pciDomainID/pciBusID/pciDeviceID are HIP's own report of
	// where THIS ordinal lives.
	const auto card =
	    sysfsclocks::FindAmdgpuCardForDevice(sysfsRoot, props.pciDomainID, props.pciBusID, props.pciDeviceID);
	if (!card) {
		out->exitCode = kExitError;
		out->reason = "device " + std::to_string(index) +
		             ": no sysfs card matched this device's PCI address; nothing to sample or judge";
		return;
	}
	out->pciAddress = card->pciAddress;
	out->identityRead = !out->pciAddress.empty();

	const auto ladderText = sysfsclocks::ReadFileTrim(card->device / "pp_dpm_sclk");
	sysfsclocks::DpmTable ladder;
	std::string parseErr;
	if (!ladderText || !sysfsclocks::ParseDpmSclk(*ladderText, &ladder, &parseErr)) {
		out->exitCode = kExitError;
		out->reason = "device " + std::to_string(index) +
		             ": pp_dpm_sclk unreadable, so this part has no rated clock to judge against; hardware unjudged" +
		             (parseErr.empty() ? std::string() : (": " + parseErr));
		return;
	}
	const double ratedMHz = ladder.ratedMHz();
	if (ratedMHz <= 0) {
		out->exitCode = kExitError;
		out->reason = "device " + std::to_string(index) +
		             ": pp_dpm_sclk ladder has no positive level; no rated clock to judge against; hardware unjudged";
		return;
	}
	out->ratedKnown = true;
	out->ratedMHz = ratedMHz;
	if (index == 0) std::printf("dpm_level_count=%zu\n", ladder.levelsMHz.size());

	// The memory ladder, under the SM ladder's rule (#969, #301): unreadable is
	// Error. Only a card with no pp_dpm_mclk at all — the driver declaring it
	// has no memory ladder — makes memClockPct n/a.
	const sysfsclocks::MclkRating mclk = sysfsclocks::ReadMclkRating(*card);
	if (mclk.state == sysfsclocks::MclkRating::Unreadable) {
		out->exitCode = kExitError;
		out->reason = "device " + std::to_string(index) + ": " + mclk.why +
		             ", so memClockPct has no rated memory clock to judge against; hardware unjudged";
		return;
	}
	if (mclk.state == sysfsclocks::MclkRating::Known) {
		out->ratedMemKnown = true;
		out->ratedMemMHz = mclk.mhz;
	} else {
		out->memClockPctNA = true;
	}

	float *sink = nullptr;
	if ((hs = hipMalloc(&sink, sizeof(float))) != hipSuccess) {
		out->exitCode = kExitError;
		out->reason = "device " + std::to_string(index) + ": hipMalloc: " + hipGetErrorString(hs);
		return;
	}

	const int threads = 256;
	// Sized from the architecture's compute-unit count, not HIP's raw
	// multiProcessorCount, which counts WGPs on RDNA (20 on a part amd-smi
	// reports as 40 CUs). The fallback is unchanged.
	const auto cus = sysfsclocks::ResolveComputeUnits(props.gcnArchName, props.multiProcessorCount);
	out->hipMultiprocessors = cus.hipCount;
	out->computeUnits = cus.computeUnits;
	out->hipCountIsWgp = cus.hipCountIsWgp;
	const int blocks = (cus.computeUnits > 0 ? cus.computeUnits : 40) * 8;

	// Calibration, the CUDA runner's shape: one small UNTIMED launch first —
	// it pays module load and first-launch overhead, which once made the timed
	// launch look ~100x slower than the kernel and sized every later launch at
	// about a millisecond — then two event-timed rounds converging on
	// kLaunchMs per launch.
	constexpr double kLaunchMs = 100.0;
	int iters = 1024;
	hipEvent_t evStart = nullptr, evStop = nullptr, batchDone[2] = {nullptr, nullptr};
	auto cleanup = [&]() {
		for (hipEvent_t e : {evStart, evStop, batchDone[0], batchDone[1]})
			if (e) (void)hipEventDestroy(e);
		(void)hipFree(sink);
	};
	for (hipEvent_t *e : {&evStart, &evStop, &batchDone[0], &batchDone[1]}) {
		if ((hs = hipEventCreate(e)) != hipSuccess) {
			out->exitCode = kExitError;
			out->reason = "device " + std::to_string(index) + ": hipEventCreate: " + hipGetErrorString(hs);
			cleanup();
			return;
		}
	}
	hipLaunchKernelGGL(fmaLoad, dim3(blocks), dim3(threads), 0, nullptr, sink, iters);
	// #564: a launch that never started is NOT reported by the synchronize
	// below — measured on gfx1151, hipDeviceSynchronize returned success
	// after hipErrorNoBinaryForGpu — so the launch itself must be checked.
	if ((hs = hipGetLastError()) != hipSuccess || (hs = hipDeviceSynchronize()) != hipSuccess) {
		out->exitCode = kExitError;
		out->reason =
		    "device " + std::to_string(index) + ": initial launch failed: " + hipGetErrorString(hs);
		cleanup();
		return;
	}
	iters = 20000;
	for (int round = 0; round < 2; ++round) {
		(void)hipEventRecord(evStart, nullptr);
		hipLaunchKernelGGL(fmaLoad, dim3(blocks), dim3(threads), 0, nullptr, sink, iters);
		(void)hipEventRecord(evStop, nullptr);
		if ((hs = hipGetLastError()) != hipSuccess || (hs = hipEventSynchronize(evStop)) != hipSuccess) {
			out->exitCode = kExitError;
			out->reason =
			    "device " + std::to_string(index) + ": calibration launch failed: " + hipGetErrorString(hs);
			cleanup();
			return;
		}
		float ms = 0.0f;
		if (hipEventElapsedTime(&ms, evStart, evStop) != hipSuccess || ms <= 0.0f) break;
		iters = static_cast<int>(std::fmin(std::fmax(iters * (kLaunchMs / ms), 1024.0), 2e7));
	}

	const long warmupSeconds = std::max(3L, std::min(10L, windowSecondsTotal / 6));
	out->loadThreads = blocks * threads;
	out->loadItersPerLaunch = iters;
	out->warmupSeconds = warmupSeconds;

	Samples s;
	long launches = 0;
	// CPU counters bracket the post-warmup window only: contention during the
	// warmup ramp is not what the sampled clocks were measured under.
	std::optional<sysfsclocks::CpuTimes> cpuStart;
	const auto start = std::chrono::steady_clock::now();
	const auto secondsSince = [&start]() {
		return std::chrono::duration<double>(std::chrono::steady_clock::now() - start).count();
	};

	// Two batches in flight, each at least twice the sample interval long, so
	// the queue is never empty between polls: when the older batch completes
	// the newer one is still running, and its replacement goes in behind it.
	// The previous loop launched ONE ~1 ms kernel per 200 ms poll and only
	// when the stream was idle — the part sat idle ~99% of the window and
	// read an idle clock (0.99% busy, 10 W, 22% of ladder top on gfx1151).
	const int perBatch =
	    std::max(1, static_cast<int>(std::ceil(2.0 * sampleIntervalMs / kLaunchMs)));
	auto submit = [&](int slot) -> bool {
		for (int i = 0; i < perBatch; ++i)
			hipLaunchKernelGGL(fmaLoad, dim3(blocks), dim3(threads), 0, nullptr, sink, iters);
		if ((hs = hipGetLastError()) != hipSuccess) return false;
		(void)hipEventRecord(batchDone[slot], nullptr);
		launches += perBatch;
		return true;
	};
	if (!submit(0) || !submit(1)) {
		out->exitCode = kExitError;
		out->reason = "device " + std::to_string(index) + ": load launch failed: " + hipGetErrorString(hs);
		cleanup();
		return;
	}
	int oldest = 0;
	while (secondsSince() < static_cast<double>(windowSecondsTotal)) {
		const hipError_t q = hipEventQuery(batchDone[oldest]);
		if (q == hipSuccess) {
			if (!submit(oldest)) {
				out->exitCode = kExitError;
				out->reason = "device " + std::to_string(index) + ": load launch failed mid-run: " +
				              hipGetErrorString(hs);
				cleanup();
				return;
			}
			oldest ^= 1;
		} else if (q != hipErrorNotReady) {
			out->exitCode = kExitError;
			out->reason = "device " + std::to_string(index) + ": load kernel failed mid-run: " +
			              hipGetErrorString(q);
			cleanup();
			return;
		}

		std::this_thread::sleep_for(std::chrono::milliseconds(sampleIntervalMs));
		if (secondsSince() < static_cast<double>(warmupSeconds)) continue;
		if (out->apu && !cpuStart) cpuStart = sysfsclocks::ReadCpuTimes(procRoot);

		if (const auto text = sysfsclocks::ReadFileTrim(card->device / "pp_dpm_sclk")) {
			sysfsclocks::DpmTable now;
			std::string e;
			if (sysfsclocks::ParseDpmSclk(*text, &now, &e) && now.currentIndex >= 0) {
				const double mhz = now.currentMHz();
				s.n++;
				s.clkSum += mhz;
				s.clkMin = std::fmin(s.clkMin, mhz);
				s.clkMax = std::fmax(s.clkMax, mhz);
			}
		}
		if (const auto t = sysfsclocks::ReadTempC(*card)) {
			s.tempN++;
			s.tempSum += *t;
			s.tempMax = std::fmax(s.tempMax, *t);
		}
		if (const auto p = sysfsclocks::ReadPowerW(*card)) {
			s.powerN++;
			s.powerSum += *p;
			s.powerMax = std::fmax(s.powerMax, *p);
		}
		if (const auto b = sysfsclocks::ReadBusyPct(*card)) {
			s.busyN++;
			s.busySum += *b;
		}
		if (out->ratedMemKnown) {
			if (const auto m = sysfsclocks::ReadMclkCurrentMHz(*card)) {
				s.memN++;
				s.memSum += *m;
			}
		}
	}
	hs = hipDeviceSynchronize();
	out->elapsedS = secondsSince();
	if (out->apu && cpuStart) {
		if (const auto end = sysfsclocks::ReadCpuTimes(procRoot)) {
			if (const auto pct = sysfsclocks::CpuBusyPct(*cpuStart, *end)) {
				out->cpuKnown = true;
				out->meanCpu = *pct;
			}
		}
	}
	cleanup();
	if (hs != hipSuccess) {
		out->exitCode = kExitError;
		out->reason =
		    "device " + std::to_string(index) + ": final synchronize failed: " + hipGetErrorString(hs);
		return;
	}
	out->samplesTaken = s.n;
	out->loadLaunches = launches;

	if (s.n == 0) {
		out->exitCode = kExitError;
		out->reason = "device " + std::to_string(index) +
		             ": no post-warmup clock sample could be read from pp_dpm_sclk; hardware unjudged";
		return;
	}

	const double meanClk = s.clkSum / static_cast<double>(s.n);
	const double sustainedPct = 100.0 * meanClk / ratedMHz;
	out->smClockMHz = meanClk;
	out->values["sustained_clock_pct"] = sustainedPct;
	out->values["min_sm_clock_pct"] = 100.0 * s.clkMin / ratedMHz;
	out->maxSmClockPct = 100.0 * s.clkMax / ratedMHz;

	out->tempKnown = s.tempN > 0;
	if (out->tempKnown) {
		out->meanTemp = s.tempSum / static_cast<double>(s.tempN);
		out->values["gpu_temp_c"] = s.tempMax;
	}
	out->powerKnown = s.powerN > 0;
	if (out->powerKnown) {
		out->meanPower = s.powerSum / static_cast<double>(s.powerN);
		out->peakPower = s.powerMax;
	}
	out->busyKnown = s.busyN > 0;
	if (out->busyKnown) out->meanBusy = s.busySum / static_cast<double>(s.busyN);
	// No sample of an existing ladder is an omission, so a gate on
	// memClockPct fails closed rather than passing an unmeasured part.
	out->memClockKnown = s.memN > 0;
	if (out->memClockKnown) {
		out->memClockMHz = s.memSum / static_cast<double>(s.memN);
		out->values["mem_clock_pct"] = 100.0 * out->memClockMHz / out->ratedMemMHz;
	}

	out->sustainedTflops = (static_cast<double>(launches) * blocks * threads *
	                       static_cast<double>(iters) * 4.0) /
	                      out->elapsedS / 1e12;

	{
		speccheck::Inputs in;
		in.haveIds = speccheck::readPciIdsAtDir(card->device.string(), &in.vendor, &in.device);
		if (const auto cap = sysfsclocks::ReadPowerCapW(*card)) {
			in.haveEnforcedW = true;
			in.enforcedW = *cap;
		}
		if (const auto def = sysfsclocks::ReadPowerCapDefaultW(*card)) {
			in.haveDefaultW = true;
			in.defaultW = *def;
		}
		in.haveRatedSm = true;
		in.ratedSmMHz = static_cast<unsigned>(ratedMHz + 0.5);
		if (out->ratedMemKnown) {
			in.haveRatedMem = true;
			in.ratedMemMHz = static_cast<unsigned>(out->ratedMemMHz + 0.5);
		}
		in.expectedPowerW = gExpectedPowerW;
		out->spec = speccheck::check(in, hwcatalog::kSpecs, gSpecFloorPct);
		if (out->spec.power.state == speccheck::State::Measured)
			out->values["power_limit_catalog_pct"] = out->spec.power.pct;
		if (out->spec.sm.state == speccheck::State::Measured)
			out->values["sm_clock_catalog_pct"] = out->spec.sm.pct;
		if (out->spec.mem.state == speccheck::State::Measured)
			out->values["mem_clock_catalog_pct"] = out->spec.mem.pct;
		if (out->spec.driverPower.state == speccheck::State::Measured)
			out->values["power_limit_ratio_pct"] = out->spec.driverPower.pct;
	}

	const auto j = sysfsclocks::Judge(sustainedPct, out->tempKnown, s.tempMax, out->busyKnown,
	                                  out->meanBusy, clockFloorPct, thermalClockFloorPct, thermalTempC,
	                                  out->apu, out->cpuKnown, out->meanCpu);
	out->throttleClassification = j.throttleClassification;
	out->idleClockLock = j.idleClockLock;
	out->floorAppliedPct = j.floorAppliedPct;
	out->floorBasis = j.floorBasis;

	if (j.pass) {
		if (out->spec.mismatch) {
			out->exitCode = kExitFail;
			out->reason = "device " + std::to_string(index) + ": " + out->spec.reason;
			return;
		}
		out->exitCode = kExitPass;
		return;
	}
	if (j.powerShared) {
		// Not a measurement of the part: the sclk is the SoC's power arbitration
		// under CPU load. sustained_clock_pct is withdrawn (n/a) so a gate on it
		// is not evaluated, and the raw figure stays as diagnostic evidence.
		out->powerShared = true;
		out->contendedClockPct = sustainedPct;
		out->values.erase("sustained_clock_pct");
		out->values.erase("min_sm_clock_pct");
		char why[400];
		std::snprintf(why, sizeof(why),
		              "device %d: APU package power is shared and the CPU was %.1f%% busy, so the %.1f%% "
		              "clock read reflects power arbitration, not the part (GPU %.1f%% busy, cool); "
		              "hardware unjudged",
		              index, out->meanCpu, sustainedPct, out->meanBusy);
		out->exitCode = kExitError;
		out->reason = why;
		return;
	}
	if (j.loadNotApplied) {
		char why[300];
		std::snprintf(why, sizeof(why),
		              "device %d: the part was %.1f%% busy over the window, so the %.1f%% clock read is "
		              "an idle clock, not a clock under load; hardware unjudged",
		              index, out->meanBusy, sustainedPct);
		out->exitCode = kExitError;
		out->reason = why;
		return;
	}
	char reason[300];
	std::snprintf(reason, sizeof(reason),
	              "device %d: sustained clock %.1f%% of the DPM ladder top (%.0f MHz) is under the "
	              "%s floor of %.1f%% (idle_clock_lock_suspected=%s)",
	              index, sustainedPct, ratedMHz, j.floorBasis, j.floorAppliedPct, j.idleClockLock);
	out->exitCode = kExitFail;
	out->reason = reason;
	if (out->spec.mismatch) out->reason += "; " + out->spec.reason;
}

devices::DeviceReport toDeviceReport(const DeviceResult &r) {
	devices::DeviceReport rep;
	rep.index = r.index;
	rep.busId = r.pciAddress;
	rep.name = r.name;
	rep.computeCap = r.gfxTarget;
	rep.identityRead = r.identityRead;
	rep.values = r.values;
	return rep;
}

} // namespace

static int runMain() {
	std::string cfgErr;
	long durationSeconds, sampleIntervalMs;
	double clockFloorPct, thermalClockFloorPct, thermalTempC;
	if (!envLong("BURNIN_DURATION_SECONDS", kDefaultDurationSeconds, &durationSeconds, &cfgErr) ||
	    !envLong("CLOCKPROBE_SAMPLE_INTERVAL_MS", 200, &sampleIntervalMs, &cfgErr) ||
	    !envDouble("CLOCKPROBE_MIN_SUSTAINED_CLOCK_PCT", 60.0, &clockFloorPct, &cfgErr) ||
	    !envDouble("CLOCKPROBE_MIN_THERMAL_CLOCK_PCT", 40.0, &thermalClockFloorPct, &cfgErr) ||
	    // 90 C, not clockprobe's 80: the gfx1151 parts this variant exists for
	    // run 87-91 C edge under ordinary sustained inference by design, and an
	    // 80 C threshold would classify a healthy part as thermally throttled.
	    !envDouble("CLOCKPROBE_THERMAL_TEMP_C", 90.0, &thermalTempC, &cfgErr) ||
	    !envDouble("CLOCKPROBE_MIN_SPEC_PCT", 95.0, &gSpecFloorPct, &cfgErr) ||
	    !envDouble("CLOCKPROBE_EXPECT_POWER_LIMIT_W", 0.0, &gExpectedPowerW, &cfgErr)) {
		return errored(cfgErr);
	}
	if (durationSeconds < kMinDurationSeconds) {
		warn("BURNIN_DURATION_SECONDS raised to the " + std::to_string(kMinDurationSeconds) +
		     "s floor");
		durationSeconds = kMinDurationSeconds;
	}
	if (sampleIntervalMs < 50) {
		warn("CLOCKPROBE_SAMPLE_INTERVAL_MS raised to 50");
		sampleIntervalMs = 50;
	}
	if (thermalClockFloorPct > clockFloorPct) {
		warn("CLOCKPROBE_MIN_THERMAL_CLOCK_PCT exceeds CLOCKPROBE_MIN_SUSTAINED_CLOCK_PCT; clamped");
		thermalClockFloorPct = clockFloorPct;
	}

	const char *rootEnv = std::getenv("BURNIN_SYSFS_ROOT");
	const std::filesystem::path sysfsRoot = (rootEnv && *rootEnv) ? rootEnv : "/sys";
	const char *procEnv = std::getenv("BURNIN_PROC_ROOT");
	const std::filesystem::path procRoot = (procEnv && *procEnv) ? procEnv : "/proc";

	std::printf("duration_requested_s=%ld\n", durationSeconds);
	std::printf("sample_interval_ms=%ld\n", sampleIntervalMs);
	std::printf("clock_floor_pct=%.2f\n", clockFloorPct);
	std::printf("thermal_clock_floor_pct=%.2f\n", thermalClockFloorPct);
	std::printf("thermal_temp_threshold_c=%.2f\n", thermalTempC);

	// ── how many devices, and how ─────────────────────────────────────────
	int visible = 0;
	hipError_t hs = hipGetDeviceCount(&visible);
	if (hs != hipSuccess && hs != hipErrorNoDevice) {
		return errored(std::string("hipGetDeviceCount: ") + hipGetErrorString(hs));
	}
	if (hs == hipErrorNoDevice) visible = 0;

	const devices::Budget budget =
	    devices::parseBudget(std::getenv("BURNIN_RESOURCE_LIMITS"), devices::amdResources());
	const devices::Plan plan = devices::planIteration(visible, budget, devices::parseExpected(std::getenv(devices::kExpectedEnv)));
	if (plan.outcome == devices::Plan::Fail) return fail(plan.message);
	if (plan.outcome == devices::Plan::Skip) return skip(plan.message);
	if (plan.outcome == devices::Plan::Error) return errored(plan.message);
	const int planCount = plan.count;

	const char *concEnv = std::getenv("BURNIN_DEVICE_CONCURRENCY");
	const devices::ConcurrencyChoice conc =
	    devices::resolveConcurrency(concEnv, devices::Concurrency::Sequential);
	if (!conc.recognised) {
		warn(std::string("BURNIN_DEVICE_CONCURRENCY=\"") + concEnv +
		     "\" is neither \"all\" nor \"sequential\"; using this kind's default (sequential)");
	}
	const long windowS = devices::deviceWindowSeconds(durationSeconds, planCount, conc.mode);
	std::printf("device_window_s=%ld\n", windowS);
	std::printf("device_concurrency=%s\n", burnin::devices::sanitizeValue(devices::concurrencyName(conc.mode)).c_str());

	std::vector<DeviceResult> results(planCount);
	if (conc.mode == devices::Concurrency::All) {
		std::vector<std::thread> threads;
		threads.reserve(planCount);
		for (int i = 0; i < planCount; ++i) {
			threads.emplace_back(runOneDevice, i, windowS, sampleIntervalMs, clockFloorPct,
			                     thermalClockFloorPct, thermalTempC, std::cref(sysfsRoot), std::cref(procRoot), &results[i]);
		}
		for (auto &t : threads) t.join();
	} else {
		for (int i = 0; i < planCount; ++i) {
			runOneDevice(i, windowS, sampleIntervalMs, clockFloorPct, thermalClockFloorPct, thermalTempC,
			            sysfsRoot, procRoot, &results[i]);
		}
	}

	for (auto &r : results) {
		if (!r.configWarnings.empty()) warn(r.configWarnings);
	}

	if (!results.empty() && results.front().identityRead) {
		const DeviceResult &d0 = results.front();
		std::printf("gpu_name=%s\n", burnin::devices::sanitizeValue(d0.name).c_str());
		std::printf("gfx_target=%s\n", burnin::devices::sanitizeValue(d0.gfxTarget).c_str());
		if (d0.ratedKnown) std::printf("rated_boost_clock_mhz=%.0f\n", d0.ratedMHz);
		if (d0.ratedMemKnown) {
			std::printf("rated_mem_clock_mhz=%.0f\n", d0.ratedMemMHz);
		} else if (d0.memClockPctNA) {
			std::printf("rated_mem_clock_mhz=n/a\n");
		}
	}

	std::vector<devices::DeviceReport> reports;
	for (auto &r : results) {
		if (r.values.empty()) continue;
		reports.push_back(toDeviceReport(r));
	}
	static const std::vector<devices::FoldRule> kDeviceFold = {
	    {"sustained_clock_pct", devices::Fold::Min},
	    {"min_sm_clock_pct", devices::Fold::Min},
	    {"gpu_temp_c", devices::Fold::Max},
	    {"power_limit_catalog_pct", devices::Fold::Min},
	    {"sm_clock_catalog_pct", devices::Fold::Min},
	    {"mem_clock_catalog_pct", devices::Fold::Min},
	    {"mem_clock_pct", devices::Fold::Min},
	    {"power_limit_ratio_pct", devices::Fold::Min},
	};
	const devices::Folded folded = devices::fold(reports, kDeviceFold, "sustained_clock_pct");

	// #534: a device that judged its clock power-shared withdrew both keys, and
	// that withdrawal is printed as n/a so a RequiredIfMeasurable gate is not
	// evaluated. Any other absence stays an omission and fails closed
	// (sysfs_clocks.h, WithdrawnForPowerSharing).
	for (const char *key : {"sustained_clock_pct", "min_sm_clock_pct"}) {
		const auto it = folded.values.find(key);
		std::vector<sysfsclocks::DeviceKey> perDevice;
		for (const auto &r : results) perDevice.push_back({r.values.count(key) > 0, r.powerShared});
		if (it != folded.values.end()) {
			std::printf("%s=%.2f\n", key, it->second);
		} else if (sysfsclocks::WithdrawnForPowerSharing(false, perDevice)) {
			std::printf("%s=n/a\n", key);
		}
	}
	if (auto it = folded.values.find("gpu_temp_c"); it != folded.values.end()) {
		std::printf("gpu_temp_c=%.2f\n", it->second);
	}
	// #301: the worst device's memory clock as a percentage of its ladder top;
	// n/a where EVERY device has no memory ladder, nothing where any device went
	// unsampled.
	if (auto it = folded.values.find("mem_clock_pct"); it != folded.values.end()) {
		std::printf("mem_clock_pct=%.2f\n", it->second);
	} else if (!results.empty() &&
	           std::all_of(results.begin(), results.end(), [](const DeviceResult &r) { return r.memClockPctNA; })) {
		std::printf("mem_clock_pct=n/a\n");
	}
	// #655: the worst device's ratios. power_limit_ratio_pct is the cap against
	// the driver's own default (power1_cap / power1_cap_default); the catalog
	// ratios are "n/a" where the runner looked and the catalog has no value for
	// this part, and absent where it could not look (see spec_check.h).
	if (auto it = folded.values.find("power_limit_ratio_pct"); it != folded.values.end()) {
		std::printf("power_limit_ratio_pct=%.2f\n", it->second);
	}
	// n/a only when EVERY device's catalog answer is "no value for this part":
	// device 0's answer says nothing about a device the fold left out.
	{
		const struct {
			const char *key;
			speccheck::Ratio speccheck::Result::*ratio;
		} catalogKeys[] = {
		    {"power_limit_catalog_pct", &speccheck::Result::power},
		    {"sm_clock_catalog_pct", &speccheck::Result::sm},
		    {"mem_clock_catalog_pct", &speccheck::Result::mem},
		};
		for (const auto &k : catalogKeys) {
			if (auto it = folded.values.find(k.key); it != folded.values.end()) {
				std::printf("%s=%.2f\n", k.key, it->second);
			} else if (!results.empty() && std::all_of(results.begin(), results.end(), [&](const DeviceResult &r) {
				           return (r.spec.*k.ratio).state == speccheck::State::NotApplicable;
				         })) {
				std::printf("%s=n/a\n", k.key);
			}
		}
	}

	if (!results.empty()) {
		const DeviceResult &d0 = results.front();
		std::printf("elapsed_s=%.2f\n", d0.elapsedS);
		std::printf("samples_taken=%ld\n", d0.samplesTaken);
		std::printf("load_launches=%ld\n", d0.loadLaunches);
		std::printf("load_threads=%d\n", d0.loadThreads);
		std::printf("load_iters_per_launch=%d\n", d0.loadItersPerLaunch);
		std::printf("warmup_s=%ld\n", d0.warmupSeconds);
		// The clock and throughput figures exist only once a post-warmup
		// sample was taken: a run that faulted, hung up on its sysfs or was
		// refused before the window prints no zero in their place.
		const bool sampled = d0.ratedKnown && d0.samplesTaken > 0;
		if (sampled) {
			std::printf("sm_clock_mhz=%.0f\n", d0.smClockMHz);
			std::printf("max_sm_clock_pct=%.2f\n", d0.maxSmClockPct);
		}
		if (d0.memClockKnown) std::printf("mem_clock_mhz=%.0f\n", d0.memClockMHz);
		if (d0.tempKnown) std::printf("mean_temp_under_load_c=%.1f\n", d0.meanTemp);
		if (d0.powerKnown) {
			std::printf("power_draw_w=%.2f\n", d0.peakPower);
			std::printf("mean_power_w=%.2f\n", d0.meanPower);
		}
		if (d0.busyKnown) std::printf("gpu_utilization_pct=%.2f\n", d0.meanBusy);
		if (d0.computeUnits > 0) {
			std::printf("hip_multiprocessor_count=%d\n", d0.hipMultiprocessors);
			std::printf("compute_unit_count=%d\n", d0.computeUnits);
			std::printf("hip_count_unit=%s\n", d0.hipCountIsWgp ? "wgp" : "cu");
		}
		if (sampled) std::printf("sustained_fma_throughput_tflops=%.3f\n", d0.sustainedTflops);
		std::printf("throttle_classification=%s\n", burnin::devices::sanitizeValue(d0.throttleClassification).c_str());
		std::printf("idle_clock_lock_suspected=%s\n", burnin::devices::sanitizeValue(d0.idleClockLock).c_str());
		if (d0.apu) {
			std::printf("apu_detected=true\n");
			if (d0.cpuKnown) std::printf("cpu_utilization_pct=%.2f\n", d0.meanCpu);
			std::printf("power_shared_suspected=%s\n", d0.powerShared ? "true" : "false");
			if (d0.powerShared) std::printf("contended_clock_pct=%.2f\n", d0.contendedClockPct);
		}
		std::printf("clock_floor_applied_pct=%.2f\n", d0.floorAppliedPct);
		std::printf("clock_floor_basis=%s\n", burnin::devices::sanitizeValue(d0.floorBasis).c_str());
	}

	const std::vector<devices::SpreadSpec> spreads = {
	    {"sustainedClockSpreadPct", "sustained_clock_pct", /*absoluteFigure=*/false},
	};
	devices::printFold(stdout, reports, visible, windowS, conc.mode, folded, spreads, /*underMig=*/false);
	if (reports.size() > 1) {
		std::fputs(devices::renderPerDeviceArtifact(reports).c_str(), stdout);
	}

	std::vector<int> codes;
	for (auto &r : results) codes.push_back(r.exitCode);
	// A device that declared the test inapplicable to ITSELF is set aside, not
	// allowed to turn a board whose other devices were measured into a Skip: the
	// measured devices are judged, and the set-aside ones are counted and named
	// (device_fold.h, combineDeviceOutcomes).
	const devices::Combined outcome = devices::combineDeviceOutcomes(codes);
	const int combined = outcome.code;
	if (combined != kExitSkip) {
		std::printf("devices_unjudged=%d\n", outcome.unjudged);
		for (const auto &r : results) {
			if (r.exitCode == kExitSkip) {
				std::fprintf(stderr, "# device %d is not judged by this run: %s\n", r.index, r.reason.c_str());
			}
		}
	}

	// RAS per block around the whole run (amd_ras.h, #953): a ue or de rise on
	// a card this pod drove is a measured fault, so it turns a pass into a Fail.
	if (combined == kExitPass) {
		if (std::string why; amdras::process().Close(stdout, &why)) return fail(why);
		return emitMarker("CLOCKPROBE_PASS", "", kExitPass);
	}
	std::string reasons;
	for (auto &r : results) {
		if (r.exitCode == combined && !r.reason.empty()) {
			if (!reasons.empty()) reasons += "; ";
			reasons += r.reason;
		}
	}
	if (reasons.empty()) reasons = "no device could be measured";
	if (combined == kExitFail) return fail(reasons);
	if (combined == kExitSkip) return skip(reasons);
	return errored(reasons);
}

// #564: line-buffer stdout so every line already printed survives a crash —
// a container log is a pipe, fully buffered by default, and a SIGSEGV used to
// take the runner's own diagnosis with it — and leave through std::_Exit, so
// the HIP runtime's teardown cannot replace the exit code this runner decided
// with a SIGSEGV of its own. Measured on gfx1151: after a failed code-object
// load every -rocm runner exited 139 with empty stdout.
int main() {
	std::setvbuf(stdout, nullptr, _IOLBF, 0);
	amdras::process().Open();
	const int rc = runMain();
	std::fflush(stdout);
	std::fflush(stderr);
	std::_Exit(rc);
}
