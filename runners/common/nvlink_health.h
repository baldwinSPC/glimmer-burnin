// nvlink_health.h — per-link NVLink health of one device through NVML: every
// link's state, speed, version and error counters at one instant (Take), what
// changed on each link across a load window (Compare), what that means for a
// whole node (Fold), and the per-link artifact (RenderLinks). Cumulative folds
// one instant's counters, for a caller that only needs their state.
//
// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.
//
// Free of CUDA. The three NVML entry points arrive as function pointers in Api
// (resolved with dlsym from the driver's libnvidia-ml.so.1 by the runner; see
// nvml_dynamic.h for why nothing is linked), so nvlink_health_test.cc drives
// every branch with fakes. It replaces p2p-link-soak's nvlink_counters.h, which
// summed five counters over 18 links and so read n/a on every Blackwell part.
//
// THE NVML ABI USED, with its published values. Source: the NVML API reference
// (https://docs.nvidia.com/deploy/nvml-api/) and its header, nvml.h "NVML
// VERSION: 13.5.37" as carried by https://github.com/NVIDIA/go-nvml
// (gen/nvml/nvml.h):
//
//   nvmlDeviceGetNvLinkState(dev, link, nvmlEnableState_t *isActive)
//       NVML_SUCCESS 0; NVML_ERROR_INVALID_ARGUMENT 2 "device or link is
//       invalid"; NVML_ERROR_NOT_SUPPORTED 3 "the device doesn't support this
//       feature"; NVML_FEATURE_ENABLED 1 = active.
//   nvmlDeviceGetNvLinkErrorCounter(dev, link, nvmlNvLinkErrorCounter_t, ull*)
//       DL_REPLAY 0, DL_RECOVERY 1, DL_CRC_FLIT 2, DL_CRC_DATA 3, DL_ECC_DATA 4.
//   nvmlDeviceGetFieldValues(dev, count, nvmlFieldValue_t *values)
//       "Link ID needs to be specified in the scopeId field" for every per-link
//       field below; each value carries its own nvmlReturn, which "must be
//       checked before looking at value".
//
//   NVML_NVLINK_MAX_LINKS is 36 in the 13.x header (18 in older ones). NVLink 4
//   and 5 parts have 18 links per GPU and NVLink 6 parts 36 (NVIDIA NVLink page,
//   https://www.nvidia.com/en-us/data-center/nvlink/), so every link up to 36 is
//   asked about; a driver with a smaller table answers INVALID_ARGUMENT past it.
//
//   Field ids (NVML_FI_DEV_NVLINK_*):
//     164 GET_SPEED     "NVLink Speed in MBps"
//     165 GET_STATE     NVML_NVLINK_STATE_INACTIVE 0, ACTIVE 1, SLEEP 2,
//                       ACTIVE_TRAFFIC_DISABLED 3
//     166 GET_VERSION   nvmlNvlinkVersion_t: 6 = NVLink 4.0, 7 = 5.0, 8 = 6.0
//     206 COUNT_MALFORMED_PACKET_ERRORS       207 COUNT_BUFFER_OVERRUN_ERRORS
//     208 COUNT_RCV_ERRORS                    209 COUNT_RCV_REMOTE_ERRORS
//     210 COUNT_RCV_GENERAL_ERRORS            211 COUNT_LOCAL_LINK_INTEGRITY_ERRORS
//     212 COUNT_XMIT_DISCARDS
//     213 COUNT_LINK_RECOVERY_SUCCESSFUL_EVENTS
//     214 COUNT_LINK_RECOVERY_FAILED_EVENTS   "link went from Up to recovery,
//                                              failed and link was declared down"
//     215 COUNT_LINK_RECOVERY_EVENTS          "irrespective of the result"
//     219 COUNT_EFFECTIVE_ERRORS              "Sum of the number of errors in
//                                              each Nvlink packet"
//     220 COUNT_EFFECTIVE_BER                 bits 0-7 exponent, 8-11 mantissa
//     221 COUNT_SYMBOL_ERRORS                 "Number of errors in rx symbols"
//     222 COUNT_SYMBOL_BER                    bits 0-7 exponent, 8-11 mantissa
//   The header marks the field forms of the DL_* counters (161-163) "unsupported
//   for Blackwell+. Please use NVML_FI_DEV_NVLINK_COUNT_LINK_RECOVERY_*", which
//   is why the 206-222 set exists and why reading only the DL_* counters left
//   Blackwell with nothing to count.
//
// TWO COUNTER SCHEMES, ONE PER LINK, NEVER SUMMED TOGETHER
//   Nvl5    any of 206-212, 215 answers on the link (NVLink 5 and later). Errors
//           are 206-212 plus 215 (every recovery, failed or not); Uncorrected
//           is 214, a recovery that FAILED and took the link down — a subset of
//           215, as XGMI's ue is a subset of ce + ue.
//   Legacy  otherwise: the five DL_* counters, as nvlink_counters.h read them.
//           NVML has no uncorrected NVLink counter here: Absent.
//   Symbol errors (221) are FEC-corrected symbol errors, which a healthy link
//   raises at its raw BER, and effective errors (219) are read alongside; both
//   are reported on their own and never folded into Errors, because no fleet
//   has measured their healthy rate and a gate on a sum including them would
//   condemn healthy links. The BER words (220, 222) are reported RAW with the
//   two fields the header defines; NVML does not publish how they combine into
//   a rate, so this file computes none.
//
// THE THREE ANSWERS, everywhere below
//   Value    read.
//   Absent   the driver positively says there is nothing to read (NOT_SUPPORTED,
//            a field id it does not know, or an entry point the library lacks).
//            The only state a runner may print as n/a.
//   Unknown  any other failure. The key is omitted and a gate on it fails closed.

#ifndef GLIMMER_BURNIN_NVLINK_HEALTH_H
#define GLIMMER_BURNIN_NVLINK_HEALTH_H

#include <cstdio>
#include <string>
#include <vector>

#include "nvml_dynamic.h"

namespace nvlinkhealth {

constexpr unsigned kMaxLinks = 36;  // NVML_NVLINK_MAX_LINKS, nvml.h 13.5.37
constexpr int kSuccess = 0;
constexpr int kErrorInvalidArgument = 2;
constexpr int kErrorNotSupported = 3;
constexpr unsigned kFeatureEnabled = 1;

// NVML_NVLINK_STATE_* (the GET_STATE field's values).
enum : unsigned long long { kStateInactive = 0, kStateActive = 1, kStateSleep = 2, kStateTrafficDisabled = 3 };

enum : unsigned {
  kFieldSpeed = 164,
  kFieldState = 165,
  kFieldVersion = 166,
  kFieldEffectiveBer = 220,
  kFieldSymbolBer = 222,
};

typedef int (*StateFn)(void *device, unsigned link, unsigned *isActive);
typedef int (*CounterFn)(void *device, unsigned link, int counter, unsigned long long *value);
typedef int (*FieldsFn)(void *device, int count, nvmlrt::FieldValue *values);

// Api is the NVML surface this file reads. A null member is an entry point the
// library lacks.
struct Api {
  StateFn state = nullptr;
  CounterFn counter = nullptr;
  FieldsFn fields = nullptr;
};

enum class Got { Unknown, Absent, Value };

struct Reading {
  Got got = Got::Unknown;
  unsigned long long v = 0;
};

// What a counter is, for folding.
enum class Role {
  Error,        // a link-level error event: summed into Errors
  Uncorrected,  // an error the link did not correct: Uncorrected
  Corrected,    // FEC-corrected symbol errors: reported alone
  Effective,    // effective errors: reported alone
  Info,         // recorded per link, folded nowhere (213: a subset of 215)
};

enum class Scheme { None, Legacy, Nvl5 };

struct CounterDef {
  const char *name;
  Scheme scheme;
  int id;  // DL_* enum for Legacy, field id for Nvl5
  Role role;
};

// Every counter this file reads, in the order the per-link artifact lists them.
constexpr CounterDef kCounters[] = {
    {"dl_replay", Scheme::Legacy, 0, Role::Error},
    {"dl_recovery", Scheme::Legacy, 1, Role::Error},
    {"dl_crc_flit", Scheme::Legacy, 2, Role::Error},
    {"dl_crc_data", Scheme::Legacy, 3, Role::Error},
    {"dl_ecc_data", Scheme::Legacy, 4, Role::Error},
    {"malformed_packet_errors", Scheme::Nvl5, 206, Role::Error},
    {"buffer_overrun_errors", Scheme::Nvl5, 207, Role::Error},
    {"rcv_errors", Scheme::Nvl5, 208, Role::Error},
    {"rcv_remote_errors", Scheme::Nvl5, 209, Role::Error},
    {"rcv_general_errors", Scheme::Nvl5, 210, Role::Error},
    {"local_link_integrity_errors", Scheme::Nvl5, 211, Role::Error},
    {"xmit_discards", Scheme::Nvl5, 212, Role::Error},
    {"link_recovery_successful_events", Scheme::Nvl5, 213, Role::Info},
    {"link_recovery_failed_events", Scheme::Nvl5, 214, Role::Uncorrected},
    {"link_recovery_events", Scheme::Nvl5, 215, Role::Error},
    {"effective_errors", Scheme::Nvl5, 219, Role::Effective},
    {"symbol_errors", Scheme::Nvl5, 221, Role::Corrected},
};
constexpr int kCounterCount = static_cast<int>(sizeof(kCounters) / sizeof(kCounters[0]));

// The scalar fields read with the Nvl5 counters, after them in one call.
constexpr unsigned kScalarFields[] = {kFieldSpeed, kFieldState, kFieldVersion, kFieldEffectiveBer, kFieldSymbolBer};
constexpr int kScalarCount = static_cast<int>(sizeof(kScalarFields) / sizeof(kScalarFields[0]));

struct Link {
  unsigned id = 0;
  bool active = false;  // nvmlDeviceGetNvLinkState: NVML_FEATURE_ENABLED
  Reading speedMBps, state, version, effectiveBer, symbolBer;
  Reading counters[kCounterCount];
};

// Snapshot is one device at one instant. got: Value when the links were read
// (links holds every link the state query answered for, active or not); Absent
// when the device has no NVLink (every state query NOT_SUPPORTED or out of
// range, as on a PCIe part); Unknown when we could not look.
struct Snapshot {
  Got got = Got::Unknown;
  std::string why;
  std::vector<Link> links;
};

namespace detail {

inline Got classify(int rc) {
  if (rc == kSuccess) return Got::Value;
  // INVALID_ARGUMENT on a FIELD is a field id this driver does not know: the
  // same answer nvml_dynamic.h's readFields gives it.
  if (rc == kErrorNotSupported || rc == kErrorInvalidArgument) return Got::Absent;
  return Got::Unknown;
}

// decode turns one field into a count. A count is never negative and never
// fractional; anything else is not a reading.
inline Reading decode(const nvmlrt::FieldValue &f) {
  Reading r;
  r.got = classify(f.nvmlReturn);
  if (r.got != Got::Value) return r;
  switch (f.valueType) {
    case nvmlrt::kValueUnsignedInt: r.v = f.value.uiVal; return r;
    case nvmlrt::kValueUnsignedLong: r.v = f.value.ulVal; return r;
    case nvmlrt::kValueUnsignedLongLong: r.v = f.value.ullVal; return r;
    case nvmlrt::kValueUnsignedShort: r.v = f.value.usVal; return r;
    case nvmlrt::kValueSignedInt:
      if (f.value.siVal >= 0) {
        r.v = static_cast<unsigned long long>(f.value.siVal);
        return r;
      }
      break;
    case nvmlrt::kValueSignedLongLong:
      if (f.value.sllVal >= 0) {
        r.v = static_cast<unsigned long long>(f.value.sllVal);
        return r;
      }
      break;
    case nvmlrt::kValueDouble:
      if (f.value.dVal >= 0 && f.value.dVal < 1.8e19 &&
          f.value.dVal == static_cast<double>(static_cast<unsigned long long>(f.value.dVal))) {
        r.v = static_cast<unsigned long long>(f.value.dVal);
        return r;
      }
      break;
    default:
      break;
  }
  r.got = Got::Unknown;
  return r;
}

inline void readFields(void *dev, const Api &api, Link *l) {
  nvmlrt::FieldValue v[kCounterCount + kScalarCount];
  int n = 0;
  int counterAt[kCounterCount];
  for (int c = 0; c < kCounterCount; ++c) {
    counterAt[c] = -1;
    if (kCounters[c].scheme != Scheme::Nvl5) continue;
    v[n] = nvmlrt::FieldValue{};
    v[n].fieldId = static_cast<unsigned>(kCounters[c].id);
    v[n].scopeId = l->id;
    counterAt[c] = n++;
  }
  const int scalars = n;
  for (int s = 0; s < kScalarCount; ++s) {
    v[n] = nvmlrt::FieldValue{};
    v[n].fieldId = kScalarFields[s];
    v[n].scopeId = l->id;
    n++;
  }
  Got whole = Got::Value;
  if (api.fields == nullptr) {
    whole = Got::Absent;  // the library lacks the entry point: nothing to report
  } else {
    const int rc = api.fields(dev, n, v);
    if (rc != kSuccess) whole = rc == kErrorNotSupported ? Got::Absent : Got::Unknown;
  }
  auto at = [&](int i) {
    if (whole != Got::Value) {
      Reading r;
      r.got = whole;
      return r;
    }
    return decode(v[i]);
  };
  for (int c = 0; c < kCounterCount; ++c) {
    if (counterAt[c] >= 0) l->counters[c] = at(counterAt[c]);
  }
  l->speedMBps = at(scalars + 0);
  l->state = at(scalars + 1);
  l->version = at(scalars + 2);
  l->effectiveBer = at(scalars + 3);
  l->symbolBer = at(scalars + 4);
}

}  // namespace detail

// Take reads every link of one device.
inline Snapshot Take(void *dev, const Api &api) {
  Snapshot s;
  if (dev == nullptr) {
    s.why = "no NVML handle for this device";
    return s;
  }
  if (api.state == nullptr) {
    s.why = "libnvidia-ml lacks nvmlDeviceGetNvLinkState";
    return s;
  }
  for (unsigned link = 0; link < kMaxLinks; ++link) {
    unsigned on = 0;
    const int rc = api.state(dev, link, &on);
    if (rc == kErrorNotSupported || rc == kErrorInvalidArgument) continue;  // not an NVLink, or past the last
    if (rc != kSuccess) {
      s.why = "nvmlDeviceGetNvLinkState(link " + std::to_string(link) + ") returned " + std::to_string(rc);
      s.links.clear();
      return s;
    }
    Link l;
    l.id = link;
    l.active = on == kFeatureEnabled;
    for (int c = 0; c < kCounterCount; ++c) {
      if (kCounters[c].scheme != Scheme::Legacy) continue;
      if (!l.active) {
        l.counters[c].got = Got::Absent;  // an inactive link has no traffic to count; not read
        continue;
      }
      if (api.counter == nullptr) {
        l.counters[c].got = Got::Absent;
        continue;
      }
      unsigned long long v = 0;
      const int crc = api.counter(dev, link, kCounters[c].id, &v);
      // NOT_SUPPORTED only: an INVALID_ARGUMENT for a counter enum every
      // driver has published since Pascal is a failure, not an absence.
      if (crc == kErrorNotSupported) {
        l.counters[c].got = Got::Absent;
      } else if (crc == kSuccess) {
        l.counters[c].got = Got::Value;
        l.counters[c].v = v;
      } else {
        l.counters[c].got = Got::Unknown;
      }
    }
    detail::readFields(dev, api, &l);
    s.links.push_back(l);
  }
  s.got = s.links.empty() ? Got::Absent : Got::Value;
  return s;
}

// SchemeOf says which counter scheme a link reports: Nvl5 when any of its
// Nvl5 Error counters was read (or failed to be: a field the driver knows and
// could not answer is still that scheme), Legacy when any DL_* counter was,
// None when neither answered.
inline Scheme SchemeOf(const Link &l) {
  bool legacy = false;
  for (int c = 0; c < kCounterCount; ++c) {
    if (kCounters[c].role != Role::Error || l.counters[c].got == Got::Absent) continue;
    if (kCounters[c].scheme == Scheme::Nvl5) return Scheme::Nvl5;
    legacy = true;
  }
  return legacy ? Scheme::Legacy : Scheme::None;
}

inline const char *SchemeName(Scheme s) {
  switch (s) {
    case Scheme::Legacy: return "legacy";
    case Scheme::Nvl5: return "nvlink5";
    default: return "none";
  }
}

// Sum is a fold of readings: Value when at least one was read and none failed,
// Absent when every one was absent (or there were none), Unknown otherwise.
struct Sum {
  bool any = false, failed = false;
  unsigned long long v = 0;
  void add(const Reading &r) {
    if (r.got == Got::Unknown) failed = true;
    if (r.got != Got::Value) return;
    any = true;
    v += r.v;
  }
  Reading result() const {
    Reading r;
    if (failed) return r;
    r.got = any ? Got::Value : Got::Absent;
    r.v = v;
    return r;
  }
};

// Totals is one device's cumulative counters at one instant, over its ACTIVE
// links, each link in its own scheme.
struct Totals {
  Reading errors;       // Legacy: DL_* sum; Nvl5: 206-212 + 215
  Reading uncorrected;  // Nvl5: 214; Absent on Legacy links
};

// Cumulative folds one snapshot's counters over its active links. Never
// difference two of these to get a window's errors: a link that goes down
// mid-window drops its counts out of the second sum and undercounts the window
// silently. Compare differences each link on its own. No active link (every
// NVLink down, or none) is Absent: there is no traffic to count, and
// nvlinkActiveLinksMin is what says so.
inline Totals Cumulative(const Snapshot &s) {
  Totals t;
  if (s.got != Got::Value) {
    t.errors.got = t.uncorrected.got = s.got;
    return t;
  }
  Sum errors, uncorrected;
  for (const auto &l : s.links) {
    if (!l.active) continue;
    const Scheme scheme = SchemeOf(l);
    for (int c = 0; c < kCounterCount; ++c) {
      if (kCounters[c].scheme != scheme) continue;
      if (kCounters[c].role == Role::Error) errors.add(l.counters[c]);
      if (kCounters[c].role == Role::Uncorrected) uncorrected.add(l.counters[c]);
    }
  }
  t.errors = errors.result();
  t.uncorrected = uncorrected.result();
  return t;
}

// delta is after - before. Absent needs both ends Absent; a counter that went
// DOWN (a driver reload mid-window) is Unknown, never clamped to zero.
inline Reading delta(const Reading &a, const Reading &b) {
  Reading d;
  if (a.got == Got::Absent && b.got == Got::Absent) {
    d.got = Got::Absent;
    return d;
  }
  if (a.got != Got::Value || b.got != Got::Value || b.v < a.v) return d;
  d.got = Got::Value;
  d.v = b.v - a.v;
  return d;
}

// LinkDelta is one link across the window.
struct LinkDelta {
  unsigned id = 0;
  bool activeBefore = false, activeAfter = false;
  // down: active at the start and not at the end. A link the GET_STATE field
  // reports asleep (NVML_NVLINK_STATE_SLEEP, a power state) is not down; one
  // reported ACTIVE_TRAFFIC_DISABLED is, whatever the enable state says.
  bool down = false;
  // slowed: both speeds read and the end one lower — the link retrained slower.
  bool slowed = false;
  Scheme scheme = Scheme::None;
  Reading speedBefore, speedAfter, state, version, effectiveBer, symbolBer;
  Reading counters[kCounterCount];
};

// Window is one device across the load window.
struct Window {
  Got got = Got::Unknown;
  std::string why;
  std::vector<LinkDelta> links;
  int activeBefore = 0, activeAfter = 0;
  int down = 0, slowed = 0;
  Reading errors, uncorrected, symbolErrors, effectiveErrors;
  Reading minSpeedMBps;  // over links active at either end; Absent when no speed field answered
};

inline Window Compare(const Snapshot &before, const Snapshot &after) {
  Window w;
  if (before.got == Got::Unknown || after.got == Got::Unknown) {
    w.why = before.got == Got::Unknown ? before.why : after.why;
    return w;
  }
  if (before.got == Got::Absent && after.got == Got::Absent) {
    w.got = Got::Absent;
    w.errors.got = w.uncorrected.got = w.symbolErrors.got = w.effectiveErrors.got = w.minSpeedMBps.got = Got::Absent;
    return w;
  }
  if (before.got != after.got) {
    w.why = "the device reported NVLinks at one end of the window and none at the other";
    return w;
  }
  w.got = Got::Value;
  Sum errors, uncorrected, symbol, effective;
  bool speedAny = false, speedFailed = false;
  unsigned long long speedMin = 0;
  auto speed = [&](const Reading &r) {
    if (r.got == Got::Unknown) speedFailed = true;
    if (r.got != Got::Value || r.v == 0) return;  // an untrained link reads 0: that is `down`, not a speed
    if (!speedAny || r.v < speedMin) speedMin = r.v;
    speedAny = true;
  };
  for (const auto &b : before.links) {
    if (b.active) w.activeBefore++;
    LinkDelta d;
    d.id = b.id;
    d.activeBefore = b.active;
    d.speedBefore = b.speedMBps;
    const Link *a = nullptr;
    for (const auto &x : after.links) {
      if (x.id == b.id) a = &x;
    }
    if (a == nullptr) {
      // The link answered at the start and not at the end: it is gone, and
      // what it counted over the window cannot be known.
      d.down = b.active;
      if (d.down) {
        w.down++;
        const Reading unknown;
        errors.add(unknown);
        uncorrected.add(unknown);
      }
      w.links.push_back(d);
      continue;
    }
    d.activeAfter = a->active;
    d.speedAfter = a->speedMBps;
    d.state = a->state;
    d.version = a->version;
    d.effectiveBer = a->effectiveBer;
    d.symbolBer = a->symbolBer;
    const bool asleep = a->state.got == Got::Value && a->state.v == kStateSleep;
    const bool trafficOff = a->state.got == Got::Value && a->state.v == kStateTrafficDisabled;
    d.down = b.active && ((!a->active && !asleep) || trafficOff);
    d.slowed = b.active && a->active && b.speedMBps.got == Got::Value && a->speedMBps.got == Got::Value &&
               a->speedMBps.v < b.speedMBps.v;
    if (d.down) w.down++;
    if (d.slowed) w.slowed++;
    if (b.active) speed(b.speedMBps);
    if (a->active) speed(a->speedMBps);
    // The two ends must report the same scheme to be differenced. They differ
    // when a link's counters stopped answering (a legacy link that went down
    // has none to read at the end): its errors over the window are then
    // unknown, and so is the device's sum — `down` says why.
    const Scheme sb = SchemeOf(b), sa = SchemeOf(*a);
    d.scheme = sb == sa ? sb : Scheme::None;
    for (int c = 0; c < kCounterCount; ++c) d.counters[c] = delta(b.counters[c], a->counters[c]);
    if (b.active) {
      if (sb != sa) {
        const Reading unknown;
        errors.add(unknown);
        uncorrected.add(unknown);
      }
      for (int c = 0; c < kCounterCount; ++c) {
        const CounterDef &k = kCounters[c];
        if (k.scheme == Scheme::Nvl5 && (k.role == Role::Corrected)) symbol.add(d.counters[c]);
        if (k.scheme == Scheme::Nvl5 && (k.role == Role::Effective)) effective.add(d.counters[c]);
        if (k.scheme != d.scheme) continue;
        if (k.role == Role::Error) errors.add(d.counters[c]);
        if (k.role == Role::Uncorrected) uncorrected.add(d.counters[c]);
      }
    }
    w.links.push_back(d);
  }
  for (const auto &a : after.links) {
    if (a.active) w.activeAfter++;
  }
  w.errors = errors.result();
  w.uncorrected = uncorrected.result();
  w.symbolErrors = symbol.result();
  w.effectiveErrors = effective.result();
  if (speedFailed) {
    w.minSpeedMBps.got = Got::Unknown;
  } else {
    w.minSpeedMBps.got = speedAny ? Got::Value : Got::Absent;
    w.minSpeedMBps.v = speedMin;
  }
  return w;
}

// ── across the devices of a node ─────────────────────────────────────────────

// Node folds every device's window into the node-level figures a runner
// prints. Each is Value only when every device answered, Absent only when every
// device positively has nothing, and Unknown otherwise: a node figure that
// silently skipped a device would undercount the board.
struct Node {
  Reading linksDown, linksSlowed, activeLinksMin, minSpeedMBps, symbolErrors, effectiveErrors;
};

inline Node Fold(const std::vector<Window> &ws) {
  Node n;
  if (ws.empty()) return n;
  bool allAbsent = true, anyUnknown = false;
  for (const auto &w : ws) {
    if (w.got != Got::Absent) allAbsent = false;
    if (w.got == Got::Unknown) anyUnknown = true;
  }
  if (anyUnknown) return n;
  if (allAbsent) {
    n.linksDown.got = n.linksSlowed.got = n.activeLinksMin.got = n.minSpeedMBps.got = n.symbolErrors.got =
        n.effectiveErrors.got = Got::Absent;
    return n;
  }
  // A device with no NVLink beside ones with NVLinks is a mixed board; its
  // absence is not "zero links", so the active-link floor cannot be stated.
  bool mixed = false;
  Sum down, slowed, symbol, effective;
  bool speedAny = false, speedFailed = false;
  unsigned long long speedMin = 0, activeMin = 0;
  bool first = true;
  for (const auto &w : ws) {
    if (w.got == Got::Absent) {
      mixed = true;
      continue;
    }
    Reading r;
    r.got = Got::Value;
    r.v = static_cast<unsigned long long>(w.down);
    down.add(r);
    r.v = static_cast<unsigned long long>(w.slowed);
    slowed.add(r);
    symbol.add(w.symbolErrors);
    effective.add(w.effectiveErrors);
    const unsigned long long active =
        static_cast<unsigned long long>(w.activeBefore < w.activeAfter ? w.activeBefore : w.activeAfter);
    if (first || active < activeMin) activeMin = active;
    first = false;
    if (w.minSpeedMBps.got == Got::Unknown) speedFailed = true;
    if (w.minSpeedMBps.got == Got::Value && (!speedAny || w.minSpeedMBps.v < speedMin)) {
      speedMin = w.minSpeedMBps.v;
      speedAny = true;
    }
  }
  n.linksDown = down.result();
  n.linksSlowed = slowed.result();
  n.symbolErrors = symbol.result();
  n.effectiveErrors = effective.result();
  if (!mixed) {
    n.activeLinksMin.got = Got::Value;
    n.activeLinksMin.v = activeMin;
  }
  if (!speedFailed) {
    n.minSpeedMBps.got = speedAny ? Got::Value : Got::Absent;
    n.minSpeedMBps.v = speedMin;
  }
  return n;
}

// ── the per-link artifact ────────────────────────────────────────────────────

namespace detail {

inline std::string json(const Reading &r) {
  return r.got == Got::Value ? std::to_string(r.v) : std::string("null");
}

inline std::string escape(const std::string &in) {
  std::string out;
  for (char c : in) {
    if (c == '"' || c == '\\') {
      out += '\\';
      out += c;
    } else if (static_cast<unsigned char>(c) < 0x20) {
      out += ' ';
    } else {
      out += c;
    }
  }
  return out;
}

// ber renders a raw BER word with the two fields nvml.h defines
// (NVML_NVLINK_BER_EXP_SHIFT 0 / WIDTH 0xff, NVML_NVLINK_BER_MANTISSA_SHIFT 8 /
// WIDTH 0xf). How they combine into a rate is not published, so no rate is.
inline std::string ber(const Reading &r) {
  if (r.got != Got::Value) return "null";
  return "{\"raw\": " + std::to_string(r.v) + ", \"exponent\": " + std::to_string(r.v & 0xff) +
         ", \"mantissa\": " + std::to_string((r.v >> 8) & 0xf) + "}";
}

}  // namespace detail

// RenderLinks is the nvlink-links.jsonl artifact: one object per (device,
// link) with both ends' state and speed and every counter's change over the
// window (null where it could not be read). busIds[d] names device d.
inline std::string RenderLinks(const std::vector<Window> &ws, const std::vector<std::string> &busIds) {
  std::string s = "-----BEGIN BURNIN ARTIFACT nvlink-links.jsonl application/x-ndjson-----\n";
  for (size_t d = 0; d < ws.size(); ++d) {
    const std::string bus = d < busIds.size() ? detail::escape(busIds[d]) : "";
    if (ws[d].got != Got::Value) {
      s += "{\"device\": " + std::to_string(d) + ", \"pciBusId\": \"" + bus + "\", \"nvlink\": \"" +
           (ws[d].got == Got::Absent ? "absent" : "unknown") + "\"";
      if (!ws[d].why.empty()) s += ", \"why\": \"" + detail::escape(ws[d].why) + "\"";
      s += "}\n";
      continue;
    }
    for (const auto &l : ws[d].links) {
      s += "{\"device\": " + std::to_string(d) + ", \"pciBusId\": \"" + bus + "\", \"link\": " + std::to_string(l.id) +
           ", \"activeBefore\": " + (l.activeBefore ? "true" : "false") +
           ", \"activeAfter\": " + (l.activeAfter ? "true" : "false") + ", \"down\": " + (l.down ? "true" : "false") +
           ", \"slowed\": " + (l.slowed ? "true" : "false") + ", \"speedMBpsBefore\": " + detail::json(l.speedBefore) +
           ", \"speedMBpsAfter\": " + detail::json(l.speedAfter) + ", \"state\": " + detail::json(l.state) +
           ", \"version\": " + detail::json(l.version) + ", \"scheme\": \"" + SchemeName(l.scheme) + "\"" +
           ", \"deltas\": {";
      bool first = true;
      for (int c = 0; c < kCounterCount; ++c) {
        if (l.counters[c].got == Got::Absent) continue;  // not this part's counter
        if (!first) s += ", ";
        first = false;
        s += std::string("\"") + kCounters[c].name + "\": " + detail::json(l.counters[c]);
      }
      s += "}, \"symbolBer\": " + detail::ber(l.symbolBer) + ", \"effectiveBer\": " + detail::ber(l.effectiveBer) +
           "}\n";
    }
  }
  s += "-----END BURNIN ARTIFACT-----\n";
  return s;
}

// PrintNode writes the node figures as key=value lines: a number for Value,
// n/a for Absent, nothing for Unknown (with a stderr note).
inline void PrintNode(std::FILE *out, const Node &n) {
  const struct {
    const char *key;
    const Reading *r;
  } rows[] = {
      {"nvlink_links_down", &n.linksDown},
      {"nvlink_links_slowed", &n.linksSlowed},
      {"nvlink_active_links_min", &n.activeLinksMin},
      {"nvlink_link_speed_min_mbs", &n.minSpeedMBps},
      {"nvlink_symbol_errors", &n.symbolErrors},
      {"nvlink_effective_errors", &n.effectiveErrors},
  };
  for (const auto &row : rows) {
    switch (row.r->got) {
      case Got::Value: std::fprintf(out, "%s=%llu\n", row.key, row.r->v); break;
      case Got::Absent: std::fprintf(out, "%s=n/a\n", row.key); break;
      case Got::Unknown:
        std::fprintf(stderr, "# %s not reported: at least one device's NVLink state could not be read\n", row.key);
        break;
    }
  }
}

}  // namespace nvlinkhealth

#endif  // GLIMMER_BURNIN_NVLINK_HEALTH_H
