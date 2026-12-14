// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.
//
// Unit tests for load_sensors.h and machine_check.h against fixture sysfs trees
// and a captured-format kernel log in testdata/, compiled and run by
// runners/cxxtests_test.go (working directory: this one).
#include "load_sensors.h"

#include <cstdio>
#include <fstream>
#include <set>
#include <sstream>
#include <string>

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
  // Socket 0 is read from power1_average, the attribute acpi_power_meter has;
  // socket 1 keeps only power1_input, the fallback.
  CHECK(gracePowerW("testdata/load-grace", &w) && near(w, 490), "grace power %g (only the Grace Power Socket meters)", w);
  CHECK(!gracePowerW("testdata/load-grace-meter-unreadable", &w), "an unreadable meter drops the reading");
  CHECK(!gracePowerW("testdata/load-xeon-t0", &w), "no meter");

  // The same sensors as one sample's Reading. n/a (kAbsent) only where none
  // exists: an x86 host never looks for Grace sensors, so the Grace tree read
  // as x86 is absent; a sensor that exists and cannot be read is unreadable,
  // never a fall-through to another source or a peak over the readable rest.
  const char *src = "none";
  CHECK(cpuTempC("testdata/load-grace", true, &c, &src) == Reading::kOk && near(c, 52.5) && std::string(src) == "acpitz",
        "grace temp %g from %s", c, src);
  src = "none";
  CHECK(cpuTempC("testdata/load-grace", false, &c, &src) == Reading::kAbsent && std::string(src) == "none",
        "x86 host: acpitz is not a CPU sensor, n/a");
  CHECK(cpuTempC("testdata/xeon", false, &c, &src) == Reading::kOk && near(c, 55) && std::string(src) == "hwmon", "coretemp");
  CHECK(cpuTempC("testdata/xeon", true, &c, &src) == Reading::kOk && std::string(src) == "hwmon", "hwmon wins on arm64 too");
  CHECK(cpuTempC("testdata/load-coretemp-unreadable", false, &c, &src) == Reading::kUnreadable,
        "one unreadable coretemp input spoils the sample");
  CHECK(cpuTempC("testdata/load-acpitz-unreadable", true, &c, &src) == Reading::kUnreadable, "one unreadable acpitz zone");
  CHECK(cpuTempC("testdata/load-epyc", false, &c, &src) == Reading::kAbsent, "no sensor at all");
  CHECK(gracePower("testdata/load-grace", &w) == Reading::kOk && near(w, 490), "grace power reading");
  CHECK(gracePower("testdata/load-grace-meter-unreadable", &w) == Reading::kUnreadable, "grace meter unreadable");
  CHECK(gracePower("testdata/load-xeon-t0", &w) == Reading::kAbsent, "x86 host: no Grace meter, n/a");

  // A window of samples: ok only if every sample was, absent only if every
  // sample was, otherwise omitted.
  SampledSeries win;
  CHECK(win.state() == Reading::kUnreadable, "no sample is not a reading");
  win.add(Reading::kOk, 50);
  win.add(Reading::kOk, 70);
  CHECK(win.state() == Reading::kOk && near(win.peak(), 70) && near(win.mean(), 60), "peak %g mean %g", win.peak(), win.mean());
  win.add(Reading::kUnreadable, 0);
  CHECK(win.state() == Reading::kUnreadable, "one unreadable sample");
  SampledSeries came;
  came.add(Reading::kOk, 50);
  came.add(Reading::kAbsent, 0);
  CHECK(came.state() == Reading::kUnreadable, "a sensor that came and went");
  SampledSeries gone;
  gone.add(Reading::kAbsent, 0);
  gone.add(Reading::kAbsent, 0);
  CHECK(gone.state() == Reading::kAbsent, "never there");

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
  tally.root = "testdata/load-xeon-t0";  // cpu0,1 on socket 0; cpu2,3 on socket 1
  const std::string rest = burnin::kmsg::VisitKmsgChunk(ss.str(), [&](const burnin::kmsg::Record &r) { tally.observe(r.msg); });
  CHECK(rest.empty(), "trailing partial record");
  CHECK(tally.corrected == 4, "corrected %ld (events logged, bank record, GHES corrected, EDAC CE)", tally.corrected);
  CHECK(tally.uncorrected == 1, "uncorrected %ld (bank record with UC set)", tally.uncorrected);
  CHECK(tally.byClass["mce_uncorrected"] == 1 && tally.byClass["ghes_corrected"] == 1, "by class");
  // Per socket: only bank records name a CPU. CPU 3 is on socket 1; CPU 7 has
  // no topology in the fixture, so its record is unattributed, as are events
  // logged, GHES and EDAC.
  CHECK(tally.correctedBySocket.size() == 1 && tally.correctedBySocket[1] == 1, "socket 1 corrected");
  CHECK(tally.uncorrectedBySocket.empty(), "the uncorrected record's CPU has no package id");
  CHECK(tally.unattributed == 4, "unattributed %ld", tally.unattributed);
  std::set<int> sk = tally.sockets({0, 1});
  CHECK(sk.size() == 2 && sk.count(0) == 1, "a clean socket the pod is on is still listed");
  CHECK(machineCheckSocket("testdata/load-xeon-t0", "mce: [Hardware Error]: CPU 0: Machine Check Exception: 5 Bank 4: 9000000000000000") == 0,
        "exception record on cpu0");
  CHECK(machineCheckSocket("testdata/load-xeon-t0", "mce: [Hardware Error]: CPU 99999999: Machine Check: 0 Bank 4: 9000000000000000") == -1,
        "an absurd cpu number");
  double rate = 0;
  CHECK(correctedPerHour(2, 60, &rate) && near(rate, 120), "two lines in a minute is 120/h, got %g", rate);
  CHECK(!correctedPerHour(2, 0.5, &rate), "a sub-second window is not scaled");

  if (failures) return 1;
  std::printf("ok\n");
  return 0;
}
