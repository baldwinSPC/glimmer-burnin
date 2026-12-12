// sync_schedule_test.cc — tests for sync_schedule.h, the shared wall-clock
// schedule a rack-synchronised power-swing run steps its load on (#686).
//
// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.
//
// Build and run:
//
//   c++ -std=c++17 -Wall -Wextra -o /tmp/sync_schedule_test sync_schedule_test.cc && /tmp/sync_schedule_test
//
// runners/cxxtests_test.go does exactly that under `make test`. Not compiled
// into the runner image; the Dockerfile copies only what power_swing.cu needs.

#include "sync_schedule.h"

#include <cstdio>
#include <cstdlib>

namespace {

int failures = 0;

void check(bool ok, const char *what) {
  if (!ok) {
    std::printf("FAIL: %s\n", what);
    ++failures;
  }
}

constexpr long long kMs = 1000000LL;

burnin::sync::Schedule sched(long long offsetMs) {
  burnin::sync::Schedule s;
  s.startUnixNs = 1000000 * kMs; // an arbitrary instant
  s.periodMs = 20000;
  s.dutyPct = 25; // 5 s on, 15 s off
  s.offsetMs = offsetMs;
  return s;
}

void testPhases() {
  const auto s = sched(0);
  const long long t0 = s.startUnixNs;

  auto before = burnin::sync::phaseAt(s, t0 - 1);
  check(!before.on, "before the start the load is off");
  check(before.untilNs == t0, "before the start the off phase ends exactly at the start");

  auto atStart = burnin::sync::phaseAt(s, t0);
  check(atStart.on, "at the start instant the load is on");
  check(atStart.edgeNs == t0, "the first on edge is the start");
  check(atStart.untilNs == t0 + 5000 * kMs, "the first on phase lasts on = period*duty");

  auto lastOnNs = burnin::sync::phaseAt(s, t0 + 5000 * kMs - 1);
  check(lastOnNs.on, "one ns before the off edge is still on");
  auto offEdge = burnin::sync::phaseAt(s, t0 + 5000 * kMs);
  check(!offEdge.on && offEdge.edgeNs == t0 + 5000 * kMs, "the off edge is half-open: off at exactly on");
  check(offEdge.untilNs == t0 + 20000 * kMs, "the off phase ends at the next cycle");

  auto cycle7 = burnin::sync::phaseAt(s, t0 + 7 * 20000 * kMs + 123);
  check(cycle7.on && cycle7.edgeNs == t0 + 7 * 20000 * kMs, "edges stay on the grid, with no drift, cycles later");
}

void testOffset() {
  const auto s = sched(10000);
  const long long t0 = s.startUnixNs;
  check(!burnin::sync::phaseAt(s, t0).on, "an offset node is off at the shared start");
  check(burnin::sync::phaseAt(s, t0 + 9999 * kMs).untilNs == t0 + 10000 * kMs,
        "an offset node waits for start + offset");
  check(burnin::sync::phaseAt(s, t0 + 10000 * kMs).on, "an offset node steps at start + offset");
  check(!burnin::sync::phaseAt(s, t0 + 15000 * kMs).on, "and steps down on later");
}

// Two cohorts of a facility ceiling: offsets 0 and period/2 with 25% duty must
// never be high together, at any instant across many cycles.
void testCohortsNeverOverlap() {
  const auto a = sched(0);
  const auto b = sched(10000);
  bool overlap = false;
  for (long long t = a.startUnixNs; t < a.startUnixNs + 10 * 20000 * kMs; t += 50 * kMs) {
    if (burnin::sync::phaseAt(a, t).on && burnin::sync::phaseAt(b, t).on) overlap = true;
  }
  check(!overlap, "two cohorts half a period apart at 25% duty are never high together");
}

void setenvs(const char *start, const char *period, const char *duty, const char *offset) {
  auto put = [](const char *k, const char *v) {
    if (v == nullptr) {
      unsetenv(k);
    } else {
      setenv(k, v, 1);
    }
  };
  put("BURNIN_SYNC_START_UNIX_NS", start);
  put("BURNIN_SYNC_PERIOD_MS", period);
  put("BURNIN_SYNC_DUTY_PCT", duty);
  put("BURNIN_SYNC_PHASE_OFFSET_MS", offset);
}

bool parses(bool *enabled) {
  burnin::sync::Schedule s;
  std::string err;
  return burnin::sync::parseEnv(&s, enabled, &err);
}

void testParse() {
  bool enabled = true;
  setenvs(nullptr, nullptr, nullptr, nullptr);
  check(parses(&enabled) && !enabled, "no start instant: the legacy duty cycle, no error");

  setenvs(nullptr, "20000", nullptr, nullptr);
  check(!parses(&enabled), "a period with no start is refused, not ignored");

  setenvs("1700000000000000000", "20000", "50", nullptr);
  check(parses(&enabled) && enabled, "a complete schedule parses; offset defaults to 0");

  setenvs("1700000000000000000", "20000", nullptr, nullptr);
  check(!parses(&enabled), "a start with no duty is refused");

  setenvs("1700000000000000000", "1500", "50", nullptr);
  check(!parses(&enabled), "an on-phase under 1 s is refused, not raised");

  setenvs("1700000000000000000", "20000", "100", nullptr);
  check(!parses(&enabled), "a 100% duty is not a swing and is refused");

  setenvs("1700000000000000000", "20000", "50", "20000");
  check(!parses(&enabled), "an offset of a whole period is refused");

  setenvs("17e17", "20000", "50", nullptr);
  check(!parses(&enabled), "a start that is not an integer is refused");

  setenvs(nullptr, nullptr, nullptr, nullptr);
}

// The Group soak swing's grid (gridPhaseAt): idle until the barrier's start,
// ON first, every edge counted from the anchor, any on/off split.
void testGrid() {
  using burnin::sync::gridPhaseAt;
  const double a = 1000.0, on = 7.0, off = 10.0; // 7/17 is no whole percentage
  auto p = gridPhaseAt(a, on, off, a - 3.0);
  check(!p.on && p.until == a && p.edge == a - off, "before the start: idle until it");
  p = gridPhaseAt(a, on, off, a);
  check(p.on && p.edge == a && p.until == a + on, "the start is the first OFF->ON edge");
  p = gridPhaseAt(a, on, off, a + on);
  check(!p.on && p.edge == a + on && p.until == a + on + off, "ON->OFF exactly at on seconds");
  p = gridPhaseAt(a, on, off, a + 5 * (on + off) + 0.25);
  check(p.on && p.edge == a + 5 * (on + off), "the sixth ramp is on the grid, not on the polls");
  p = gridPhaseAt(a, on, off, a + 5 * (on + off) + on + 9.5);
  check(!p.on && p.until == a + 6 * (on + off), "a late poll still ends the phase on the grid");
}

} // namespace

int main() {
  testGrid();
  testPhases();
  testOffset();
  testCohortsNeverOverlap();
  testParse();
  // readClockState must not crash wherever it runs; what it returns depends on
  // the host, so nothing about the values is asserted.
  (void)burnin::sync::readClockState();
  if (failures != 0) {
    std::printf("%d failure(s)\n", failures);
    return 1;
  }
  std::printf("sync_schedule_test: all passed\n");
  return 0;
}
