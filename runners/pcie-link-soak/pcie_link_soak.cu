// pcie_link_soak.cu — the runner for the "pcie-link-soak" TestKind: sustain
// host-to-device and device-to-host copies on every allocated accelerator for
// the whole window, while watching each device's PCIe link state and the AER
// counters at both ends of the link.
//
// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.
//
// WHY THIS KIND EXISTS (#942). PCIe faults — a link that retrains to a lower
// speed or width, a storm of correctable AER errors, an uncorrectable one —
// often appear only after sustained traffic and heat. memory-bw takes one
// short bandwidth measurement and host-health reads the counters once; neither
// holds the link under load for hours and watches it while it is loaded.
//
// What a PASS claims, per device the pod was allocated: the link ran at the
// speed and width both of its ends are capable of in every sample taken while
// a copy was in flight (a reading below that must persist for
// BURNIN_PCIE_DOWNGRADE_SAMPLES consecutive samples to count); no
// uncorrectable AER error accrued at either end; the correctable rate stayed
// at or under BURNIN_PCIE_AER_COR_MAX_PER_HOUR when that is set; every byte
// copied to the device came back unchanged; and no kernel-log line the
// signature table (kmsg/kernsig_table.h, generated from pkg/kernsig) classes
// fatal named a device under test. The minimum bandwidth is REPORTED and never
// judged here — a healthy figure depends on the platform, so the floor is the
// profile's threshold on pcieBandwidthMinGBs.
//
// What it does NOT claim: anything about a link this runner could not read.
// With no sysfs view of the device (BURNIN_SYSFS_ROOT pointing nowhere, a
// device with no PCI address) the link and AER keys are omitted, the run still
// measures bandwidth, and a gate on an omitted key fails closed. AER files are
// absent on kernels built without it and on ports whose AER the firmware kept
// for itself; the same omission applies.
//
// Exit codes: 0 every device clean; 1 a downgrade, an uncorrectable AER error,
// a correctable rate over the gate, a corrupted copy or a fatal kernel-log
// line on any device (hardware verdicts); 2 nothing to measure, declared with
// PCIE_LINK_SOAK_SKIP (no device, or an integrated part with no PCIe link
// between host and device memory); 3 the measurement could not be taken.
//
// There is no device code: every byte moved is a cudaMemcpyAsync, so the
// image carries no kernel and no gencode list.

#include <cuda_runtime.h>

#include <algorithm>
#include <atomic>
#include <cerrno>
#include <chrono>
#include <cstdint>
#include <cstdio>
#include <cstdlib>
#include <cstring>
#include <ctime>
#include <functional>
#include <string>
#include <thread>
#include <vector>

#include "device_fold.h"
#include "kmsg/kmsg_watch.h"
#include "pcie_link.h"

namespace {

namespace devices = burnin::devices;
namespace kmsg = burnin::kmsg;
namespace pl = burnin::pcielink;

constexpr int kExitPass = 0;
constexpr int kExitFail = 1;
constexpr int kExitSkip = 2;
constexpr int kExitError = 3;

constexpr long kDefaultDurationSeconds = 600;
constexpr long kDefaultSampleSeconds = 5;
constexpr long kDefaultChunkMiB = 256;
constexpr long kDefaultConfirmSamples = 2;
constexpr long kDefaultWarmupSeconds = 5;
constexpr size_t kSeriesBudgetBytes = 200 * 1024;

double nowSeconds() {
  timespec ts{};
  clock_gettime(CLOCK_MONOTONIC, &ts);
  return static_cast<double>(ts.tv_sec) + static_cast<double>(ts.tv_nsec) * 1e-9;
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
  long sampleSeconds = kDefaultSampleSeconds;
  long chunkMiB = kDefaultChunkMiB;
  long confirmSamples = kDefaultConfirmSamples;
  long warmupSeconds = kDefaultWarmupSeconds;
  long corMaxPerHour = -1;  // unset: no runner-level gate on the rate
  unsigned int segmentSeed = 0;  // BURNIN_SOAK_SEGMENT_SEED; 0 when unsegmented
  std::string sysfsRoot;
};

struct DeviceResult {
  int index = 0;
  int exitCode = kExitError;
  std::string reason;
  bool measured = false;

  std::string name, busId, computeCap;
  bool identityRead = false;

  pl::Endpoints ends;
  pl::LinkTally link;
  pl::AerTally aerDev, aerPort;
  pl::Series series;
  double measuredSeconds = 0;  // the recorded window, after the warm-up
  double loadedSeconds = 0;    // the whole time this device was copying, which is also the AER window
  long long copyMiscompares = 0;
};

// fillPattern writes a position-dependent word into every 8 bytes, so a copy
// that drops, duplicates or shifts a block reads back wrong.
void fillPattern(std::uint64_t *p, size_t words, std::uint64_t seed) {
  for (size_t i = 0; i < words; ++i) p[i] = (seed + i) * 0x9E3779B97F4A7C15ull;
}

long long countMismatches(const std::uint64_t *a, const std::uint64_t *b, size_t words) {
  long long n = 0;
  for (size_t i = 0; i < words; ++i) n += a[i] != b[i];
  return n;
}

// runDevice copies host-to-device and device-to-host for the window, taking a
// sample every cfg.sampleSeconds. Each sysfs reading is taken while a copy is
// IN FLIGHT: a GPU lowers its link speed at idle on purpose, and a reading
// taken between copies would report that as a fault.
void runDevice(int index, const Config &cfg, long windowSeconds, DeviceResult *r) {
  r->index = index;
  r->link.confirmSamples = static_cast<int>(cfg.confirmSamples);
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

  // An integrated part (GB10) shares host memory over a chip-to-chip link,
  // not PCIe: there is no host-device PCIe link to soak. Declared, not passed.
  if (props.integrated) {
    r->exitCode = kExitSkip;
    r->reason = "integrated accelerator: host and device memory are not joined by a PCIe link";
    return;
  }

  r->ends = pl::resolveEndpoints(cfg.sysfsRoot, r->busId);
  if (!r->ends.why.empty()) {
    std::fprintf(stderr, "# pcie-link-soak device %d: link not watched: %s\n", index, r->ends.why.c_str());
  }

  const size_t bytes = static_cast<size_t>(cfg.chunkMiB) << 20;
  const size_t words = bytes / sizeof(std::uint64_t);
  std::uint64_t *hSrc = nullptr, *hDst = nullptr, *dBuf = nullptr;
  cudaStream_t stream = nullptr;
  cudaEvent_t ev[4] = {nullptr, nullptr, nullptr, nullptr};
  auto release = [&]() {
    if (hSrc != nullptr) cudaFreeHost(hSrc);
    if (hDst != nullptr) cudaFreeHost(hDst);
    if (dBuf != nullptr) cudaFree(dBuf);
    for (auto &e : ev) {
      if (e != nullptr) cudaEventDestroy(e);
    }
    if (stream != nullptr) cudaStreamDestroy(stream);
  };
  cudaError_t e = cudaFree(nullptr);
  if (e != cudaSuccess) return error(std::string("context creation failed: ") + cudaGetErrorString(e));
  // Pinned host memory: a pageable copy is staged through a driver bounce
  // buffer and measures the host's memcpy as much as the link.
  if ((e = cudaMallocHost(&hSrc, bytes)) != cudaSuccess || (e = cudaMallocHost(&hDst, bytes)) != cudaSuccess ||
      (e = cudaMalloc(&dBuf, bytes)) != cudaSuccess || (e = cudaStreamCreate(&stream)) != cudaSuccess) {
    release();
    return error(std::string("could not allocate the copy buffers: ") + cudaGetErrorString(e));
  }
  for (auto &x : ev) {
    if ((e = cudaEventCreate(&x)) != cudaSuccess) {
      release();
      return error(std::string("cudaEventCreate: ") + cudaGetErrorString(e));
    }
  }
  fillPattern(hSrc, words, pl::patternSeed(index, cfg.segmentSeed));

  // One timed copy in each direction. The sysfs reading, when asked for, is
  // taken between issuing the H2D copy and waiting for it.
  auto copyPair = [&](bool sample, pl::Reading *dev, pl::Reading *port, float *h2dMs, float *d2hMs) -> cudaError_t {
    cudaError_t err = cudaEventRecord(ev[0], stream);
    if (err == cudaSuccess) err = cudaMemcpyAsync(dBuf, hSrc, bytes, cudaMemcpyHostToDevice, stream);
    if (err == cudaSuccess) err = cudaEventRecord(ev[1], stream);
    if (err != cudaSuccess) return err;
    if (sample) {
      *dev = pl::readEnd(r->ends.deviceDir);
      *port = pl::readEnd(r->ends.portDir);
    }
    if ((err = cudaEventSynchronize(ev[1])) != cudaSuccess) return err;
    if ((err = cudaEventElapsedTime(h2dMs, ev[0], ev[1])) != cudaSuccess) return err;
    err = cudaEventRecord(ev[2], stream);
    if (err == cudaSuccess) err = cudaMemcpyAsync(hDst, dBuf, bytes, cudaMemcpyDeviceToHost, stream);
    if (err == cudaSuccess) err = cudaEventRecord(ev[3], stream);
    if (err == cudaSuccess) err = cudaEventSynchronize(ev[3]);
    if (err == cudaSuccess) err = cudaEventElapsedTime(d2hMs, ev[2], ev[3]);
    return err;
  };

  const double start = nowSeconds();
  const double deadline = start + static_cast<double>(windowSeconds);
  const double warmEnd = start + static_cast<double>(std::min(cfg.warmupSeconds, windowSeconds / 4));
  float h2dMs = 0, d2hMs = 0;
  pl::Reading devR, portR;
  // The AER baseline, read under the first copy and BEFORE the warm-up: the
  // link training up from idle is exactly when a marginal one throws errors,
  // and on a segmented soak that happens at the start of every segment. Only
  // the counters are kept; the link state of a link still training is not a
  // reading.
  if ((e = copyPair(true, &devR, &portR, &h2dMs, &d2hMs)) != cudaSuccess) {
    release();
    return error(std::string("copy: ") + cudaGetErrorString(e));
  }
  r->aerDev.observe(devR);
  r->aerPort.observe(portR);
  // Warm-up: the link trains up from its idle state and the clocks settle.
  // Nothing but the AER window above is recorded.
  while (nowSeconds() < warmEnd) {
    if ((e = copyPair(false, &devR, &portR, &h2dMs, &d2hMs)) != cudaSuccess) {
      release();
      return error(std::string("copy during warm-up: ") + cudaGetErrorString(e));
    }
  }

  const double measureStart = nowSeconds();
  double intervalStart = measureStart;
  double h2dSum = 0, d2hSum = 0;  // milliseconds in the current interval
  long copies = 0;
  for (;;) {
    const bool sample = nowSeconds() - intervalStart >= static_cast<double>(cfg.sampleSeconds);
    if ((e = copyPair(sample, &devR, &portR, &h2dMs, &d2hMs)) != cudaSuccess) {
      release();
      return error(std::string("copy: ") + cudaGetErrorString(e));
    }
    h2dSum += h2dMs;
    d2hSum += d2hMs;
    ++copies;
    if (sample) {
      // The round trip of this sample's buffer: what went to the device must
      // come back. Checked per sample, not per copy, so the check costs one
      // memcmp-sized pass every few seconds rather than halving the traffic.
      r->copyMiscompares += countMismatches(hSrc, hDst, words);
      std::memset(hDst, 0, bytes);
      pl::Sample s;
      s.t = nowSeconds() - measureStart;
      const double gb = static_cast<double>(bytes) * static_cast<double>(copies) / 1e9;
      s.h2dGBs = h2dSum > 0 ? gb / (h2dSum / 1e3) : 0;
      s.d2hGBs = d2hSum > 0 ? gb / (d2hSum / 1e3) : 0;
      s.haveLink = devR.haveSpeed && devR.haveWidth;
      s.linkGTs = devR.curGTs;
      s.linkWidth = devR.curWidth;
      r->series.points.push_back(s);
      r->link.observe(devR, portR);
      r->aerDev.observe(devR);
      r->aerPort.observe(portR);
      intervalStart = nowSeconds();
      h2dSum = d2hSum = 0;
      copies = 0;
    }
    if (nowSeconds() >= deadline && !r->series.empty()) break;
  }
  const double end = nowSeconds();
  r->measuredSeconds = end - measureStart;
  r->loadedSeconds = end - start;
  release();
  r->measured = true;

  pl::Judgement j = pl::judge(r->link, r->aerDev, r->aerPort, r->loadedSeconds / 3600.0,
                              static_cast<double>(cfg.corMaxPerHour));
  if (r->copyMiscompares > 0) {
    j.fail = true;
    j.reason += (j.reason.empty() ? "" : "; ") + std::to_string(r->copyMiscompares) +
                " 8-byte word(s) came back from the device different from what was sent";
  }
  r->exitCode = j.fail ? kExitFail : kExitPass;
  r->reason = j.reason;
}

devices::DeviceReport toReport(const DeviceResult &r) {
  devices::DeviceReport rep;
  rep.index = r.index;
  rep.busId = r.busId;
  rep.name = r.name;
  rep.computeCap = r.computeCap;
  rep.identityRead = r.identityRead;
  const double h2dMin = r.series.minOf(true), d2hMin = r.series.minOf(false);
  rep.values["pcie_bandwidth_min_gbs"] = std::min(h2dMin, d2hMin);
  rep.values["pcie_h2d_min_gbs"] = h2dMin;
  rep.values["pcie_d2h_min_gbs"] = d2hMin;
  rep.values["pcie_h2d_mean_gbs"] = r.series.meanOf(true);
  rep.values["pcie_d2h_mean_gbs"] = r.series.meanOf(false);
  rep.values["pcie_copy_miscompares"] = static_cast<double>(r.copyMiscompares);
  double drift = 0;
  if (r.series.driftPct(&drift)) rep.values["pcie_bandwidth_drift_pct"] = drift;
  if (r.link.watched) {
    rep.values["pcie_link_downgrades"] = static_cast<double>(r.link.downgrades);
    rep.values["pcie_link_degraded_samples"] = static_cast<double>(r.link.degradedSamples);
    rep.values["pcie_link_samples"] = static_cast<double>(r.link.samples);
  }
  // A count is the LINK's: both of its ends. Where the upstream port exists
  // but one end's AER could not be read, a sum over the other end would print
  // a clean count for errors nobody looked at, so the key is omitted and a
  // gate on it fails closed. With no upstream port, the device's end is all
  // the link has.
  const bool hasPort = !r.ends.portDir.empty();
  const bool cor = r.aerDev.haveCorrectable() && (!hasPort || r.aerPort.haveCorrectable());
  if (cor) {
    const double n = static_cast<double>(r.aerDev.correctable() + r.aerPort.correctable());
    rep.values["pcie_aer_correctable"] = n;
    if (r.loadedSeconds > 0) rep.values["pcie_aer_correctable_per_hour"] = n / (r.loadedSeconds / 3600.0);
  }
  if (r.aerDev.haveUncorrectable() && (!hasPort || r.aerPort.haveUncorrectable())) {
    rep.values["pcie_aer_uncorrectable"] = static_cast<double>(r.aerDev.uncorrectable() + r.aerPort.uncorrectable());
  }
  return rep;
}

// omitUnlessEveryDevice removes a key from every report unless every report
// has it. A Sum over the devices that could be read, presented as the board's
// total, would be an undercount nobody could see; absent, a gate fails closed.
void omitUnlessEveryDevice(std::vector<devices::DeviceReport> *reports, const char *key) {
  for (const auto &r : *reports) {
    if (r.values.count(key) == 0) {
      for (auto &x : *reports) x.values.erase(key);
      std::fprintf(stderr, "# %s omitted: device %d could not report it\n", key, r.index);
      return;
    }
  }
}

int wholeRun(const char *marker, int code, const std::string &why) {
  std::printf("%s: %s\n", marker, burnin::devices::sanitizeValue(why).c_str());
  return code;
}

}  // namespace

int main() {
  // ── configuration ─────────────────────────────────────────────────────────
  std::string err, warnings;
  auto warn = [&](const std::string &w) {
    if (!w.empty()) warnings += (warnings.empty() ? "" : "; ") + w;
  };
  Config cfg;
  long durationSeconds = 0, corMax = 0;
  const bool corSet = std::getenv("BURNIN_PCIE_AER_COR_MAX_PER_HOUR") != nullptr &&
                      *std::getenv("BURNIN_PCIE_AER_COR_MAX_PER_HOUR") != '\0';
  if (!envLong("BURNIN_DURATION_SECONDS", kDefaultDurationSeconds, &durationSeconds, &err) ||
      !envLong("BURNIN_PCIE_SAMPLE_S", kDefaultSampleSeconds, &cfg.sampleSeconds, &err) ||
      !envLong("BURNIN_PCIE_CHUNK_MIB", kDefaultChunkMiB, &cfg.chunkMiB, &err) ||
      !envLong("BURNIN_PCIE_DOWNGRADE_SAMPLES", kDefaultConfirmSamples, &cfg.confirmSamples, &err) ||
      !envLong("BURNIN_PCIE_WARMUP_S", kDefaultWarmupSeconds, &cfg.warmupSeconds, &err) ||
      !envLong("BURNIN_PCIE_AER_COR_MAX_PER_HOUR", 0, &corMax, &err)) {
    return wholeRun("PCIE_LINK_SOAK_ERROR", kExitError, err);
  }
  if (corSet) cfg.corMaxPerHour = corMax;
  if (cfg.sampleSeconds < 1 || cfg.chunkMiB < 1 || cfg.chunkMiB > 4096 || cfg.confirmSamples < 1) {
    return wholeRun("PCIE_LINK_SOAK_ERROR", kExitError,
                    "BURNIN_PCIE_SAMPLE_S and BURNIN_PCIE_DOWNGRADE_SAMPLES must be at least 1, and "
                    "BURNIN_PCIE_CHUNK_MIB between 1 and 4096");
  }
  cfg.sysfsRoot = pl::sysfsRoot(std::getenv("BURNIN_SYSFS_ROOT"));
  // A seed that does not parse is refused rather than read as 0: 0 would send
  // the same pattern as every other segment, and nothing would say so.
  bool seedPresent = false;
  if (!devices::parseSegmentSeed(std::getenv("BURNIN_SOAK_SEGMENT_SEED"), &cfg.segmentSeed, &seedPresent)) {
    return wholeRun("PCIE_LINK_SOAK_ERROR", kExitError,
                    std::string("BURNIN_SOAK_SEGMENT_SEED=\"") + std::getenv("BURNIN_SOAK_SEGMENT_SEED") +
                        "\" is not an unsigned 32-bit integer");
  }

  // ── how many devices, and how ────────────────────────────────────────────
  int visible = 0;
  const cudaError_t countErr = cudaGetDeviceCount(&visible);
  if (countErr != cudaSuccess && countErr != cudaErrorNoDevice) {
    return wholeRun("PCIE_LINK_SOAK_ERROR", kExitError,
                    std::string("cudaGetDeviceCount: ") + cudaGetErrorString(countErr));
  }
  if (countErr == cudaErrorNoDevice) visible = 0;
  const devices::Budget budget =
      devices::parseBudget(std::getenv("BURNIN_RESOURCE_LIMITS"), devices::nvidiaResources());
  const devices::Plan plan = devices::planIteration(visible, budget, devices::parseExpected(std::getenv(devices::kExpectedEnv)));
  if (plan.outcome == devices::Plan::Fail) return wholeRun("PCIE_LINK_SOAK_FAIL", kExitFail, plan.message);
  if (plan.outcome == devices::Plan::Skip) return wholeRun("PCIE_LINK_SOAK_SKIP", kExitSkip, plan.message);
  if (plan.outcome == devices::Plan::Error) return wholeRun("PCIE_LINK_SOAK_ERROR", kExitError, plan.message);

  // Concurrent by default: every device's link is held under load for the
  // whole window at once, which is the shared root-complex and switch load a
  // fleet's real workload puts on them. Sequential divides the window.
  const char *concEnv = std::getenv("BURNIN_DEVICE_CONCURRENCY");
  const devices::ConcurrencyChoice conc = devices::resolveConcurrency(concEnv, devices::Concurrency::All);
  if (!conc.recognised) {
    warn(std::string("BURNIN_DEVICE_CONCURRENCY=\"") + concEnv + "\" is neither \"all\" nor \"sequential\"; using all");
  }
  const long windowS = devices::deviceWindowSeconds(durationSeconds, plan.count, conc.mode);
  // At least four samples per window, so the drift has something to read.
  if (windowS > 0 && cfg.sampleSeconds > std::max(1L, windowS / 4)) {
    warn("BURNIN_PCIE_SAMPLE_S=" + std::to_string(cfg.sampleSeconds) + " reduced to " +
         std::to_string(std::max(1L, windowS / 4)) + " (a quarter of the device window)");
    cfg.sampleSeconds = std::max(1L, windowS / 4);
  }

  std::printf("duration_requested_s=%ld\n", durationSeconds);
  std::printf("pcie_sample_s=%ld\n", cfg.sampleSeconds);
  std::printf("pcie_chunk_mib=%ld\n", cfg.chunkMiB);
  std::printf("pcie_downgrade_samples=%ld\n", cfg.confirmSamples);
  if (cfg.corMaxPerHour >= 0) std::printf("pcie_aer_cor_max_per_hour=%ld\n", cfg.corMaxPerHour);
  if (!warnings.empty()) std::printf("config_warnings=%s\n", burnin::devices::sanitizeValue(warnings).c_str());

  // ── run ─────────────────────────────────────────────────────────────────
  // The kernel log is watched from here, for the whole window, while the
  // device threads copy: a link that drops off the bus mid-soak is a fatal
  // Xid line before it is anything else.
  kmsg::Watch watch;
  kmsg::Tally tally;
  auto drain = [&]() { watch.Collect([&](const kmsg::Record &r) { tally.ObserveNvidia(r); }); };
  std::vector<DeviceResult> results(plan.count);
  std::atomic<int> running{1};
  std::thread worker([&]() {
    if (conc.mode == devices::Concurrency::All) {
      std::vector<std::thread> threads;
      for (int i = 0; i < plan.count; ++i) threads.emplace_back(runDevice, i, std::cref(cfg), windowS, &results[i]);
      for (auto &t : threads) t.join();
    } else {
      for (int i = 0; i < plan.count; ++i) runDevice(i, cfg, windowS, &results[i]);
    }
    running = 0;
  });
  while (running.load()) {
    drain();
    std::this_thread::sleep_for(std::chrono::milliseconds(500));
  }
  worker.join();
  drain();

  // ── report ──────────────────────────────────────────────────────────────
  for (const auto &r : results) {
    if (r.index != 0) continue;
    if (!r.name.empty()) std::printf("gpu_name=%s\n", burnin::devices::sanitizeValue(r.name).c_str());
    if (!r.computeCap.empty()) std::printf("compute_cap=%s\n", burnin::devices::sanitizeValue(r.computeCap).c_str());
    if (!r.busId.empty()) std::printf("pci_bus_id=%s\n", burnin::devices::sanitizeValue(r.busId).c_str());
    if (r.link.watched) {
      std::printf("pcie_link_expected=%s\n", burnin::devices::sanitizeValue(pl::linkLabel(r.link.expected.gts, r.link.expected.width)).c_str());
      std::printf("pcie_link_worst=%s\n", burnin::devices::sanitizeValue(pl::linkLabel(r.link.worstGTs, r.link.worstWidth)).c_str());
    }
    if (!r.ends.portBdf.empty()) std::printf("pcie_upstream_port=%s\n", burnin::devices::sanitizeValue(r.ends.portBdf).c_str());
  }

  std::vector<devices::DeviceReport> reports;
  std::vector<std::string> busIds;
  std::vector<double> loaded;
  for (const auto &r : results) {
    if (!r.busId.empty()) busIds.push_back(r.busId);
    if (r.measured) {
      reports.push_back(toReport(r));
      loaded.push_back(r.loadedSeconds);
    }
  }
  // A device whose bus ID could not be read cannot be told apart in the kernel
  // log, so its fatal lines would count as another device's and never as a
  // verdict. Unknown, as in p2p-link-soak: every fatal line counts.
  if (busIds.size() != results.size()) busIds.clear();
  // The window this run can claim, which a segmented soak holds to 95% of the
  // segment (pcie_link.h, soakElapsedS). Absent when nothing was measured.
  double elapsedS = 0;
  if (pl::soakElapsedS(loaded, conc.mode == devices::Concurrency::All, &elapsedS)) {
    std::printf("elapsed_s=%.1f\n", elapsedS);
  }
  for (const char *k : {"pcie_link_downgrades", "pcie_link_degraded_samples", "pcie_link_samples",
                        "pcie_aer_correctable", "pcie_aer_correctable_per_hour", "pcie_aer_uncorrectable",
                        "pcie_bandwidth_drift_pct"}) {
    omitUnlessEveryDevice(&reports, k);
  }
  static const std::vector<devices::FoldRule> kDeviceFold = {
      {"pcie_bandwidth_min_gbs", devices::Fold::Min},
      {"pcie_h2d_min_gbs", devices::Fold::Min},
      {"pcie_d2h_min_gbs", devices::Fold::Min},
      {"pcie_h2d_mean_gbs", devices::Fold::Min},
      {"pcie_d2h_mean_gbs", devices::Fold::Min},
      {"pcie_bandwidth_drift_pct", devices::Fold::Min},
      {"pcie_copy_miscompares", devices::Fold::Sum},
      {"pcie_link_downgrades", devices::Fold::Sum},
      {"pcie_link_degraded_samples", devices::Fold::Sum},
      {"pcie_link_samples", devices::Fold::Min},
      {"pcie_aer_correctable", devices::Fold::Sum},
      {"pcie_aer_correctable_per_hour", devices::Fold::Max},
      {"pcie_aer_uncorrectable", devices::Fold::Sum},
  };
  const devices::Folded folded = devices::fold(reports, kDeviceFold, "pcie_bandwidth_min_gbs");
  for (const auto &rule : kDeviceFold) {
    if (auto it = folded.values.find(rule.key); it != folded.values.end()) {
      const bool counter = rule.fold == devices::Fold::Sum || std::strcmp(rule.key, "pcie_link_samples") == 0;
      std::printf(counter ? "%s=%.0f\n" : "%s=%.2f\n", rule.key, it->second);
    }
  }

  // The kernel log, with the soak family's discipline: xid_source always; a
  // count only from a watch that saw the whole window.
  const bool xidClean = watch.Available() && !watch.Dropped();
  const long fatalOn = tally.FatalOn(busIds), fatalElsewhere = tally.FatalElsewhere(busIds);
  std::printf("xid_source=%s\n", watch.Available() ? "kmsg" : "none");
  std::printf("xid_windows_watched=%d\n", xidClean ? 1 : 0);
  if (xidClean) {
    std::printf("xid_count=%ld\n", tally.xidCount);
    if (tally.haveLastXidCode) std::printf("last_xid_code=%ld\n", tally.lastXidCode);
  } else if (watch.Available()) {
    std::printf("xid_log_dropped=1\n");
  } else {
    std::fprintf(stderr, "# kernel log not watched: %s\n", watch.Why().c_str());
  }
  if (xidClean || fatalOn > 0 || fatalElsewhere > 0) {
    std::printf("xid_fatal_count=%ld\n", fatalOn);
    std::printf("xid_fatal_other_devices=%ld\n", fatalElsewhere);
    if (!tally.FatalLabel().empty()) std::printf("kernel_fatal_devices=%s\n", burnin::devices::sanitizeValue(tally.FatalLabel()).c_str());
  }

  devices::printFold(stdout, reports, visible, windowS, conc.mode, folded, /*spreads=*/{}, /*underMig=*/false);
  if (reports.size() > 1) std::fputs(devices::renderPerDeviceArtifact(reports).c_str(), stdout);
  std::vector<pl::DeviceSeries> series;
  for (const auto &r : results) {
    if (r.measured) series.push_back({r.index, &r.series});
  }
  if (!series.empty()) {
    std::fputs(pl::renderSeriesArtifact(series, kSeriesBudgetBytes, static_cast<double>(cfg.sampleSeconds)).c_str(),
               stdout);
  }

  std::vector<int> codes;
  for (const auto &r : results) codes.push_back(r.exitCode);
  // A fatal kernel-log line on a device under test is a measured fault on
  // that device, whatever its copy loop concluded.
  if (fatalOn > 0) codes.push_back(kExitFail);
  // A device that declared itself out of scope (an integrated part with no PCIe
  // link) beside measured ones is set aside, not allowed to turn the board into
  // a Skip: the measured devices are judged, and the set-aside ones are counted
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
  if (combined == kExitPass) {
    std::printf("PCIE_LINK_SOAK_PASS\n");
    return kExitPass;
  }
  std::string reasons;
  for (const auto &r : results) {
    if (r.exitCode == combined && !r.reason.empty()) {
      reasons += (reasons.empty() ? "" : "; ") + ("device " + std::to_string(r.index) + ": " + r.reason);
    }
  }
  if (combined == kExitFail && fatalOn > 0) {
    reasons += (reasons.empty() ? "" : "; ") + std::to_string(fatalOn) + " fatal kernel-log line(s) on a device under test (" +
               tally.FatalLabel() + ")";
  }
  if (reasons.empty()) reasons = "no device could be measured";
  const char *marker = combined == kExitFail   ? "PCIE_LINK_SOAK_FAIL"
                       : combined == kExitSkip ? "PCIE_LINK_SOAK_SKIP"
                                               : "PCIE_LINK_SOAK_ERROR";
  return wholeRun(marker, combined, reasons);
}
