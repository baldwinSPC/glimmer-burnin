// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.
//
// load_sensors.h — what the host CPU does UNDER LOAD (#951): thermal-throttle
// counters, the clock it actually ran at, and the temperature and power
// sensors of a part with no k10temp, coretemp or RAPL (NVIDIA Grace). Like
// host_sensors.h it reads files only, and every function takes a ROOT ("" in
// production, a fixture tree in tests), so host_sensors_test.cc drives EPYC,
// Xeon and Grace layouts without hardware.
//
// Each reading is one of three things, and the caller prints them differently:
//   kOk          measured
//   kAbsent      this platform has no such interface at all, on EVERY CPU the
//                pod may use (thermal_throttle is Intel-only; AMD and Arm have
//                none). A positive claim: the caller prints n/a
//   kUnreadable  the interface is there but some part of it could not be read,
//                or a counter went backwards. The caller OMITS the metric, so a
//                gate on it fails closed: a partial sum would read as fewer
//                throttle events than happened
#ifndef GLIMMER_BURNIN_LOAD_SENSORS_H
#define GLIMMER_BURNIN_LOAD_SENSORS_H

#include <dirent.h>

#include <algorithm>
#include <map>
#include <set>
#include <string>
#include <vector>

#include "cpu_topology.h"
#include "host_sensors.h"

namespace cpubench {

enum class Reading { kOk, kAbsent, kUnreadable };

inline bool dirExists(const std::string &path) {
  DIR *d = opendir(path.c_str());
  if (d == nullptr) return false;
  closedir(d);
  return true;
}

inline std::string cpuDir(const std::string &root, int cpu) {
  return root + "/sys/devices/system/cpu/cpu" + std::to_string(cpu);
}

// packageOf is the CPU's socket (topology/physical_package_id), or -1.
inline int packageOf(const std::string &root, int cpu) {
  unsigned long long id = 0;
  if (!parseUnsigned(readSmall(cpuDir(root, cpu) + "/topology/physical_package_id"), &id)) return -1;
  return static_cast<int>(id);
}

// ── Thermal throttle ─────────────────────────────────────────────────────────
// /sys/devices/system/cpu/cpu<N>/thermal_throttle/{core,package}_throttle_count
// (x86 therm_throt, Intel). core_throttle_count is per CPU; package_throttle_count
// is the same counter seen from every CPU of a package, so it is read once per
// physical_package_id.
struct ThrottleCounts {
  Reading state = Reading::kAbsent;
  unsigned long long core = 0;
  unsigned long long package = 0;
};

inline ThrottleCounts readThrottle(const std::string &root, const std::vector<int> &cpus) {
  ThrottleCounts r;
  size_t with = 0;
  std::set<int> seenPackage;
  const ThrottleCounts unreadable{Reading::kUnreadable, 0, 0};
  for (int c : cpus) {
    if (!dirExists(cpuDir(root, c))) return unreadable;  // could not look at this CPU at all
    const std::string dir = cpuDir(root, c) + "/thermal_throttle";
    if (!dirExists(dir)) continue;
    ++with;
    unsigned long long v = 0;
    if (!parseUnsigned(readSmall(dir + "/core_throttle_count"), &v)) return unreadable;
    r.core += v;
    const int pkg = packageOf(root, c);
    if (pkg < 0) return unreadable;
    if (seenPackage.insert(pkg).second) {
      if (!parseUnsigned(readSmall(dir + "/package_throttle_count"), &v)) return unreadable;
      r.package += v;
    }
  }
  if (cpus.empty()) return unreadable;
  if (with == 0) return ThrottleCounts{};               // no CPU has the interface: absent
  if (with != cpus.size()) return unreadable;           // some do, some do not: cannot sum them
  r.state = Reading::kOk;
  return r;
}

// throttleDelta is after - before. kAbsent only when both readings are; a
// counter that went backwards (a CPU hot-unplugged and back) is kUnreadable.
inline Reading throttleDelta(const ThrottleCounts &before, const ThrottleCounts &after, unsigned long long *core,
                             unsigned long long *package) {
  if (before.state == Reading::kAbsent && after.state == Reading::kAbsent) return Reading::kAbsent;
  if (before.state != Reading::kOk || after.state != Reading::kOk) return Reading::kUnreadable;
  if (after.core < before.core || after.package < before.package) return Reading::kUnreadable;
  *core = after.core - before.core;
  *package = after.package - before.package;
  return Reading::kOk;
}

// ── Frequency ────────────────────────────────────────────────────────────────
// scaling_cur_freq (kHz) of each loaded CPU, grouped by socket. 0 is not a
// reading: some drivers report it for a CPU they cannot see.
struct FreqSample {
  Reading state = Reading::kAbsent;
  std::map<int, std::vector<double>> mhzBySocket;
};

inline FreqSample readCurFreq(const std::string &root, const std::vector<int> &cpus) {
  FreqSample s;
  size_t with = 0;
  for (int c : cpus) {
    if (!dirExists(cpuDir(root, c))) return FreqSample{Reading::kUnreadable, {}};
    const std::string dir = cpuDir(root, c) + "/cpufreq";
    if (!dirExists(dir)) continue;
    ++with;
    unsigned long long khz = 0;
    const int pkg = packageOf(root, c);
    if (!parseUnsigned(readSmall(dir + "/scaling_cur_freq"), &khz) || khz == 0 || pkg < 0) {
      return FreqSample{Reading::kUnreadable, {}};
    }
    s.mhzBySocket[pkg].push_back(static_cast<double>(khz) / 1000.0);
  }
  if (cpus.empty()) return FreqSample{Reading::kUnreadable, {}};
  if (with == 0) return FreqSample{};
  if (with != cpus.size()) return FreqSample{Reading::kUnreadable, {}};
  s.state = Reading::kOk;
  return s;
}

// readMaxFreqMHz is the highest cpuinfo_max_freq per socket: the hardware's
// own ceiling (with turbo, where the driver reports it), not a policy limit.
// False if any CPU's value is unreadable.
inline bool readMaxFreqMHz(const std::string &root, const std::vector<int> &cpus, std::map<int, double> *out) {
  std::map<int, double> m;
  for (int c : cpus) {
    unsigned long long khz = 0;
    const int pkg = packageOf(root, c);
    if (pkg < 0 || !parseUnsigned(readSmall(cpuDir(root, c) + "/cpufreq/cpuinfo_max_freq"), &khz) || khz == 0) {
      return false;
    }
    m[pkg] = std::max(m[pkg], static_cast<double>(khz) / 1000.0);
  }
  if (m.empty()) return false;
  *out = m;
  return true;
}

// FreqWindow folds one-a-second samples. Per socket: the lowest single core
// seen in any sample, and the median over samples of each sample's median.
class FreqWindow {
 public:
  void add(const FreqSample &s) {
    if (s.state == Reading::kUnreadable) bad_ = true;
    if (s.state == Reading::kAbsent) absent_ = true;
    if (s.state != Reading::kOk) return;
    for (const auto &kv : s.mhzBySocket) {
      if (kv.second.empty()) continue;
      const double lo = *std::min_element(kv.second.begin(), kv.second.end());
      auto it = min_.find(kv.first);
      if (it == min_.end() || lo < it->second) min_[kv.first] = lo;
      medians_[kv.first].push_back(median(kv.second));
    }
    ++samples_;
  }

  struct Summary {
    Reading state = Reading::kUnreadable;
    std::map<int, double> minMHz, medianMHz;
    size_t samples = 0;
  };

  // A window with no sample at all could not look (kUnreadable), unless every
  // attempt found the interface absent. Mixed absent and present is unreadable.
  Summary summary() const {
    Summary out;
    out.samples = samples_;
    if (bad_ || (absent_ && samples_ > 0)) return out;
    if (samples_ == 0) {
      if (absent_) out.state = Reading::kAbsent;
      return out;
    }
    out.state = Reading::kOk;
    out.minMHz = min_;
    for (const auto &kv : medians_) out.medianMHz[kv.first] = median(kv.second);
    return out;
  }

 private:
  bool bad_ = false, absent_ = false;
  size_t samples_ = 0;
  std::map<int, double> min_;
  std::map<int, std::vector<double>> medians_;
};

// ── Temperature and power without k10temp, coretemp or RAPL (Grace) ─────────
// NVIDIA Grace has none of the x86 sensor drivers. What it exposes through ACPI
// is read here; NOT YET VERIFIED ON GRACE HARDWARE, and the names are matched
// exactly so an unknown platform reads as absent rather than as a wrong sensor:
//   temperature  /sys/class/thermal/thermal_zone*/ whose type is "acpitz"
//                (the ACPI thermal zones the platform firmware defines)
//   power        acpi_power_meter hwmon devices, power1_average in
//                microwatts, whose power1_oem_info names the Grace chip:
//                "Grace Power Socket <N>" (one per socket; the chip including
//                its LPDDR, as opposed to "Module Power", "CPU Power" or
//                "SysIO Power"). power1_average is the attribute both the
//                kernel's acpi_power_meter page
//                (https://docs.kernel.org/hwmon/acpi_power_meter.html) and
//                NVIDIA's Grace tuning guide
//                (https://docs.nvidia.com/grace-perf-tuning-guide/power-thermals.html:
//                microwatts, averaged over 50 ms by default) name; the driver
//                exposes no power1_input. power1_input is still read as a
//                fallback for a meter driver that has one.
// The caller uses these on aarch64 only: on an x86 board an acpitz zone is
// usually a motherboard sensor, not the CPU.

// hottestThermalZoneC is the highest temp (millidegrees) across thermal zones
// of the given type. False when there is none. *unreadable, when given, is set
// true when a zone of that type exists and its temp cannot be read.
inline bool hottestThermalZoneC(const std::string &root, const std::string &type, double *out,
                                bool *unreadable = nullptr) {
  const std::string tz = root + "/sys/class/thermal";
  bool any = false;
  double best = 0;
  for (const std::string &z : listDir(tz)) {
    if (z.rfind("thermal_zone", 0) != 0 || readSmall(tz + "/" + z + "/type") != type) continue;
    unsigned long long milli = 0;
    if (!parseUnsigned(readSmall(tz + "/" + z + "/temp"), &milli)) {
      if (unreadable != nullptr) *unreadable = true;
      continue;
    }
    const double c = static_cast<double>(milli) / 1000.0;
    if (!any || c > best) best = c;
    any = true;
  }
  if (any) *out = best;
  return any;
}

// gracePowerW sums the "Grace Power Socket" meters. The attributes live on the
// ACPI device (hwmonN/device/) with the acpi_power_meter driver; hwmonN/ itself
// is read as well. Any matching meter unreadable drops the whole reading, as a
// partial sum would under-report; *unreadable, when given, is then set true.
inline bool gracePowerW(const std::string &root, double *out, bool *unreadable = nullptr) {
  const std::string hw = root + "/sys/class/hwmon";
  bool any = false;
  double w = 0;
  for (const std::string &h : listDir(hw)) {
    if (h.rfind("hwmon", 0) != 0) continue;
    for (const std::string &base : {hw + "/" + h + "/device", hw + "/" + h}) {
      if (readSmall(base + "/power1_oem_info").rfind("Grace Power Socket", 0) != 0) continue;
      unsigned long long uw = 0;
      const bool hasAverage = static_cast<bool>(std::ifstream(base + "/power1_average"));
      if (!parseUnsigned(readSmall(base + (hasAverage ? "/power1_average" : "/power1_input")), &uw)) {
        if (unreadable != nullptr) *unreadable = true;
        return false;
      }
      w += static_cast<double>(uw) / 1e6;
      any = true;
      break;
    }
  }
  if (any) *out = w;
  return any;
}

// ── One sample, three states ─────────────────────────────────────────────────
// cpuTempC is the hottest CPU sensor in one sample: k10temp or coretemp, else
// on arm64 the acpitz zones. kAbsent only when NONE of those exists (an x86
// host has no Grace sensors to look for, so it never falls through to acpitz);
// one that exists and cannot be read is kUnreadable, never a fall-through to
// a different source.
inline Reading cpuTempC(const std::string &root, bool aarch64, double *out, const char **source) {
  bool bad = false;
  const bool hw = hottestCpuTempC(root, out, &bad);
  if (bad) return Reading::kUnreadable;
  if (hw) {
    *source = "hwmon";
    return Reading::kOk;
  }
  if (!aarch64) return Reading::kAbsent;
  const bool tz = hottestThermalZoneC(root, "acpitz", out, &bad);
  if (bad) return Reading::kUnreadable;
  if (!tz) return Reading::kAbsent;
  *source = "acpitz";
  return Reading::kOk;
}

// gracePower is gracePowerW as a Reading: kAbsent where no Grace Power Socket
// meter exists (every x86 host), kUnreadable where one exists and cannot be read.
inline Reading gracePower(const std::string &root, double *out) {
  bool bad = false;
  if (gracePowerW(root, out, &bad)) return Reading::kOk;
  return bad ? Reading::kUnreadable : Reading::kAbsent;
}

// SampledSeries folds once-a-second Readings of one quantity into a peak and a
// mean. The window is kOk only when EVERY sample was; kAbsent only when every
// sample was absent; anything else (one unreadable sample, a sensor that came
// and went, no sample at all) is kUnreadable, so the caller omits it.
class SampledSeries {
 public:
  void add(Reading r, double v) {
    ++samples_;
    if (r == Reading::kOk) {
      ++ok_;
      sum_ += v;
      if (ok_ == 1 || v > peak_) peak_ = v;
    } else if (r == Reading::kAbsent) {
      ++absent_;
    }
  }
  Reading state() const {
    if (samples_ == 0) return Reading::kUnreadable;
    if (ok_ == samples_) return Reading::kOk;
    if (absent_ == samples_) return Reading::kAbsent;
    return Reading::kUnreadable;
  }
  double peak() const { return peak_; }
  double mean() const { return ok_ > 0 ? sum_ / static_cast<double>(ok_) : 0; }

 private:
  size_t samples_ = 0, ok_ = 0, absent_ = 0;
  double sum_ = 0, peak_ = 0;
};

}  // namespace cpubench

#endif  // GLIMMER_BURNIN_LOAD_SENSORS_H
