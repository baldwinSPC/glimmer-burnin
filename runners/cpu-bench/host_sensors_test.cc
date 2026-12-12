// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.
//
// Unit tests for host_sensors.h against fixture sysfs trees in testdata/,
// compiled and run by runners/cxxtests_test.go (working directory: this one).
#include "host_sensors.h"

#include <cstdio>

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

int main() {
  using namespace cpubench;
  std::vector<int> all = {0, 1, 2, 3, 4, 5, 6, 7};

  // NUMA: two nodes, intersected with the pod's cpuset.
  auto n = numaNodes("testdata/epyc2s", all);
  CHECK(n.size() == 2 && n[0].id == 0 && n[1].id == 1 && n[1].cpus.size() == 4, "epyc nodes");
  n = numaNodes("testdata/epyc2s", {2, 3});
  CHECK(n.size() == 1 && n[0].id == 0 && n[0].cpus.size() == 2, "cpuset excludes node1");
  n = numaNodes("testdata/xeon", all);
  CHECK(n.size() == 1 && n[0].cpus.size() == 4, "memory-only node dropped");
  CHECK(numaNodes("testdata/nonexistent", all).empty(), "missing tree");

  CHECK(spreadPct({100, 80}) > 19.99 && spreadPct({100, 80}) < 20.01, "spread");
  CHECK(spreadPct({5}) == 0.0, "single node has no spread");

  // Energy: package zones only, sub-zones ignored.
  EnergyReading e = readPackageEnergy("testdata/epyc2s");
  CHECK(e.ok && e.uj == 3000000ULL, "rapl sum %llu", e.uj);
  e = readPackageEnergy("testdata/amd-energy");
  CHECK(e.ok && e.uj == 7000000ULL, "amd_energy socket only, got %llu", e.uj);
  CHECK(!readPackageEnergy("testdata/rapl-unreadable").ok, "unreadable must be absent, not 0");
  CHECK(readPackageEnergy("testdata/rapl-unreadable").present, "an unreadable counter is still present: omitted, not n/a");
  CHECK(!readPackageEnergy("testdata/xeon").ok && !readPackageEnergy("testdata/xeon").present, "no energy source");
  CHECK(e.present, "a readable counter is present");

  unsigned long long d = 0;
  EnergyReading a{true, 100, 1000}, b{true, 400, 1000};
  CHECK(energyDeltaUj(a, b, &d) && d == 300, "plain delta");
  CHECK(energyDeltaUj(b, EnergyReading{true, 50, 1000}, &d) && d == 650, "wrapped delta");
  CHECK(!energyDeltaUj(b, EnergyReading{true, 50, 0}, &d), "backwards without range");
  CHECK(!energyDeltaUj(EnergyReading{}, b, &d), "absent reading");

  // Temperature: by hwmon NAME; the nvme device at 99C must not win.
  double c = 0;
  CHECK(hottestCpuTempC("testdata/epyc2s", &c) && c > 72.49 && c < 72.51, "k10temp peak %g", c);
  CHECK(hottestCpuTempC("testdata/xeon", &c) && c > 54.99 && c < 55.01, "coretemp");
  CHECK(!hottestCpuTempC("testdata/amd-energy", &c), "no cpu temp device");
  bool bad = false;
  CHECK(hottestCpuTempC("testdata/load-coretemp-unreadable", &c, &bad) && bad, "readable input, but one unreadable");
  bad = false;
  CHECK(hottestCpuTempC("testdata/xeon", &c, &bad) && !bad, "all inputs readable");

  CHECK(std::string(selectIsa(true, true)) == "avx512", "isa avx512");
  CHECK(std::string(selectIsa(false, true)) == "avx2", "isa avx2");
  CHECK(std::string(selectIsa(false, false)) == "baseline", "isa baseline");

  if (failures) return 1;
  std::printf("ok\n");
  return 0;
}
