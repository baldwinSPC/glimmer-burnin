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
  // The NVLink 5 field path: the call's return, each field's return, its
  // value type and value, and which (link, field) pairs were asked for.
  int fieldsRc = 0;
  int fieldRc = 0;
  int fieldType = 3;
  unsigned long long fieldEach = 0;
  int fieldCalls = 0;
  unsigned maxScope = 0;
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

int fields(void *, int count, nvlinkctr::FieldValue *v) {
  g.fieldCalls++;
  if (g.fieldsRc != 0) return g.fieldsRc;
  for (int i = 0; i < count; ++i) {
    if (v[i].scopeId > g.maxScope) g.maxScope = v[i].scopeId;
    v[i].nvmlReturn = g.fieldRc;
    v[i].valueType = g.fieldType;
    if (g.fieldType == 0) v[i].value.dVal = 1.5;
    else if (g.fieldType == 5) v[i].value.siVal = -1;
    else v[i].value.ullVal = g.fieldEach;
  }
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

  // Blackwell: the legacy counters are unsupported, the NVLink 5 fields answer.
  const unsigned long long nf = nvlinkctr::kFieldCount;
  g = Fake{18, 18, 0, nvlinkctr::kErrorNotSupported, 0};
  g.fieldEach = 2;
  c = nvlinkctr::Read(dev(), state, counter, fields);
  CHECK(c.state == CounterState::Value && c.value == 18 * nf * 2, "18 links x %llu fields x 2: %llu", nf, c.value);
  CHECK(g.fieldCalls == 18 && g.maxScope == 17, "one call per active link, link in scopeId: %d calls, max %u",
        g.fieldCalls, g.maxScope);

  g = Fake{18, 18, 0, nvlinkctr::kErrorInvalidArgument, 0};
  g.fieldEach = 1;
  c = nvlinkctr::Read(dev(), state, counter, fields);
  CHECK(c.state == CounterState::Value && c.value == 18 * nf, "a counter the driver no longer knows falls back: %llu",
        c.value);

  g = Fake{4, 2, 0, nvlinkctr::kErrorNotSupported, 0};
  g.fieldEach = 1;
  c = nvlinkctr::Read(dev(), state, counter, fields);
  CHECK(c.state == CounterState::Value && c.value == 2 * nf, "fields read on active links only: %llu", c.value);

  g = Fake{4, 4, 0, 0, 7};
  c = nvlinkctr::Read(dev(), state, counter, fields);
  CHECK(c.state == CounterState::Value && c.value == 4 * 5 * 7 && g.fieldCalls == 0,
        "legacy counters win where supported; fields untouched: %llu, %d calls", c.value, g.fieldCalls);

  g = Fake{4, 4, 0, nvlinkctr::kErrorNotSupported, 0};
  g.fieldRc = nvlinkctr::kErrorNotSupported;
  c = nvlinkctr::Read(dev(), state, counter, fields);
  CHECK(c.state == CounterState::Absent, "no legacy counter and no field supported is a declaration");

  g = Fake{4, 4, 0, nvlinkctr::kErrorNotSupported, 0};
  g.fieldsRc = 999;
  c = nvlinkctr::Read(dev(), state, counter, fields);
  CHECK(c.state == CounterState::Unknown, "a failed field call is unknown, never a zero");

  g = Fake{4, 4, 0, nvlinkctr::kErrorNotSupported, 0};
  g.fieldRc = 999;
  c = nvlinkctr::Read(dev(), state, counter, fields);
  CHECK(c.state == CounterState::Unknown, "a failed field is unknown");

  g = Fake{4, 4, 0, nvlinkctr::kErrorNotSupported, 0};
  g.fieldType = 0;
  c = nvlinkctr::Read(dev(), state, counter, fields);
  CHECK(c.state == CounterState::Unknown, "a double is not a count");

  g = Fake{4, 4, 0, nvlinkctr::kErrorNotSupported, 0};
  g.fieldType = 5;
  c = nvlinkctr::Read(dev(), state, counter, fields);
  CHECK(c.state == CounterState::Unknown, "a negative count is not a count");

  g = Fake{36, 36, 0, 0, 1};
  c = nvlinkctr::Read(dev(), state, counter);
  CHECK(c.state == CounterState::Value && c.value == 36 * 5, "NVML_NVLINK_MAX_LINKS is 36: %llu", c.value);

  // ActiveLinks: up links out of those that exist.
  g = Fake{18, 17, 0, 0, 0};
  c = nvlinkctr::ActiveLinks(dev(), state);
  CHECK(c.state == CounterState::Value && c.value == 17, "17 of 18 up: %llu", c.value);
  g = Fake{18, 0, 0, 0, 0};
  c = nvlinkctr::ActiveLinks(dev(), state);
  CHECK(c.state == CounterState::Value && c.value == 0, "every link down is a zero, not n/a");
  g = Fake{0, 0, 0, 0, 0};
  c = nvlinkctr::ActiveLinks(dev(), state);
  CHECK(c.state == CounterState::Absent, "no NVLink is a declaration");
  g = Fake{4, 4, 999, 0, 0};
  c = nvlinkctr::ActiveLinks(dev(), state);
  CHECK(c.state == CounterState::Unknown, "a failed state query is unknown");
  c = nvlinkctr::ActiveLinks(dev(), nullptr);
  CHECK(c.state == CounterState::Unknown, "a missing symbol is unknown");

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
