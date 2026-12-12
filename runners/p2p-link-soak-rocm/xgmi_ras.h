// xgmi_ras.h — one AMD device's XGMI link error counters from the amdgpu RAS
// sysfs interface, folded into the three answers p2p_soak.h prints.
//
// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.
//
// Free of HIP; xgmi_ras_test.cc drives it against a fixture sysfs tree.
//
// The amdgpu RAS interface (kernel amdgpu_ras.c, "RAS sysfs Error Count
// Interface") keeps one file per IP block under
// /sys/class/drm/cardN/device/ras/; the XGMI/WAFL block's is
// xgmi_wafl_err_count, in the format amd_health.h already parses:
//
//     ue: <uncorrectable>
//     ce: <correctable>
//   [ de: <deferred> ]
//
// The counts are lifetime counters; p2p_soak.h differences two reads. The
// uncorrected count is ue + de (amd_health.h's ParseErrCount), the link error
// count is every event, ue + de + ce.
//
// THE ANSWERS (amd_health.h's three, for one file)
//   Value    the file was read and parsed.
//   Absent   the device has a RAS interface and no XGMI block in it (a part
//            with no XGMI, or a PCIe-attached one), or has no RAS interface
//            at all. The second shares amd_health.h's LIMITATION: a part
//            booted with amdgpu.ras_enable=0 also has no ras/ directory.
//   Unknown  the card could not be found, or the file is unreadable or in a
//            format we do not recognise. Omitted; a gate fails closed.

#ifndef GLIMMER_BURNIN_XGMI_RAS_H
#define GLIMMER_BURNIN_XGMI_RAS_H

#include <algorithm>
#include <cctype>
#include <filesystem>
#include <string>
#include <system_error>
#include <vector>

#include "amd_health.h"
#include "p2p_soak.h"

namespace xgmiras {

// CardDevice finds the amdgpu card whose PCI address is pci ("0000:c1:00.0",
// any case) under root/class/drm and returns its `device` directory, or an
// empty path.
inline std::filesystem::path CardDevice(const std::filesystem::path &root, std::string pci) {
  std::transform(pci.begin(), pci.end(), pci.begin(), [](unsigned char c) { return static_cast<char>(std::tolower(c)); });
  std::error_code ec;
  const auto drm = root / "class" / "drm";
  std::vector<std::filesystem::path> cards;
  for (std::filesystem::directory_iterator it(drm, ec), end; !ec && it != end; it.increment(ec)) {
    const std::string name = it->path().filename().string();
    if (name.rfind("card", 0) != 0 || name.find('-') != std::string::npos) continue;
    cards.push_back(it->path());
  }
  std::sort(cards.begin(), cards.end());
  for (const auto &c : cards) {
    const auto dev = c / "device";
    std::error_code lec;
    const auto resolved = std::filesystem::canonical(dev, lec);
    if (lec) continue;
    std::string addr = resolved.filename().string();
    std::transform(addr.begin(), addr.end(), addr.begin(), [](unsigned char x) { return static_cast<char>(std::tolower(x)); });
    if (addr == pci) return dev;
  }
  return {};
}

// Read returns one device's XGMI counters. device is the card's `device`
// directory (CardDevice); empty means it was not found.
inline p2psoak::ErrorSnapshot Read(const std::filesystem::path &device) {
  p2psoak::ErrorSnapshot s;  // both Unknown
  std::error_code ec;
  if (device.empty() || !std::filesystem::is_directory(device, ec)) return s;
  const auto ras = device / "ras";
  const bool hasRas = std::filesystem::exists(ras, ec);
  if (ec) return s;
  const auto file = ras / "xgmi_wafl_err_count";
  const bool hasFile = hasRas && std::filesystem::exists(file, ec);
  if (ec) return s;
  if (!hasFile) {
    s.linkErrors.state = p2psoak::CounterState::Absent;
    s.uncorrected.state = p2psoak::CounterState::Absent;
    return s;
  }
  std::string body;
  unsigned long long ue = 0, ce = 0;
  if (!amdhealth::detail::ReadAll(file, &body) || !amdhealth::detail::ParseErrCount(body, &ue, &ce)) return s;
  s.linkErrors.state = p2psoak::CounterState::Value;
  s.linkErrors.value = ue + ce;
  s.uncorrected.state = p2psoak::CounterState::Value;
  s.uncorrected.value = ue;
  return s;
}

}  // namespace xgmiras

#endif  // GLIMMER_BURNIN_XGMI_RAS_H
