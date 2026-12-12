// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.
//
// Unit tests for nvlink_counters.h, compiled and run by runners/cxxtests_test.go:
//
//   c++ -std=c++17 -O1 -Wall -Wextra -o nvlink_counters_test nvlink_counters_test.cc && ./nvlink_counters_test
#include "nvlink_counters.h"

#include <cstdio>

static int failures = 0;
#define CHECK(cond, ...)                                        \
  do {                                                          \
    if (!(cond)) {                                              \
      std::fprintf(stderr, "FAIL %s:%d: ", __FILE__, __LINE__); \
      std::fprintf(stderr, __VA_ARGS__);                        \
      std::fprintf(stderr, "\n");                               \
      failures++;                                               \
    }                                                           \
  } while (0)

namespace {

// The fake device: how many links are NVLink, which are up, what the counters
// answer.
struct Fake {
  unsigned links = 0;
  unsigned up = 0;           // the first `up` links are active
  int stateRc = 0;           // forced return for link 0's state query, when nonzero
  int counterRc = 0;         // every counter query returns this
  unsigned long long each = 0;
};
Fake g;

int state(void *, unsigned link, unsigned *on) {
  if (link == 0 && g.stateRc != 0) return g.stateRc;
  if (link >= g.links) return g.links == 0 ? nvlinkctr::kErrorNotSupported : nvlinkctr::kErrorInvalidArgument;
  *on = link < g.up ? nvlinkctr::kFeatureEnabled : 0;
  return nvlinkctr::kSuccess;
}

int counter(void *, unsigned, int, unsigned long long *v) {
  if (g.counterRc != 0) return g.counterRc;
  *v = g.each;
  return nvlinkctr::kSuccess;
}

void *dev() {
  static int d;
  return &d;
}

}  // namespace

int main() {
  using p2psoak::CounterState;

  g = Fake{18, 18, 0, 0, 3};
  auto c = nvlinkctr::Read(dev(), state, counter);
  CHECK(c.state == CounterState::Value && c.value == 18 * 5 * 3, "18 links x 5 counters x 3: %llu", c.value);

  g = Fake{4, 2, 0, 0, 1};
  c = nvlinkctr::Read(dev(), state, counter);
  CHECK(c.state == CounterState::Value && c.value == 2 * 5, "only active links count: %llu", c.value);

  g = Fake{0, 0, 0, 0, 0};
  c = nvlinkctr::Read(dev(), state, counter);
  CHECK(c.state == CounterState::Absent, "a part with no NVLink is a declaration");

  g = Fake{4, 4, 0, nvlinkctr::kErrorNotSupported, 0};
  c = nvlinkctr::Read(dev(), state, counter);
  CHECK(c.state == CounterState::Absent, "no supported counter on any active link is a declaration");

  g = Fake{4, 4, 0, 999, 0};
  c = nvlinkctr::Read(dev(), state, counter);
  CHECK(c.state == CounterState::Unknown, "a failed counter query is unknown, never a zero");

  g = Fake{4, 4, 999, 0, 0};
  c = nvlinkctr::Read(dev(), state, counter);
  CHECK(c.state == CounterState::Unknown, "a failed state query is unknown");

  c = nvlinkctr::Read(dev(), nullptr, counter);
  CHECK(c.state == CounterState::Unknown, "a missing symbol is unknown");
  c = nvlinkctr::Read(nullptr, state, counter);
  CHECK(c.state == CounterState::Unknown, "no NVML handle is unknown");

  if (failures) {
    std::fprintf(stderr, "%d failure(s)\n", failures);
    return 1;
  }
  std::printf("nvlink_counters_test: ok\n");
  return 0;
}
