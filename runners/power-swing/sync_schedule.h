// sync_schedule.h — the shared wall-clock schedule a rack-synchronised
// power-swing run steps its load on (#686).
//
// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.
//
// CUDA-free on purpose, so the arithmetic that decides WHEN this node's load
// steps is unit-tested under `make test` (sync_schedule_test.cc) instead of
// first being exercised on a rack.
//
// THE CONTRACT
// ------------
// The operator stamps one schedule into every pod of a synchronised test:
//
//   BURNIN_SYNC_START_UNIX_NS    the grid origin, a wall-clock instant shared
//                                by every node (CLOCK_REALTIME, ns since epoch)
//   BURNIN_SYNC_PERIOD_MS        one on+off cycle
//   BURNIN_SYNC_DUTY_PCT         the share of the cycle the load is on, 1-99
//   BURNIN_SYNC_PHASE_OFFSET_MS  where in the cycle THIS node's on-phase
//                                starts (default 0). Nodes in different
//                                cohorts get different offsets, which is how
//                                the operator keeps the number of nodes in the
//                                high phase at once under the facility ceiling.
//
// There is no network channel: every node derives the same edges from the same
// four numbers and its own clock, so the alignment achieved is exactly as good
// as the nodes' clock discipline — which is why the runner reports what the
// kernel says about that discipline (readClockState) beside its own step lag.
//
// Node k's load is ON during [start + offset + n*period, start + offset +
// n*period + on) for every n >= 0, and OFF otherwise — including the whole of
// the time before its first edge.

#pragma once

#include <cerrno>
#include <cmath>
#include <cstdint>
#include <cstdlib>
#include <string>

#if defined(__linux__)
#include <sys/timex.h>
#endif

namespace burnin {
namespace sync {

struct Schedule {
  long long startUnixNs = 0;
  long long periodMs = 0;
  long long dutyPct = 0;
  long long offsetMs = 0;

  long long onMs() const { return periodMs * dutyPct / 100; }
  long long offMs() const { return periodMs - onMs(); }
  long long periodNs() const { return periodMs * 1000000LL; }
  long long onNs() const { return onMs() * 1000000LL; }
  // The first instant THIS node's load is scheduled on.
  long long firstEdgeNs() const { return startUnixNs + offsetMs * 1000000LL; }
};

// Phase of the schedule at wall-clock instant tNs.
struct Phase {
  bool on = false;
  long long untilNs = 0; // when this phase ends
  long long edgeNs = 0;  // when this phase was scheduled to begin
};

inline Phase phaseAt(const Schedule &s, long long tNs) {
  Phase p;
  const long long first = s.firstEdgeNs();
  if (tNs < first) {
    // Before this node's first edge the load is OFF. The edge it is waiting
    // for is the one the next ON phase will be measured against.
    p.on = false;
    p.untilNs = first;
    p.edgeNs = first - s.periodNs() + s.onNs(); // the notional previous ON->OFF edge
    return p;
  }
  const long long since = tNs - first;
  const long long cycle = since / s.periodNs();
  const long long cycleStart = first + cycle * s.periodNs();
  if (tNs < cycleStart + s.onNs()) {
    p.on = true;
    p.edgeNs = cycleStart;
    p.untilNs = cycleStart + s.onNs();
  } else {
    p.on = false;
    p.edgeNs = cycleStart + s.onNs();
    p.untilNs = cycleStart + s.periodNs();
  }
  return p;
}

// GridPhase is phaseAt for a Group-scope soak swing: the grid starts at the
// instant the start barrier agreed (rack_barrier.h), ON first, with any whole
// on/off split rather than a percentage of a period. Seconds on one clock; the
// caller maps the barrier's wall-clock start onto it once. Every edge is
// counted from the anchor, so a late poll never moves a later edge.
struct GridPhase {
  bool on = false;
  double until = 0.0; // when this phase ends
  double edge = 0.0;  // when this phase was scheduled to begin
};

inline GridPhase gridPhaseAt(double anchor, double onS, double offS, double t) {
  GridPhase p;
  const double period = onS + offS;
  if (t < anchor) {
    // Idle until the group starts; the edge is the notional previous ON->OFF.
    p.on = false;
    p.until = anchor;
    p.edge = anchor - offS;
    return p;
  }
  const double cycleStart = anchor + std::floor((t - anchor) / period) * period;
  if (t < cycleStart + onS) {
    p.on = true;
    p.edge = cycleStart;
    p.until = cycleStart + onS;
  } else {
    p.on = false;
    p.edge = cycleStart + onS;
    p.until = cycleStart + period;
  }
  return p;
}

// Bounds on the configuration. On and off are each at least one second — the
// same floor the unsynchronised duty cycle applies — but here a value under it
// is REFUSED rather than raised: raising it would move this node's edges off
// the schedule the operator checked the facility ceiling against.
constexpr long long kMinPhaseMs = 1000;

inline bool envLongLong(const char *name, bool *present, long long *out, std::string *err) {
  const char *v = std::getenv(name);
  *present = v != nullptr && *v != '\0';
  if (!*present) return true;
  char *end = nullptr;
  errno = 0;
  const long long n = std::strtoll(v, &end, 10);
  if (end == v || *end != '\0' || errno == ERANGE) {
    *err = std::string(name) + "=\"" + v + "\" is not an integer";
    return false;
  }
  *out = n;
  return true;
}

// parseEnv reads the contract above. *enabled is false (and the return true)
// when BURNIN_SYNC_START_UNIX_NS is absent: the legacy, unsynchronised duty
// cycle. Once it is present every other field is required and validated; a
// partial or out-of-range schedule is a configuration Error, never a guess,
// because a node guessing its edges is a node stepping out of phase with the
// rack while reporting success.
inline bool parseEnv(Schedule *s, bool *enabled, std::string *err) {
  bool havePeriod = false, haveDuty = false, haveOffset = false;
  if (!envLongLong("BURNIN_SYNC_START_UNIX_NS", enabled, &s->startUnixNs, err)) return false;
  if (!envLongLong("BURNIN_SYNC_PERIOD_MS", &havePeriod, &s->periodMs, err)) return false;
  if (!envLongLong("BURNIN_SYNC_DUTY_PCT", &haveDuty, &s->dutyPct, err)) return false;
  if (!envLongLong("BURNIN_SYNC_PHASE_OFFSET_MS", &haveOffset, &s->offsetMs, err)) return false;
  if (!*enabled) {
    if (havePeriod || haveDuty || haveOffset) {
      *err = "BURNIN_SYNC_PERIOD_MS/_DUTY_PCT/_PHASE_OFFSET_MS are set but BURNIN_SYNC_START_UNIX_NS is not; "
             "a schedule with no start instant cannot be followed";
      return false;
    }
    return true;
  }
  if (s->startUnixNs <= 0) {
    *err = "BURNIN_SYNC_START_UNIX_NS must be a positive wall-clock instant";
    return false;
  }
  if (!havePeriod || !haveDuty) {
    *err = "BURNIN_SYNC_START_UNIX_NS is set, so BURNIN_SYNC_PERIOD_MS and BURNIN_SYNC_DUTY_PCT are required";
    return false;
  }
  if (s->periodMs <= 0 || s->periodMs > 3600LL * 1000) {
    *err = "BURNIN_SYNC_PERIOD_MS must be in (0, 3600000]";
    return false;
  }
  if (s->dutyPct < 1 || s->dutyPct > 99) {
    *err = "BURNIN_SYNC_DUTY_PCT must be in [1, 99]";
    return false;
  }
  if (s->onMs() < kMinPhaseMs || s->offMs() < kMinPhaseMs) {
    *err = "BURNIN_SYNC_PERIOD_MS * BURNIN_SYNC_DUTY_PCT leaves an on- or off-phase under 1000 ms (on " +
           std::to_string(s->onMs()) + " ms, off " + std::to_string(s->offMs()) +
           " ms); refused rather than raised, since raising it would move this node off the shared schedule";
    return false;
  }
  if (s->offsetMs < 0 || s->offsetMs >= s->periodMs) {
    *err = "BURNIN_SYNC_PHASE_OFFSET_MS must be in [0, BURNIN_SYNC_PERIOD_MS)";
    return false;
  }
  return true;
}

// ClockState is what the kernel says about the discipline of the wall clock
// every node derives its edges from. chronyd and ntpd publish their error
// estimate here through adjtimex(2); linuxptp's phc2sys marks the clock
// synchronised. Read with modes = 0, which changes nothing and needs no
// capability.
//
// It is the time daemon's CLAIM, not an independent measurement: a node cannot
// measure its own offset from its peers without talking to them, and this
// design deliberately does not. phc2sys in particular publishes zero error
// while synchronised, so a zero here means "the daemon claimed nothing worse",
// not "measured to be perfect".
struct ClockState {
  bool readable = false;     // the call succeeded at all
  bool synchronised = false; // STA_UNSYNC clear
  double estErrorMs = 0.0;   // timex.esterror, the daemon's estimated error
  double maxErrorMs = 0.0;   // timex.maxerror, the daemon's upper bound
};

inline ClockState readClockState() {
  ClockState c;
#if defined(__linux__)
  struct timex tx {};
  tx.modes = 0;
  const int state = adjtimex(&tx);
  if (state == -1) return c;
  c.readable = true;
  c.synchronised = (tx.status & STA_UNSYNC) == 0 && state != TIME_ERROR;
  c.estErrorMs = static_cast<double>(tx.esterror) / 1000.0;
  c.maxErrorMs = static_cast<double>(tx.maxerror) / 1000.0;
#endif
  return c;
}

} // namespace sync
} // namespace burnin
