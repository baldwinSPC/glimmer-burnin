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
};

struct Result {
  Ratio power;  // enforced limit / catalogued default limit
  Ratio sm;     // reported max SM clock / catalogued max SM clock
  Ratio mem;    // reported max memory clock / catalogued max memory clock
  bool mismatch = false;
  std::string reason;
};

inline const hwcatalog::Spec *findSpec(const hwcatalog::Spec *table, unsigned vendor, unsigned device) {
  for (const hwcatalog::Spec *s = table; s->vendor != 0; ++s) {
    if (s->vendor == vendor && s->device == device) return s;
  }
  return nullptr;
}

inline Ratio ratio(bool haveRead, double read, unsigned catalogued, bool entryFound) {
  Ratio r;
  if (!entryFound || catalogued == 0) {
    r.state = State::NotApplicable;
    return r;
  }
  if (!haveRead) return r; // catalogue knows it; the driver did not answer
  r.state = State::Measured;
  r.pct = 100.0 * read / catalogued;
  return r;
}

// floorPct <= 0 disables the mismatch verdict; the ratios are still reported.
inline Result check(const Inputs &in, const hwcatalog::Spec *table, double floorPct) {
  Result res;
  if (!in.haveIds) return res; // could not look: everything stays Omitted
  const hwcatalog::Spec *spec = findSpec(table, in.vendor, in.device);
  const bool found = spec != nullptr;
  res.power = ratio(in.haveEnforcedW, in.enforcedW, found ? spec->defaultPowerW : 0, found);
  res.sm = ratio(in.haveRatedSm, in.ratedSmMHz, found ? spec->maxSmClockMHz : 0, found);
  res.mem = ratio(in.haveRatedMem, in.ratedMemMHz, found ? spec->maxMemClockMHz : 0, found);
  if (!found || floorPct <= 0.0) return res;

  struct Row {
    const Ratio *r;
    const char *what;
    unsigned catalogued;
    const char *unit;
    double read;
  };
  const Row rows[] = {
      {&res.power, "enforced power limit", spec->defaultPowerW, "W", in.enforcedW},
      {&res.sm, "max SM clock", spec->maxSmClockMHz, "MHz", static_cast<double>(in.ratedSmMHz)},
      {&res.mem, "max memory clock", spec->maxMemClockMHz, "MHz", static_cast<double>(in.ratedMemMHz)},
  };
  for (const Row &row : rows) {
    if (row.r->state != State::Measured || row.r->pct >= floorPct) continue;
    char buf[256];
    std::snprintf(buf, sizeof(buf),
                  "%s%s %.0f %s is %.1f%% of the %u %s catalogued for %s, below the %.1f%% spec floor",
                  res.mismatch ? "; " : "", row.what, row.read, row.unit, row.r->pct, row.catalogued,
                  row.unit, spec->model, floorPct);
    res.reason += buf;
    res.mismatch = true;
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

} // namespace speccheck

#endif // GLIMMER_BURNIN_SPEC_CHECK_H
