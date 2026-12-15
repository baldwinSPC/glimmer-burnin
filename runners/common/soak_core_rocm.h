// soak_core_rocm.h — the shared soak engine for AMD accelerators.
//
// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.
//
// SHARED FILE. This header is byte-identical in runners/thermal-soak-rocm/,
// runners/gpu-burn-rocm/ and runners/power-swing-rocm/, and
// runners/sharedsource_test.go fails if the copies ever drift. It is physically duplicated because each runner is its own
// Docker build context and COPY cannot reach outside it; duplication that
// cannot be removed is duplication that has to be checked.
//
// TWO KINDS, TWO ASSERTION SETS, ONE IMPLEMENTATION
// -------------------------------------------------
// Ported from runners/thermal-soak/soak_core.cuh and keeping its central
// design, because the reasoning is vendor-independent: thermal-soak and
// gpu-burn ask different questions of the SAME event — hold a heavy,
// correctness-checked load on the part for a long time.
//
//   thermal-soak   does it stay at clock, and cool enough not to trip a
//                  protective throttle, for the whole window?
//   gpu-burn       does it still get the RIGHT ANSWER while it is that hot?
//
// Two verdicts over one experiment, not two experiments. Running them from one
// engine is what makes them comparable: the same GEMM, the same tile shape, the
// same sampler, so both kinds' sustainedThroughputTflops is the same quantity
// and a fleet can chart AMD and NVIDIA nodes as one series.
//
// MULTI-DEVICE, AND THE ONE PIECE THAT HAS NO NVIDIA PRECEDENT
// --------------------------------------------------------------
// The engine iterates every device the pod was allocated
// (docs/dev/multi-device.md), concurrent by default, mirroring the NVIDIA
// engine's DeviceCtx / lockstep-round architecture exactly (HIP's stream,
// event and query API is the same shape as CUDA's). The one piece with no
// precedent to port: the NVIDIA engine resolves its NVML handle for device N
// from CUDA's own `cudaDeviceGetPCIBusId(N)`, so the sampled device and the
// loaded device are PROVABLY the same part. sysfs has no HIP-provided
// equivalent lookup — `findCard()` originally just took "the first
// vendor-0x1002 card in /sys/class/drm", which is silently wrong the moment a
// second AMD device exists (HIP's device ordering and sysfs's directory
// ordering have no documented relationship). `findCardForDevice` below closes
// that gap the same way CUDA does: read the PCI domain/bus/device HIP reports
// for this ordinal (`hipDeviceProp_t.pciDomainID/pciBusID/pciDeviceID`),
// resolve each sysfs card's OWN PCI address by reading its `device` symlink's
// target directory name (`0000:c1:00.0`), and match on that string — never on
// enumeration order. NOT VERIFIED AGAINST REAL MULTI-GPU AMD HARDWARE: this
// project's ROCm fleet is Strix Halo, one iGPU per box, so the correlation has
// never had a second device to prove itself against. See #402.
//
// THE CORRECTNESS CHECK IS BITWISE, AND A TOLERANCE WOULD BE WRONG
// ----------------------------------------------------------------
// The first GEMM's output is kept as the reference; every later GEMM is
// compared against it BITWISE on the device, and every differing element is
// counted. The kernel's accumulation order is fixed by its schedule, so a
// healthy part recomputes the identical bit pattern every time; any difference
// at all is the hardware changing its answer between two runs of the same
// arithmetic. That is silent data corruption, invisible to every other test
// here — the part reports success, the driver logs nothing, the clocks look
// fine, and the wrong number flows into a training run. A tolerance would hide
// exactly the single-bit flips this exists to catch.
//
// The reference is computed on the part under test, which bounds what this can
// prove: it detects a part that STOPS agreeing with itself, not one that was
// wrong from the first instruction. compute-smoke-rocm is the test that asserts
// the arithmetic is right at all.
//
// WHAT AMD CANNOT MEASURE, AND WHY IT IS DECLARED RATHER THAN ZEROED
// ------------------------------------------------------------------
// ECC and throttle status are READ, per device, and the `n/a` sentinel is
// printed only when the kernel interface is positively not there:
//
//   eccErrors       amdgpu's RAS counters (device/ras/<block>_err_count) are
//   eccCorrected    read at the start and end of each device's window and the
//   eccUncorrected  (eccErrors is corrected + uncorrected, as on NVIDIA)
//                   delta reported. A card with no `ras/` directory (gfx1151's
//                   LPDDR5X has no ECC) is `n/a`; a counter that could not be
//                   read is omitted.
//   amdRas<Block>   the same RAS files PER BLOCK (amd_ras.h): the ue, ce and de
//     {Ue,Ce,De}    delta of each block over the window, summed across devices,
//     Window        with amd_ras_worst_card. An unreadable block is omitted, the
//                   rest still reported. Read again every kRasSnapshotS while
//                   the soak runs, and every rise goes into devlog.ndjson as an
//                   event ("ras.umc.ce"), so a corrected-error storm in hour
//                   three of a long soak is placed in hour three. A rising ue
//                   or de fails the node (Measurement::rasFail); ce is
//                   evidence unless a profile gates it.
//   throttleEvents  device/gpu_metrics throttle status, sampled with the other
//   throttledSamples sysfs readings: the reason mask where the revision has one,
//   throttleReasonsMask residency counters (MI300-class v1_6+, APU v3_0) where
//                   it does not. A card with no gpu_metrics file is `n/a`; an
//                   unrecognised revision, or one whose throttle field the
//                   driver never fills (v1_4/v1_5), is omitted, never "not
//                   throttled". The mask is reported only for mask revisions.
//
// On a multi-device node the answer is the node's only if EVERY device gave it:
// all Absent is `n/a`, all read is the fold, anything else is omitted. See
// amd_health.h for the three states and the layouts. Omitting a key makes a
// threshold on it fail closed, which is the correct direction.
//
// OPERAND SETS (#649)
// -------------------
// BURNIN_SOAK_MEMORY_FRACTION (default 0: off, one set as always) fills the
// device's free memory at start, budgeted by vram_budget.h exactly as the
// NVIDIA engine and vram-pattern do, with independent A/B/reference sets that
// share one result buffer; iterations rotate through them. See soak_core.cuh's
// "OPERAND SETS" for the full reasoning.
//
// OUTPUT CONTRACT
//   metrics as key=value lines, emitted PERIODICALLY during the run and always
//   before the decision, then one of
//     <KIND>_PASS               exit 0
//     <KIND>_FAIL: <reason>     exit 1
//     <KIND>_SKIP: <reason>     exit 2
//     <KIND>_ERROR: <reason>    exit 3

#pragma once

#include <hip/hip_runtime.h>

#include <algorithm>
#include <chrono>
#include <cmath>
#include <cstdio>
#include <cstdlib>
#include <cstring>
#include <filesystem>
#include <fstream>
#include <functional>
#include <optional>
#include <sstream>
#include <string>
#include <thread>
#include <vector>

#include "devlog.h"
#include "device_fold.h"
#include "device_handles.h"
#include "gemm_index.h"
#include "gfx_offload.h"
#include "hang_watch.h"
#include "load_ramp.h"
#include "hwmon_temp.h"
#include "amd_health.h"
#include "amd_ras.h"
#include "hwmon_labels.h"
#include "kmsg/kmsg_watch.h"
#include "vram_budget.h"

namespace soak {

// The watch lives in burnin::kmsg (its own header, shared with the NVIDIA
// engines); aliased here so the uses below read the same as every other
// engine-local name. Without this alias nothing in this namespace could name
// it at all — caught in review before any of the four images ever built.
namespace kmsg = burnin::kmsg;
// Same reason, same fix, for the device-fold header.
namespace devices = burnin::devices;
// And for the memory budget shared with the NVIDIA engine and vram-pattern.
namespace vram = burnin::vram;

constexpr int kExitPass = 0;
constexpr int kExitFail = 1;
constexpr int kExitSkip = 2;
constexpr int kExitError = 3;

// A soak shorter than this cannot separate a thermal ramp from a steady state.
constexpr long kMinDurationSeconds = 15;
constexpr long kDefaultDurationSeconds = 900;

// GEMM tile geometry: 256 threads compute a 64x64 output tile, 4x4 per thread.
// A GEMM rather than clockprobe's FMA chain because a soak has a different job
// — an FMA chain heats the ALUs and nothing else, while a GEMM also drives
// shared memory (LDS), the register file and the memory path, which is what
// makes it a whole-part soak rather than an ALU soak.
constexpr int kTileM = 64;
constexpr int kTileN = 64;
constexpr int kTileK = 16;
constexpr int kThreadTile = 4;
constexpr int kBlockDim = 16;  // 16x16 = 256 threads

// The matrix-order limits live in gemm_index.h beside the 64-bit offset they
// bound, so its host-side test checks the sizes this engine really accepts.
constexpr int kDefaultMatrixN = burnin::gemmindex::kDefaultMatrixN;
constexpr int kMinMatrixN = burnin::gemmindex::kMinMatrixN;
constexpr int kMaxMatrixN = burnin::gemmindex::kMaxMatrixN;

constexpr long kPollMillis = 2;

// Keys is a kind's stdout vocabulary. The two kinds spell the same quantities
// differently because the operator's alias tables in pkg/runner already pin
// those spellings per kind; a key outside those tables falls through to generic
// snake_case -> lowerCamelCase normalisation.
struct Keys {
	const char *markerPrefix;  // "THERMAL_SOAK" | "GPU_BURN" | "POWER_SWING"
	const char *elapsed;
	const char *temp;
	const char *power;
	const char *throttle;
	const char *iterations;
	const char *miscompares;
	const char *tflops;
};

// ── configuration plumbing ──────────────────────────────────────────────────

inline std::string configWarnings;

// loadRamp is this process's stepwise load ramp (#761), parsed once in run().
// Inactive — and therefore inert — unless BURNIN_LOAD_RAMP_SECONDS asked for
// one. The same load_ramp.h, and the same stepping, as the NVIDIA engine.
inline loadramp::Ramp loadRamp;

inline void warn(const std::string &s) {
	if (!configWarnings.empty()) configWarnings += "; ";
	configWarnings += s;
}

// A list of sysfs/HIP reads that could not be attributed, deduplicated — see
// the NVIDIA engine's noteUnsupported for why deduplication matters once
// there is more than one device to discover a shared gap on.
inline std::string unsupportedReads;

inline void noteUnsupported(const char *what) {
	const std::string item(what);
	size_t pos = 0;
	while (pos < unsupportedReads.size()) {
		size_t comma = unsupportedReads.find(',', pos);
		if (comma == std::string::npos) comma = unsupportedReads.size();
		if (unsupportedReads.compare(pos, comma - pos, item) == 0) return;
		pos = comma + 1;
	}
	if (!unsupportedReads.empty()) unsupportedReads += ",";
	unsupportedReads += item;
}

inline bool envLong(const char *name, long dflt, long *out, std::string *err) {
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

inline bool envDouble(const char *name, double dflt, double *out, std::string *err) {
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

inline double nowSeconds() {
	using namespace std::chrono;
	return duration<double>(steady_clock::now().time_since_epoch()).count();
}

inline void sleepMillis(long ms) { std::this_thread::sleep_for(std::chrono::milliseconds(ms)); }

// drainKernelEventsForDevlog puts amdgpu reset and uncorrectable-RAS lines into
// the device log (#755), timed when they appeared rather than when the soak
// ended. It reads /dev/kmsg through a Watch of its own, opened on the first
// call: each reader of /dev/kmsg keeps its own position, so the verdict's
// watch in run() still sees every line. The lines are the ones run() counts
// as faults (Tally::ObserveAmdgpu: the kernsig table's amdgpu FATAL classes);
// a line here is evidence and changes no count.
inline void drainKernelEventsForDevlog() {
	static kmsg::Watch watch;
	watch.Collect([](const kmsg::Record &r) {
		kmsg::Signature sig;
		if (kmsg::ClassifyLine(r.msg, &sig) && sig.family == "amdgpu" && sig.severity == kmsg::kernsig::kFatal) {
			devlog::process().event(-1, devlog::wallNow(), "amdgpu", r.msg);
		}
	});
}

// ── sysfs telemetry ─────────────────────────────────────────────────────────
//
// sysfs rather than amd-smi, for the reason recorded across this whole AMD
// family: on gfx1151 the amdsmi library reports essentially every monitoring
// field as N/A while the kernel has the data the entire time (ROCm issue
// #6035). rocm-smi itself reads these files.

inline std::string sysfsRoot() {
	const char *r = std::getenv("BURNIN_SYSFS_ROOT");
	return (r != nullptr && *r != '\0') ? std::string(r) : std::string("/sys");
}

inline std::optional<std::string> readTrim(const std::filesystem::path &p) {
	std::ifstream f(p);
	if (!f) return std::nullopt;
	std::stringstream ss;
	ss << f.rdbuf();
	std::string s = ss.str();
	while (!s.empty() && std::isspace(static_cast<unsigned char>(s.back()))) s.pop_back();
	return s;
}

inline std::optional<double> readNumber(const std::filesystem::path &p) {
	const auto s = readTrim(p);
	if (!s || s->empty()) return std::nullopt;
	try {
		std::size_t pos = 0;
		const double v = std::stod(*s, &pos);
		if (pos == 0) return std::nullopt;
		return v;
	} catch (...) {
		return std::nullopt;
	}
}

// Card is one amdgpu sysfs card directory, resolved to a specific PCI address
// so it can be matched against a specific HIP device rather than assumed to be
// "the only one".
struct Card {
	std::filesystem::path device;
	std::filesystem::path hwmon;
	std::string pciAddress;  // "0000:c1:00.0", from the device symlink's target
	bool found = false;
};

// allCards enumerates every vendor-0x1002 card under /sys/class/drm, in name
// order for determinism — the same discovery clockprobe-rocm uses — but
// returns ALL of them rather than the first, so the caller can match by PCI
// address instead of assuming card0 is device 0.
inline std::vector<Card> allCards() {
	std::vector<Card> out;
	const auto drm = std::filesystem::path(sysfsRoot()) / "class" / "drm";
	std::error_code ec;
	std::vector<std::filesystem::path> entries;
	for (const auto &e : std::filesystem::directory_iterator(drm, ec)) entries.push_back(e.path());
	if (ec) return out;
	std::sort(entries.begin(), entries.end());
	for (const auto &p : entries) {
		const std::string name = p.filename().string();
		if (name.rfind("card", 0) != 0 || name.find('-') != std::string::npos) continue;
		const auto dev = p / "device";
		const auto vendor = readTrim(dev / "vendor");
		if (!vendor || *vendor != "0x1002") continue;
		Card c;
		c.device = dev;
		c.found = true;
		// The `device` entry is a symlink into /sys/devices/.../<domain:bus:dev.fn>;
		// its own filename (not its target path) is that PCI address.
		std::error_code linkEc;
		const auto resolved = std::filesystem::canonical(dev, linkEc);
		if (!linkEc) c.pciAddress = resolved.filename().string();
		std::vector<std::filesystem::path> hwmons;
		for (const auto &h : std::filesystem::directory_iterator(dev / "hwmon", ec))
			hwmons.push_back(h.path());
		if (!hwmons.empty()) {
			std::sort(hwmons.begin(), hwmons.end());
			c.hwmon = hwmons.front();
		}
		out.push_back(c);
	}
	return out;
}

// findCardForDevice matches a HIP device's own reported PCI address against
// every card sysfs shows, the same cross-check CUDA gets from
// cudaDeviceGetPCIBusId + nvmlDeviceGetHandleByPciBusId. Returns an unfound
// Card if HIP could not report an address or nothing in sysfs matches it —
// callers treat that as "no sysfs telemetry for this device" rather than
// silently sampling the wrong one.
inline Card findCardForDevice(int domain, int bus, int device) {
	char want[16];
	std::snprintf(want, sizeof(want), "%04x:%02x:%02x.0", domain, bus, device);
	for (auto &c : allCards()) {
		if (c.pciAddress == want) return c;
	}
	return Card{};
}

inline std::optional<double> readTempC(const Card &c) {
	// By hwmon label (junction, edge, mem), temp1_input last: see hwmon_temp.h.
	return hwmontemp::ReadTempC(c.hwmon);
}

inline std::optional<double> readPowerW(const Card &c) {
	if (c.hwmon.empty()) return std::nullopt;
	if (const auto v = readNumber(c.hwmon / "power1_average")) return *v / 1e6;
	if (const auto v = readNumber(c.hwmon / "power1_input")) return *v / 1e6;
	return std::nullopt;
}

// readSclkMHz parses pp_dpm_sclk's active level ("1: 2900Mhz *").
//
// The ladder's TOP level is this part's rated clock — there is no NVML-style
// nameplate boost on an APU, and the driver's own declared ceiling is the
// honest denominator: a BIOS or power-mode change that lowers the ladder lowers
// the denominator with it, rather than failing the part against a ceiling it
// was never permitted to reach.
struct Sclk {
	double currentMHz = 0;
	double ratedMHz = 0;
	bool ok = false;
};

inline Sclk readSclk(const Card &c) {
	Sclk s;
	const auto text = readTrim(c.device / "pp_dpm_sclk");
	if (!text) return s;
	std::istringstream in(*text);
	std::string line;
	while (std::getline(in, line)) {
		while (!line.empty() && (line.back() == '\r' || line.back() == ' ')) line.pop_back();
		if (line.empty()) continue;
		const bool active = !line.empty() && line.back() == '*';
		const auto colon = line.find(':');
		if (colon == std::string::npos) continue;
		double mhz = 0;
		try {
			mhz = std::stod(line.substr(colon + 1));
		} catch (...) {
			continue;
		}
		s.ratedMHz = std::max(s.ratedMHz, mhz);
		if (active) s.currentMHz = mhz;
		s.ok = true;
	}
	return s;
}

// ── the load ────────────────────────────────────────────────────────────────

// Deterministic fill into [0.5, 1.5): a row's products sum to something of
// order N — inside FP32's range, no denormals, no cancellation — so the
// reference is stable for reasons that have nothing to do with luck.
__global__ void fillKernel(float *m, std::size_t total, unsigned int seed) {
	const std::size_t stride = static_cast<std::size_t>(gridDim.x) * blockDim.x;
	for (std::size_t i = static_cast<std::size_t>(blockIdx.x) * blockDim.x + threadIdx.x;
	     i < total; i += stride) {
		unsigned int h = static_cast<unsigned int>(i) * 2654435761u + seed;
		h ^= h >> 15;
		h *= 2246822519u;
		h ^= h >> 13;
		m[i] = 0.5f + static_cast<float>(h >> 8) * (1.0f / 16777216.0f);
	}
}

__global__ __launch_bounds__(kBlockDim *kBlockDim) void sgemmKernel(const float *__restrict__ a,
                                                                    const float *__restrict__ b,
                                                                    float *__restrict__ c, int n) {
	// Every offset goes through gemmindex::elemOffset, in 64 bits: `row * n` in
	// int overflows at n > 46340. See gemm_index.h.
	using burnin::gemmindex::elemOffset;
	__shared__ float as[kTileK][kTileM];
	__shared__ float bs[kTileK][kTileN];

	const int tx = threadIdx.x, ty = threadIdx.y;
	const int row0 = blockIdx.y * kTileM + ty * kThreadTile;
	const int col0 = blockIdx.x * kTileN + tx * kThreadTile;

	float acc[kThreadTile][kThreadTile] = {};

	for (int k0 = 0; k0 < n; k0 += kTileK) {
		for (int i = 0; i < kThreadTile; i++) {
			const int r = ty * kThreadTile + i;
			const int kk = tx;
			if (kk < kTileK) {
				const int gr = blockIdx.y * kTileM + r;
				as[kk][r] = (gr < n && k0 + kk < n) ? a[elemOffset(gr, k0 + kk, n)] : 0.0f;
			}
			const int cidx = tx * kThreadTile + i;
			const int kb = ty;
			if (kb < kTileK) {
				const int gc = blockIdx.x * kTileN + cidx;
				bs[kb][cidx] = (gc < n && k0 + kb < n) ? b[elemOffset(k0 + kb, gc, n)] : 0.0f;
			}
		}
		__syncthreads();
		for (int kk = 0; kk < kTileK; kk++) {
			for (int i = 0; i < kThreadTile; i++) {
				for (int j = 0; j < kThreadTile; j++) {
					acc[i][j] += as[kk][ty * kThreadTile + i] * bs[kk][tx * kThreadTile + j];
				}
			}
		}
		__syncthreads();
	}
	for (int i = 0; i < kThreadTile; i++) {
		for (int j = 0; j < kThreadTile; j++) {
			const int r = row0 + i, cc = col0 + j;
			if (r < n && cc < n) c[elemOffset(r, cc, n)] = acc[i][j];
		}
	}
}

// compareKernel counts BITWISE differences against the reference. Comparing the
// bit patterns rather than the floats also makes a NaN that reappears
// identically a match, which is correct: the question is whether the part
// changed its answer, not whether the answer is a number.
__global__ void compareKernel(const float *__restrict__ got, const float *__restrict__ want,
                              std::size_t total, unsigned long long *diffs,
                              unsigned long long *nonfinite) {
	const std::size_t stride = static_cast<std::size_t>(gridDim.x) * blockDim.x;
	for (std::size_t i = static_cast<std::size_t>(blockIdx.x) * blockDim.x + threadIdx.x;
	     i < total; i += stride) {
		unsigned int g, w;
		__builtin_memcpy(&g, &got[i], sizeof(g));
		__builtin_memcpy(&w, &want[i], sizeof(w));
		if (g != w) atomicAdd(diffs, 1ULL);
		if (!isfinite(got[i])) atomicAdd(nonfinite, 1ULL);
	}
}

// referenceDigestKernel digests the reference into one 64-bit value by SUMMING
// a mixed word per element (position and bit pattern), so the result does not
// depend on thread scheduling: integer addition commutes. The mix is the same
// splitmix64 finalizer as devices::mixReferenceWord (device_fold.h), repeated
// here because that header is host-only.
__device__ inline unsigned long long mixReferenceWordDevice(unsigned long long x) {
	x += 0x9E3779B97F4A7C15ULL;
	x = (x ^ (x >> 30)) * 0xBF58476D1CE4E5B9ULL;
	x = (x ^ (x >> 27)) * 0x94D049BB133111EBULL;
	return x ^ (x >> 31);
}

__global__ void referenceDigestKernel(const float *__restrict__ ref, std::size_t total,
                                      unsigned long long *out) {
	const std::size_t stride = static_cast<std::size_t>(gridDim.x) * blockDim.x;
	unsigned long long acc = 0;
	for (std::size_t i = static_cast<std::size_t>(blockIdx.x) * blockDim.x + threadIdx.x;
	     i < total; i += stride) {
		unsigned int bits;
		__builtin_memcpy(&bits, &ref[i], sizeof(bits));
		acc += mixReferenceWordDevice((static_cast<unsigned long long>(bits) << 32) ^
		                              static_cast<unsigned long long>(i));
	}
	atomicAdd(out, acc);
}

// ── the duty cycle (power-swing only) ───────────────────────────────────────
//
// Ported from soak_core.cuh's DutyCycle, and ADDITIVE in exactly the same way:
// run(), runActiveDevices(), buildDeviceReport() and report() take it as a
// trailing pointer defaulting to nullptr, so thermal-soak-rocm and
// gpu-burn-rocm — whose call sites never pass one — take none of the branches
// below and print none of the swing_* keys. power-swing alternates the load on
// a period and watches the seconds right after each OFF -> ON ramp, which is
// where a VRM that cannot slew or a PSU that sags shows itself.
struct DutyCycle {
	long onSeconds = 10;
	long offSeconds = 10;
	long rampWindowSeconds = 3;  // how long after a ramp starts counts as "post-ramp"

	// Group scope: power-swing's rack start barrier (rack_barrier.h). Empty at
	// Node scope, and then nothing below changes. Set, run() calls it ONCE,
	// after every device is set up and idle and before any load starts. It
	// returns when this rank may start (every rank of the group starts at the
	// same instant), or an error, which makes the run an Error: a rank that
	// could not meet the others has stepped nothing. The phases are then kept
	// on a grid counted from that instant rather than from each observed flip,
	// so a late poll cannot walk this node's ramps out of step with the rack.
	std::function<std::string()> startGate;
};

// ── what the engine hands back ──────────────────────────────────────────────
//
// The fold across devices: every field is the WORST device's reading for a
// gated metric, or the SUM for a counter, or device 0's for an identity/
// wall-clock field — see kDeviceFold in thermal_soak_rocm.cc / gpu_burn_rocm.cc
// and docs/dev/multi-device.md.
struct Measurement {
	bool ok = false;
	// skip distinguishes "no accelerator visible to this container" from
	// every other reason the hardware went unjudged — the same distinction
	// device_fold.h's Plan::Skip draws and the NVIDIA engine's run() already
	// makes. The original single-device engine had no Skip path at all (every
	// failure, including zero devices, was Error); this is the honest
	// classification the shared header now makes available, not a behaviour
	// change anyone asked to keep.
	bool skip = false;
	// The node is known to carry accelerators the runtime cannot show; a
	// measured fault, so the caller reports exit 1 and not an Error.
	bool fail = false;
	// fault: a device faulted AFTER it had been measured — a wrong answer, a
	// non-finite one, or a device that stopped responding mid-soak. A hardware
	// Fail (exit 1), never an Error, because an Error is retryable and a
	// retry can pass a part that has already been seen to fault. `error` says
	// which device and why. See latchFault in runActiveDevices.
	bool fault = false;
	std::string error;

	double elapsedSeconds = 0;
	long long iterations = 0;
	unsigned long long miscompares = 0;
	unsigned long long nonfinite = 0;
	bool tflopsKnown = false;
	double tflops = 0;

	bool tempKnown = false;
	double peakTempC = 0;
	// Junction and memory peaks, read by hwmon label (hwmon_labels.h). Instinct
	// parts may expose no edge sensor, so these are what a CDNA run is judged on.
	bool junctionKnown = false;
	double peakJunctionC = 0;
	bool memTempKnown = false;
	double peakMemTempC = 0;
	double meanTempC = 0;  // device 0's; evidence, not folded

	bool powerKnown = false;
	double peakPowerW = 0;

	bool clockKnown = false;
	double ratedMHz = 0;      // device 0's; evidence, not folded
	double meanSclkMHz = 0;   // device 0's; evidence, not folded
	double minSclkPct = 100.0;  // device 0's; evidence, not folded
	double sustainedClockPct = 0;

	// ECC uncorrectable (+deferred) delta over the window, summed across
	// devices; eccKnown only when EVERY reporting device's counters were read.
	bool eccKnown = false;
	unsigned long long eccErrors = 0;

	// Per-block RAS (amd_ras.h): true when any block's ue or de rose on a
	// device this soak exercised, with the blocks and card in rasReason.
	bool rasFail = false;
	std::string rasReason;

	// Devices that ran and produced iterations but delivered no temperature /
	// no clock sample ("0,2"), empty when every such device read one. The fold
	// above drops a device with no value, so tempKnown/clockKnown alone cannot
	// tell "all devices read" from "one device read and one did not"; a kind
	// that gates on the value must refuse when this is non-empty.
	std::string tempUnread;
	std::string clockUnread;

	// xidAvailable mirrors the NVIDIA engine's own field of the same name: true
	// only when /dev/kmsg could be opened and positioned at this run's start.
	// One watch for the whole pod, not per device — see kmsg/kmsg_watch.h.
	bool xidAvailable = false;
	bool xidDropped = false;
	long xidCount = 0;
	std::string xidUnavailableReason;

	// Duty-cycle evidence (power-swing only). Every field stays at its zero
	// value for thermal-soak-rocm and gpu-burn-rocm, which never pass a
	// DutyCycle. There is no swing_new_throttle_events counterpart: amdgpu
	// publishes no throttle-reason mask (see the header comment), so "a reason
	// that was not latched before the ramp" cannot be asked here at all.
	bool dutyCycleKnown = false;
	long swingTransitions = 0;  // Fold::Once — every device follows one wall clock
	bool swingRampClockKnown = false;
	double swingWorstPostRampClockPct = 0;  // Fold::Min
	bool swingRampPowerKnown = false;
	double swingPeakRampPowerW = 0;  // Fold::Max
	// Signature-table findings: a fatal line on a device this run exercised is a
	// runner-level Fail (see the mains); one on another device is recorded only.
	long xidFatalOnTest = 0;
	long xidFatalElsewhere = 0;
	std::string xidFatalLabel;
	// The tally's aggregates, per-class counters and resume point; see the
	// NVIDIA engine's Measurement and kmsg::EvidenceLines.
	std::string kmsgEvidence;
};

// What THIS engine counts as a driver-logged GPU fault on AMD hardware is the
// FATAL rows of kmsg/kernsig_table.h, the same table runners/host-health uses
// (generated from pkg/kernsig): ring timeout, GPU reset, RAS poison creation or
// consumption, uncorrectable RAS error, bad-page threshold, SMU failure,
// critical temperature, KFD eviction failure. It replaces a two-pattern
// substring list ("amdgpu"+"reset", "amdgpu"+"uncorrectable"), which counted a
// SUCCESSFUL reset as a fault and had no word for a ring timeout or a poisoned
// page. A line the table does not class fatal is not counted, so xid_count is
// narrower for informational lines and wider for the fault classes.
//
// NOT VERIFIED AGAINST REAL AMD HARDWARE: the rows are upstream kernel format
// strings, not captures. See pkg/kernsig.

// ── per-device state ────────────────────────────────────────────────────────

// The vendor runtime as burnin::handles::Api sees it. NOT COMPILED locally:
// this is device code and the first build is the runner-image build in CI.
struct HipApi {
	using Error = hipError_t;
	using Stream = hipStream_t;
	using Event = hipEvent_t;
	static constexpr Error kSuccess = hipSuccess;
	static Error allocate(void **p, size_t n) { return hipMalloc(p, n); }
	static Error allocateManaged(void **p, size_t n) { return hipMallocManaged(p, n); }
	static Error release(void *p) { return hipFree(p); }
	static Error streamCreate(Stream *s) { return hipStreamCreate(s); }
	static Error streamDestroy(Stream s) { return hipStreamDestroy(s); }
	static Error eventCreate(Event *e) { return hipEventCreate(e); }
	static Error eventDestroy(Event e) { return hipEventDestroy(e); }
};
template <class T> using DeviceBuffer = burnin::handles::Buffer<HipApi, T>;
using DeviceStream = burnin::handles::Stream<HipApi>;
using DeviceEvent = burnin::handles::Event<HipApi>;

// One independent A/B/reference triple; see "OPERAND SETS" above.
struct OperandSet {
	float *a = nullptr, *b = nullptr, *ref = nullptr;
};

// DeviceCtx is everything ONE device's run needs, from setup through teardown.
// Mirrors the NVIDIA engine's DeviceCtx; see soak_core.cuh for the fuller
// rationale of each field's presence.
struct DeviceCtx {
	int index = 0;
	bool active = false;
	int exitCode = kExitPass;  // 0 ran cleanly, 1 fault, 2 skip, 3 error
	std::string detail;
	bool lost = false;  // stopped responding after completing an iteration (device_lost=)

	hipDeviceProp_t props{};
	std::string gcnArchName;
	bool identityRead = false;

	Card card;  // may be `found == false`; see findCardForDevice

	int n = 0;
	std::size_t elems = 0;
	std::size_t bytes = 0;

	DeviceBuffer<float> dA, dB, dC, dRef;
	// sets[0] is {dA, dB, dRef} (borrowed from the handles above); any further
	// sets are the memory-fraction fill, owned raw and freed in releaseDevice.
	std::vector<OperandSet> sets;
	std::size_t nextSet = 0;
	DeviceBuffer<unsigned long long> dDiffs, dNonfinite;
	DeviceStream stream;
	DeviceEvent evStart, evStop;

	// Sysfs samples, taken on the sampleIntervalMs cadence.
	double tempSum = 0, tempMax = 0;
	long tempN = 0;
	double junctionMax = 0, memTempMax = 0;
	long junctionN = 0, memTempN = 0;
	double powerSum = 0, powerMax = 0;
	long powerN = 0;
	double sclkSum = 0, ratedMHz = 0, minSclkPct = 100.0;
	long sclkN = 0;
	double lastSampleAt = 0;

	// gpu_metrics telemetry, the hwmon fan and the fclk/socclk ladders (#663),
	// each the peak (or, for a clock, the lowest active level) over the samples
	// that read it. See amd_health.h for which gpu_metrics revisions carry which
	// field: MI300-class tables have a VR temperature and socket power but no
	// fan, no per-rail power and no fclk; the APU tables have per-rail power.
	double vrTempMax = 0, socketPowerMax = 0, gfxPowerMax = 0, socPowerMax = 0, cpuPowerMax = 0;
	long vrTempN = 0, socketPowerN = 0, gfxPowerN = 0, socPowerN = 0, cpuPowerN = 0;
	double fanPctMax = 0;
	long fanN = 0;
	double fclkMin = 0, fclkTop = 0, socclkMin = 0, socclkTop = 0;
	long fclkN = 0, socclkN = 0;

	// RAS counters at the window's two ends, and the gpu_metrics throttle
	// samples in between. See amd_health.h.
	amdhealth::RasCounts rasStart, rasEnd;
	amdhealth::ThrottleAcc throttle;
	// The same counters per block (amd_ras.h), at the window's ends and on the
	// kRasSnapshotS cadence between them.
	amdras::CardRas rasBlocksStart, rasBlocksEnd;
	double rasLastSnapshotAt = 0;

	// The INSTANTANEOUS readings of the most recent takeSample(), each valid
	// only when its own flag says this very sample read it. The cumulative
	// statistics above answer "what was the run like"; the duty cycle needs
	// "what was the part doing right now, inside this ramp window", and a
	// stale value from an earlier tick must never stand in for it.
	bool lastClockOk = false;
	double lastClockPct = 0;
	bool lastPowerOk = false;
	double lastPowerW = 0;

	unsigned long long hostDiffs = 0, hostNonfinite = 0;
	// Digest of the reference GEMM; known only once setupDevice computed it.
	bool referenceKnown = false;
	unsigned long long referenceDigest = 0;
	double totalGemmSeconds = 0.0;
	long long iterations = 0;

	double started = 0, deadline = 0;
	bool launched = false;

	// The load ramp (#761). measuredIterations counts only the iterations
	// launched after it, which are the ones totalGemmSeconds times; without a
	// ramp it equals iterations.
	double rampPhase = 0.0;
	bool measuringThisLaunch = true;
	long long measuredIterations = 0;

	// Duty-cycle state (power-swing only). Untouched — and therefore inert —
	// for every call site that passes no DutyCycle: dutyOn stays true and
	// nothing reads the rest.
	bool dutyOn = true;
	double dutyPhaseUntil = 0;
	long dutyTransitions = 0;
	double dutyRampWindowUntil = 0;  // 0 = not inside a ramp window yet
	bool dutyRampClockSeen = false;
	double dutyRampWorstClockPct = 100.0;  // lowest instantaneous clock % inside ANY ramp window
	bool dutyRampPowerSeen = false;
	double dutyRampPeakPowerW = 0;  // highest instantaneous power inside ANY ramp window
};

// inLoadRamp says whether a device is still inside its load ramp (#761). It is
// not sampled there, and its kernels are not timed: every figure this engine
// reports is a claim about FULL load, and a device idling for part of each ramp
// period would drag clock, power and throughput down on healthy hardware.
inline bool inLoadRamp(const DeviceCtx *d, double now) {
	return loadRamp.active() && now - d->started < loadRamp.seconds;
}

// loadAllowed is the ramp's gate on starting a kernel. Always true without a
// ramp.
inline bool loadAllowed(const DeviceCtx *d, double now) {
	return loadramp::allowsLaunch(loadRamp, now - d->started, d->rampPhase);
}

inline void releaseDevice(DeviceCtx *d) {
	hipSetDevice(d->index);
	d->evStart.reset();
	d->evStop.reset();
	d->stream.reset();
	for (std::size_t i = 1; i < d->sets.size(); ++i) {  // sets[0] borrows dA/dB/dRef, reset below
		if (d->sets[i].a) hipFree(d->sets[i].a);
		if (d->sets[i].b) hipFree(d->sets[i].b);
		if (d->sets[i].ref) hipFree(d->sets[i].ref);
	}
	d->sets.clear();
	d->dA.reset();
	d->dB.reset();
	d->dC.reset();
	d->dRef.reset();
	d->dDiffs.reset();
	d->dNonfinite.reset();
}

// setupDevice resolves the device's identity, its sysfs card (by PCI address —
// see the header comment), and allocates and seeds its buffers, computing and
// self-verifying the reference GEMM. On any failure it sets
// d->exitCode/detail and returns; the caller excludes this device from the
// load loop.
inline void setupDevice(DeviceCtx *d, int matrixN, double memoryFraction, unsigned int segmentSeed = 0) {
	if (hipSetDevice(d->index) != hipSuccess) {
		d->exitCode = kExitError;
		d->detail = "hipSetDevice failed";
		return;
	}
	std::memset(&d->props, 0, sizeof(d->props));
	if (hipGetDeviceProperties(&d->props, d->index) != hipSuccess) {
		d->exitCode = kExitError;
		d->detail = "could not read HIP device properties";
		return;
	}
	d->gcnArchName = d->props.gcnArchName;
	d->identityRead = true;
	// #564: refused BEFORE the reference GEMM's launch — see gfx_offload.h for
	// why after is too late.
	if (const std::string why = gfxoffload::refusal(gfxoffload::kBuiltTargets, d->props.gcnArchName);
	    !why.empty()) {
		d->exitCode = kExitError;
		d->detail = why;
		return;
	}
	// Identity keys keep TODAY's meaning — the FIRST device's — exactly as the
	// NVIDIA engine's setupDevice does, and for the same reason: a bracket-
	// indexed pseudo-key would not match the registered metric-name grammar,
	// and every device's identity already rides in the per-device.json
	// artifact.
	if (d->index == 0) {
		std::printf("gpu_name=%s\ngfx_target=%s\n", devices::sanitizeValue(d->props.name).c_str(),
		            devices::sanitizeValue(d->props.gcnArchName).c_str());
	}

	d->card = findCardForDevice(d->props.pciDomainID, d->props.pciBusID, d->props.pciDeviceID);
	if (!d->card.found) {
		noteUnsupported("sysfsCard");
	}

	d->n = matrixN;
	d->elems = static_cast<std::size_t>(d->n) * static_cast<std::size_t>(d->n);
	d->bytes = d->elems * sizeof(float);
	if (d->index == 0) std::printf("matrix_n=%d\n", d->n);

	auto fail = [&](const char *where, hipError_t e) {
		d->exitCode = kExitError;
		d->detail = std::string(where) + ": " + hipGetErrorString(e);
		releaseDevice(d);
	};

	// Free memory BEFORE this engine allocates anything: the budget for the
	// memory-fraction fill (#649) is a fraction of what was free at start, the
	// same figure the NVIDIA engine and vram-pattern use.
	std::size_t freeAtStart = 0, totalAtStart = 0;
	const bool freeKnown = memoryFraction > 0.0 && hipMemGetInfo(&freeAtStart, &totalAtStart) == hipSuccess;

	hipError_t e;
	if ((e = d->dA.alloc(d->elems)) != hipSuccess) return fail("hipMalloc a", e);
	if ((e = d->dB.alloc(d->elems)) != hipSuccess) return fail("hipMalloc b", e);
	if ((e = d->dC.alloc(d->elems)) != hipSuccess) return fail("hipMalloc c", e);
	if ((e = d->dRef.alloc(d->elems)) != hipSuccess) return fail("hipMalloc ref", e);
	if ((e = d->dDiffs.alloc(1)) != hipSuccess)
		return fail("hipMalloc diffs", e);
	if ((e = d->dNonfinite.alloc(1)) != hipSuccess)
		return fail("hipMalloc nonfinite", e);
	if ((e = hipMemset(d->dDiffs.get(), 0, sizeof(unsigned long long))) != hipSuccess)
		return fail("hipMemset diffs", e);
	if ((e = hipMemset(d->dNonfinite.get(), 0, sizeof(unsigned long long))) != hipSuccess)
		return fail("hipMemset nonfinite", e);
	if ((e = d->stream.create()) != hipSuccess) return fail("hipStreamCreate", e);
	if ((e = d->evStart.create()) != hipSuccess) return fail("hipEventCreate start", e);
	if ((e = d->evStop.create()) != hipSuccess) return fail("hipEventCreate stop", e);

	// #564: every launch is checked where it is made. A synchronize does not
	// report a launch that never started: on gfx1151 hipStreamSynchronize
	// returned success after hipErrorNoBinaryForGpu.
	unsigned int seedA = 0, seedB = 0;
	devices::operandSeeds(segmentSeed, &seedA, &seedB);
	hipLaunchKernelGGL(fillKernel, dim3(256), dim3(256), 0, d->stream.get(), d->dA.get(), d->elems, seedA);
	if ((e = hipGetLastError()) != hipSuccess) return fail("fill launch", e);
	hipLaunchKernelGGL(fillKernel, dim3(256), dim3(256), 0, d->stream.get(), d->dB.get(), d->elems, seedB);
	if ((e = hipGetLastError()) != hipSuccess) return fail("fill launch", e);
	if ((e = hipStreamSynchronize(d->stream.get())) != hipSuccess) return fail("fill", e);

	const dim3 block(kBlockDim, kBlockDim);
	const dim3 grid((d->n + kTileN - 1) / kTileN, (d->n + kTileM - 1) / kTileM);
	hipLaunchKernelGGL(sgemmKernel, grid, block, 0, d->stream.get(), d->dA.get(), d->dB.get(), d->dRef.get(), d->n);
	if ((e = hipGetLastError()) != hipSuccess) return fail("reference gemm launch", e);
	if ((e = hipStreamSynchronize(d->stream.get())) != hipSuccess) return fail("reference gemm", e);
	d->sets.push_back({d->dA.get(), d->dB.get(), d->dRef.get()});

	// The memory-fraction fill (#649): further independent sets, sized from what
	// was free at start. A set the allocator refuses ends the fill; fewer sets
	// is reported, not an error.
	if (memoryFraction > 0.0) {
		// As the NVIDIA engine: a fill that cannot be sized with its safety
		// reserve, or that has no room past it, is refused (Error), never
		// skipped with a warning — a soak asked to cover memory and silently
		// not doing so would pass as if it had.
		auto refuse = [&](const std::string &why) {
			d->exitCode = kExitError;
			d->detail = why;
			releaseDevice(d);
		};
		if (!freeKnown) {
			(void)hipGetLastError();
			return refuse("BURNIN_SOAK_MEMORY_FRACTION is set but hipMemGetInfo failed, so the fill cannot be sized "
			              "with its safety reserve; refusing rather than guessing");
		}
		if (vram::budgetBytes(freeAtStart, memoryFraction) == 0) {
			return refuse("BURNIN_SOAK_MEMORY_FRACTION is set but only " + std::to_string(freeAtStart >> 20) +
			              " MiB is free, no more than the " + std::to_string(vram::kHeadroomBytes >> 20) +
			              " MiB safety reserve; refusing rather than filling past it");
		}
		{
			const long want = vram::operandSets(vram::budgetBytes(freeAtStart, memoryFraction), d->bytes);
			for (long s = 1; s < want; ++s) {
				OperandSet os;
				if (hipMalloc(&os.a, d->bytes) != hipSuccess || hipMalloc(&os.b, d->bytes) != hipSuccess ||
				    hipMalloc(&os.ref, d->bytes) != hipSuccess) {
					if (os.a) hipFree(os.a);
					if (os.b) hipFree(os.b);
					if (os.ref) hipFree(os.ref);
					(void)hipGetLastError();  // an allocation failure is not sticky; clear it
					warn("device " + std::to_string(d->index) + ": memory fill stopped at " +
					     std::to_string(s) + " of " + std::to_string(want) + " operand sets");
					break;
				}
				d->sets.push_back(os);  // owned from here, so fail() below frees it
				const unsigned int salt = static_cast<unsigned int>(s) * 0x632BE5ABu;
				hipLaunchKernelGGL(fillKernel, dim3(256), dim3(256), 0, d->stream.get(), os.a, d->elems,
				                   0x9E3779B9u + salt);
				if ((e = hipGetLastError()) != hipSuccess) return fail("fill launch", e);
				hipLaunchKernelGGL(fillKernel, dim3(256), dim3(256), 0, d->stream.get(), os.b, d->elems,
				                   0x85EBCA6Bu + salt);
				if ((e = hipGetLastError()) != hipSuccess) return fail("fill launch", e);
				hipLaunchKernelGGL(sgemmKernel, grid, block, 0, d->stream.get(), os.a, os.b, os.ref, d->n);
				if ((e = hipGetLastError()) != hipSuccess) return fail("operand set gemm launch", e);
				if ((e = hipStreamSynchronize(d->stream.get())) != hipSuccess) return fail("operand set reference", e);
			}
		}
	}
	if (d->index == 0) {  // informational, device 0 only, like matrix_n
		std::printf("soak_operand_sets=%zu\n", d->sets.size());
		std::printf("soakWorkingSetGB=%.2f\n",
		            static_cast<double>(1 + 3 * d->sets.size()) * static_cast<double>(d->bytes) / 1e9);
	}

	// The cross-segment reference digest; see referenceDigestKernel.
	// Scope-bound like every other device allocation here: freed on each return.
	DeviceBuffer<unsigned long long> dDigest;
	if ((e = dDigest.alloc(1)) != hipSuccess)
		return fail("hipMalloc digest", e);
	e = hipMemset(dDigest.get(), 0, sizeof(unsigned long long));
	if (e == hipSuccess) {
		hipLaunchKernelGGL(referenceDigestKernel, dim3(256), dim3(256), 0, d->stream.get(), d->dRef.get(),
		                   d->elems, dDigest.get());
		e = hipGetLastError();
	}
	if (e == hipSuccess) e = hipStreamSynchronize(d->stream.get());
	if (e == hipSuccess) {
		e = hipMemcpy(&d->referenceDigest, dDigest.get(), sizeof(unsigned long long), hipMemcpyDeviceToHost);
	}
	dDigest.reset();
	if (e != hipSuccess) return fail("reference digest", e);
	d->referenceKnown = true;

	d->active = true;
}

// takeSample reads sysfs for one device. Every read is independent — a
// missing hwmon file disables just that field, exactly as the NVIDIA engine's
// takeSample degrades per capability rather than all-or-nothing.
inline void takeSample(DeviceCtx *d) {
	d->lastClockOk = false;
	d->lastPowerOk = false;
	if (!d->card.found) return;
	{
		// One read of gpu_metrics feeds the throttle state and the telemetry.
		amdhealth::ThrottleSample thr;
		amdhealth::Telemetry tel;
		amdhealth::ReadGpuMetrics(d->card.device, &thr, &tel);
		d->throttle.Add(thr);
		if (tel.state == amdhealth::State::Value) {
			auto peak = [](const std::optional<double> &v, double *max, long *n) {
				if (!v) return;
				*max = (*n == 0) ? *v : std::max(*max, *v);
				(*n)++;
			};
			peak(tel.vrTempMaxC, &d->vrTempMax, &d->vrTempN);
			peak(tel.socketPowerW, &d->socketPowerMax, &d->socketPowerN);
			peak(tel.gfxPowerW, &d->gfxPowerMax, &d->gfxPowerN);
			peak(tel.socPowerW, &d->socPowerMax, &d->socPowerN);
			peak(tel.cpuPowerW, &d->cpuPowerMax, &d->cpuPowerN);
		}
	}
	if (const amdhealth::FanReading f = amdhealth::ReadFanPct(d->card.hwmon); f.state == amdhealth::State::Value) {
		d->fanPctMax = (d->fanN == 0) ? f.pct : std::max(d->fanPctMax, f.pct);
		d->fanN++;
	}
	auto ladder = [](const amdhealth::DpmReading &r, double *min, double *top, long *n) {
		if (r.state != amdhealth::State::Value) return;
		*min = (*n == 0) ? r.currentMHz : std::min(*min, r.currentMHz);
		*top = (*n == 0) ? r.topMHz : std::min(*top, r.topMHz);
		(*n)++;
	};
	ladder(amdhealth::ReadDpm(d->card.device, "pp_dpm_fclk"), &d->fclkMin, &d->fclkTop, &d->fclkN);
	ladder(amdhealth::ReadDpm(d->card.device, "pp_dpm_socclk"), &d->socclkMin, &d->socclkTop, &d->socclkN);
	if (const auto t = readTempC(d->card)) {
		d->tempN++;
		d->tempSum += *t;
		d->tempMax = std::max(d->tempMax, *t);
	}
	const hwmonlabels::Temps lt = hwmonlabels::read(d->card.hwmon);
	if (lt.junction) {
		d->junctionN++;
		d->junctionMax = std::max(d->junctionMax, *lt.junction);
	}
	if (lt.mem) {
		d->memTempN++;
		d->memTempMax = std::max(d->memTempMax, *lt.mem);
	}
	if (const auto p = readPowerW(d->card)) {
		d->powerN++;
		d->powerSum += *p;
		d->powerMax = std::max(d->powerMax, *p);
		d->lastPowerOk = true;
		d->lastPowerW = *p;
	}
	const Sclk s = readSclk(d->card);
	if (s.ok && s.ratedMHz > 0 && s.currentMHz > 0) {
		d->sclkN++;
		d->sclkSum += s.currentMHz;
		d->ratedMHz = s.ratedMHz;
		d->minSclkPct = std::min(d->minSclkPct, 100.0 * s.currentMHz / s.ratedMHz);
		d->lastClockOk = true;
		d->lastClockPct = 100.0 * s.currentMHz / s.ratedMHz;
	}
}

// kTelemetryFold folds the #663 keys across devices: the hottest VR, the
// highest rail power and fan level, and the lowest clock level and ladder top.
inline const std::vector<devices::FoldRule> kTelemetryFold = {
    {"temp_vr_max_c", devices::Fold::Max},     {"socket_power_max_w", devices::Fold::Max},
    {"gfx_power_max_w", devices::Fold::Max},   {"soc_power_max_w", devices::Fold::Max},
    {"cpu_power_max_w", devices::Fold::Max},   {"peak_fan_speed_pct", devices::Fold::Max},
    {"fclkMinMHz", devices::Fold::Min},        {"fclkRatedMHz", devices::Fold::Min},
    {"socclkMinMHz", devices::Fold::Min},      {"socclkRatedMHz", devices::Fold::Min},
};

// buildDeviceReport mirrors the NVIDIA engine's; see soak_core.cuh. `duty` is
// additive and defaults to nullptr, so thermal-soak-rocm and gpu-burn-rocm
// never get a swing_* key.
inline devices::DeviceReport buildDeviceReport(DeviceCtx &d, const Keys &k,
                                               const DutyCycle *duty = nullptr) {
	devices::DeviceReport r;
	r.index = d.index;
	r.busId = d.card.pciAddress;
	r.name = d.props.name;
	r.computeCap = d.gcnArchName;
	r.identityRead = d.identityRead;

	auto stripEq = [](const char *s) {
		std::string x(s);
		if (!x.empty() && x.back() == '=') x.pop_back();
		return x;
	};

	if (d.measuredIterations > 0 && d.totalGemmSeconds > 0.0) {
		const double flop =
		    2.0 * static_cast<double>(d.n) * d.n * d.n * static_cast<double>(d.measuredIterations);
		r.values[stripEq(k.tflops)] = flop / d.totalGemmSeconds / 1e12;
	}
	if (d.sclkN > 0 && d.ratedMHz > 0) {
		r.values["sustained_clock_pct"] = 100.0 * (d.sclkSum / d.sclkN) / d.ratedMHz;
	}
	if (d.tempN > 0) r.values[stripEq(k.temp)] = d.tempMax;
	if (d.junctionN > 0) r.values["temp_junction_max_c"] = d.junctionMax;
	if (d.memTempN > 0) r.values["temp_mem_max_c"] = d.memTempMax;
	if (d.powerN > 0) r.values[stripEq(k.power)] = d.powerMax;
	// #663: evidence beside the gated keys, folded by kTelemetryFold in
	// report(). A key is set only when some sample read it, never as a 0.
	if (d.vrTempN > 0) r.values["temp_vr_max_c"] = d.vrTempMax;
	if (d.socketPowerN > 0) r.values["socket_power_max_w"] = d.socketPowerMax;
	if (d.gfxPowerN > 0) r.values["gfx_power_max_w"] = d.gfxPowerMax;
	if (d.socPowerN > 0) r.values["soc_power_max_w"] = d.socPowerMax;
	if (d.cpuPowerN > 0) r.values["cpu_power_max_w"] = d.cpuPowerMax;
	if (d.fanN > 0) r.values["peak_fan_speed_pct"] = d.fanPctMax;
	if (d.fclkN > 0) {
		r.values["fclkMinMHz"] = d.fclkMin;
		r.values["fclkRatedMHz"] = d.fclkTop;
	}
	if (d.socclkN > 0) {
		r.values["socclkMinMHz"] = d.socclkMin;
		r.values["socclkRatedMHz"] = d.socclkTop;
	}
	r.values[stripEq(k.miscompares)] = static_cast<double>(d.hostDiffs);
	r.values["nonfinite_count"] = static_cast<double>(d.hostNonfinite);
	// This device's own cross-segment reference digest (52 bits, so the double
	// holds it exactly); the node digest folds every device's into one.
	if (d.referenceKnown) r.values["reference_digest"] = static_cast<double>(devices::deviceReferenceDigest(d.referenceDigest));

	// Duty-cycle evidence. swing_transitions is wall clock alone, so it is a
	// real count once cycling ran at all; the other two are present only when
	// a sample inside a ramp window actually read them — never a 0 nobody
	// measured.
	if (duty != nullptr) {
		r.values["swing_transitions"] = static_cast<double>(d.dutyTransitions);
		if (d.dutyRampClockSeen) r.values["swing_worst_post_ramp_clock_pct"] = d.dutyRampWorstClockPct;
		if (d.dutyRampPowerSeen) r.values["swing_peak_ramp_power_w"] = d.dutyRampPeakPowerW;
	}
	return r;
}

// fillMeasurementFromFold copies a fold across devices into the Measurement
// fields thermal_soak_rocm.cc / gpu_burn_rocm.cc already read — the whole
// point of folding before returning.
inline void fillMeasurementFromFold(Measurement *m, const devices::Folded &f) {
	auto get = [&](const char *key, double *out) {
		auto it = f.values.find(key);
		if (it == f.values.end()) return false;
		*out = it->second;
		return true;
	};
	double v = 0.0;
	m->tflopsKnown = get("sustained_throughput_tflops", &v) || get("tflops", &v);
	if (m->tflopsKnown) m->tflops = v;
	m->clockKnown = get("sustained_clock_pct", &v);
	if (m->clockKnown) m->sustainedClockPct = v;
	m->tempKnown = get("peak_temp_c", &v) || get("gpu_temp_c", &v);
	if (m->tempKnown) m->peakTempC = v;
	m->junctionKnown = get("temp_junction_max_c", &v);
	if (m->junctionKnown) m->peakJunctionC = v;
	m->memTempKnown = get("temp_mem_max_c", &v);
	if (m->memTempKnown) m->peakMemTempC = v;
	m->powerKnown = get("peak_power_w", &v) || get("power_draw_w", &v);
	if (m->powerKnown) m->peakPowerW = v;
	if (get("miscompares", &v) || get("errors", &v)) m->miscompares = static_cast<unsigned long long>(v);
	if (get("nonfinite_count", &v)) m->nonfinite = static_cast<unsigned long long>(v);
	// Absent from the fold for every kind that passes no DutyCycle, so these
	// stay at their zero values there.
	m->dutyCycleKnown = get("swing_transitions", &v);
	if (m->dutyCycleKnown) m->swingTransitions = static_cast<long>(v);
	m->swingRampClockKnown = get("swing_worst_post_ramp_clock_pct", &v);
	if (m->swingRampClockKnown) m->swingWorstPostRampClockPct = v;
	m->swingRampPowerKnown = get("swing_peak_ramp_power_w", &v);
	if (m->swingRampPowerKnown) m->swingPeakRampPowerW = v;
}

// ── reporting ───────────────────────────────────────────────────────────────

inline int emitMarker(const Keys &k, const char *suffix, const std::string &reason, int code) {
	if (!unsupportedReads.empty()) std::printf("nvml_unsupported=%s\n", devices::sanitizeValue(unsupportedReads).c_str());
	if (!configWarnings.empty()) std::printf("config_warnings=%s\n", devices::sanitizeValue(configWarnings).c_str());
	if (reason.empty()) {
		std::printf("%s%s\n", k.markerPrefix, suffix);
	} else {
		std::printf("%s%s: %s\n", k.markerPrefix, suffix, burnin::devices::sanitizeValue(reason).c_str());
	}
	return code;
}

inline int pass(const Keys &k) { return emitMarker(k, "_PASS", "", kExitPass); }
inline int fail(const Keys &k, const std::string &w) { return emitMarker(k, "_FAIL", w, kExitFail); }
inline int skip(const Keys &k, const std::string &w) { return emitMarker(k, "_SKIP", w, kExitSkip); }
inline int errored(const Keys &k, const std::string &w) {
	return emitMarker(k, "_ERROR", w, kExitError);
}

// NodeHealth is the node-level answer for ECC and throttle: the per-device
// states folded (all Absent -> Absent, all Value -> Value, else Unknown) and,
// for Value, the worst/total figures. Only devices that took part in the
// report are counted; a device refused before its first launch measured
// nothing and says nothing either way.
struct NodeHealth {
	amdhealth::State ecc = amdhealth::State::Unknown;
	unsigned long long eccErrors = 0, eccCorrected = 0;
	amdhealth::State throttle = amdhealth::State::Unknown;
	long throttleEvents = 0, throttledSamples = 0;
	unsigned long long throttleMask = 0;
	// The reason mask exists only on MASK-revision gpu_metrics; RESIDENCY
	// revisions have counters, not bits, so no mask is reported for them.
	bool throttleMaskKnown = true;
};

// kRasSnapshotS is how often the per-block RAS counters are re-read during the
// soak, the NVIDIA engine's default progress interval.
constexpr double kRasSnapshotS = 15.0;

// rasCardId names a device in amd_ras_worst_card: its PCI address when the
// sysfs card was matched, else its HIP ordinal.
inline std::string rasCardId(const DeviceCtx &d) {
	return d.card.pciAddress.empty() ? "device" + std::to_string(d.index) : d.card.pciAddress;
}

// snapshotRas re-reads one device's per-block counters and its retired-page
// list, and records every rise since the window began in the devlog event
// stream. devlog::counter records only increases, so a quiet block writes
// nothing.
inline void snapshotRas(DeviceCtx *d, double now) {
	if (!d->card.found || now - d->rasLastSnapshotAt < kRasSnapshotS) return;
	d->rasLastSnapshotAt = now;
	const amdras::CardDelta delta = amdras::Diff(d->rasBlocksStart, amdras::ReadCard(d->card.device));
	for (const auto &kv : delta.blocks) {
		const double at = devlog::wallNow();
		devlog::process().counter(d->index, at, "ras." + kv.first + ".ue", kv.second.ue);
		devlog::process().counter(d->index, at, "ras." + kv.first + ".ce", kv.second.ce);
		if (kv.second.hasDe) devlog::process().counter(d->index, at, "ras." + kv.first + ".de", kv.second.de);
	}
	if (delta.badState == amdras::State::Value) {
		devlog::process().counter(d->index, devlog::wallNow(), "ras.bad_pages", delta.badPages);
	}
}

// foldRasBlocks is the per-block window delta over the devices that took part,
// by the same rule foldNodeHealth uses for which devices count.
inline amdras::NodeDelta foldRasBlocks(const std::vector<DeviceCtx *> &devs) {
	std::vector<std::pair<std::string, amdras::CardDelta>> cards;
	for (const DeviceCtx *d : devs) {
		if (d->iterations == 0 && d->exitCode != kExitPass) continue;
		cards.emplace_back(rasCardId(*d), amdras::Diff(d->rasBlocksStart, d->rasBlocksEnd));
	}
	return amdras::Fold(cards);
}

inline NodeHealth foldNodeHealth(const std::vector<DeviceCtx *> &devs) {
	NodeHealth h;
	std::vector<amdhealth::State> eccStates, thStates;
	for (const DeviceCtx *d : devs) {
		if (d->iterations == 0 && d->exitCode != kExitPass) continue;
		const amdhealth::RasDelta rd = amdhealth::RasWindow(d->rasStart, d->rasEnd);
		eccStates.push_back(rd.state);
		if (rd.state == amdhealth::State::Value) {
			h.eccErrors += rd.uncorrected;
			h.eccCorrected += rd.corrected;
		}
		thStates.push_back(d->throttle.state());
		if (d->throttle.state() == amdhealth::State::Value) {
			h.throttleEvents += d->throttle.events;
			h.throttledSamples += d->throttle.throttled;
			h.throttleMask |= d->throttle.mask;
			if (d->throttle.usedResidency) h.throttleMaskKnown = false;
		}
	}
	h.ecc = amdhealth::FoldStates(eccStates);
	h.throttle = amdhealth::FoldStates(thStates);
	return h;
}

// pciAddressesOf lists the PCI addresses of the devices this run exercised. An
// EMPTY list means some address is unknown, which Tally reads as "count
// everything": the fail-closed direction.
inline std::vector<std::string> pciAddressesOf(const std::vector<DeviceCtx *> &devs) {
	std::vector<std::string> out;
	for (const DeviceCtx *d : devs) {
		if (!d->identityRead) return {};
		char buf[24];
		std::snprintf(buf, sizeof(buf), "%04x:%02x:%02x.0", static_cast<unsigned>(d->props.pciDomainID),
		              static_cast<unsigned>(d->props.pciBusID), static_cast<unsigned>(d->props.pciDeviceID));
		out.push_back(buf);
	}
	return out;
}

// report prints every metric the fold actually measured, plus the
// multi-device bookkeeping and (when more than one device reported) the
// per-device.json artifact — the same shape as the NVIDIA engine's
// emitMeasurement + printFold, adapted to this engine's single-shot (not
// periodic) reporting: HIP's synchronous hipStreamSynchronize gives this
// engine no natural "still running" moment to snapshot from mid-soak the way
// CUDA's async stream query does, so unlike thermal-soak/gpu-burn this AMD
// engine reports once, at the end, exactly as it always has.
inline void report(const Keys &k, const std::vector<DeviceCtx *> &reportable,
                   const std::vector<devices::FoldRule> &foldRules, double elapsedS, int visible,
                   devices::Concurrency mode, kmsg::Watch &xidWatch, kmsg::Tally &xidTally,
                   const DutyCycle *duty = nullptr) {
	std::vector<devices::DeviceReport> reports;
	for (DeviceCtx *d : reportable) {
		if (d->iterations == 0 && d->exitCode != kExitPass) continue;
		reports.push_back(buildDeviceReport(*d, k, duty));
	}
	const devices::Folded folded =
	    devices::fold(reports, foldRules, foldRules.empty() ? nullptr : foldRules.front().key);

	Measurement m;
	fillMeasurementFromFold(&m, folded);
	m.elapsedSeconds = elapsedS;
	if (!reportable.empty()) {
		DeviceCtx *first = reportable.front();
		m.iterations = first->iterations;
		if (first->tempN > 0) m.meanTempC = first->tempSum / first->tempN;
		if (first->sclkN > 0) {
			m.meanSclkMHz = first->sclkSum / first->sclkN;
			m.ratedMHz = first->ratedMHz;
			m.minSclkPct = first->minSclkPct;
		}
	}

	std::printf("%s%.2f\n", k.elapsed, m.elapsedSeconds);
	// Counters only when some device actually ran: a device refused before its
	// first launch (#564) measured nothing, and `errors=0` from it would read
	// as a clean correctness check nobody performed.
	if (!reports.empty()) {
		std::printf("%s%lld\n", k.iterations, m.iterations);
		std::printf("%s%llu\n", k.miscompares, m.miscompares);
		std::printf("nonfinite_count=%llu\n", m.nonfinite);
	}
	if (m.tflopsKnown) std::printf("%s%.3f\n", k.tflops, m.tflops);

	if (m.tempKnown) {
		std::printf("%s%.1f\n", k.temp, m.peakTempC);
		std::printf("mean_temp_under_load_c=%.1f\n", m.meanTempC);
	}
	if (m.junctionKnown) std::printf("temp_junction_max_c=%.1f\n", m.peakJunctionC);
	if (m.memTempKnown) std::printf("temp_mem_max_c=%.1f\n", m.peakMemTempC);
	if (m.powerKnown) std::printf("%s%.2f\n", k.power, m.peakPowerW);
	{
		// #663 telemetry, folded on its own so the three -rocm kinds report it
		// without each carrying the rules. Printed only when EVERY reporting
		// device read it (device_fold.h): a figure from part of the node is not
		// the node's. The clock keys are printed in their registered
		// lowerCamelCase, which the parser passes through unchanged, because
		// snake_case "mhz" would fold to "Mhz" and lose its unit.
		const devices::Folded tf = devices::fold(reports, kTelemetryFold, nullptr);
		auto get = [&](const char *key, double *out) {
			const auto it = tf.values.find(key);
			if (it == tf.values.end()) return false;
			*out = it->second;
			return true;
		};
		double v = 0;
		if (get("temp_vr_max_c", &v)) std::printf("temp_vr_max_c=%.1f\n", v);
		if (get("socket_power_max_w", &v)) std::printf("socket_power_max_w=%.2f\n", v);
		if (get("gfx_power_max_w", &v)) std::printf("gfx_power_max_w=%.2f\n", v);
		if (get("soc_power_max_w", &v)) std::printf("soc_power_max_w=%.2f\n", v);
		if (get("cpu_power_max_w", &v)) std::printf("cpu_power_max_w=%.2f\n", v);
		if (get("peak_fan_speed_pct", &v)) std::printf("peak_fan_speed_pct=%.1f\n", v);
		if (get("fclkMinMHz", &v)) std::printf("fclkMinMHz=%.0f\n", v);
		if (get("fclkRatedMHz", &v)) std::printf("fclkRatedMHz=%.0f\n", v);
		if (get("socclkMinMHz", &v)) std::printf("socclkMinMHz=%.0f\n", v);
		if (get("socclkRatedMHz", &v)) std::printf("socclkRatedMHz=%.0f\n", v);
	}
	if (m.clockKnown) {
		std::printf("sustained_clock_pct=%.2f\n", m.sustainedClockPct);
		std::printf("sm_clock_mhz=%.0f\n", m.meanSclkMHz);
		std::printf("rated_boost_clock_mhz=%.0f\n", m.ratedMHz);
		std::printf("min_sm_clock_pct=%.2f\n", m.minSclkPct);
	}

	// ECC and throttle: a number when read, `n/a` only when the kernel
	// interface is positively absent, omitted when it could not be read.
	const NodeHealth health = foldNodeHealth(reportable);
	// The registry's split (#752): ecc_errors is corrected PLUS uncorrected,
	// with the halves beside it. health.eccErrors is ue + de, the uncorrected
	// half; a profile gates that half as eccUncorrected.
	if (health.ecc == amdhealth::State::Value) {
		std::printf("ecc_errors=%llu\n", health.eccErrors + health.eccCorrected);
		std::printf("ecc_corrected=%llu\n", health.eccCorrected);
		std::printf("ecc_uncorrected=%llu\n", health.eccErrors);
	} else if (health.ecc == amdhealth::State::Absent) {
		std::printf("ecc_errors=n/a\necc_corrected=n/a\necc_uncorrected=n/a\n");
	} else if (!reports.empty()) {
		noteUnsupported("eccCounters");
	}
	amdras::Emit(stdout, foldRasBlocks(reportable));
	if (health.throttle == amdhealth::State::Value) {
		std::printf("%s%ld\n", k.throttle, health.throttleEvents);
		std::printf("throttled_samples=%ld\n", health.throttledSamples);
		if (health.throttleMaskKnown) std::printf("throttle_reasons_mask=%llu\n", health.throttleMask);
	} else if (health.throttle == amdhealth::State::Absent) {
		std::printf("%sn/a\n", k.throttle);
	} else if (!reports.empty()) {
		noteUnsupported("gpuMetricsThrottle");
	}

	// Duty-cycle evidence (power-swing only); never printed for the kinds
	// that pass no DutyCycle. swing_new_throttle_events is n/a for the same
	// reason throttle_count is: there is no reason mask to diff.
	if (m.dutyCycleKnown) {
		std::printf("swing_transitions=%ld\n", m.swingTransitions);
		if (m.swingRampClockKnown)
			std::printf("swing_worst_post_ramp_clock_pct=%.2f\n", m.swingWorstPostRampClockPct);
		if (m.swingRampPowerKnown) std::printf("swing_peak_ramp_power_w=%.2f\n", m.swingPeakRampPowerW);
		std::printf("swing_new_throttle_events=n/a\n");
	}

	// xid_source is printed unconditionally, mirroring the NVIDIA engine
	// (soak_core.cuh) and host-health: it is the label a reader checks FIRST
	// when xid_count is absent, to tell "nothing happened" from "nothing was
	// watched". Found on real hardware alongside the NVIDIA engine's own
	// disconnection: this function previously had no access to xidWatch/
	// xidTally at all, so xid_source/xid_count/xid_windows_watched were never
	// printed here — the fields existed and were fully populated on run()'s
	// own Measurement, but nothing read them into what report() actually
	// prints. No last_xid_code here: Tally::ObserveAmdgpu never extracts one
	// for AMD (see kmsg/kmsg_watch.h) — amdgpu's kernel messages carry no
	// single canonical numeric field the way NVIDIA's "Xid: NN" does.
	m.xidAvailable = xidWatch.Available();
	m.xidDropped = xidWatch.Dropped();
	m.xidUnavailableReason = xidWatch.Why();
	m.xidCount = xidTally.xidCount;
	m.kmsgEvidence = kmsg::EvidenceLines(xidTally, xidWatch);
	std::printf("xid_source=%s\n", m.xidAvailable ? "kmsg" : "none");
	const bool xidClean = m.xidAvailable && !m.xidDropped;
	std::printf("xid_windows_watched=%d\n", xidClean ? 1 : 0);
	if (xidClean) {
		std::printf("xid_count=%ld\n", m.xidCount);
		std::fputs(m.kmsgEvidence.c_str(), stdout);
	} else if (m.xidAvailable) {
		std::printf("xid_log_dropped=1\n");
	} else if (!m.xidUnavailableReason.empty()) {
		std::printf("xid_source_detail=%s\n", devices::sanitizeValue(m.xidUnavailableReason).c_str());
	}
	{
		const std::vector<std::string> under = pciAddressesOf(reportable);
		const long onTest = xidTally.FatalOn(under);
		const long elsewhere = xidTally.FatalElsewhere(under);
		if (xidClean || onTest > 0 || elsewhere > 0) {
			std::printf("xid_fatal_count=%ld\n", onTest);
			std::printf("xid_fatal_other_devices=%ld\n", elsewhere);
			const std::string label = xidTally.FatalLabel();
			if (!label.empty()) std::printf("kernel_fatal_devices=%s\n", devices::sanitizeValue(label).c_str());
		}
	}

	const std::vector<devices::SpreadSpec> spreads = {
	    {"sustainedClockSpreadPct", "sustained_clock_pct", /*absoluteFigure=*/false},
	};
	devices::printFold(stdout, reports, visible, /*windowS=*/static_cast<long>(elapsedS), mode, folded,
	                   spreads, /*underMig=*/false);
	if (reports.size() > 1) {
		std::fputs(devices::renderPerDeviceArtifact(reports).c_str(), stdout);
	}
}

// ── the interleaved load loop ────────────────────────────────────────────
//
// Mirrors the NVIDIA engine's runActiveDevices exactly — see soak_core.cuh's
// comment on the same function for the full reasoning. HIP's stream/event/
// query API is the same shape as CUDA's, so the lockstep is identical:
// launch every still-running device's next iteration, poll without blocking,
// harvest a finished iteration's counters and relaunch until that device's
// own deadline.
inline void runActiveDevices(std::vector<DeviceCtx *> &active, long sampleIntervalMs,
                             const DutyCycle *duty = nullptr) {
	const double sampleIntervalS = static_cast<double>(sampleIntervalMs) / 1000.0;

	// latchFault ends the soak at the FIRST hardware fault, exactly as the
	// NVIDIA engine's does — see soak_core.cuh for the reasoning. It matters
	// more here: this engine reports once, at the end, so a fault it does not
	// turn into an exit code at once is lost entirely if the pod is ended
	// before the window closes.
	// A LOST device is also counted in device_lost=, here at once and again
	// after the final report.
	auto latchFault = [&](DeviceCtx *d, const std::string &what, bool lost) {
		d->exitCode = kExitFail;
		d->detail = what;
		d->active = false;
		d->lost = lost;
		std::printf("fault: device %d: %s; the soak stops at the first fault\n", d->index, burnin::devices::sanitizeValue(what).c_str());
		if (lost) {
			int n = 0;
			for (DeviceCtx *o : active) n += o->lost ? 1 : 0;
			std::printf("device_lost=%d\n", n);
		}
		std::fflush(stdout);
		const double now = nowSeconds();
		for (DeviceCtx *o : active) {
			if (o->deadline > now) o->deadline = now;
		}
	};

	auto launchOne = [&](DeviceCtx *d) {
		hipSetDevice(d->index);
		d->measuringThisLaunch = !inLoadRamp(d, nowSeconds());
		// One operand set per iteration, in rotation; with the fill off this is
		// the historical dA/dB/dRef.
		const OperandSet &set = d->sets[d->nextSet];
		d->nextSet = (d->nextSet + 1) % d->sets.size();
		hipEventRecord(d->evStart.get(), d->stream.get());
		const dim3 block(kBlockDim, kBlockDim);
		const dim3 grid((d->n + kTileN - 1) / kTileN, (d->n + kTileM - 1) / kTileM);
		hipLaunchKernelGGL(sgemmKernel, grid, block, 0, d->stream.get(), set.a, set.b, d->dC.get(), d->n);
		hipEventRecord(d->evStop.get(), d->stream.get());
		hipLaunchKernelGGL(compareKernel, dim3(256), dim3(256), 0, d->stream.get(), d->dC.get(), set.ref, d->elems,
		                   d->dDiffs.get(), d->dNonfinite.get());
		const hipError_t launchErr = hipGetLastError();
		if (launchErr != hipSuccess) {
			if (d->iterations > 0) {
				latchFault(d, "device lost mid-soak after " + std::to_string(d->iterations) +
				                  " iteration(s): " + hipGetErrorString(launchErr),
				           /*lost=*/true);
				return;
			}
			d->exitCode = kExitError;
			d->detail = std::string("gemm launch failed: ") + hipGetErrorString(launchErr);
			d->active = false;
			return;
		}
		d->launched = true;
		hangwatch::Guard::launched(d->index);
	};

	for (DeviceCtx *d : active) {
		d->rasStart = d->card.found ? amdhealth::ReadRas(d->card.device) : amdhealth::RasCounts{};
		d->rasBlocksStart = d->card.found ? amdras::ReadCard(d->card.device) : amdras::CardRas{};
		d->rasLastSnapshotAt = nowSeconds();
	}
	// A device the load ramp (#761) holds back starts in the idle branch below
	// instead, as soon as its own share of the ramp period comes round.
	for (DeviceCtx *d : active) {
		if (loadAllowed(d, nowSeconds())) launchOne(d);
	}

	for (;;) {
		bool anyActive = false;
		for (DeviceCtx *d : active) {
			if (!d->active) continue;
			anyActive = true;
			hipSetDevice(d->index);

			// Duty cycle (power-swing only): flip the phase on wall clock alone,
			// whether or not a kernel is in flight. Guarded on duty != nullptr,
			// so the other two kinds never touch dutyOn/dutyPhaseUntil.
			if (duty != nullptr && nowSeconds() >= d->dutyPhaseUntil) {
				// On a group's grid the next phase is counted from the scheduled
				// edge; otherwise from the moment the flip was seen, as always.
				const double edge = duty->startGate ? d->dutyPhaseUntil : nowSeconds();
				d->dutyOn = !d->dutyOn;
				if (d->dutyOn) {
					// OFF -> ON: a ramp begins.
					d->dutyPhaseUntil = edge + duty->onSeconds;
					d->dutyTransitions++;
					d->dutyRampWindowUntil = edge + duty->rampWindowSeconds;
				} else {
					d->dutyPhaseUntil = edge + duty->offSeconds;
				}
			}

			if (d->launched) {
				const hipError_t q = hipStreamQuery(d->stream.get());
				if (q != hipErrorNotReady) hangwatch::Guard::settled(d->index);
				if (q == hipSuccess) {
					d->launched = false;
					d->iterations++;
					float ms = 0.0f;
					if (d->measuringThisLaunch &&
					    hipEventElapsedTime(&ms, d->evStart.get(), d->evStop.get()) == hipSuccess && ms > 0.0f) {
						d->totalGemmSeconds += ms / 1000.0;
						devlog::process().throughput(d->index, devlog::wallNow(),
						                             2.0 * static_cast<double>(d->n) * d->n * d->n / (ms / 1000.0) / 1e12);
						d->measuredIterations++;
					}
					unsigned long long diffs = 0, nonfinite = 0;
					if (hipMemcpy(&diffs, d->dDiffs.get(), sizeof(diffs), hipMemcpyDeviceToHost) != hipSuccess ||
					    hipMemcpy(&nonfinite, d->dNonfinite.get(), sizeof(nonfinite), hipMemcpyDeviceToHost) !=
					        hipSuccess) {
						// iterations already counts THIS one, so > 1 means an
						// earlier iteration's counters were read the same way.
						if (d->iterations > 1) {
							latchFault(d, "device lost mid-soak after " + std::to_string(d->iterations - 1) +
							                  " iteration(s): could not read the device counter block",
							           /*lost=*/true);
							continue;
						}
						d->exitCode = kExitError;
						d->detail = "could not read the device counter block";
						d->active = false;
						continue;
					}
					if (diffs > d->hostDiffs) {
						devlog::process().event(d->index, devlog::wallNow(), "miscompare",
						                        std::to_string(diffs - d->hostDiffs) + " new miscompare(s)");
					}
					d->hostDiffs = diffs;
					d->hostNonfinite = nonfinite;
					if (diffs > 0 || nonfinite > 0) {
						latchFault(d, std::to_string(diffs) + " wrong and " + std::to_string(nonfinite) +
						                  " non-finite element(s) in iteration " + std::to_string(d->iterations) +
						                  " — the part returned a different answer to identical arithmetic",
						           /*lost=*/false);
						continue;
					}
					if (nowSeconds() >= d->deadline) {
						d->active = false;
					} else if ((duty == nullptr || d->dutyOn) && loadAllowed(d, nowSeconds())) {
						launchOne(d);
					}
					// else: the load ramp is holding it, or duty cycling is in its
					// OFF phase — stay genuinely idle until its turn comes.
				} else if (q != hipErrorNotReady) {
					if (d->iterations > 0) {
						// Completed before and died now: a fact about the part.
						latchFault(d, "device lost mid-soak after " + std::to_string(d->iterations) +
						                  " iteration(s): " + hipGetErrorString(q),
						           /*lost=*/true);
					} else {
						d->exitCode = kExitError;
						d->detail = std::string("gemm kernel failed: ") + hipGetErrorString(q);
						d->active = false;
					}
				}
			} else {
				// An idle device: held back by the load ramp (#761), or in a
				// duty-cycle OFF phase (power-swing). The deadline is normally
				// checked right after a kernel completes; an idle device can sit
				// here a whole phase without one, so this is the only place its
				// window can end — without it the loop would never see anyActive
				// go false and the run would hang past its deadline. Without a
				// ramp or a duty cycle this is unreachable.
				if (nowSeconds() >= d->deadline) {
					d->active = false;
				} else if ((duty == nullptr || d->dutyOn) && loadAllowed(d, nowSeconds())) {
					launchOne(d);
				}
			}
			const double now = nowSeconds();
			if (now - d->lastSampleAt >= sampleIntervalS && !inLoadRamp(d, now)) {
				// #755: takeSample folds each read into running sums, so this
				// sample's own values are what the sums moved by.
				const long tempN = d->tempN, powerN = d->powerN, sclkN = d->sclkN;
				const double tempSum = d->tempSum, powerSum = d->powerSum, sclkSum = d->sclkSum;
				takeSample(d);
				d->lastSampleAt = now;
				devlog::Sample ds;
				ds.haveTemp = d->tempN > tempN;
				ds.tempC = d->tempSum - tempSum;
				ds.havePower = d->powerN > powerN;
				ds.powerW = d->powerSum - powerSum;
				ds.haveSm = d->sclkN > sclkN;
				ds.smMHz = d->sclkSum - sclkSum;
				if (ds.haveTemp || ds.havePower || ds.haveSm) devlog::process().sample(d->index, devlog::wallNow(), ds);
				drainKernelEventsForDevlog();
				snapshotRas(d, now);
				// Ramp-window bookkeeping from THIS sample's instantaneous
				// readings only: a read that failed on this tick contributes
				// nothing rather than replaying a stale value.
				if (duty != nullptr && d->dutyRampWindowUntil > 0 && now <= d->dutyRampWindowUntil) {
					if (d->lastClockOk) {
						d->dutyRampClockSeen = true;
						d->dutyRampWorstClockPct = std::min(d->dutyRampWorstClockPct, d->lastClockPct);
					}
					if (d->lastPowerOk) {
						d->dutyRampPowerSeen = true;
						d->dutyRampPeakPowerW = std::max(d->dutyRampPeakPowerW, d->lastPowerW);
					}
				}
			}
		}
		if (!anyActive) break;
		sleepMillis(kPollMillis);
	}

	for (DeviceCtx *d : active) {
		d->rasEnd = d->card.found ? amdhealth::ReadRas(d->card.device) : amdhealth::RasCounts{};
		d->rasBlocksEnd = d->card.found ? amdras::ReadCard(d->card.device) : amdras::CardRas{};
		// The last rises, so the event stream ends where the window does.
		d->rasLastSnapshotAt = -kRasSnapshotS;
		snapshotRas(d, nowSeconds());
	}
}

// ── the engine ──────────────────────────────────────────────────────────────

// run drives the whole soak — across every device the pod was allocated — and
// returns the fold. `ok == false` means the marker is already printed and the
// caller returns the code unchanged; anything else means the caller may now
// judge the hardware from the folded fields.
//
// `duty` is additive and defaults to nullptr: thermal-soak-rocm and
// gpu-burn-rocm never pass one.
inline Measurement run(const Keys &k, const std::vector<devices::FoldRule> &foldRules,
                       long durationSeconds, int matrixNStart, const DutyCycle *duty = nullptr) {
	// One watch for the whole pod, not per device — see the Measurement
	// comment. Opened before anything else, for the same reason the NVIDIA
	// engine opens its own copy first: every hipMalloc/GEMM below takes real
	// time, and the window this soak reports faults over should start as
	// close to process start as this runner can make it.
	kmsg::Watch xidWatch;
	kmsg::Tally xidTally;

	Measurement m;
	// The previous clean segment's reference digest, carried by the operator.
	// Malformed is an Error, not a skipped check: a drift gate would otherwise
	// pass on a comparison that never ran.
	unsigned long long carriedDigest = 0;
	bool haveCarriedDigest = false;
	if (!devices::parseReferenceDigest(std::getenv("BURNIN_SOAK_REFERENCE_DIGEST"), &carriedDigest,
	                                   &haveCarriedDigest)) {
		m.error = "BURNIN_SOAK_REFERENCE_DIGEST is not a decimal integer below 2^52";
		return m;
	}
	m.xidAvailable = xidWatch.Available();
	m.xidUnavailableReason = xidWatch.Why();

	// This segment's operand seed, derived by the operator from the run and the
	// segment index. Unset is seed 0: the operands every earlier image used.
	unsigned int segmentSeed = 0;
	bool haveSegmentSeed = false;
	if (!devices::parseSegmentSeed(std::getenv("BURNIN_SOAK_SEGMENT_SEED"), &segmentSeed, &haveSegmentSeed)) {
		m.error = "BURNIN_SOAK_SEGMENT_SEED is not a decimal integer below 2^32";
		return m;
	}

	// ── the load ramp (#761) ────────────────────────────────────────────────
	// Malformed is an Error rather than "no ramp": a node that silently steps
	// to full load is exactly what the request was made to prevent.
	{
		std::string rampErr;
		if (!loadramp::parse(std::getenv("BURNIN_LOAD_RAMP_SECONDS"), std::getenv("BURNIN_LOAD_RAMP_STEPS"),
		                     &loadRamp, &rampErr)) {
			m.error = rampErr;
			return m;
		}
	}

	int visible = 0;
	const hipError_t countErr = hipGetDeviceCount(&visible);
	if (countErr != hipSuccess && countErr != hipErrorNoDevice) {
		m.error = std::string("hipGetDeviceCount: ") + hipGetErrorString(countErr);
		return m;
	}
	if (countErr == hipErrorNoDevice) visible = 0;

	const devices::Budget budget =
	    devices::parseBudget(std::getenv("BURNIN_RESOURCE_LIMITS"), devices::amdResources());
	const devices::Plan plan = devices::planIteration(visible, budget, devices::parseExpected(std::getenv(devices::kExpectedEnv)));
	if (plan.outcome == devices::Plan::Fail) {
		m.fail = true;
		m.error = plan.message;
		return m;
	}
	if (plan.outcome == devices::Plan::Skip) {
		m.skip = true;
		m.error = plan.message;
		return m;
	}
	if (plan.outcome == devices::Plan::Error) {
		m.error = plan.message;
		return m;
	}
	const int planCount = plan.count;

	const char *concEnv = std::getenv("BURNIN_DEVICE_CONCURRENCY");
	const devices::ConcurrencyChoice conc =
	    devices::resolveConcurrency(concEnv, devices::Concurrency::All);
	if (!conc.recognised) {
		warn(std::string("BURNIN_DEVICE_CONCURRENCY=\"") + concEnv +
		     "\" is neither \"all\" nor \"sequential\"; using this kind's default (all)");
	}
	// Sequential concurrency never ramps two devices at once, so it cannot see
	// the board-wide transient (a PSU sagging as SEVERAL parts ramp together)
	// power-swing exists for. Said, not refused: each device is still measured.
	if (duty != nullptr && conc.recognised && conc.mode == devices::Concurrency::Sequential) {
		warn("BURNIN_DEVICE_CONCURRENCY=sequential duty-cycles each device on its own schedule, "
		     "one at a time - no two devices ever ramp together, so this run cannot observe a "
		     "board-wide power-delivery transient. Use the default (all) for that.");
	}
	// A group start barrier aligns ONE start per node. Sequential concurrency
	// starts each device at its own time, so only the first would be in step
	// with the rack and the result would claim a rack-wide step that never
	// happened.
	if (duty != nullptr && duty->startGate && conc.mode == devices::Concurrency::Sequential) {
		m.error = "BURNIN_DEVICE_CONCURRENCY=sequential cannot step a Group-scope rack: each device would "
		          "start on its own time, out of step with the other ranks; use the default (all)";
		return m;
	}
	const long windowS = devices::deviceWindowSeconds(durationSeconds, planCount, conc.mode);
	if (loadRamp.active() && loadRamp.seconds > static_cast<double>(windowS) / 2.0) {
		loadRamp.seconds = static_cast<double>(windowS) / 2.0;
		warn("BURNIN_LOAD_RAMP_SECONDS shortened to half of the " + std::to_string(windowS) +
		     "s device window; the window must mostly be measured at full load");
	}
	if (loadRamp.active()) {
		std::printf("load_ramp_s=%.0f\n", loadRamp.seconds);
		std::printf("load_ramp_steps=%ld\n", loadRamp.steps);
	}

	long sampleIntervalMs = 250;  // fixed; this engine has no env override today

	// #649: 0 (the default) is the soak's historical single operand set.
	const vram::FractionChoice memFrac = vram::parseFraction(
	    "BURNIN_SOAK_MEMORY_FRACTION", std::getenv("BURNIN_SOAK_MEMORY_FRACTION"), 0.0, /*zeroMeansOff=*/true);
	if (!memFrac.ok) {
		m.error = memFrac.message;
		return m;
	}
	if (!memFrac.message.empty()) warn(memFrac.message);
	std::printf("soak_memory_fraction=%.2f\n", memFrac.value);

	std::vector<DeviceCtx> ctxs(planCount);
	for (int i = 0; i < planCount; ++i) {
		ctxs[i].index = i;
		setupDevice(&ctxs[i], matrixNStart, memFrac.value, segmentSeed);
	}

	// The group start barrier: every device is set up and idle, nothing has
	// been loaded. A node with no device left to load does not join, so the
	// other ranks time out with an Error rather than report a rack step this
	// node took no part in.
	if (duty != nullptr && duty->startGate) {
		bool anyActive = false;
		for (const auto &d : ctxs) anyActive = anyActive || d.active;
		if (anyActive) {
			const std::string gateErr = duty->startGate();
			if (!gateErr.empty()) {
				m.error = gateErr;
				return m;
			}
		}
	}

	const double runStart = nowSeconds();
	// A kernel that never completes would otherwise hold the soak to its
	// deadline while the poll loop kept sampling (hang_watch.h).
	hangwatch::Guard hangGuard(k.markerPrefix, kExitError);

	if (conc.mode == devices::Concurrency::All) {
		std::vector<DeviceCtx *> active;
		for (auto &d : ctxs) {
			if (!d.active) continue;
			d.started = nowSeconds();
			d.deadline = d.started + windowS;
			d.rampPhase = loadramp::phaseFor(static_cast<int>(active.size()), planCount);
			// Every device starts ON; its first flip is one on-phase out.
			if (duty != nullptr) d.dutyPhaseUntil = d.started + duty->onSeconds;
			active.push_back(&d);
		}
		if (!active.empty()) runActiveDevices(active, sampleIntervalMs, duty);
	} else {
		const DeviceCtx *faulted = nullptr;
		for (auto &d : ctxs) {
			if (!d.active) continue;
			if (faulted != nullptr) {
				// Stopped at the first fault: never started, so not measured.
				d.active = false;
				d.exitCode = kExitError;
				d.detail = "not run: the soak stopped at a fault on device " + std::to_string(faulted->index);
				continue;
			}
			std::vector<DeviceCtx *> one = {&d};
			d.started = nowSeconds();
			d.deadline = d.started + windowS;
			if (duty != nullptr) d.dutyPhaseUntil = d.started + duty->onSeconds;
			runActiveDevices(one, sampleIntervalMs, duty);
			if (d.exitCode == kExitFail) faulted = &d;
		}
	}

	const double finished = nowSeconds();
	xidWatch.Collect([&](const kmsg::Record &r) { xidTally.ObserveAmdgpu(r); });
	m.xidAvailable = xidWatch.Available();
	m.xidDropped = xidWatch.Dropped();
	m.xidUnavailableReason = xidWatch.Why();
	m.xidCount = xidTally.xidCount;
	{
		std::vector<DeviceCtx *> scope;
		for (auto &d : ctxs) scope.push_back(&d);
		const std::vector<std::string> under = pciAddressesOf(scope);
		m.xidFatalOnTest = xidTally.FatalOn(under);
		m.xidFatalElsewhere = xidTally.FatalElsewhere(under);
		m.xidFatalLabel = xidTally.FatalLabel();
	}
	m.kmsgEvidence = kmsg::EvidenceLines(xidTally, xidWatch);

	std::vector<DeviceCtx *> allPtrs;
	for (auto &d : ctxs) allPtrs.push_back(&d);
	report(k, allPtrs, foldRules, finished - runStart, visible, conc.mode, xidWatch, xidTally, duty);
	// Always printed: 0 is a positive fact, every device was polled to the
	// end of its window or to the fault that ended the soak.
	{
		int lost = 0;
		for (auto &d : ctxs) lost += d.lost ? 1 : 0;
		std::printf("device_lost=%d\n", lost);
	}

	// Only when EVERY planned device produced a digest: a node digest over a
	// subset would differ from the last segment's for a reason that is not the
	// part's arithmetic.
	{
		std::vector<unsigned long long> digests;
		std::vector<devices::DeviceDigest> perDevice;
		for (const auto &d : ctxs) {
			if (d.referenceKnown) {
				digests.push_back(d.referenceDigest);
				perDevice.push_back({d.index, d.referenceDigest});
			}
		}
		if (!digests.empty() && digests.size() == ctxs.size()) {
			devices::printReferenceDigest(stdout, devices::combineReferenceDigests(digests),
			                              segmentSeed, haveCarriedDigest, carriedDigest);
			devices::printDeviceReferenceDigests(stdout, perDevice);
		}
	}

	std::vector<devices::DeviceReport> finalReports;
	for (auto &d : ctxs) {
		if (d.iterations == 0 && d.exitCode != kExitPass) continue;
		finalReports.push_back(buildDeviceReport(d, k, duty));
		if (d.tempN == 0) m.tempUnread += (m.tempUnread.empty() ? "" : ",") + std::to_string(d.index);
		if (d.sclkN == 0) m.clockUnread += (m.clockUnread.empty() ? "" : ",") + std::to_string(d.index);
	}
	const devices::Folded finalFold =
	    devices::fold(finalReports, foldRules, foldRules.empty() ? nullptr : foldRules.front().key);
	fillMeasurementFromFold(&m, finalFold);
	{
		const NodeHealth health = foldNodeHealth(allPtrs);
		m.eccKnown = health.ecc == amdhealth::State::Value;
		m.eccErrors = health.eccErrors;
		m.rasFail = amdras::Judge(foldRasBlocks(allPtrs), &m.rasReason);
	}
	m.elapsedSeconds = finished - runStart;
	if (!ctxs.empty()) m.iterations = ctxs.front().iterations;

	std::vector<int> codes;
	for (auto &d : ctxs) codes.push_back(d.exitCode);
	const int combined = devices::combineExitCodes(codes);

	for (auto &d : ctxs) releaseDevice(&d);

	if (combined == kExitFail) {
		std::string reasons;
		for (auto &d : ctxs) {
			if (d.exitCode == kExitFail && !d.detail.empty()) {
				if (!reasons.empty()) reasons += "; ";
				reasons += "device " + std::to_string(d.index) + ": " + d.detail;
			}
		}
		m.fault = true;
		m.error = reasons.empty() ? "a device faulted during the soak" : reasons;
		return m;
	}
	if (combined == kExitError) {
		std::string reasons;
		for (auto &d : ctxs) {
			if (d.exitCode == kExitError && !d.detail.empty()) {
				if (!reasons.empty()) reasons += "; ";
				reasons += "device " + std::to_string(d.index) + ": " + d.detail;
			}
		}
		m.error = reasons.empty() ? "no device could be measured" : reasons;
		return m;
	}
	if (finalReports.empty()) {
		m.error = "the soak completed no iterations on any device; nothing was measured";
		return m;
	}
	m.ok = true;
	return m;
}

}  // namespace soak
