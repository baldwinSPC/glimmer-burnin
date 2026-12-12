// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.
//
// hang_watch.h — the soak engines' kernel-hang watchdog (#757). CUDA-free and
// HIP-free, so it is unit-tested by runners/gpu-burn/hang_watch_test.cc under
// `make test`.
//
// WHY THE ENGINE NEEDS ITS OWN. The operator stops a runner whose heartbeat
// stops — but a soak engine's heartbeat is its periodic snapshot, printed by
// the same host loop that POLLS the device. A kernel that never completes does
// not stop that loop: cudaStreamQuery/hipStreamQuery keep answering "not
// ready", the loop keeps sampling and printing snapshots, and the soak would
// sit on a hung device until its own deadline, reporting a falling iteration
// rate as though the part were merely slow. Only the engine knows a kernel has
// been in flight far longer than every kernel before it took.
//
// WHAT IT DOES. The engine tells the watch when each device's kernel is
// launched and when it settles (completes or fails). A host thread checks,
// once a second, that no device has had a kernel in flight beyond its bound;
// when one has, it prints a distinct hang marker and the runner's ERROR
// marker, and exits with the Error code — without returning through the
// engine, whose thread is the one stuck. Error and not Fail, because a hang is
// as often the driver, the runtime or a wedged process as the part itself: the
// operator retries an Error, and a second hang on the same part is the
// evidence a human should weigh.
//
// THE BOUND. max(floor, kMultiple × the device's mean kernel time), with a
// longer allowance (kFirstMultiple × floor) before a device's first kernel has
// completed, since the first launch also pays for module load and clock ramp.
// The floor is BURNIN_SOAK_HANG_FLOOR_S (default 300 s, 30..86400; 0 turns the
// watch off). A soak kernel takes milliseconds to seconds, so even a part
// throttled to a tenth of its clock is far inside the bound.
//
// BYTE-IDENTICAL in runners/thermal-soak, runners/gpu-burn, runners/power-swing,
// runners/thermal-soak-rocm and runners/gpu-burn-rocm;
// runners/sharedsource_test.go enforces it.
#ifndef GLIMMER_BURNIN_HANG_WATCH_H
#define GLIMMER_BURNIN_HANG_WATCH_H

#include <atomic>
#include <chrono>
#include <condition_variable>
#include <cstdio>
#include <cstdlib>
#include <functional>
#include <map>
#include <mutex>
#include <string>
#include <thread>
#include <utility>

namespace hangwatch {

constexpr double kDefaultFloorS = 300.0;
constexpr double kMinFloorS = 30.0;
constexpr double kMaxFloorS = 86400.0;
constexpr double kMultiple = 50.0;
constexpr double kFirstMultiple = 2.0;

// floorFromEnv reads BURNIN_SOAK_HANG_FLOOR_S. Garbage falls back to the
// default rather than turning the watch off: a typo must not disarm it.
inline double floorFromEnv(const char *v) {
  if (v == nullptr || *v == '\0') return kDefaultFloorS;
  char *end = nullptr;
  const double f = std::strtod(v, &end);
  if (end == v || *end != '\0' || !(f >= 0.0)) return kDefaultFloorS;
  if (f == 0.0) return 0.0;
  if (f < kMinFloorS) return kMinFloorS;
  if (f > kMaxFloorS) return kMaxFloorS;
  return f;
}

// Hang is a device whose kernel has been in flight past its bound.
struct Hang {
  int device = -1;
  double inFlightS = 0.0;
  double boundS = 0.0;
};

// Watch is the pure state: times are passed in, so it is testable without a
// clock or a thread. Every method takes the lock; the engine calls launched()
// and settled() once per kernel, which is nothing beside the kernel itself.
class Watch {
 public:
  explicit Watch(double floorS) : floorS_(floorS) {}

  void launched(int device, double now) {
    std::lock_guard<std::mutex> l(mu_);
    Device &d = devices_[device];
    d.inFlight = true;
    d.since = now;
  }

  // settled records that the device's kernel is no longer in flight: it
  // completed, or failed and the engine has its own error for it.
  void settled(int device, double now) {
    std::lock_guard<std::mutex> l(mu_);
    Device &d = devices_[device];
    if (!d.inFlight) return;
    d.inFlight = false;
    d.completed++;
    d.totalS += now - d.since;
  }

  double boundFor(int device) const {
    std::lock_guard<std::mutex> l(mu_);
    auto it = devices_.find(device);
    return it == devices_.end() ? kFirstMultiple * floorS_ : bound(it->second);
  }

  // check returns the first device whose kernel is past its bound.
  bool check(double now, Hang *out) const {
    if (floorS_ <= 0.0) return false;
    std::lock_guard<std::mutex> l(mu_);
    for (const auto &kv : devices_) {
      const Device &d = kv.second;
      if (!d.inFlight) continue;
      const double b = bound(d);
      if (now - d.since > b) {
        out->device = kv.first;
        out->inFlightS = now - d.since;
        out->boundS = b;
        return true;
      }
    }
    return false;
  }

  bool enabled() const { return floorS_ > 0.0; }

 private:
  struct Device {
    bool inFlight = false;
    double since = 0.0;
    long completed = 0;
    double totalS = 0.0;
  };

  double bound(const Device &d) const {
    if (d.completed == 0) return kFirstMultiple * floorS_;
    const double scaled = kMultiple * (d.totalS / static_cast<double>(d.completed));
    return scaled > floorS_ ? scaled : floorS_;
  }

  double floorS_;
  mutable std::mutex mu_;
  std::map<int, Device> devices_;
};

inline double monotonicSeconds() {
  return std::chrono::duration<double>(std::chrono::steady_clock::now().time_since_epoch()).count();
}

// Guard owns the watch thread for one engine run. onHang is called from the
// watch thread and must not return: the default prints the markers and
// _Exits, because the engine's own thread is the one that is stuck.
class Guard {
 public:
  Guard(const char *markerPrefix, int exitCode)
      : Guard(floorFromEnv(std::getenv("BURNIN_SOAK_HANG_FLOOR_S")),
              [markerPrefix, exitCode](const Hang &h) { die(markerPrefix, exitCode, h); }) {}

  Guard(double floorS, std::function<void(const Hang &)> onHang)
      : watch_(floorS), onHang_(std::move(onHang)) {
    active().store(this);
    if (watch_.enabled()) thread_ = std::thread([this] { loop(); });
  }

  ~Guard() {
    {
      std::lock_guard<std::mutex> l(stopMu_);
      stop_ = true;
    }
    stopCv_.notify_all();
    if (thread_.joinable()) thread_.join();
    Guard *self = this;
    active().compare_exchange_strong(self, nullptr);
  }

  Guard(const Guard &) = delete;
  Guard &operator=(const Guard &) = delete;

  Watch &watch() { return watch_; }

  // The engine's hooks: no-ops when no Guard is live, so a call site needs no
  // plumbing to reach the watch.
  static void launched(int device) {
    if (Guard *g = active().load()) g->watch_.launched(device, monotonicSeconds());
  }
  static void settled(int device) {
    if (Guard *g = active().load()) g->watch_.settled(device, monotonicSeconds());
  }

  static void die(const char *prefix, int exitCode, const Hang &h) {
    // The marker a reader greps for, then the runner's own ERROR marker, which
    // is what the operator settles on. Both before _Exit, flushed: nothing
    // after this line runs.
    std::printf("hang_watch: device %d kernel in flight %.0fs, past its %.0fs hang bound\n", h.device,
                h.inFlightS, h.boundS);
    std::printf("kernel_hang_device=%d\n", h.device);
    std::printf("%s_ERROR: KernelHang: device %d's kernel has been in flight %.0fs, past the %.0fs hang "
                "bound; the engine stopped it rather than wait out the soak on a hung device\n",
                prefix, h.device, h.inFlightS, h.boundS);
    std::fflush(stdout);
    std::_Exit(exitCode);
  }

 private:
  static std::atomic<Guard *> &active() {
    static std::atomic<Guard *> g{nullptr};
    return g;
  }

  void loop() {
    std::unique_lock<std::mutex> l(stopMu_);
    while (!stop_) {
      stopCv_.wait_for(l, std::chrono::seconds(1));
      if (stop_) return;
      Hang h;
      if (watch_.check(monotonicSeconds(), &h)) {
        onHang_(h);
        return;
      }
    }
  }

  Watch watch_;
  std::function<void(const Hang &)> onHang_;
  std::mutex stopMu_;
  std::condition_variable stopCv_;
  bool stop_ = false;
  std::thread thread_;
};

}  // namespace hangwatch

#endif  // GLIMMER_BURNIN_HANG_WATCH_H
