// vram_pattern_rocm.cc — the "vram-pattern" TestKind on AMD accelerators,
// selected per node through spec.runner.imagesByVendor ({vendor: amd}).
//
// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.
//
// The ROCm sibling of runners/vram-pattern/vram_pattern.cu (#649), and the
// same test: size a working set from what the device reports FREE at start
// (hipMemGetInfo) less the reserve in vram_budget.h, write every pattern in
// vram_pattern.h over all of it, and read every word back on the device.
//
// vram_pattern.h and vram_budget.h are BYTE-IDENTICAL to the NVIDIA runner's
// copies — runners/sharedsource_test.go refuses drift, and
// TestVramPatternHeadersAreSharedWithTheROCmSibling refuses the sharing
// quietly ending. So the patterns, the fault keys, the range accounting and
// the coverage arithmetic are one implementation on both vendors, and the
// unit tests beside the NVIDIA runner cover both. Only the three kernels'
// launch syntax and the device API differ, and those are the lines below.
//
// See runners/vram-pattern/vram_pattern.cu and its README for what a pass
// claims and the exit codes; they are identical here, with these AMD notes:
//
//   - An APU (gfx1151 and kin) reports `integrated`: its memory is host RAM
//     and it is a declared skip, checked BEFORE the gfx-offload refusal so a
//     part this image was never meant to test is not reported as an error.
//   - hipErrorECCNotCorrectable during a pass is a Fail, as
//     cudaErrorECCUncorrectable is on NVIDIA. It is not the only ECC signal:
//     amd_ras.h reads the amdgpu RAS counters per block around the whole run
//     (#953), and the kernel log is watched over the device windows through
//     the soak family's kmsg/kmsg_watch.h, so an uncorrectable error the HIP
//     call never surfaced still fails the run. The watch prints the NVIDIA
//     sibling's keys (xid_source, xid_count, xid_fatal_count, ...): one kind,
//     one vocabulary. A fatal amdgpu line on a device under test is a Fail; a
//     watch that could not open /dev/kmsg says xid_source=none and omits the
//     counts, so a gate on them fails closed.
//   - #564: a part this image carries no device code for is refused before
//     any launch (gfx_offload.h); HIP has no JIT fallback.
//
// UNVERIFIED: not yet compiled with hipcc or run on AMD hardware.

#include <hip/hip_runtime.h>

#include <algorithm>
#include <cerrno>
#include <cstdint>
#include <cstdio>
#include <cstdlib>
#include <ctime>
#include <functional>
#include <string>
#include <thread>
#include <vector>

#include "amd_ras.h"
#include "device_fold.h"
#include "gfx_offload.h"
#include "kmsg/kmsg_watch.h"
#include "vram_budget.h"
#include "vram_pattern.h"

namespace {

namespace devices = burnin::devices;
namespace kmsg = burnin::kmsg;
namespace vram = burnin::vram;
namespace vp = burnin::vrampattern;

constexpr int kExitPass = 0;
constexpr int kExitFail = 1;
constexpr int kExitSkip = 2;
constexpr int kExitError = 3;

constexpr long kDefaultDurationSeconds = 300;
constexpr long kDefaultRetentionSeconds = 30;
constexpr long kDefaultSeed = 0x5EED;
constexpr double kDefaultFraction = 0.90;
constexpr int kMaxRangeLines = 32;

// ── device code (identical in shape to the NVIDIA runner's) ─────────────────

__global__ void fillKernel(std::uint32_t *p, std::uint64_t words, std::uint64_t base, vp::Pattern pat,
                           std::uint32_t param) {
	const std::uint64_t stride = static_cast<std::uint64_t>(gridDim.x) * blockDim.x;
	for (std::uint64_t i = static_cast<std::uint64_t>(blockIdx.x) * blockDim.x + threadIdx.x; i < words;
	     i += stride) {
		p[i] = vp::expectedWord(pat, param, base + i);
	}
}

__global__ void verifyKernel(const std::uint32_t *p, std::uint64_t words, std::uint64_t base, vp::Pattern pat,
                             std::uint32_t param, unsigned long long *c) {
	const std::uint64_t stride = static_cast<std::uint64_t>(gridDim.x) * blockDim.x;
	for (std::uint64_t i = static_cast<std::uint64_t>(blockIdx.x) * blockDim.x + threadIdx.x; i < words;
	     i += stride) {
		const std::uint32_t diff = p[i] ^ vp::expectedWord(pat, param, base + i);
		if (diff != 0) {
			atomicAdd(&c[vp::kSlotMiscompares], 1ULL);
			atomicAdd(&c[vp::kSlotBitFlips], static_cast<unsigned long long>(__popc(diff)));
			atomicMin(&c[vp::kSlotFirstFault], static_cast<unsigned long long>(vp::packFault(i, diff)));
		}
	}
}

__global__ void injectKernel(std::uint32_t *p, std::uint64_t words, long count) {
	const long stride = static_cast<long>(gridDim.x) * blockDim.x;
	for (long i = static_cast<long>(blockIdx.x) * blockDim.x + threadIdx.x; i < count; i += stride) {
		p[(words / static_cast<std::uint64_t>(count)) * static_cast<std::uint64_t>(i)] ^= 1u;
	}
}

// ── host side ───────────────────────────────────────────────────────────────

double nowSeconds() {
	timespec ts{};
	clock_gettime(CLOCK_MONOTONIC, &ts);
	return static_cast<double>(ts.tv_sec) + static_cast<double>(ts.tv_nsec) * 1e-9;
}

void sleepSeconds(long s) {
	timespec ts{s, 0};
	while (nanosleep(&ts, &ts) != 0 && errno == EINTR) {
	}
}

bool envLong(const char *name, long dflt, long *out, std::string *err) {
	const char *v = std::getenv(name);
	*out = dflt;
	if (v == nullptr || *v == '\0') return true;
	char *end = nullptr;
	const long n = std::strtol(v, &end, 0);
	if (end == v || *end != '\0' || n < 0) {
		*err = std::string(name) + "=\"" + v + "\" is not a non-negative integer";
		return false;
	}
	*out = n;
	return true;
}

struct Config {
	double fraction = kDefaultFraction;
	long retentionSeconds = kDefaultRetentionSeconds;
	std::uint32_t seed = kDefaultSeed;
	long injectFaults = 0;
};

struct DeviceResult {
	int index = 0;
	int exitCode = kExitError;
	std::string reason;
	bool measured = false;

	std::string name, busId, gfxTarget;
	bool identityRead = false;

	std::uint64_t totalBytes = 0, freeBytes = 0, budgetBytes = 0, testedBytes = 0;
	long rounds = 0;
	std::vector<vp::RangeTally> ranges;
	vp::Summary summary;
};

// runDevice mirrors the NVIDIA runner's function of the same name line for
// line; see its comments for the reasoning of each step.
void runDevice(int index, const Config &cfg, long windowSeconds, DeviceResult *r) {
	r->index = index;
	auto error = [&](const std::string &why) {
		r->exitCode = kExitError;
		r->reason = why;
	};

	hipDeviceProp_t props{};
	if (hipSetDevice(index) != hipSuccess || hipGetDeviceProperties(&props, index) != hipSuccess) {
		return error("could not read HIP device properties");
	}
	r->name = props.name;
	r->gfxTarget = props.gcnArchName;
	char bus[32];
	std::snprintf(bus, sizeof(bus), "%04x:%02x:%02x.0", props.pciDomainID, props.pciBusID, props.pciDeviceID);
	r->busId = bus;
	r->identityRead = true;

	if (props.integrated) {
		r->exitCode = kExitSkip;
		r->reason = "integrated accelerator (APU): its memory is host RAM, which memory-stress and memory-retention test";
		return;
	}
	if (const std::string why = gfxoffload::refusal(gfxoffload::kBuiltTargets, props.gcnArchName); !why.empty()) {
		return error(why + "; hardware unjudged");
	}

	hipError_t e = hipFree(nullptr);  // create the context before asking what is free
	if (e != hipSuccess) return error(std::string("context creation failed: ") + hipGetErrorString(e));
	std::size_t freeB = 0, totalB = 0;
	if ((e = hipMemGetInfo(&freeB, &totalB)) != hipSuccess) {
		return error(std::string("hipMemGetInfo failed: ") + hipGetErrorString(e));
	}
	r->freeBytes = freeB;
	r->totalBytes = totalB;
	r->budgetBytes = vram::budgetBytes(freeB, cfg.fraction);
	if (r->budgetBytes == 0) {
		return error("the device reports " + std::to_string(freeB >> 20) + " MiB free, no more than the " +
		             std::to_string(vram::kHeadroomBytes >> 20) + " MiB reserve; nothing can be tested");
	}

	std::vector<std::uint32_t *> ptrs;
	std::uint64_t offset = 0;
	for (std::uint64_t len : vp::rangeSizes(r->budgetBytes)) {
		std::uint32_t *p = nullptr;
		if (hipMalloc(&p, len) != hipSuccess) {
			(void)hipGetLastError();
			std::fprintf(stderr, "# vram-pattern device %d: allocation stopped at %llu of %llu planned bytes\n", index,
			             static_cast<unsigned long long>(offset), static_cast<unsigned long long>(r->budgetBytes));
			break;
		}
		ptrs.push_back(p);
		vp::RangeTally t;
		t.offsetBytes = offset;
		t.lengthBytes = len;
		r->ranges.push_back(t);
		offset += len;
	}
	r->testedBytes = offset;

	unsigned long long *dCounters = nullptr;
	hipStream_t stream = nullptr;
	auto release = [&]() {
		for (auto *p : ptrs) (void)hipFree(p);
		if (dCounters != nullptr) (void)hipFree(dCounters);
		if (stream != nullptr) (void)hipStreamDestroy(stream);
	};
	if (ptrs.empty()) {
		release();
		return error("could not allocate any of the planned working set");
	}
	const std::size_t nRanges = ptrs.size();
	if (hipMalloc(&dCounters, nRanges * vp::kSlots * sizeof(unsigned long long)) != hipSuccess ||
	    hipStreamCreate(&stream) != hipSuccess) {
		release();
		return error("could not allocate the counter block or create a stream");
	}
	std::vector<unsigned long long> host(nRanges * vp::kSlots);
	std::vector<unsigned long long> reset(nRanges * vp::kSlots);
	for (std::size_t i = 0; i < nRanges; ++i) reset[i * vp::kSlots + vp::kSlotFirstFault] = vp::kNoFault;

	const int blocks = std::min(65535, std::max(1, props.multiProcessorCount * 8));
	const double deadline = nowSeconds() + static_cast<double>(windowSeconds);

	auto hipFailed = [&](hipError_t err, const char *during) {
		release();
		if (err == hipErrorECCNotCorrectable) {
			r->exitCode = kExitFail;
			r->measured = true;
			r->reason = std::string("uncorrectable ECC error during ") + during;
		} else {
			error(std::string(during) + ": " + hipGetErrorString(err));
		}
	};

	for (long round = 0;; ++round) {
		const double roundStart = nowSeconds();
		const auto passes = vp::roundPasses(cfg.seed + static_cast<std::uint32_t>(round), cfg.retentionSeconds > 0);
		for (const vp::Pass &pass : passes) {
			const char *what = vp::patternName(pass.pattern);
			e = hipMemcpyAsync(dCounters, reset.data(), reset.size() * sizeof(unsigned long long),
			                   hipMemcpyHostToDevice, stream);
			std::uint64_t baseWord = 0;
			for (std::size_t i = 0; i < nRanges && e == hipSuccess; ++i) {
				const std::uint64_t words = r->ranges[i].lengthBytes / 4;
				hipLaunchKernelGGL(fillKernel, dim3(blocks), dim3(256), 0, stream, ptrs[i], words, baseWord,
				                   pass.pattern, pass.param);
				e = hipGetLastError();
				baseWord += words;
			}
			if (e == hipSuccess && round == 0 && pass.pattern == vp::Pattern::Random && cfg.injectFaults > 0) {
				const std::uint64_t words = r->ranges[0].lengthBytes / 4;
				const long n = static_cast<long>(std::min<std::uint64_t>(cfg.injectFaults, words));
				hipLaunchKernelGGL(injectKernel, dim3(256), dim3(256), 0, stream, ptrs[0], words, n);
				e = hipGetLastError();
			}
			if (e == hipSuccess) e = hipStreamSynchronize(stream);
			if (e != hipSuccess) return hipFailed(e, what);

			if (pass.pattern == vp::Pattern::Retention) sleepSeconds(cfg.retentionSeconds);

			baseWord = 0;
			for (std::size_t i = 0; i < nRanges && e == hipSuccess; ++i) {
				const std::uint64_t words = r->ranges[i].lengthBytes / 4;
				hipLaunchKernelGGL(verifyKernel, dim3(blocks), dim3(256), 0, stream, ptrs[i], words, baseWord,
				                   pass.pattern, pass.param, dCounters + i * vp::kSlots);
				e = hipGetLastError();
				baseWord += words;
			}
			if (e == hipSuccess) {
				e = hipMemcpyAsync(host.data(), dCounters, host.size() * sizeof(unsigned long long),
				                   hipMemcpyDeviceToHost, stream);
			}
			if (e == hipSuccess) e = hipStreamSynchronize(stream);
			if (e != hipSuccess) return hipFailed(e, what);

			for (std::size_t i = 0; i < nRanges; ++i) {
				std::uint64_t c[vp::kSlots];
				for (int s = 0; s < vp::kSlots; ++s) c[s] = host[i * vp::kSlots + s];
				vp::absorb(&r->ranges[i], c, pass);
			}
		}
		r->rounds = round + 1;
		r->measured = true;
		std::fprintf(stderr, "# vram-pattern device %d: round %ld over %.2f GB took %.1f s\n", index, r->rounds,
		             static_cast<double>(r->testedBytes) / 1e9, nowSeconds() - roundStart);
		if (nowSeconds() >= deadline) break;
	}

	release();
	r->summary = vp::summarize(r->ranges);
	if (r->summary.miscompares > 0) {
		r->exitCode = kExitFail;
		r->reason = std::to_string(r->summary.miscompares) + " word(s) read back wrong in " +
		            std::to_string(r->summary.faultyRanges) + " range(s)";
	} else {
		r->exitCode = kExitPass;
	}
}

devices::DeviceReport toReport(const DeviceResult &r) {
	devices::DeviceReport rep;
	rep.index = r.index;
	rep.busId = r.busId;
	rep.name = r.name;
	rep.computeCap = r.gfxTarget;
	rep.identityRead = r.identityRead;
	rep.values["vram_miscompares"] = static_cast<double>(r.summary.miscompares);
	rep.values["vram_bit_flips"] = static_cast<double>(r.summary.bitFlips);
	rep.values["vram_faulty_ranges"] = static_cast<double>(r.summary.faultyRanges);
	rep.values["vram_coverage_pct"] = vram::coveragePct(r.testedBytes, r.totalBytes);
	rep.values["vram_tested_gb"] = static_cast<double>(r.testedBytes) / 1e9;
	rep.values["vram_pattern_rounds"] = static_cast<double>(r.rounds);
	return rep;
}

// KernelLog is the kernel-log verdict over the device windows.
struct KernelLog {
	long fatalOnTest = 0;
	std::string fatalLabel;
};

// watchedDevices lists the PCI addresses of the devices this run drove. An
// EMPTY list means some address is unknown, which Tally reads as "count every
// fatal line": the fail-closed direction, as the ROCm soak's pciAddressesOf.
std::vector<std::string> watchedDevices(const std::vector<DeviceResult> &results) {
	std::vector<std::string> out;
	for (const auto &r : results) {
		if (!r.identityRead || r.busId.empty()) return {};
		out.push_back(r.busId);
	}
	return out;
}

// reportKernelLog drains the watch opened before the first device window and
// prints the NVIDIA sibling's Xid block (mem_health.h's xidKeys) with its
// discipline: a count only from a watch that saw the whole window, and the
// reason when it did not. amdgpu lines carry no Xid code, so there is never a
// last_xid_code here.
KernelLog reportKernelLog(kmsg::Watch *watch, kmsg::Tally *tally, const std::vector<DeviceResult> &results) {
	watch->Collect([&](const kmsg::Record &r) { tally->ObserveAmdgpu(r); });
	const bool clean = watch->Available() && !watch->Dropped();
	std::printf("xid_source=%s\n", watch->Available() ? "kmsg" : "none");
	std::printf("xid_windows_watched=%d\n", clean ? 1 : 0);
	if (clean) {
		std::printf("xid_count=%ld\n", tally->xidCount);
	} else if (watch->Available()) {
		std::printf("xid_log_dropped=1\n");
	} else if (!watch->Why().empty()) {
		std::printf("xid_source_detail=%s\n", devices::sanitizeValue(watch->Why()).c_str());
	}
	const std::vector<std::string> under = watchedDevices(results);
	KernelLog k;
	k.fatalOnTest = tally->FatalOn(under);
	const long elsewhere = tally->FatalElsewhere(under);
	k.fatalLabel = tally->FatalLabel();
	if (clean || k.fatalOnTest > 0 || elsewhere > 0) {
		std::printf("xid_fatal_count=%ld\n", k.fatalOnTest);
		std::printf("xid_fatal_other_devices=%ld\n", elsewhere);
		if (!k.fatalLabel.empty()) {
			std::printf("kernel_fatal_devices=%s\n", devices::sanitizeValue(k.fatalLabel).c_str());
		}
	}
	return k;
}

int wholeRun(const char *marker, int code, const std::string &why) {
	// The RAS deltas as evidence on every path; a no-op once the pass path
	// has already printed and judged them.
	amdras::process().Close(stdout, nullptr);
	std::printf("%s: %s\n", marker, burnin::devices::sanitizeValue(why).c_str());
	return code;
}

}  // namespace

int main() {
	amdras::process().Open();
	std::string err, warnings;
	auto warn = [&](const std::string &w) {
		if (!w.empty()) warnings += (warnings.empty() ? "" : "; ") + w;
	};
	Config cfg;
	long durationSeconds = 0, seed = 0;
	if (!envLong("BURNIN_DURATION_SECONDS", kDefaultDurationSeconds, &durationSeconds, &err) ||
	    !envLong("BURNIN_VRAM_RETENTION_S", kDefaultRetentionSeconds, &cfg.retentionSeconds, &err) ||
	    !envLong("BURNIN_VRAM_SEED", kDefaultSeed, &seed, &err) ||
	    !envLong("BURNIN_VRAM_INJECT_FAULTS", 0, &cfg.injectFaults, &err)) {
		return wholeRun("VRAM_PATTERN_ERROR", kExitError, err);
	}
	cfg.seed = static_cast<std::uint32_t>(seed);
	const vram::FractionChoice fr =
	    vram::parseFraction("BURNIN_VRAM_FRACTION", std::getenv("BURNIN_VRAM_FRACTION"), kDefaultFraction, false);
	if (!fr.ok) return wholeRun("VRAM_PATTERN_ERROR", kExitError, fr.message);
	warn(fr.message);
	cfg.fraction = fr.value;

	int visible = 0;
	const hipError_t countErr = hipGetDeviceCount(&visible);
	if (countErr != hipSuccess && countErr != hipErrorNoDevice) {
		return wholeRun("VRAM_PATTERN_ERROR", kExitError, std::string("hipGetDeviceCount: ") + hipGetErrorString(countErr));
	}
	if (countErr == hipErrorNoDevice) visible = 0;
	const devices::Budget budget = devices::parseBudget(std::getenv("BURNIN_RESOURCE_LIMITS"), devices::amdResources());
	const devices::Plan plan = devices::planIteration(visible, budget, devices::parseExpected(std::getenv(devices::kExpectedEnv)));
	if (plan.outcome == devices::Plan::Fail) return wholeRun("VRAM_PATTERN_FAIL", kExitFail, plan.message);
	if (plan.outcome == devices::Plan::Skip) return wholeRun("VRAM_PATTERN_SKIP", kExitSkip, plan.message);
	if (plan.outcome == devices::Plan::Error) return wholeRun("VRAM_PATTERN_ERROR", kExitError, plan.message);

	const char *concEnv = std::getenv("BURNIN_DEVICE_CONCURRENCY");
	const devices::ConcurrencyChoice conc = devices::resolveConcurrency(concEnv, devices::Concurrency::All);
	if (!conc.recognised) {
		warn(std::string("BURNIN_DEVICE_CONCURRENCY=\"") + concEnv + "\" is neither \"all\" nor \"sequential\"; using all");
	}
	const long windowS = devices::deviceWindowSeconds(durationSeconds, plan.count, conc.mode);
	if (cfg.retentionSeconds > windowS / 4) {
		if (cfg.retentionSeconds > 0) {
			warn("BURNIN_VRAM_RETENTION_S=" + std::to_string(cfg.retentionSeconds) + " reduced to " +
			     std::to_string(windowS / 4) + " (a quarter of the device window)");
		}
		cfg.retentionSeconds = windowS / 4;
	}
	if (cfg.injectFaults > 0) {
		warn("BURNIN_VRAM_INJECT_FAULTS=" + std::to_string(cfg.injectFaults) +
		     " corrupted the working set on purpose; this run is a self-test of the detector and is NOT a verdict "
		     "about this hardware");
	}

	std::printf("duration_requested_s=%ld\n", durationSeconds);
	std::printf("vram_fraction=%.2f\n", cfg.fraction);
	std::printf("vram_headroom_mib=%llu\n", static_cast<unsigned long long>(vram::kHeadroomBytes >> 20));
	std::printf("retention_s=%ld\n", cfg.retentionSeconds);
	std::printf("vram_seed=%u\n", cfg.seed);
	std::printf("faults_injected=%ld\n", cfg.injectFaults);
	if (!warnings.empty()) std::printf("config_warnings=%s\n", devices::sanitizeValue(warnings).c_str());

	// The kernel-log watch is positioned at the tail of /dev/kmsg here, just
	// before the first pattern, so only what the driver logs during the device
	// windows is attributed to them (kmsg/kmsg_watch.h).
	kmsg::Watch xidWatch;
	kmsg::Tally xidTally;

	std::vector<DeviceResult> results(plan.count);
	if (conc.mode == devices::Concurrency::All) {
		std::vector<std::thread> threads;
		for (int i = 0; i < plan.count; ++i) threads.emplace_back(runDevice, i, std::cref(cfg), windowS, &results[i]);
		for (auto &t : threads) t.join();
	} else {
		for (int i = 0; i < plan.count; ++i) runDevice(i, cfg, windowS, &results[i]);
	}

	for (const auto &r : results) {
		if (r.index != 0) continue;
		if (!r.name.empty()) std::printf("gpu_name=%s\n", devices::sanitizeValue(r.name).c_str());
		if (!r.gfxTarget.empty()) std::printf("gfx_target=%s\n", devices::sanitizeValue(r.gfxTarget).c_str());
	}

	std::vector<devices::DeviceReport> reports;
	for (const auto &r : results) {
		if (r.measured && r.rounds > 0) reports.push_back(toReport(r));
	}
	static const std::vector<devices::FoldRule> kDeviceFold = {
	    {"vram_miscompares", devices::Fold::Sum},
	    {"vram_bit_flips", devices::Fold::Sum},
	    {"vram_faulty_ranges", devices::Fold::Sum},
	    {"vram_coverage_pct", devices::Fold::Min},
	    {"vram_tested_gb", devices::Fold::Sum},
	    {"vram_pattern_rounds", devices::Fold::Min},
	};
	const devices::Folded folded = devices::fold(reports, kDeviceFold, "vram_coverage_pct");
	auto printFolded = [&](const char *key, const char *fmt) {
		if (auto it = folded.values.find(key); it != folded.values.end()) std::printf(fmt, key, it->second);
	};
	printFolded("vram_miscompares", "%s=%.0f\n");
	printFolded("vram_bit_flips", "%s=%.0f\n");
	printFolded("vram_faulty_ranges", "%s=%.0f\n");
	printFolded("vram_coverage_pct", "%s=%.2f\n");
	printFolded("vram_tested_gb", "%s=%.2f\n");
	printFolded("vram_pattern_rounds", "%s=%.0f\n");

	for (const auto &r : results) {
		if (!r.summary.haveFirst) continue;
		std::printf("vram_first_fault_device=%d\n", r.index);
		std::printf("vram_first_fault_offset=0x%llx\n", static_cast<unsigned long long>(r.summary.firstOffsetBytes));
		std::printf("vram_first_fault_bit=%d\n", vp::lowestBit(r.summary.firstMask));
		std::printf("vram_first_fault_pattern=%s\n", devices::sanitizeValue(vp::patternName(r.summary.firstPattern)).c_str());
		break;
	}
	for (const auto &r : results) {
		int printed = 0;
		for (const auto &t : r.ranges) {
			if (t.miscompares == 0) continue;
			if (printed++ == kMaxRangeLines) {
				std::printf("# vram-pattern device %d: further faulty ranges not listed\n", r.index);
				break;
			}
			std::printf("%s\n", burnin::devices::sanitizeValue(vp::rangeLine(r.index, t)).c_str());
		}
	}

	devices::printFold(stdout, reports, visible, windowS, conc.mode, folded, /*spreads=*/{}, /*underMig=*/false);
	if (reports.size() > 1) std::fputs(devices::renderPerDeviceArtifact(reports).c_str(), stdout);
	const KernelLog klog = reportKernelLog(&xidWatch, &xidTally, results);

	std::vector<int> codes;
	for (const auto &r : results) codes.push_back(r.exitCode);
	// A fatal amdgpu kernel-log line on a device under test during the window is
	// a measured fact about the hardware: it fails the node even when every
	// pattern read back clean, and outranks an Error, as on NVIDIA.
	std::string klogFail;
	if (klog.fatalOnTest > 0) {
		klogFail = std::to_string(klog.fatalOnTest) +
		           " fatal kernel-log event(s) on the devices under test during the window (" + klog.fatalLabel + ")";
		codes.push_back(kExitFail);
	}
	// An integrated device beside measured ones is set aside, not allowed to turn
	// the board into a Skip: the measured devices are judged, and the set-aside
	// ones are counted and named (device_fold.h, combineDeviceOutcomes).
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
		if (std::string why; amdras::process().Close(stdout, &why)) return wholeRun("VRAM_PATTERN_FAIL", kExitFail, why);
		std::printf("VRAM_PATTERN_PASS\n");
		return kExitPass;
	}
	std::string reasons;
	for (const auto &r : results) {
		if (r.exitCode == combined && !r.reason.empty()) {
			reasons += (reasons.empty() ? "" : "; ") + ("device " + std::to_string(r.index) + ": " + r.reason);
		}
	}
	if (combined == kExitFail && !klogFail.empty()) reasons += (reasons.empty() ? "" : "; ") + klogFail;
	if (reasons.empty()) reasons = "no device could be measured";
	const char *marker = combined == kExitFail   ? "VRAM_PATTERN_FAIL"
	                     : combined == kExitSkip ? "VRAM_PATTERN_SKIP"
	                                             : "VRAM_PATTERN_ERROR";
	return wholeRun(marker, combined, reasons);
}
