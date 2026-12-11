// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.
//
// spec_check.h — compare what the driver reports about a board (its enforced
// power limit, its maximum SM and memory clocks) against what the hardware
// catalog says that part is (#655). CUDA-free and NVML-free, so it is unit-
// tested by spec_check_test.cc under `go test ./runners/...`.
//
// Three outcomes per ratio, and the difference between them is the point:
//   Measured       both halves known: a percentage, and a verdict on it.
//   NotApplicable  the runner looked and the catalog has nothing for this part
//                  or this value: emitted as "n/a", never judged.
//   Omitted        the runner could not look (PCI ID unreadable, or the driver
//                  did not answer): the key is left out, and a gate on it fails
//                  closed, which is correct for "we do not know".
//
// A mismatch is only ever "below": a driver reporting MORE than the catalog
// records is a newer revision of the part, not a fault, and is shown by the
// percentage without failing it. The default floor is CLOCKPROBE_MIN_SPEC_PCT.
//
// BYTE-IDENTICAL in runners/clockprobe and runners/clockprobe-rocm (the ROCm
// runner feeds it amdgpu sysfs values); runners/sharedsource_test.go enforces it.
#ifndef GLIMMER_BURNIN_SPEC_CHECK_H
#define GLIMMER_BURNIN_SPEC_CHECK_H

#include <cstdio>
#include <string>

#include "hwcatalog_gen.h"

namespace speccheck {

enum class State { Omitted, NotApplicable, Measured };

struct Ratio {
  State state = State::Omitted;
  double pct = 0.0;
};

struct Inputs {
  bool haveIds = false;
  unsigned vendor = 0;
  unsigned device = 0;
  bool haveEnforcedW = false;
  double enforcedW = 0.0;
  bool haveRatedSm = false;
  unsigned ratedSmMHz = 0;
  bool haveRatedMem = false;
  unsigned ratedMemMHz = 0;
  // The driver's own defaults, which need no catalog entry: a limit or an
  // application clock below them is an operator's or a fault's doing.
  bool haveDefaultW = false;
  double defaultW = 0.0;
  bool haveAppSm = false, haveDefaultAppSm = false;
  unsigned appSmMHz = 0, defaultAppSmMHz = 0;
  bool haveAppMem = false, haveDefaultAppMem = false;
  unsigned appMemMHz = 0, defaultAppMemMHz = 0;
  // CLOCKPROBE_EXPECT_POWER_LIMIT_W: the limit the operator deliberately set
  // (a low-power mode). > 0 means a limit AT it is expected, so power is
  // judged against it instead of against the default; the reported ratios
  // keep their own denominators.
  double expectedPowerW = 0.0;
};

struct Result {
  Ratio power;       // enforced limit / catalogued default limit
  Ratio sm;          // reported max SM clock / catalogued max SM clock
  Ratio mem;         // reported max memory clock / catalogued max memory clock
  Ratio driverPower; // enforced limit / the driver's default limit
  Ratio appSm;       // applications SM clock / its default
  Ratio appMem;      // applications memory clock / its default
  bool mismatch = false;
  std::string reason;
};

inline const hwcatalog::Spec *findSpec(const hwcatalog::Spec *table, unsigned vendor, unsigned device) {
  for (const hwcatalog::Spec *s = table; s->vendor != 0; ++s) {
    if (s->vendor == vendor && s->device == device) return s;
  }
  return nullptr;
}

inline Ratio ratio(bool haveRead, double read, double base, bool baseKnown) {
  Ratio r;
  if (!baseKnown || base <= 0.0) {
    r.state = State::NotApplicable;
    return r;
  }
  if (!haveRead) return r; // the base is known; the driver did not answer
  r.state = State::Measured;
  r.pct = 100.0 * read / base;
  return r;
}

// The driver's own default is either read or it is not: a failed read is
// Omitted (we could not look), never n/a.
inline Ratio driverRatio(bool haveRead, double read, bool haveBase, double base) {
  Ratio r;
  if (!haveRead || !haveBase || base <= 0.0) return r;
  r.state = State::Measured;
  r.pct = 100.0 * read / base;
  return r;
}

// floorPct <= 0 disables the mismatch verdict; the ratios are still reported.
inline Result check(const Inputs &in, const hwcatalog::Spec *table, double floorPct) {
  Result res;
  const hwcatalog::Spec *spec = in.haveIds ? findSpec(table, in.vendor, in.device) : nullptr;
  const bool found = spec != nullptr;
  if (in.haveIds) { // could not look at the ID: the catalogue ratios stay Omitted
    res.power = ratio(in.haveEnforcedW, in.enforcedW, found ? spec->defaultPowerW : 0, found);
    res.sm = ratio(in.haveRatedSm, in.ratedSmMHz, found ? spec->maxSmClockMHz : 0, found);
    res.mem = ratio(in.haveRatedMem, in.ratedMemMHz, found ? spec->maxMemClockMHz : 0, found);
  }
  res.driverPower = driverRatio(in.haveEnforcedW, in.enforcedW, in.haveDefaultW, in.defaultW);
  res.appSm = driverRatio(in.haveAppSm, in.appSmMHz, in.haveDefaultAppSm, in.defaultAppSmMHz);
  res.appMem = driverRatio(in.haveAppMem, in.appMemMHz, in.haveDefaultAppMem, in.defaultAppMemMHz);
  if (floorPct <= 0.0) return res;

  struct Row {
    const Ratio *r;
    const char *what;
    double base;
    const char *unit;
    double read;
    bool power;
    bool fromCatalog;
  };
  const double catPower = found ? static_cast<double>(spec->defaultPowerW) : 0.0;
  const double catSm = found ? static_cast<double>(spec->maxSmClockMHz) : 0.0;
  const double catMem = found ? static_cast<double>(spec->maxMemClockMHz) : 0.0;
  const Row rows[] = {
      {&res.power, "enforced power limit", catPower, "W", in.enforcedW, true, true},
      {&res.sm, "max SM clock", catSm, "MHz", static_cast<double>(in.ratedSmMHz), false, true},
      {&res.mem, "max memory clock", catMem, "MHz", static_cast<double>(in.ratedMemMHz), false, true},
      {&res.driverPower, "enforced power limit", in.defaultW, "W", in.enforcedW, true, false},
      {&res.appSm, "applications SM clock", static_cast<double>(in.defaultAppSmMHz), "MHz", static_cast<double>(in.appSmMHz), false, false},
      {&res.appMem, "applications memory clock", static_cast<double>(in.defaultAppMemMHz), "MHz", static_cast<double>(in.appMemMHz), false, false},
  };
  bool powerFlagged = false; // one reason per fact, not one per denominator
  for (const Row &row : rows) {
    if (row.r->state != State::Measured) continue;
    if (row.power && powerFlagged) continue;
    double judged = row.r->pct;
    if (row.power && in.expectedPowerW > 0.0) judged = 100.0 * row.read / in.expectedPowerW;
    if (judged >= floorPct) continue;
    char buf[320];
    if (row.fromCatalog) {
      std::snprintf(buf, sizeof(buf),
                    "%s%s %.0f %s is %.1f%% of the %.0f %s catalogued for %s, below the %.1f%% spec floor",
                    res.mismatch ? "; " : "", row.what, row.read, row.unit, judged, row.base, row.unit,
                    spec->model, floorPct);
    } else {
      std::snprintf(buf, sizeof(buf),
                    "%s%s %.0f %s is %.1f%% of %.0f %s, %s, below the %.1f%% spec floor",
                    res.mismatch ? "; " : "", row.what, row.read, row.unit, judged,
                    in.expectedPowerW > 0.0 && row.power ? in.expectedPowerW : row.base, row.unit,
                    in.expectedPowerW > 0.0 && row.power ? "the limit CLOCKPROBE_EXPECT_POWER_LIMIT_W expects"
                                                         : "the driver's own default",
                    floorPct);
    }
    res.reason += buf;
    res.mismatch = true;
    if (row.power) powerFlagged = true;
  }
  return res;
}

// "0000:01:00.0" (sysfs) from "00000000:01:00.0" (CUDA/NVML), lowercased.
inline std::string sysfsAddress(const std::string &busId) {
  std::string a = busId.size() > 12 ? busId.substr(busId.size() - 12) : busId;
  for (char &c : a) {
    if (c >= 'A' && c <= 'Z') c = static_cast<char>(c - 'A' + 'a');
  }
  return a;
}

inline bool readHexFile(const std::string &path, unsigned *out) {
  std::FILE *f = std::fopen(path.c_str(), "r");
  if (f == nullptr) return false;
  unsigned v = 0;
  const bool ok = std::fscanf(f, "%x", &v) == 1;
  std::fclose(f);
  if (ok) *out = v;
  return ok;
}

// The PCI vendor and device ID the kernel reports for busId. sysfsRoot is
// "/sys/bus/pci/devices" in production. False if either file cannot be read.
inline bool readPciIds(const std::string &busId, const std::string &sysfsRoot, unsigned *vendor,
                       unsigned *device) {
  if (busId.empty()) return false;
  const std::string dir = sysfsRoot + "/" + sysfsAddress(busId);
  unsigned v = 0, d = 0;
  if (!readHexFile(dir + "/vendor", &v) || !readHexFile(dir + "/device", &d)) return false;
  *vendor = v;
  *device = d;
  return true;
}

// The same, for a sysfs device directory already in hand (the amdgpu runner
// finds its card by PCI address and holds the directory).
inline bool readPciIdsAtDir(const std::string &dir, unsigned *vendor, unsigned *device) {
  unsigned v = 0, d = 0;
  if (!readHexFile(dir + "/vendor", &v) || !readHexFile(dir + "/device", &d)) return false;
  *vendor = v;
  *device = d;
  return true;
}

} // namespace speccheck

#endif // GLIMMER_BURNIN_SPEC_CHECK_H
