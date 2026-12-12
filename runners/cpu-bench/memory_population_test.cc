// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.
//
// Unit tests for memory_population.h against fixture trees in testdata/,
// compiled and run by runners/cxxtests_test.go (working directory: this one).
#include "memory_population.h"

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
  unsigned long long ch = 99;
  CHECK(parseChannel("channel 1 slot 0", &ch) && ch == 1, "plain location");
  CHECK(parseChannel("csrow 2 channel 11", &ch) && ch == 11, "csrow first");
  CHECK(!parseChannel("csrow 2", &ch) && !parseChannel("", &ch) && !parseChannel("channel x", &ch), "no channel layer");

  // Two controllers, one empty slot: three modules on three channels. The tree
  // also carries an SMBIOS record, to show EDAC is preferred when it can answer.
  MemoryPopulation p = readMemoryPopulation("testdata/edac-2s");
  CHECK(p.ok && std::string(p.source) == "edac", "edac preferred, got %s", p.source);
  CHECK(p.dimms == 3, "dimms %d, want 3 (the size-0 slot is empty)", p.dimms);
  CHECK(p.channelsKnown && p.channels == 3, "channels %d known=%d, want 3", p.channels, p.channelsKnown);

  // Two modules on one channel are one channel, not two.
  p = readMemoryPopulation("testdata/edac-shared-channel");
  CHECK(p.ok && p.dimms == 2 && p.channelsKnown && p.channels == 1, "shared channel: dimms %d channels %d", p.dimms, p.channels);

  // Modules known, channels not: the channel count must be absent, not guessed.
  p = readMemoryPopulation("testdata/edac-no-channel");
  CHECK(p.ok && p.dimms == 2 && !p.channelsKnown && p.channels == 0, "no channel layer: dimms %d known=%d", p.dimms, p.channelsKnown);

  // SMBIOS: two of three sockets filled; the type 16 entry is not counted; it
  // never claims a channel count.
  p = readMemoryPopulation("testdata/smbios-3slots");
  CHECK(p.ok && std::string(p.source) == "smbios" && p.dimms == 2 && !p.channelsKnown, "smbios: ok=%d dimms=%d", p.ok, p.dimms);

  // A Size field of 0xFFFF cannot be counted either way: absent, not 0.
  CHECK(!readMemoryPopulation("testdata/smbios-unknown").ok, "unknown size must drop the reading");
  CHECK(!readMemoryPopulation("testdata/nonexistent").ok, "missing tree must be absent, not zero DIMMs");
  CHECK(!readMemoryPopulation("testdata/xeon").ok, "a tree with neither source");

  if (failures) return 1;
  std::printf("memory_population ok\n");
  return 0;
}
