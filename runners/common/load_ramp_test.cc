// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.
//
// Unit tests for load_ramp.h, compiled and run by runners/cxxtests_test.go.
// It lives in gpu-burn, not thermal-soak, because a runner directory holding a
// .cc file cannot also hold Go files, and thermal-soak holds its contract test.
#include "load_ramp.h"

#include <cstdio>
#include <string>

static int failures = 0;
#define CHECK(cond, ...)                                        \
  do {                                                          \
    if (!(cond)) {                                              \
      std::fprintf(stderr, "FAIL %s:%d: ", __FILE__, __LINE__); \
      std::fprintf(stderr, __VA_ARGS__);                        \
      std::fprintf(stderr, "\n");                               \
      failures++;                                               \
    }                                                           \
  } while (0)

// share is the fraction of one period, sampled finely, in which a device may
// launch.
static double share(const loadramp::Ramp &r, double periodStart, double phase) {
  const int n = 1000;
  int on = 0;
  for (int i = 0; i < n; ++i) {
    if (loadramp::allowsLaunch(r, periodStart + loadramp::kPeriodSeconds * i / n, phase)) on++;
  }
  return static_cast<double>(on) / n;
}

int main() {
  using loadramp::Ramp;
  std::string err;
  Ramp r;

  // Unset is no ramp, and no ramp never holds a device back.
  CHECK(loadramp::parse(nullptr, nullptr, &r, &err) && !r.active(), "unset should parse as no ramp");
  CHECK(loadramp::fraction(r, 0.0) == 1.0, "no ramp is full load from the start");
  CHECK(loadramp::allowsLaunch(r, 0.3, 0.5), "no ramp always launches");
  CHECK(loadramp::parse("0", nullptr, &r, &err) && !r.active(), "zero seconds is no ramp");

  // Defaults, bounds and malformed values.
  CHECK(loadramp::parse("120", nullptr, &r, &err) && r.active() && r.steps == loadramp::kDefaultSteps,
        "120 s should default to %ld steps, got %ld", loadramp::kDefaultSteps, r.steps);
  CHECK(!loadramp::parse("12x", "4", &r, &err), "a malformed duration must refuse");
  CHECK(!loadramp::parse("-5", "4", &r, &err), "a negative duration must refuse");
  CHECK(!loadramp::parse("99999", "4", &r, &err), "a duration over the bound must refuse");
  CHECK(!loadramp::parse("60", "0", &r, &err), "zero steps must refuse");
  CHECK(!loadramp::parse("60", "21", &r, &err), "too many steps must refuse");
  CHECK(!loadramp::parse(nullptr, "4", &r, &err), "steps without seconds must refuse");

  // 60 s in 4 steps: 1/4, 2/4, 3/4 and 4/4 for 15 s each, then full.
  CHECK(loadramp::parse("60", "4", &r, &err), "60/4 should parse: %s", err.c_str());
  CHECK(loadramp::fraction(r, 0.0) == 0.25, "step 1 at t=0: %f", loadramp::fraction(r, 0.0));
  CHECK(loadramp::fraction(r, 14.9) == 0.25, "still step 1 at 14.9 s");
  CHECK(loadramp::fraction(r, 15.0) == 0.5, "step 2 at 15 s");
  CHECK(loadramp::fraction(r, 59.9) == 1.0, "step 4 is full load");
  CHECK(loadramp::fraction(r, 600.0) == 1.0, "after the ramp is full load");

  // The duty share in a period tracks the step, whatever the device's phase.
  for (double phase : {0.0, 0.25, 0.6}) {
    double s1 = share(r, 2.0, phase), s2 = share(r, 17.0, phase), s3 = share(r, 32.0, phase);
    CHECK(s1 > 0.24 && s1 < 0.26, "step 1 share %f at phase %f", s1, phase);
    CHECK(s2 > 0.49 && s2 < 0.51, "step 2 share %f at phase %f", s2, phase);
    CHECK(s3 > 0.74 && s3 < 0.76, "step 3 share %f at phase %f", s3, phase);
    CHECK(share(r, 70.0, phase) == 1.0, "after the ramp a device is never held");
  }

  // Four devices at quarter load, each on its own phase, cover the period
  // between them exactly once: the node's draw is level, not a square wave.
  for (int i = 0; i < 1000; ++i) {
    const double t = 3.0 + loadramp::kPeriodSeconds * i / 1000.0;
    int on = 0;
    for (int d = 0; d < 4; ++d) {
      if (loadramp::allowsLaunch(r, t, loadramp::phaseFor(d, 4))) on++;
    }
    CHECK(on == 1, "at t=%f %d devices may launch, want exactly 1", t, on);
    if (on != 1) break;
  }

  if (failures != 0) {
    std::fprintf(stderr, "%d failure(s)\n", failures);
    return 1;
  }
  std::printf("load_ramp_test: ok\n");
  return 0;
}
