// pulse_core.h — the CUDA-free half of power-swing's pulse mode.
//
// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.
//
// Everything in pulse mode that decides something without a GPU lives here, so
// runners/cxxtests_test.go can run it under `go test` with no toolchain beyond
// a host C++ compiler: the configuration rules, the shared step grid, the
// PCI attribution of a kernel-log Xid line, the fixed-point arithmetic the
// load kernel's self-check compares against, and the verdict order.
// pulse_train.cuh is the half that needs CUDA and NVML; power-swing-rocm's
// pulse_train_rocm.h is the half that needs HIP and amdgpu sysfs. This file is
// byte-identical in runners/power-swing and runners/power-swing-rocm
// (runners/sharedsource_test.go fails if the copies drift), so both images
// refuse the same configurations, step on the same grid and judge in the same
// order.
//
// Build and run by hand (what cxxtests_test.go does):
//
//   g++ -std=c++17 -O1 -Wall -Wextra -o /tmp/pulse_core_test pulse_core_test.cc && /tmp/pulse_core_test

#ifndef GLIMMER_BURNIN_PULSE_CORE_H
#define GLIMMER_BURNIN_PULSE_CORE_H

#include <cmath>
#include <cstdio>
#include <cstdlib>
#include <string>
#include <vector>

namespace pulse {

// ── configuration ──────────────────────────────────────────────────────────

// The period bounds. 2 ms is the shortest period that leaves both phases at
// least 1 ms at 50% duty; below that a host-timed launch's own jitter (tens of
// microseconds, measured and reported as pulse_step_lag_*) is a large share of
// the phase and the "edge" is mostly scheduling noise. 10 s is the top because
// seconds-scale swings are what the default soak mode already does, with the
// GEMM load and its post-ramp windows; pulse mode exists for the regime below
// that, and a cap also bounds how long a shared-clock start can wait for its
// first grid point (one period), which the pod deadline does not budget for.
constexpr long kMinPeriodMs = 2;
constexpr long kMaxPeriodMs = 10000;
// Each phase, on and off, must be at least this long. A shorter on-phase is a
// launch that ends before its blocks have all started; a shorter off-phase is
// not idle long enough for the rail to settle, so the next edge is not a step.
constexpr long long kMinPhaseNs = 1000000; // 1 ms
// A run that cannot complete this many steps measured nothing about edges.
constexpr long kMinSteps = 10;
// The first edge is this far after setup ends, so every device thread is
// waiting on the grid before the first edge arrives.
constexpr long long kLeadNs = 500000000; // 500 ms

struct Config {
  long periodMs = 0;
  long dutyPct = 0;
  long long periodNs = 0;
  long long onNs = 0;
  long long offNs = 0;
  long sampleIntervalMs = 0;
};

// resolveConfig validates the knobs and derives the phase lengths. Every
// out-of-range value is REFUSED (false, with a reason), never raised or
// clamped: the period and duty ARE the test, and running a different edge rate
// from the one requested while reporting success is the failure the soak
// engine's own envLong comment warns about.
inline bool resolveConfig(long periodMs, long dutyPct, long durationS, long sampleIntervalMs, Config *c,
                          std::string *err) {
  char buf[320];
  if (periodMs < kMinPeriodMs || periodMs > kMaxPeriodMs) {
    std::snprintf(buf, sizeof(buf),
                  "BURNIN_POWER_PULSE_PERIOD_MS=%ld is outside [%ld, %ld]; seconds-scale swings are the "
                  "default soak mode (BURNIN_POWER_SWING_ON_SECONDS/_OFF_SECONDS)",
                  periodMs, kMinPeriodMs, kMaxPeriodMs);
    *err = buf;
    return false;
  }
  if (dutyPct < 1 || dutyPct > 99) {
    std::snprintf(buf, sizeof(buf), "BURNIN_POWER_PULSE_DUTY_PCT=%ld is outside [1, 99]", dutyPct);
    *err = buf;
    return false;
  }
  const long long periodNs = static_cast<long long>(periodMs) * 1000000LL;
  const long long onNs = periodNs * dutyPct / 100;
  const long long offNs = periodNs - onNs;
  if (onNs < kMinPhaseNs || offNs < kMinPhaseNs) {
    std::snprintf(buf, sizeof(buf),
                  "BURNIN_POWER_PULSE_PERIOD_MS=%ld at %ld%% duty gives a %.3f ms on-phase and a %.3f ms "
                  "off-phase; both must be at least 1 ms",
                  periodMs, dutyPct, onNs / 1e6, offNs / 1e6);
    *err = buf;
    return false;
  }
  if (sampleIntervalMs < 1 || sampleIntervalMs > 60000) {
    std::snprintf(buf, sizeof(buf), "BURNIN_POWER_PULSE_SAMPLE_INTERVAL_MS=%ld is outside [1, 60000]",
                  sampleIntervalMs);
    *err = buf;
    return false;
  }
  // The wall-time budget is the whole duration; the lead and up to one period
  // of waiting for the first grid point come out of it.
  const long long budgetNs = static_cast<long long>(durationS) * 1000000000LL - kLeadNs - periodNs;
  const long long steps = budgetNs > 0 ? budgetNs / periodNs : 0;
  if (steps < kMinSteps) {
    std::snprintf(buf, sizeof(buf),
                  "BURNIN_DURATION_SECONDS=%ld fits %lld step(s) of %ld ms after the %lld ms lead; at least "
                  "%ld are needed to say anything about edges",
                  durationS, steps, periodMs, kLeadNs / 1000000, kMinSteps);
    *err = buf;
    return false;
  }
  c->periodMs = periodMs;
  c->dutyPct = dutyPct;
  c->periodNs = periodNs;
  c->onNs = onNs;
  c->offNs = offNs;
  c->sampleIntervalMs = sampleIntervalMs;
  return true;
}

// ── the step grid ──────────────────────────────────────────────────────────

// firstGridPoint returns the earliest anchor + k*period (k >= 0) that is at or
// after notBefore. Every device thread on a node, and every node given the same
// anchor on a synchronised clock, computes the same grid, which is how the
// edges line up without any message passing during the run: a node that
// starts late joins at a later grid point and stays in phase rather than
// starting its own.
inline long long firstGridPoint(long long anchorNs, long long periodNs, long long notBeforeNs) {
  if (periodNs <= 0) return notBeforeNs;
  if (notBeforeNs <= anchorNs) return anchorNs;
  const long long behind = notBeforeNs - anchorNs;
  long long k = behind / periodNs;
  if (k * periodNs < behind) ++k;
  return anchorNs + k * periodNs;
}

// parseUnixNs reads a non-negative decimal nanosecond epoch. A value that does
// not parse is a configuration error, never "no anchor": silently falling back
// to a node-local start would put this node out of phase with the rest of the
// rack while reporting that it was synchronised.
inline bool parseUnixNs(const char *s, long long *out) {
  if (s == nullptr || *s == '\0') return false;
  char *end = nullptr;
  const long long v = std::strtoll(s, &end, 10);
  if (end == s || *end != '\0' || v <= 0) return false;
  *out = v;
  return true;
}

// ── attributing a kernel-log line to a device ──────────────────────────────

// pciKey canonicalises a PCI address to "dddd:bb:dd" in lower case, dropping
// the function. CUDA prints "0000:1B:00.0", the driver's Xid line prints
// "PCI:0000:1b:00", and nvidia-smi prints an eight-digit domain
// "00000000:1B:00.0"; all three must compare equal. Returns "" on anything it
// cannot parse — an address it cannot read attributes nothing.
inline std::string pciKey(const std::string &addr) {
  unsigned long dom = 0, bus = 0, dev = 0;
  const char *p = addr.c_str();
  char *end = nullptr;
  dom = std::strtoul(p, &end, 16);
  if (end == p || *end != ':') return "";
  p = end + 1;
  bus = std::strtoul(p, &end, 16);
  if (end == p || *end != ':') return "";
  p = end + 1;
  dev = std::strtoul(p, &end, 16);
  if (end == p || (*end != '\0' && *end != '.' && *end != ')')) return "";
  if (dom > 0xffff || bus > 0xff || dev > 0x1f) return "";
  char buf[16];
  std::snprintf(buf, sizeof(buf), "%04lx:%02lx:%02lx", dom, bus, dev);
  return buf;
}

// xidLinePciKey extracts the device address from an Xid line's "(PCI:...)"
// clause, canonicalised by pciKey. An Xid line without one ("NVRM: Xid: 79")
// returns "": it cannot be attributed, and is counted separately as evidence
// rather than failing a node that may not own the device it names.
inline std::string xidLinePciKey(const std::string &line) {
  size_t at = std::string::npos;
  for (size_t i = 0; i + 4 <= line.size(); ++i) {
    if ((line[i] == 'P' || line[i] == 'p') && (line[i + 1] == 'C' || line[i + 1] == 'c') &&
        (line[i + 2] == 'I' || line[i + 2] == 'i') && line[i + 3] == ':') {
      at = i + 4;
      break;
    }
  }
  if (at == std::string::npos) return "";
  size_t close = line.find(')', at);
  if (close == std::string::npos) close = line.size();
  return pciKey(line.substr(at, close - at));
}

// ── the load kernel's self-check ───────────────────────────────────────────

// The pulse load is an FMA chain, x <- fma(x, a, b), run kChainLen times on
// kChains independent accumulators per thread. Every step is one correctly
// rounded fused multiply-add, which IEEE 754 defines exactly, so the device's
// __fmaf_rn and the host's std::fmaf produce the same bits and the host can
// say in advance what every chain must end at. A chain that ends anywhere else
// is silent data corruption under a load step; one that ends non-finite from
// finite operands is the same, louder.
//
// a < 1 makes the chain contract toward b / (1 - a) = 1.0, so no value ever
// grows, and the operands are kernel arguments rather than constants so the
// compiler cannot fold the chain away at build time.
constexpr int kChains = 8;
constexpr int kChainLen = 256;
constexpr float kFmaA = 0.999f;
constexpr float kFmaB = 0.001f;

inline float chainStart(int j) { return 1.125f + 0.125f * static_cast<float>(j); }

inline float chainReference(float start, float a, float b) {
  float x = start;
  for (int i = 0; i < kChainLen; ++i) x = std::fmaf(x, a, b);
  return x;
}

// ── the verdict ────────────────────────────────────────────────────────────

constexpr int kExitPass = 0;
constexpr int kExitFail = 1;
constexpr int kExitError = 3;

// Observations is everything the verdict reads, already folded over devices.
// A counter whose source could not be read is simply 0 here and absent from
// stdout: the verdict never passes BECAUSE something was unreadable, it just
// cannot fail on it, and a profile gating the omitted metric fails closed.
struct Observations {
  // How the verdict names the vendor's runtime and its kernel-log fault line:
  // "CUDA"/"Xid" on NVIDIA, "HIP"/"amdgpu fatal kernel-log" on AMD.
  std::string runtime = "CUDA";
  std::string logFault = "Xid";
  long steps = 0;
  long lostDevices = 0;
  std::string lostDetail;
  long xidEvents = 0; // kernel-log fault lines attributed to a device under test
  std::string xidDetail;
  unsigned long long eccUncorrected = 0;
  long powerCapDrops = 0;
  std::string powerCapDetail;
  long hwSlowdownEvents = 0;
  std::string hwSlowdownDetail;
  unsigned long long miscompares = 0;
  unsigned long long nonfinite = 0;
  // A runtime error with no corroboration — no lost device, no attributed
  // kernel-log fault.
  long uncorroboratedCudaErrors = 0;
  std::string cudaDetail;
};

struct Verdict {
  int code = kExitPass;
  std::string reason;
};

// judge decides in a fixed order: a device lost or reset, an Xid naming a
// device under test, an uncorrectable ECC error, the enforced power cap
// dropping, a hardware slowdown or power-brake assertion appearing, then
// correctness. Each of those is a fact the run positively observed about the
// part under the load it applied, which is the only thing exit 1 may say.
//
// A CUDA error that nothing corroborates is exit 3. A driver fault, an
// out-of-memory or a runtime bug look identical from inside the process, and
// exit 1 is never retried, so an unexplained error must not indict the node.
// Fewer than kMinSteps completed steps is exit 3 too: nothing about edges was
// measured.
inline Verdict judge(const Observations &o) {
  Verdict v;
  char buf[512];
  if (o.lostDevices > 0) {
    std::snprintf(buf, sizeof(buf), "%ld device(s) lost or needing reset during the load steps after %ld step(s): %s",
                  o.lostDevices, o.steps, o.lostDetail.c_str());
    return {kExitFail, buf};
  }
  if (o.xidEvents > 0) {
    std::snprintf(buf, sizeof(buf), "%ld %s event(s) on a device under test during the load steps: %s",
                  o.xidEvents, o.logFault.c_str(), o.xidDetail.c_str());
    return {kExitFail, buf};
  }
  if (o.eccUncorrected > 0) {
    std::snprintf(buf, sizeof(buf), "%llu uncorrectable ECC error(s) during the load steps", o.eccUncorrected);
    return {kExitFail, buf};
  }
  if (o.powerCapDrops > 0) {
    std::snprintf(buf, sizeof(buf),
                  "the enforced power limit dropped below its starting value %ld time(s) during the load steps "
                  "(the platform capped the board in response): %s",
                  o.powerCapDrops, o.powerCapDetail.c_str());
    return {kExitFail, buf};
  }
  if (o.hwSlowdownEvents > 0) {
    std::snprintf(buf, sizeof(buf),
                  "a hardware slowdown or power-brake throttle appeared %ld time(s) during the load steps that was "
                  "not asserted before them: %s",
                  o.hwSlowdownEvents, o.hwSlowdownDetail.c_str());
    return {kExitFail, buf};
  }
  if (o.miscompares > 0) {
    std::snprintf(buf, sizeof(buf), "%llu FMA chain result(s) differed from the reference under load steps — silent data corruption",
                  o.miscompares);
    return {kExitFail, buf};
  }
  if (o.nonfinite > 0) {
    std::snprintf(buf, sizeof(buf), "%llu non-finite FMA chain result(s) from finite operands under load steps",
                  o.nonfinite);
    return {kExitFail, buf};
  }
  if (o.uncorroboratedCudaErrors > 0) {
    std::snprintf(buf, sizeof(buf),
                  "a %s error stopped the load steps and nothing corroborates a hardware fault (no device lost, no "
                  "attributed %s), so the node is unjudged: %s",
                  o.runtime.c_str(), o.logFault.c_str(), o.cudaDetail.c_str());
    return {kExitError, buf};
  }
  if (o.steps < kMinSteps) {
    std::snprintf(buf, sizeof(buf), "only %ld load step(s) completed on every device; at least %ld are needed",
                  o.steps, kMinSteps);
    return {kExitError, buf};
  }
  return v;
}

// ── the rack-alignment figures (#686) ─────────────────────────────────────

// StepTrain is one device's step train, on the grid's clock.
struct StepTrain {
  bool launched = false;       // at least one step launched
  long long firstLaunchNs = 0; // when the first one did
  long long lastEndNs = 0;     // the scheduled end of the last completed step; 0 if none
  bool havePeak = false;       // an on-phase power sample was read
  double peakW = 0;            // the highest one
};

// Window is what a node reports about its step train for the rack figures.
// Each is set only when EVERY device gave its part: a node-level onset or peak
// over some of the devices is not the node's.
struct Window {
  bool haveOnset = false;
  double onsetLagMs = 0; // the latest device's first launch, after originNs
  bool haveWindow = false;
  long long startUnixMs = 0; // the earliest first launch, on the wall clock
  long long endUnixMs = 0;   // the latest step end, on the wall clock
  bool havePeak = false;
  double peakW = 0; // each device's on-phase peak, summed
};

// foldWindow folds the devices. originNs is the instant the onset is measured
// from, on the grid's clock: the shared start when there is one (the Group
// barrier's, or BURNIN_SYNC_START_UNIX_NS), so a rank that joined the grid
// late shows up as late, otherwise the node's own first edge. toUnixNs is
// added to a grid-clock time to put it on CLOCK_REALTIME (0 when the grid
// already runs on it).
inline Window foldWindow(const std::vector<StepTrain> &devs, long long originNs, long long toUnixNs) {
  Window w;
  if (devs.empty()) return w;
  bool allLaunched = true, allEnded = true, allPeak = true;
  long long latestFirst = 0, earliestFirst = 0, lastEnd = 0;
  double peak = 0;
  for (size_t i = 0; i < devs.size(); ++i) {
    const StepTrain &d = devs[i];
    allLaunched = allLaunched && d.launched;
    allEnded = allEnded && d.lastEndNs > 0;
    allPeak = allPeak && d.havePeak;
    if (d.launched) {
      if (i == 0 || d.firstLaunchNs > latestFirst) latestFirst = d.firstLaunchNs;
      if (i == 0 || d.firstLaunchNs < earliestFirst) earliestFirst = d.firstLaunchNs;
    }
    if (d.lastEndNs > lastEnd) lastEnd = d.lastEndNs;
    peak += d.peakW;
  }
  if (allLaunched) {
    w.haveOnset = true;
    w.onsetLagMs = static_cast<double>(latestFirst - originNs) / 1e6;
    if (allEnded && lastEnd > earliestFirst) {
      w.haveWindow = true;
      w.startUnixMs = (earliestFirst + toUnixNs) / 1000000LL;
      w.endUnixMs = (lastEnd + toUnixNs) / 1000000LL;
    }
  }
  if (allPeak) {
    w.havePeak = true;
    w.peakW = peak;
  }
  return w;
}

} // namespace pulse

#endif // GLIMMER_BURNIN_PULSE_CORE_H
