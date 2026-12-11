// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.
//
// Unit tests for nvmlrt::Session in nvml_dynamic.h, compiled and run by
// runners/cxxtests_test.go. Uses fake entry points, so no libnvidia-ml.
#include "nvml_dynamic.h"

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

static int inits = 0, shutdowns = 0;
static nvmlrt::Return initOk() { inits++; return nvmlrt::kSuccess; }
static nvmlrt::Return initFail() { inits++; return 999; }
static nvmlrt::Return shutdownFn() { shutdowns++; return nvmlrt::kSuccess; }

int main() {
  {
    nvmlrt::Library lib;
    lib.init = initOk;
    lib.shutdown = shutdownFn;
    {
      nvmlrt::Session s(lib);
      CHECK(s.ok(), "init success must report ok");
      CHECK(shutdowns == 0, "shutdown must not run while the session lives");
    }
    CHECK(inits == 1 && shutdowns == 1, "init/shutdown must pair: %d/%d", inits, shutdowns);
  }
  inits = shutdowns = 0;
  {
    nvmlrt::Library lib;
    lib.init = initFail;
    lib.shutdown = shutdownFn;
    {
      nvmlrt::Session s(lib);
      CHECK(!s.ok() && s.result() == 999, "failed init must surface its code");
    }
    CHECK(shutdowns == 0, "shutdown after a FAILED init would unbalance NVML's refcount");
  }
  {
    nvmlrt::Library lib; // nothing resolved
    nvmlrt::Session s(lib);
    CHECK(!s.ok(), "a missing init symbol must not look like success");
  }
  if (failures != 0) return 1;
  std::printf("nvml_session_test: ok\n");
  return 0;
}
