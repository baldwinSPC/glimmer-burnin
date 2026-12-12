// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.
//
// load_ramp.h — the soak engine's stepwise load ramp (#761), CUDA-free so it is
// unit-tested (load_ramp_test.cc, run by runners/cxxtests_test.go).
//
// Without a ramp every device goes from idle to full load the instant its
// runner starts, so a rack of nodes started together is one step from idle to
// full. With BURNIN_LOAD_RAMP_SECONDS=S and BURNIN_LOAD_RAMP_STEPS=N, a device
// spends the first S seconds of its window in N equal steps at 1/N, 2/N, ...
// of full load, then runs at full load for the rest of it.
//
// A step's fraction is applied as a duty cycle over a short period: a device
// starts a kernel only inside the first `fraction` of each period, so its
// average draw over a period follows the step. Each device of a node is offset
// within that period by its own phase, so the devices of one node fill the
// period between them instead of all switching together; the steps a node,
// and a rack, sees are the averaged ones. The period is relative to each
// device's own start, never to wall-clock seconds, so NTP-disciplined nodes do
// not end up gating in phase with each other either.
//
// The ramp is inside the window, not added to it: the pod's deadline is sized
// for the window, and lengthening the run would make a ramped pod overdue. The
// engine treats the ramp as warm-up, so nothing measured during it counts
// towards a throughput or steady-state figure.
#ifndef GLIMMER_BURNIN_LOAD_RAMP_H
#define GLIMMER_BURNIN_LOAD_RAMP_H

#include <cerrno>
#include <cmath>
#include <cstdlib>
#include <string>

namespace loadramp {

// kPeriodSeconds is the duty-cycle period a step's fraction is applied over.
// Long enough to hold several kernels of any matrix size the engine admits,
// short against any step a facility cares about.
constexpr double kPeriodSeconds = 1.0;
constexpr long kDefaultSteps = 4;
constexpr long kMaxSteps = 20;
constexpr long kMaxSeconds = 3600;

struct Ramp {
  double seconds = 0.0; // 0: no ramp
  long steps = 0;
  bool active() const { return seconds > 0.0 && steps > 0; }
};

// fraction is the share of full load a device runs at t seconds after its own
// start: k/steps during step k (1-based), and 1 once the ramp is over.
inline double fraction(const Ramp &r, double t) {
  if (!r.active() || t >= r.seconds) return 1.0;
  if (t < 0.0) t = 0.0;
  const double stepS = r.seconds / static_cast<double>(r.steps);
  long k = static_cast<long>(std::floor(t / stepS)) + 1;
  if (k > r.steps) k = r.steps;
  return static_cast<double>(k) / static_cast<double>(r.steps);
}

// allowsLaunch says whether a device may start a kernel at t seconds after its
// own start. phase, in [0, 1), is where in the period this device's on-share
// begins.
inline bool allowsLaunch(const Ramp &r, double t, double phase) {
  const double f = fraction(r, t);
  if (f >= 1.0) return true;
  if (t < 0.0) t = 0.0;
  double x = std::fmod(t / kPeriodSeconds + phase, 1.0);
  if (x < 0.0) x += 1.0;
  return x < f;
}

// phaseFor spreads `count` devices evenly across the period.
inline double phaseFor(int index, int count) {
  if (count <= 1 || index < 0) return 0.0;
  return static_cast<double>(index % count) / static_cast<double>(count);
}

inline bool parseWhole(const char *v, long *out) {
  if (v == nullptr || *v == '\0') return false;
  char *end = nullptr;
  errno = 0;
  const long n = std::strtol(v, &end, 10);
  if (errno != 0 || end == v || *end != '\0') return false;
  *out = n;
  return true;
}

// parse reads the two environment values (nullptr when unset). An unset or
// zero duration is no ramp. Anything malformed or out of range is an error:
// silently not ramping is the instant full load the request asked to avoid.
inline bool parse(const char *seconds, const char *steps, Ramp *out, std::string *err) {
  *out = Ramp{};
  if (seconds == nullptr || *seconds == '\0') {
    if (steps != nullptr && *steps != '\0') {
      *err = "BURNIN_LOAD_RAMP_STEPS is set without BURNIN_LOAD_RAMP_SECONDS";
      return false;
    }
    return true;
  }
  long s = 0;
  if (!parseWhole(seconds, &s) || s < 0 || s > kMaxSeconds) {
    *err = std::string("BURNIN_LOAD_RAMP_SECONDS=\"") + seconds + "\" is not a whole number of seconds in [0, " +
           std::to_string(kMaxSeconds) + "]";
    return false;
  }
  long n = kDefaultSteps;
  if (steps != nullptr && *steps != '\0') {
    if (!parseWhole(steps, &n) || n < 1 || n > kMaxSteps) {
      *err = std::string("BURNIN_LOAD_RAMP_STEPS=\"") + steps + "\" is not a whole number in [1, " +
             std::to_string(kMaxSteps) + "]";
      return false;
    }
  }
  if (s == 0) return true;
  out->seconds = static_cast<double>(s);
  out->steps = n;
  return true;
}

} // namespace loadramp

#endif // GLIMMER_BURNIN_LOAD_RAMP_H
