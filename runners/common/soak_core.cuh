// soak_core.cuh — the load generator, the NVML sampler and the reporting engine
// shared by the "thermal-soak" and "gpu-burn" TestKinds.
//
// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.
//
// SHARED FILE. This header is byte-identical in runners/thermal-soak/,
// runners/gpu-burn/ and runners/power-swing/, and TestSharedSoakSourcesAreIdentical
// (in runners/thermal-soak/soak_contract_test.go) fails if the copies drift. It
// is duplicated rather than referenced because the publish workflow builds each
// runner with its own directory as the Docker build context, and COPY cannot
// reach outside a build context. Edit one, copy it to the other.
//
// TWO KINDS, TWO ASSERTION SETS, ONE IMPLEMENTATION
// -------------------------------------------------
// thermal-soak and gpu-burn ask different questions of the same event: hold a
// heavy, correctness-checked load on the part for a long time.
//
//   thermal-soak   does it stay at clock, and does it stay cool enough not to
//                  trip a protective throttle, for the whole window?
//   gpu-burn       does it still get the RIGHT ANSWER while it is that hot?
//
// Those are two verdicts over one experiment, not two experiments. Running them
// from one engine is what makes them comparable: the same GEMM, the same tile
// shape, the same sampler, so gpu-burn's sustainedThroughputTflops and
// thermal-soak's are the same quantity and a fleet can chart them as one series.
// Two independently written heaters would have produced two numbers under one
// name, which is the exact failure pkg/contract's naming rules exist to prevent.
//
// Each kind supplies a Keys table (its own stdout vocabulary, since the
// operator's alias tables in pkg/runner already pin different spellings for the
// two kinds) and a device-fold table (docs/dev/multi-device.md) and applies its
// own assertions to the Measurement this engine returns. Everything between
// those two ends is here, once.
//
// MULTI-DEVICE
// ------------
// The engine iterates every device the pod was allocated
// (docs/dev/multi-device.md), not device 0. The soak family's default is
// CONCURRENT: every device runs the load at once for the whole window, because
// the measurement IS the board — a part that holds clock alone but throttles
// beside seven busy neighbours will throttle in production, and a soak sliced
// into eight consecutive duration/8 windows is not a soak. The gated Measurement
// fields below (sustainedClockPct, peakTempC, throttleEvents, miscompares,
// nonfinite, eccErrors) are the FOLD across devices — the worst reading, per the
// registry's Aggregation for each name — so gpu_burn.cu and thermal_soak.cu's
// assertions did not have to change at all: they already read m.miscompares,
// m.sustainedClockPct and so on, and those fields now mean "across every device"
// rather than "on device 0" without their call sites knowing the difference.
//
// THE LOAD
// --------
// A square FP32 SGEMM, C = A x B, tiled 64x64 with a 4x4 register micro-tile,
// run back to back until the deadline. It is chosen over the register-resident
// FMA chain that runners/clockprobe uses because a soak has a different job: an
// FMA chain heats the ALUs and nothing else, while a GEMM also drives shared
// memory, the register file, the L2 and the memory controller — which is where
// a marginal part actually fails. It also has a natural correctness check.
//
// THE CORRECTNESS CHECK
// ---------------------
// A and B are filled deterministically on the device. The first GEMM's output is
// kept as the reference. Every later GEMM is compared against it BITWISE, on the
// GPU, and every element that differs is counted.
//
// Bitwise is the right comparison and a tolerance would be wrong. The kernel's
// accumulation order is fixed by its schedule, so a healthy part recomputes the
// identical bit pattern every time; any difference at all is the hardware
// changing its answer between two runs of the same arithmetic. That is silent
// data corruption, and it is invisible to every other test in the suite: the
// part reports success, the driver logs nothing, the clocks look fine, and the
// wrong number flows into a training run. A tolerance would hide exactly the
// single-bit flips this exists to catch.
//
// The reference is computed on the part under test, not on the host, which
// bounds what this can prove: it detects a part that STOPS agreeing with itself,
// not one that was wrong from the first instruction. That is deliberate — a
// host-computed FP32 reference would differ in the last bits for reasons that
// have nothing to do with hardware health, and every node in the fleet would
// fail. compute-smoke is the test that asserts the arithmetic is right at all.
//
// OPERAND SETS: HOW MUCH OF THE DEVICE THE LOAD TOUCHES (#649)
// ------------------------------------------------------------
// One A/B/reference set at the default N is about 1 GiB — about 1% of a 96 GB
// part — so a soak that ran clean said nothing about the other 99% of memory.
// BURNIN_SOAK_MEMORY_FRACTION (default 0: off, the soak as it always was) asks
// for more: the device's free memory at start is turned into a budget by
// vram_budget.h — the SAME function vram-pattern sizes itself with — and filled
// with independent operand sets, each its own A, B and reference, sharing one
// result buffer C. Iterations rotate through the sets, so every set's memory is
// read by the GEMM and every set's reference is compared against, bitwise, on
// its turn. Each set costs one reference GEMM at setup, before the timed window.
// Fault injection applies to every set's reference, so an injected run still
// fails with exactly N miscompares per iteration. The default stays off until
// the larger working set has been run on real hardware for each soak kind.
//
// This is the soak's full-HBM mode (#952). Its safety margin is vram_budget.h's
// fixed 512 MiB reserve, left free after the fill whatever fraction is asked
// for (and the fraction itself is clamped to 98%). It REFUSES to run (Error)
// when the fill is asked for and the device will not say how much memory is
// free, or has no more than the reserve free, rather than soaking one set and
// calling it full. Whether on or off, it reports what it covered:
// soak_memory_coverage_pct is the sets plus C as a share of the device's TOTAL
// memory, on the least-covered device, so a profile can put a floor on it.
//
// WHY THE COUNTERS ARE ONLY EVER EMITTED WHEN THEY WERE MEASURED
// --------------------------------------------------------------
// Every metric below is printed only if the driver actually answered. A
// fabricated throttle_count=0 would satisfy a `throttleEvents == 0` threshold on
// a node whose throttle state was never read — a missing measurement silently
// passing acceptance, which is what the fails-closed rule forbids. Omitting the
// key makes such a threshold fail instead. The single exception is ECC, where
// the hardware can positively declare it has no such counter; see EccSupport in
// nvml_dynamic.h. Multi-device keeps the same discipline one level up: a device
// that never reported a key is simply absent from that key's fold (device_fold.h
// treats an absent contribution as an omission, never a zero) and a device
// excluded entirely (setup failed, or it errored mid-run) contributes to no fold
// at all — see combineExitCodes below for what its exclusion does to the exit
// code.
//
// OUTPUT CONTRACT
//   metrics as key=value lines, emitted PERIODICALLY during the run and always
//   before the decision, then one of
//     <KIND>_PASS               exit 0
//     <KIND>_FAIL: <reason>     exit 1
//     <KIND>_SKIP: <reason>     exit 2   not applicable to this hardware
//     <KIND>_ERROR: <reason>    exit 3   unjudged; NOT a hardware verdict

#ifndef GLIMMER_BURNIN_SOAK_CORE_CUH
#define GLIMMER_BURNIN_SOAK_CORE_CUH

#include <cuda_runtime.h>

#include <algorithm>
#include <cmath>
#include <cstdio>
#include <cstdlib>
#include <cstring>
#include <ctime>
#include <functional>
#include <iterator>
#include <string>
#include <vector>

#include "cuda_arch_gate.h"
#include "devlog.h"
#include "device_fold.h"
#include "device_handles.h"
#include "soak_series.h"
#include "hang_watch.h"
#include "load_ramp.h"
#include "kmsg/kmsg_watch.h"
#include "nvml_dynamic.h"
#include "nvlink_health.h"
#include "vram_budget.h"

namespace soak {

// The watch lives in burnin::kmsg (its own header, shared with the ROCm
// engines); aliased here so the uses below read the same as every other
// engine-local name. Without this alias nothing in this namespace could name
// it at all — caught in review before any of the four images ever built.
namespace kmsg = burnin::kmsg;
// Same reason, same fix, for the device-fold header: an unaliased `devices::`
// below would be undeclared inside this namespace and every one of the four
// soak images would fail to build.
namespace devices = burnin::devices;
// And for the memory budget shared with vram-pattern.
namespace vram = burnin::vram;

constexpr int kExitPass = 0;
constexpr int kExitFail = 1;
constexpr int kExitSkip = 2;
// Any exit code that is not 0/1/2 is Error to the operator. 3 is chosen so the
// code is stable and greppable rather than whatever errno-ish value leaks out.
constexpr int kExitError = 3;

// A soak shorter than this proves nothing: the part is still coming up to clock
// and to temperature, so neither the clock floor nor the thermal question has an
// answer yet. A requested duration below the floor is raised to it and the
// adjustment is reported in config_warnings.
constexpr long kMinDurationSeconds = 15;
constexpr long kDefaultDurationSeconds = 900;

// GEMM tile geometry. 256 threads compute a 64x64 output tile, 4x4 per thread,
// over 16-deep K slices. Changing any of these changes the accumulation order,
// which changes the reference bit pattern — harmless within one run, but it
// means a runner image rebuilt with different tiling is not bit-comparable with
// an older one. That is fine: the comparison is always within a single run.
constexpr int kTileM = 64;
constexpr int kTileN = 64;
constexpr int kTileK = 16;
constexpr int kThreadTile = 4;
constexpr int kBlockDim = 16; // 16x16 = 256 threads

// Default problem size. Large enough that the working set (4 x N^2 floats)
// leaves cache and drives the memory system, small enough to fit any accelerator
// this suite targets; shrunk automatically if the device has less free memory.
constexpr int kDefaultMatrixN = 8192;
constexpr int kMinMatrixN = 512;
constexpr int kMaxMatrixN = 32768;

// How often the host checks whether the queued work finished. Short on purpose:
// the GPU is idle between the moment a launch completes and the moment the host
// notices, and a soak that idles a third of its wall time is not a soak. NVML
// sampling happens on its own, much slower, cadence.
constexpr long kPollMillis = 2;

// If the load is not actually executing on the device, the clock and the
// temperature we sampled are not attributable to it and the run is unjudged
// rather than failed.
constexpr double kMinCredibleUtilizationPct = 50.0;

// ── the kind-specific stdout vocabulary ─────────────────────────────────────
//
// Every key ends in '=' and is printed with "%s". That is not a style quirk: it
// means EVERY metric key either runner can emit appears somewhere in its source
// as a `key=` string literal, and soak_contract_test.go greps for exactly that
// to run the whole emitted vocabulary through the operator's real parser. Two
// keys that normalise onto one canonical name would silently discard a
// measurement (parsing is last-occurrence-wins), and that test is what catches
// it before a fleet is gated on the survivor.
struct Keys {
  const char *markerPrefix; // "THERMAL_SOAK" | "GPU_BURN"
  const char *elapsed;
  const char *temp;
  const char *power;
  const char *throttle;
  const char *iterations;
  const char *miscompares;
  const char *tflops;
};

// ── the load ────────────────────────────────────────────────────────────────

// Deterministic fill. The values land in [0.5, 1.5) so that a row's worth of
// products sums to something of order N — comfortably inside FP32's range, with
// no denormals and no cancellation, so the reference is stable for reasons that
// have nothing to do with luck.
__global__ void fillKernel(float *m, size_t total, unsigned int seed) {
  const size_t stride = static_cast<size_t>(gridDim.x) * blockDim.x;
  for (size_t i = static_cast<size_t>(blockIdx.x) * blockDim.x + threadIdx.x; i < total;
       i += stride) {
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
  // +1 pad: without it the transposed A-tile store has every fourth thread on
  // the same bank.
  __shared__ float as[kTileK][kTileM + 1];
  __shared__ float bs[kTileK][kTileN + 1];

  const int tid = threadIdx.y * kBlockDim + threadIdx.x; // 0..255
  const int blockRow = blockIdx.y * kTileM;
  const int blockCol = blockIdx.x * kTileN;

  // A tile is 64 rows x 16 columns; each thread moves one float4.
  const int aRow = tid >> 2;
  const int aCol = (tid & 3) * 4;
  // B tile is 16 rows x 64 columns; each thread moves one float4.
  const int bRow = tid >> 4;
  const int bCol = (tid & 15) * 4;

  float acc[kThreadTile][kThreadTile] = {};

  for (int k0 = 0; k0 < n; k0 += kTileK) {
    const float4 av =
        *reinterpret_cast<const float4 *>(&a[static_cast<size_t>(blockRow + aRow) * n + k0 + aCol]);
    as[aCol + 0][aRow] = av.x;
    as[aCol + 1][aRow] = av.y;
    as[aCol + 2][aRow] = av.z;
    as[aCol + 3][aRow] = av.w;

    const float4 bv =
        *reinterpret_cast<const float4 *>(&b[static_cast<size_t>(k0 + bRow) * n + blockCol + bCol]);
    bs[bRow][bCol + 0] = bv.x;
    bs[bRow][bCol + 1] = bv.y;
    bs[bRow][bCol + 2] = bv.z;
    bs[bRow][bCol + 3] = bv.w;

    __syncthreads();

#pragma unroll
    for (int k = 0; k < kTileK; ++k) {
      float ar[kThreadTile];
      float br[kThreadTile];
#pragma unroll
      for (int i = 0; i < kThreadTile; ++i) ar[i] = as[k][threadIdx.y * kThreadTile + i];
#pragma unroll
      for (int j = 0; j < kThreadTile; ++j) br[j] = bs[k][threadIdx.x * kThreadTile + j];
#pragma unroll
      for (int i = 0; i < kThreadTile; ++i) {
#pragma unroll
        for (int j = 0; j < kThreadTile; ++j) acc[i][j] = fmaf(ar[i], br[j], acc[i][j]);
      }
    }
    __syncthreads();
  }

#pragma unroll
  for (int i = 0; i < kThreadTile; ++i) {
    const int row = blockRow + threadIdx.y * kThreadTile + i;
    const float4 out = make_float4(acc[i][0], acc[i][1], acc[i][2], acc[i][3]);
    *reinterpret_cast<float4 *>(
        &c[static_cast<size_t>(row) * n + blockCol + threadIdx.x * kThreadTile]) = out;
  }
}

// injectKernel corrupts `count` elements of the reference, spread evenly across
// it, by flipping the lowest mantissa bit.
//
// This exists so the DETECTOR can be proven on healthy hardware. A silent-data-
// corruption check that has never once fired is an assertion nobody has tested:
// if the compare kernel were mis-launched, or the counter never read back, the
// runner would report miscompares=0 for the rest of its life and every node in
// the fleet would pass a test that was measuring nothing. Running a soak with
// BURNIN_SOAK_INJECT_MISCOMPARES=N on a known-good part and watching it fail
// with exactly N wrong elements per iteration is the only way to establish that
// the instrument works, and it costs one kernel launch that never runs in
// production.
//
// A run with injection enabled is NOT a hardware verdict, and it says so twice:
// faults_injected is emitted on every run (0 when the knob is unset, so its
// absence from a stored envelope is itself informative), and an injected run
// also carries a config_warnings entry. A verdict recorded from such a run is
// self-labelling rather than silently indistinguishable from a real fault.
__global__ void injectKernel(float *ref, size_t total, long count) {
  const long stride = static_cast<long>(gridDim.x) * blockDim.x;
  for (long i = static_cast<long>(blockIdx.x) * blockDim.x + threadIdx.x; i < count; i += stride) {
    const size_t idx = (total / static_cast<size_t>(count)) * static_cast<size_t>(i);
    if (idx >= total) continue;
    ref[idx] = __uint_as_float(__float_as_uint(ref[idx]) ^ 1u);
  }
}

// Counter slots in the device-side counter block.
enum : int {
  kCounterMiscompares = 0,
  kCounterNonfinite = 1,
  kCounterFirstBadIndex = 2,
  // The reference digest accumulator. Written once, by referenceDigestKernel in
  // setupDevice, and never touched by the load loop.
  kCounterReferenceDigest = 3,
  kCounterSlots = 4,
};

// verifyKernel runs on the GPU so the comparison itself is part of the load
// rather than a host round trip that would idle the part between iterations.
//
// The atomics are on the rare path only: a healthy part takes neither branch, so
// the kernel costs one streaming read of two buffers.
__global__ void verifyKernel(const float *__restrict__ c, const float *__restrict__ ref,
                             size_t total, unsigned long long *counters) {
  const size_t stride = static_cast<size_t>(gridDim.x) * blockDim.x;
  for (size_t i = static_cast<size_t>(blockIdx.x) * blockDim.x + threadIdx.x; i < total;
       i += stride) {
    const float v = c[i];
    if (!isfinite(v)) atomicAdd(&counters[kCounterNonfinite], 1ULL);
    if (__float_as_uint(v) != __float_as_uint(ref[i])) {
      atomicAdd(&counters[kCounterMiscompares], 1ULL);
      atomicMin(&counters[kCounterFirstBadIndex], static_cast<unsigned long long>(i));
    }
  }
}

// referenceDigestKernel digests the reference into one 64-bit value by SUMMING a
// mixed word per element (position and bit pattern), so the result does not
// depend on thread scheduling: integer addition commutes. The mix is the same
// splitmix64 finalizer as devices::mixReferenceWord (device_fold.h), repeated
// here because that header is host-only.
__device__ inline unsigned long long mixReferenceWordDevice(unsigned long long x) {
  x += 0x9E3779B97F4A7C15ULL;
  x = (x ^ (x >> 30)) * 0xBF58476D1CE4E5B9ULL;
  x = (x ^ (x >> 27)) * 0x94D049BB133111EBULL;
  return x ^ (x >> 31);
}

__global__ void referenceDigestKernel(const float *__restrict__ ref, size_t total,
                                      unsigned long long *out) {
  const size_t stride = static_cast<size_t>(gridDim.x) * blockDim.x;
  unsigned long long acc = 0;
  for (size_t i = static_cast<size_t>(blockIdx.x) * blockDim.x + threadIdx.x; i < total;
       i += stride) {
    acc += mixReferenceWordDevice((static_cast<unsigned long long>(__float_as_uint(ref[i])) << 32) ^
                                  static_cast<unsigned long long>(i));
  }
  atomicAdd(out, acc);
}

// ── small helpers ───────────────────────────────────────────────────────────

inline double nowSeconds() {
  timespec ts{};
  clock_gettime(CLOCK_MONOTONIC, &ts);
  return static_cast<double>(ts.tv_sec) + static_cast<double>(ts.tv_nsec) * 1e-9;
}

inline void sleepMillis(long ms) {
  timespec ts{ms / 1000, (ms % 1000) * 1000000L};
  nanosleep(&ts, nullptr);
}

inline std::string configWarnings;

// loadRamp is this process's stepwise load ramp (#761), parsed once in run().
// Inactive — and therefore inert — unless BURNIN_LOAD_RAMP_SECONDS asked for
// one; see load_ramp.h.
inline loadramp::Ramp loadRamp;

inline void warn(const std::string &s) {
  if (!configWarnings.empty()) configWarnings += "; ";
  configWarnings += s;
}

// A list of NVML reads the driver refused, deduplicated. Recorded rather than
// substituted: emitting a sentinel for an unsupported read would be a
// fabricated number that a threshold could not tell from a measured one. On a
// multi-device node every device usually shares one driver, so the same gap is
// discovered once per device; deduplication is what keeps this a capability
// statement about the driver rather than a repeated line per device.
inline std::string unsupportedReads;

inline void noteUnsupported(const char *what) {
  const std::string item(what);
  // A cheap linear scan: this list holds at most a handful of NVML capability
  // names, never one per device.
  size_t pos = 0;
  while (pos < unsupportedReads.size()) {
    size_t comma = unsupportedReads.find(',', pos);
    if (comma == std::string::npos) comma = unsupportedReads.size();
    if (unsupportedReads.compare(pos, comma - pos, item) == 0) return; // already noted
    pos = comma + 1;
  }
  if (!unsupportedReads.empty()) unsupportedReads += ",";
  unsupportedReads += item;
}

// envLong is strict about garbage: a value we cannot parse is a configuration
// error, and guessing a default in its place would run a different test than the
// one that was asked for while reporting success.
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

inline bool envDouble(const char *name, double dflt, double *out, std::string *err) {
  const char *v = std::getenv(name);
  *out = dflt;
  if (v == nullptr || *v == '\0') return true;
  char *end = nullptr;
  const double n = std::strtod(v, &end);
  if (end == v || *end != '\0' || !std::isfinite(n)) {
    *err = std::string(name) + "=\"" + v + "\" is not a number";
    return false;
  }
  *out = n;
  return true;
}

// ── throttle bookkeeping ────────────────────────────────────────────────────

struct ReasonBit {
  unsigned long long bit;
  const char *key;   // ends in '=', see Keys
  const char *label; // for the human-readable reason list
};

inline const ReasonBit kReasonBits[] = {
    {nvmlrt::kReasonGpuIdle, "gpu_idle_samples=", "gpuIdle"},
    {nvmlrt::kReasonApplicationsClocksSetting, "applications_clocks_setting_samples=",
     "applicationsClocksSetting"},
    {nvmlrt::kReasonSwPowerCap, "sw_power_cap_samples=", "swPowerCap"},
    {nvmlrt::kReasonHwSlowdown, "hw_slowdown_samples=", "hwSlowdown"},
    {nvmlrt::kReasonSyncBoost, "sync_boost_samples=", "syncBoost"},
    {nvmlrt::kReasonSwThermalSlowdown, "sw_thermal_slowdown_samples=", "swThermalSlowdown"},
    {nvmlrt::kReasonHwThermalSlowdown, "hw_thermal_slowdown_samples=", "hwThermalSlowdown"},
    {nvmlrt::kReasonHwPowerBrakeSlowdown, "hw_power_brake_samples=", "hwPowerBrake"},
    {nvmlrt::kReasonDisplayClockSetting, "display_clock_setting_samples=", "displayClockSetting"},
};
constexpr int kNumReasonBits = static_cast<int>(sizeof(kReasonBits) / sizeof(kReasonBits[0]));

// PROTECTIVE reasons: the part pulling its own clocks down to survive. These are
// what "the part throttled or tripped" means, and they are what throttleEvents
// counts — the metric a soak profile writes `throttleEvents Equal 0` against.
//
// swPowerCap is deliberately NOT in this set, and that distinction is the whole
// reason the two counters exist separately. Sitting at the board power limit
// under a heavy GEMM is what a healthy accelerator DOES; it is the power
// management working, not the part protecting itself. Counting it here would
// make `throttleEvents Equal 0` fail on every healthy node under real load,
// which is the same class of mistake as gating GB10 on a 90% sustained clock.
// It is still reported, as power_cap_events and sw_power_cap_samples, because a
// part that spends its whole soak power-capped is worth seeing.
constexpr unsigned long long kProtectiveReasons =
    nvmlrt::kReasonHwSlowdown | nvmlrt::kReasonSwThermalSlowdown |
    nvmlrt::kReasonHwThermalSlowdown | nvmlrt::kReasonHwPowerBrakeSlowdown;

constexpr unsigned long long kThermalReasons = nvmlrt::kReasonSwThermalSlowdown |
                                               nvmlrt::kReasonHwThermalSlowdown |
                                               nvmlrt::kReasonHwSlowdown;

constexpr unsigned long long kPowerCapReasons = nvmlrt::kReasonSwPowerCap;

// ── extended NVML telemetry (#652) ──────────────────────────────────────────
//
// The sampler above sees SM/memory clock, GPU temperature, power, utilisation and
// the INSTANTANEOUS throttle mask at one sample interval, so a protective event
// that starts and ends between two samples is invisible to it. This block adds
// what NVML keeps for itself: memory temperature, the thermal margin to the
// nearest slowdown threshold, fan speed, the driver's own cumulative
// violation-time counters (which do not miss a short event, because the driver
// integrates them), the PCIe link as trained against what it could train to, the
// PCIe replay counter, and the enforced power limit against the default.
//
// Every read is optional and resolved at runtime (nvml_dynamic.h). Three
// outcomes, kept apart on purpose:
//   Ok           a measurement: reported.
//   Unsupported  the driver, or its absent entry point, has nothing to report:
//                declared "n/a" when EVERY device said so, so a gate written
//                RequiredIfMeasurable is not evaluated rather than failed.
//   Failed       we could not look (a lost GPU, an unexpected error): omitted,
//                so a threshold on it fails closed.
// A 0 that was never measured is never printed.
struct ReadState {
  long ok = 0, unsupported = 0, failed = 0;
  void note(nvmlrt::Read r) {
    if (r == nvmlrt::Read::Ok) ok++;
    else if (r == nvmlrt::Read::Unsupported) unsupported++;
    else failed++;
  }
  // A read the driver has said it cannot answer is not retried every sample;
  // NOT_SUPPORTED does not become supported mid-soak. A transient failure is.
  bool worthTrying() const { return ok > 0 || unsupported == 0; }
  // True only when nothing was ever measured and every answer was "nothing to
  // report": the sole state in which "n/a" is a positive claim.
  bool declaredUnsupported() const { return ok == 0 && failed == 0 && unsupported > 0; }
};

enum TeleSource {
  kSrcMemTemp,
  kSrcMargin,
  kSrcFan,
  kSrcPcieLink,
  kSrcPowerLimit,
  kSrcReplay,
  kSrcViolPower,
  kSrcViolThermal,
  kSrcViolBoard,
  kSrcViolReliability,
  kNumTeleSources,
};

// A driver counter that is cumulative since driver load, reported as a delta
// over THIS device's own load window: read at the window's start and again at
// every report. A counter that went backwards (a driver reload) is not a delta.
struct TeleCounter {
  bool haveStart = false;
  double start = 0.0;
  bool haveDelta = false;
  double delta = 0.0;
};

struct Telemetry {
  ReadState src[kNumTeleSources];

  double memTempMaxC = 0.0;
  int marginMinC = 0;

  bool fanCountKnown = false;
  std::vector<double> fanPeakPct; // per fan, in index order

  unsigned int pcieGenMin = 0, pcieWidthMin = 0; // trained, worst seen under load
  bool pcieMaxKnown = false;
  unsigned int pcieGenMax = 0, pcieWidthMax = 0; // what the link could train to

  bool haveDefaultLimit = false;
  ReadState defaultLimitState;
  double defaultLimitW = 0.0;
  double enforcedMinW = 0.0;

  TeleCounter ctr[kNumTeleSources]; // only kSrcReplay and kSrcViol* are used
  // A device whose window is over stops moving: later reports (sequential mode
  // reports finished devices while the next one runs) must not extend its delta.
  bool endFrozen = false;
};

inline nvmlrt::Read combineReads(nvmlrt::Read a, nvmlrt::Read b) {
  if (a == nvmlrt::Read::Failed || b == nvmlrt::Read::Failed) return nvmlrt::Read::Failed;
  if (a == nvmlrt::Read::Unsupported || b == nvmlrt::Read::Unsupported) return nvmlrt::Read::Unsupported;
  return nvmlrt::Read::Ok;
}

inline nvmlrt::Read readUint(nvmlrt::Return (*fn)(nvmlrt::Device, unsigned int *), nvmlrt::Device dev,
                             unsigned int *out) {
  if (fn == nullptr) return nvmlrt::Read::Unsupported;
  return nvmlrt::classify(fn(dev, out));
}

// noteRead records one outcome and, the first time a source is refused outright,
// names it in nvml_unsupported= like every other optional read.
inline void noteRead(ReadState *st, nvmlrt::Read r, const char *name) {
  st->note(r);
  if (r == nvmlrt::Read::Unsupported && st->ok == 0) noteUnsupported(name);
}

constexpr int kMaxFansRead = 64;

// teleSample takes the per-sample reads: the ones whose peak or floor matters.
inline void teleSample(const nvmlrt::Library &nvml, nvmlrt::Device dev, Telemetry *t) {
  using nvmlrt::Read;

  if (ReadState &st = t->src[kSrcMemTemp]; st.worthTrying()) {
    const unsigned id = nvmlrt::kFieldMemoryTemp;
    double v = 0.0;
    Read r = Read::Unsupported;
    nvml.readFields(dev, 1, &id, &v, &r);
    noteRead(&st, r, "memTemp");
    if (r == Read::Ok) t->memTempMaxC = st.ok == 1 ? v : std::max(t->memTempMaxC, v);
  }

  if (ReadState &st = t->src[kSrcMargin]; st.worthTrying()) {
    Read r = Read::Unsupported;
    nvmlrt::MarginTemperature mt{nvmlrt::kMarginTemperatureVersion, 0};
    if (nvml.deviceGetMarginTemperature != nullptr) {
      r = nvmlrt::classify(nvml.deviceGetMarginTemperature(dev, &mt));
    }
    noteRead(&st, r, "thermalMargin");
    if (r == Read::Ok) {
      t->marginMinC = st.ok == 1 ? mt.marginTemperature : std::min(t->marginMinC, mt.marginTemperature);
    }
  }

  if (ReadState &st = t->src[kSrcFan]; st.worthTrying()) {
    if (!t->fanCountKnown) {
      unsigned int n = 0;
      Read r = nvml.deviceGetFanSpeed_v2 == nullptr ? Read::Unsupported
                                                    : readUint(nvml.deviceGetNumFans, dev, &n);
      // A part that reports zero fans has positively said it has nothing to read.
      if (r == Read::Ok && n == 0) r = Read::Unsupported;
      if (r == Read::Ok) {
        t->fanCountKnown = true;
        t->fanPeakPct.assign(std::min<unsigned int>(n, kMaxFansRead), 0.0);
      } else {
        noteRead(&st, r, "fanSpeed");
      }
    }
    if (t->fanCountKnown) {
      std::vector<double> now(t->fanPeakPct.size(), 0.0);
      Read all = Read::Ok;
      for (size_t i = 0; i < now.size() && all == Read::Ok; ++i) {
        unsigned int pct = 0;
        if (nvml.deviceGetFanSpeed_v2 == nullptr) {
          all = Read::Unsupported;
        } else {
          all = nvmlrt::classify(nvml.deviceGetFanSpeed_v2(dev, static_cast<unsigned int>(i), &pct));
        }
        now[i] = pct;
      }
      noteRead(&st, all, "fanSpeed");
      if (all == Read::Ok) {
        for (size_t i = 0; i < now.size(); ++i) t->fanPeakPct[i] = std::max(t->fanPeakPct[i], now[i]);
      }
    }
  }

  if (ReadState &st = t->src[kSrcPcieLink]; st.worthTrying()) {
    unsigned int gen = 0, width = 0;
    const Read r = combineReads(readUint(nvml.deviceGetCurrPcieLinkGeneration, dev, &gen),
                                readUint(nvml.deviceGetCurrPcieLinkWidth, dev, &width));
    noteRead(&st, r, "pcieLink");
    if (r == Read::Ok) {
      t->pcieGenMin = st.ok == 1 ? gen : std::min(t->pcieGenMin, gen);
      t->pcieWidthMin = st.ok == 1 ? width : std::min(t->pcieWidthMin, width);
      if (!t->pcieMaxKnown) {
        unsigned int mg = 0, mw = 0;
        if (combineReads(readUint(nvml.deviceGetMaxPcieLinkGeneration, dev, &mg),
                         readUint(nvml.deviceGetMaxPcieLinkWidth, dev, &mw)) == Read::Ok) {
          t->pcieMaxKnown = true;
          t->pcieGenMax = mg;
          t->pcieWidthMax = mw;
        }
      }
    }
  }

  if (ReadState &st = t->src[kSrcPowerLimit]; st.worthTrying()) {
    unsigned int mw = 0;
    const Read r = readUint(nvml.deviceGetEnforcedPowerLimit, dev, &mw);
    noteRead(&st, r, "enforcedPowerLimit");
    if (r == Read::Ok) {
      const double w = mw / 1000.0;
      t->enforcedMinW = st.ok == 1 ? w : std::min(t->enforcedMinW, w);
    }
    if (!t->haveDefaultLimit && t->defaultLimitState.worthTrying()) {
      unsigned int dmw = 0;
      const Read dr = readUint(nvml.deviceGetPowerManagementDefaultLimit, dev, &dmw);
      noteRead(&t->defaultLimitState, dr, "defaultPowerLimit");
      if (dr == Read::Ok) {
        t->haveDefaultLimit = true;
        t->defaultLimitW = dmw / 1000.0;
      }
    }
  }
}

// The cumulative counters and the field each is read from. Violation times are
// nanoseconds the clock spent held below its requested value for that reason.
// Thermal uses the software-thermal-slowdown field, which is the replacement
// NVIDIA's header names for the deprecated thermal violation query.
inline const struct {
  TeleSource src;
  unsigned field;
  const char *name;
} kViolationFields[] = {
    {kSrcViolPower, nvmlrt::kFieldPerfPolicyPower, "powerViolationTime"},
    {kSrcViolThermal, nvmlrt::kFieldClocksEventReasonSwThermSlowdown, "thermalViolationTime"},
    {kSrcViolBoard, nvmlrt::kFieldPerfPolicyBoardLimit, "boardLimitViolationTime"},
    {kSrcViolReliability, nvmlrt::kFieldPerfPolicyReliability, "reliabilityViolationTime"},
};
constexpr int kNumViolationFields = 4;

// teleReadCounters reads the cumulative counters once. With start=true it
// records the baseline; otherwise it turns the reading into a delta.
inline void teleReadCounters(const nvmlrt::Library &nvml, nvmlrt::Device dev, Telemetry *t, bool start) {
  using nvmlrt::Read;
  unsigned ids[nvmlrt::Library::kMaxFields];
  double v[nvmlrt::Library::kMaxFields];
  Read r[nvmlrt::Library::kMaxFields];
  for (int i = 0; i < kNumViolationFields; ++i) ids[i] = kViolationFields[i].field;
  nvml.readFields(dev, kNumViolationFields, ids, v, r);

  auto apply = [&](TeleSource src, Read rd, double value, const char *name) {
    TeleCounter &c = t->ctr[src];
    if (start) {
      if (rd == Read::Ok) {
        c.haveStart = true;
        c.start = value;
      } else {
        noteRead(&t->src[src], rd, name);
      }
      return;
    }
    if (!c.haveStart) return;
    if (rd == Read::Ok && value >= c.start) {
      c.haveDelta = true;
      c.delta = value - c.start;
      t->src[src].note(Read::Ok);
    } else {
      // Backwards means the counter was reset under us; that is not a delta.
      noteRead(&t->src[src], rd == Read::Ok ? Read::Failed : rd, name);
    }
  };

  for (int i = 0; i < kNumViolationFields; ++i) {
    apply(kViolationFields[i].src, r[i], v[i], kViolationFields[i].name);
  }
  unsigned int replay = 0;
  const Read rr = readUint(nvml.deviceGetPcieReplayCounter, dev, &replay);
  apply(kSrcReplay, rr, replay, "pcieReplay");
}

// teleValues adds what was measured to one device's report. A source that never
// produced a reading adds nothing: absence is not a zero.
inline void teleValues(const Telemetry &t, devices::DeviceReport *r) {
  if (t.src[kSrcMemTemp].ok > 0) r->values["peak_mem_temp_c"] = t.memTempMaxC;
  if (t.src[kSrcMargin].ok > 0) r->values["min_thermal_margin_c"] = t.marginMinC;
  if (t.src[kSrcFan].ok > 0) {
    double peak = 0.0;
    // Per fan, for the per-device artifact: the folded key below is the worst fan.
    for (size_t i = 0; i < t.fanPeakPct.size(); ++i) {
      r->values["fan_" + std::to_string(i) + "_peak_speed_pct"] = t.fanPeakPct[i];
      peak = std::max(peak, t.fanPeakPct[i]);
    }
    r->values["peak_fan_speed_pct"] = peak;
  }
  if (t.src[kSrcPcieLink].ok > 0) {
    r->values["min_pcie_link_gen"] = t.pcieGenMin;
    r->values["min_pcie_link_width"] = t.pcieWidthMin;
    if (t.pcieMaxKnown) {
      r->values["max_pcie_link_gen"] = t.pcieGenMax;
      r->values["max_pcie_link_width"] = t.pcieWidthMax;
    }
  }
  if (t.src[kSrcPowerLimit].ok > 0) {
    r->values["enforced_power_limit_w"] = t.enforcedMinW;
    if (t.haveDefaultLimit) {
      r->values["default_power_limit_w"] = t.defaultLimitW;
      if (t.defaultLimitW > 0.0) r->values["power_limit_ratio_pct"] = 100.0 * t.enforcedMinW / t.defaultLimitW;
    }
  }
  if (t.ctr[kSrcReplay].haveDelta) r->values["pcie_replay_count"] = t.ctr[kSrcReplay].delta;
  static const struct {
    TeleSource src;
    const char *key;
  } kViolationKeys[] = {
      {kSrcViolPower, "power_violation_s"},
      {kSrcViolThermal, "thermal_violation_s"},
      {kSrcViolBoard, "board_limit_violation_s"},
      {kSrcViolReliability, "reliability_violation_s"},
  };
  for (const auto &k : kViolationKeys) {
    if (t.ctr[k.src].haveDelta) r->values[k.key] = t.ctr[k.src].delta / 1e9;
  }
}

// How the telemetry keys fold across devices. Directions are the registry's
// (pkg/contract), checked by runners/devicefold_test.go; the three max_/default
// entries are Last across windows there, so their direction is the engine's: the
// smaller capability or budget is the worse one.
inline const devices::FoldRule kTelemetryFold[] = {
    {"peak_mem_temp_c", devices::Fold::Max},
    {"min_thermal_margin_c", devices::Fold::Min},
    {"peak_fan_speed_pct", devices::Fold::Max},
    {"power_violation_s", devices::Fold::Sum},
    {"thermal_violation_s", devices::Fold::Sum},
    {"board_limit_violation_s", devices::Fold::Sum},
    {"reliability_violation_s", devices::Fold::Sum},
    {"min_pcie_link_gen", devices::Fold::Min},
    {"min_pcie_link_width", devices::Fold::Min},
    {"max_pcie_link_gen", devices::Fold::Min},
    {"max_pcie_link_width", devices::Fold::Min},
    {"pcie_replay_count", devices::Fold::Sum},
    {"enforced_power_limit_w", devices::Fold::Min},
    {"default_power_limit_w", devices::Fold::Min},
    {"power_limit_ratio_pct", devices::Fold::Min},
};

struct Samples {
  long n = 0;

  double smSum = 0.0;
  unsigned int smMin = 0xFFFFFFFFu;
  unsigned int smMax = 0;

  long memN = 0;
  double memSum = 0.0;

  long tempN = 0;
  double tempSum = 0.0;
  double tempMax = 0.0;

  long powerN = 0;
  double powerSum = 0.0;
  double powerMax = 0.0;

  // On-phase samples only; see soakseries::UtilTally.
  soakseries::UtilTally util;

  long reasonsN = 0;
  unsigned long long reasonMask = 0;
  long reasonCount[kNumReasonBits] = {0};
  long protectedSamples = 0;
  long throttleEvents = 0; // transitions into a protective state, not sample counts
  long powerCapEvents = 0;
  bool prevProtected = false;
  bool prevPowerCapped = false;

  // The INSTANTANEOUS last-read value from the most recent successful sample,
  // as distinct from every field above, which is a running statistic over the
  // WHOLE run. Consumed by power-swing's duty-cycle bookkeeping, which needs
  // "what did this one sample say" rather than a cumulative mean/min/max —
  // these fields are additive and read by nobody else; every existing kind's
  // assertions are unaffected. Set unconditionally in takeSample(), in the
  // same already-guarded blocks where the running statistics are updated, so
  // they inherit the identical honest-degradation behaviour (never updated
  // from a failed read).
  unsigned int lastSm = 0;
  double lastPowerW = 0.0;
  unsigned long long lastReasonMask = 0;
  // Whether each optional read succeeded ON THE LATEST sample, so the series
  // below records a field only when this sample actually read it (#546).
  bool lastTempOk = false;
  double lastTempC = 0.0;
  bool lastPowerOk = false;
  bool lastMaskOk = false;

  // The bounded per-sample record, emitted as telemetry.jsonl (#546) and the
  // input to the steady-state drift (#547). See soak_series.h.
  soakseries::Series series;

  // The reads NVML keeps for itself, beyond the sampled ones above (#652).
  Telemetry tele;

  double mean(double sum, long count) const { return count > 0 ? sum / count : 0.0; }
};

// Which optional NVML reads are still believed to work. A read the driver
// refuses disables that field for the rest of the run rather than being retried
// every sample; NOT_SUPPORTED does not become supported mid-soak.
struct SamplerState {
  bool mem = true;
  bool temp = true;
  bool power = true;
  bool util = true;
  bool reasons = true;
};

inline void takeSample(const nvmlrt::Library &nvml, nvmlrt::Device dev, Samples *s,
                       SamplerState *ok, bool loadOn = true) {
  unsigned int sm = 0;
  if (nvml.deviceGetClockInfo(dev, nvmlrt::kClockSM, &sm) != nvmlrt::kSuccess) return;

  s->n++;
  s->lastTempOk = s->lastPowerOk = s->lastMaskOk = false;
  s->smSum += sm;
  s->smMax = std::max(s->smMax, sm);
  s->smMin = std::min(s->smMin, sm);
  s->lastSm = sm;

  if (ok->temp && nvml.deviceGetTemperature != nullptr) {
    unsigned int t = 0;
    if (nvml.deviceGetTemperature(dev, nvmlrt::kTemperatureGpu, &t) == nvmlrt::kSuccess) {
      s->tempN++;
      s->tempSum += t;
      s->tempMax = std::max(s->tempMax, static_cast<double>(t));
      s->lastTempOk = true;
      s->lastTempC = t;
    } else {
      ok->temp = false;
      noteUnsupported("temperature");
    }
  }

  if (ok->mem) {
    unsigned int mem = 0;
    if (nvml.deviceGetClockInfo(dev, nvmlrt::kClockMem, &mem) == nvmlrt::kSuccess) {
      s->memN++;
      s->memSum += mem;
    } else {
      ok->mem = false;
      noteUnsupported("memClock");
    }
  }

  if (ok->power && nvml.deviceGetPowerUsage != nullptr) {
    unsigned int mw = 0;
    if (nvml.deviceGetPowerUsage(dev, &mw) == nvmlrt::kSuccess) {
      const double w = mw / 1000.0;
      s->powerN++;
      s->powerSum += w;
      s->powerMax = std::max(s->powerMax, w);
      s->lastPowerW = w;
      s->lastPowerOk = true;
    } else {
      ok->power = false;
      noteUnsupported("powerDraw");
    }
  }

  if (ok->util && nvml.deviceGetUtilizationRates != nullptr) {
    nvmlrt::Utilization u{0, 0};
    if (nvml.deviceGetUtilizationRates(dev, &u) == nvmlrt::kSuccess) {
      s->util.add(u.gpu, u.memory, loadOn);
    } else {
      ok->util = false;
      noteUnsupported("utilization");
    }
  }

  if (ok->reasons && nvml.deviceGetCurrentClocksThrottleReasons != nullptr) {
    unsigned long long mask = 0;
    if (nvml.deviceGetCurrentClocksThrottleReasons(dev, &mask) == nvmlrt::kSuccess) {
      s->reasonsN++;
      s->reasonMask |= mask;
      s->lastReasonMask = mask;
      s->lastMaskOk = true;
      for (int i = 0; i < kNumReasonBits; ++i) {
        if ((mask & kReasonBits[i].bit) != 0) s->reasonCount[i]++;
      }
      const bool prot = (mask & kProtectiveReasons) != 0;
      if (prot) s->protectedSamples++;
      if (prot && !s->prevProtected) s->throttleEvents++;
      s->prevProtected = prot;

      const bool capped = (mask & kPowerCapReasons) != 0;
      if (capped && !s->prevPowerCapped) s->powerCapEvents++;
      s->prevPowerCapped = capped;
    } else {
      ok->reasons = false;
      noteUnsupported("throttleReasons");
    }
  }

  teleSample(nvml, dev, &s->tele);
}

// ── the duty cycle (power-swing only) ───────────────────────────────────────
//
// DutyCycle is ADDITIVE: `run()` and `runActiveDevices()` both take it as a
// trailing pointer defaulting to nullptr, so thermal-soak and gpu-burn — whose
// call sites never pass one — are provably unaffected. It exists to answer a
// question thermal-soak cannot: thermal-soak holds a SUSTAINED load and catches
// a cooling fault; it says nothing about a fast load STEP, which is what finds
// a VRM that cannot keep up or a PSU that sags when the board ramps. power-swing
// alternates the load on a period and watches what happens in the seconds right
// after each ramp.
//
// A phase decision, in nowSeconds()'s CLOCK_MONOTONIC timebase: whether the
// load is on at the instant asked about, when that phase ends, and when it
// was SCHEDULED to begin — which is what a step's lateness is measured from.
struct DutyPhase {
  bool on = false;
  double until = 0.0;
  double edge = 0.0;
};

struct DutyCycle {
  double onSeconds = 10;
  double offSeconds = 10;
  double rampWindowSeconds = 3; // how long after a ramp starts counts as "post-ramp"

  // Rack synchronisation (#686), also additive. Empty means the legacy
  // schedule: every device toggles on its own clock, relative to its own
  // start. Set, the phase at any instant is ASKED of this function instead,
  // which is how power-swing places every node's steps on one shared
  // wall-clock grid the operator stamped — the grid's arithmetic lives in
  // power-swing's own CUDA-free sync_schedule.h, where it is unit-tested,
  // rather than here. Each OFF->ON flip then also records how late it was
  // against the scheduled edge (sync_step_lag_*).
  std::function<DutyPhase(double now)> schedule;
  // Under a schedule, a device may come up before the shared start and sit
  // OFF until it. Its measurement window is counted from here rather than
  // from its own start, so the wait does not eat the requested duration.
  double windowStart = 0.0;

  // Group scope: power-swing's rack start barrier (rack_barrier.h). Empty at
  // Node scope. Set, run() calls it ONCE, after every device is set up and
  // idle and before any load starts; an error it returns makes the run an
  // Error, because a rank that could not meet the others stepped nothing. The
  // caller's gate is expected to set `schedule` (and `windowStart`) to the
  // grid the barrier agreed, which initDutyPhase then reads.
  std::function<std::string()> startGate;
};

// initDutyPhase sets a device's first phase. Legacy: ON, for one onSeconds
// from its own start. Scheduled: whatever the schedule says at this instant —
// normally OFF until the shared start.
inline void initDutyPhase(bool *dutyOn, double *dutyPhaseUntil, double *warmupUntil, double *deadline,
                          double started, double windowS, const DutyCycle *duty) {
  if (duty == nullptr) return;
  if (!duty->schedule) {
    *dutyPhaseUntil = started + duty->onSeconds;
    return;
  }
  const DutyPhase ph = duty->schedule(started);
  *dutyOn = ph.on;
  *dutyPhaseUntil = ph.until;
  if (duty->windowStart > started) {
    *warmupUntil += duty->windowStart - started;
    *deadline = duty->windowStart + windowS;
  }
}

// ── what the engine hands back ──────────────────────────────────────────────
//
// The fold across devices: every field below is the WORST device's reading for
// a gated metric, or the SUM for a windowed counter, or the first device's for
// an identity/wall-clock field — see the FoldRule direction each kind declares
// (kDeviceFold in thermal_soak.cu / gpu_burn.cu) and docs/dev/multi-device.md.
// A single-device node folds a list of one, so every field means exactly what
// it always has on such a node.
struct Measurement {
  double elapsedS = 0.0;
  long iterations = 0;

  // correctnessKnown: at least one device completed an iteration and reported
  // its comparison, so miscompares and nonfinite are counts somebody made. A
  // run in which no device ran (every device MIG-enabled, or every one failed
  // setup) prints neither: a 0 there would be a clean result nobody measured.
  bool correctnessKnown = false;
  unsigned long long miscompares = 0;
  unsigned long long nonfinite = 0;
  // Iterations in which at least one element differed. One corrupted region
  // produces many miscompares and a single incident, so the two numbers answer
  // different questions: "how much of the result was wrong" and "how often did
  // the part go wrong". Device 0's count (Once): not part of the registry's
  // gated vocabulary, so it is evidence about one representative device rather
  // than a fold.
  long sdcDetections = 0;

  bool clockKnown = false;
  double sustainedClockPct = 0.0;

  bool tempKnown = false;
  double peakTempC = 0.0;
  double meanTempC = 0.0; // device 0's mean; evidence, not folded

  bool powerKnown = false;
  double peakPowerW = 0.0;

  bool throttleKnown = false;
  long throttleEvents = 0;
  long powerCapEvents = 0; // device 0's; evidence, not folded
  unsigned long long reasonMask = 0; // device 0's; evidence, not folded

  bool utilKnown = false;
  double meanUtilPct = 0.0; // device 0's; evidence, not folded

  // The NODE's ECC support, folded by eccSupportOf: Absent or Present only
  // when every folded device said so.
  nvmlrt::EccSupport eccSupport = nvmlrt::kEccUnknown;
  bool eccKnown = false; // a real delta was computed on at least one device
  // eccEveryDevice: every folded device reported its ECC delta, so the folded
  // counts describe the node and may be printed. eccKnown alone still feeds a
  // runner's own uncorrected-ECC Fail: a count from some devices proves a
  // fault on those, and can never prove the rest clean.
  bool eccEveryDevice = false;
  unsigned long long eccErrors = 0;      // eccCorrected + eccUncorrected
  unsigned long long eccCorrected = 0;   // window delta of the volatile corrected counter
  unsigned long long eccUncorrected = 0; // window delta of the volatile uncorrected counter

  bool sustainedTflopsKnown = false;
  double sustainedTflops = 0.0;

  // xidAvailable mirrors host-health's xid_source: true only when /dev/kmsg
  // could be opened and positioned. xidCount and haveLastXidCode are then a
  // real measurement (possibly zero); when false, nothing below is a
  // measurement at all and must not be printed — see kmsg/kmsg_watch.h. This
  // watch is process-wide, not per device: /dev/kmsg is one kernel log for the
  // whole node, so it is opened once regardless of deviceCount.
  bool xidAvailable = false;
  bool xidDropped = false;
  long xidCount = 0;
  bool haveLastXidCode = false;
  long lastXidCode = 0;
  std::string xidUnavailableReason;
  // Signature-table findings (kmsg/kernsig_table.h). A fatal line attributed to
  // a device under test is a runner-level Fail; one on another device is
  // recorded only. xidFatalLabel names every fatal line by PCI address.
  long xidFatalOnTest = 0;
  long xidFatalElsewhere = 0;
  std::string xidFatalLabel;
  // NVSwitch SXid lines the signature table classes sxid_fatal, on any switch
  // (#679). An SXid names a switch, never a GPU, so it is in neither count
  // above; the load runs over that switch fabric all the same, and the run
  // fails on one, as p2p-link-soak does. Printed as sxid_fatal_count with
  // xid_fatal_count's discipline.
  long sxidFatal = 0;
  // The tally's aggregates, the host table's per-class counters, the first
  // classified lines and the resume point, pre-rendered by kmsg::EvidenceLines
  // in the key=value spelling host-health emits. Printed only for a window that
  // was watched start to finish, exactly like xid_count.
  std::string kmsgEvidence;

  // Duty-cycle evidence (power-swing only). ALL of it stays at its zero value
  // for thermal-soak and gpu-burn, whose runs never pass a DutyCycle — that is
  // what keeps this block additive rather than merely unused.
  bool dutyCycleKnown = false; // true only when duty != nullptr was actually used
  long swingTransitions = 0;  // Fold::Once — identical across devices by construction (same wall clock)
  bool swingRampClockKnown = false;
  double swingWorstPostRampClockPct = 0.0; // Fold::Min
  bool swingRampPowerKnown = false;
  double swingPeakRampPowerW = 0.0; // Fold::Max
  long swingNewThrottleEvents = 0;  // Fold::Sum
};

// ── terminal output ─────────────────────────────────────────────────────────
//
// Markers are printed LAST, after every metric, so that a failing or erroring
// run still yields its evidence. pkg/runner takes the final non-key=value line
// as the message, which is exactly the marker.

inline int emitMarker(const Keys &k, const char *suffix, const std::string &reason, int code) {
  if (reason.empty()) {
    std::printf("%s%s\n", k.markerPrefix, suffix);
  } else {
    std::printf("%s%s: %s\n", k.markerPrefix, suffix, burnin::devices::sanitizeValue(reason).c_str());
  }
  std::fflush(stdout);
  return code;
}

inline int pass(const Keys &k) { return emitMarker(k, "_PASS", "", kExitPass); }
inline int fail(const Keys &k, const std::string &r) { return emitMarker(k, "_FAIL", r, kExitFail); }
inline int skip(const Keys &k, const std::string &r) { return emitMarker(k, "_SKIP", r, kExitSkip); }
inline int errored(const Keys &k, const std::string &r) {
  return emitMarker(k, "_ERROR", r, kExitError);
}

inline void emitCommon() {
  if (!unsupportedReads.empty()) {
    std::printf("nvml_unsupported=%s\n", burnin::devices::sanitizeValue(unsupportedReads).c_str());
    // Counted as well as listed, so a profile can gate on "the driver answered
    // every question we asked" without parsing a string.
    long count = 1;
    for (char ch : unsupportedReads) {
      if (ch == ',') count++;
    }
    std::printf("unsupported_reads=%ld\n", count);
  }
  if (!configWarnings.empty()) std::printf("config_warnings=%s\n", burnin::devices::sanitizeValue(configWarnings).c_str());
  std::fflush(stdout);
}

// emitMeasurement prints the whole acceptance-relevant metric block.
//
// It is called PERIODICALLY during the soak as well as at the end, and that is
// load-bearing rather than cosmetic. Parsing is last-occurrence-wins, so a log
// truncated at any point — a pod killed at its deadline, a mid-run checkpoint
// delivery, an engineer tailing stdout — still parses into a complete, coherent
// snapshot of the soak so far instead of into nothing at all. A soak that only
// reports at the end has no evidence for the case where it never reaches the
// end, which is precisely the case worth having evidence for.
inline void emitMeasurement(const Keys &k, const Measurement &m, long seq) {
  std::printf("snapshot_seq=%ld\n", seq);
  std::printf("%s%.2f\n", k.elapsed, m.elapsedS);
  std::printf("%s%ld\n", k.iterations, m.iterations);
  if (m.correctnessKnown) {
    std::printf("%s%llu\n", k.miscompares, m.miscompares);
    std::printf("sdc_detections=%ld\n", m.sdcDetections);
    std::printf("nonfinite_count=%llu\n", m.nonfinite);
  }
  if (m.sustainedTflopsKnown) std::printf("%s%.3f\n", k.tflops, m.sustainedTflops);
  if (m.clockKnown) std::printf("sustained_clock_pct=%.2f\n", m.sustainedClockPct);
  if (m.tempKnown) {
    std::printf("%s%.1f\n", k.temp, m.peakTempC);
    std::printf("mean_temp_c=%.1f\n", m.meanTempC);
  }
  if (m.powerKnown) std::printf("%s%.2f\n", k.power, m.peakPowerW);
  if (m.throttleKnown) {
    std::printf("%s%ld\n", k.throttle, m.throttleEvents);
    std::printf("power_cap_events=%ld\n", m.powerCapEvents);
  }
  // ECC is the one counter a runner may declare UNMEASURABLE rather than omit,
  // and only when the part itself said it has no ECC subsystem. See EccSupport.
  // Both branches hold only when EVERY device agreed (eccSupportOf): a board
  // whose devices differ, or one whose ECC could not be read, prints neither,
  // so a gate on the keys fails closed.
  if (m.eccSupport == nvmlrt::kEccAbsent) {
    std::printf("ecc_errors=n/a\n");
    std::printf("ecc_corrected=n/a\n");
    std::printf("ecc_uncorrected=n/a\n");
  } else if (m.eccSupport == nvmlrt::kEccPresent && m.eccEveryDevice && m.eccKnown) {
    std::printf("ecc_errors=%llu\n", m.eccErrors);
    std::printf("ecc_corrected=%llu\n", m.eccCorrected);
    std::printf("ecc_uncorrected=%llu\n", m.eccUncorrected);
  }
  // xid_source is printed unconditionally, exactly as host-health does: it is
  // the label a reader checks FIRST when xid_count is absent, to tell "nothing
  // happened" from "nothing was watched".
  std::printf("xid_source=%s\n", m.xidAvailable ? "kmsg" : "none");
  // xid_windows_watched is the coverage self-report: 1 when this window was
  // watched START TO FINISH, 0 otherwise — always printed, because both values
  // are positively established facts about the PROBE (like faults_injected),
  // not measurements of the hardware. It exists for the segmented case:
  // foldMetrics keeps a metric if ANY segment reported it, so a soak whose
  // segment 300 lost its watch still sums the other segments' honest zeros
  // into an xidEvents the gate would accept — while this key, Sum-aggregated,
  // then reads 671 of 672, and a profile pairing `xidEvents Equal 0` with
  // `xidWindowsWatched GreaterThanOrEqual <segments>` certifies only a soak
  // every window of which was actually observed.
  const bool xidClean = m.xidAvailable && !m.xidDropped;
  std::printf("xid_windows_watched=%d\n", xidClean ? 1 : 0);
  if (xidClean) {
    // A genuine, POSITIVE measurement even at zero — this probe watched the
    // whole window and nothing NVRM:Xid-shaped appeared in it, which is
    // exactly as reportable as throttle_count=0 is when the driver answered
    // and had nothing to report.
    std::printf("xid_count=%ld\n", m.xidCount);
    // The code only when a code was actually EXTRACTED. dcgm-diag prints 0
    // for "none" because its device register genuinely reads 0; this runner
    // has no register, so a printed 0 would be a value nobody measured —
    // both for a quiet window (nothing to say) and for the nastier case of a
    // counted Xid whose line shape defeated extraction, where 0 would
    // positively claim "none" about an event the same result counts.
    if (m.haveLastXidCode) std::printf("last_xid_code=%ld\n", m.lastXidCode);
    std::fputs(m.kmsgEvidence.c_str(), stdout);
  } else if (m.xidAvailable) {
    // The watch ran but a drain wrapped (EPIPE), errored, or was cut at its
    // bound: the tally is a FLOOR over a window with unread gaps, which is
    // not a measurement a threshold could honestly be written against —
    // host-health discards and omits in exactly this case, and so does this.
    // What was positively established still goes on the record: the drop
    // itself, and any code that was extracted before it.
    std::printf("xid_log_dropped=1\n");
    if (m.haveLastXidCode) std::printf("last_xid_code=%ld\n", m.lastXidCode);
  } else if (!m.xidUnavailableReason.empty()) {
    std::printf("xid_source_detail=%s\n", burnin::devices::sanitizeValue(m.xidUnavailableReason).c_str());
  }
  // Fatal lines by the signature table. Printed with the same discipline as
  // xid_count: a number only from a clean watch (zero included), or when a
  // fatal line was positively seen even through a drop, where it is a floor.
  if (xidClean || m.xidFatalOnTest > 0 || m.xidFatalElsewhere > 0) {
    std::printf("xid_fatal_count=%ld\n", m.xidFatalOnTest);
    std::printf("xid_fatal_other_devices=%ld\n", m.xidFatalElsewhere);
    if (!m.xidFatalLabel.empty()) std::printf("kernel_fatal_devices=%s\n", burnin::devices::sanitizeValue(m.xidFatalLabel).c_str());
  }
  // A fatal NVSwitch SXid (#679): the same discipline, so a gate on it fails
  // closed when the window was not watched cleanly and none was read.
  if (xidClean || m.sxidFatal > 0) std::printf("sxid_fatal_count=%ld\n", m.sxidFatal);
  // Duty-cycle evidence (power-swing only). thermal-soak and gpu-burn never
  // set dutyCycleKnown, so none of this block ever prints for them.
  if (m.dutyCycleKnown) {
    std::printf("swing_transitions=%ld\n", m.swingTransitions);
    if (m.swingRampClockKnown) {
      std::printf("swing_worst_post_ramp_clock_pct=%.2f\n", m.swingWorstPostRampClockPct);
    }
    if (m.swingRampPowerKnown) std::printf("swing_peak_ramp_power_w=%.2f\n", m.swingPeakRampPowerW);
    // Reuses throttleKnown rather than inventing a duplicate flag: it is
    // already exactly "throttle reasons were read on at least one device",
    // which is the same condition swing_new_throttle_events was folded under
    // in buildDeviceReport. A driver that never answered a throttle-reason
    // read must not report a fabricated "0 new reasons" during a ramp.
    if (m.throttleKnown) std::printf("swing_new_throttle_events=%ld\n", m.swingNewThrottleEvents);
  }
  std::fflush(stdout);
}

// ── per-device state ────────────────────────────────────────────────────────

// readEccCounts reads the volatile corrected and uncorrected ECC counters.
// Returns false if either half could not be read: a total assembled from one
// half would understate the damage while looking like a complete answer.
inline bool readEccCounts(const nvmlrt::Library &nvml, nvmlrt::Device dev,
                          unsigned long long *outCorrected, unsigned long long *outUncorrected) {
  if (nvml.deviceGetTotalEccErrors == nullptr) return false;
  unsigned long long corrected = 0, uncorrected = 0;
  if (nvml.deviceGetTotalEccErrors(dev, nvmlrt::kMemoryErrorTypeCorrected, nvmlrt::kVolatileEcc,
                                   &corrected) != nvmlrt::kSuccess) {
    return false;
  }
  if (nvml.deviceGetTotalEccErrors(dev, nvmlrt::kMemoryErrorTypeUncorrected, nvmlrt::kVolatileEcc,
                                   &uncorrected) != nvmlrt::kSuccess) {
    return false;
  }
  *outCorrected = corrected;
  *outUncorrected = uncorrected;
  return true;
}

// The vendor runtime as burnin::handles::Api sees it. NOT COMPILED locally:
// this is device code and the first build is the runner-image build in CI.
struct CudaApi {
  using Error = cudaError_t;
  using Stream = cudaStream_t;
  using Event = cudaEvent_t;
  static constexpr Error kSuccess = cudaSuccess;
  static Error allocate(void **p, size_t n) { return cudaMalloc(p, n); }
  static Error allocateManaged(void **p, size_t n) { return cudaMallocManaged(p, n); }
  static Error release(void *p) { return cudaFree(p); }
  static Error streamCreate(Stream *s) { return cudaStreamCreate(s); }
  static Error streamDestroy(Stream s) { return cudaStreamDestroy(s); }
  static Error eventCreate(Event *e) { return cudaEventCreate(e); }
  static Error eventDestroy(Event e) { return cudaEventDestroy(e); }
};
template <class T> using DeviceBuffer = burnin::handles::Buffer<CudaApi, T>;
using DeviceStream = burnin::handles::Stream<CudaApi>;
using DeviceEvent = burnin::handles::Event<CudaApi>;

// DeviceCtx is everything ONE device's run needs, from setup through teardown.
// One is constructed per index the plan says to iterate; a device that fails
// setup stays `active = false` for the rest of the run but keeps whatever it
// managed to read, so a partial identity can still feed homogeneity and the
// per-device artifact.
// One independent A/B/reference triple; see "OPERAND SETS" in the file header.
struct OperandSet {
  float *a = nullptr, *b = nullptr, *ref = nullptr;
};

struct DeviceCtx {
  int index = 0;
  bool active = false;   // still iterating; false once finished, skipped, or errored
  int exitCode = kExitPass; // this device's own outcome: 0 ran cleanly, 1 fault, 2 skip, 3 error
  std::string detail;    // why, for combineExitCodes' caller to explain
  bool lost = false;     // stopped responding after completing an iteration (device_lost=)

  cudaDeviceProp props{};
  std::string busId;
  bool busIdOk = false;
  std::string computeCap;
  bool identityRead = false;

  nvmlrt::Device nvdev = nullptr;
  bool haveHandle = false;

  // Every NVLink of the device just before the load starts (#679), differenced
  // per link against a second read after it: see nvlink_health.h.
  bool nvlinkTaken = false;
  nvlinkhealth::Snapshot nvlinkBefore;

  bool ratedKnown = false;
  unsigned int ratedBoostMHz = 0;

  nvmlrt::EccSupport eccSupport = nvmlrt::kEccUnknown;
  bool eccStartKnown = false;
  unsigned long long eccStartCorrected = 0;
  unsigned long long eccStartUncorrected = 0;

  int n = 0;
  size_t elems = 0;
  size_t bytes = 0;
  double flopsPerGemm = 0.0;

  DeviceBuffer<float> dA, dB, dC, dRef;
  // sets[0] is {dA, dB, dRef} (borrowed from the handles above); any further
  // sets are the memory-fraction fill, owned raw and freed in releaseDevice.
  // The load loop rotates through them, one per iteration.
  std::vector<OperandSet> sets;
  // Share of the device's TOTAL memory the operand sets and C occupy, or < 0
  // when the device's total could not be read (#952). See soak_memory_coverage_pct.
  double memCoveragePct = -1.0;
  size_t nextSet = 0;
  DeviceBuffer<unsigned long long> dCounters;
  DeviceStream stream;
  DeviceEvent evStart, evStop;

  Samples s;
  SamplerState samplerOk;

  double totalFlops = 0.0;
  double totalGemmSeconds = 0.0;
  long iterations = 0;
  long sdcDetections = 0;
  unsigned long long prevMiscompares = 0;
  unsigned long long hostCounters[kCounterSlots] = {0, 0, ~0ULL, 0};
  // Digest of the reference GEMM, taken before any fault injection. Known only
  // once setupDevice got that far.
  bool referenceKnown = false;
  unsigned long long referenceDigest = 0;

  double started = 0, warmupUntil = 0, deadline = 0, lastSampleAt = 0;
  bool launched = false;        // a kernel is currently in flight for this device
  bool measuringThisLaunch = false;

  // Duty-cycle state (power-swing only). Untouched — and therefore inert — for
  // every call site that passes no DutyCycle: dutyOn stays true, dutyPhaseUntil
  // stays 0 and is never consulted because runActiveDevices only reads it when
  // its own `duty` parameter is non-null.
  bool dutyOn = true;
  double dutyPhaseUntil = 0.0;
  long dutyTransitions = 0;
  double dutyRampWindowUntil = 0.0;              // 0 = not currently inside a ramp window
  unsigned int dutyRampWorstSmMHz = 0xFFFFFFFFu; // running worst (lowest) instantaneous SM clock seen inside ANY ramp window this run
  bool dutyRampSampleSeen = false;
  double dutyRampPeakPowerW = 0.0; // running worst (highest) instantaneous power seen inside ANY ramp window
  unsigned long long dutySteadyReasonMask = 0;  // throttle-reason bits observed just before the most recent on->off transition
  unsigned long long dutySwingReasonMask = 0;   // reason bits seen during a ramp that were not in dutySteadyReasonMask, OR'd across every transition
  long dutySwingReasonEvents = 0;               // count of ramp windows during which at least one new reason bit appeared
  bool dutyRampReasonCounted = false;           // guards against double-counting within one ramp window
  // Step alignment under a shared schedule (#686): how late each OFF->ON flip
  // landed against the edge the schedule placed it on.
  long syncSteps = 0;
  double syncLagSumS = 0.0;
  double syncLagMaxS = 0.0;
  // Where in the load ramp's period this device's on-share begins (#761), so
  // the devices of one node fill the period between them. See load_ramp.h.
  double rampPhase = 0.0;
};

// inLoadRamp says whether a device is still inside its load ramp (#761). It is
// not sampled there: every running statistic the engine reports (sustained
// clock, minimum clock, mean power, utilisation) is a claim about FULL load, and
// a device idling for part of each ramp period would drag every one of them
// down on healthy hardware. A periodic snapshot taken during the ramp omits
// them, as it would before any sample landed.
inline bool inLoadRamp(const DeviceCtx *d, double now) {
  return loadRamp.active() && now - d->started < loadRamp.seconds;
}

// loadAllowed is the ramp's gate on starting a kernel. Always true without a
// ramp, so every caller that predates it is unchanged.
inline bool loadAllowed(const DeviceCtx *d, double now) {
  return loadramp::allowsLaunch(loadRamp, now - d->started, d->rampPhase);
}

// releaseDevice frees whatever setupDevice allocated, tolerating partial setup
// (any pointer may still be null) and repeated calls. Each handle is cleared as
// it is released: setupDevice's failure path releases, and the run's teardown
// releases every context again, so without clearing a setup failure freed the
// same buffers twice.
inline void releaseDevice(DeviceCtx *d) {
  cudaSetDevice(d->index);
  // Events and stream first, then buffers, as before. reset() is a no-op on a
  // handle setup never reached.
  d->evStart.reset();
  d->evStop.reset();
  d->stream.reset();
  for (size_t i = 1; i < d->sets.size(); ++i) { // sets[0] borrows dA/dB/dRef, reset below
    cudaFree(d->sets[i].a);
    cudaFree(d->sets[i].b);
    cudaFree(d->sets[i].ref);
  }
  d->sets.clear();
  d->dA.reset();
  d->dB.reset();
  d->dC.reset();
  d->dRef.reset();
  d->dCounters.reset();
}

// setupDevice resolves the device's identity, its NVML handle, its ECC start
// reading, and allocates and seeds its buffers, computing and self-verifying
// the reference GEMM. On any failure it sets d->exitCode/detail and returns —
// the caller excludes this device from the load loop but keeps whatever was
// read. This is the single-device engine's old top half, unchanged in what it
// checks, now scoped to one device among several instead of the whole process.
inline void setupDevice(DeviceCtx *d, int matrixNStart, long injectMiscompares, const nvmlrt::Library &nvml,
                        double memoryFraction, unsigned int segmentSeed = 0) {
  if (cudaSetDevice(d->index) != cudaSuccess ||
      cudaGetDeviceProperties(&d->props, d->index) != cudaSuccess) {
    d->exitCode = kExitError;
    d->detail = "could not read CUDA device properties";
    return;
  }
  char busId[32] = {0};
  d->busIdOk = cudaDeviceGetPCIBusId(busId, sizeof(busId), d->index) == cudaSuccess;
  if (d->busIdOk) d->busId = busId;
  char cc[16];
  std::snprintf(cc, sizeof(cc), "%d.%d", d->props.major, d->props.minor);
  d->computeCap = cc;
  d->identityRead = d->busIdOk; // gpu_name is always readable from props; bus id is the gate

  // Refused before anything is allocated or launched: a part this image has no
  // device code for would otherwise fail inside the first kernel launch.
  if (const std::string why = cudaarch::refusal(cudaarch::kBuiltTargets, d->props.major, d->props.minor,
                                                d->props.name, "CUDA_ARCH_FLAGS");
      !why.empty()) {
    d->exitCode = kExitError;
    d->detail = "device " + std::to_string(d->index) + ": " + why;
    return;
  }

  // Identity keys keep TODAY's meaning — the FIRST device's — per
  // docs/dev/multi-device.md's verdict semantics: a bracket-indexed pseudo-key
  // would not match the registered `gpu_name`/`compute_cap`/`pci_bus_id`
  // names at all (the metric-name grammar has no room for one), and every
  // device's identity already rides in the per-device.json artifact. Device 0
  // alone gets the wire-compatible, unindexed keys a single-device fleet has
  // always parsed.
  if (d->index == 0) {
    std::printf("gpu_name=%s\n", burnin::devices::sanitizeValue(d->props.name).c_str());
    std::printf("compute_cap=%s\n", burnin::devices::sanitizeValue(d->computeCap).c_str());
    if (d->busIdOk) std::printf("pci_bus_id=%s\n", burnin::devices::sanitizeValue(d->busId).c_str());
  }

  // Resolve the NVML handle for THIS device. Prefer the PCI bus id: NVML index
  // order and CUDA ordinal order are not guaranteed to agree, and sampling a
  // different GPU than the one under load would produce a confident, wrong
  // verdict for both of them.
  if (d->busIdOk && nvml.deviceGetHandleByPciBusId != nullptr) {
    d->haveHandle = nvml.deviceGetHandleByPciBusId(d->busId.c_str(), &d->nvdev) == nvmlrt::kSuccess;
  }
  if (!d->haveHandle) {
    warn("device " + std::to_string(d->index) + ": NVML handle resolved by index, not PCI bus id");
    d->haveHandle = nvml.deviceGetHandleByIndex(static_cast<unsigned int>(d->index), &d->nvdev) ==
                    nvmlrt::kSuccess;
  }
  if (!d->haveHandle) {
    d->exitCode = kExitError;
    d->detail = "could not resolve an NVML handle for this device";
    return;
  }

  // The denominator for sustainedClockPct. Without a rated clock there is no
  // portable percentage; the device still runs and still judges correctness and
  // throttling, and the clock metric is simply omitted for it.
  if (nvml.deviceGetMaxClockInfo(d->nvdev, nvmlrt::kClockSM, &d->ratedBoostMHz) == nvmlrt::kSuccess &&
      d->ratedBoostMHz > 0) {
    d->ratedKnown = true;
    // Emitted in lowerCamelCase, not rated_boost_clock_mhz — see the
    // single-device engine's original comment: "..._mhz" would normalise to
    // "...Mhz", not the registered "MHz" suffix. Device 0 only; see above.
    if (d->index == 0) std::printf("ratedBoostClockMHz=%u\n", d->ratedBoostMHz);
  } else {
    noteUnsupported("ratedBoostClock");
  }

  // MIG: clocks and temperature are whole-device properties, so nothing sampled
  // inside a MIG instance can be attributed to this instance's load. This
  // device is set aside, not the whole test — a board mixing MIG-enabled and
  // MIG-disabled parts (unusual, but not impossible) still measures and JUDGES
  // the ones it can, and reports this one in devices_unjudged. Only a board
  // where every device is MIG is the test's Skip.
  if (nvml.deviceGetMigMode != nullptr) {
    unsigned int current = 0, pending = 0;
    if (nvml.deviceGetMigMode(d->nvdev, &current, &pending) == nvmlrt::kSuccess) {
      // The registered `migMode` label, device 0 only — see the identity-key
      // comment above. The SKIP decision below still applies per device
      // regardless of which device's label made it to stdout.
      if (d->index == 0) {
        std::printf("mig_mode=%s\n", current == nvmlrt::kMigEnable ? "enabled" : "disabled");
      }
      if (current == nvmlrt::kMigEnable) {
        d->exitCode = kExitSkip;
        d->detail = "MIG is enabled; clock, temperature and power are device-wide properties and "
                    "cannot be attributed to one instance's load";
        return;
      }
    }
  }

  // ECC support, and the start reading.
  if (nvml.deviceGetEccMode != nullptr) {
    unsigned int current = 0, pending = 0;
    const nvmlrt::Return ercc = nvml.deviceGetEccMode(d->nvdev, &current, &pending);
    if (ercc == nvmlrt::kSuccess) {
      d->eccSupport = nvmlrt::kEccPresent;
      if (d->index == 0) {
        std::printf("ecc_mode=%s\n", current == nvmlrt::kFeatureEnabled ? "enabled" : "disabled");
      }
      d->eccStartKnown = readEccCounts(nvml, d->nvdev, &d->eccStartCorrected, &d->eccStartUncorrected);
      if (!d->eccStartKnown) noteUnsupported("eccCounters");
    } else if (ercc == nvmlrt::kErrorNotSupported) {
      // The part says it has no ECC subsystem. This — and only this — is the
      // state in which the counter may be DECLARED unmeasurable.
      d->eccSupport = nvmlrt::kEccAbsent;
      if (d->index == 0) std::printf("ecc_mode=unsupported\n");
    } else {
      d->eccSupport = nvmlrt::kEccUnknown;
      noteUnsupported("eccMode");
    }
  } else {
    noteUnsupported("eccMode");
  }

  // Problem size, clamped to free memory on THIS device — a heterogeneous board
  // may see different N per device, which is fine: TFLOPS already normalises
  // for problem size and the correctness check needs no cross-device agreement.
  long matrixN = matrixNStart;
  matrixN -= matrixN % kTileM;
  size_t freeBytes = 0, totalBytes = 0;
  const bool memInfo = cudaMemGetInfo(&freeBytes, &totalBytes) == cudaSuccess;
  if (memInfo) {
    while (matrixN > kMinMatrixN &&
           4.0 * static_cast<double>(matrixN) * matrixN * sizeof(float) > 0.8 * freeBytes) {
      matrixN /= 2;
      matrixN -= matrixN % kTileM;
    }
  }
  // The memory-fraction fill sizes itself from what was free (#649). A device
  // that will not say how much is free cannot be filled to a known fraction
  // with the reserve intact, and one with no more than the reserve free has
  // nothing to fill: either way the run is refused (Error, unjudged) rather
  // than quietly falling back to the single set and reporting a full-memory
  // soak that was not one (#952).
  if (memoryFraction > 0.0) {
    if (!memInfo) {
      cudaGetLastError();
      d->exitCode = kExitError;
      d->detail = "BURNIN_SOAK_MEMORY_FRACTION is set but cudaMemGetInfo failed, so the fill cannot be sized "
                  "with its safety reserve; refusing rather than guessing";
      return;
    }
    if (vram::budgetBytes(freeBytes, memoryFraction) == 0) {
      d->exitCode = kExitError;
      d->detail = "BURNIN_SOAK_MEMORY_FRACTION is set but only " + std::to_string(freeBytes >> 20) +
                  " MiB is free, no more than the " + std::to_string(vram::kHeadroomBytes >> 20) +
                  " MiB safety reserve; refusing rather than filling past it";
      return;
    }
  }
  d->n = static_cast<int>(matrixN);
  d->elems = static_cast<size_t>(d->n) * static_cast<size_t>(d->n);
  d->bytes = d->elems * sizeof(float);
  if (d->index == 0) std::printf("matrix_n=%d\n", d->n); // informational; device 0 only

  auto fail = [&](const char *msg) {
    d->exitCode = kExitError;
    d->detail = msg;
    releaseDevice(d);
  };

  if (d->dA.alloc(d->elems) != cudaSuccess || d->dB.alloc(d->elems) != cudaSuccess ||
      d->dC.alloc(d->elems) != cudaSuccess || d->dRef.alloc(d->elems) != cudaSuccess ||
      d->dCounters.alloc(kCounterSlots) != cudaSuccess) {
    fail("could not allocate device memory for the soak buffers");
    return;
  }
  if (cudaMemcpy(d->dCounters.get(), d->hostCounters, sizeof(d->hostCounters), cudaMemcpyHostToDevice) !=
      cudaSuccess) {
    fail("could not initialise the device counter block");
    return;
  }
  if (d->stream.create() != cudaSuccess || d->evStart.create() != cudaSuccess ||
      d->evStop.create() != cudaSuccess) {
    fail("could not create CUDA stream/events");
    return;
  }

  const int fillBlocks = std::min(65535, std::max(1, d->props.multiProcessorCount * 32));
  unsigned int seedA = 0, seedB = 0;
  devices::operandSeeds(segmentSeed, &seedA, &seedB);
  fillKernel<<<fillBlocks, 256, 0, d->stream.get()>>>(d->dA.get(), d->elems, seedA);
  fillKernel<<<fillBlocks, 256, 0, d->stream.get()>>>(d->dB.get(), d->elems, seedB);
  cudaError_t e = cudaGetLastError();
  if (e == cudaSuccess) e = cudaStreamSynchronize(d->stream.get());
  if (e != cudaSuccess) {
    fail((std::string("operand fill failed: ") + cudaGetErrorString(e)).c_str());
    return;
  }

  const dim3 gemmGrid(d->n / kTileN, d->n / kTileM);
  const dim3 gemmBlock(kBlockDim, kBlockDim);
  const int verifyBlocks = std::min(65535, std::max(1, d->props.multiProcessorCount * 32));
  d->flopsPerGemm = 2.0 * static_cast<double>(d->n) * d->n * d->n;

  // The reference. This first launch also pays for CUDA context creation and
  // module load, so it is deliberately outside the timed window.
  sgemmKernel<<<gemmGrid, gemmBlock, 0, d->stream.get()>>>(d->dA.get(), d->dB.get(), d->dRef.get(), d->n);
  e = cudaGetLastError();
  if (e == cudaSuccess) e = cudaStreamSynchronize(d->stream.get());
  if (e != cudaSuccess) {
    fail((std::string("reference GEMM failed: ") + cudaGetErrorString(e)).c_str());
    return;
  }
  // The reference is checked against itself: miscompares must be zero by
  // construction, but a non-finite value in it is a real result about the
  // hardware and is counted like any other.
  verifyKernel<<<verifyBlocks, 256, 0, d->stream.get()>>>(d->dRef.get(), d->dRef.get(), d->elems, d->dCounters.get());
  e = cudaGetLastError();
  if (e == cudaSuccess) e = cudaStreamSynchronize(d->stream.get());
  if (e != cudaSuccess) {
    fail((std::string("reference verify failed: ") + cudaGetErrorString(e)).c_str());
    return;
  }

  // The cross-segment reference: digest it BEFORE injection, so a self-test of
  // the detector does not also look like a part that drifted.
  referenceDigestKernel<<<verifyBlocks, 256, 0, d->stream.get()>>>(
      d->dRef.get(), d->elems, d->dCounters.get() + kCounterReferenceDigest);
  e = cudaGetLastError();
  if (e == cudaSuccess) e = cudaStreamSynchronize(d->stream.get());
  if (e == cudaSuccess) {
    e = cudaMemcpy(&d->referenceDigest, d->dCounters.get() + kCounterReferenceDigest,
                   sizeof(unsigned long long), cudaMemcpyDeviceToHost);
  }
  if (e != cudaSuccess) {
    fail((std::string("reference digest failed: ") + cudaGetErrorString(e)).c_str());
    return;
  }
  d->referenceKnown = true;

  // Fault injection, if it was asked for. Deliberately AFTER the reference has
  // been verified against itself, so the injected damage is attributed to the
  // comparison and not to the reference GEMM. Clamped to THIS device's elems —
  // a heterogeneous board, or free memory shrinking one device's matrix, can
  // give devices different element counts.
  long inject = injectMiscompares;
  if (inject > static_cast<long>(d->elems)) inject = static_cast<long>(d->elems);
  if (inject > 0) {
    injectKernel<<<256, 256, 0, d->stream.get()>>>(d->dRef.get(), d->elems, inject);
    e = cudaGetLastError();
    if (e == cudaSuccess) e = cudaStreamSynchronize(d->stream.get());
    if (e != cudaSuccess) {
      fail((std::string("fault injection failed: ") + cudaGetErrorString(e)).c_str());
      return;
    }
  }
  d->sets.push_back({d->dA.get(), d->dB.get(), d->dRef.get()});

  // The memory-fraction fill (#649; see "OPERAND SETS" in the file header):
  // further independent sets, sized from what was free at start by the budget
  // vram-pattern uses. Each gets its own seeds, its own reference GEMM, the
  // same self-verify and the same injection as set 0. A set the allocator
  // refuses ends the fill — fewer sets is a smaller working set, reported
  // below, not an error.
  if (memoryFraction > 0.0) {
    const long want = vram::operandSets(vram::budgetBytes(freeBytes, memoryFraction), d->bytes);
    for (long s = 1; s < want; ++s) {
      OperandSet os;
      if (cudaMalloc(&os.a, d->bytes) != cudaSuccess || cudaMalloc(&os.b, d->bytes) != cudaSuccess ||
          cudaMalloc(&os.ref, d->bytes) != cudaSuccess) {
        cudaFree(os.a);
        cudaFree(os.b);
        cudaFree(os.ref);
        cudaGetLastError(); // an allocation failure is not sticky; clear it
        warn("device " + std::to_string(d->index) + ": memory fill stopped at " + std::to_string(s) + " of " +
             std::to_string(want) + " operand sets");
        break;
      }
      d->sets.push_back(os); // owned from here, so fail() below frees it
      const unsigned int salt = static_cast<unsigned int>(s) * 0x632BE5ABu;
      fillKernel<<<fillBlocks, 256, 0, d->stream.get()>>>(os.a, d->elems, 0x9E3779B9u + salt);
      fillKernel<<<fillBlocks, 256, 0, d->stream.get()>>>(os.b, d->elems, 0x85EBCA6Bu + salt);
      sgemmKernel<<<gemmGrid, gemmBlock, 0, d->stream.get()>>>(os.a, os.b, os.ref, d->n);
      verifyKernel<<<verifyBlocks, 256, 0, d->stream.get()>>>(os.ref, os.ref, d->elems, d->dCounters.get());
      if (inject > 0) injectKernel<<<256, 256, 0, d->stream.get()>>>(os.ref, d->elems, inject);
      e = cudaGetLastError();
      if (e == cudaSuccess) e = cudaStreamSynchronize(d->stream.get());
      if (e != cudaSuccess) {
        fail(("operand set " + std::to_string(s) + " setup failed: " + cudaGetErrorString(e)).c_str());
        return;
      }
    }
  }
  if (memInfo && totalBytes > 0) {
    d->memCoveragePct = 100.0 * static_cast<double>(1 + 3 * d->sets.size()) * static_cast<double>(d->bytes) /
                        static_cast<double>(totalBytes);
  }
  if (d->index == 0) { // informational, device 0 only, like matrix_n
    std::printf("soak_operand_sets=%zu\n", d->sets.size());
    // lowerCamelCase for the same reason as ratedBoostClockMHz: "_gb" would
    // normalise to "Gb", not the registered "GB" suffix.
    std::printf("soakWorkingSetGB=%.2f\n",
                static_cast<double>(1 + 3 * d->sets.size()) * static_cast<double>(d->bytes) / 1e9);
  }

  d->active = true;
}

// buildDeviceReport turns one device's cumulative state into the raw
// key/value map the fold reads. Keys are stripped of the trailing '=' every
// Keys field carries, so what is folded is exactly what emitDeviceMeasurement
// prints for that device — the same discipline the single-device engine
// always had, now applied per device instead of once.
//
// `duty` is additive and defaults to nullptr: thermal-soak and gpu-burn never
// pass one, so the swing_* keys below are never added to their reports and
// their emitted vocabulary is unchanged.
inline devices::DeviceReport buildDeviceReport(DeviceCtx &d, const Keys &k, const nvmlrt::Library &nvml,
                                               const DutyCycle *duty = nullptr) {
  devices::DeviceReport r;
  r.index = d.index;
  r.busId = d.busId;
  r.name = d.props.name;
  r.computeCap = d.computeCap;
  r.identityRead = d.identityRead;

  auto stripEq = [](const char *s) {
    std::string x(s);
    if (!x.empty() && x.back() == '=') x.pop_back();
    return x;
  };

  if (d.totalGemmSeconds > 0.0) r.values[stripEq(k.tflops)] = d.totalFlops / d.totalGemmSeconds / 1e12;
  if (d.s.n > 0 && d.ratedKnown) {
    r.values["sustained_clock_pct"] = 100.0 * (d.s.smSum / d.s.n) / d.ratedBoostMHz;
  }
  if (d.s.tempN > 0) r.values[stripEq(k.temp)] = d.s.tempMax;
  if (d.s.powerN > 0) r.values[stripEq(k.power)] = d.s.powerMax;
  if (d.s.reasonsN > 0) r.values[stripEq(k.throttle)] = static_cast<double>(d.s.throttleEvents);
  r.values[stripEq(k.miscompares)] = static_cast<double>(d.hostCounters[kCounterMiscompares]);
  r.values["nonfinite_count"] = static_cast<double>(d.hostCounters[kCounterNonfinite]);
  // This device's own cross-segment reference digest (52 bits, so the double
  // holds it exactly); the node digest folds every device's into one.
  if (d.referenceKnown) r.values["reference_digest"] = static_cast<double>(devices::deviceReferenceDigest(d.referenceDigest));
  if (d.eccSupport == nvmlrt::kEccPresent && d.eccStartKnown) {
    unsigned long long nowC = 0, nowU = 0;
    if (readEccCounts(nvml, d.nvdev, &nowC, &nowU)) {
      const unsigned long long dc = nowC > d.eccStartCorrected ? nowC - d.eccStartCorrected : 0;
      const unsigned long long du = nowU > d.eccStartUncorrected ? nowU - d.eccStartUncorrected : 0;
      r.values["ecc_errors"] = static_cast<double>(dc + du);
      r.values["ecc_corrected"] = static_cast<double>(dc);
      r.values["ecc_uncorrected"] = static_cast<double>(du);
    }
  }

  // Extended NVML telemetry (#652). The cumulative counters are differenced
  // against the baseline taken when this device's window began, and stop moving
  // once the device's window is over.
  if (d.haveHandle) {
    if (!d.s.tele.endFrozen) {
      teleReadCounters(nvml, d.nvdev, &d.s.tele, /*start=*/false);
      if (!d.active) d.s.tele.endFrozen = true;
    }
    teleValues(d.s.tele, &r);
  }

  // Duty-cycle evidence. swing_transitions is driven purely by wall clock and
  // CUDA event completion — no NVML involved — so it is always a genuine
  // measurement once duty cycling ran at all, and is reported unconditionally
  // (0 transitions in a short run is a real count, not a fabricated one). The
  // other three keep the "never emit a 0 you did not measure" discipline the
  // rest of this function already follows: each is gated on the specific
  // per-device state that says it was actually observed.
  if (duty != nullptr) {
    r.values["swing_transitions"] = static_cast<double>(d.dutyTransitions);
    if (d.dutyRampSampleSeen && d.ratedKnown) {
      r.values["swing_worst_post_ramp_clock_pct"] =
          100.0 * static_cast<double>(d.dutyRampWorstSmMHz) / d.ratedBoostMHz;
    }
    if (d.dutyRampSampleSeen && d.s.powerN > 0) {
      r.values["swing_peak_ramp_power_w"] = d.dutyRampPeakPowerW;
    }
    // Gated on d.s.reasonsN > 0, the same condition throttle_count above
    // uses: a driver that never answered a throttle-reason read must not
    // report a fabricated "0 new reasons" any more than it may report a
    // fabricated throttle_count.
    if (d.s.reasonsN > 0) {
      r.values["swing_new_throttle_events"] = static_cast<double>(d.dutySwingReasonEvents);
    }
    // Step alignment against a shared schedule (#686). Reported only when a
    // schedule was in force and at least one step was taken against it: the
    // lag of a step that never happened is not zero, it is absent.
    if (duty->schedule) {
      r.values["sync_steps"] = static_cast<double>(d.syncSteps);
      if (d.syncSteps > 0) {
        r.values["sync_step_lag_max_ms"] = 1000.0 * d.syncLagMaxS;
        r.values["sync_step_lag_mean_ms"] = 1000.0 * d.syncLagSumS / static_cast<double>(d.syncSteps);
      }
    }
  }

  return r;
}

// fillMeasurementFromFold copies a fold across devices into the Measurement
// fields gpu_burn.cu and thermal_soak.cu already read — this is the whole
// point of folding before returning: their assertions did not have to learn
// devices exist.
inline void fillMeasurementFromFold(Measurement *m, const devices::Folded &f) {
  auto get = [&](const char *key, double *out) {
    auto it = f.values.find(key);
    if (it == f.values.end()) return false;
    *out = it->second;
    return true;
  };
  double v = 0.0;
  m->sustainedTflopsKnown = get("sustained_throughput_tflops", &v) || get("tflops", &v);
  if (m->sustainedTflopsKnown) m->sustainedTflops = v;
  m->clockKnown = get("sustained_clock_pct", &v);
  if (m->clockKnown) m->sustainedClockPct = v;
  m->tempKnown = get("peak_temp_c", &v) || get("gpu_temp_c", &v);
  if (m->tempKnown) m->peakTempC = v;
  m->powerKnown = get("peak_power_w", &v) || get("power_draw_w", &v);
  if (m->powerKnown) m->peakPowerW = v;
  m->throttleKnown = get("throttle_count", &v) || get("throttle_events", &v);
  if (m->throttleKnown) m->throttleEvents = static_cast<long>(v);
  if (get("miscompares", &v) || get("errors", &v)) {
    m->correctnessKnown = true;
    m->miscompares = static_cast<unsigned long long>(v);
  }
  if (get("nonfinite_count", &v)) m->nonfinite = static_cast<unsigned long long>(v);
  if (get("ecc_errors", &v)) {
    m->eccKnown = true;
    m->eccErrors = static_cast<unsigned long long>(v);
    if (get("ecc_corrected", &v)) m->eccCorrected = static_cast<unsigned long long>(v);
    if (get("ecc_uncorrected", &v)) m->eccUncorrected = static_cast<unsigned long long>(v);
  }
  // Duty-cycle evidence (power-swing only). These keys are simply absent from
  // the fold for thermal-soak and gpu-burn — buildDeviceReport never adds them
  // without a DutyCycle — so dutyCycleKnown stays false and every field below
  // it keeps its zero value for those two kinds.
  m->dutyCycleKnown = get("swing_transitions", &v);
  if (m->dutyCycleKnown) m->swingTransitions = static_cast<long>(v);
  m->swingRampClockKnown = get("swing_worst_post_ramp_clock_pct", &v);
  if (m->swingRampClockKnown) m->swingWorstPostRampClockPct = v;
  m->swingRampPowerKnown = get("swing_peak_ramp_power_w", &v);
  if (m->swingRampPowerKnown) m->swingPeakRampPowerW = v;
  if (get("swing_new_throttle_events", &v)) m->swingNewThrottleEvents = static_cast<long>(v);
}

// pciAddressesOf lists the PCI addresses of the devices this run exercised, for
// attributing a fatal kernel-log line. It returns an EMPTY list when any device's
// address is unknown, which Tally reads as "cannot say, count everything": the
// fail-closed direction.
inline std::vector<std::string> pciAddressesOf(const std::vector<DeviceCtx *> &devs) {
  std::vector<std::string> out;
  for (const DeviceCtx *d : devs) {
    if (!d->busIdOk) return {};
    out.push_back(d->busId);
  }
  return out;
}

// One printed telemetry key. worstKey names the device that set the folded
// value. declareNA says whether "every device answered not-supported" may be
// printed as n/a: the power-limit trio is deliberately omitted instead, matching
// clockprobe and the registry's powerLimitRatioPct, which tells authors a missing
// limit read is an omission.
struct TeleOut {
  const char *key;
  const char *worstKey;
  int decimals;
  TeleSource src;
  bool declareNA;
};
inline const TeleOut kTeleOut[] = {
    {"peak_mem_temp_c=", "peak_mem_temp_c_worst_device_index=", 1, kSrcMemTemp, true},
    {"min_thermal_margin_c=", "min_thermal_margin_c_worst_device_index=", 1, kSrcMargin, true},
    {"peak_fan_speed_pct=", "peak_fan_speed_pct_worst_device_index=", 1, kSrcFan, true},
    {"power_violation_s=", "power_violation_s_worst_device_index=", 3, kSrcViolPower, true},
    {"thermal_violation_s=", "thermal_violation_s_worst_device_index=", 3, kSrcViolThermal, true},
    {"board_limit_violation_s=", "board_limit_violation_s_worst_device_index=", 3, kSrcViolBoard, true},
    {"reliability_violation_s=", "reliability_violation_s_worst_device_index=", 3, kSrcViolReliability, true},
    {"min_pcie_link_gen=", "min_pcie_link_gen_worst_device_index=", 0, kSrcPcieLink, true},
    {"min_pcie_link_width=", "min_pcie_link_width_worst_device_index=", 0, kSrcPcieLink, true},
    {"max_pcie_link_gen=", "max_pcie_link_gen_worst_device_index=", 0, kSrcPcieLink, true},
    {"max_pcie_link_width=", "max_pcie_link_width_worst_device_index=", 0, kSrcPcieLink, true},
    {"pcie_replay_count=", "pcie_replay_count_worst_device_index=", 0, kSrcReplay, true},
    {"enforced_power_limit_w=", "enforced_power_limit_w_worst_device_index=", 2, kSrcPowerLimit, false},
    {"default_power_limit_w=", "default_power_limit_w_worst_device_index=", 2, kSrcPowerLimit, false},
    {"power_limit_ratio_pct=", "power_limit_ratio_pct_worst_device_index=", 2, kSrcPowerLimit, false},
};

// emitTelemetry prints each folded telemetry key and the device that set it, or
// n/a when every device in the report positively said it has nothing to report.
inline void emitTelemetry(const std::vector<devices::DeviceReport> &reports,
                          const std::vector<DeviceCtx *> &ctxs, const devices::Folded &folded) {
  for (const TeleOut &o : kTeleOut) {
    std::string raw(o.key);
    raw.pop_back(); // the '=' every key literal carries
    const auto it = folded.values.find(raw);
    if (it != folded.values.end()) {
      std::printf("%s%.*f\n", o.key, o.decimals, it->second);
      devices::Fold dir = devices::Fold::Max;
      for (const auto &rule : kTelemetryFold) {
        if (raw == rule.key) dir = rule.fold;
      }
      int worst = -1;
      double best = 0.0;
      for (const auto &r : reports) {
        const auto v = r.values.find(raw);
        if (v == r.values.end()) continue;
        if (worst < 0 || (dir == devices::Fold::Min ? v->second < best : v->second > best)) {
          worst = r.index;
          best = v->second;
        }
      }
      if (worst >= 0) std::printf("%s%d\n", o.worstKey, worst);
      continue;
    }
    if (!o.declareNA || ctxs.empty()) continue;
    bool all = true;
    for (const DeviceCtx *c : ctxs) all = all && c->s.tele.src[o.src].declaredUnsupported();
    if (all) std::printf("%sn/a\n", o.key);
  }
}

// emitDeviceMeasurementImpl folds `reportable` and prints the same
// acceptance block a single-device run always has, PLUS the multi-device
// bookkeeping (device_count, worst device, homogeneity, spreads) — then, on
// the FINAL call only, the per-device.json artifact.
//
// `reportable` is deliberately NOT "every device the plan admitted": in
// sequential mode a device that has not started yet has an empty values map,
// and folding it in would make `spreadOf` see fewer reporting devices than
// total and declare every spread Omitted ("a probe failed") for a device that
// simply has not run yet — a false alarm on every periodic snapshot of a
// sequential soak. The caller passes exactly the devices that have produced
// at least one iteration so far, in mode-appropriate order.
// eccSupportOf folds ECC support and readings over the devices a report
// folded, by the rule device_fold.h applies to every folded key: a claim about
// the node holds only when EVERY device made it. "n/a" (no ECC subsystem) is
// declared only when every device's driver said NOT_SUPPORTED; the counts are
// printed only when every device has ECC and reported its delta. A mixed board,
// or one device whose ECC mode or counters could not be read, is neither, and
// the ECC keys are omitted. Device 0 alone used to decide: an ECC-less device 0
// beside an ECC device declared the whole node unmeasurable, and a device 0
// with ECC printed its own count as the node's.
inline void eccSupportOf(Measurement *m, const std::vector<const DeviceCtx *> &devs,
                         const std::vector<devices::DeviceReport> &reports) {
  bool absent = !devs.empty(), present = !devs.empty();
  for (const DeviceCtx *d : devs) {
    absent = absent && d->eccSupport == nvmlrt::kEccAbsent;
    present = present && d->eccSupport == nvmlrt::kEccPresent;
  }
  m->eccSupport = absent ? nvmlrt::kEccAbsent : present ? nvmlrt::kEccPresent : nvmlrt::kEccUnknown;
  bool every = present && !reports.empty() && reports.size() == devs.size();
  for (const auto &r : reports) every = every && r.values.count("ecc_errors") > 0;
  m->eccEveryDevice = every;
}

inline void emitDeviceMeasurementImpl(const Keys &k, const std::vector<DeviceCtx *> &reportable,
                                      const std::vector<devices::FoldRule> &foldRules,
                                      const nvmlrt::Library &nvml, long *seq, double elapsedS,
                                      int visible, long windowS, devices::Concurrency mode,
                                      bool underMig, bool final, kmsg::Watch &xidWatch,
                                      kmsg::Tally &xidTally, const DutyCycle *duty = nullptr) {
  std::vector<devices::DeviceReport> reports;
  std::vector<const DeviceCtx *> foldedDevs;
  reports.reserve(reportable.size());
  for (DeviceCtx *d : reportable) {
    if (d->iterations == 0 && d->exitCode != kExitPass) continue;
    reports.push_back(buildDeviceReport(*d, k, nvml, duty));
    foldedDevs.push_back(d);
  }
  std::vector<devices::FoldRule> rules = foldRules;
  rules.insert(rules.end(), std::begin(kTelemetryFold), std::end(kTelemetryFold));
  const devices::Folded folded = devices::fold(reports, rules, foldRules.empty() ? nullptr : foldRules.front().key);

  Measurement m;
  fillMeasurementFromFold(&m, folded);
  m.elapsedS = elapsedS;
  // The Xid watch is process-wide, not per device (see the Measurement comment
  // and kmsg/kmsg_watch.h), so it is never part of the device fold above —
  // fillMeasurementFromFold has no key for it. Without this, every report this
  // function ever prints (periodic AND final) carries the zero-value default
  // (xid_source=none, no reason), regardless of what the watch actually saw:
  // a `Measurement m;` freshly declared on the line above starts from scratch
  // every single call, and only THIS struct is what emitMeasurement below
  // actually prints — run()'s own output parameter is a separate Measurement,
  // fed from xidWatch/xidTally for the caller's OWN assertions only, never
  // read by anything that reaches stdout.
  m.xidAvailable = xidWatch.Available();
  m.xidDropped = xidWatch.Dropped();
  m.xidUnavailableReason = xidWatch.Why();
  m.xidCount = xidTally.xidCount;
  m.haveLastXidCode = xidTally.haveLastXidCode;
  m.lastXidCode = xidTally.lastXidCode;
  {
    const std::vector<std::string> under = pciAddressesOf(reportable);
    m.xidFatalOnTest = xidTally.FatalOn(under);
    m.xidFatalElsewhere = xidTally.FatalElsewhere(under);
    m.xidFatalLabel = xidTally.FatalLabel();
  }
  m.sxidFatal = xidTally.sxidFatal;
  m.kmsgEvidence = kmsg::EvidenceLines(xidTally, xidWatch);
  eccSupportOf(&m, foldedDevs, reports);
  // iterations/sdcDetections/mean* fields are evidence about one representative
  // device (the first that reported), not folded — see Measurement's comments.
  if (!reportable.empty()) {
    DeviceCtx *first = reportable.front();
    m.iterations = first->iterations;
    m.sdcDetections = first->sdcDetections;
    if (first->s.tempN > 0) m.meanTempC = first->s.mean(first->s.tempSum, first->s.tempN);
    if (first->s.reasonsN > 0) {
      m.powerCapEvents = first->s.powerCapEvents;
      m.reasonMask = first->s.reasonMask;
    }
    if (first->s.util.known()) {
      m.utilKnown = true;
      m.meanUtilPct = first->s.util.meanGpu();
    }
  }

  emitMeasurement(k, m, ++(*seq));
  emitTelemetry(reports, reportable, folded);

  const std::vector<devices::SpreadSpec> spreads = {
      {"sustainedClockSpreadPct", "sustained_clock_pct", /*absoluteFigure=*/false},
  };
  devices::printFold(stdout, reports, visible, windowS, mode, folded, spreads, underMig);
  if (final && reports.size() > 1) {
    std::fputs(devices::renderPerDeviceArtifact(reports).c_str(), stdout);
  }
  std::fflush(stdout);
}

// ── the interleaved load loop, shared by both iteration modes ──────────────
//
// Sequential mode calls this once per device, with `active` holding exactly
// one DeviceCtx and that device's own (shorter) window; concurrent mode calls
// it once with every device's context and the full window. Either way this is
// the SAME lockstep: launch every still-running device's next iteration
// (already-async CUDA calls on distinct streams genuinely execute at once on
// the device side), then poll each stream without blocking, harvesting a
// finished iteration's counters and relaunching until that device's own
// deadline, sampling NVML on its own configured cadence regardless of which
// devices happen to finish an iteration on a given pass. A device that errors
// stops being polled but does not stop the others — see device_fold.h's
// combineExitCodes for what that means for the test's own exit code.
//
// `reportable` is what periodic snapshots fold — see emitDeviceMeasurementImpl
// for why it is not simply `active`: the caller passes `active` itself for
// concurrent mode (every device is running from the start) and `active` PLUS
// whatever already finished for sequential mode (built by the caller before
// each call, since it does not change during any single call).
inline void runActiveDevices(std::vector<DeviceCtx *> &active, std::vector<DeviceCtx *> &reportable,
                             const nvmlrt::Library &nvml, long sampleIntervalMs, long progressIntervalS,
                             const Keys &k, const std::vector<devices::FoldRule> &foldRules,
                             kmsg::Watch &xidWatch, kmsg::Tally &xidTally, long *seq, int visible,
                             long windowS, devices::Concurrency mode, double runStart,
                             const DutyCycle *duty = nullptr) {
  const double sampleIntervalS = static_cast<double>(sampleIntervalMs) / 1000.0;
  double lastProgress = nowSeconds();

  // latchFault ends the soak at the FIRST hardware fault: a wrong answer, a
  // non-finite one, or a device that stops responding after it has already
  // completed an iteration. The device's outcome becomes Fail (exit 1), which
  // combineExitCodes ranks above every other code, and every other device's
  // window closes at its next poll.
  //
  // Two reasons not to burn on. The verdict is already decided — every main
  // fails a part that miscompared, whenever it happened. And a fault that is
  // only reported when the window ends is lost if anything ends the pod first
  // (a hang, a deadline kill, an eviction): the operator then records an
  // Error, which is retryable, and the retry can pass. The line printed here
  // is the sticky record of the fault, flushed before anything else can go
  // wrong.
  //
  // A device that never completed an iteration is NOT latched: a kernel that
  // fails on its first launch is a runner or driver problem until proven
  // otherwise, and stays exit 3.
  //
  // A LOST device is also counted in device_lost=, printed here at once (the
  // sticky copy; parsing is last-occurrence-wins) and again in the final
  // report, so a gate on deviceLost sees it even if the pod never gets there.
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
    cudaSetDevice(d->index);
    d->measuringThisLaunch = nowSeconds() >= d->warmupUntil;
    // One operand set per iteration, in rotation (see "OPERAND SETS"). With
    // the fill off there is one set and this is the historical dA/dB/dRef.
    const OperandSet &set = d->sets[d->nextSet];
    d->nextSet = (d->nextSet + 1) % d->sets.size();
    cudaEventRecord(d->evStart.get(), d->stream.get());
    sgemmKernel<<<dim3(d->n / kTileN, d->n / kTileM), dim3(kBlockDim, kBlockDim), 0, d->stream.get()>>>(
        set.a, set.b, d->dC.get(), d->n);
    cudaEventRecord(d->evStop.get(), d->stream.get());
    const int verifyBlocks = std::min(65535, std::max(1, d->props.multiProcessorCount * 32));
    verifyKernel<<<verifyBlocks, 256, 0, d->stream.get()>>>(d->dC.get(), set.ref, d->elems, d->dCounters.get());
    // A launch-configuration error is reported synchronously by
    // cudaGetLastError, not by the later synchronise/query. Checking only the
    // query would let a kernel that never ran look like a completed iteration.
    const cudaError_t launchErr = cudaGetLastError();
    if (launchErr != cudaSuccess) {
      if (d->iterations > 0) {
        // The same launch succeeded before. A sticky error surfacing here is
        // the device going away under load, not a bad launch configuration.
        latchFault(d, "device lost mid-soak after " + std::to_string(d->iterations) +
                          " iteration(s): " + cudaGetErrorString(launchErr),
                   /*lost=*/true);
        return;
      }
      d->exitCode = kExitError;
      d->detail = std::string("soak launch failed: ") + cudaGetErrorString(launchErr);
      d->active = false;
      return;
    }
    d->launched = true;
    hangwatch::Guard::launched(d->index);
  };

  // started/warmupUntil/deadline are the caller's to set, before this runs —
  // sequential mode gives each device its own later start time than the last,
  // and overwriting them here would collapse every device's warm-up window to
  // zero the instant its first kernel launched.
  // A scheduled duty cycle can start a device OFF (waiting for the shared
  // start), and that device must not put a kernel on the board early.
  // A device the load ramp (#761) holds back starts in the idle branch below
  // instead, as soon as its own share of the ramp period comes round.
  for (DeviceCtx *d : active) {
    if ((duty == nullptr || d->dutyOn) && loadAllowed(d, nowSeconds())) launchOne(d);
  }

  for (;;) {
    bool anyActive = false;
    for (DeviceCtx *d : active) {
      if (!d->active) continue;
      anyActive = true;
      cudaSetDevice(d->index);

      // Duty cycle (power-swing only): flip the phase purely on wall clock,
      // independent of whether a kernel happens to be in flight. Guarded on
      // duty != nullptr so thermal-soak and gpu-burn, which never pass one,
      // never touch d->dutyOn/d->dutyPhaseUntil at all.
      if (duty != nullptr && nowSeconds() >= d->dutyPhaseUntil) {
        const double flipAt = nowSeconds();
        DutyPhase next;
        if (duty->schedule) {
          next = duty->schedule(flipAt);
        } else {
          next.on = !d->dutyOn;
          next.edge = flipAt;
          next.until = flipAt + (next.on ? duty->onSeconds : duty->offSeconds);
        }
        const bool flipped = next.on != d->dutyOn;
        d->dutyOn = next.on;
        d->dutyPhaseUntil = next.until;
        if (!flipped) {
          // Only reachable under a schedule, and only when this loop was late
          // by a whole phase: nothing to do but wait for the next edge.
        } else if (d->dutyOn) {
          // OFF -> ON: entering a ramp.
          d->dutyTransitions++;
          d->dutyRampWindowUntil = flipAt + duty->rampWindowSeconds;
          d->dutyRampReasonCounted = false;
          if (duty->schedule) {
            const double lag = std::max(0.0, flipAt - next.edge);
            d->syncSteps++;
            d->syncLagSumS += lag;
            d->syncLagMaxS = std::max(d->syncLagMaxS, lag);
          }
        } else {
          // ON -> OFF: seed the baseline reasons the next ramp will be
          // compared against, from whatever was last sampled under load —
          // still the tail of the ON phase, not the steady OFF state itself.
          // The sampling block below keeps refining this every tick for as
          // long as the device stays idle, so by the time the next OFF->ON
          // flip happens it reflects the actual steady state right before
          // the ramp; this seed only matters if the OFF phase ends before any
          // sample lands in it at all. Left untouched when reasons are not
          // currently readable — an unsupported read must never silently
          // become "no reasons".
          if (d->samplerOk.reasons) d->dutySteadyReasonMask = d->s.lastReasonMask;
        }
      }

      if (d->launched) {
        const cudaError_t q = cudaStreamQuery(d->stream.get());
        if (q != cudaErrorNotReady) hangwatch::Guard::settled(d->index);
        if (q == cudaSuccess) {
          d->launched = false;
          d->iterations++;
          if (d->measuringThisLaunch) {
            float ms = 0.0f;
            if (cudaEventElapsedTime(&ms, d->evStart.get(), d->evStop.get()) == cudaSuccess && ms > 0.0f) {
              d->totalFlops += d->flopsPerGemm;
              d->totalGemmSeconds += ms / 1000.0;
              devlog::process().throughput(d->index, devlog::wallNow(), d->flopsPerGemm / (ms / 1000.0) / 1e12);
            }
          }
          const cudaError_t readErr = cudaMemcpy(d->hostCounters, d->dCounters.get(), sizeof(d->hostCounters),
                                                 cudaMemcpyDeviceToHost);
          if (readErr != cudaSuccess) {
            // iterations already counts THIS one, so > 1 means an earlier
            // iteration's counters were read from this same buffer.
            if (d->iterations > 1) {
              latchFault(d, "device lost mid-soak after " + std::to_string(d->iterations - 1) +
                                " iteration(s): could not read the device counter block: " +
                                cudaGetErrorString(readErr),
                         /*lost=*/true);
              continue;
            }
            d->exitCode = kExitError;
            d->detail = "could not read the device counter block";
            d->active = false;
            continue;
          }
          if (d->hostCounters[kCounterMiscompares] > d->prevMiscompares) {
            devlog::process().event(d->index, devlog::wallNow(), "miscompare",
                                    std::to_string(d->hostCounters[kCounterMiscompares] - d->prevMiscompares) +
                                        " new miscompare(s), first bad index " +
                                        std::to_string(d->hostCounters[kCounterFirstBadIndex]));
            d->sdcDetections++;
            d->prevMiscompares = d->hostCounters[kCounterMiscompares];
          }
          if (d->hostCounters[kCounterMiscompares] > 0 || d->hostCounters[kCounterNonfinite] > 0) {
            latchFault(d, std::to_string(d->hostCounters[kCounterMiscompares]) + " wrong and " +
                              std::to_string(d->hostCounters[kCounterNonfinite]) +
                              " non-finite element(s) in iteration " + std::to_string(d->iterations) +
                              " — the part returned a different answer to identical arithmetic",
                       /*lost=*/false);
            continue;
          }
          if (nowSeconds() >= d->deadline) {
            d->active = false; // this device's window is done
          } else if ((duty == nullptr || d->dutyOn) && loadAllowed(d, nowSeconds())) {
            launchOne(d);
          }
          // else: duty cycling and this device is in its OFF phase, or the
          // load ramp is holding it — stay genuinely idle (no kernel in
          // flight) until the next ON flip or the device's next ramp share.
        } else if (q != cudaErrorNotReady) {
          if (d->iterations > 0) {
            // The kernel completed on this device before and died now: off the
            // bus, an uncorrectable ECC error, an Xid. That is a fact about the
            // part, and exit 3 would let the operator retry it into a pass.
            latchFault(d, "device lost mid-soak after " + std::to_string(d->iterations) +
                              " iteration(s): " + cudaGetErrorString(q),
                       /*lost=*/true);
          } else {
            d->exitCode = kExitError;
            d->detail = std::string("soak kernel failed: ") + cudaGetErrorString(q);
            d->active = false;
          }
        }
      } else if (duty != nullptr) {
        // Idle (off-phase) device. This is the ONLY place that can end its
        // window: unlike every other kind, a duty-cycled device can sit here
        // (launched == false) for a whole off-phase without ever re-entering
        // the branch above, which is where the deadline is normally checked
        // right after a kernel completes. Without this, a device whose
        // deadline passed while idle would never be marked inactive — it
        // would keep oscillating phases with nothing to launch, and
        // runActiveDevices would never see anyActive go false, hanging the
        // whole call (and so the whole node's run) indefinitely past its
        // self-imposed deadline.
        if (nowSeconds() >= d->deadline) {
          d->active = false; // this device's window is done
        } else if (d->dutyOn) {
          // Just flipped back ON: kick off a fresh launch. Every non-duty
          // kind never reaches this branch at all, because `launched` stays
          // true for them from the first launchOne() call above until the
          // device's own deadline.
          launchOne(d);
        }
      } else {
        // Held back by the load ramp (#761), the only way a device with no
        // duty cycle is ever idle. Without a ramp this branch is unreachable,
        // for the reason the comment above gives. Like an off-phase device,
        // it has to end its own window here.
        if (nowSeconds() >= d->deadline) {
          d->active = false; // this device's window is done
        } else if (loadAllowed(d, nowSeconds())) {
          launchOne(d);
        }
      }

      const double now = nowSeconds();
      if (now - d->lastSampleAt >= sampleIntervalS && !inLoadRamp(d, now)) {
        // takeSample() bails out before touching *anything* — including
        // s->n — the instant its own SM-clock read fails (the one read it
        // makes with no SamplerState gate). A transient failure on that
        // single call must not be read as "a sample landed here": without
        // this check, the ramp-window bookkeeping below would fold in
        // whatever lastSm/lastPowerW/lastReasonMask happened to hold from a
        // PREVIOUS tick (or their zero default, on a device's very first
        // sample ever) as though it were current — silently understating a
        // real clock dip, or fabricating a false one, exactly during the
        // event this kind exists to catch.
        const long nBefore = d->s.n;
        // Utilization is judged over ON-phase samples only: an OFF-phase
        // sample reads idle by design, not because the load failed to land.
        takeSample(nvml, d->nvdev, &d->s, &d->samplerOk, duty == nullptr || d->dutyOn);
        d->lastSampleAt = now;
        const bool sampleLanded = d->s.n > nBefore;
        if (sampleLanded) {
          soakseries::Point p;
          p.t = static_cast<float>(now - d->started);
          p.warmup = now < d->warmupUntil;
          p.smMHz = d->s.lastSm;
          p.haveTemp = d->s.lastTempOk;
          p.tempC = static_cast<float>(d->s.lastTempC);
          p.havePower = d->s.lastPowerOk;
          p.powerW = static_cast<float>(d->s.lastPowerW);
          p.haveMask = d->s.lastMaskOk;
          p.throttleMask = d->s.lastReasonMask;
          d->s.series.add(p);
          // #755: the same reading, wall-clock timed, into the bucketed log.
          devlog::Sample ds;
          ds.haveTemp = p.haveTemp;
          ds.tempC = p.tempC;
          ds.havePower = p.havePower;
          ds.powerW = p.powerW;
          ds.haveSm = true;
          ds.smMHz = p.smMHz;
          ds.haveMask = p.haveMask;
          ds.throttleMask = p.throttleMask;
          devlog::process().sample(d->index, devlog::wallNow(), ds);
        }

        // While genuinely idle (OFF phase), keep the "steady" throttle-reason
        // baseline current with the latest reading — not just the one frozen
        // at the ON->OFF flip, which would still describe the tail of the
        // load rather than the steady state the next ramp is actually
        // compared against. Continuously refreshed here, so by the time the
        // OFF->ON flip happens the baseline is whatever was ACTUALLY true
        // right before the ramp, matching what swing_new_throttle_events'
        // own registered description promises.
        if (duty != nullptr && !d->dutyOn && sampleLanded && d->samplerOk.reasons) {
          d->dutySteadyReasonMask = d->s.lastReasonMask;
        }

        // Ramp-window bookkeeping, right after a fresh sample — see the
        // Samples.last* fields' comment for why the INSTANTANEOUS reading is
        // what this needs rather than the cumulative statistics above.
        if (duty != nullptr && sampleLanded && d->dutyRampWindowUntil > 0 && now <= d->dutyRampWindowUntil) {
          d->dutyRampSampleSeen = true;
          d->dutyRampWorstSmMHz = std::min(d->dutyRampWorstSmMHz, d->s.lastSm);
          if (d->samplerOk.power) {
            d->dutyRampPeakPowerW = std::max(d->dutyRampPeakPowerW, d->s.lastPowerW);
          }
          if (d->samplerOk.reasons && !d->dutyRampReasonCounted) {
            const unsigned long long newBits = d->s.lastReasonMask & ~d->dutySteadyReasonMask;
            if (newBits != 0) {
              d->dutySwingReasonMask |= newBits;
              d->dutySwingReasonEvents++;
              d->dutyRampReasonCounted = true;
            }
          }
        }
      }
    }
    if (!anyActive) break;

    const double now = nowSeconds();
    if (now - lastProgress >= static_cast<double>(progressIntervalS)) {
      // Drained on the same cadence as every other periodic signal, for the
      // same reason a single-device run does: a pod killed between two
      // progress prints still has an xidCount current as of the last drain.
      // The watch is process-wide, not per device.
      xidWatch.Collect([&](const kmsg::Record &r) {
        xidTally.ObserveNvidia(r);
        kmsg::Signature sig;
        if (kmsg::ClassifyLine(r.msg, &sig) && sig.family == "xid") {
          devlog::process().event(-1, devlog::wallNow(), "xid", r.msg);
        }
      });
      emitDeviceMeasurementImpl(k, reportable, foldRules, nvml, seq, nowSeconds() - runStart, visible,
                               windowS, mode, /*underMig=*/false, /*final=*/false, xidWatch, xidTally,
                               duty);
      lastProgress = now;
    }
    sleepMillis(kPollMillis);
  }
}

// ── the engine ──────────────────────────────────────────────────────────────

// Run drives the whole soak — across every device the pod was allocated — and
// fills *m with the fold. It returns 0 when at least one device measured
// cleanly and the caller may now judge the hardware from the folded
// Measurement; any other return is a process exit code and the marker has
// ALREADY been printed.
inline int run(const Keys &k, const std::vector<devices::FoldRule> &foldRules, Measurement *m,
               const DutyCycle *duty = nullptr) {
  // ── /dev/kmsg, opened before anything else in this function ────────────────
  //
  // One watch for the whole pod, not per device — see the Measurement comment.
  // Positioning happens here, deliberately before config parsing and every
  // CUDA/NVML call below: the window this soak reports Xids over should start
  // as close to process start as this runner can make it.
  kmsg::Watch xidWatch;
  kmsg::Tally xidTally;
  m->xidAvailable = xidWatch.Available();
  m->xidUnavailableReason = xidWatch.Why();

  // ── configuration ─────────────────────────────────────────────────────────
  std::string cfgErr;
  long durationSeconds = 0, sampleIntervalMs = 0, progressIntervalS = 0, matrixN = 0;
  long injectMiscompares = 0;
  if (!envLong("BURNIN_DURATION_SECONDS", kDefaultDurationSeconds, &durationSeconds, &cfgErr) ||
      !envLong("BURNIN_SOAK_SAMPLE_INTERVAL_MS", 250, &sampleIntervalMs, &cfgErr) ||
      !envLong("BURNIN_SOAK_PROGRESS_INTERVAL_S", 15, &progressIntervalS, &cfgErr) ||
      !envLong("BURNIN_SOAK_MATRIX_N", kDefaultMatrixN, &matrixN, &cfgErr) ||
      !envLong("BURNIN_SOAK_INJECT_MISCOMPARES", 0, &injectMiscompares, &cfgErr)) {
    return errored(k, cfgErr);
  }
  // #649: 0 (the default) is the soak's historical single operand set.
  const vram::FractionChoice memFrac = vram::parseFraction(
      "BURNIN_SOAK_MEMORY_FRACTION", std::getenv("BURNIN_SOAK_MEMORY_FRACTION"), 0.0, /*zeroMeansOff=*/true);
  if (!memFrac.ok) return errored(k, memFrac.message);
  if (!memFrac.message.empty()) warn(memFrac.message);
  if (injectMiscompares < 0) injectMiscompares = 0;
  // The previous clean segment's reference digest, carried by the operator.
  // Malformed is an Error, not a skipped check: a drift gate would otherwise
  // pass on a comparison that never ran.
  unsigned long long carriedDigest = 0;
  bool haveCarriedDigest = false;
  if (!devices::parseReferenceDigest(std::getenv("BURNIN_SOAK_REFERENCE_DIGEST"), &carriedDigest,
                                     &haveCarriedDigest)) {
    return errored(k, "BURNIN_SOAK_REFERENCE_DIGEST is not a decimal integer below 2^52");
  }
  // This segment's operand seed, derived by the operator from the run and the
  // segment index. Unset is seed 0: the operands every earlier image used.
  unsigned int segmentSeed = 0;
  bool haveSegmentSeed = false;
  if (!devices::parseSegmentSeed(std::getenv("BURNIN_SOAK_SEGMENT_SEED"), &segmentSeed, &haveSegmentSeed)) {
    return errored(k, "BURNIN_SOAK_SEGMENT_SEED is not a decimal integer below 2^32");
  }
  const long durationRequested = durationSeconds;
  if (durationSeconds < kMinDurationSeconds) {
    warn("BURNIN_DURATION_SECONDS raised to the " + std::to_string(kMinDurationSeconds) +
         "s floor; a shorter soak cannot reach a steady thermal or clock state");
    durationSeconds = kMinDurationSeconds;
  }
  sampleIntervalMs = std::max(10L, std::min(sampleIntervalMs, 5000L));
  progressIntervalS = std::max(5L, std::min(progressIntervalS, 3600L));
  if (matrixN < kMinMatrixN || matrixN > kMaxMatrixN) {
    warn("BURNIN_SOAK_MATRIX_N clamped into [" + std::to_string(kMinMatrixN) + "," +
         std::to_string(kMaxMatrixN) + "]");
    matrixN = std::max(static_cast<long>(kMinMatrixN), std::min(matrixN, static_cast<long>(kMaxMatrixN)));
  }
  std::printf("duration_requested_s=%ld\n", durationRequested);
  std::printf("sample_interval_ms=%ld\n", sampleIntervalMs);
  std::printf("progress_interval_s=%ld\n", progressIntervalS);
  std::printf("soak_memory_fraction=%.2f\n", memFrac.value);

  // ── how many devices, and how ────────────────────────────────────────────
  int visible = 0;
  const cudaError_t countErr = cudaGetDeviceCount(&visible);
  if (countErr != cudaSuccess && countErr != cudaErrorNoDevice) {
    return errored(k, std::string("cudaGetDeviceCount: ") + cudaGetErrorString(countErr));
  }
  if (countErr == cudaErrorNoDevice) visible = 0;

  const devices::Budget budget = devices::parseBudget(std::getenv("BURNIN_RESOURCE_LIMITS"), devices::nvidiaResources());
  const devices::Plan plan = devices::planIteration(visible, budget, devices::parseExpected(std::getenv(devices::kExpectedEnv)));
  if (plan.outcome == devices::Plan::Fail) return fail(k, plan.message);
  if (plan.outcome == devices::Plan::Skip) return skip(k, plan.message);
  if (plan.outcome == devices::Plan::Error) return errored(k, plan.message);
  const int planCount = plan.count;

  const char *concEnv = std::getenv("BURNIN_DEVICE_CONCURRENCY");
  const devices::ConcurrencyChoice conc = devices::resolveConcurrency(concEnv, devices::Concurrency::All);
  if (!conc.recognised) {
    warn(std::string("BURNIN_DEVICE_CONCURRENCY=\"") + concEnv +
         "\" is neither \"all\" nor \"sequential\"; using this kind's default (all)");
  }
  // Duty-cycling under Sequential concurrency runs one device's whole window
  // before the next device even starts, so no two devices are ever ramping at
  // the same wall-clock moment — which is the specific board-wide event
  // power-swing exists to catch (a PSU sagging when SEVERAL GPUs ramp
  // together). It still measures something real per device, just not that.
  // At Group scope it is refused: the barrier aligns one start per node, so
  // only the first device would be in step with the rack.
  if (duty != nullptr && duty->startGate && conc.mode == devices::Concurrency::Sequential) {
    return errored(k, "BURNIN_DEVICE_CONCURRENCY=sequential cannot step a Group-scope rack: each device would "
                      "start on its own time, out of step with the other ranks; use the default (all)");
  }
  if (duty != nullptr && conc.recognised && conc.mode == devices::Concurrency::Sequential) {
    warn("BURNIN_DEVICE_CONCURRENCY=sequential duty-cycles each device on its "
         "own schedule, one at a time — no two devices ever ramp together, so "
         "this run cannot observe a board-wide power-delivery transient. Use "
         "the default (all) for that.");
  }
  const long windowS = devices::deviceWindowSeconds(durationSeconds, planCount, conc.mode);
  // Mirrors the single-device engine's own warm-up derivation exactly, applied
  // to the device's own window rather than the whole test's duration.
  long warmupSeconds = std::max(5L, std::min(30L, windowS / 10));
  if (warmupSeconds >= windowS) warmupSeconds = windowS / 3;
  const long effectiveWarmup = warmupSeconds;

  std::printf("device_window_s=%ld\n", windowS);
  std::printf("warmup_s=%ld\n", effectiveWarmup);

  // ── the load ramp (#761) ────────────────────────────────────────────────
  // Malformed is an Error rather than "no ramp": a node that silently steps to
  // full load is exactly what the request was made to prevent.
  std::string rampErr;
  if (!loadramp::parse(std::getenv("BURNIN_LOAD_RAMP_SECONDS"), std::getenv("BURNIN_LOAD_RAMP_STEPS"), &loadRamp,
                       &rampErr)) {
    return errored(k, rampErr);
  }
  if (loadRamp.active() && duty != nullptr) {
    warn("BURNIN_LOAD_RAMP_SECONDS ignored: a duty-cycled run's load already moves in steps, and a ramp would "
         "blunt the edges it measures");
    loadRamp = loadramp::Ramp{};
  }
  if (loadRamp.active() && loadRamp.seconds > static_cast<double>(windowS) / 2.0) {
    loadRamp.seconds = static_cast<double>(windowS) / 2.0;
    warn("BURNIN_LOAD_RAMP_SECONDS shortened to half of the " + std::to_string(windowS) +
         "s device window; the window must mostly be measured at full load");
  }
  if (loadRamp.active()) {
    std::printf("load_ramp_s=%.0f\n", loadRamp.seconds);
    std::printf("load_ramp_steps=%ld\n", loadRamp.steps);
  }

  // Documented as always emitted (README: "Proving the detector works"), so
  // the key stays exactly `faults_injected` — the requested count. Each
  // device clamps it to its OWN elems (which can differ across a
  // heterogeneous board, or when free memory shrinks the matrix) before
  // actually injecting, in setupDevice; this line is the config as asked for.
  std::printf("faults_injected=%ld\n", injectMiscompares);
  if (injectMiscompares > 0) {
    warn("BURNIN_SOAK_INJECT_MISCOMPARES=" + std::to_string(injectMiscompares) +
         " corrupted the reference on purpose; this run is a self-test of the detector and is "
         "NOT a verdict about this hardware");
  }

  // ── NVML, opened ONCE for the whole process ─────────────────────────────
  // An accelerator IS present at this point (Skip already returned otherwise).
  // If its management library is missing, the container was built or run
  // without the "utility" driver capability — a misconfiguration, not a
  // property of the hardware.
  nvmlrt::Library nvml;
  std::string nvmlErr;
  if (!nvml.open(&nvmlErr)) {
    emitCommon();
    return errored(k, nvmlErr +
                          " (an accelerator is visible, so this is a container/driver "
                          "misconfiguration: NVIDIA_DRIVER_CAPABILITIES must include 'utility')");
  }
  nvmlrt::Return rc = nvml.init();
  if (rc != nvmlrt::kSuccess) {
    // The reason is read BEFORE close(): nvmlErrorString lives in the library
    // close() unloads, and calling it afterwards crashed the runner with no
    // marker (soakharness_test.go found it).
    const std::string why = std::string("nvmlInit: ") + nvml.errorString(rc);
    emitCommon();
    nvml.close();
    return errored(k, why);
  }
  if (nvml.systemGetDriverVersion != nullptr) {
    char driver[96] = {0};
    if (nvml.systemGetDriverVersion(driver, sizeof(driver)) == nvmlrt::kSuccess) {
      std::printf("driver_version=%s\n", burnin::devices::sanitizeValue(driver).c_str());
    }
  }

  // ── set up every device the plan admits ─────────────────────────────────
  std::vector<DeviceCtx> ctxs(planCount);
  for (int i = 0; i < planCount; ++i) {
    ctxs[i].index = i;
    setupDevice(&ctxs[i], static_cast<int>(matrixN), injectMiscompares, nvml, memFrac.value, segmentSeed);
  }

  // How much of each device the load covers (#952): the operand sets and C as
  // a share of the device's TOTAL memory, on the least-covered device that
  // set up. With the fill off this is the historical ~1 GiB working set, a
  // percent or two of a large part, and saying so is the point; with
  // BURNIN_SOAK_MEMORY_FRACTION it is what the fill actually reached, below
  // the requested fraction by the reserve (vram_budget.h) and by any set the
  // allocator refused. Omitted when no device could read its total.
  {
    double worst = -1.0;
    for (const auto &d : ctxs) {
      if (!d.active || d.memCoveragePct < 0.0) continue;
      if (worst < 0.0 || d.memCoveragePct < worst) worst = d.memCoveragePct;
    }
    if (worst >= 0.0) std::printf("soak_memory_coverage_pct=%.2f\n", worst);
  }

  std::vector<DeviceCtx *> allPtrs;
  for (auto &d : ctxs) allPtrs.push_back(&d);

  // The group start barrier: every device is set up and idle, nothing has
  // been loaded. A node with no device left to load does not join, so the
  // other ranks time out with an Error rather than report a rack step this
  // node took no part in.
  if (duty != nullptr && duty->startGate) {
    bool anyActive = false;
    for (const auto &d : ctxs) anyActive = anyActive || d.active;
    if (anyActive) {
      const std::string gateErr = duty->startGate();
      if (!gateErr.empty()) return errored(k, gateErr + "; hardware unjudged");
    }
  }

  // ── NVLink health, before the load (#679) ───────────────────────────────
  // The same per-link reader p2p-link-soak uses, over the same NVML library.
  // Optional entry points: a library without them leaves the device Unknown,
  // so the node figures are omitted and a gate on them fails closed.
  nvlinkhealth::Api nvlinkApi;
  if (nvml.handle != nullptr) {
    void *p = dlsym(nvml.handle, "nvmlDeviceGetNvLinkState");
    __builtin_memcpy(&nvlinkApi.state, &p, sizeof(nvlinkApi.state));
    p = dlsym(nvml.handle, "nvmlDeviceGetNvLinkErrorCounter");
    __builtin_memcpy(&nvlinkApi.counter, &p, sizeof(nvlinkApi.counter));
    nvlinkApi.fields = nvml.deviceGetFieldValues;
  }
  for (auto &d : ctxs) {
    if (!d.active) continue;
    d.nvlinkBefore = nvlinkhealth::Take(d.haveHandle ? d.nvdev : nullptr, nvlinkApi);
    d.nvlinkTaken = true;
  }

  const double runStart = nowSeconds();
  long seq = 0;
  // A kernel that never completes would otherwise hold the soak to its
  // deadline while the poll loop kept printing snapshots (hang_watch.h).
  hangwatch::Guard hangGuard(k.markerPrefix, kExitError);

  if (conc.mode == devices::Concurrency::All) {
    // Every device starts together, so the reportable set is the active set
    // itself for the whole call — nothing outside it will ever start later.
    std::vector<DeviceCtx *> active;
    for (auto &d : ctxs) {
      if (!d.active) continue;
      d.started = nowSeconds();
      teleReadCounters(nvml, d.nvdev, &d.s.tele, /*start=*/true);
      d.warmupUntil = d.started + effectiveWarmup;
      d.deadline = d.started + windowS;
      // Nothing measured during the load ramp counts (#761); see inLoadRamp.
      d.rampPhase = loadramp::phaseFor(static_cast<int>(active.size()), planCount);
      if (loadRamp.active()) d.warmupUntil = std::max(d.warmupUntil, d.started + loadRamp.seconds);
      // Every device starts in the ON phase (DeviceCtx::dutyOn defaults true),
      // so its first dutyPhaseUntil is one onSeconds out from its own start —
      // set here, beside warmupUntil/deadline, rather than left at DeviceCtx's
      // compile-time default of 0.0, which would make the very first poll
      // pass see nowSeconds() >= dutyPhaseUntil and flip immediately. Under a
      // shared schedule (#686) the schedule decides instead — see initDutyPhase.
      initDutyPhase(&d.dutyOn, &d.dutyPhaseUntil, &d.warmupUntil, &d.deadline, d.started, static_cast<double>(windowS), duty);
      active.push_back(&d);
    }
    if (!active.empty()) {
      runActiveDevices(active, active, nvml, sampleIntervalMs, progressIntervalS, k, foldRules, xidWatch,
                       xidTally, &seq, visible, windowS, conc.mode, runStart, duty);
    }
  } else {
    // One device at a time. `reportable` for device i's call is every earlier
    // device (already finished, real data) plus device i itself — never a
    // device that has not started, which is what keeps sequential-mode
    // periodic snapshots from reading as a probe failure on the devices still
    // waiting their turn.
    std::vector<DeviceCtx *> finishedSoFar;
    const DeviceCtx *faulted = nullptr;
    for (auto &d : ctxs) {
      if (!d.active) continue;
      if (faulted != nullptr) {
        // The soak stops at the first fault (see latchFault), so the devices
        // still waiting their turn are never started. Error, not Pass: they
        // were not measured, and combineExitCodes ranks the fault above it.
        d.active = false;
        d.exitCode = kExitError;
        d.detail = "not run: the soak stopped at a fault on device " + std::to_string(faulted->index);
        continue;
      }
      std::vector<DeviceCtx *> one = {&d};
      std::vector<DeviceCtx *> reportable = finishedSoFar;
      reportable.push_back(&d);
      d.started = nowSeconds();
      teleReadCounters(nvml, d.nvdev, &d.s.tele, /*start=*/true);
      d.warmupUntil = d.started + effectiveWarmup;
      d.deadline = d.started + windowS;
      if (loadRamp.active()) d.warmupUntil = std::max(d.warmupUntil, d.started + loadRamp.seconds);
      initDutyPhase(&d.dutyOn, &d.dutyPhaseUntil, &d.warmupUntil, &d.deadline, d.started, static_cast<double>(windowS), duty);
      runActiveDevices(one, reportable, nvml, sampleIntervalMs, progressIntervalS, k, foldRules, xidWatch,
                       xidTally, &seq, visible, windowS, conc.mode, runStart, duty);
      finishedSoFar.push_back(&d);
      if (d.exitCode == kExitFail) faulted = &d;
    }
  }

  const double finished = nowSeconds();
  xidWatch.Collect([&](const kmsg::Record &r) {
    xidTally.ObserveNvidia(r);
    kmsg::Signature sig;
    if (kmsg::ClassifyLine(r.msg, &sig) && sig.family == "xid") {
      devlog::process().event(-1, devlog::wallNow(), "xid", r.msg);
    }
  });
  m->xidAvailable = xidWatch.Available();
  m->xidDropped = xidWatch.Dropped();
  m->xidUnavailableReason = xidWatch.Why();
  m->xidCount = xidTally.xidCount;
  m->haveLastXidCode = xidTally.haveLastXidCode;
  m->lastXidCode = xidTally.lastXidCode;
  std::vector<DeviceCtx *> fatalScope;
  for (auto &d : ctxs) fatalScope.push_back(&d);
  const std::vector<std::string> devicesUnderTest = pciAddressesOf(fatalScope);
  m->xidFatalOnTest = xidTally.FatalOn(devicesUnderTest);
  m->xidFatalElsewhere = xidTally.FatalElsewhere(devicesUnderTest);
  m->xidFatalLabel = xidTally.FatalLabel();
  m->sxidFatal = xidTally.sxidFatal;
  m->kmsgEvidence = kmsg::EvidenceLines(xidTally, xidWatch);

  // ── final report ─────────────────────────────────────────────────────────
  bool underMig = false;
  for (auto &d : ctxs) {
    if (d.exitCode == kExitSkip) underMig = true;
  }
  emitDeviceMeasurementImpl(k, allPtrs, foldRules, nvml, &seq, finished - runStart, visible, windowS, conc.mode,
                           underMig, /*final=*/true, xidWatch, xidTally, duty);
  // How many devices stopped responding after completing an iteration. Always
  // printed: 0 is a positive fact, since every device's stream was polled to
  // the end of its window or to the fault that ended the soak.
  {
    int lost = 0;
    for (auto &d : ctxs) lost += d.lost ? 1 : 0;
    std::printf("device_lost=%d\n", lost);
  }
  // NVLink health across the whole load (#679): every device that started,
  // each link differenced on its own. The node figures (nvlink_links_down,
  // _slowed, _link_speed_min_mbs, _symbol_errors, _effective_errors) are for a
  // profile to gate, as at p2p-link-soak: n/a on a part with no NVLink,
  // omitted when any device's links could not be read. The per-link record is
  // the nvlink-links.jsonl artifact.
  {
    std::vector<nvlinkhealth::Window> links;
    std::vector<std::string> ids;
    for (auto &d : ctxs) {
      if (!d.nvlinkTaken) continue;
      const nvlinkhealth::Snapshot after = nvlinkhealth::Take(d.haveHandle ? d.nvdev : nullptr, nvlinkApi);
      links.push_back(nvlinkhealth::Compare(d.nvlinkBefore, after));
      ids.push_back(d.busIdOk ? d.busId : std::string());
    }
    if (!links.empty()) {
      nvlinkhealth::PrintNode(stdout, nvlinkhealth::Fold(links));
      std::fputs(nvlinkhealth::RenderLinks(links, ids).c_str(), stdout);
    }
  }

  // Re-fold once more into *m for the caller's own assertions, from exactly
  // the same reports the final emission just printed.
  std::vector<devices::DeviceReport> finalReports;
  for (auto &d : ctxs) {
    if (d.iterations == 0 && d.exitCode != kExitPass) continue;
    finalReports.push_back(buildDeviceReport(d, k, nvml, duty));
  }
  const devices::Folded finalFold =
      devices::fold(finalReports, foldRules, foldRules.empty() ? nullptr : foldRules.front().key);
  fillMeasurementFromFold(m, finalFold);
  m->elapsedS = finished - runStart;
  if (!finalReports.empty()) {
    m->iterations = ctxs.front().iterations;
    m->sdcDetections = ctxs.front().sdcDetections;
  }
  {
    std::vector<const DeviceCtx *> finalDevs;
    for (const auto &d : ctxs) {
      if (d.iterations == 0 && d.exitCode != kExitPass) continue;
      finalDevs.push_back(&d);
    }
    eccSupportOf(m, finalDevs, finalReports);
  }
  if (!ctxs.empty() && ctxs.front().s.reasonsN > 0) {
    m->throttleKnown = m->throttleKnown || ctxs.front().s.reasonsN > 0;
    m->reasonMask = ctxs.front().s.reasonMask;
    m->powerCapEvents = ctxs.front().s.powerCapEvents;
  }
  if (!ctxs.empty() && ctxs.front().s.util.known()) {
    m->utilKnown = true;
    m->meanUtilPct = ctxs.front().s.util.meanGpu();
  }
  if (!ctxs.empty() && ctxs.front().s.tempN > 0) {
    m->tempKnown = m->tempKnown || ctxs.front().s.tempN > 0;
    m->meanTempC = ctxs.front().s.mean(ctxs.front().s.tempSum, ctxs.front().s.tempN);
  }

  // The sample-level summary. Device 0 only, matching every other "evidence,
  // not folded" field above — the per-device.json artifact is the sound
  // cross-device attribution, and this is the same quick-read single-device
  // fleets have always had.
  if (!ctxs.empty()) {
    const DeviceCtx &d0 = ctxs.front();
    std::printf("samples_taken=%ld\n", d0.s.n);
    // Whether the clock settled is not printed here: `burnin compare --drift`
    // fits it from the telemetry.jsonl artifact below (soak_series.h).
    std::printf("gemm_active_s=%.2f\n", d0.totalGemmSeconds);
    if (d0.s.n > 0) {
      if (d0.ratedKnown) {
        std::printf("smClockMHz=%.0f\n", d0.s.smSum / d0.s.n);
        std::printf("min_sm_clock_pct=%.2f\n", 100.0 * d0.s.smMin / d0.ratedBoostMHz);
        std::printf("max_sm_clock_pct=%.2f\n", 100.0 * d0.s.smMax / d0.ratedBoostMHz);
      }
      if (d0.s.memN > 0) std::printf("memClockMHz=%.0f\n", d0.s.memSum / d0.s.memN);
      if (d0.s.powerN > 0) std::printf("mean_power_w=%.2f\n", d0.s.mean(d0.s.powerSum, d0.s.powerN));
      if (d0.s.util.known()) {
        std::printf("gpu_utilization_pct=%.2f\n", d0.s.util.meanGpu());
        std::printf("mem_utilization_pct=%.2f\n", d0.s.util.meanMem());
      }
      if (d0.s.reasonsN > 0) {
        std::printf("throttled_samples=%ld\n", d0.s.protectedSamples);
        std::printf("throttle_reasons_mask=%llu\n", d0.s.reasonMask);
        std::string labels;
        for (int i = 0; i < kNumReasonBits; ++i) {
          std::printf("%s%ld\n", kReasonBits[i].key, d0.s.reasonCount[i]);
          if ((d0.s.reasonMask & kReasonBits[i].bit) != 0) {
            if (!labels.empty()) labels += ",";
            labels += kReasonBits[i].label;
          }
        }
        std::printf("throttle_reasons=%s\n", burnin::devices::sanitizeValue(labels.empty() ? "none" : labels.c_str()).c_str());
        std::printf("thermal_throttle_latched=%s\n",
                    (d0.s.reasonMask & kThermalReasons) != 0 ? "true" : "false");
        // Duty-cycle evidence (power-swing only): the same label rendering as
        // throttle_reasons= above, over dutySwingReasonMask instead of the
        // whole-run reasonMask — device 0 only, matching every other field in
        // this block. Never printed for thermal-soak/gpu-burn, whose calls
        // pass no DutyCycle and whose dutySwingReasonMask therefore stays 0
        // for a reason unrelated to what actually happened on the part.
        if (duty != nullptr) {
          std::string swingLabels;
          for (int i = 0; i < kNumReasonBits; ++i) {
            if ((d0.dutySwingReasonMask & kReasonBits[i].bit) != 0) {
              if (!swingLabels.empty()) swingLabels += ",";
              swingLabels += kReasonBits[i].label;
            }
          }
          std::printf("swing_new_throttle_reasons=%s\n", burnin::devices::sanitizeValue(swingLabels.empty() ? "none" : swingLabels.c_str()).c_str());
        }
      }
    }
    if (d0.hostCounters[kCounterFirstBadIndex] != ~0ULL) {
      std::printf("first_miscompare_index=%llu\n", d0.hostCounters[kCounterFirstBadIndex]);
    }
  }

  // The cross-segment reference digest. Only when EVERY planned device produced
  // one: a node digest over a subset would differ from the last segment's for a
  // reason that is not the part's arithmetic.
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
      devices::printReferenceDigest(stdout, devices::combineReferenceDigests(digests), segmentSeed, haveCarriedDigest,
                                    carriedDigest);
      devices::printDeviceReferenceDigests(stdout, perDevice);
    }
  }

  // #546: the per-sample series, every device, once, after the final report.
  // 200 KiB leaves headroom under pkg/runner's 256 KiB artifact cap; a series
  // that would not fit is thinned evenly rather than refused whole.
  {
    std::vector<soakseries::DeviceSeries> series;
    for (const auto &d : ctxs) {
      if (!d.s.series.points().empty()) series.push_back({d.index, &d.s.series});
    }
    if (!series.empty()) {
      std::fputs(soakseries::renderArtifact(series, 200 * 1024, sampleIntervalMs / 1000.0).c_str(), stdout);
    }
  }
  // #755: the bucketed series and the event log, every device, UTC-timed. The
  // ECC delta each device's final report carries goes in as an event first.
  for (const auto &r : finalReports) {
    const auto ecc = r.values.find("ecc_errors");
    if (ecc != r.values.end() && ecc->second > 0) {
      devlog::process().counter(r.index, devlog::wallNow(), "ecc", static_cast<unsigned long long>(ecc->second));
    }
  }
  if (!devlog::process().empty()) std::fputs(devlog::process().render(devlog::kArtifactBudget).c_str(), stdout);

  emitCommon();

  // ── combine per-device outcomes into the machinery exit code ────────────
  std::vector<int> codes;
  for (auto &d : ctxs) codes.push_back(d.exitCode);
  // A MIG device beside measured ones is set aside, not allowed to turn the
  // board into a Skip: the measured devices are judged, and the set-aside ones
  // are counted and named (device_fold.h, combineDeviceOutcomes).
  const devices::Combined outcome = devices::combineDeviceOutcomes(codes);
  const int combined = outcome.code;
  if (combined != kExitSkip) {
    std::printf("devices_unjudged=%d\n", outcome.unjudged);
    for (auto &d : ctxs) {
      if (d.exitCode == kExitSkip) {
        std::fprintf(stderr, "# device %d is not judged by this run: %s\n", d.index, d.detail.c_str());
      }
    }
  }

  for (auto &d : ctxs) releaseDevice(&d);
  nvml.close();

  if (combined == kExitFail) {
    // A device faulted after it had been measured (see latchFault). Every
    // metric is already on stdout; the verdict is the runner's own.
    std::string reasons;
    for (auto &d : ctxs) {
      if (d.exitCode == kExitFail && !d.detail.empty()) {
        if (!reasons.empty()) reasons += "; ";
        reasons += "device " + std::to_string(d.index) + ": " + d.detail;
      }
    }
    return fail(k, reasons.empty() ? "a device faulted during the soak" : reasons);
  }
  if (combined == kExitSkip) {
    // Every device that could not be measured was MIG; nothing was skipped
    // silently — the per-device mig_mode lines above already said which.
    return skip(k, "every allocated device is MIG-enabled; clock, temperature and power cannot be "
                   "attributed to one instance's load");
  }
  // A fatal kernel-log line on a device this run exercised is a hardware
  // finding, and it outranks an Error: a GPU that fell off the bus also makes
  // its own measurement fail, and reporting that as "could not measure" would
  // hide the cause. A watch that read nothing cannot reach here — see
  // kmsg/kmsg_watch.h. A fatal line on another device is only recorded.
  if (m->xidFatalOnTest > 0) {
    return fail(k, std::to_string(m->xidFatalOnTest) +
                       " fatal kernel-log event(s) on a device under test (" + m->xidFatalLabel +
                       "); the signature table classes these as hardware damage");
  }
  // A fatal NVSwitch SXid fails the run too, as at p2p-link-soak (#679): it
  // names a switch rather than a device under test, but per the Fabric Manager
  // user guide one on an access link surfaces on the GPU as Xid 74/45 and one
  // on a trunk link aborts every CUDA job on the fabric this load runs over.
  if (m->sxidFatal > 0) {
    return fail(k, std::to_string(m->sxidFatal) + " fatal NVSwitch SXid event(s) during the soak (" +
                       xidTally.SXidLabel() + ")");
  }
  if (combined == kExitError) {
    std::string reasons;
    for (auto &d : ctxs) {
      if (d.exitCode == kExitError && !d.detail.empty()) {
        if (!reasons.empty()) reasons += "; ";
        reasons += "device " + std::to_string(d.index) + ": " + d.detail;
      }
    }
    return errored(k, reasons.empty() ? "no device could be measured" : reasons);
  }
  if (finalReports.empty()) {
    return errored(k, "the soak completed no iterations on any device; nothing was measured");
  }
  // A load that did not land makes every sample unattributable. Refusing to
  // judge is the honest answer; calling it a hardware failure would condemn a
  // node for the runner's own problem.
  if (m->utilKnown && m->meanUtilPct < kMinCredibleUtilizationPct) {
    return errored(k, "device utilization averaged " +
                          std::to_string(static_cast<int>(m->meanUtilPct)) +
                          "% under load; the sampled clock and temperature are not attributable "
                          "to this test");
  }
  return 0;
}

} // namespace soak

#endif // GLIMMER_BURNIN_SOAK_CORE_CUH
