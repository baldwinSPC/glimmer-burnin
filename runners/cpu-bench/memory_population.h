// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.
//
// memory_population.h — how many memory modules and channels a host has
// populated, read from sysfs, so cpu-bench can say what each channel delivered
// (#721). Like host_sensors.h it reads files only and every function takes a
// ROOT ("" in production, a fixture tree in tests).
//
// Two sources, tried in order:
//   EDAC   /sys/devices/system/edac/mc/mc<N>/dimm<M>/{dimm_size,dimm_location}
//          World-readable. dimm_location names the layers ("channel 1 slot 0"),
//          so it yields modules AND channels.
//   SMBIOS /sys/firmware/dmi/entries/17-<N>/raw, the type 17 "Memory Device"
//          records. Root-only on most hosts. It yields modules but never
//          channels: the locator strings are vendor-specific free text.
//
// Rule, as in host_sensors.h: unreadable is ABSENT, never zero. A host whose
// DIMM count cannot be read must not look like one with no DIMMs.
#ifndef GLIMMER_BURNIN_MEMORY_POPULATION_H
#define GLIMMER_BURNIN_MEMORY_POPULATION_H

#include <fstream>
#include <iterator>
#include <set>
#include <string>
#include <utility>
#include <vector>

#include "host_sensors.h"

namespace cpubench {

struct MemoryPopulation {
  bool ok = false;              // false: neither source was readable
  const char *source = "none";  // "edac", "smbios" or "none"
  int dimms = 0;                // installed modules
  bool channelsKnown = false;   // true only from EDAC, and only if every module named its channel
  int channels = 0;             // distinct (controller, channel) pairs holding a module
};

// parseChannel finds "channel <N>" in an EDAC dimm_location such as
// "channel 1 slot 0" or "csrow 2 channel 1".
inline bool parseChannel(const std::string &loc, unsigned long long *out) {
  static const std::string key = "channel ";
  const size_t at = loc.find(key);
  if (at == std::string::npos) return false;
  size_t end = at + key.size();
  while (end < loc.size() && loc[end] >= '0' && loc[end] <= '9') ++end;
  return parseUnsigned(loc.substr(at + key.size(), end - at - key.size()), out);
}

inline MemoryPopulation readEdacPopulation(const std::string &root) {
  MemoryPopulation p;
  const std::string base = root + "/sys/devices/system/edac/mc";
  std::set<std::pair<unsigned long long, unsigned long long>> channels;
  bool allNamed = true, sawEntry = false;
  for (const std::string &mc : listDir(base)) {
    unsigned long long mcId = 0;
    if (mc.rfind("mc", 0) != 0 || !parseUnsigned(mc.substr(2), &mcId)) continue;
    for (const std::string &d : listDir(base + "/" + mc)) {
      if (d.rfind("dimm", 0) != 0) continue;
      const std::string dir = base + "/" + mc + "/" + d;
      unsigned long long mb = 0;
      // A slot the driver registers but that holds no module reports size 0.
      // An unreadable size is not a statement about the slot, so it counts.
      if (parseUnsigned(readSmall(dir + "/dimm_size"), &mb) && mb == 0) continue;
      sawEntry = true;
      ++p.dimms;
      unsigned long long ch = 0;
      if (parseChannel(readSmall(dir + "/dimm_location"), &ch)) channels.insert({mcId, ch});
      else allNamed = false;
    }
  }
  if (!sawEntry) return MemoryPopulation{};
  p.ok = true;
  p.source = "edac";
  p.channelsKnown = allNamed;
  p.channels = allNamed ? static_cast<int>(channels.size()) : 0;
  return p;
}

inline std::string readBinary(const std::string &path) {
  std::ifstream f(path, std::ios::binary);
  if (!f) return "";
  return std::string(std::istreambuf_iterator<char>(f), std::istreambuf_iterator<char>());
}

// readSmbiosPopulation counts type 17 records whose Size field (offset 0x0C,
// little-endian) says a module is installed: 0 is an empty socket. 0xFFFF means
// "unknown", which cannot be counted either way, so the whole reading is dropped.
inline MemoryPopulation readSmbiosPopulation(const std::string &root) {
  MemoryPopulation p;
  const std::string base = root + "/sys/firmware/dmi/entries";
  bool saw = false;
  for (const std::string &e : listDir(base)) {
    if (e.rfind("17-", 0) != 0) continue;
    const std::string raw = readBinary(base + "/" + e + "/raw");
    if (raw.size() < 14 || static_cast<unsigned char>(raw[0]) != 17) return MemoryPopulation{};
    const unsigned size = static_cast<unsigned char>(raw[12]) | (static_cast<unsigned>(static_cast<unsigned char>(raw[13])) << 8);
    if (size == 0xFFFF) return MemoryPopulation{};
    saw = true;
    if (size != 0) ++p.dimms;
  }
  if (!saw) return MemoryPopulation{};
  p.ok = true;
  p.source = "smbios";
  return p;
}

inline MemoryPopulation readMemoryPopulation(const std::string &root) {
  MemoryPopulation p = readEdacPopulation(root);
  if (p.ok) return p;
  return readSmbiosPopulation(root);
}

}  // namespace cpubench

#endif  // GLIMMER_BURNIN_MEMORY_POPULATION_H
