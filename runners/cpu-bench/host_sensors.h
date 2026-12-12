// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.
//
// host_sensors.h — the sysfs reading cpu-bench does for NUMA layout, package
// energy and CPU temperature (#674). Like cpu_topology.h it is free of any
// syscall except file reads, and every function takes a ROOT ("" in
// production, a fixture tree in tests), so runners/cpu-bench/host_sensors_test.cc
// can exercise EPYC, Xeon and "nothing readable" layouts without hardware.
//
// Rule for every reading here: unreadable is ABSENT, never zero. A caller
// reports n/a for an absent reading; a 0 W package or a 0 C die would pass any
// "not too hot" gate on a node nobody measured.
#ifndef GLIMMER_BURNIN_HOST_SENSORS_H
#define GLIMMER_BURNIN_HOST_SENSORS_H

#include <dirent.h>

#include <algorithm>
#include <fstream>
#include <sstream>
#include <string>
#include <vector>

#include "cpu_topology.h"

namespace cpubench {

inline std::string readSmall(const std::string &path) {
  std::ifstream f(path);
  if (!f) return "";
  std::stringstream ss;
  ss << f.rdbuf();
  std::string s = ss.str();
  while (!s.empty() && (s.back() == '\n' || s.back() == ' ')) s.pop_back();
  return s;
}

inline std::vector<std::string> listDir(const std::string &dir) {
  std::vector<std::string> out;
  if (DIR *d = opendir(dir.c_str())) {
    while (const dirent *e = readdir(d)) out.push_back(e->d_name);
    closedir(d);
  }
  std::sort(out.begin(), out.end());
  return out;
}

// parseUnsigned reads a plain decimal; false on anything else (including "").
inline bool parseUnsigned(const std::string &s, unsigned long long *out) {
  if (s.empty()) return false;
  unsigned long long v = 0;
  for (char c : s) {
    if (c < '0' || c > '9') return false;
    v = v * 10 + static_cast<unsigned>(c - '0');
  }
  *out = v;
  return true;
}

// ── NUMA ─────────────────────────────────────────────────────────────────────
struct NumaNode {
  int id;
  std::vector<int> cpus;  // already intersected with the allowed set
};

// numaNodes lists /sys/devices/system/node/node<N>/cpulist, keeping only CPUs
// in `allowed` and dropping nodes left with none (memory-only nodes, or a pod
// cpuset that excludes the node). An unreadable layout yields an empty list and
// the caller runs the flat all-core measurement alone.
inline std::vector<NumaNode> numaNodes(const std::string &root, const std::vector<int> &allowed) {
  std::vector<NumaNode> out;
  const std::string base = root + "/sys/devices/system/node";
  for (const std::string &name : listDir(base)) {
    unsigned long long id = 0;
    if (name.rfind("node", 0) != 0 || !parseUnsigned(name.substr(4), &id)) continue;
    std::vector<int> cpus;
    if (!parseCpuList(readSmall(base + "/" + name + "/cpulist"), &cpus)) continue;
    NumaNode n{static_cast<int>(id), {}};
    for (int c : cpus) {
      if (std::find(allowed.begin(), allowed.end(), c) != allowed.end()) n.cpus.push_back(c);
    }
    if (!n.cpus.empty()) out.push_back(n);
  }
  return out;
}

// spreadPct is (max-min)/max in percent: how far the slowest node trails the
// fastest. 0 for fewer than two values.
inline double spreadPct(const std::vector<double> &v) {
  if (v.size() < 2) return 0.0;
  const double lo = *std::min_element(v.begin(), v.end());
  const double hi = *std::max_element(v.begin(), v.end());
  return hi > 0 ? (hi - lo) / hi * 100.0 : 0.0;
}

// ── Energy ───────────────────────────────────────────────────────────────────
// One cumulative reading across every CPU package, in microjoules.
struct EnergyReading {
  bool ok = false;
  unsigned long long uj = 0;
  unsigned long long wrapUj = 0;  // counter range for wrap handling; 0 if unknown
  // present is true when a package energy counter EXISTS, readable or not.
  // ok=false with present=true is a counter this pod could not read (the usual
  // unprivileged case): the caller omits power, it does not print n/a.
  bool present = false;
};

// unreadableEnergy is a counter that exists and could not be read.
inline EnergyReading unreadableEnergy() {
  EnergyReading r;
  r.present = true;
  return r;
}

// readPackageEnergy sums the CPU-package energy counters it can read:
//   powercap  /sys/class/powercap/intel-rapl:<N>/energy_uj, name "package-*"
//             (Intel RAPL, and AMD Zen via the same driver on kernel >= 5.8)
//   hwmon     /sys/class/hwmon/hwmon*/energy*_input where name is
//             "amd_energy" and the label is "Esocket*" (not per-core Ecore*)
// Since the 2020 PLATYPUS mitigation energy_uj is root-only on most kernels;
// a pod that cannot read it gets ok=false (and present=true), not zero. If ANY
// expected counter is unreadable the whole reading is dropped: a partial sum
// would under-report package power and look healthy.
inline EnergyReading readPackageEnergy(const std::string &root) {
  EnergyReading r;
  bool any = false;
  const std::string pc = root + "/sys/class/powercap";
  for (const std::string &name : listDir(pc)) {
    if (name.rfind("intel-rapl:", 0) != 0) continue;
    if (name.find(':', 11) != std::string::npos) continue;  // sub-zones (core, dram) are inside the package
    if (readSmall(pc + "/" + name + "/name").rfind("package", 0) != 0) continue;
    unsigned long long uj = 0, range = 0;
    if (!parseUnsigned(readSmall(pc + "/" + name + "/energy_uj"), &uj)) return unreadableEnergy();
    parseUnsigned(readSmall(pc + "/" + name + "/max_energy_range_uj"), &range);
    r.uj += uj;
    r.wrapUj += range;
    any = true;
  }
  if (!any) {
    const std::string hw = root + "/sys/class/hwmon";
    for (const std::string &h : listDir(hw)) {
      if (h.rfind("hwmon", 0) != 0 || readSmall(hw + "/" + h + "/name") != "amd_energy") continue;
      for (const std::string &f : listDir(hw + "/" + h)) {
        if (f.rfind("energy", 0) != 0 || f.size() < 7 || f.compare(f.size() - 6, 6, "_input") != 0) continue;
        const std::string label = readSmall(hw + "/" + h + "/" + f.substr(0, f.size() - 6) + "_label");
        if (label.rfind("Esocket", 0) != 0) continue;
        unsigned long long uj = 0;
        if (!parseUnsigned(readSmall(hw + "/" + h + "/" + f), &uj)) return unreadableEnergy();
        r.uj += uj;  // amd_energy reports microjoules
        any = true;
      }
    }
  }
  r.ok = any;
  r.present = any;
  return r;
}

// energyDeltaUj is after - before, allowing ONE counter wrap when the range is
// known. Returns false when the delta cannot be trusted (a backwards counter
// with no range to wrap in).
inline bool energyDeltaUj(const EnergyReading &before, const EnergyReading &after, unsigned long long *out) {
  if (!before.ok || !after.ok) return false;
  if (after.uj >= before.uj) {
    *out = after.uj - before.uj;
    return true;
  }
  if (after.wrapUj == 0 || before.uj > after.wrapUj) return false;
  *out = after.wrapUj - before.uj + after.uj;
  return true;
}

// ── Temperature ──────────────────────────────────────────────────────────────
// hottestCpuTempC is the highest temp*_input, in degrees C, across hwmon
// devices NAMED k10temp (AMD) or coretemp (Intel). Matched by name, not by
// hwmon index, because the index changes with probe order. Returns false when
// no such device or no readable input exists. *unreadable, when given, is set
// true when such a device exists but one of its inputs (or all of them, or the
// device has none) could not be read: a peak over the readable rest could be
// lower than the truth, so the caller omits rather than reports it.
inline bool hottestCpuTempC(const std::string &root, double *out, bool *unreadable = nullptr) {
  const std::string hw = root + "/sys/class/hwmon";
  bool any = false;
  double best = 0;
  for (const std::string &h : listDir(hw)) {
    if (h.rfind("hwmon", 0) != 0) continue;
    const std::string name = readSmall(hw + "/" + h + "/name");
    if (name != "k10temp" && name != "coretemp") continue;
    bool inputs = false;
    for (const std::string &f : listDir(hw + "/" + h)) {
      if (f.rfind("temp", 0) != 0 || f.size() < 7 || f.compare(f.size() - 6, 6, "_input") != 0) continue;
      inputs = true;
      unsigned long long milli = 0;
      if (!parseUnsigned(readSmall(hw + "/" + h + "/" + f), &milli)) {  // negatives are not a reading
        if (unreadable != nullptr) *unreadable = true;
        continue;
      }
      const double c = static_cast<double>(milli) / 1000.0;
      if (!any || c > best) best = c;
      any = true;
    }
    if (!inputs && unreadable != nullptr) *unreadable = true;
  }
  if (any) *out = best;
  return any;
}

// selectIsa names the widest kernel the CPU can run among those this runner has.
inline const char *selectIsa(bool avx512f, bool avx2fma) {
  if (avx512f) return "avx512";
  if (avx2fma) return "avx2";
  return "baseline";
}

}  // namespace cpubench

#endif  // GLIMMER_BURNIN_HOST_SENSORS_H
