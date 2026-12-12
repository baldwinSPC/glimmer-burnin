// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.
//
// machine_check.h — host machine checks during cpu-bench's load window (#951).
//
// The kernel log is read through kmsg/kmsg_watch.h, the soak family's Watch
// (byte-identical copy, positioned at the tail when the window opens, so
// nothing from before the window counts). Lines are classified by the rows of
// pkg/kernsig.MachineChecks, generated into kmsg/machine_check_table.h: a
// corrected row (kWarn) or an uncorrected one (kFatal).
//
// When the count is trustworthy, and when it is omitted instead:
//   - /dev/kmsg must be readable (a hostPaths mount, and the privileges
//     kmsg_watch.h's Why() lists). Without it nothing was read, so nothing is
//     printed: a gate on cpuMceUncorrected then fails closed.
//   - the platform's error-reporting path must exist, or a quiet log proves
//     nothing: on x86, /sys/devices/system/machinecheck (absent when the kernel
//     runs with mce=off); on arm64, an ACPI HEST table, which is how GHES
//     reports hardware errors there.
//   - the drain must not have dropped records (ring-buffer overrun).
//
// Per socket: an x86 bank record names its logical CPU (kernsig.MachineCheckCPU),
// and that CPU's topology/physical_package_id is its socket. Every other line
// (events logged, GHES, EDAC, memory_failure), and a bank record whose CPU has
// no readable package id, is counted in the node totals and as unattributed,
// never guessed onto a socket.
#ifndef GLIMMER_BURNIN_MACHINE_CHECK_H
#define GLIMMER_BURNIN_MACHINE_CHECK_H

#include <sys/stat.h>

#include <map>
#include <regex>
#include <set>
#include <string>
#include <vector>

#include "kmsg/machine_check_table.h"
#include "load_sensors.h"

namespace cpubench {

// classifyMachineCheck returns the matching row, first match winning, or null.
inline const burnin::kmsg::kernsig::MachineCheckRow *classifyMachineCheck(const std::string &line) {
  using burnin::kmsg::kernsig::machineCheckRows;
  static const std::vector<std::regex> res = [] {
    std::vector<std::regex> v;
    for (const auto &row : machineCheckRows()) v.emplace_back(row.pattern, std::regex::ECMAScript);
    return v;
  }();
  const auto &rows = machineCheckRows();
  for (size_t i = 0; i < rows.size(); ++i) {
    if (rows[i].requires_[0] != '\0' && line.find(rows[i].requires_) == std::string::npos) continue;
    if (std::regex_search(line, res[i])) return &rows[i];
  }
  return nullptr;
}

// machineCheckSocket is the socket an x86 bank record's CPU is on, or -1 for a
// line that names no CPU or a CPU whose package id cannot be read.
inline int machineCheckSocket(const std::string &root, const std::string &line) {
  static const std::regex cpuRe(burnin::kmsg::kernsig::kMachineCheckCpuPattern, std::regex::ECMAScript);
  std::smatch m;
  if (!std::regex_search(line, m, cpuRe)) return -1;
  const std::string digits = m[1].str();
  if (digits.size() > 6) return -1;
  return packageOf(root, std::stoi(digits));
}

// MachineCheckTally counts lines by severity, by class and by socket. root is
// the sysfs root socket attribution reads ("" in production).
struct MachineCheckTally {
  std::string root;
  long corrected = 0;
  long uncorrected = 0;
  long unattributed = 0;
  std::map<std::string, long> byClass;
  std::map<int, long> correctedBySocket;
  std::map<int, long> uncorrectedBySocket;

  void observe(const std::string &line) {
    const auto *row = classifyMachineCheck(line);
    if (row == nullptr) return;
    const bool fatal = row->severity == burnin::kmsg::kernsig::kFatal;
    if (fatal) ++uncorrected;
    else ++corrected;
    ++byClass[row->cls];
    const int socket = machineCheckSocket(root, line);
    if (socket < 0) {
      ++unattributed;
      return;
    }
    ++(fatal ? uncorrectedBySocket : correctedBySocket)[socket];
  }

  // sockets is every socket with a count, plus the given ones (the sockets the
  // pod's CPUs are on), so a clean socket prints 0 rather than nothing.
  std::set<int> sockets(const std::set<int> &known) const {
    std::set<int> out = known;
    for (const auto &kv : correctedBySocket) out.insert(kv.first);
    for (const auto &kv : uncorrectedBySocket) out.insert(kv.first);
    return out;
  }
};

// correctedPerHour scales a corrected count to a rate over a window of wall
// seconds; false for a window too short to scale (under one second).
inline bool correctedPerHour(long corrected, double wallSeconds, double *out) {
  if (wallSeconds < 1.0) return false;
  *out = static_cast<double>(corrected) * 3600.0 / wallSeconds;
  return true;
}

// errorReportingPath names the path whose existence says this kernel reports
// machine checks at all, or "" when there is none. aarch64 is a parameter so
// the test can ask both questions on one machine.
inline std::string errorReportingPath(const std::string &root, bool aarch64) {
  const std::string p = aarch64 ? root + "/sys/firmware/acpi/tables/HEST" : root + "/sys/devices/system/machinecheck";
  struct stat st;
  return stat(p.c_str(), &st) == 0 ? p : "";
}

}  // namespace cpubench

#endif  // GLIMMER_BURNIN_MACHINE_CHECK_H
