// spec_check_test.cc — unit tests for spec_check.h.
//
// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.
//
// Plain C++17, no framework, no CUDA, no hardware — compiled and run by
// runners/cxxtests_test.go with:
//
//   c++ -std=c++17 -O1 -Wall -Wextra -o spec_check_test spec_check_test.cc
//
// The table here is the test's own, not the generated one: the shipped catalog
// has few clock values yet, and the rules must be exercised with all three.

#include "spec_check.h"

#include <cstdio>
#include <cstdlib>
#include <filesystem>
#include <fstream>

namespace fs = std::filesystem;
using namespace speccheck;

namespace {

int failures = 0;

#define CHECK(cond)                                                      \
  do {                                                                   \
    if (!(cond)) {                                                       \
      std::fprintf(stderr, "FAIL %s:%d: %s\n", __FILE__, __LINE__, #cond); \
      ++failures;                                                        \
    }                                                                    \
  } while (0)

const hwcatalog::Spec kTable[] = {
    {0x10de, 0x1111, "Full Part", 600, 2000, 3000},
    {0x10de, 0x2222, "Power Only", 350, 0, 0},
    {0, 0, "", 0, 0, 0},
};

Inputs healthy(unsigned device) {
  Inputs in;
  in.haveIds = true;
  in.vendor = 0x10de;
  in.device = device;
  in.haveEnforcedW = true;
  in.enforcedW = 600;
  in.haveRatedSm = true;
  in.ratedSmMHz = 2000;
  in.haveRatedMem = true;
  in.ratedMemMHz = 3000;
  return in;
}

void testHealthyPartMatches() {
  const Result r = check(healthy(0x1111), kTable, 95.0);
  CHECK(!r.mismatch);
  CHECK(r.power.state == State::Measured && r.power.pct == 100.0);
  CHECK(r.sm.state == State::Measured && r.mem.state == State::Measured);
}

void testCappedPowerIsAMismatch() {
  Inputs in = healthy(0x1111);
  in.enforcedW = 300; // a 600 W card capped at 300 W: the issue's own example
  const Result r = check(in, kTable, 95.0);
  CHECK(r.mismatch);
  CHECK(r.power.pct == 50.0);
  CHECK(r.reason.find("enforced power limit 300 W is 50.0%") != std::string::npos);
  CHECK(r.reason.find("Full Part") != std::string::npos);
}

void testLowClocksAreAMismatchAndHighOnesAreNot() {
  Inputs in = healthy(0x1111);
  in.ratedMemMHz = 2400; // 80% of catalogued
  Result r = check(in, kTable, 95.0);
  CHECK(r.mismatch && r.mem.pct == 80.0);
  CHECK(r.reason.find("max memory clock") != std::string::npos);

  in = healthy(0x1111);
  in.ratedSmMHz = 2400;
  in.enforcedW = 700;
  r = check(in, kTable, 95.0);
  CHECK(!r.mismatch); // newer revision, not a fault
  CHECK(r.sm.pct > 100.0);
}

void testSeveralMismatchesAreAllNamed() {
  Inputs in = healthy(0x1111);
  in.enforcedW = 300;
  in.ratedSmMHz = 1000;
  const Result r = check(in, kTable, 95.0);
  CHECK(r.reason.find("enforced power limit") != std::string::npos);
  CHECK(r.reason.find("; max SM clock") != std::string::npos);
}

void testUnknownCatalogValuesAreNotApplicableNeverJudged() {
  Inputs in = healthy(0x2222);
  in.enforcedW = 100; // would fail if there were a default to compare against
  in.ratedSmMHz = 1;
  Result r = check(in, kTable, 95.0);
  CHECK(r.power.state == State::Measured && r.mismatch); // 100/350: the one known value
  CHECK(r.sm.state == State::NotApplicable);
  CHECK(r.mem.state == State::NotApplicable);
  CHECK(r.reason.find("SM clock") == std::string::npos);

  r = check(healthy(0x9999), kTable, 95.0); // a part the catalog has never heard of
  CHECK(!r.mismatch);
  CHECK(r.power.state == State::NotApplicable && r.sm.state == State::NotApplicable &&
        r.mem.state == State::NotApplicable);
}

void testUnreadableIsOmittedNotNotApplicable() {
  Inputs in = healthy(0x1111);
  in.haveIds = false; // sysfs unreadable: we could not look
  Result r = check(in, kTable, 95.0);
  CHECK(r.power.state == State::Omitted && r.sm.state == State::Omitted && !r.mismatch);

  in = healthy(0x1111);
  in.haveRatedMem = false; // catalogue knows it, driver did not answer
  r = check(in, kTable, 95.0);
  CHECK(r.mem.state == State::Omitted);
  CHECK(r.power.state == State::Measured);
}

void testFloorOfZeroReportsButNeverFails() {
  Inputs in = healthy(0x1111);
  in.enforcedW = 300;
  const Result r = check(in, kTable, 0.0);
  CHECK(!r.mismatch && r.power.pct == 50.0);
}

void testDriverDefaultsNeedNoCatalogEntry() {
  Inputs in = healthy(0x9999); // a part the catalog has never heard of
  in.haveDefaultW = true;
  in.defaultW = 600;
  in.enforcedW = 300; // an operator-lowered cap
  Result r = check(in, kTable, 95.0);
  CHECK(r.power.state == State::NotApplicable);
  CHECK(r.driverPower.state == State::Measured && r.driverPower.pct == 50.0);
  CHECK(r.mismatch);
  CHECK(r.reason.find("driver's own default") != std::string::npos);

  in.expectedPowerW = 300; // the operator meant it
  r = check(in, kTable, 95.0);
  CHECK(!r.mismatch);
  CHECK(r.driverPower.pct == 50.0); // still reported against the default
  in.enforcedW = 200; // lower than even the expected limit
  r = check(in, kTable, 95.0);
  CHECK(r.mismatch && r.reason.find("CLOCKPROBE_EXPECT_POWER_LIMIT_W") != std::string::npos);
}

void testOneReasonPerPowerFact() {
  Inputs in = healthy(0x1111);
  in.enforcedW = 300;
  in.haveDefaultW = true;
  in.defaultW = 600;
  const Result r = check(in, kTable, 95.0);
  CHECK(r.mismatch);
  CHECK(r.reason.find("; ") == std::string::npos); // catalogue and driver agree: said once
}

void testApplicationsClocksAgainstTheirDefaults() {
  Inputs in = healthy(0x9999);
  in.haveAppSm = in.haveDefaultAppSm = true;
  in.appSmMHz = 1000;
  in.defaultAppSmMHz = 1980;
  in.haveAppMem = true; // default unreadable: omitted, not judged
  in.appMemMHz = 1;
  Result r = check(in, kTable, 95.0);
  CHECK(r.mismatch && r.reason.find("applications SM clock 1000 MHz") != std::string::npos);
  CHECK(r.appMem.state == State::Omitted);

  in.appSmMHz = 1980;
  r = check(in, kTable, 95.0);
  CHECK(!r.mismatch && r.appSm.pct == 100.0);
}

void testSysfsAddressAndIds() {
  CHECK(sysfsAddress("00000000:A1:00.0") == "0000:a1:00.0");
  CHECK(sysfsAddress("0000:01:00.0") == "0000:01:00.0");

  const fs::path root = fs::temp_directory_path() / ("spec_check_test_" + std::to_string(std::rand()));
  fs::create_directories(root / "0000:01:00.0");
  { std::ofstream(root / "0000:01:00.0" / "vendor") << "0x10de\n"; }
  { std::ofstream(root / "0000:01:00.0" / "device") << "0x2331\n"; }
  unsigned v = 0, d = 0;
  CHECK(readPciIds("00000000:01:00.0", root.string(), &v, &d));
  CHECK(v == 0x10de && d == 0x2331);
  CHECK(!readPciIds("00000000:02:00.0", root.string(), &v, &d)); // no such device
  CHECK(!readPciIds("", root.string(), &v, &d));
  v = d = 0;
  CHECK(readPciIdsAtDir((root / "0000:01:00.0").string(), &v, &d) && v == 0x10de && d == 0x2331);
  CHECK(!readPciIdsAtDir((root / "nope").string(), &v, &d));
  fs::remove_all(root);
}

void testGeneratedTableIsTerminated() {
  CHECK(findSpec(hwcatalog::kSpecs, 0x10de, 0x2331) != nullptr);
  CHECK(findSpec(hwcatalog::kSpecs, 0x10de, 0xffff) == nullptr);
}

} // namespace

int main() {
  testHealthyPartMatches();
  testCappedPowerIsAMismatch();
  testLowClocksAreAMismatchAndHighOnesAreNot();
  testSeveralMismatchesAreAllNamed();
  testUnknownCatalogValuesAreNotApplicableNeverJudged();
  testUnreadableIsOmittedNotNotApplicable();
  testFloorOfZeroReportsButNeverFails();
  testDriverDefaultsNeedNoCatalogEntry();
  testOneReasonPerPowerFact();
  testApplicationsClocksAgainstTheirDefaults();
  testSysfsAddressAndIds();
  testGeneratedTableIsTerminated();
  if (failures != 0) {
    std::fprintf(stderr, "%d failure(s)\n", failures);
    return 1;
  }
  std::puts("ok");
  return 0;
}
