// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.
//
// Unit tests for pulse_core.h, compiled and run by runners/cxxtests_test.go.
//
//   g++ -std=c++17 -O1 -Wall -Wextra -o /tmp/pulse_core_test pulse_core_test.cc && /tmp/pulse_core_test
#include "pulse_core.h"

#include <cstdio>
#include <string>
#include <vector>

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

static void testConfig() {
  pulse::Config c;
  std::string err;

  CHECK(pulse::resolveConfig(100, 50, 60, 20, &c, &err), "100 ms at 50%% refused: %s", err.c_str());
  CHECK(c.onNs == 50000000LL && c.offNs == 50000000LL, "phases %lld/%lld", c.onNs, c.offNs);
  CHECK(c.periodNs == 100000000LL, "period %lld", c.periodNs);

  CHECK(pulse::resolveConfig(2, 50, 60, 20, &c, &err), "2 ms at 50%% refused: %s", err.c_str());
  CHECK(c.onNs == 1000000LL && c.offNs == 1000000LL, "2 ms phases %lld/%lld", c.onNs, c.offNs);

  CHECK(pulse::resolveConfig(10, 25, 60, 20, &c, &err), "10 ms at 25%% refused: %s", err.c_str());
  CHECK(c.onNs == 2500000LL && c.offNs == 7500000LL, "10/25 phases %lld/%lld", c.onNs, c.offNs);

  // Refusals, never clamps: the edge rate is the test.
  err.clear();
  CHECK(!pulse::resolveConfig(1, 50, 60, 20, &c, &err), "1 ms period accepted");
  CHECK(!err.empty(), "1 ms period refused without a reason");
  CHECK(!pulse::resolveConfig(10001, 50, 600, 20, &c, &err), "10001 ms period accepted");
  CHECK(!pulse::resolveConfig(100, 0, 60, 20, &c, &err), "0%% duty accepted");
  CHECK(!pulse::resolveConfig(100, 100, 60, 20, &c, &err), "100%% duty accepted");
  // 2 ms at 25% is a 0.5 ms on-phase.
  CHECK(!pulse::resolveConfig(2, 25, 60, 20, &c, &err), "0.5 ms on-phase accepted");
  // 4 ms at 90% is a 0.4 ms off-phase.
  CHECK(!pulse::resolveConfig(4, 90, 60, 20, &c, &err), "0.4 ms off-phase accepted");
  CHECK(!pulse::resolveConfig(100, 50, 60, 0, &c, &err), "0 ms sample interval accepted");

  // Too short to fit kMinSteps after the lead and one period of waiting.
  CHECK(!pulse::resolveConfig(1000, 50, 5, 20, &c, &err), "5 s of 1 s steps accepted");
  CHECK(err.find("BURNIN_DURATION_SECONDS") != std::string::npos, "short-duration reason: %s", err.c_str());
  // 12 s: 12 - 0.5 - 1 = 10.5 s -> 10 steps, exactly the floor.
  CHECK(pulse::resolveConfig(1000, 50, 12, 20, &c, &err), "12 s of 1 s steps refused: %s", err.c_str());
  CHECK(!pulse::resolveConfig(1000, 50, 11, 20, &c, &err), "11 s of 1 s steps accepted");
}

static void testGrid() {
  // Before the anchor: the anchor itself.
  CHECK(pulse::firstGridPoint(1000, 100, 500) == 1000, "before anchor");
  CHECK(pulse::firstGridPoint(1000, 100, 1000) == 1000, "at anchor");
  // On a grid point: that point, not the next.
  CHECK(pulse::firstGridPoint(1000, 100, 1300) == 1300, "on a grid point");
  // Between grid points: the next one.
  CHECK(pulse::firstGridPoint(1000, 100, 1301) == 1400, "just past a grid point");
  CHECK(pulse::firstGridPoint(1000, 100, 1399) == 1400, "just before a grid point");
  // Two nodes starting at different times land on the same phase.
  const long long a = pulse::firstGridPoint(5000000000LL, 20000000LL, 7123456789LL);
  const long long b = pulse::firstGridPoint(5000000000LL, 20000000LL, 7987654321LL);
  CHECK((a - 5000000000LL) % 20000000LL == 0 && (b - 5000000000LL) % 20000000LL == 0, "phase lost: %lld %lld",
        a, b);
  CHECK(a >= 7123456789LL && a - 7123456789LL < 20000000LL, "not the earliest point: %lld", a);

  long long v = 0;
  CHECK(pulse::parseUnixNs("1765400000000000000", &v) && v == 1765400000000000000LL, "parse epoch");
  CHECK(!pulse::parseUnixNs("", &v), "empty epoch parsed");
  CHECK(!pulse::parseUnixNs("12abc", &v), "garbage epoch parsed");
  CHECK(!pulse::parseUnixNs("-5", &v), "negative epoch parsed");
  CHECK(!pulse::parseUnixNs(nullptr, &v), "null epoch parsed");
}

static void testPci() {
  CHECK(pulse::pciKey("0000:1B:00.0") == "0000:1b:00", "cuda form: %s", pulse::pciKey("0000:1B:00.0").c_str());
  CHECK(pulse::pciKey("00000000:1B:00.0") == "0000:1b:00", "nvidia-smi form");
  CHECK(pulse::pciKey("0000:1b:00") == "0000:1b:00", "driver form");
  CHECK(pulse::pciKey("0009:01:00.0") == "0009:01:00", "non-zero domain");
  CHECK(pulse::pciKey("garbage") == "", "garbage parsed");
  CHECK(pulse::pciKey("0000:1b") == "", "two fields parsed");

  CHECK(pulse::xidLinePciKey("NVRM: Xid (PCI:0000:1b:00): 79, pid=0, GPU has fallen off the bus.") ==
            "0000:1b:00",
        "79 line");
  CHECK(pulse::xidLinePciKey("NVRM: Xid (PCI:0000:01:00): 13, pid=1234, Graphics SM Warp Exception") ==
            pulse::pciKey("0000:01:00.0"),
        "13 line does not match the CUDA address");
  CHECK(pulse::xidLinePciKey("NVRM: Xid: 79") == "", "unattributable line attributed");
  CHECK(pulse::xidLinePciKey("NVRM: Xid (PCI:0000:02:00): 48, An uncorrectable double bit error") !=
            pulse::pciKey("0000:01:00.0"),
        "another device's Xid attributed to this one");
}

static void testChain() {
  for (int j = 0; j < pulse::kChains; ++j) {
    const float r = pulse::chainReference(pulse::chainStart(j), pulse::kFmaA, pulse::kFmaB);
    CHECK(std::isfinite(r), "chain %d is not finite", j);
    // Contracting toward 1.0 from above: still above it, never past it.
    CHECK(r > 1.0f && r < pulse::chainStart(j) + 1e-6f, "chain %d ended at %g", j, static_cast<double>(r));
    // Deterministic: the same operands give the same bits.
    CHECK(r == pulse::chainReference(pulse::chainStart(j), pulse::kFmaA, pulse::kFmaB), "chain %d not repeatable", j);
  }
  // Distinct starts give distinct results, so a lane that read the wrong start
  // is caught rather than coinciding.
  CHECK(pulse::chainReference(pulse::chainStart(0), pulse::kFmaA, pulse::kFmaB) !=
            pulse::chainReference(pulse::chainStart(1), pulse::kFmaA, pulse::kFmaB),
        "chains 0 and 1 collide");
}

static void testJudge() {
  pulse::Observations o;
  o.steps = 100;
  CHECK(pulse::judge(o).code == pulse::kExitPass, "clean run did not pass");

  // Too few steps is unjudged, not a pass.
  pulse::Observations few;
  few.steps = pulse::kMinSteps - 1;
  CHECK(pulse::judge(few).code == pulse::kExitError, "short run was not Error");

  // Every positively observed fault is a Fail.
  {
    pulse::Observations f = o;
    f.lostDevices = 1;
    f.lostDetail = "device 3";
    const pulse::Verdict v = pulse::judge(f);
    CHECK(v.code == pulse::kExitFail && v.reason.find("device 3") != std::string::npos, "lost: %s", v.reason.c_str());
  }
  {
    pulse::Observations f = o;
    f.xidEvents = 2;
    CHECK(pulse::judge(f).code == pulse::kExitFail, "xid");
  }
  {
    pulse::Observations f = o;
    f.eccUncorrected = 1;
    CHECK(pulse::judge(f).code == pulse::kExitFail, "ecc");
  }
  {
    pulse::Observations f = o;
    f.powerCapDrops = 1;
    CHECK(pulse::judge(f).code == pulse::kExitFail, "power cap drop");
  }
  {
    pulse::Observations f = o;
    f.hwSlowdownEvents = 1;
    CHECK(pulse::judge(f).code == pulse::kExitFail, "hw slowdown");
  }
  {
    pulse::Observations f = o;
    f.miscompares = 1;
    CHECK(pulse::judge(f).code == pulse::kExitFail, "miscompare");
  }
  {
    pulse::Observations f = o;
    f.nonfinite = 1;
    CHECK(pulse::judge(f).code == pulse::kExitFail, "nonfinite");
  }

  // A CUDA error nothing corroborates is unjudged; corroborated, it is the
  // corroborating fault that fails the node.
  {
    pulse::Observations f = o;
    f.uncorroboratedCudaErrors = 1;
    f.cudaDetail = "unspecified launch failure";
    const pulse::Verdict v = pulse::judge(f);
    CHECK(v.code == pulse::kExitError, "uncorroborated cuda error was %d", v.code);
    f.lostDevices = 1;
    CHECK(pulse::judge(f).code == pulse::kExitFail, "lost device behind a cuda error did not fail");
  }

  // A lost device outranks too few steps: the run stopped BECAUSE of it.
  {
    pulse::Observations f = few;
    f.lostDevices = 1;
    CHECK(pulse::judge(f).code == pulse::kExitFail, "lost device on a short run was not Fail");
  }

  // The order: a lost device is named before a power-cap drop.
  {
    pulse::Observations f = o;
    f.powerCapDrops = 3;
    f.lostDevices = 1;
    CHECK(pulse::judge(f).reason.find("lost") != std::string::npos, "order: %s", pulse::judge(f).reason.c_str());
  }
}

// The vendor names in a verdict follow the image that judged.
static void testVendorWording() {
  pulse::Observations o;
  o.steps = 100;
  o.runtime = "HIP";
  o.logFault = "amdgpu fatal kernel-log";
  o.uncorroboratedCudaErrors = 1;
  o.cudaDetail = "hipErrorLaunchFailure";
  const pulse::Verdict v = pulse::judge(o);
  CHECK(v.code == pulse::kExitError, "uncorroborated hip error was %d", v.code);
  CHECK(v.reason.find("a HIP error") != std::string::npos && v.reason.find("CUDA") == std::string::npos,
        "AMD wording: %s", v.reason.c_str());
  o.uncorroboratedCudaErrors = 0;
  o.xidEvents = 2;
  CHECK(pulse::judge(o).reason.find("2 amdgpu fatal kernel-log event(s)") != std::string::npos, "AMD fault wording: %s",
        pulse::judge(o).reason.c_str());
}

// The rack-alignment figures (#686): set only when every device gave its part.
static void testWindow() {
  const long long origin = 1000000000LL; // the shared start, on the grid clock
  std::vector<pulse::StepTrain> devs(2);
  devs[0] = {true, origin + 300000, origin + 60000000000LL, true, 700.0};
  devs[1] = {true, origin + 1200000, origin + 60100000000LL, true, 650.5};
  pulse::Window w = pulse::foldWindow(devs, origin, 1700000000000000000LL);
  CHECK(w.haveOnset && w.onsetLagMs == 1.2, "onset is the latest device's first launch: %f", w.onsetLagMs);
  CHECK(w.haveWindow && w.startUnixMs == 1700000001000 && w.endUnixMs == 1700000061100,
        "window %lld..%lld", w.startUnixMs, w.endUnixMs);
  CHECK(w.havePeak && w.peakW == 1350.5, "peak sum %f", w.peakW);

  // A device that never launched leaves the node with no onset and no window.
  std::vector<pulse::StepTrain> missing = devs;
  missing[1].launched = false;
  w = pulse::foldWindow(missing, origin, 0);
  CHECK(!w.haveOnset && !w.haveWindow, "onset from part of the node");

  // A device with no power sample leaves no node peak.
  std::vector<pulse::StepTrain> unread = devs;
  unread[0].havePeak = false;
  w = pulse::foldWindow(unread, origin, 0);
  CHECK(!w.havePeak && w.haveOnset, "peak from part of the node");

  CHECK(!pulse::foldWindow({}, origin, 0).haveOnset, "onset from no devices");
}

int main() {
  testConfig();
  testGrid();
  testPci();
  testChain();
  testJudge();
  testVendorWording();
  testWindow();
  if (failures > 0) {
    std::fprintf(stderr, "%d failure(s)\n", failures);
    return 1;
  }
  std::printf("pulse_core_test: ok\n");
  return 0;
}
