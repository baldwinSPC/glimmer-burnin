// pulse_train_rocm.h — power-swing-rocm's pulse mode: synchronised millisecond
// load steps on every AMD device of a node.
//
// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.
//
// Original work, no third-party source. Selected with
// BURNIN_POWER_SWING_MODE=pulse; the default mode is the seconds-scale swing in
// soak_core_rocm.h and is unchanged by this file.
//
// A PORT OF runners/power-swing/pulse_train.cuh, AND IT SHARES ITS BRAIN
// --------------------------------------------------------------------
// Everything that decides something lives in pulse_core.h, byte-identical
// with the CUDA image's copy: the configuration refusals, the step grid, the
// FMA chain's reference values, the verdict order and the rack-alignment
// figures. The Group start barrier is rack_barrier.h, byte-identical too. So
// the two images refuse the same configurations, step on the same grid, meet
// at the same barrier (a mixed rack can run as one group) and judge in the
// same order. What is here is only what HIP and amdgpu need: the timed load
// kernel and where each fault is read from.
//
// THE STEP
// --------
// One host thread per device, each computing the same grid from one anchor,
// sleeping to just before an edge, spinning the last 200 us and launching a
// kernel that holds every compute unit in an FMA loop until edge + on-phase.
// The kernel times itself on the device's constant-rate wall clock
// (wall_clock64(), hipDeviceAttributeWallClockRate), the counterpart of
// CUDA's %globaltimer. The off-phase is no kernel in flight at all.
//
// WHAT FAILS A NODE HERE, AND WHAT AMD CANNOT REPORT
// --------------------------------------------------
//   - an amdgpu kernel-log line the shared signature table classes FATAL
//     (ring timeout, GPU reset, RAS poison, uncorrectable error, ...) whose
//     PCI address is a device under test (pulse_xid_events, the NVIDIA
//     image's name for the same thing, so a mixed fleet charts one series);
//   - an uncorrectable RAS error during the steps (ue + de, amd_health.h);
//   - the hwmon power cap (power1_cap) falling below its idle value;
//   - the load's own self-check.
//
// pulse_lost_devices and pulse_hw_slowdown_events are n/a here, never a zero:
// HIP has no NVML-style "GPU is lost" status, and amdgpu publishes no
// hardware-slowdown or power-brake reason bit (its throttle status mixes the
// software power cap, which a healthy part sits at, with the rest), the same
// gap the soak swing declares as swing_new_throttle_events=n/a. A Required
// gate on either fails closed on AMD; RequiredIfMeasurable reads them as not
// applicable. A lost AMD device shows up instead as a fatal kernel-log line
// (a GPU reset, a ring timeout), which is pulse_xid_events. A HIP error is
// corroborated only by such a line; on its own it is Error (unjudged), never
// Fail.
//
// NOT COMPILED LOCALLY: this is device code, and its first build is the
// runner-image build in CI. Nothing here has run on an AMD part.

#pragma once

#include <hip/hip_runtime.h>

#include <algorithm>
#include <atomic>
#include <cerrno>
#include <cmath>
#include <cstdio>
#include <cstdlib>
#include <cstring>
#include <ctime>
#include <mutex>
#include <optional>
#include <string>
#include <thread>
#include <vector>

#include "pulse_core.h"
#include "rack_barrier.h"
#include "soak_core_rocm.h"

namespace pulse {

namespace kmsg = burnin::kmsg;

constexpr int kBlockThreads = 256;
// How long past its scheduled end a step may run before it is a hang.
constexpr long long kStepHangNs = 10000000000LL;  // 10 s
// The host sleeps to this far before an edge and spins the rest.
constexpr long long kSpinNs = 200000;  // 200 us

// ── the load ───────────────────────────────────────────────────────────────

struct KernelArgs {
	float a;
	float b;
	float ref[kChains];
};

// pulseLoad runs the FMA chain on every thread until durTicks of the device's
// constant-rate wall clock have passed. The starts are read through a
// volatile pointer every chain so the compiler cannot hoist the chain out of
// the timed loop. fmaf is the correctly rounded fused multiply-add, so the
// host's std::fmaf reference holds bit for bit.
__global__ void pulseLoad(const volatile float *starts, KernelArgs args, unsigned long long durTicks,
                          unsigned long long *counters) {
	const unsigned long long end = static_cast<unsigned long long>(wall_clock64()) + durTicks;
	unsigned long long bad = 0, nonfinite = 0;
	do {
		float x[kChains];
#pragma unroll
		for (int j = 0; j < kChains; ++j) x[j] = starts[j];
#pragma unroll 4
		for (int i = 0; i < kChainLen; ++i) {
#pragma unroll
			for (int j = 0; j < kChains; ++j) x[j] = fmaf(x[j], args.a, args.b);
		}
#pragma unroll
		for (int j = 0; j < kChains; ++j) {
			if (!isfinite(x[j])) {
				++nonfinite;
			} else if (x[j] != args.ref[j]) {
				++bad;
			}
		}
	} while (static_cast<unsigned long long>(wall_clock64()) < end);
	if (bad != 0) atomicAdd(&counters[0], bad);
	if (nonfinite != 0) atomicAdd(&counters[1], nonfinite);
}

// ── host helpers ───────────────────────────────────────────────────────────

inline long long clockNs(clockid_t c) {
	timespec ts{};
	clock_gettime(c, &ts);
	return static_cast<long long>(ts.tv_sec) * 1000000000LL + ts.tv_nsec;
}

inline void sleepUntilNs(clockid_t c, long long t) {
	const long long wake = t - kSpinNs;
	if (wake - clockNs(c) > 0) {
		timespec ts{static_cast<time_t>(wake / 1000000000LL), static_cast<long>(wake % 1000000000LL)};
		while (clock_nanosleep(c, TIMER_ABSTIME, &ts, nullptr) == EINTR) {
		}
	}
	while (clockNs(c) < t) {
	}
}

inline bool envLong(const char *name, long dflt, long *out, std::string *err) {
	const char *v = std::getenv(name);
	*out = dflt;
	if (v == nullptr || *v == '\0') return true;
	char *end = nullptr;
	const long n = std::strtol(v, &end, 10);
	if (end == v || *end != '\0') {
		*err = std::string(name) + "=\"" + v + "\" is not an integer";
		return false;
	}
	*out = n;
	return true;
}

inline int marker(const char *suffix, const std::string &reason, int code) {
	if (reason.empty()) {
		std::printf("POWER_SWING_%s\n", burnin::devices::sanitizeValue(suffix).c_str());
	} else {
		std::printf("POWER_SWING_%s: %s\n", burnin::devices::sanitizeValue(suffix).c_str(),
		            burnin::devices::sanitizeValue(reason).c_str());
	}
	std::fflush(stdout);
	return code;
}
inline int errored(const std::string &r) { return marker("ERROR", r, kExitError); }
inline int skipped(const std::string &r) {
	std::printf("POWER_SWING_SKIP: %s\n", burnin::devices::sanitizeValue(r).c_str());
	std::fflush(stdout);
	return 2;
}

// ── per-device state ───────────────────────────────────────────────────────

struct Device {
	int index = 0;
	std::string pci;  // "dddd:bb:dd.0", the kernel log's own form
	soak::Card card;  // may be found == false: no sysfs telemetry for it
	unsigned long long ticksPerMs = 0;

	hipStream_t stream = nullptr;
	float *dStarts = nullptr;
	unsigned long long *dCounters = nullptr;
	int blocks = 0;

	// Idle baselines, read before the first edge.
	bool capKnown = false;
	double baseCapW = 0;
	// Per block (amd_ras.h), so a deferred (de) error counts beside ue, as the
	// soak swing and every other -rocm runner count it (#953).
	amdras::CardRas rasStart, rasEnd;

	// Run results. Written by the device's own thread under mu; read by the
	// main thread under mu for the periodic snapshot.
	std::mutex mu;
	long steps = 0;
	long missed = 0;
	long long lagMaxNs = 0;
	long double lagSumNs = 0;
	long long lastStepEndNs = 0;
	double onPowerSumW = 0;
	long onPowerN = 0;
	double offPowerSumW = 0;
	long offPowerN = 0;
	double minClockPct = 0;
	bool haveClock = false;
	long powerCapDrops = 0;
	double minCapW = 0;
	bool capLow = false;
	unsigned long long miscompares = 0;
	unsigned long long nonfinite = 0;
	bool hipError = false;
	std::string hipDetail;
	bool launchedAny = false;
	long long firstLaunchNs = 0;
	bool havePeak = false;
	double peakOnW = 0;
};

struct Shared {
	Config cfg;
	clockid_t clock = CLOCK_MONOTONIC;
	long long anchorNs = 0;
	long long endNs = 0;
	long long originNs = 0;
	long long toUnixNs = 0;
	std::atomic<bool> stop{false};
	KernelArgs args{};
};

inline std::optional<double> readCapW(const soak::Card &c) {
	if (c.hwmon.empty()) return std::nullopt;
	if (const auto v = soak::readNumber(c.hwmon / "power1_cap")) return *v / 1e6;
	return std::nullopt;
}

// sampleSysfs reads this device's power, clock and power cap, and records
// them against the phase the sample was taken in.
inline void sampleSysfs(Device *d, bool onPhase) {
	if (!d->card.found) return;
	const std::optional<double> w = soak::readPowerW(d->card);
	const soak::Sclk sclk = onPhase ? soak::readSclk(d->card) : soak::Sclk{};
	const std::optional<double> cap = d->capKnown ? readCapW(d->card) : std::nullopt;

	std::lock_guard<std::mutex> lock(d->mu);
	if (w) {
		if (onPhase) {
			d->onPowerSumW += *w;
			++d->onPowerN;
			if (!d->havePeak || *w > d->peakOnW) d->peakOnW = *w;
			d->havePeak = true;
		} else {
			d->offPowerSumW += *w;
			++d->offPowerN;
		}
	}
	if (onPhase && sclk.ok && sclk.ratedMHz > 0) {
		const double pct = 100.0 * sclk.currentMHz / sclk.ratedMHz;
		if (!d->haveClock || pct < d->minClockPct) d->minClockPct = pct;
		d->haveClock = true;
	}
	if (cap) {
		const bool low = *cap < d->baseCapW;
		if (low && !d->capLow) ++d->powerCapDrops;  // count each drop once
		d->capLow = low;
		if (*cap < d->minCapW) d->minCapW = *cap;
	}
}

inline hipError_t readCounters(Device *d) {
	unsigned long long h[2] = {0, 0};
	const hipError_t e = hipMemcpy(h, d->dCounters, sizeof(h), hipMemcpyDeviceToHost);
	if (e != hipSuccess) return e;
	std::lock_guard<std::mutex> lock(d->mu);
	d->miscompares = h[0];
	d->nonfinite = h[1];
	return hipSuccess;
}

inline void onHipError(Device *d, const std::string &what, hipError_t e) {
	std::lock_guard<std::mutex> lock(d->mu);
	d->hipError = true;
	d->hipDetail = "device " + std::to_string(d->index) + " (" + d->pci + "): " + what + ": " + hipGetErrorString(e);
}

// deviceLoop is one device's whole run: step on the shared grid until the end
// or until any device has found a fault. The same loop as the CUDA image's.
inline void deviceLoop(Device *d, Shared *s) {
	if (hipSetDevice(d->index) != hipSuccess) {
		onHipError(d, "hipSetDevice", hipGetLastError());
		s->stop = true;
		return;
	}
	const Config &c = s->cfg;
	long long lastSampleNs = 0;
	const long long sampleEveryNs = static_cast<long long>(c.sampleIntervalMs) * 1000000LL;
	for (long long k = 0;; ++k) {
		if (s->stop.load()) break;
		const long long tOn = s->anchorNs + k * c.periodNs;
		const long long tOff = tOn + c.onNs;
		if (tOn + c.periodNs > s->endNs) break;  // only whole steps

		sleepUntilNs(s->clock, tOn);
		const long long launchAt = clockNs(s->clock);
		const long long lag = launchAt - tOn;
		const long long dur = tOff - launchAt;
		if (dur < c.onNs / 2) {
			std::lock_guard<std::mutex> lock(d->mu);
			++d->missed;
			continue;
		}
		const unsigned long long ticks =
		    static_cast<unsigned long long>(dur) * d->ticksPerMs / 1000000ULL;
		pulseLoad<<<d->blocks, kBlockThreads, 0, d->stream>>>(d->dStarts, s->args, ticks, d->dCounters);
		const hipError_t le = hipGetLastError();
		if (le != hipSuccess) {
			onHipError(d, "launching a load step", le);
			s->stop = true;
			break;
		}
		{
			std::lock_guard<std::mutex> lock(d->mu);
			if (!d->launchedAny) {
				d->launchedAny = true;
				d->firstLaunchNs = launchAt;
			}
		}

		const bool sample = launchAt - lastSampleNs >= sampleEveryNs;
		if (sample) {
			sleepUntilNs(s->clock, tOn + c.onNs * 3 / 4);
			sampleSysfs(d, /*onPhase=*/true);
		}

		sleepUntilNs(s->clock, tOff);
		hipError_t qe;
		while ((qe = hipStreamQuery(d->stream)) == hipErrorNotReady) {
			if (clockNs(s->clock) - tOff > kStepHangNs) break;
			std::this_thread::yield();
		}
		if (qe == hipErrorNotReady) {
			onHipError(d, "a load step still running 10 s past its scheduled end", qe);
			s->stop = true;
			break;
		}
		if (qe != hipSuccess) {
			onHipError(d, "completing a load step", qe);
			s->stop = true;
			break;
		}

		if (sample) {
			const hipError_t re = readCounters(d);
			if (re != hipSuccess) {
				onHipError(d, "reading the load's self-check counters", re);
				s->stop = true;
				break;
			}
			sleepUntilNs(s->clock, tOff + c.offNs * 3 / 4);
			sampleSysfs(d, /*onPhase=*/false);
			lastSampleNs = launchAt;
		}

		std::lock_guard<std::mutex> lock(d->mu);
		++d->steps;
		if (lag > d->lagMaxNs) d->lagMaxNs = lag;
		d->lagSumNs += lag;
		d->lastStepEndNs = tOn + c.periodNs;
		if (d->powerCapDrops > 0 || d->miscompares > 0 || d->nonfinite > 0) s->stop = true;
	}
	bool clean = false;
	{
		std::lock_guard<std::mutex> lock(d->mu);
		clean = !d->hipError;
	}
	if (clean && hipStreamSynchronize(d->stream) == hipSuccess) readCounters(d);
}

// ── reporting ──────────────────────────────────────────────────────────────

// KernelLog is the fatal amdgpu lines, split by whether they name a device
// under test. A line naming no device, or another one, is evidence only — the
// CUDA image's rule for an unattributed Xid.
struct KernelLog {
	bool available = false;
	long attributed = 0;
	long unattributed = 0;
	std::string detail;
};

inline KernelLog attribute(const kmsg::Tally &tally, const std::vector<Device> &devs, bool available) {
	KernelLog k;
	k.available = available;
	for (const auto &dev : tally.fatalByDevice) {
		bool ours = false;
		for (const Device &d : devs) ours = ours || dev.first == d.pci;
		long n = 0;
		for (const auto &cls : dev.second) n += cls.second;
		if (!ours) {
			k.unattributed += n;
			continue;
		}
		k.attributed += n;
		for (const auto &cls : dev.second) {
			if (k.detail.size() >= 200) break;
			if (!k.detail.empty()) k.detail += "; ";
			k.detail += dev.first + " " + cls.first;
		}
	}
	return k;
}

struct Fold {
	Observations obs;
	long missed = 0;
	long long lagMaxNs = 0;
	double lagMeanMs = 0;
	bool haveLag = false;
	double edgesPerSecond = 0;
	bool haveRate = false;
	bool power = false;
	double onW = 0, offW = 0, minDeviceDeltaW = 0;
	bool haveClock = false;
	double minClockPct = 0;
	bool capRead = false;
	amdhealth::State ecc = amdhealth::State::Unknown;
	Window window;
};

inline Fold foldDevices(std::vector<Device> &devs, const Shared &s, const KernelLog &klog) {
	Fold f;
	f.obs.runtime = "HIP";
	f.obs.logFault = "amdgpu fatal kernel-log";
	long minSteps = -1;
	long double lagSum = 0;
	long lagN = 0;
	long long lastEnd = 0;
	std::vector<StepTrain> trains;
	std::vector<amdhealth::State> eccStates;
	bool powerComplete = !devs.empty(), capComplete = !devs.empty(), first = true;
	for (Device &d : devs) {
		std::lock_guard<std::mutex> lock(d.mu);
		minSteps = minSteps < 0 ? d.steps : std::min(minSteps, d.steps);
		f.missed += d.missed;
		f.lagMaxNs = std::max(f.lagMaxNs, d.lagMaxNs);
		lagSum += d.lagSumNs;
		lagN += d.steps;
		lastEnd = std::max(lastEnd, d.lastStepEndNs);
		trains.push_back({d.launchedAny, d.firstLaunchNs, d.lastStepEndNs, d.havePeak, d.peakOnW});
		f.obs.miscompares += d.miscompares;
		f.obs.nonfinite += d.nonfinite;
		if (d.hipError) {
			++f.obs.uncorroboratedCudaErrors;
			if (!f.obs.cudaDetail.empty()) f.obs.cudaDetail += "; ";
			f.obs.cudaDetail += d.hipDetail;
		}
		if (d.powerCapDrops > 0) {
			f.obs.powerCapDrops += d.powerCapDrops;
			char buf[160];
			std::snprintf(buf, sizeof(buf), "device %d %.1f W -> %.1f W", d.index, d.baseCapW, d.minCapW);
			if (!f.obs.powerCapDetail.empty()) f.obs.powerCapDetail += "; ";
			f.obs.powerCapDetail += buf;
		}
		capComplete = capComplete && d.capKnown;
		if (d.haveClock) {
			f.minClockPct = f.haveClock ? std::min(f.minClockPct, d.minClockPct) : d.minClockPct;
			f.haveClock = true;
		}
		const amdras::CardDelta rd = amdras::Diff(d.rasStart, d.rasEnd);
		eccStates.push_back(rd.state);
		if (rd.state == amdhealth::State::Value) {
			for (const auto &kv : rd.blocks) f.obs.eccUncorrected += kv.second.ue + kv.second.de;
		}
		if (d.onPowerN > 0 && d.offPowerN > 0) {
			const double on = d.onPowerSumW / d.onPowerN, off = d.offPowerSumW / d.offPowerN;
			f.onW += on;
			f.offW += off;
			f.minDeviceDeltaW = first ? on - off : std::min(f.minDeviceDeltaW, on - off);
			first = false;
		} else {
			powerComplete = false;
		}
	}
	f.obs.steps = minSteps < 0 ? 0 : minSteps;
	if (lagN > 0) {
		f.haveLag = true;
		f.lagMeanMs = static_cast<double>(lagSum / lagN) / 1e6;
	}
	if (lastEnd > s.anchorNs && f.obs.steps > 0) {
		f.haveRate = true;
		f.edgesPerSecond = 2.0 * f.obs.steps / ((lastEnd - s.anchorNs) / 1e9);
	}
	f.power = powerComplete;
	f.capRead = capComplete;
	f.ecc = amdhealth::FoldStates(eccStates);
	f.obs.xidEvents = klog.attributed;
	f.obs.xidDetail = klog.detail;
	f.window = foldWindow(trains, s.originNs, s.toUnixNs);
	return f;
}

inline void emit(const Fold &f, const KernelLog &klog, double elapsedS, bool final) {
	std::printf("soak_seconds=%.1f\n", elapsedS);
	std::printf("pulse_steps=%ld\n", f.obs.steps);
	std::printf("pulse_missed_steps=%ld\n", f.missed);
	if (f.haveRate) std::printf("pulse_edges_per_second=%.2f\n", f.edgesPerSecond);
	if (f.haveLag) {
		std::printf("pulse_step_lag_max_ms=%.3f\n", f.lagMaxNs / 1e6);
		std::printf("pulse_step_lag_mean_ms=%.3f\n", f.lagMeanMs);
	}
	if (f.power) {
		std::printf("pulse_power_on_w=%.1f\n", f.onW);
		std::printf("pulse_power_off_w=%.1f\n", f.offW);
		std::printf("pulse_power_delta_w=%.1f\n", f.onW - f.offW);
		std::printf("pulse_power_delta_min_device_w=%.1f\n", f.minDeviceDeltaW);
	}
	// The step in instantaneous power (the CUDA image's NVML field) is not
	// read here: this image samples amdgpu's averaged power, which cannot
	// resolve a millisecond phase. Declared unmeasurable, never the averaged
	// figure, so a Required gate on it fails rather than passing a swing
	// nobody saw.
	std::printf("pulse_power_step_w=n/a\n");
	if (f.haveClock) std::printf("pulse_min_clock_pct=%.1f\n", f.minClockPct);
	if (f.window.haveOnset) std::printf("pulse_onset_lag_ms=%.3f\n", f.window.onsetLagMs);
	if (f.window.haveWindow) {
		std::printf("pulse_window_start_unix_ms=%lld\n", f.window.startUnixMs);
		std::printf("pulse_window_end_unix_ms=%lld\n", f.window.endUnixMs);
	}
	if (f.window.havePeak) std::printf("pulse_power_peak_w=%.1f\n", f.window.peakW);
	std::printf("pulse_lost_devices=n/a\n");
	std::printf("pulse_hw_slowdown_events=n/a\n");
	std::printf("pulse_cuda_errors=%ld\n", f.obs.uncorroboratedCudaErrors);
	if (klog.available) {
		std::printf("pulse_xid_events=%ld\n", klog.attributed);
		std::printf("pulse_xid_unattributed=%ld\n", klog.unattributed);
	}
	// The RAS window closes at the end of the run, so the ECC figure is only
	// printed then; a snapshot has no end reading to take a delta against.
	if (final) {
		if (f.ecc == amdhealth::State::Value) {
			std::printf("pulse_ecc_uncorrected=%llu\n", f.obs.eccUncorrected);
		} else if (f.ecc == amdhealth::State::Absent) {
			std::printf("pulse_ecc_uncorrected=n/a\n");
		}
	}
	if (f.capRead) std::printf("pulse_power_cap_drops=%ld\n", f.obs.powerCapDrops);
	std::printf("miscompares=%llu\n", f.obs.miscompares);
	std::printf("nonfinite_count=%llu\n", f.obs.nonfinite);
	std::fflush(stdout);
}

// ── setup ──────────────────────────────────────────────────────────────────

inline std::string setupDevice(Device *d) {
	if (hipSetDevice(d->index) != hipSuccess) return "hipSetDevice failed";
	hipDeviceProp_t props;
	std::memset(&props, 0, sizeof(props));
	if (hipGetDeviceProperties(&props, d->index) != hipSuccess) return "could not read HIP device properties";
	// #564: an image with no code object for this part is refused before any
	// launch, as the soak engine does.
	if (const std::string why = gfxoffload::refusal(gfxoffload::kBuiltTargets, props.gcnArchName); !why.empty()) {
		return why;
	}
	char pci[24];
	std::snprintf(pci, sizeof(pci), "%04x:%02x:%02x.0", static_cast<unsigned>(props.pciDomainID),
	              static_cast<unsigned>(props.pciBusID), static_cast<unsigned>(props.pciDeviceID));
	d->pci = pci;
	if (d->index == 0) {
		std::printf("gpu_name=%s\n", burnin::devices::sanitizeValue(props.name).c_str());
		std::printf("gfx_target=%s\n", burnin::devices::sanitizeValue(props.gcnArchName).c_str());
		std::printf("pci_bus_id=%s\n", burnin::devices::sanitizeValue(pci).c_str());
	}
	d->card = soak::findCardForDevice(props.pciDomainID, props.pciBusID, props.pciDeviceID);

	int rateKHz = 0;
	if (hipDeviceGetAttribute(&rateKHz, hipDeviceAttributeWallClockRate, d->index) != hipSuccess || rateKHz <= 0) {
		return "could not read the device wall-clock rate; the load kernel cannot time its on-phase";
	}
	d->ticksPerMs = static_cast<unsigned long long>(rateKHz);

	int perSm = 0;
	if (hipOccupancyMaxActiveBlocksPerMultiprocessor(&perSm, pulseLoad, kBlockThreads, 0) != hipSuccess || perSm < 1) {
		perSm = 1;
	}
	d->blocks = perSm * props.multiProcessorCount;
	if (hipStreamCreateWithFlags(&d->stream, hipStreamNonBlocking) != hipSuccess) return "hipStreamCreate failed";
	float starts[kChains];
	for (int j = 0; j < kChains; ++j) starts[j] = chainStart(j);
	if (hipMalloc(reinterpret_cast<void **>(&d->dStarts), sizeof(starts)) != hipSuccess ||
	    hipMalloc(reinterpret_cast<void **>(&d->dCounters), 2 * sizeof(unsigned long long)) != hipSuccess) {
		return "hipMalloc failed";
	}
	if (hipMemcpy(d->dStarts, starts, sizeof(starts), hipMemcpyHostToDevice) != hipSuccess ||
	    hipMemset(d->dCounters, 0, 2 * sizeof(unsigned long long)) != hipSuccess) {
		return "initialising device buffers failed";
	}

	// Idle baselines. A cap that cannot be read is not watched, and the
	// figure is omitted rather than reported as no drops.
	if (const auto cap = readCapW(d->card)) {
		d->capKnown = true;
		d->baseCapW = *cap;
		d->minCapW = *cap;
	}
	d->rasStart = d->card.found ? amdras::ReadCard(d->card.device) : amdras::CardRas{};
	return "";
}

// ── run ────────────────────────────────────────────────────────────────────

inline int run() {
	// The kernel-log window opens first, so it covers setup as well as the steps.
	kmsg::Watch watch;
	kmsg::Tally tally;
	const bool klogAvailable = watch.Available();

	std::string err;
	long durationS = 0, periodMs = 0, dutyPct = 0, sampleMs = 0, progressS = 0;
	if (!envLong("BURNIN_DURATION_SECONDS", 900, &durationS, &err) ||
	    !envLong("BURNIN_POWER_PULSE_PERIOD_MS", 100, &periodMs, &err) ||
	    !envLong("BURNIN_POWER_PULSE_DUTY_PCT", 50, &dutyPct, &err) ||
	    !envLong("BURNIN_POWER_PULSE_SAMPLE_INTERVAL_MS", 20, &sampleMs, &err) ||
	    !envLong("BURNIN_SOAK_PROGRESS_INTERVAL_S", 15, &progressS, &err)) {
		return errored(err);
	}
	progressS = std::max(5L, std::min(progressS, 3600L));
	Shared s;
	if (!resolveConfig(periodMs, dutyPct, durationS, sampleMs, &s.cfg, &err)) return errored(err);

	const char *syncStart = std::getenv("BURNIN_SYNC_START_UNIX_NS");
	long long sharedAnchor = 0;
	bool shared = syncStart != nullptr && *syncStart != '\0';
	if (shared && !parseUnixNs(syncStart, &sharedAnchor)) {
		return errored(std::string("BURNIN_SYNC_START_UNIX_NS=\"") + syncStart + "\" is not a positive nanosecond epoch");
	}

	rackbarrier::Config barrier;
	if (!rackbarrier::resolveConfig([](const char *k) { return std::getenv(k); }, &barrier, &err)) return errored(err);
	if (barrier.enabled && shared) {
		return errored("BURNIN_SYNC_START_UNIX_NS is set on a Group-scope rank; the group's start barrier picks the start, "
		               "and two anchors would put the ranks on different grids");
	}
	int barrierFd = -1;
	if (barrier.enabled && barrier.rank == 0) {
		barrierFd = rackbarrier::listenOn(barrier.port, &err);
		if (barrierFd < 0) return errored("group start barrier: " + err);
	}

	std::printf("power_swing_mode=pulse\n");
	std::printf("pulse_period_ms=%ld\n", s.cfg.periodMs);
	std::printf("pulse_duty_pct=%ld\n", s.cfg.dutyPct);
	if (barrier.enabled) {
		std::printf("pulse_sync=group-barrier\n");
	} else if (shared) {
		std::printf("pulse_sync=shared-clock\n");
	} else {
		std::printf("pulse_sync=node\n");
	}
	std::fflush(stdout);
	if (!klogAvailable) {
		std::fprintf(stderr, "pulse: kernel log unavailable, amdgpu faults are not watched: %s\n", watch.Why().c_str());
	}

	int visible = 0;
	const hipError_t ce = hipGetDeviceCount(&visible);
	if (ce != hipSuccess && ce != hipErrorNoDevice) return errored(std::string("hipGetDeviceCount: ") + hipGetErrorString(ce));
	if (ce == hipErrorNoDevice) visible = 0;
	const burnin::devices::Budget budget =
	    burnin::devices::parseBudget(std::getenv("BURNIN_RESOURCE_LIMITS"), burnin::devices::amdResources());
	const burnin::devices::Plan plan = burnin::devices::planIteration(
	    visible, budget, burnin::devices::parseExpected(std::getenv(burnin::devices::kExpectedEnv)));
	if (plan.outcome == burnin::devices::Plan::Fail) return marker("FAIL", plan.message, kExitFail);
	if (plan.outcome == burnin::devices::Plan::Skip) return skipped(plan.message);
	if (plan.outcome == burnin::devices::Plan::Error) return errored(plan.message);

	std::vector<Device> devs(plan.count);
	for (int i = 0; i < plan.count; ++i) {
		devs[i].index = i;
		const std::string why = setupDevice(&devs[i]);
		if (!why.empty()) return errored("device " + std::to_string(i) + ": " + why);
	}
	std::printf("device_count=%d\n", plan.count);
	// The CUDA pulse mode sets a MIG device aside and counts it here; AMD has no
	// such mode, so every allocated device is pulsed and none is set aside.
	std::printf("devices_unjudged=0\n");

	s.args.a = kFmaA;
	s.args.b = kFmaB;
	for (int j = 0; j < kChains; ++j) s.args.ref[j] = chainReference(chainStart(j), kFmaA, kFmaB);

	if (barrier.enabled) {
		rackbarrier::Outcome bo;
		const bool ok = barrier.rank == 0
		                    ? rackbarrier::runRoot(barrierFd, barrier, rackbarrier::realtimeNs, &bo, &err)
		                    : rackbarrier::runWorker(barrier, rackbarrier::realtimeNs, &bo, &err);
		if (!ok) return errored("group start barrier: " + err);
		sharedAnchor = bo.startNs;
		shared = true;
		std::printf("sync_barrier_wait_ms=%.3f\n", bo.waitNs / 1e6);
		if (barrier.rank == 0) {
			std::printf("sync_barrier_ranks=%d\n", bo.ranks);
			std::printf("sync_barrier_skew_bound_ms=%.3f\n", bo.skewBoundNs / 1e6);
			std::printf("sync_barrier_clock_offset_max_ms=%.3f\n", bo.offsetMaxNs / 1e6);
		}
		std::fflush(stdout);
	}

	s.clock = shared ? CLOCK_REALTIME : CLOCK_MONOTONIC;
	const long long now = clockNs(s.clock);
	const long long windowStart = shared ? std::max(now, sharedAnchor) : now;
	s.endNs = windowStart + static_cast<long long>(durationS) * 1000000000LL;
	s.anchorNs = shared ? firstGridPoint(sharedAnchor, s.cfg.periodNs, now + kLeadNs) : now + kLeadNs;
	s.originNs = shared ? sharedAnchor : s.anchorNs;
	s.toUnixNs = shared ? 0 : clockNs(CLOCK_REALTIME) - clockNs(CLOCK_MONOTONIC);

	const long long wallStart = clockNs(CLOCK_MONOTONIC);
	std::vector<std::thread> threads;
	threads.reserve(devs.size());
	for (Device &d : devs) threads.emplace_back(deviceLoop, &d, &s);

	KernelLog klog;
	klog.available = klogAvailable;
	auto drain = [&]() {
		watch.Collect([&](const kmsg::Record &r) { tally.ObserveAmdgpu(r); });
		klog = attribute(tally, devs, klogAvailable);
		if (klog.attributed > 0) s.stop = true;
	};
	long long nextProgress = wallStart + static_cast<long long>(progressS) * 1000000000LL;
	for (;;) {
		timespec ts{0, 100000000L};
		nanosleep(&ts, nullptr);
		drain();
		const long long wall = clockNs(CLOCK_MONOTONIC);
		if (wall >= nextProgress) {
			const Fold f = foldDevices(devs, s, klog);
			emit(f, klog, (wall - wallStart) / 1e9, /*final=*/false);
			nextProgress = wall + static_cast<long long>(progressS) * 1000000000LL;
		}
		if (s.stop.load() || clockNs(s.clock) >= s.endNs) break;
	}
	s.stop = true;
	for (std::thread &t : threads) t.join();
	drain();

	for (Device &d : devs) {
		d.rasEnd = d.card.found ? amdras::ReadCard(d.card.device) : amdras::CardRas{};
	}

	const Fold f = foldDevices(devs, s, klog);
	emit(f, klog, (clockNs(CLOCK_MONOTONIC) - wallStart) / 1e9, /*final=*/true);
	const Verdict v = judge(f.obs);
	if (v.code == kExitPass) return marker("PASS", "", kExitPass);
	if (v.code == kExitFail) return marker("FAIL", v.reason, kExitFail);
	return errored(v.reason);
}

}  // namespace pulse
