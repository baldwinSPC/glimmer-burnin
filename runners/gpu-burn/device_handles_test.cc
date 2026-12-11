// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.
//
// Unit tests for device_handles.h, compiled and run by runners/cxxtests_test.go
// (under ASan/UBSan in CI). A fake Api backed by malloc/free stands in for the
// GPU runtime, with failure injection, so the setup-fails-halfway path that no
// GPU run ever exercises runs here — and the sanitizer proves it leaks nothing.
#include "device_handles.h"

#include <cstdio>
#include <cstdlib>
#include <utility>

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

struct FakeApi {
  using Error = int;
  using Stream = void *;
  using Event = void *;
  static constexpr Error kSuccess = 0;
  static inline int live = 0;      // handles currently owned
  static inline int failAfter = -1; // fail every create/alloc once this many have succeeded; -1 = never
  static inline int made = 0;

  static bool fail() { return failAfter >= 0 && made >= failAfter; }
  static Error make(void **p, size_t n) {
    if (fail()) return 2;
    *p = std::malloc(n > 0 ? n : 1);
    made++;
    live++;
    return 0;
  }
  static Error allocate(void **p, size_t n) { return make(p, n); }
  static Error allocateManaged(void **p, size_t n) { return make(p, n); }
  static Error release(void *p) { std::free(p); live--; return 0; }
  static Error streamCreate(Stream *s) { return make(s, 1); }
  static Error streamDestroy(Stream s) { return release(s); }
  static Error eventCreate(Event *e) { return make(e, 1); }
  static Error eventDestroy(Event e) { return release(e); }
};

using Buf = burnin::handles::Buffer<FakeApi, float>;
using Str = burnin::handles::Stream<FakeApi>;
using Evt = burnin::handles::Event<FakeApi>;

// A stand-in for DeviceCtx and setupDevice: allocate in the same order, bail out
// at the first failure, rely on destructors.
struct Ctx {
  Buf a, b, c, ref;
  Str stream;
  Evt start, stop;
};
static bool setup(Ctx *d) {
  return d->a.alloc(16) == 0 && d->b.alloc(16) == 0 && d->c.alloc(16) == 0 && d->ref.alloc(16) == 0 &&
         d->stream.create() == 0 && d->start.create() == 0 && d->stop.create() == 0;
}

int main() {
  // Every possible failure point frees exactly what it had taken.
  for (int n = 0; n <= 7; ++n) {
    FakeApi::live = FakeApi::made = 0;
    FakeApi::failAfter = n;
    {
      Ctx d;
      const bool ok = setup(&d);
      CHECK(ok == (n >= 7), "setup with %d allowed handles: ok=%d", n, ok);
      CHECK(FakeApi::live == (n < 7 ? n : 7), "live=%d after setup, n=%d", FakeApi::live, n);
    }
    CHECK(FakeApi::live == 0, "leaked %d handles when setup failed after %d", FakeApi::live, n);
  }
  FakeApi::failAfter = -1;

  // A failed alloc leaves the buffer empty; re-alloc replaces rather than leaks.
  FakeApi::live = FakeApi::made = 0;
  {
    Buf b;
    CHECK(b.alloc(4) == 0 && b.get() != nullptr, "alloc");
    CHECK(b.alloc(8) == 0 && FakeApi::live == 1, "realloc must free the old block: live=%d", FakeApi::live);
    FakeApi::failAfter = 0;
    CHECK(b.alloc(4) != 0 && b.get() == nullptr, "failed alloc must leave the buffer empty");
    FakeApi::failAfter = -1;
    CHECK(FakeApi::live == 0, "live=%d", FakeApi::live);

    // Moves transfer ownership exactly once.
    CHECK(b.allocManaged(4) == 0, "managed alloc");
    Buf moved(std::move(b));
    // Moved-from state is what is under test, so the use-after-move is the point.
    CHECK(b.get() == nullptr && moved.get() != nullptr, "move must empty the source"); // NOLINT(bugprone-use-after-move)
    Buf assigned;
    assigned = std::move(moved);
    CHECK(moved.get() == nullptr && assigned.get() != nullptr, "move-assign"); // NOLINT(bugprone-use-after-move)
    assigned.reset();
    assigned.reset(); // idempotent
    CHECK(FakeApi::live == 0, "live=%d", FakeApi::live);
  }
  CHECK(FakeApi::live == 0, "live=%d at end", FakeApi::live);

  if (failures != 0) return 1;
  std::printf("device_handles_test: ok\n");
  return 0;
}
