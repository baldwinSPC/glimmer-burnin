// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.
//
// Unit tests for hang_watch.h, compiled and run by runners/cxxtests_test.go.
// It lives in gpu-burn, not thermal-soak, because a runner directory holding a
// .cc file cannot also hold Go files, and thermal-soak holds its contract test.
//
//   c++ -std=c++17 -O1 -Wall -Wextra -o hang_watch_test hang_watch_test.cc
#include "hang_watch.h"

#include <atomic>
#include <chrono>
#include <cstdio>
#include <thread>

static int failures = 0;
#define CHECK(cond, ...)                                          \
  do {                                                            \
    if (!(cond)) {                                                \
      std::fprintf(stderr, "FAIL %s:%d: ", __FILE__, __LINE__); \
      std::fprintf(stderr, __VA_ARGS__);                          \
      std::fprintf(stderr, "\n");                                 \
      failures++;                                                 \
    }                                                             \
  } while (0)

int main() {
  using hangwatch::Hang;
  using hangwatch::Watch;

  // The env floor: default, clamps, off, and garbage that must NOT disarm.
  CHECK(hangwatch::floorFromEnv(nullptr) == 300.0, "unset");
  CHECK(hangwatch::floorFromEnv("") == 300.0, "empty");
  CHECK(hangwatch::floorFromEnv("0") == 0.0, "0 is off");
  CHECK(hangwatch::floorFromEnv("5") == 30.0, "clamped up");
  CHECK(hangwatch::floorFromEnv("999999") == 86400.0, "clamped down");
  CHECK(hangwatch::floorFromEnv("120") == 120.0, "taken as given");
  CHECK(hangwatch::floorFromEnv("ten") == 300.0, "garbage keeps the default");
  CHECK(hangwatch::floorFromEnv("-1") == 300.0, "negative keeps the default");

  // Kernels that complete never trip it, however many.
  {
    Watch w(60.0);
    double t = 0;
    for (int i = 0; i < 1000; ++i) {
      w.launched(0, t);
      t += 0.5;
      w.settled(0, t);
    }
    Hang h;
    CHECK(!w.check(t + 10000.0, &h), "an idle device (nothing in flight) was called hung");
    CHECK(w.boundFor(0) == 60.0, "bound %f, want the floor over a 0.5s mean", w.boundFor(0));
  }

  // A kernel in flight past the floor is a hang, and names the device.
  {
    Watch w(60.0);
    w.launched(0, 0);
    w.settled(0, 1);
    w.launched(1, 0);
    w.settled(1, 1);
    w.launched(0, 1);
    w.launched(1, 1);
    w.settled(1, 2);
    w.launched(1, 2);
    w.settled(1, 3);
    Hang h;
    CHECK(!w.check(60.0, &h), "tripped inside the bound");
    CHECK(w.check(62.0, &h), "a kernel 61s in flight against a 60s bound was not caught");
    CHECK(h.device == 0, "named device %d, want 0", h.device);
  }

  // A slow part's bound scales with its own kernels: 50 x the mean.
  {
    Watch w(60.0);
    w.launched(0, 0);
    w.settled(0, 10);
    CHECK(w.boundFor(0) == 500.0, "bound %f, want 50 x 10s", w.boundFor(0));
    w.launched(0, 10);
    Hang h;
    CHECK(!w.check(400.0, &h), "a slow part tripped inside 50x its own mean");
    CHECK(w.check(511.0, &h), "missed a kernel at 50x its mean");
  }

  // The first kernel gets the longer allowance.
  {
    Watch w(60.0);
    w.launched(0, 0);
    Hang h;
    CHECK(!w.check(100.0, &h), "the first kernel was held to the steady-state bound");
    CHECK(w.check(121.0, &h), "the first kernel was never bounded");
  }

  // A watch with floor 0 is off.
  {
    Watch w(0.0);
    w.launched(0, 0);
    Hang h;
    CHECK(!w.check(1e9, &h), "floor 0 still judged");
  }

  // The thread: a stuck device calls onHang, and a clean one never does.
  {
    std::atomic<int> fired{0};
    {
      hangwatch::Guard g(0.0, [&](const Hang &) { fired++; });
      hangwatch::Guard::launched(0);
      std::this_thread::sleep_for(std::chrono::milliseconds(50));
    }
    CHECK(fired == 0, "a disabled guard fired");
  }
  {
    std::atomic<int> fired{0};
    std::atomic<int> device{-1};
    hangwatch::Guard g(30.0, [&](const Hang &h) {
      device = h.device;
      fired++;
    });
    // Drive the watch directly with a time far in the past, so the thread's
    // next check sees a kernel long past its bound.
    g.watch().launched(3, hangwatch::monotonicSeconds() - 1000.0);
    for (int i = 0; i < 40 && fired == 0; ++i) std::this_thread::sleep_for(std::chrono::milliseconds(100));
    CHECK(fired == 1 && device == 3, "fired %d for device %d, want once for device 3", fired.load(), device.load());
  }
  // Hooks with no live guard are no-ops, not crashes.
  hangwatch::Guard::launched(0);
  hangwatch::Guard::settled(0);

  if (failures) {
    std::fprintf(stderr, "%d failure(s)\n", failures);
    return 1;
  }
  std::printf("hang_watch: ok\n");
  return 0;
}
