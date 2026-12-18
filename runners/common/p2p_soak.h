// p2p_soak.h — the engine of the "p2p-link-soak" TestKind: sustain GPU-to-GPU
// traffic over every peer link of a node (NVLink, XGMI/Infinity Fabric, or a
// PCIe switch) for the whole duration budget, and judge each DIRECTED link.
//
// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.
//
// SHARED FILE. Byte-identical in runners/p2p-link-soak/ and
// runners/p2p-link-soak-rocm/; runners/sharedsource_test.go fails if the copies
// drift. Each runner is its own Docker build context and COPY cannot reach
// outside one, so the file is duplicated. Edit one, copy it to the other.
//
// Free of CUDA and HIP. The vendor runner supplies a Backend (peer access,
// buffers, timed copies, an on-device verify, the link error counters) and this
// header decides everything that can produce a wrong VERDICT: which pairs are
// measured, how a copy batch is sized, how the windows are cut, how readings
// combine, what is a Fail and what is an Error, and what stdout says. That is
// what makes it testable with no GPU anywhere — p2p_soak_test.cc drives it with
// simulated devices (runners/cxxtests_test.go compiles and runs it).
//
// WHAT IT MEASURES
// ----------------
// Every ORDERED pair (src, dst) of the devices the pod was allocated is one
// directed link; a link is judged in both directions because a lane that
// trained narrow or a retimer that is marginal often shows in one direction
// only. The soak round-robins over the links for the whole window: each turn
// clears dst's receive buffer, copies src's patterned buffer into it `reps`
// times (timed on the device), and verifies on dst that every word arrived as
// src wrote it. One link is driven at a time, so a link's bandwidth is its
// own and a slow one is attributed to the right pair rather than to whichever
// neighbour shared a switch with it at the time.
//
// The duration is cut into windows. A link's bandwidth in a window is the
// bytes it moved over the device time it took; its FLOOR is its worst window.
// The run reports the worst link's floor (p2p_link_min_bandwidth_gbs, the
// gated figure), how far apart the links' floors are
// (p2p_link_bandwidth_spread_pct — a healthy mesh of like links is flat), and
// how far the worst link wandered over time (p2p_link_window_spread_pct). The
// per-window series of every link goes out as the telemetry.jsonl artifact, so
// `burnin compare --drift --telemetry` reads a link's trend over the soak.
//
// VERDICTS
// --------
//   pass   every link measured, every word verified, no fatal kernel event
//   fail   a word arrived corrupted (p2p_miscompares), or the kernel logged a
//          FATAL event against a device under test during the soak
//   skip   fewer than two devices: there is no peer link to soak
//   error  a pair has NO peer access path (named), or the runtime failed —
//          the link was not measured, so nothing is judged
//
// Link error counters (NVLink replay/recovery/CRC through NVML; XGMI through
// the amdgpu RAS sysfs) are reported as the delta over the soak, summed over
// devices, for a profile to gate. They are not an internal Fail: a corrected
// replay is the link doing its job, and the corruption a counter would warn
// of is caught directly by the verify. The uncorrected XGMI count is the
// exception a profile should gate at 0.
//
// A bandwidth FLOOR is never an internal Fail either. It depends on the part,
// the link generation and the topology, and is a threshold for the profile.

#ifndef GLIMMER_BURNIN_P2P_SOAK_H
#define GLIMMER_BURNIN_P2P_SOAK_H

#include <algorithm>
#include <cmath>
#include <cstdint>
#include <cstdio>
#include <cstdlib>
#include <functional>
#include <string>
#include <utility>
#include <vector>

#include "device_fold.h"
#include "kmsg/kmsg_watch.h"

#if defined(__CUDACC__) || defined(__HIPCC__) || defined(__CUDA__) || defined(__HIP__)
#define P2PSOAK_HD __host__ __device__
#else
#define P2PSOAK_HD
#endif

namespace p2psoak {

namespace devices = burnin::devices;

// patternWord is what device src writes at word i of its send buffer, and
// therefore what dst must read back. It depends on the SOURCE, so a receive
// buffer still holding another source's data — a copy that never landed —
// fails the verify rather than passing it.
P2PSOAK_HD inline uint32_t patternWord(int src, uint64_t i) {
  uint64_t x = i * 0x9E3779B97F4A7C15ULL + static_cast<uint64_t>(src + 1) * 0xD1B54A32D192ED03ULL;
  x ^= x >> 31;
  x *= 0xBF58476D1CE4E5B9ULL;
  x ^= x >> 29;
  return static_cast<uint32_t>(x);
}

// ── link error counters ─────────────────────────────────────────────────────

// Counter follows the three answers amd_health.h uses: Value (read), Absent
// (the hardware positively has no such counter; the ONLY state printed as
// n/a), Unknown (we could not get an answer; the key is OMITTED, so a gate on
// it fails closed).
enum class CounterState { Unknown, Absent, Value };

struct Counter {
  CounterState state = CounterState::Unknown;
  unsigned long long value = 0;
};

// ErrorSnapshot is one device's link counters at one instant. linkErrors is
// every link-level error event the vendor counts (NVLink: replay, recovery,
// CRC flit, CRC data, ECC data, or on Blackwell the NVLink 5 error fields, over
// every active link; XGMI: ce + ue);
// uncorrected is the subset that was not corrected (XGMI ue; NVML has no such
// NVLink counter and says so with Absent).
//
// activeLinks is how many scale-up links the device has up, read once at the
// end of the soak (not a delta). It defaults to Absent: a backend that does not
// read a link count (the ROCm one; XGMI link state is not read here) declares
// so, and only the NVIDIA backend fills it (nvlink_health.h ActiveLinks).
struct ErrorSnapshot {
  Counter linkErrors;
  Counter uncorrected;
  Counter activeLinks{CounterState::Absent, 0};
};

// delta is the change between two reads. Absent needs both ends Absent; a
// counter that went DOWN (a reset mid-soak) is Unknown, not clamped to zero.
inline Counter delta(const Counter &a, const Counter &b) {
  Counter d;
  if (a.state == CounterState::Absent && b.state == CounterState::Absent) {
    d.state = CounterState::Absent;
    return d;
  }
  if (a.state != CounterState::Value || b.state != CounterState::Value) return d;
  if (b.value < a.value) return d;
  d.state = CounterState::Value;
  d.value = b.value - a.value;
  return d;
}

// ── the backend a vendor runner supplies ────────────────────────────────────

// Devices are numbered 0..n-1 in the runtime's own order (the planned set
// device_fold.h's planIteration allowed). Every method returns false with *err
// set when the RUNTIME failed, which is always an Error, never a verdict.
class Backend {
 public:
  virtual ~Backend() = default;
  // peerAccess asks whether src can address dst's memory directly.
  virtual bool peerAccess(int src, int dst, bool *possible, std::string *err) = 0;
  // enablePeer maps dst's memory into src's address space.
  virtual bool enablePeer(int src, int dst, std::string *err) = 0;
  // prepare allocates dev's send and receive buffers (bytes each) and fills
  // the send buffer with patternWord(dev, i).
  virtual bool prepare(int dev, size_t bytes, std::string *err) = 0;
  // clear zeroes dst's receive buffer.
  virtual bool clear(int dst, std::string *err) = 0;
  // copy moves src's send buffer into dst's receive buffer `reps` times as
  // peer copies and returns the DEVICE time they took, in seconds.
  virtual bool copy(int src, int dst, size_t bytes, int reps, double *seconds, std::string *err) = 0;
  // verify counts the 32-bit words of dst's receive buffer that differ from
  // patternWord(src, i).
  virtual bool verify(int src, int dst, size_t bytes, unsigned long long *mismatches, std::string *err) = 0;
  // errors reads dev's link error counters.
  virtual ErrorSnapshot errors(int dev) = 0;
};

// ── configuration ───────────────────────────────────────────────────────────

struct Config {
  long durationS = 300;
  size_t bytes = size_t(64) << 20;  // per buffer; BURNIN_P2P_BUFFER_MB
  double batchTargetS = 0.05;       // a timed batch lasts about this long
  int maxReps = 4096;
  int maxWindows = 32;
  double minWindowS = 5.0;
  size_t artifactBudget = 192 * 1024;  // pkg/runner refuses an artifact over 256 KiB
};

constexpr size_t kTelemetryLineBytes = 112;  // a generous bound on one rendered line

// windowsFor decides how many windows the soak is cut into: one per
// minWindowS of duration, at most maxWindows, and few enough that every link's
// every window fits the telemetry artifact. Never fewer than one.
inline int windowsFor(const Config &c, int links) {
  long w = static_cast<long>(static_cast<double>(c.durationS) / c.minWindowS);
  if (w > c.maxWindows) w = c.maxWindows;
  if (links > 0) {
    const long fit = static_cast<long>(c.artifactBudget / (kTelemetryLineBytes * static_cast<size_t>(links)));
    if (w > fit) w = fit;
  }
  return w < 1 ? 1 : static_cast<int>(w);
}

// repsFor sizes a batch from one timed copy so a batch lasts about
// batchTargetS: long enough that launch overhead does not read as a slow
// link, short enough that every link gets many turns per window.
inline int repsFor(double oneCopyS, const Config &c) {
  if (!(oneCopyS > 0) || !std::isfinite(oneCopyS)) return 1;
  const double r = std::ceil(c.batchTargetS / oneCopyS);
  if (r < 1) return 1;
  if (r > c.maxReps) return c.maxReps;
  return static_cast<int>(r);
}

// ── the result ──────────────────────────────────────────────────────────────

struct Window {
  double bytes = 0;
  double seconds = 0;
  bool measured() const { return seconds > 0 && bytes > 0; }
  double gbs() const { return measured() ? bytes / seconds / 1e9 : 0; }
};

struct Link {
  int src = 0, dst = 0;
  int reps = 1;
  long batches = 0;
  unsigned long long miscompares = 0;
  std::vector<Window> windows;

  std::string name() const { return std::to_string(src) + "->" + std::to_string(dst); }
  // floorGBs is the worst measured window; false if no window was measured.
  bool floorGBs(double *out) const {
    bool any = false;
    double lo = 0;
    for (const auto &w : windows) {
      if (!w.measured()) continue;
      if (!any || w.gbs() < lo) lo = w.gbs();
      any = true;
    }
    if (any) *out = lo;
    return any;
  }
  // windowSpreadPct is (max - min) / max over the measured windows; false
  // with fewer than two.
  bool windowSpreadPct(double *out) const {
    int n = 0;
    double lo = 0, hi = 0;
    for (const auto &w : windows) {
      if (!w.measured()) continue;
      const double v = w.gbs();
      if (n == 0) lo = hi = v;
      lo = std::min(lo, v);
      hi = std::max(hi, v);
      n++;
    }
    if (n < 2 || !(hi > 0)) return false;
    *out = (hi - lo) / hi * 100.0;
    return true;
  }
};

struct Result {
  enum Outcome { Pass, Fail, Skip, Error };
  Outcome outcome = Error;
  std::string reason;
  int devices = 0;
  int windows = 0;
  double windowS = 0;
  double elapsedS = 0;
  long cycles = 0;
  std::vector<Link> links;
  std::vector<Counter> linkErrors;   // per device, delta over the soak
  std::vector<Counter> uncorrected;  // per device, delta over the soak
  std::vector<Counter> activeLinks;  // per device, at the end of the soak
  bool measured = false;             // the soak loop ran; metrics are meaningful
};

inline int exitCode(Result::Outcome o) {
  switch (o) {
    case Result::Pass: return 0;
    case Result::Fail: return 1;
    case Result::Skip: return 2;
    default: return 3;
  }
}

// orderedPairs lists every directed link among n devices, src-major.
inline std::vector<std::pair<int, int>> orderedPairs(int n) {
  std::vector<std::pair<int, int>> out;
  for (int s = 0; s < n; ++s)
    for (int d = 0; d < n; ++d)
      if (s != d) out.emplace_back(s, d);
  return out;
}

// ── the soak ────────────────────────────────────────────────────────────────

// run is the whole measurement. now() is a monotonic clock in seconds; tick()
// is called after every batch (the runner drains its kernel-log watch there).
inline Result run(Backend &b, int n, const Config &cfg, const std::function<double()> &now,
                  const std::function<void()> &tick) {
  Result r;
  r.devices = n;
  std::string err;
  auto errored = [&](const std::string &why) {
    r.outcome = Result::Error;
    r.reason = why;
    return r;
  };

  if (n < 2) {
    r.outcome = Result::Skip;
    r.reason = "one device allocated; a peer link needs two, so there is nothing to soak";
    return r;
  }

  // EVERY pair must have a path before anything is measured. A node that
  // cannot reach a peer is not a node whose links were judged, and a pass over
  // the pairs that happened to work would certify the one that did not.
  const auto pairs = orderedPairs(n);
  std::string missing;
  int missingCount = 0;
  for (const auto &p : pairs) {
    bool possible = false;
    if (!b.peerAccess(p.first, p.second, &possible, &err))
      return errored("querying peer access " + std::to_string(p.first) + "->" + std::to_string(p.second) +
                     ": " + err);
    if (!possible) {
      if (!missing.empty()) missing += ", ";
      missing += std::to_string(p.first) + "->" + std::to_string(p.second);
      missingCount++;
    }
  }
  if (missingCount > 0)
    return errored("no peer access path for " + std::to_string(missingCount) + " of " +
                   std::to_string(pairs.size()) + " directed GPU pair(s): " + missing +
                   " — the runtime reports these devices cannot address each other (no NVLink/XGMI, no P2P "
                   "over the PCIe topology, or peer access disabled), so those links cannot be soaked");
  for (const auto &p : pairs) {
    if (!b.enablePeer(p.first, p.second, &err))
      return errored("enabling peer access " + std::to_string(p.first) + "->" + std::to_string(p.second) + ": " +
                     err);
  }
  for (int d = 0; d < n; ++d) {
    if (!b.prepare(d, cfg.bytes, &err)) return errored("preparing device " + std::to_string(d) + ": " + err);
  }

  std::vector<ErrorSnapshot> before(n);
  for (int d = 0; d < n; ++d) before[d] = b.errors(d);

  r.windows = windowsFor(cfg, static_cast<int>(pairs.size()));
  r.windowS = static_cast<double>(cfg.durationS) / r.windows;
  for (const auto &p : pairs) {
    Link l;
    l.src = p.first;
    l.dst = p.second;
    l.windows.resize(r.windows);
    r.links.push_back(l);
  }

  // Warm-up and batch sizing: one copy per link, untimed for the result but
  // verified — a corrupted word is a corrupted word whenever it arrives.
  for (auto &l : r.links) {
    double s = 0;
    unsigned long long bad = 0;
    if (!b.clear(l.dst, &err) || !b.copy(l.src, l.dst, cfg.bytes, 1, &s, &err) ||
        !b.verify(l.src, l.dst, cfg.bytes, &bad, &err))
      return errored("warming link " + l.name() + ": " + err);
    l.miscompares += bad;
    l.reps = repsFor(s, cfg);
    tick();
  }

  const double start = now();
  const double deadline = start + static_cast<double>(cfg.durationS);
  bool done = false;
  while (!done) {
    for (auto &l : r.links) {
      double s = 0;
      unsigned long long bad = 0;
      if (!b.clear(l.dst, &err) || !b.copy(l.src, l.dst, cfg.bytes, l.reps, &s, &err) ||
          !b.verify(l.src, l.dst, cfg.bytes, &bad, &err)) {
        r.elapsedS = now() - start;
        return errored("soaking link " + l.name() + ": " + err);
      }
      const double t = now() - start;
      int w = static_cast<int>(t / r.windowS);
      if (w >= r.windows) w = r.windows - 1;
      if (w < 0) w = 0;
      l.windows[w].bytes += static_cast<double>(cfg.bytes) * l.reps;
      l.windows[w].seconds += s;
      l.batches++;
      l.miscompares += bad;
      tick();
      // Only after the first complete cycle: every link is measured at least
      // once however short the budget.
      if (r.cycles > 0 && now() >= deadline) {
        done = true;
        break;
      }
    }
    r.cycles++;
    if (now() >= deadline) done = true;
  }
  r.elapsedS = now() - start;
  r.measured = true;

  r.linkErrors.resize(n);
  r.uncorrected.resize(n);
  r.activeLinks.resize(n);
  for (int d = 0; d < n; ++d) {
    const ErrorSnapshot after = b.errors(d);
    r.linkErrors[d] = delta(before[d].linkErrors, after.linkErrors);
    r.uncorrected[d] = delta(before[d].uncorrected, after.uncorrected);
    r.activeLinks[d] = after.activeLinks;
  }

  unsigned long long bad = 0;
  std::string where;
  for (const auto &l : r.links) {
    if (l.miscompares == 0) continue;
    bad += l.miscompares;
    if (!where.empty()) where += ", ";
    where += l.name() + " x" + std::to_string(l.miscompares);
  }
  if (bad > 0) {
    r.outcome = Result::Fail;
    r.reason = std::to_string(bad) + " word(s) arrived different from what the source wrote (" + where +
               ") — the peer link or an endpoint corrupted data in flight";
    return r;
  }
  r.outcome = Result::Pass;
  return r;
}

// ── the per-device view, for device_fold.h ──────────────────────────────────

// Device-fold direction, docs/dev/multi-device.md. A device's bandwidth is the
// worst floor of any link it is an end of; its miscompares are those that
// ARRIVED at it; its link errors are its own counters. The first entry is the
// primary key: worstDeviceIndex names an end of the slowest link.
const std::vector<devices::FoldRule> kDeviceFold = {
    {"p2p_link_min_bandwidth_gbs", devices::Fold::Min},
    {"p2p_miscompares", devices::Fold::Sum},
    {"p2p_link_errors", devices::Fold::Sum},
    {"p2p_link_uncorrected_errors", devices::Fold::Sum},
    {"p2p_active_links_min", devices::Fold::Min},
};

// fillDeviceValues writes each device's contribution into reps (one per
// device, in order, identity already filled by the runner). A counter that is
// Unknown on a device is absent from its contribution; Absent ones are
// declared by printMetrics.
inline void fillDeviceValues(const Result &r, std::vector<devices::DeviceReport> *reps) {
  for (int d = 0; d < r.devices && d < static_cast<int>(reps->size()); ++d) {
    auto &v = (*reps)[d].values;
    bool any = false;
    double lo = 0;
    unsigned long long bad = 0;
    for (const auto &l : r.links) {
      if (l.dst == d) bad += l.miscompares;
      if (l.src != d && l.dst != d) continue;
      double f = 0;
      if (!l.floorGBs(&f)) continue;
      if (!any || f < lo) lo = f;
      any = true;
    }
    if (any) v["p2p_link_min_bandwidth_gbs"] = lo;
    v["p2p_miscompares"] = static_cast<double>(bad);
    if (d < static_cast<int>(r.linkErrors.size()) && r.linkErrors[d].state == CounterState::Value)
      v["p2p_link_errors"] = static_cast<double>(r.linkErrors[d].value);
    if (d < static_cast<int>(r.uncorrected.size()) && r.uncorrected[d].state == CounterState::Value)
      v["p2p_link_uncorrected_errors"] = static_cast<double>(r.uncorrected[d].value);
    if (d < static_cast<int>(r.activeLinks.size()) && r.activeLinks[d].state == CounterState::Value)
      v["p2p_active_links_min"] = static_cast<double>(r.activeLinks[d].value);
  }
}

// counterAcross says how one counter is printed across the devices: a number
// when every device read it, n/a when every device positively has none, and
// omitted otherwise (a probe failed somewhere, and absence is the only honest
// report of that).
inline CounterState counterAcross(const std::vector<Counter> &cs) {
  if (cs.empty()) return CounterState::Unknown;
  bool allAbsent = true, allValue = true;
  for (const auto &c : cs) {
    if (c.state != CounterState::Absent) allAbsent = false;
    if (c.state != CounterState::Value) allValue = false;
  }
  if (allValue) return CounterState::Value;
  if (allAbsent) return CounterState::Absent;
  return CounterState::Unknown;
}

// printMetrics writes the kind's key=value lines. reps carry identity and are
// filled here. visible is how many devices the runtime showed.
inline void printMetrics(std::FILE *out, const Result &r, std::vector<devices::DeviceReport> *reps, int visible,
                         const Config &cfg) {
  std::fprintf(out, "p2p_link_count=%zu\n", r.links.size());
  std::fprintf(out, "p2p_buffer_bytes=%zu\n", cfg.bytes);
  if (!r.measured) return;
  std::fprintf(out, "elapsed_s=%.1f\n", r.elapsedS);
  std::fprintf(out, "p2p_windows=%d\n", r.windows);
  std::fprintf(out, "p2p_window_s=%.1f\n", r.windowS);
  std::fprintf(out, "p2p_cycles=%ld\n", r.cycles);

  fillDeviceValues(r, reps);
  const devices::Folded f = devices::fold(*reps, kDeviceFold, "p2p_link_min_bandwidth_gbs");
  devices::printFold(out, *reps, visible, static_cast<long>(r.elapsedS + 0.5), devices::Concurrency::Sequential, f,
                     {}, false);

  // The worst link, by its floor, and the spread of the floors.
  const Link *worst = nullptr;
  double worstFloor = 0, best = 0;
  bool allMeasured = true;
  for (const auto &l : r.links) {
    double v = 0;
    if (!l.floorGBs(&v)) {
      allMeasured = false;
      continue;
    }
    if (worst == nullptr || v < worstFloor) {
      worst = &l;
      worstFloor = v;
    }
    best = std::max(best, v);
  }
  if (worst != nullptr && allMeasured) {
    std::fprintf(out, "p2p_link_min_bandwidth_gbs=%.2f\n", worstFloor);
    std::fprintf(out, "p2p_worst_link=%s\n", burnin::devices::sanitizeValue(worst->name()).c_str());
    if (best > 0) std::fprintf(out, "p2p_link_bandwidth_spread_pct=%.2f\n", (best - worstFloor) / best * 100.0);
    double ws = 0;
    bool anyWs = false;
    for (const auto &l : r.links) {
      double v = 0;
      if (l.windowSpreadPct(&v)) {
        ws = anyWs ? std::max(ws, v) : v;
        anyWs = true;
      }
    }
    if (anyWs) {
      std::fprintf(out, "p2p_link_window_spread_pct=%.2f\n", ws);
    } else if (r.windows == 1) {
      // One window: a positive "nothing to spread across", not a failed probe.
      std::fprintf(out, "p2p_link_window_spread_pct=n/a\n");
    }
  }

  unsigned long long bad = 0;
  for (const auto &l : r.links) bad += l.miscompares;
  std::fprintf(out, "p2p_miscompares=%llu\n", bad);

  const struct {
    const char *key;
    const std::vector<Counter> *cs;
  } counters[] = {{"p2p_link_errors", &r.linkErrors}, {"p2p_link_uncorrected_errors", &r.uncorrected}};
  for (const auto &c : counters) {
    switch (counterAcross(*c.cs)) {
      case CounterState::Value: {
        unsigned long long sum = 0;
        for (const auto &x : *c.cs) sum += x.value;
        std::fprintf(out, "%s=%llu\n", c.key, sum);
        break;
      }
      case CounterState::Absent:
        std::fprintf(out, "%s=n/a\n", c.key);
        break;
      case CounterState::Unknown:
        std::fprintf(stderr, "# %s not reported: at least one device's counter could not be read\n", c.key);
        break;
    }
  }

  // The fewest scale-up links any device had up: a GPU that lost a link still
  // reaches its peers (through the remaining links or the switch), so neither
  // the bandwidth floor nor the error counters need move; only the count does.
  switch (counterAcross(r.activeLinks)) {
    case CounterState::Value: {
      unsigned long long lo = r.activeLinks.front().value;
      for (const auto &x : r.activeLinks) lo = std::min(lo, x.value);
      std::fprintf(out, "p2p_active_links_min=%llu\n", lo);
      break;
    }
    case CounterState::Absent:
      std::fprintf(out, "p2p_active_links_min=n/a\n");
      break;
    case CounterState::Unknown:
      std::fprintf(stderr, "# p2p_active_links_min not reported: at least one device's link state could not be read\n");
      break;
  }
}

// renderTelemetry is the telemetry.jsonl artifact: a header line, then one
// object per (link, measured window) with that window's bandwidth. The window
// count was sized (windowsFor) so the whole series fits the budget; nothing is
// thinned.
inline std::string renderTelemetry(const Result &r) {
  std::string s = "-----BEGIN BURNIN ARTIFACT telemetry.jsonl application/x-ndjson-----\n";
  char buf[192];
  std::snprintf(buf, sizeof buf, "{\"windowS\": %.3f, \"links\": %zu, \"windows\": %d}\n", r.windowS,
                r.links.size(), r.windows);
  s += buf;
  for (const auto &l : r.links) {
    for (size_t w = 0; w < l.windows.size(); ++w) {
      if (!l.windows[w].measured()) continue;
      std::snprintf(buf, sizeof buf,
                    "{\"link\": \"%d->%d\", \"src\": %d, \"dst\": %d, \"window\": %zu, \"t\": %.1f, "
                    "\"bwGBs\": %.3f}\n",
                    l.src, l.dst, l.src, l.dst, w, (static_cast<double>(w) + 0.5) * r.windowS, l.windows[w].gbs());
      s += buf;
    }
  }
  s += "-----END BURNIN ARTIFACT-----\n";
  return s;
}

// ── the kernel-log watch ────────────────────────────────────────────────────

// KernelWatch attributes driver-logged faults to this soak's own window
// through the shared kmsg/kmsg_watch.h, as the soak family does. amd selects
// the amdgpu signature rows instead of the NVIDIA Xid parser.
struct KernelWatch {
  burnin::kmsg::Watch watch;
  burnin::kmsg::Tally tally;
  bool amd = false;

  void drain() {
    watch.Collect([this](const burnin::kmsg::Record &r) {
      if (amd)
        tally.ObserveAmdgpu(r);
      else
        tally.ObserveNvidia(r);
    });
  }

  // emit prints the xid_* keys and returns the fatal events attributable to
  // the devices under test (busIds; empty means unknown, which counts all).
  long emit(std::FILE *out, const std::vector<std::string> &busIds) {
    drain();
    const bool clean = watch.Available() && !watch.Dropped();
    std::fprintf(out, "xid_source=%s\n", watch.Available() ? "kmsg" : "none");
    std::fprintf(out, "xid_windows_watched=%d\n", clean ? 1 : 0);
    if (clean) {
      std::fprintf(out, "xid_count=%ld\n", tally.xidCount);
    } else if (watch.Available()) {
      std::fprintf(out, "xid_log_dropped=1\n");
    } else if (!watch.Why().empty()) {
      std::fprintf(out, "xid_source_detail=%s\n", burnin::devices::sanitizeValue(watch.Why()).c_str());
    }
    const long onTest = tally.FatalOn(busIds);
    const long elsewhere = tally.FatalElsewhere(busIds);
    if (clean || onTest > 0 || elsewhere > 0) {
      std::fprintf(out, "xid_fatal_count=%ld\n", onTest);
      std::fprintf(out, "xid_fatal_other_devices=%ld\n", elsewhere);
      const std::string label = tally.FatalLabel();
      if (!label.empty()) std::fprintf(out, "kernel_fatal_devices=%s\n", burnin::devices::sanitizeValue(label).c_str());
    }
    // Fatal NVSwitch errors (SXid) the window logged, on any switch: the
    // fabric this soak loads. Printed on the same terms as xid_fatal_count — a
    // window not watched cleanly gets no zero, so an Equal 0 gate on it fails
    // closed, but a fatal line actually read is always reported. The caller
    // fails the run on it (sxidFatal()). sxid_codes names the switch, code
    // and port of every SXid, fatal or not (pkg/kernsig SXidLine).
    if (clean || tally.sxidFatal > 0) std::fprintf(out, "sxid_fatal_count=%ld\n", tally.sxidFatal);
    const std::string sx = tally.SXidLabel();
    if (clean && !sx.empty()) std::fprintf(out, "sxid_codes=%s\n", burnin::devices::sanitizeValue(sx).c_str());
    return onTest;
  }

  // sxidFatal is the fatal SXid count emit printed. An SXid names a switch,
  // not a GPU, so it cannot be attributed to a device under test the way
  // emit's return value is; a fatal one breaks the NVLink fabric the soak
  // runs over, so the caller fails on it regardless.
  long sxidFatal() const { return tally.sxidFatal; }

};

// ── the verdict line ────────────────────────────────────────────────────────

// finish prints the marker and returns the exit code. The marker is the last
// line on stdout, so pkg/runner takes the reason as Result.Message.
inline int finish(std::FILE *out, Result::Outcome o, const std::string &reason) {
  switch (o) {
    case Result::Pass:
      std::fprintf(out, "P2P_LINK_SOAK_PASS\n");
      break;
    case Result::Fail:
      std::fprintf(out, "P2P_LINK_SOAK_FAIL: %s\n", burnin::devices::sanitizeValue(reason).c_str());
      break;
    case Result::Skip:
      std::fprintf(out, "P2P_LINK_SOAK_SKIP: %s\n", burnin::devices::sanitizeValue(reason).c_str());
      break;
    default:
      std::fprintf(out, "P2P_LINK_SOAK_ERROR: %s\n", burnin::devices::sanitizeValue(reason).c_str());
      break;
  }
  std::fflush(out);
  return exitCode(o);
}

// envLong reads a positive integer variable; def when unset, false when set
// to something that is not one.
inline bool envLong(const char *name, long def, long *out, std::string *err) {
  const char *v = std::getenv(name);
  if (v == nullptr || *v == '\0') {
    *out = def;
    return true;
  }
  char *end = nullptr;
  const long x = std::strtol(v, &end, 10);
  if (end == v || *end != '\0' || x <= 0) {
    *err = std::string(name) + "=\"" + v + "\" is not a positive integer";
    return false;
  }
  *out = x;
  return true;
}

// configFromEnv reads BURNIN_DURATION_SECONDS and BURNIN_P2P_BUFFER_MB.
inline bool configFromEnv(Config *c, std::string *err) {
  long dur = 0, mb = 0;
  if (!envLong("BURNIN_DURATION_SECONDS", 300, &dur, err)) return false;
  if (!envLong("BURNIN_P2P_BUFFER_MB", 64, &mb, err)) return false;
  if (mb > 4096) {
    *err = "BURNIN_P2P_BUFFER_MB=" + std::to_string(mb) + " is above the 4096 MiB this runner allows per buffer";
    return false;
  }
  c->durationS = dur;
  c->bytes = static_cast<size_t>(mb) << 20;
  return true;
}

}  // namespace p2psoak

#endif  // GLIMMER_BURNIN_P2P_SOAK_H
