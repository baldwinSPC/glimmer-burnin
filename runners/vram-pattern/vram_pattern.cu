// vram_pattern.cu — the runner for the "vram-pattern" TestKind: write known
// patterns over (nearly) all of each accelerator's free memory and read every
// word back, on the device.
//
// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.
//
// WHY THIS KIND EXISTS (#649). The soak touches about 1 GiB of device memory by
// default and 16 GiB at most — about 1% of a 96 GB part — and no other kind
// writes to the rest. A weak cell, a stuck bit or an aliased address line in
// the other 99% passes every test this project ships. This runner sizes its
// working set from what the device says is FREE at start (cudaMemGetInfo),
// minus the reserve in vram_budget.h, and runs every pattern in vram_pattern.h
// over all of it.
//
// What a PASS claims: every 32-bit word of the working set read back exactly
// what was written, under every pattern of every completed round, on every
// device the pod was allocated; and the working set covered vramCoveragePct of
// each device's total memory (the worst device is reported).
//
// What it does NOT claim: anything about memory ECC corrected silently. With
// ECC on, a single-bit error is fixed before this runner ever reads it, so a
// clean run here and a non-zero corrected-ECC count elsewhere are not in
// conflict; the soak kinds report eccErrors for that. An UNCORRECTABLE ECC
// error surfaces here as a CUDA error and is a Fail, because it was measured.
//
// Exit codes: 0 every device clean; 1 a miscompare or an uncorrectable ECC
// error on any device (a hardware verdict); 2 nothing to measure, declared
// with VRAM_PATTERN_SKIP (no device, or an integrated part whose "device
// memory" is host RAM); 3 the measurement could not be taken.
//
// The device code is the three small kernels below, each a grid-stride loop
// around a function from vram_pattern.h. Everything that decides what a fault
// is, where it was and what the report says lives in that CUDA-free header and
// is unit-tested without a GPU.

#include <cuda_runtime.h>

#include <algorithm>
#include <atomic>
#include <cerrno>
#include <csignal>
#include <cstdint>
#include <cstdio>
#include <cstdlib>
#include <ctime>
#include <functional>
#include <string>
#include <thread>
#include <vector>

#include "device_fold.h"
#include "mem_health.h"
#include "vram_budget.h"
#include "vram_pattern.h"

namespace {

namespace devices = burnin::devices;
namespace vram = burnin::vram;
namespace vp = burnin::vrampattern;
namespace memhealth = burnin::memhealth;

constexpr int kExitPass = 0;
constexpr int kExitFail = 1;
constexpr int kExitSkip = 2;
constexpr int kExitError = 3;

constexpr long kDefaultDurationSeconds = 300;
constexpr long kDefaultRetentionSeconds = 30;
constexpr long kDefaultSeed = 0x5EED;
constexpr double kDefaultFraction = 0.90;
// A faulty part can fault in every range; the report names at most this many
// per device, and the totals still count every one.
constexpr int kMaxRangeLines = 32;

// ── device code ────────────────────────────────────────────────────────────

__global__ void fillKernel(std::uint32_t *p, std::uint64_t words, std::uint64_t base, vp::Pattern pat,
                           std::uint32_t param) {
  const std::uint64_t stride = static_cast<std::uint64_t>(gridDim.x) * blockDim.x;
  for (std::uint64_t i = static_cast<std::uint64_t>(blockIdx.x) * blockDim.x + threadIdx.x; i < words; i += stride) {
    p[i] = vp::expectedWord(pat, param, base + i);
  }
}

// The atomics are on the rare path only: a healthy part takes no branch, and
// the kernel is one streaming read of the range.
__global__ void verifyKernel(const std::uint32_t *p, std::uint64_t words, std::uint64_t base, vp::Pattern pat,
                             std::uint32_t param, unsigned long long *c) {
  const std::uint64_t stride = static_cast<std::uint64_t>(gridDim.x) * blockDim.x;
  for (std::uint64_t i = static_cast<std::uint64_t>(blockIdx.x) * blockDim.x + threadIdx.x; i < words; i += stride) {
    const std::uint32_t diff = p[i] ^ vp::expectedWord(pat, param, base + i);
    if (diff != 0) {
      atomicAdd(&c[vp::kSlotMiscompares], 1ULL);
      atomicAdd(&c[vp::kSlotBitFlips], static_cast<unsigned long long>(__popc(diff)));
      atomicMin(&c[vp::kSlotFirstFault], static_cast<unsigned long long>(vp::packFault(i, diff)));
    }
  }
}

// injectKernel flips bit 0 of `count` evenly spaced words. It exists for the
// same reason the soak's does: a detector that has never fired is untested,
// and BURNIN_VRAM_INJECT_FAULTS=N on a known-good part must fail with exactly
// N miscompares. A run that injects says so on stdout and is not a verdict.
__global__ void injectKernel(std::uint32_t *p, std::uint64_t words, long count) {
  const long stride = static_cast<long>(gridDim.x) * blockDim.x;
  for (long i = static_cast<long>(blockIdx.x) * blockDim.x + threadIdx.x; i < count; i += stride) {
    p[(words / static_cast<std::uint64_t>(count)) * static_cast<std::uint64_t>(i)] ^= 1u;
  }
}

// ── host side ──────────────────────────────────────────────────────────────

double nowSeconds() {
  timespec ts{};
  clock_gettime(CLOCK_MONOTONIC, &ts);
  return static_cast<double>(ts.tv_sec) + static_cast<double>(ts.tv_nsec) * 1e-9;
}

// ── SIGTERM ─────────────────────────────────────────────────────────────────
//
// The kubelet's kill at activeDeadlineSeconds (and the CLI's at its timeout)
// is SIGTERM, then SIGKILL after the grace period. Without a handler the
// default action ended the process at once and every line the report would
// have printed went with it: the run left an empty stdout, nothing to say how
// many rounds had completed. Now SIGTERM only sets this flag; each device
// stops at the next pass boundary (or out of the retention pause), and main
// prints what was completed, then VRAM_PATTERN_ERROR naming the result
// incomplete. Exit 3, so pkg/runner.Parse keeps every key it printed out of
// the result's Metrics (they are Partial, which no gate reads): an
// interrupted run is never a verdict about the memory.
volatile std::sig_atomic_t gTerminated = 0;

extern "C" void onTerminate(int) { gTerminated = 1; }

bool terminated() { return gTerminated != 0; }

// sleepSeconds sleeps up to s seconds, in one-second slices so a SIGTERM
// during the retention pause ends it at once rather than after the pause.
void sleepSeconds(long s) {
  for (long left = s; left > 0 && !terminated(); --left) {
    timespec ts{1, 0};
    while (nanosleep(&ts, &ts) != 0 && errno == EINTR && !terminated()) {
    }
  }
}

// envLong is strict: a value that does not parse is a configuration error, not
// a default — guessing would run a different test than the one asked for.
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
  bool measured = false;  // at least one full round completed
  bool interrupted = false;  // SIGTERM stopped it before its deadline

  std::string name, busId, computeCap;
  bool identityRead = false;

  std::uint64_t totalBytes = 0, freeBytes = 0, budgetBytes = 0, testedBytes = 0;
  long rounds = 0;
  std::vector<vp::RangeTally> ranges;
  vp::Summary summary;
};

// runDevice runs whole rounds on one device until its deadline. The FIRST
// round always completes, whatever the deadline says: a round is what the
// coverage claim is about, and stopping halfway would leave patterns unwritten
// over memory the report then counts as tested. A round is seconds on HBM, and
// tens of seconds with the retention pause. A LATER round starts only when one
// more, at the last round's pace, ends by the deadline: starting one that
// cannot overran the window by up to a whole round, which on a large-HBM part
// (a 4-GPU GB300 tray with ~279 GB HBM per GPU, 40 s a round) was past the
// pod's fixed deadline grace, and the kill took the whole report with it.
// SIGTERM stops the device at the next pass boundary (see gTerminated).
void runDevice(int index, const Config &cfg, long windowSeconds, DeviceResult *r) {
  r->index = index;
  auto error = [&](const std::string &why) {
    r->exitCode = kExitError;
    r->reason = why;
  };

  cudaDeviceProp props{};
  if (cudaSetDevice(index) != cudaSuccess || cudaGetDeviceProperties(&props, index) != cudaSuccess) {
    return error("could not read CUDA device properties");
  }
  r->name = props.name;
  char cc[16];
  std::snprintf(cc, sizeof(cc), "%d.%d", props.major, props.minor);
  r->computeCap = cc;
  char bus[32] = {0};
  if (cudaDeviceGetPCIBusId(bus, sizeof(bus), index) == cudaSuccess) r->busId = bus;
  r->identityRead = !r->busId.empty();

  // An integrated part has no device memory of its own: cudaMemGetInfo reports
  // HOST RAM, and claiming 90% of it would test the host and starve the OS that
  // is running this pod. memory-stress and memory-retention are the kinds for
  // host RAM. Nothing to measure is a declared skip, not a pass.
  if (props.integrated) {
    r->exitCode = kExitSkip;
    r->reason = "integrated accelerator: its memory is host RAM, which memory-stress and memory-retention test";
    return;
  }

  // Create the context BEFORE asking what is free, so the context's own
  // footprint is not counted as memory this runner could have tested.
  cudaError_t e = cudaFree(nullptr);
  if (e != cudaSuccess) return error(std::string("context creation failed: ") + cudaGetErrorString(e));
  std::size_t freeB = 0, totalB = 0;
  if ((e = cudaMemGetInfo(&freeB, &totalB)) != cudaSuccess) {
    return error(std::string("cudaMemGetInfo failed: ") + cudaGetErrorString(e));
  }
  r->freeBytes = freeB;
  r->totalBytes = totalB;
  r->budgetBytes = vram::budgetBytes(freeB, cfg.fraction);
  if (r->budgetBytes == 0) {
    return error("the device reports " + std::to_string(freeB >> 20) + " MiB free, no more than the " +
                 std::to_string(vram::kHeadroomBytes >> 20) + " MiB reserve; nothing can be tested");
  }

  // One allocation per range. A range the allocator refuses ends the claim
  // there — the shortfall shows up in the coverage figure, which a gate then
  // judges, rather than being retried until something else on the device
  // fails instead.
  std::vector<std::uint32_t *> ptrs;
  std::uint64_t offset = 0;
  for (std::uint64_t len : vp::rangeSizes(r->budgetBytes)) {
    std::uint32_t *p = nullptr;
    if (cudaMalloc(&p, len) != cudaSuccess) {
      cudaGetLastError();  // clear the sticky-free allocation error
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
  cudaStream_t stream = nullptr;
  auto release = [&]() {
    for (auto *p : ptrs) cudaFree(p);
    cudaFree(dCounters);
    if (stream != nullptr) cudaStreamDestroy(stream);
  };
  if (ptrs.empty()) {
    release();
    return error("could not allocate any of the planned working set");
  }
  const std::size_t nRanges = ptrs.size();
  if (cudaMalloc(&dCounters, nRanges * vp::kSlots * sizeof(unsigned long long)) != cudaSuccess ||
      cudaStreamCreate(&stream) != cudaSuccess) {
    release();
    return error("could not allocate the counter block or create a stream");
  }
  std::vector<unsigned long long> host(nRanges * vp::kSlots);
  std::vector<unsigned long long> reset(nRanges * vp::kSlots);
  for (std::size_t i = 0; i < nRanges; ++i) reset[i * vp::kSlots + vp::kSlotFirstFault] = vp::kNoFault;

  const int blocks = std::min(65535, std::max(1, props.multiProcessorCount * 8));
  const double deadline = nowSeconds() + static_cast<double>(windowSeconds);

  // A CUDA error here is one of two things. An uncorrectable ECC error is a
  // measurement about this memory, so it is a Fail; anything else stopped the
  // measurement, so it is an Error.
  auto cudaFailed = [&](cudaError_t err, const char *during) {
    release();
    if (err == cudaErrorECCUncorrectable) {
      r->exitCode = kExitFail;
      r->measured = true;
      r->reason = std::string("uncorrectable ECC error during ") + during;
    } else {
      error(std::string(during) + ": " + cudaGetErrorString(err));
    }
  };

  for (long round = 0;; ++round) {
    const double roundStart = nowSeconds();
    const auto passes = vp::roundPasses(cfg.seed + static_cast<std::uint32_t>(round), cfg.retentionSeconds > 0);
    for (const vp::Pass &pass : passes) {
      if (terminated()) break;
      const char *what = vp::patternName(pass.pattern);
      e = cudaMemcpyAsync(dCounters, reset.data(), reset.size() * sizeof(unsigned long long), cudaMemcpyHostToDevice,
                          stream);
      std::uint64_t baseWord = 0;
      for (std::size_t i = 0; i < nRanges && e == cudaSuccess; ++i) {
        const std::uint64_t words = r->ranges[i].lengthBytes / 4;
        fillKernel<<<blocks, 256, 0, stream>>>(ptrs[i], words, baseWord, pass.pattern, pass.param);
        e = cudaGetLastError();
        baseWord += words;
      }
      if (e == cudaSuccess && round == 0 && pass.pattern == vp::Pattern::Random && cfg.injectFaults > 0) {
        const std::uint64_t words = r->ranges[0].lengthBytes / 4;
        const long n = static_cast<long>(std::min<std::uint64_t>(cfg.injectFaults, words));
        injectKernel<<<256, 256, 0, stream>>>(ptrs[0], words, n);
        e = cudaGetLastError();
      }
      if (e == cudaSuccess) e = cudaStreamSynchronize(stream);
      if (e != cudaSuccess) return cudaFailed(e, what);

      // The retention pause: the pattern sits untouched, on the device, with
      // no traffic at all, before it is read.
      if (pass.pattern == vp::Pattern::Retention) sleepSeconds(cfg.retentionSeconds);

      baseWord = 0;
      for (std::size_t i = 0; i < nRanges && e == cudaSuccess; ++i) {
        const std::uint64_t words = r->ranges[i].lengthBytes / 4;
        verifyKernel<<<blocks, 256, 0, stream>>>(ptrs[i], words, baseWord, pass.pattern, pass.param,
                                                 dCounters + i * vp::kSlots);
        e = cudaGetLastError();
        baseWord += words;
      }
      if (e == cudaSuccess) {
        e = cudaMemcpyAsync(host.data(), dCounters, host.size() * sizeof(unsigned long long), cudaMemcpyDeviceToHost,
                            stream);
      }
      if (e == cudaSuccess) e = cudaStreamSynchronize(stream);
      if (e != cudaSuccess) return cudaFailed(e, what);

      for (std::size_t i = 0; i < nRanges; ++i) {
        std::uint64_t c[vp::kSlots];
        for (int s = 0; s < vp::kSlots; ++s) c[s] = host[i * vp::kSlots + s];
        vp::absorb(&r->ranges[i], c, pass);
      }
    }
    if (terminated()) {
      // The round in flight is not counted: its patterns were not all
      // written and read. What its finished passes found is kept.
      r->interrupted = true;
      break;
    }
    r->rounds = round + 1;
    r->measured = true;
    const double now = nowSeconds();
    const double took = now - roundStart;
    std::fprintf(stderr, "# vram-pattern device %d: round %ld over %.2f GB took %.1f s\n", index, r->rounds,
                 static_cast<double>(r->testedBytes) / 1e9, took);
    if (!vp::anotherRoundFits(now, took, deadline)) break;
  }

  release();
  r->summary = vp::summarize(r->ranges);
  if (r->interrupted) {
    r->exitCode = kExitError;
    r->reason = "interrupted by SIGTERM after " + std::to_string(r->rounds) +
                " complete round(s); the result is incomplete";
  } else if (r->summary.miscompares > 0) {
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
  rep.computeCap = r.computeCap;
  rep.identityRead = r.identityRead;
  rep.values["vram_miscompares"] = static_cast<double>(r.summary.miscompares);
  rep.values["vram_bit_flips"] = static_cast<double>(r.summary.bitFlips);
  rep.values["vram_faulty_ranges"] = static_cast<double>(r.summary.faultyRanges);
  rep.values["vram_coverage_pct"] = vram::coveragePct(r.testedBytes, r.totalBytes);
  rep.values["vram_tested_gb"] = static_cast<double>(r.testedBytes) / 1e9;
  rep.values["vram_pattern_rounds"] = static_cast<double>(r.rounds);
  return rep;
}

int wholeRun(const char *marker, int code, const std::string &why) {
  std::printf("%s: %s\n", marker, burnin::devices::sanitizeValue(why).c_str());
  return code;
}

}  // namespace

int main() {
  // Line-buffered, so what was printed survives a SIGKILL: a pipe is otherwise
  // fully buffered, and the header lines below sat in the buffer until exit.
  std::setvbuf(stdout, nullptr, _IOLBF, 0);
  struct sigaction sa {};
  sa.sa_handler = onTerminate;
  sigemptyset(&sa.sa_mask);
  sigaction(SIGTERM, &sa, nullptr);

  // ── configuration ─────────────────────────────────────────────────────────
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

  // ── how many devices, and how ────────────────────────────────────────────
  int visible = 0;
  const cudaError_t countErr = cudaGetDeviceCount(&visible);
  if (countErr != cudaSuccess && countErr != cudaErrorNoDevice) {
    return wholeRun("VRAM_PATTERN_ERROR", kExitError, std::string("cudaGetDeviceCount: ") + cudaGetErrorString(countErr));
  }
  if (countErr == cudaErrorNoDevice) visible = 0;
  const devices::Budget budget =
      devices::parseBudget(std::getenv("BURNIN_RESOURCE_LIMITS"), devices::nvidiaResources());
  const devices::Plan plan = devices::planIteration(visible, budget, devices::parseExpected(std::getenv(devices::kExpectedEnv)));
  if (plan.outcome == devices::Plan::Fail) return wholeRun("VRAM_PATTERN_FAIL", kExitFail, plan.message);
  if (plan.outcome == devices::Plan::Skip) return wholeRun("VRAM_PATTERN_SKIP", kExitSkip, plan.message);
  if (plan.outcome == devices::Plan::Error) return wholeRun("VRAM_PATTERN_ERROR", kExitError, plan.message);

  // Concurrent by default: every device's memory is independent, the board
  // finishes in one device's time, and a memory test that heats one part at a
  // time is a gentler test than the fleet's real workload.
  const char *concEnv = std::getenv("BURNIN_DEVICE_CONCURRENCY");
  const devices::ConcurrencyChoice conc = devices::resolveConcurrency(concEnv, devices::Concurrency::All);
  if (!conc.recognised) {
    warn(std::string("BURNIN_DEVICE_CONCURRENCY=\"") + concEnv + "\" is neither \"all\" nor \"sequential\"; using all");
  }
  const long windowS = devices::deviceWindowSeconds(durationSeconds, plan.count, conc.mode);
  // The pause is part of the window, so it may not eat it: at most a quarter.
  if (cfg.retentionSeconds > windowS / 4) {
    if (cfg.retentionSeconds > 0) {
      warn("BURNIN_VRAM_RETENTION_S=" + std::to_string(cfg.retentionSeconds) + " reduced to " +
           std::to_string(windowS / 4) + " (a quarter of the device window)");
    }
    cfg.retentionSeconds = windowS / 4;
  }
  if (cfg.injectFaults > 0) {
    warn("BURNIN_VRAM_INJECT_FAULTS=" + std::to_string(cfg.injectFaults) +
         " corrupted the working set on purpose; this run is a self-test of the detector and is NOT a verdict about "
         "this hardware");
  }

  std::printf("duration_requested_s=%ld\n", durationSeconds);
  std::printf("vram_fraction=%.2f\n", cfg.fraction);
  std::printf("vram_headroom_mib=%llu\n", static_cast<unsigned long long>(vram::kHeadroomBytes >> 20));
  std::printf("retention_s=%ld\n", cfg.retentionSeconds);
  std::printf("vram_seed=%u\n", cfg.seed);
  std::printf("faults_injected=%ld\n", cfg.injectFaults);
  if (!warnings.empty()) std::printf("config_warnings=%s\n", devices::sanitizeValue(warnings).c_str());

  // ── memory health around the window (#952) ──────────────────────────────
  // A pattern test sees an uncorrected error only when the runtime raises
  // cudaErrorECCUncorrectable, and never sees one that was corrected or a row
  // the part remapped to survive. NVML's counters and the kernel log see both,
  // so they are read immediately before the first pattern and after the last.
  std::vector<std::string> busIds(plan.count);
  for (int i = 0; i < plan.count; ++i) {
    char bus[32] = {0};
    if (cudaDeviceGetPCIBusId(bus, sizeof(bus), i) == cudaSuccess) busIds[i] = bus;
  }
  memhealth::Nvml nvml;
  if (nvml.get() == nullptr) {
    std::fprintf(stderr, "# vram-pattern: NVML unavailable (%s); the ECC, row-remap and link keys are omitted\n",
                 nvml.why().c_str());
  }
  memhealth::Window health(nvml.get(), busIds);

  // ── run ─────────────────────────────────────────────────────────────────
  std::vector<DeviceResult> results(plan.count);
  if (conc.mode == devices::Concurrency::All) {
    std::vector<std::thread> threads;
    for (int i = 0; i < plan.count; ++i) threads.emplace_back(runDevice, i, std::cref(cfg), windowS, &results[i]);
    for (auto &t : threads) t.join();
  } else {
    for (int i = 0; i < plan.count; ++i) runDevice(i, cfg, windowS, &results[i]);
  }

  health.end();
  const memhealth::Summary memSummary = health.summarize();

  // ── report ──────────────────────────────────────────────────────────────
  for (const auto &r : results) {
    if (r.index != 0) continue;
    // Identity keeps device 0's meaning, as every multi-device runner does.
    if (!r.name.empty()) std::printf("gpu_name=%s\n", devices::sanitizeValue(r.name).c_str());
    if (!r.computeCap.empty()) std::printf("compute_cap=%s\n", devices::sanitizeValue(r.computeCap).c_str());
    if (!r.busId.empty()) std::printf("pci_bus_id=%s\n", devices::sanitizeValue(r.busId).c_str());
  }

  std::vector<devices::DeviceReport> reports;
  for (const auto &r : results) {
    // An interrupted device's completed rounds are reported too: the run is
    // an Error, so they are its partial record, never a verdict.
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
  // The coverage floor is the gate a fold can name a worst device for; which
  // device faulted is named separately below, by vram_first_fault_device.
  const devices::Folded folded = devices::fold(reports, kDeviceFold, "vram_coverage_pct");
  auto printFolded = [&](const char *key, const char *fmt) {
    if (auto it = folded.values.find(key); it != folded.values.end()) {
      std::printf(fmt, key, it->second);
    }
  };
  printFolded("vram_miscompares", "%s=%.0f\n");
  printFolded("vram_bit_flips", "%s=%.0f\n");
  printFolded("vram_faulty_ranges", "%s=%.0f\n");
  printFolded("vram_coverage_pct", "%s=%.2f\n");
  printFolded("vram_tested_gb", "%s=%.2f\n");
  printFolded("vram_pattern_rounds", "%s=%.0f\n");

  // The first fault: on the lowest-indexed device that faulted, at the lowest
  // offset within its working set. Labels, never gated (see the registry).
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
  memhealth::print(stdout, memSummary);

  std::vector<int> codes;
  for (const auto &r : results) codes.push_back(r.exitCode);
  // An uncorrected ECC error or a fatal Xid on a device under test during the
  // window is a measured fact about the hardware (mem_health.h): it fails the
  // node even when every pattern read back clean, and outranks an Error.
  const std::string memFail = memhealth::failReason(memSummary);
  if (!memFail.empty()) codes.push_back(kExitFail);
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
  if (combined == kExitPass) {
    std::printf("VRAM_PATTERN_PASS\n");
    return kExitPass;
  }
  std::string reasons;
  for (const auto &r : results) {
    if (r.exitCode == combined && !r.reason.empty()) {
      reasons += (reasons.empty() ? "" : "; ") + ("device " + std::to_string(r.index) + ": " + r.reason);
    }
  }
  if (combined == kExitFail && !memFail.empty()) reasons += (reasons.empty() ? "" : "; ") + memFail;
  if (reasons.empty()) reasons = "no device could be measured";
  const char *marker = combined == kExitFail   ? "VRAM_PATTERN_FAIL"
                       : combined == kExitSkip ? "VRAM_PATTERN_SKIP"
                                               : "VRAM_PATTERN_ERROR";
  return wholeRun(marker, combined, reasons);
}
