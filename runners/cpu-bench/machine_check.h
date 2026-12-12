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
#ifndef GLIMMER_BURNIN_MACHINE_CHECK_H
#define GLIMMER_BURNIN_MACHINE_CHECK_H

#include <sys/stat.h>

#include <map>
#include <regex>
#include <string>
#include <vector>

#include "kmsg/machine_check_table.h"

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

// MachineCheckTally counts lines by severity and by class.
struct MachineCheckTally {
  long corrected = 0;
  long uncorrected = 0;
  std::map<std::string, long> byClass;

  void observe(const std::string &line) {
    const auto *row = classifyMachineCheck(line);
    if (row == nullptr) return;
    if (row->severity == burnin::kmsg::kernsig::kFatal) ++uncorrected;
    else ++corrected;
    ++byClass[row->cls];
  }
};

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
