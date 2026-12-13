// pulse_train.cuh — power-swing's pulse mode: synchronised millisecond load
// steps on every device of a node.
//
// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.
//
// Original work, no third-party source. Selected with
// BURNIN_POWER_SWING_MODE=pulse; the default mode is the seconds-scale swing in
// soak_core.cuh and is unchanged by this file.
//
// WHAT THIS ADDS TO THE DEFAULT MODE
// ----------------------------------
// The default mode swings the GEMM load on a period of seconds (1 s floor) and
// reports what the clock and power did in the seconds after each ramp. That
// cannot reach the regime where VRM and PSU transients live: a load step whose
// edges are milliseconds apart, applied to every device on the board at the
// same instant so the shared power path sees the sum of the steps. This mode
// does that, and it judges the run on what such a step breaks:
//
//   - a device that is lost or needs a reset (NVML GPU_IS_LOST / RESET_REQUIRED)
//   - an Xid in the kernel log naming a device under test
//   - an uncorrectable ECC error
//   - the enforced power limit dropping below its starting value (the platform
//     capping the board in response to the step)
//   - a hardware-slowdown or power-brake throttle bit asserting that was not
//     asserted at idle before the steps began
//   - the load's own self-check (miscompare or non-finite result)
//
// Each is an event the run observed, not a comparison with a tuned number,
// which is why this mode can fail a node while the default mode stays
// thresholdless: nothing here needs a fleet baseline to mean "broken".
//
// THE STEP
// --------
// One host thread per device. Every thread computes the same step grid from a
// shared anchor — first edge = anchor + k * period — sleeps to just before the
// edge, spins the last 200 us, and launches the load kernel with a duration of
// (edge + on-phase - now), so the falling edge lands on the grid even when the
// launch was late. The kernel holds every SM in a timed FMA loop (global timer,
// not an iteration count) and exits by itself; the off-phase is no kernel in
// flight at all. Lateness against the grid is measured per step and reported,
// so the achieved synchronisation is a number rather than a claim.
//
// ACROSS NODES
// ------------
// If BURNIN_SYNC_START_UNIX_NS is set (the shared start the operator's
// power-sync annotation injects), the grid is anchored to it on CLOCK_REALTIME
// and every node with a synchronised clock steps in phase; a node that starts
// late joins at the next grid point rather than starting its own. Without it
// the grid is node-local on CLOCK_MONOTONIC. Cross-node alignment is only as
// good as the nodes' clock agreement, which must be well under the period.
//
// At GROUP scope (BURNIN_NRANKS set) the ranks do not trust the clocks: they
// meet at a start barrier (rack_barrier.h) once their devices are idle and
// ready, the root measures every rank's clock against its own, and releases
// them all at one instant expressed on each rank's own clock. The residual
// skew is bounded by measurement and reported (sync_barrier_skew_bound_ms).
//
// WHAT IT CANNOT SEE
// ------------------
// NVML's board power is averaged by the driver over a window that is longer
// than a millisecond-scale phase on most parts, so pulse_power_delta_w is a
// lower bound on the step amplitude and shrinks toward zero as the period
// shortens: on a 20 ms period it read the same in both phases (delta 0). The
// real edge — the rail's droop and the PSU's response — is only visible to a
// PSU or BMC power log or a scope on the rail.
//
// So the step is also read from NVML's instantaneous power field
// (NVML_FI_DEV_POWER_INSTANT) where the driver has it, at the same two sample
// points, and pulse_power_step_w is the smallest single-device on-minus-off
// step in those readings. Where any device's driver lacks the field it is n/a,
// never the averaged figure: a profile gating it as Required then fails as
// unmeasurable instead of passing a swing it could not see.

#ifndef GLIMMER_BURNIN_PULSE_TRAIN_CUH
#define GLIMMER_BURNIN_PULSE_TRAIN_CUH

#include <cuda_runtime.h>

#include <algorithm>
#include <atomic>
#include <cerrno>
#include <cmath>
#include <cstdio>
#include <cstdlib>
#include <ctime>
#include <deque>
#include <mutex>
#include <string>
#include <thread>
#include <vector>

#include "device_fold.h"
#include "kmsg/kmsg_watch.h"
#include "nvml_dynamic.h"
#include "pulse_core.h"
#include "rack_barrier.h"

namespace pulse {

// NVML return codes this mode acts on. NVML's published ABI values, declared
// here rather than in the shared nvml_dynamic.h so that header stays
// byte-identical across the soak family.
constexpr nvmlrt::Return kNvmlErrorGpuIsLost = 15;
constexpr nvmlrt::Return kNvmlErrorResetRequired = 16;

// The throttle bits a load step may not newly assert. Both are driven from
// outside the GPU's own power management: HW slowdown is the board's external
// slowdown input (thermal or power brake), power brake is the platform pulling
// the brake on the board. Software power capping is deliberately absent: a
// healthy part sits at its cap under load.
constexpr unsigned long long kStepFaultReasons = nvmlrt::kReasonHwSlowdown | nvmlrt::kReasonHwPowerBrakeSlowdown;

constexpr int kBlockThreads = 256;
// How long past its scheduled end a step may run before it is a hang.
constexpr long long kStepHangNs = 10000000000LL; // 10 s
// The host sleeps to this far before an edge and spins the rest.
constexpr long long kSpinNs = 200000; // 200 us

// ── the load ───────────────────────────────────────────────────────────────

struct KernelArgs {
  float a;
  float b;
  float ref[kChains];
};

__device__ __forceinline__ unsigned long long globalTimerNs() {
  unsigned long long t;
  asm volatile("mov.u64 %0, %%globaltimer;" : "=l"(t));
  return t;
}

// pulseLoad runs the FMA chain on every thread until durNs has elapsed on the
// device's global timer. The starts are read through a volatile pointer every
// chain, which is what stops the compiler hoisting a loop-invariant chain out
// of the timed loop and leaving the SMs spinning on the timer alone.
__global__ void pulseLoad(const volatile float *starts, KernelArgs args, unsigned long long durNs,
                          unsigned long long *counters) {
  const unsigned long long end = globalTimerNs() + durNs;
  unsigned long long bad = 0, nonfinite = 0;
  do {
    float x[kChains];
#pragma unroll
    for (int j = 0; j < kChains; ++j) x[j] = starts[j];
#pragma unroll 4
    for (int i = 0; i < kChainLen; ++i) {
#pragma unroll
      for (int j = 0; j < kChains; ++j) x[j] = __fmaf_rn(x[j], args.a, args.b);
    }
#pragma unroll
    for (int j = 0; j < kChains; ++j) {
      if (!isfinite(x[j])) {
        ++nonfinite;
      } else if (x[j] != args.ref[j]) {
        ++bad;
      }
    }
  } while (globalTimerNs() < end);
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
    std::printf("POWER_SWING_%s: %s\n", suffix, burnin::devices::sanitizeValue(reason).c_str());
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

// Read three-state support for a per-device signal: the driver answered,
// the driver said the part has no such thing (NOT_SUPPORTED, declarable as
// n/a), or the read failed (omitted).
enum Support { kUnread = 0, kRead = 1, kNotSupported = 2 };

inline Support classify(nvmlrt::Return rc) {
  if (rc == nvmlrt::kSuccess) return kRead;
  if (rc == nvmlrt::kErrorNotSupported) return kNotSupported;
  return kUnread;
}

inline bool isLost(nvmlrt::Return rc) { return rc == kNvmlErrorGpuIsLost || rc == kNvmlErrorResetRequired; }

// ── per-device state ───────────────────────────────────────────────────────

struct Device {
  int index = 0;
  std::string busId;
  std::string busKey; // pciKey(busId), for Xid attribution
  nvmlrt::Device nv = nullptr;
  unsigned ratedMHz = 0;
  bool ratedKnown = false;

  cudaStream_t stream = nullptr;
  float *dStarts = nullptr;
  unsigned long long *dCounters = nullptr;
  int blocks = 0;

  // Idle baselines, read before the first edge.
  Support limitSupport = kUnread;
  unsigned baseLimitMw = 0;
  Support reasonsSupport = kUnread;
  unsigned long long baseReasons = 0;
  Support eccSupport = kUnread;
  bool eccBaseKnown = false;
  unsigned long long eccBase = 0;
  Support powerSupport = kUnread;
  Support instantSupport = kUnread; // NVML_FI_DEV_POWER_INSTANT

  // Run results. Written by the device's own thread under mu; read by the
  // main thread under mu for the periodic snapshot.
  std::mutex mu;
  long steps = 0;
  long missed = 0;
  long long lagMaxNs = 0;
  long double lagSumNs = 0;
  long long firstEdgeNs = 0;
  long long lastStepEndNs = 0;
  double onPowerSumW = 0;
  long onPowerN = 0;
  double offPowerSumW = 0;
  long offPowerN = 0;
  double onInstantSumW = 0;
  long onInstantN = 0;
  double offInstantSumW = 0;
  long offInstantN = 0;
  double minClockPct = 0;
  bool haveClock = false;
  long powerCapDrops = 0;
  unsigned minLimitMw = 0;
  bool limitLow = false;
  long hwSlowdownEvents = 0;
  bool hwAsserted = false;
  unsigned long long hwSeen = 0;
  unsigned long long miscompares = 0;
  unsigned long long nonfinite = 0;
  bool lost = false;
  std::string lostDetail;
  bool cudaError = false;
  std::string cudaDetail;
  bool eccEndKnown = false;
  unsigned long long eccEnd = 0;
  // The rack-alignment figures (#686): when this device's first step
  // launched, on the grid clock, and its highest on-phase power sample.
  bool launchedAny = false;
  long long firstLaunchNs = 0;
  bool havePeak = false;
  double peakOnW = 0;
};

struct Shared {
  Config cfg;
  clockid_t clock = CLOCK_MONOTONIC;
  long long anchorNs = 0; // first edge, on `clock`
  long long endNs = 0;    // no edge at or after this
  long long originNs = 0; // what an onset is measured from, on `clock`
  long long toUnixNs = 0; // added to a `clock` time to put it on CLOCK_REALTIME
  std::atomic<bool> stop{false};
  const nvmlrt::Library *nvml = nullptr;
  KernelArgs args{};
};

// NVML_FI_DEV_POWER_INSTANT: the board's current power in milliwatts, not
// the driver's ~1 s average that nvmlDeviceGetPowerUsage reports on recent
// parts. A driver that does not know the id answers INVALID_ARGUMENT, which
// readFields reports as unsupported.
constexpr unsigned kFieldPowerInstant = 186;

inline Support classifyRead(nvmlrt::Read r) {
  if (r == nvmlrt::Read::Ok) return kRead;
  if (r == nvmlrt::Read::Unsupported) return kNotSupported;
  return kUnread;
}

inline std::string reasonNames(unsigned long long bits) {
  std::string out;
  if (bits & nvmlrt::kReasonHwSlowdown) out += "hwSlowdown";
  if (bits & nvmlrt::kReasonHwPowerBrakeSlowdown) out += out.empty() ? "hwPowerBrake" : ",hwPowerBrake";
  return out.empty() ? "none" : out;
}

// sampleNvml reads this device's power, SM clock, throttle reasons and
// enforced limit, and records them against the phase the sample was taken in.
// Returns false when the device has been lost, with d->lost set.
inline bool sampleNvml(Device *d, const Shared &s, bool onPhase) {
  const nvmlrt::Library &nvml = *s.nvml;
  unsigned mw = 0, mhz = 0, limit = 0;
  unsigned long long reasons = 0;
  nvmlrt::Return rcPower = -1, rcReasons = -1, rcLimit = -1;
  const nvmlrt::Return rcClock = nvml.deviceGetClockInfo(d->nv, nvmlrt::kClockSM, &mhz);
  if (nvml.deviceGetPowerUsage != nullptr) rcPower = nvml.deviceGetPowerUsage(d->nv, &mw);
  if (nvml.deviceGetCurrentClocksThrottleReasons != nullptr) {
    rcReasons = nvml.deviceGetCurrentClocksThrottleReasons(d->nv, &reasons);
  }
  if (nvml.deviceGetEnforcedPowerLimit != nullptr) rcLimit = nvml.deviceGetEnforcedPowerLimit(d->nv, &limit);
  double instantMw = 0;
  nvmlrt::Read instantRead = nvmlrt::Read::Unsupported;
  if (d->instantSupport == kRead) nvml.readFields(d->nv, 1, &kFieldPowerInstant, &instantMw, &instantRead);

  std::lock_guard<std::mutex> lock(d->mu);
  for (nvmlrt::Return rc : {rcClock, rcPower, rcReasons, rcLimit}) {
    if (isLost(rc)) {
      d->lost = true;
      d->lostDetail = "device " + std::to_string(d->index) + " (" + d->busId + "): NVML " +
                      (rc == kNvmlErrorGpuIsLost ? "GPU_IS_LOST" : "RESET_REQUIRED");
      return false;
    }
  }
  if (rcPower == nvmlrt::kSuccess) {
    if (onPhase) {
      d->onPowerSumW += mw / 1000.0;
      ++d->onPowerN;
      if (!d->havePeak || mw / 1000.0 > d->peakOnW) d->peakOnW = mw / 1000.0;
      d->havePeak = true;
    } else {
      d->offPowerSumW += mw / 1000.0;
      ++d->offPowerN;
    }
  }
  if (d->instantSupport == kRead) {
    if (instantRead != nvmlrt::Read::Ok) {
      // A field that answered at idle and then stopped is not a reading of
      // the step: the figure is omitted rather than built from some phases.
      d->instantSupport = kUnread;
    } else if (onPhase) {
      d->onInstantSumW += instantMw / 1000.0;
      ++d->onInstantN;
    } else {
      d->offInstantSumW += instantMw / 1000.0;
      ++d->offInstantN;
    }
  }
  if (onPhase && rcClock == nvmlrt::kSuccess && d->ratedKnown) {
    const double pct = 100.0 * mhz / d->ratedMHz;
    if (!d->haveClock || pct < d->minClockPct) d->minClockPct = pct;
    d->haveClock = true;
  }
  if (rcReasons == nvmlrt::kSuccess && d->reasonsSupport == kRead) {
    const unsigned long long fresh = reasons & kStepFaultReasons & ~d->baseReasons;
    if (fresh != 0 && !d->hwAsserted) ++d->hwSlowdownEvents; // count rising edges
    d->hwAsserted = fresh != 0;
    d->hwSeen |= fresh;
  }
  if (rcLimit == nvmlrt::kSuccess && d->limitSupport == kRead) {
    const bool low = limit < d->baseLimitMw;
    if (low && !d->limitLow) ++d->powerCapDrops; // count each drop once
    d->limitLow = low;
    if (limit < d->minLimitMw) d->minLimitMw = limit;
  }
  return true;
}

// readCounters copies the kernel's miscompare and non-finite counts. Called
// only while no kernel is in flight on the stream.
inline cudaError_t readCounters(Device *d) {
  unsigned long long h[2] = {0, 0};
  const cudaError_t e = cudaMemcpy(h, d->dCounters, sizeof(h), cudaMemcpyDeviceToHost);
  if (e != cudaSuccess) return e;
  std::lock_guard<std::mutex> lock(d->mu);
  d->miscompares = h[0];
  d->nonfinite = h[1];
  return cudaSuccess;
}

// onCudaError records a CUDA failure and decides whether it is corroborated:
// if NVML now says the device is lost, it is a lost device; otherwise it stays
// a bare CUDA error and the main thread looks for an attributed Xid before
// judging.
inline void onCudaError(Device *d, const Shared &s, const std::string &what, cudaError_t e) {
  unsigned mhz = 0;
  const nvmlrt::Return rc = s.nvml->deviceGetClockInfo(d->nv, nvmlrt::kClockSM, &mhz);
  std::lock_guard<std::mutex> lock(d->mu);
  d->cudaError = true;
  d->cudaDetail = "device " + std::to_string(d->index) + " (" + d->busId + "): " + what + ": " + cudaGetErrorString(e);
  if (isLost(rc)) {
    d->lost = true;
    d->lostDetail = d->cudaDetail + "; NVML " + (rc == kNvmlErrorGpuIsLost ? "GPU_IS_LOST" : "RESET_REQUIRED");
  }
}

// deviceLoop is one device's whole run: step on the shared grid until the end
// or until any device has found a fault.
inline void deviceLoop(Device *d, Shared *s) {
  if (cudaSetDevice(d->index) != cudaSuccess) {
    onCudaError(d, *s, "cudaSetDevice", cudaGetLastError());
    s->stop = true;
    return;
  }
  const Config &c = s->cfg;
  long long lastSampleNs = 0;
  const long long sampleEveryNs = static_cast<long long>(c.sampleIntervalMs) * 1000000LL;
  {
    std::lock_guard<std::mutex> lock(d->mu);
    d->firstEdgeNs = s->anchorNs;
  }
  for (long long k = 0;; ++k) {
    if (s->stop.load()) break;
    const long long tOn = s->anchorNs + k * c.periodNs;
    const long long tOff = tOn + c.onNs;
    if (tOn + c.periodNs > s->endNs) break; // only whole steps

    sleepUntilNs(s->clock, tOn);
    const long long launchAt = clockNs(s->clock);
    const long long lag = launchAt - tOn;
    const long long dur = tOff - launchAt;
    if (dur < c.onNs / 2) {
      // So late that this would be a different step; keep the grid and count it.
      std::lock_guard<std::mutex> lock(d->mu);
      ++d->missed;
      continue;
    }
    pulseLoad<<<d->blocks, kBlockThreads, 0, d->stream>>>(d->dStarts, s->args,
                                                          static_cast<unsigned long long>(dur), d->dCounters);
    const cudaError_t le = cudaGetLastError();
    if (le != cudaSuccess) {
      onCudaError(d, *s, "launching a load step", le);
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
      if (!sampleNvml(d, *s, /*onPhase=*/true)) {
        s->stop = true;
        break;
      }
    }

    // The falling edge: the kernel ends itself at tOff; wait for it.
    sleepUntilNs(s->clock, tOff);
    cudaError_t qe;
    while ((qe = cudaStreamQuery(d->stream)) == cudaErrorNotReady) {
      if (clockNs(s->clock) - tOff > kStepHangNs) break;
      std::this_thread::yield();
    }
    if (qe == cudaErrorNotReady) {
      onCudaError(d, *s, "a load step still running 10 s past its scheduled end", qe);
      s->stop = true;
      break;
    }
    if (qe != cudaSuccess) {
      onCudaError(d, *s, "completing a load step", qe);
      s->stop = true;
      break;
    }

    if (sample) {
      const cudaError_t re = readCounters(d);
      if (re != cudaSuccess) {
        onCudaError(d, *s, "reading the load's self-check counters", re);
        s->stop = true;
        break;
      }
      sleepUntilNs(s->clock, tOff + c.offNs * 3 / 4);
      if (!sampleNvml(d, *s, /*onPhase=*/false)) {
        s->stop = true;
        break;
      }
      lastSampleNs = launchAt;
    }

    std::lock_guard<std::mutex> lock(d->mu);
    ++d->steps;
    if (lag > d->lagMaxNs) d->lagMaxNs = lag;
    d->lagSumNs += lag;
    d->lastStepEndNs = tOn + c.periodNs;
    // A step-fault event stops every device: the verdict is fixed, and this
    // run exists to provoke the fault, not to keep provoking it.
    if (d->lost || d->powerCapDrops > 0 || d->hwSlowdownEvents > 0 || d->miscompares > 0 || d->nonfinite > 0) {
      s->stop = true;
    }
  }
  // Final counters (the last step may not have been a sampled one).
  bool clean = false;
  {
    std::lock_guard<std::mutex> lock(d->mu);
    clean = !d->cudaError;
  }
  if (clean && cudaStreamSynchronize(d->stream) == cudaSuccess) readCounters(d);
}

// ── reporting ──────────────────────────────────────────────────────────────

struct XidState {
  bool available = false;
  long attributed = 0;
  long unattributed = 0;
  std::string detail;
};

// Fold folds the devices into node-level figures and the verdict's inputs.
struct Fold {
  Observations obs;
  long missed = 0;
  long long lagMaxNs = 0;
  double lagMeanMs = 0;
  bool haveLag = false;
  double edgesPerSecond = 0;
  bool haveRate = false;
  // Power: kRead with figures, kNotSupported for n/a, kUnread to omit.
  Support power = kUnread;
  double onW = 0, offW = 0, deltaW = 0, minDeviceDeltaW = 0;
  // The step in instantaneous power: kRead with minDeviceStepW, kNotSupported
  // for n/a (some device has no instantaneous field), kUnread to omit.
  Support step = kUnread;
  double minDeviceStepW = 0;
  bool haveClock = false;
  double minClockPct = 0;
  Support capSupport = kUnread;
  Support reasonsSupport = kUnread;
  Support ecc = kUnread;
  Window window; // the rack-alignment figures (pulse_core.h)
};

// fold3 combines per-device support: every device answered -> kRead; every
// device said NOT_SUPPORTED -> kNotSupported; anything else -> kUnread, since
// a node-level figure over some of its devices is not a node-level figure.
inline Support fold3(const std::vector<Support> &v) {
  bool allRead = true, allNs = true;
  for (Support s : v) {
    allRead = allRead && s == kRead;
    allNs = allNs && s == kNotSupported;
  }
  if (v.empty()) return kUnread;
  if (allRead) return kRead;
  if (allNs) return kNotSupported;
  return kUnread;
}

inline Fold foldDevices(std::deque<Device> &devs, const Shared &s, const XidState &xid) {
  Fold f;
  long minSteps = -1;
  long double lagSum = 0;
  long lagN = 0;
  long long lastEnd = 0;
  std::vector<Support> pw, cap, rs, ecc, inst;
  std::vector<StepTrain> trains;
  bool powerComplete = true, stepComplete = true;
  bool first = true, firstStep = true;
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
    if (d.lost) {
      ++f.obs.lostDevices;
      if (!f.obs.lostDetail.empty()) f.obs.lostDetail += "; ";
      f.obs.lostDetail += d.lostDetail;
    } else if (d.cudaError) {
      ++f.obs.uncorroboratedCudaErrors;
      if (!f.obs.cudaDetail.empty()) f.obs.cudaDetail += "; ";
      f.obs.cudaDetail += d.cudaDetail;
    }
    if (d.powerCapDrops > 0) {
      f.obs.powerCapDrops += d.powerCapDrops;
      char buf[160];
      std::snprintf(buf, sizeof(buf), "device %d %.1f W -> %.1f W", d.index, d.baseLimitMw / 1000.0,
                    d.minLimitMw / 1000.0);
      if (!f.obs.powerCapDetail.empty()) f.obs.powerCapDetail += "; ";
      f.obs.powerCapDetail += buf;
    }
    if (d.hwSlowdownEvents > 0) {
      f.obs.hwSlowdownEvents += d.hwSlowdownEvents;
      if (!f.obs.hwSlowdownDetail.empty()) f.obs.hwSlowdownDetail += "; ";
      f.obs.hwSlowdownDetail += "device " + std::to_string(d.index) + " " + reasonNames(d.hwSeen);
    }
    if (d.haveClock) {
      f.minClockPct = f.haveClock ? std::min(f.minClockPct, d.minClockPct) : d.minClockPct;
      f.haveClock = true;
    }
    pw.push_back(d.powerSupport);
    cap.push_back(d.limitSupport);
    rs.push_back(d.reasonsSupport);
    if (d.eccSupport == kRead) {
      ecc.push_back(d.eccBaseKnown && d.eccEndKnown ? kRead : kUnread);
      if (d.eccBaseKnown && d.eccEndKnown && d.eccEnd > d.eccBase) f.obs.eccUncorrected += d.eccEnd - d.eccBase;
    } else {
      ecc.push_back(d.eccSupport);
    }
    if (d.powerSupport == kRead && d.onPowerN > 0 && d.offPowerN > 0) {
      const double on = d.onPowerSumW / d.onPowerN, off = d.offPowerSumW / d.offPowerN;
      f.onW += on;
      f.offW += off;
      f.minDeviceDeltaW = first ? on - off : std::min(f.minDeviceDeltaW, on - off);
      first = false;
    } else {
      powerComplete = false;
    }
    inst.push_back(d.instantSupport);
    if (d.instantSupport == kRead && d.onInstantN > 0 && d.offInstantN > 0) {
      const double step = d.onInstantSumW / d.onInstantN - d.offInstantSumW / d.offInstantN;
      f.minDeviceStepW = firstStep ? step : std::min(f.minDeviceStepW, step);
      firstStep = false;
    } else {
      stepComplete = false;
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
  f.power = fold3(pw);
  if (f.power == kRead && !powerComplete) f.power = kUnread;
  f.deltaW = f.onW - f.offW;
  // Any device without the field makes the node's step n/a, not a figure over
  // the devices that have it: an unmeasured device is not a stepping one.
  f.step = fold3(inst);
  if (f.step == kUnread && std::find(inst.begin(), inst.end(), kNotSupported) != inst.end()) f.step = kNotSupported;
  if (f.step == kRead && !stepComplete) f.step = kUnread;
  f.capSupport = fold3(cap);
  f.reasonsSupport = fold3(rs);
  f.ecc = fold3(ecc);
  f.obs.xidEvents = xid.attributed;
  f.obs.xidDetail = xid.detail;
  f.window = foldWindow(trains, s.originNs, s.toUnixNs);
  return f;
}

inline void emit(const Fold &f, const XidState &xid, double elapsedS) {
  // power-swing's own elapsed key, the one its alias table maps to elapsedS.
  std::printf("soak_seconds=%.1f\n", elapsedS);
  std::printf("pulse_steps=%ld\n", f.obs.steps);
  std::printf("pulse_missed_steps=%ld\n", f.missed);
  if (f.haveRate) std::printf("pulse_edges_per_second=%.2f\n", f.edgesPerSecond);
  if (f.haveLag) {
    std::printf("pulse_step_lag_max_ms=%.3f\n", f.lagMaxNs / 1e6);
    std::printf("pulse_step_lag_mean_ms=%.3f\n", f.lagMeanMs);
  }
  if (f.power == kRead) {
    std::printf("pulse_power_on_w=%.1f\n", f.onW);
    std::printf("pulse_power_off_w=%.1f\n", f.offW);
    std::printf("pulse_power_delta_w=%.1f\n", f.deltaW);
    std::printf("pulse_power_delta_min_device_w=%.1f\n", f.minDeviceDeltaW);
  } else if (f.power == kNotSupported) {
    std::printf("pulse_power_delta_w=n/a\n");
  }
  if (f.step == kRead) {
    std::printf("pulse_power_step_w=%.1f\n", f.minDeviceStepW);
  } else if (f.step == kNotSupported) {
    std::printf("pulse_power_step_w=n/a\n");
  }
  if (f.haveClock) std::printf("pulse_min_clock_pct=%.1f\n", f.minClockPct);
  if (f.window.haveOnset) std::printf("pulse_onset_lag_ms=%.3f\n", f.window.onsetLagMs);
  if (f.window.haveWindow) {
    std::printf("pulse_window_start_unix_ms=%lld\n", f.window.startUnixMs);
    std::printf("pulse_window_end_unix_ms=%lld\n", f.window.endUnixMs);
  }
  if (f.window.havePeak) std::printf("pulse_power_peak_w=%.1f\n", f.window.peakW);
  std::printf("pulse_lost_devices=%ld\n", f.obs.lostDevices);
  std::printf("pulse_cuda_errors=%ld\n", f.obs.uncorroboratedCudaErrors);
  if (xid.available) {
    std::printf("pulse_xid_events=%ld\n", xid.attributed);
    std::printf("pulse_xid_unattributed=%ld\n", xid.unattributed);
  }
  if (f.ecc == kRead) {
    std::printf("pulse_ecc_uncorrected=%llu\n", f.obs.eccUncorrected);
  } else if (f.ecc == kNotSupported) {
    std::printf("pulse_ecc_uncorrected=n/a\n");
  }
  if (f.capSupport == kRead) {
    std::printf("pulse_power_cap_drops=%ld\n", f.obs.powerCapDrops);
  } else if (f.capSupport == kNotSupported) {
    std::printf("pulse_power_cap_drops=n/a\n");
  }
  if (f.reasonsSupport == kRead) {
    std::printf("pulse_hw_slowdown_events=%ld\n", f.obs.hwSlowdownEvents);
  } else if (f.reasonsSupport == kNotSupported) {
    std::printf("pulse_hw_slowdown_events=n/a\n");
  }
  std::printf("miscompares=%llu\n", f.obs.miscompares);
  std::printf("nonfinite_count=%llu\n", f.obs.nonfinite);
  std::fflush(stdout);
}

// ── setup ──────────────────────────────────────────────────────────────────

// setupDevice resolves NVML, sizes the grid to fill every SM, allocates the
// starts and counters, and reads the idle baselines. Returns "" or a reason
// the run cannot proceed (Error), and sets *mig when the device is in MIG mode
// (set aside: whole-board power cannot be attributed to one instance's load).
// A device in MIG mode returns before anything is allocated on it.
inline std::string setupDevice(Device *d, const nvmlrt::Library &nvml, bool *mig) {
  if (cudaSetDevice(d->index) != cudaSuccess) return "cudaSetDevice failed";
  cudaDeviceProp props{};
  if (cudaGetDeviceProperties(&props, d->index) != cudaSuccess) return "could not read CUDA device properties";
  char bus[32] = {0};
  if (cudaDeviceGetPCIBusId(bus, sizeof(bus), d->index) != cudaSuccess) return "could not read the PCI bus id";
  d->busId = bus;
  d->busKey = pciKey(d->busId);
  if (d->index == 0) {
    std::printf("gpu_name=%s\n", burnin::devices::sanitizeValue(props.name).c_str());
    std::printf("pci_bus_id=%s\n", burnin::devices::sanitizeValue(d->busId).c_str());
  }
  bool handle = nvml.deviceGetHandleByPciBusId != nullptr &&
                nvml.deviceGetHandleByPciBusId(d->busId.c_str(), &d->nv) == nvmlrt::kSuccess;
  if (!handle) return "could not resolve an NVML handle by PCI bus id; sampling another GPU would misattribute every figure";
  if (nvml.deviceGetMigMode != nullptr) {
    unsigned cur = 0, pend = 0;
    if (nvml.deviceGetMigMode(d->nv, &cur, &pend) == nvmlrt::kSuccess && cur == nvmlrt::kMigEnable) {
      *mig = true;
      return "";
    }
  }
  d->ratedKnown = nvml.deviceGetMaxClockInfo(d->nv, nvmlrt::kClockSM, &d->ratedMHz) == nvmlrt::kSuccess &&
                  d->ratedMHz > 0;

  int perSm = 0;
  if (cudaOccupancyMaxActiveBlocksPerMultiprocessor(&perSm, pulseLoad, kBlockThreads, 0) != cudaSuccess ||
      perSm < 1) {
    perSm = 1;
  }
  d->blocks = perSm * props.multiProcessorCount;
  if (cudaStreamCreateWithFlags(&d->stream, cudaStreamNonBlocking) != cudaSuccess) return "cudaStreamCreate failed";
  float starts[kChains];
  for (int j = 0; j < kChains; ++j) starts[j] = chainStart(j);
  if (cudaMalloc(&d->dStarts, sizeof(starts)) != cudaSuccess ||
      cudaMalloc(&d->dCounters, 2 * sizeof(unsigned long long)) != cudaSuccess) {
    return "cudaMalloc failed";
  }
  if (cudaMemcpy(d->dStarts, starts, sizeof(starts), cudaMemcpyHostToDevice) != cudaSuccess ||
      cudaMemset(d->dCounters, 0, 2 * sizeof(unsigned long long)) != cudaSuccess) {
    return "initialising device buffers failed";
  }

  // Idle baselines.
  unsigned mw = 0;
  d->powerSupport = nvml.deviceGetPowerUsage != nullptr ? classify(nvml.deviceGetPowerUsage(d->nv, &mw)) : kUnread;
  {
    double instantMw = 0;
    nvmlrt::Read r = nvmlrt::Read::Unsupported;
    nvml.readFields(d->nv, 1, &kFieldPowerInstant, &instantMw, &r);
    d->instantSupport = classifyRead(r);
  }
  if (nvml.deviceGetEnforcedPowerLimit != nullptr) {
    d->limitSupport = classify(nvml.deviceGetEnforcedPowerLimit(d->nv, &d->baseLimitMw));
    d->minLimitMw = d->baseLimitMw;
  }
  if (nvml.deviceGetCurrentClocksThrottleReasons != nullptr) {
    d->reasonsSupport = classify(nvml.deviceGetCurrentClocksThrottleReasons(d->nv, &d->baseReasons));
  }
  if (nvml.deviceGetEccMode != nullptr) {
    unsigned cur = 0, pend = 0;
    d->eccSupport = classify(nvml.deviceGetEccMode(d->nv, &cur, &pend));
    // ECC switched off is not "no ECC": the counter is omitted, never n/a.
    if (d->eccSupport == kRead && cur != nvmlrt::kFeatureEnabled) d->eccSupport = kUnread;
    if (d->eccSupport == kRead && nvml.deviceGetTotalEccErrors != nullptr) {
      d->eccBaseKnown = nvml.deviceGetTotalEccErrors(d->nv, nvmlrt::kMemoryErrorTypeUncorrected, nvmlrt::kVolatileEcc,
                                                     &d->eccBase) == nvmlrt::kSuccess;
    }
  }
  return "";
}

// ── run ────────────────────────────────────────────────────────────────────

inline int run() {
  // The kernel-log window opens first, so it covers setup as well as the steps.
  burnin::kmsg::Watch watch;
  XidState xid;
  xid.available = watch.Available();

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

  // Group scope: every rank meets at a start barrier (rack_barrier.h) after its
  // devices are set up, and the root releases them all at one instant. The
  // root's listener opens NOW, before device setup, so a worker scheduled first
  // finds a backlog to wait in rather than a refused connection.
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

  // Echoed before anything can fail, so a run killed at its deadline still
  // records what it was asked to do.
  std::printf("power_swing_mode=pulse\n");
  std::printf("pulse_period_ms=%ld\n", s.cfg.periodMs);
  std::printf("pulse_duty_pct=%ld\n", s.cfg.dutyPct);
  std::printf("pulse_sync=%s\n", barrier.enabled ? "group-barrier" : shared ? "shared-clock" : "node");
  std::fflush(stdout);
  if (!xid.available) {
    // pulse_xid_events is then OMITTED, not zeroed: a gate on it fails closed.
    std::fprintf(stderr, "pulse: kernel log unavailable, Xids are not watched: %s\n", watch.Why().c_str());
  }

  int visible = 0;
  const cudaError_t ce = cudaGetDeviceCount(&visible);
  if (ce != cudaSuccess && ce != cudaErrorNoDevice) return errored(std::string("cudaGetDeviceCount: ") + cudaGetErrorString(ce));
  if (ce == cudaErrorNoDevice) visible = 0;
  const burnin::devices::Budget budget =
      burnin::devices::parseBudget(std::getenv("BURNIN_RESOURCE_LIMITS"), burnin::devices::nvidiaResources());
  const burnin::devices::Plan plan = burnin::devices::planIteration(
      visible, budget, burnin::devices::parseExpected(std::getenv(burnin::devices::kExpectedEnv)));
  // An accelerator the operator expected and the node no longer shows is a
  // hardware fault, never a Skip (as in the soak core beside this file).
  if (plan.outcome == burnin::devices::Plan::Fail) return marker("FAIL", plan.message, kExitFail);
  if (plan.outcome == burnin::devices::Plan::Skip) return skipped(plan.message);
  if (plan.outcome == burnin::devices::Plan::Error) return errored(plan.message);

  nvmlrt::Library nvml;
  if (!nvml.open(&err)) {
    return errored(err + " (an accelerator is visible, so NVIDIA_DRIVER_CAPABILITIES must include 'utility')");
  }
  const nvmlrt::Return irc = nvml.init();
  if (irc != nvmlrt::kSuccess) return errored(std::string("nvmlInit: ") + nvml.errorString(irc));
  s.nvml = &nvml;

  // A device in MIG mode is set aside, not allowed to turn a board whose other
  // devices can be pulsed into a Skip (the verdict that certifies): the rest
  // are pulsed and judged, and the set-aside ones are counted in
  // devices_unjudged, as the soak modes do. Only a board with EVERY device in
  // MIG mode is a Skip. A deque, because a Device holds a mutex and so cannot
  // move: emplace_back builds each in place and never relocates the others.
  std::deque<Device> devs;
  std::string migNote;
  int unjudged = 0;
  for (int i = 0; i < plan.count; ++i) {
    Device &d = devs.emplace_back();
    d.index = i;
    bool mig = false;
    const std::string why = setupDevice(&d, nvml, &mig);
    if (mig) {
      devs.pop_back();
      ++unjudged;
      migNote = "device " + std::to_string(i) + " is in MIG mode; a whole-board load step cannot be attributed to one instance";
      std::fprintf(stderr, "# %s, so it is not judged by this run\n", migNote.c_str());
      continue;
    }
    if (!why.empty()) return errored("device " + std::to_string(i) + ": " + why);
  }
  if (devs.empty()) return skipped("every device is in MIG mode (" + migNote + ")");
  std::printf("device_count=%d\n", plan.count);
  std::printf("devices_unjudged=%d\n", unjudged);

  s.args.a = kFmaA;
  s.args.b = kFmaB;
  for (int j = 0; j < kChains; ++j) s.args.ref[j] = chainReference(chainStart(j), kFmaA, kFmaB);

  // The barrier. Every device is set up and idle; nothing has stepped. A rank
  // that cannot rendezvous has measured nothing, so it is an Error.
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
      // The group's own figures, from the one rank that measured every clock.
      std::printf("sync_barrier_ranks=%d\n", bo.ranks);
      std::printf("sync_barrier_skew_bound_ms=%.3f\n", bo.skewBoundNs / 1e6);
      std::printf("sync_barrier_clock_offset_max_ms=%.3f\n", bo.offsetMaxNs / 1e6);
    }
    std::fflush(stdout);
  }

  // The grid. The duration is the wall-time budget, counted from now, or from
  // the shared start when that is still ahead: the operator that set it also
  // extended the pod's deadline by the wait.
  s.clock = shared ? CLOCK_REALTIME : CLOCK_MONOTONIC;
  const long long now = clockNs(s.clock);
  const long long windowStart = shared ? std::max(now, sharedAnchor) : now;
  s.endNs = windowStart + static_cast<long long>(durationS) * 1000000000LL;
  s.anchorNs = shared ? firstGridPoint(sharedAnchor, s.cfg.periodNs, now + kLeadNs) : now + kLeadNs;
  // An onset is measured from the shared start, so a node that joined the
  // grid late reads as late; a node-local grid has only its own first edge.
  s.originNs = shared ? sharedAnchor : s.anchorNs;
  s.toUnixNs = shared ? 0 : clockNs(CLOCK_REALTIME) - clockNs(CLOCK_MONOTONIC);

  const long long wallStart = clockNs(CLOCK_MONOTONIC);
  std::vector<std::thread> threads;
  threads.reserve(devs.size());
  for (Device &d : devs) threads.emplace_back(deviceLoop, &d, &s);

  // The main thread drains the kernel log, attributes Xids, and re-emits a
  // complete snapshot on the progress interval.
  auto drain = [&]() {
    watch.Collect([&](const burnin::kmsg::Record &r) {
      // One classification per line, from the shared kernsig table: the Xid
      // family is every line the loose Xid match claims, parsed or not.
      const std::string &line = r.msg;
      burnin::kmsg::Signature sig;
      if (!burnin::kmsg::ClassifyLine(line, &sig) || sig.family != "xid") return;
      const std::string key = xidLinePciKey(line);
      bool ours = false;
      for (const Device &d : devs) ours = ours || (!key.empty() && key == d.busKey);
      if (!ours) {
        ++xid.unattributed;
        return;
      }
      ++xid.attributed;
      if (xid.detail.size() < 200) {
        if (!xid.detail.empty()) xid.detail += "; ";
        xid.detail += key + (sig.haveCode ? " Xid " + std::to_string(sig.xidCode) : " Xid");
      }
      s.stop = true;
    });
  };
  long long nextProgress = wallStart + static_cast<long long>(progressS) * 1000000000LL;
  for (;;) {
    timespec ts{0, 100000000L};
    nanosleep(&ts, nullptr);
    drain();
    const long long wall = clockNs(CLOCK_MONOTONIC);
    if (wall >= nextProgress) {
      const Fold f = foldDevices(devs, s, xid);
      emit(f, xid, (wall - wallStart) / 1e9);
      nextProgress = wall + static_cast<long long>(progressS) * 1000000000LL;
    }
    // Done when the grid has run out (or a fault stopped it) and a final
    // grace period for the last step has passed.
    if (s.stop.load() || clockNs(s.clock) >= s.endNs) break;
  }
  s.stop = true;
  for (std::thread &t : threads) t.join();
  drain();

  // End-of-run ECC.
  for (Device &d : devs) {
    if (d.eccSupport == kRead && d.eccBaseKnown && !d.lost && nvml.deviceGetTotalEccErrors != nullptr) {
      d.eccEndKnown = nvml.deviceGetTotalEccErrors(d.nv, nvmlrt::kMemoryErrorTypeUncorrected, nvmlrt::kVolatileEcc,
                                                   &d.eccEnd) == nvmlrt::kSuccess;
    }
  }

  const Fold f = foldDevices(devs, s, xid);
  emit(f, xid, (clockNs(CLOCK_MONOTONIC) - wallStart) / 1e9);
  const Verdict v = judge(f.obs);
  if (v.code == kExitPass) return marker("PASS", "", kExitPass);
  if (v.code == kExitFail) return marker("FAIL", v.reason, kExitFail);
  return errored(v.reason);
}

} // namespace pulse

#endif // GLIMMER_BURNIN_PULSE_TRAIN_CUH
