// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.
//
// Unit tests for load_sensors.h and machine_check.h against fixture sysfs trees
// and a captured-format kernel log in testdata/, compiled and run by
// runners/cxxtests_test.go (working directory: this one).
#include "load_sensors.h"

#include <cstdio>
#include <fstream>
#include <sstream>

#include "kmsg/kmsg_watch.h"
#include "machine_check.h"

static int failures = 0;
#define CHECK(cond, ...)                                          \
  do {                                                            \
    if (!(cond)) {                                                \
      std::fprintf(stderr, "FAIL %s:%d: ", __FILE__, __LINE__);   \
      std::fprintf(stderr, __VA_ARGS__);                          \
      std::fprintf(stderr, "\n");                                 \
      failures++;                                                 \
    }                                                             \
  } while (0)

static bool near(double a, double b) { return a > b - 0.01 && a < b + 0.01; }

int main() {
  using namespace cpubench;
  const std::vector<int> four = {0, 1, 2, 3};

  // Throttle, Xeon: one core event and one package event between the reads.
  // package_throttle_count is read once per socket, not once per CPU.
  ThrottleCounts t0 = readThrottle("testdata/load-xeon-t0", four);
  ThrottleCounts t1 = readThrottle("testdata/load-xeon-t1", four);
  CHECK(t0.state == Reading::kOk && t0.core == 7 && t0.package == 13, "xeon t0 core %llu package %llu", t0.core, t0.package);
  unsigned long long core = 99, pkg = 99;
  CHECK(throttleDelta(t0, t1, &core, &pkg) == Reading::kOk && core == 1 && pkg == 1, "xeon delta %llu %llu", core, pkg);
  CHECK(throttleDelta(t1, t0, &core, &pkg) == Reading::kUnreadable, "a counter going backwards is not a delta");

  // EPYC and Grace have no thermal_throttle on any CPU: absent, printed n/a.
  ThrottleCounts e = readThrottle("testdata/load-epyc", four);
  CHECK(e.state == Reading::kAbsent, "epyc throttle absent");
  CHECK(throttleDelta(e, e, &core, &pkg) == Reading::kAbsent, "absent both ends");
  CHECK(readThrottle("testdata/load-grace", four).state == Reading::kAbsent, "grace throttle absent");
  // Some CPUs with it and some without cannot be summed; no CPU directory at
  // all is a tree nobody could look at. Both are omitted, never 0.
  CHECK(readThrottle("testdata/load-throttle-partial", {0, 1}).state == Reading::kUnreadable, "partial");
  CHECK(readThrottle("testdata/xeon", four).state == Reading::kUnreadable, "no cpu directory");
  CHECK(throttleDelta(t0, ThrottleCounts{Reading::kUnreadable, 0, 0}, &core, &pkg) == Reading::kUnreadable, "unreadable end");

  // Frequency, per socket.
  FreqSample f = readCurFreq("testdata/load-xeon-t0", four);
  CHECK(f.state == Reading::kOk && f.mhzBySocket.size() == 2 && f.mhzBySocket[1].size() == 2, "xeon freq sample");
  FreqWindow fw;
  fw.add(f);
  fw.add(readCurFreq("testdata/load-xeon-t1", four));
  FreqWindow::Summary fs = fw.summary();
  CHECK(fs.state == Reading::kOk && fs.samples == 2, "xeon freq window");
  CHECK(near(fs.minMHz[0], 2700) && near(fs.minMHz[1], 2000), "xeon socket mins %g %g", fs.minMHz[0], fs.minMHz[1]);
  CHECK(near(fs.medianMHz[0], 2750) && near(fs.medianMHz[1], 2450), "xeon socket medians %g %g", fs.medianMHz[0], fs.medianMHz[1]);
  std::map<int, double> mx;
  CHECK(readMaxFreqMHz("testdata/load-xeon-t0", four, &mx) && near(mx[0], 3800) && near(mx[1], 3800), "xeon max");
  CHECK(!readMaxFreqMHz("testdata/load-throttle-partial", {0, 7}, &mx), "max unreadable for a missing cpu");

  FreqWindow none;
  CHECK(none.summary().state == Reading::kUnreadable, "no sample taken is unreadable, not absent");
  FreqWindow absent;
  absent.add(FreqSample{});
  CHECK(absent.summary().state == Reading::kAbsent, "every sample absent");
  FreqWindow mixed;
  mixed.add(f);
  mixed.add(FreqSample{Reading::kUnreadable, {}});
  CHECK(mixed.summary().state == Reading::kUnreadable, "one unreadable sample spoils the window");
  CHECK(readCurFreq("testdata/xeon", four).state == Reading::kUnreadable, "no cpu directory");

  // Grace: ACPI thermal zones by type and the Grace power meters by label.
  double c = 0;
  CHECK(hottestThermalZoneC("testdata/load-grace", "acpitz", &c) && near(c, 52.5), "grace acpitz %g", c);
  CHECK(!hottestThermalZoneC("testdata/load-xeon-t0", "acpitz", &c), "no thermal zones");
  CHECK(!hottestCpuTempC("testdata/load-grace", &c), "grace has no k10temp/coretemp");
  double w = 0;
  CHECK(gracePowerW("testdata/load-grace", &w) && near(w, 490), "grace power %g (only the Grace Power Socket meters)", w);
  CHECK(!gracePowerW("testdata/load-grace-meter-unreadable", &w), "an unreadable meter drops the reading");
  CHECK(!gracePowerW("testdata/load-xeon-t0", &w), "no meter");
  FreqSample gf = readCurFreq("testdata/load-grace", four);
  CHECK(gf.state == Reading::kOk && near(gf.mhzBySocket[0][0], 3300), "grace cppc freq");

  // Machine checks: the path that says this kernel reports them at all.
  CHECK(!errorReportingPath("testdata/load-xeon-t0", false).empty(), "x86 machinecheck present");
  CHECK(errorReportingPath("testdata/load-xeon-t0", true).empty(), "no HEST on the xeon fixture");
  CHECK(!errorReportingPath("testdata/load-grace", true).empty(), "grace HEST present");
  CHECK(errorReportingPath("testdata/load-grace", false).empty(), "no machinecheck on grace");

  // Machine checks: a kmsg-format log through the same record parser Watch uses.
  std::ifstream in("testdata/kmsg-machine-checks.txt");
  std::stringstream ss;
  ss << in.rdbuf();
  MachineCheckTally tally;
  const std::string rest = burnin::kmsg::VisitKmsgChunk(ss.str(), [&](const burnin::kmsg::Record &r) { tally.observe(r.msg); });
  CHECK(rest.empty(), "trailing partial record");
  CHECK(tally.corrected == 4, "corrected %ld (events logged, bank record, GHES corrected, EDAC CE)", tally.corrected);
  CHECK(tally.uncorrected == 1, "uncorrected %ld (bank record with UC set)", tally.uncorrected);
  CHECK(tally.byClass["mce_uncorrected"] == 1 && tally.byClass["ghes_corrected"] == 1, "by class");

  if (failures) return 1;
  std::printf("ok\n");
  return 0;
}
