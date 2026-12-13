// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.
//
// cpu-bench — the host CPU's compute and memory bandwidth (#542).
//
// Three measurements, one after another, never overlapping each other or
// anything else on the node (on an APU, CPU load moves the GPU clock and the
// shared memory system moves both — see #534):
//
//   fmaSingleCoreGflops  8 independent double FMA chains on ONE core, the
//                        highest cpu_capacity core this process may use
//   fmaAllCoreGflops     the same kernel on every allowed core at once
//   fmaCore*             the FMA kernel on each allowed core ALONE, so one slow
//                        core shows as min vs median, and one that computes a
//                        different answer is caught (exit 1)
//   hostStream*GBs       McCalpin's STREAM copy/scale/add/triad, one thread
//                        per allowed core, arrays past 4x the largest single L3
//                        and 2x the sum of all of them
//   memoryChannels*      populated modules and channels (EDAC, else SMBIOS) and
//                        the triad per populated channel; n/a where unreadable
//
// Beside them, sampled once a second over the run (#951): thermal-throttle
// counter deltas, the clock the loaded cores actually ran at during the
// all-core FMA phases, CPU temperature and package power (with the Grace ACPI
// sensors where there is no k10temp, coretemp or RAPL), and host machine checks
// from the kernel log. See load_sensors.h and machine_check.h.
//
// Every figure is the MEDIAN of its samples. The kernel method and sizing rules
// are ported from an independent GB10 acceptance toolkit (see NOTICE); the
// kernels themselves are written here. This runner uses plain threads rather
// than OpenMP so the image carries no GPL runtime.
//
// Contract (a runner may only declare what it positively established):
//   exit 0  CPU_BENCH_PASS    everything measured
//   exit 1  CPU_BENCH_FAIL    STREAM produced wrong values: host memory or
//                             the core computing through it is corrupting data;
//                             or a core computed a different FMA result; or the
//                             kernel logged an UNCORRECTED machine check during
//                             the run
//   exit 3  CPU_BENCH_ERROR   something stopped the measurement; unjudged
// There is no skip: every node has a CPU. A STREAM phase refused by the RAM
// headroom guard omits its metrics and says why — a gate on them then fails
// closed rather than certifying a measurement nobody took.
#include <pthread.h>
#include <sched.h>
#include <unistd.h>

#include <atomic>
#include <chrono>
#include <cmath>
#include <cstdio>
#include <cstdlib>
#include <cstring>
#include <fstream>
#include <mutex>
#include <set>
#include <sstream>
#include <string>
#include <thread>
#include <vector>

#include "cpu_topology.h"
#include "host_sensors.h"
#include "kmsg/kmsg_watch.h"
#include "load_sensors.h"
#include "machine_check.h"
#include "memory_population.h"
#include "stream_verdict.h"

#if defined(__x86_64__)
#include <immintrin.h>
#endif

namespace {

// sanitizeValue keeps a printed value on its line: every control character (a
// newline, a CR, a tab) becomes a space, so no value can split its key=value
// line. Every string value this runner prints goes through it.
std::string sanitizeValue(const char *s) {
  std::string out = s != nullptr ? s : "";
  for (char &ch : out) {
    if (static_cast<unsigned char>(ch) < 0x20 || ch == 0x7f) ch = ' ';
  }
  return out;
}

using Clock = std::chrono::steady_clock;
double now() { return std::chrono::duration<double>(Clock::now().time_since_epoch()).count(); }

std::string readFile(const std::string &p) {
  std::ifstream f(p);
  if (!f) return "";
  std::stringstream ss;
  ss << f.rdbuf();
  return ss.str();
}

int finish(int code, const char *marker, const std::string &msg) {
  std::fflush(stdout);
  std::printf("%s: %s\n", marker, sanitizeValue(msg.c_str()).c_str());
  return code;
}

bool pinTo(int cpu) {
  cpu_set_t set;
  CPU_ZERO(&set);
  CPU_SET(cpu, &set);
  return pthread_setaffinity_np(pthread_self(), sizeof(set), &set) == 0;
}

// ── FMA ──────────────────────────────────────────────────────────────────────
constexpr int kChains = 8;
constexpr long kInner = 300000;
constexpr double kFlopsPerCall = 2.0 * kChains * kInner;

// fmaCall runs the chains and returns their sum so the compiler cannot discard
// them. Built with -ffp-contract=fast so each acc*a+b is one fused instruction.
__attribute__((noinline)) double fmaCall(double seed) {
  double acc[kChains];
  for (int c = 0; c < kChains; ++c) acc[c] = seed + c;
  const double a = 1.0000001, b = 0.9999999;
  for (long i = 0; i < kInner; ++i) {
    for (int c = 0; c < kChains; ++c) acc[c] = acc[c] * a + b;
  }
  double s = 0;
  for (int c = 0; c < kChains; ++c) s += acc[c];
  return s;
}

#if defined(__x86_64__)
// The same eight chains over 512-bit vectors: 8 doubles per lane-op, so 8x the
// flops per call. target() compiles just this function with AVX-512F; the rest
// of the binary stays x86-64-v3, and main() only calls this after cpuid says
// the CPU has it, so an AVX2-only part never reaches an illegal instruction.
__attribute__((noinline, target("avx512f"))) double fmaCall512(double seed) {
  __m512d acc[kChains];
  for (int c = 0; c < kChains; ++c) acc[c] = _mm512_set1_pd(seed + c);
  const __m512d a = _mm512_set1_pd(1.0000001), b = _mm512_set1_pd(0.9999999);
  for (long i = 0; i < kInner; ++i) {
    for (int c = 0; c < kChains; ++c) acc[c] = _mm512_fmadd_pd(acc[c], a, b);
  }
  double s = 0;
  for (int c = 0; c < kChains; ++c) s += _mm512_reduce_add_pd(acc[c]);
  return s;
}
constexpr double kFlopsPerCall512 = 8.0 * kFlopsPerCall;
#endif

// A kernel and the floating-point operations one call performs.
struct Kernel {
  double (*fn)(double);
  double flopsPerCall;
};

std::atomic<double> gSink{0};

// A reusable barrier: std::barrier is C++20, and this runner builds as C++17.
class Barrier {
 public:
  explicit Barrier(int n) : n_(n) {}
  void wait() {
    const int gen = gen_.load();
    if (count_.fetch_add(1) + 1 == n_) {
      count_.store(0);
      gen_.fetch_add(1);
    } else {
      while (gen_.load() == gen) std::this_thread::yield();
    }
  }

 private:
  const int n_;
  std::atomic<int> count_{0};
  std::atomic<int> gen_{0};
};

// check, when given, receives the kernel's result for a fixed input. The kernel
// is deterministic, so every healthy core returns the same bits.
std::vector<double> fmaSingle(const Kernel &k, int core, double seconds, double *check = nullptr) {
  std::vector<double> out;
  std::thread t([&] {
    pinTo(core);
    if (check) *check = k.fn(1.0);
    const double warmEnd = now() + std::min(1.0, seconds / 5);
    while (now() < warmEnd) gSink = gSink + k.fn(1.0);
    const double end = now() + seconds;
    while (now() < end) {
      const double t0 = now();
      const double r = k.fn(t0);
      const double t1 = now();
      gSink = gSink + r;
      if (t1 > t0) out.push_back(k.flopsPerCall / (t1 - t0) / 1e9);
    }
  });
  t.join();
  return out;
}

std::vector<double> fmaAll(const Kernel &k, const std::vector<int> &cpus, double seconds) {
  const int n = static_cast<int>(cpus.size());
  const int callsPerSample = 20;
  Barrier bar(n);
  std::atomic<bool> stop{false};
  std::vector<double> out;
  double t0 = 0;
  const double end = now() + seconds;
  std::vector<std::thread> ts;
  for (int i = 0; i < n; ++i) {
    ts.emplace_back([&, i] {
      pinTo(cpus[i]);
      double local = 0;
      for (;;) {
        bar.wait();
        if (stop.load()) break;
        if (i == 0) t0 = now();
        bar.wait();
        for (int j = 0; j < callsPerSample; ++j) local += k.fn(1.0 + j * 1e-9);
        bar.wait();
        if (i == 0) {
          const double dt = now() - t0;
          if (dt > 0) out.push_back(n * callsPerSample * k.flopsPerCall / dt / 1e9);
          if (now() >= end) stop.store(true);
        }
      }
      gSink = gSink + local;
    });
  }
  for (auto &t : ts) t.join();
  // The first sample includes thread start-up and frequency ramp.
  if (out.size() > 3) out.erase(out.begin());
  return out;
}

// The CPUs an all-core FMA phase is loading right now, for the frequency
// sampler. Empty between such phases: a clock read on an idle core says
// nothing about how the part holds up under load.
std::mutex gLoadedMu;
std::vector<int> gLoaded;

// fmaAllSampled is fmaAll with its CPUs published to the frequency sampler.
// Only the baseline-width kernel is sampled: AVX-512 lowers the clock by design
// (the licence offsets), which would read as throttling here.
std::vector<double> fmaAllSampled(const Kernel &k, const std::vector<int> &cpus, double seconds) {
  {
    std::lock_guard<std::mutex> l(gLoadedMu);
    gLoaded = cpus;
  }
  std::vector<double> out = fmaAll(k, cpus, seconds);
  std::lock_guard<std::mutex> l(gLoadedMu);
  gLoaded.clear();
  return out;
}

std::string mceFailMessage(long n) {
  return std::to_string(n) + " uncorrected machine check(s) logged by the kernel during the run; see stderr for which";
}

std::vector<int> loadedCpus() {
  std::lock_guard<std::mutex> l(gLoadedMu);
  return gLoaded;
}

// ── STREAM ───────────────────────────────────────────────────────────────────
struct StreamResult {
  std::vector<double> copy, scale, add, triad;
  bool allocated = false; // false: nothing ran, so nothing was verified either
  bool verified = false;
  std::string why;
};

StreamResult stream(const std::vector<int> &cpus, long long arrayBytes, double seconds) {
  StreamResult r;
  const long long N = arrayBytes / 8;
  const int n = static_cast<int>(cpus.size());
  double *a = static_cast<double *>(std::aligned_alloc(64, arrayBytes));
  double *b = static_cast<double *>(std::aligned_alloc(64, arrayBytes));
  double *c = static_cast<double *>(std::aligned_alloc(64, arrayBytes));
  if (!a || !b || !c) {
    r.why = "could not allocate the STREAM arrays";
    std::free(a), std::free(b), std::free(c);
    return r;
  }
  r.allocated = true;
  // STREAM's classic scalar is 3, which makes every value grow each
  // iteration: a run of more than a few hundred iterations overflows to
  // infinity and fails its own check. With s = sqrt(2) - 1 one full
  // copy/scale/add/triad pass maps a -> a(2s + s^2) = a exactly, so the
  // values stay put however long the phase runs and the check stays exact.
  const double s = std::sqrt(2.0) - 1.0;
  Barrier bar(n);
  std::atomic<bool> stop{false};
  std::atomic<long> iterations{0};
  double t0 = 0;
  const double end = now() + seconds;
  std::vector<std::thread> ts;
  for (int i = 0; i < n; ++i) {
    ts.emplace_back([&, i] {
      pinTo(cpus[i]);
      const long long lo = N * i / n, hi = N * (i + 1) / n;
      // Local restrict pointers to this thread's slice. Indexing the captured
      // arrays through the closure instead lets the compiler assume any store
      // might change the pointers themselves, so it reloads them per element
      // and does not vectorise: measured on GB10, that read ~20 GB/s where the
      // memory system delivers ~100.
      const long long len = hi - lo;
      double *__restrict A = a + lo;
      double *__restrict B = b + lo;
      double *__restrict C = c + lo;
      // First touch by the owning thread, so each page lands where it is used.
      for (long long j = 0; j < len; ++j) A[j] = 1.0, B[j] = 2.0, C[j] = 0.0;
      auto timed = [&](std::vector<double> &v, double bytes, auto &&op) {
        bar.wait();
        if (i == 0) t0 = now();
        bar.wait();
        op();
        bar.wait();
        if (i == 0) {
          const double dt = now() - t0;
          if (dt > 0) v.push_back(bytes / dt / 1e9);
        }
      };
      for (;;) {
        bar.wait();
        if (stop.load()) break;
        timed(r.copy, 2.0 * 8 * N, [&] { for (long long j = 0; j < len; ++j) C[j] = A[j]; });
        timed(r.scale, 2.0 * 8 * N, [&] { for (long long j = 0; j < len; ++j) B[j] = s * C[j]; });
        timed(r.add, 3.0 * 8 * N, [&] { for (long long j = 0; j < len; ++j) C[j] = A[j] + B[j]; });
        timed(r.triad, 3.0 * 8 * N, [&] { for (long long j = 0; j < len; ++j) A[j] = B[j] + s * C[j]; });
        bar.wait();
        if (i == 0) {
          iterations.fetch_add(1);
          if (now() >= end) stop.store(true);
        }
      }
    });
  }
  for (auto &t : ts) t.join();

  // STREAM's own check: replay the recurrence on scalars and compare every
  // element. A mismatch is data corruption, not noise.
  double ea = 1.0, eb = 2.0, ec = 0.0;
  for (long k = 0; k < iterations.load(); ++k) {
    ec = ea;
    eb = s * ec;
    ec = ea + eb;
    ea = eb + s * ec;
  }
  auto close = [](double x, double e) { return std::isfinite(x) && std::fabs(x - e) <= 1e-12 * std::fabs(e); };
  r.verified = true;
  for (long long j = 0; j < N; ++j) {
    if (!close(a[j], ea) || !close(b[j], eb) || !close(c[j], ec)) {
      r.verified = false;
      char buf[160];
      std::snprintf(buf, sizeof buf, "element %lld holds a=%.17g b=%.17g c=%.17g, expected %.17g %.17g %.17g",
                    j, a[j], b[j], c[j], ea, eb, ec);
      r.why = buf;
      break;
    }
  }
  // The first iteration pays page faults and frequency ramp.
  for (auto *v : {&r.copy, &r.scale, &r.add, &r.triad}) {
    if (v->size() > 3) v->erase(v->begin());
  }
  std::free(a), std::free(b), std::free(c);
  return r;
}

// availableMemory is the smaller of MemTotal and this cgroup's limit: a pod
// limited to 4 GiB on a 128 GiB host has 4 GiB.
long long availableMemory() {
  long long total = -1;
  std::istringstream mi(readFile("/proc/meminfo"));
  std::string key;
  long long kb;
  std::string unit;
  while (mi >> key >> kb >> unit) {
    if (key == "MemTotal:") total = kb * 1024;
  }
  const std::string lim = readFile("/sys/fs/cgroup/memory.max");
  if (!lim.empty() && lim.rfind("max", 0) != 0) {
    const long long l = std::atoll(lim.c_str());
    if (l > 0 && (total < 0 || l < total)) total = l;
  }
  return total;
}

}  // namespace

int main() {
  std::setvbuf(stdout, nullptr, _IOLBF, 0);
  // BURNIN_HOST_ROOT is prepended to every /sys path the sensors read, so a
  // test can point them at a fixture tree (runners/hostharness_cpubench_test.go).
  // Unset in a pod: the host's own /sys.
  const char *hostRootEnv = std::getenv("BURNIN_HOST_ROOT");
  const std::string hostRoot = hostRootEnv != nullptr ? hostRootEnv : "";
#if defined(__x86_64__)
  // The amd64 build targets x86-64-v3. A part without FMA would die on an
  // illegal instruction, which reads as a crash rather than a reason.
  __builtin_cpu_init();
  if (!__builtin_cpu_supports("fma") || !__builtin_cpu_supports("avx2")) {
    return finish(3, "CPU_BENCH_ERROR", "this image is built for x86-64-v3 (AVX2 + FMA) and the CPU lacks it");
  }
#endif

  long duration = 60;
  if (const char *d = std::getenv("BURNIN_DURATION_SECONDS")) {
    const long v = std::atol(d);
    if (v > 0) duration = v;
  }
  const cpubench::Windows w = cpubench::splitWindows(duration);

  cpu_set_t allowed;
  CPU_ZERO(&allowed);
  if (sched_getaffinity(0, sizeof(allowed), &allowed) != 0) {
    return finish(3, "CPU_BENCH_ERROR", std::string("sched_getaffinity: ") + std::strerror(errno));
  }
  std::vector<int> cpus;
  std::vector<cpubench::CpuCap> caps;
  long long largestL3 = -1, totalL3 = 0;
  std::set<std::string> seenL3;  // one entry per distinct L3 instance (shared_cpu_list)
  for (int c = 0; c < CPU_SETSIZE; ++c) {
    if (!CPU_ISSET(c, &allowed)) continue;
    cpus.push_back(c);
    const std::string base = hostRoot + "/sys/devices/system/cpu/cpu" + std::to_string(c);
    const std::string cap = readFile(base + "/cpu_capacity");
    caps.push_back({c, cap.empty() ? -1 : std::atol(cap.c_str())});
    for (int idx = 0; idx < 8; ++idx) {
      const std::string cb = base + "/cache/index" + std::to_string(idx);
      if (readFile(cb + "/level").rfind("3", 0) == 0) {
        const long long sz = cpubench::parseCacheSize(readFile(cb + "/size"));
        largestL3 = std::max(largestL3, sz);
        if (sz > 0 && seenL3.insert(readFile(cb + "/shared_cpu_list")).second) totalL3 += sz;
      }
    }
  }
  if (cpus.empty()) return finish(3, "CPU_BENCH_ERROR", "no CPU in this process's affinity mask");
  const int perfCore = cpubench::pickPerformanceCore(caps);

  std::printf("cpuBenchThreads=%zu\n", cpus.size());
  std::printf("cpuBenchPerfCore=%d\n", perfCore);
  std::printf("durationRequestedS=%ld\n", duration);

  const Kernel k256{fmaCall, kFlopsPerCall};
  bool avx512 = false;
#if defined(__x86_64__)
  avx512 = __builtin_cpu_supports("avx512f");
#endif
  (void)avx512;
#if defined(__x86_64__)
  const char *isa = cpubench::selectIsa(avx512, true);
#else
  const char *isa = "baseline";
#endif
  std::printf("cpuBenchIsa=%s\n", sanitizeValue(isa).c_str());

  // Package energy, the hottest CPU sensor, thermal-throttle counters, the
  // loaded cores' clock and the kernel log span the whole measurement.
  // Unreadable is omitted, and an interface this platform does not have is
  // n/a, never 0 (see host_sensors.h and load_sensors.h).
#if defined(__aarch64__)
  const bool aarch64 = true;
#else
  const bool aarch64 = false;
#endif
  const cpubench::EnergyReading energy0 = cpubench::readPackageEnergy(hostRoot);
  const cpubench::ThrottleCounts throttle0 = cpubench::readThrottle(hostRoot, cpus);
  burnin::kmsg::Watch kmsgWatch;
  const std::string mceReportingPath = cpubench::errorReportingPath(hostRoot, aarch64);
  cpubench::MachineCheckTally mce;
  cpubench::FreqWindow freq;
  // Written by the sampling thread only, read after it is joined.
  cpubench::SampledSeries temp, gracePower;
  const char *tempSource = "none";
  const double tStart = now();
  std::atomic<bool> sampling{true};
  std::thread tempThread([&] {
    while (sampling.load()) {
      double c = 0;
      temp.add(cpubench::cpuTempC(hostRoot, aarch64, &c, &tempSource), c);
      double w = 0;
      if (!energy0.ok) gracePower.add(cpubench::gracePower(hostRoot, &w), w);
      const std::vector<int> loaded = loadedCpus();
      if (!loaded.empty()) freq.add(cpubench::readCurFreq(hostRoot, loaded));
      kmsgWatch.Collect([&](const burnin::kmsg::Record &r) { mce.observe(r.msg); });
      for (int i = 0; i < 10 && sampling.load(); ++i) std::this_thread::sleep_for(std::chrono::milliseconds(100));
    }
  });
  bool sensorsReported = false;
  auto reportSensors = [&] {
    if (sensorsReported) return;
    sensorsReported = true;
    sampling.store(false);
    tempThread.join();
    unsigned long long uj = 0;
    const double wall = now() - tStart;
    // Power: n/a only where no energy counter and no Grace meter EXISTS (an
    // x86 host has no Grace meter, so an unreadable RAPL there is omitted, not
    // n/a); one that exists and could not be read, or went backwards, omits it.
    double powerW = -1;
    const char *powerSource = "none";
    cpubench::Reading power = cpubench::Reading::kUnreadable;
    if (energy0.ok) {
      if (wall > 0 && cpubench::energyDeltaUj(energy0, cpubench::readPackageEnergy(hostRoot), &uj)) {
        powerW = static_cast<double>(uj) / 1e6 / wall;
        powerSource = "energy_counter";
        power = cpubench::Reading::kOk;
      }
    } else if (gracePower.state() == cpubench::Reading::kOk) {
      powerW = gracePower.mean();
      powerSource = "acpi_power_meter";
      power = cpubench::Reading::kOk;
    } else if (gracePower.state() == cpubench::Reading::kAbsent && !energy0.present) {
      power = cpubench::Reading::kAbsent;
    }
    if (power == cpubench::Reading::kOk) std::printf("cpuPackagePowerW=%.2f\n", powerW);
    else if (power == cpubench::Reading::kAbsent) std::printf("cpuPackagePowerW=n/a\n");
    else std::fprintf(stderr, "cpu-bench: a package energy counter or Grace power meter exists but could not be read "
                              "for the whole run (energy_uj is root-only on most kernels); cpuPackagePowerW is omitted\n");
    std::printf("cpuPackagePowerSource=%s\n", sanitizeValue(powerSource).c_str());
    switch (temp.state()) {
      case cpubench::Reading::kOk:
        std::printf("cpuPackageTempPeakC=%.1f\n", temp.peak());
        break;
      case cpubench::Reading::kAbsent:
        std::printf("cpuPackageTempPeakC=n/a\n");
        break;
      case cpubench::Reading::kUnreadable:
        std::fprintf(stderr, "cpu-bench: a CPU temperature sensor exists but some sample could not read it; "
                             "cpuPackageTempPeakC is omitted\n");
        break;
    }
    std::printf("cpuTempSource=%s\n", sanitizeValue(temp.state() == cpubench::Reading::kOk ? tempSource : "none").c_str());

    // Thermal throttle: events between the first read and this one.
    unsigned long long coreEv = 0, pkgEv = 0;
    switch (cpubench::throttleDelta(throttle0, cpubench::readThrottle(hostRoot, cpus), &coreEv, &pkgEv)) {
      case cpubench::Reading::kOk:
        std::printf("cpuCoreThrottleEventsDelta=%llu\n", coreEv);
        std::printf("cpuPackageThrottleEventsDelta=%llu\n", pkgEv);
        std::printf("cpuThrottleEventsDelta=%llu\n", coreEv + pkgEv);
        break;
      case cpubench::Reading::kAbsent:
        std::printf("cpuCoreThrottleEventsDelta=n/a\ncpuPackageThrottleEventsDelta=n/a\ncpuThrottleEventsDelta=n/a\n");
        break;
      case cpubench::Reading::kUnreadable:
        std::fprintf(stderr, "cpu-bench: thermal_throttle counters could not be read on every CPU (some CPUs lack "
                             "them, one is unreadable, or one went backwards); cpuThrottleEventsDelta is omitted\n");
        break;
    }

    // The loaded cores' clock during the all-core FMA phases, per socket.
    const cpubench::FreqWindow::Summary fs = freq.summary();
    if (fs.state == cpubench::Reading::kOk) {
      double lo = 0, med = 0, pct = -1;
      bool first = true;
      std::map<int, double> maxMHz;
      const bool haveMax = cpubench::readMaxFreqMHz(hostRoot, cpus, &maxMHz);
      for (const auto &kv : fs.medianMHz) {
        const double smin = fs.minMHz.at(kv.first);
        std::printf("cpuFreqSocket%dMinMHz=%.0f\n", kv.first, smin);
        std::printf("cpuFreqSocket%dMedianMHz=%.0f\n", kv.first, kv.second);
        if (first || smin < lo) lo = smin;
        if (first || kv.second < med) med = kv.second;
        first = false;
        const auto mx = maxMHz.find(kv.first);
        if (!haveMax || mx == maxMHz.end() || mx->second <= 0) {
          pct = -2;  // one socket without a ceiling: no ratio for any
        } else if (pct != -2) {
          const double p = kv.second / mx->second * 100.0;
          if (pct < 0 || p < pct) pct = p;
        }
      }
      std::printf("cpuFreqMinMHz=%.0f\n", lo);
      std::printf("cpuFreqMedianMHz=%.0f\n", med);
      if (pct >= 0) std::printf("cpuFreqMedianOfMaxPct=%.1f\n", pct);
      else std::fprintf(stderr, "cpu-bench: cpuinfo_max_freq unreadable; cpuFreqMedianOfMaxPct is omitted\n");
      std::printf("cpuFreqSamples=%zu\n", fs.samples);
    } else if (fs.state == cpubench::Reading::kAbsent) {
      std::printf("cpuFreqMinMHz=n/a\ncpuFreqMedianMHz=n/a\ncpuFreqMedianOfMaxPct=n/a\n");
    } else {
      std::fprintf(stderr, "cpu-bench: scaling_cur_freq unreadable on some loaded CPU, or no sample was taken "
                           "under load; cpuFreq* is omitted\n");
    }

    // Machine checks, only where a quiet log would mean something.
    kmsgWatch.Collect([&](const burnin::kmsg::Record &r) { mce.observe(r.msg); });
    if (kmsgWatch.Available() && !kmsgWatch.Dropped() && !mceReportingPath.empty()) {
      std::printf("cpuMceSource=kmsg\n");
      std::printf("cpuMceCorrected=%ld\n", mce.corrected);
      std::printf("cpuMceUncorrected=%ld\n", mce.uncorrected);
      double perHour = 0;
      if (cpubench::correctedPerHour(mce.corrected, wall, &perHour)) std::printf("cpuMceCorrectedPerHour=%.1f\n", perHour);
      std::set<int> podSockets;
      for (int c : cpus) {
        const int pkg = cpubench::packageOf(hostRoot, c);
        if (pkg >= 0) podSockets.insert(pkg);
      }
      for (int sk : mce.sockets(podSockets)) {
        const auto co = mce.correctedBySocket.find(sk);
        const auto un = mce.uncorrectedBySocket.find(sk);
        std::printf("cpuMceSocket%dCorrected=%ld\n", sk, co == mce.correctedBySocket.end() ? 0L : co->second);
        std::printf("cpuMceSocket%dUncorrected=%ld\n", sk, un == mce.uncorrectedBySocket.end() ? 0L : un->second);
      }
      std::printf("cpuMceUnattributed=%ld\n", mce.unattributed);
      for (const auto &kv : mce.byClass) std::fprintf(stderr, "cpu-bench: machine check %s: %ld\n", kv.first.c_str(), kv.second);
    } else {
      std::printf("cpuMceSource=none\n");
      std::string why = !kmsgWatch.Available() ? kmsgWatch.Why()
                        : kmsgWatch.Dropped()  ? "kernel log records were dropped during the run"
                                               : std::string("this kernel reports no machine checks (") +
                                                     (aarch64 ? "no ACPI HEST table" : "no /sys/devices/system/machinecheck") + ")";
      std::fprintf(stderr, "cpu-bench: machine checks not counted, cpuMce* omitted: %s\n", why.c_str());
      // An uncorrected line that WAS read still fails the node below: a
      // positive finding does not need the count to be complete.
    }
  };

  // One worker set per NUMA node, when there is more than one with usable CPUs.
  // Each such phase takes an equal slice of the flat phase's window.
  std::vector<cpubench::NumaNode> nodes = cpubench::numaNodes(hostRoot, cpus);
  const bool perNode = nodes.size() >= 2;
  std::printf("numaNodes=%zu\n", nodes.size());
  const double fmaSlice = perNode ? w.fmaAll / (1 + nodes.size()) : w.fmaAll;
  const double streamSlice = perNode ? w.stream / (1 + nodes.size()) : w.stream;

  const std::vector<double> st = fmaSingle(k256, perfCore, w.fmaSingle);
  if (!st.empty()) std::printf("fmaSingleCoreGflops=%.2f\n", cpubench::median(st));
  const std::vector<double> mt = fmaAllSampled(k256, cpus, fmaSlice);
  if (!mt.empty()) std::printf("fmaAllCoreGflops=%.2f\n", cpubench::median(mt));
#if defined(__x86_64__)
  if (avx512) {
    const Kernel k512{fmaCall512, kFlopsPerCall512};
    // Taken from the single-core window's tail would shorten a fixed phase;
    // the AVX-512 pair gets a short fixed slice of its own instead.
    const double s512 = std::max(1.0, w.fmaSingle / 4);
    const std::vector<double> s1 = fmaSingle(k512, perfCore, s512);
    if (!s1.empty()) std::printf("fmaAvx512SingleCoreGflops=%.2f\n", cpubench::median(s1));
    const std::vector<double> sa = fmaAll(k512, cpus, s512);
    if (!sa.empty()) std::printf("fmaAvx512AllCoreGflops=%.2f\n", cpubench::median(sa));
  }
#endif
  if (perNode) {
    std::vector<double> perNodeFma;
    for (const auto &n : nodes) {
      const std::vector<double> r = fmaAllSampled(k256, n.cpus, fmaSlice);
      if (r.empty()) continue;
      const double g = cpubench::median(r);
      perNodeFma.push_back(g);
      std::printf("fmaNode%dGflops=%.2f\n", n.id, g);
    }
    if (perNodeFma.size() >= 2) {
      std::printf("fmaNodeMinGflops=%.2f\n", *std::min_element(perNodeFma.begin(), perNodeFma.end()));
      std::printf("fmaNodeMaxGflops=%.2f\n", *std::max_element(perNodeFma.begin(), perNodeFma.end()));
      std::printf("fmaNodeSpreadPct=%.2f\n", cpubench::spreadPct(perNodeFma));
    }
  } else {
    // One node has nothing to compare: declared, not omitted.
    std::printf("fmaNodeMinGflops=n/a\nfmaNodeMaxGflops=n/a\nfmaNodeSpreadPct=n/a\n");
  }

  // Every allowed core alone, one after another. A throttled or faulty core is
  // a small share of an all-core median; here it is the minimum. The kernel's
  // result on a fixed input is compared across cores while we are on each one.
  std::vector<double> coreGflops, coreChecks;
  std::vector<int> coreIds;
  const double coreWindow = cpubench::perCoreWindow(w.fmaSingle, cpus.size());
  for (int c : cpus) {
    double check = 0;
    const std::vector<double> r = fmaSingle(k256, c, coreWindow, &check);
    if (r.empty()) continue;
    coreGflops.push_back(cpubench::median(r));
    coreChecks.push_back(check);
    coreIds.push_back(c);
  }
  size_t coreMismatches = 0;
  if (!coreGflops.empty()) {
    const cpubench::CoreStats cs = cpubench::coreStats(coreGflops);
    std::printf("fmaCoreMinGflops=%.2f\n", cs.min);
    std::printf("fmaCoreMedianGflops=%.2f\n", cs.median);
    std::printf("fmaSlowestCore=%d\n", coreIds[cs.minIndex]);
    if (coreGflops.size() >= 2) std::printf("fmaCoreSpreadPct=%.2f\n", cs.spreadPct);
    else std::printf("fmaCoreSpreadPct=n/a\n");
    const std::vector<size_t> bad = cpubench::outlierIndexes(coreChecks);
    coreMismatches = bad.size();
    std::printf("fmaCoreMismatches=%zu\n", coreMismatches);
    for (size_t i : bad) std::fprintf(stderr, "cpu-bench: cpu%d returned a different FMA result than most cores\n", coreIds[i]);
  }

  // Populated modules and channels. n/a means unreadable, never "none installed".
  const cpubench::MemoryPopulation pop = cpubench::readMemoryPopulation(hostRoot);
  std::printf("memoryChannelSource=%s\n", sanitizeValue(pop.source).c_str());
  if (pop.ok) std::printf("memoryDimmsPopulated=%d\n", pop.dimms);
  else std::printf("memoryDimmsPopulated=n/a\n");
  if (pop.ok && pop.channelsKnown) std::printf("memoryChannelsPopulated=%d\n", pop.channels);
  else std::printf("memoryChannelsPopulated=n/a\n");

  const long long arrayBytes = cpubench::streamArrayBytes(largestL3, totalL3);
  std::printf("streamArrayBytes=%lld\n", arrayBytes);
  if (largestL3 <= 0) std::printf("streamArrayBasis=fallback\n");
  const long long avail = availableMemory();
  std::string streamUnmeasured; // a per-node STREAM run that never executed
  if (!cpubench::headroomOK(avail, arrayBytes)) {
    std::fprintf(stderr, "cpu-bench: STREAM skipped: three %lld-byte arrays exceed three quarters of the %lld "
                         "bytes available; its metrics are omitted\n", arrayBytes, avail);
    std::printf("streamStatus=insufficient_memory\n");
  } else {
    StreamResult r = stream(cpus, arrayBytes, streamSlice);
    if (!r.why.empty() && !r.verified && r.copy.empty()) {
      reportSensors();
      // An uncorrected machine check already read is a finding about the part
      // even though STREAM could not run.
      if (mce.uncorrected > 0) return finish(1, "CPU_BENCH_FAIL", mceFailMessage(mce.uncorrected));
      return finish(3, "CPU_BENCH_ERROR", r.why);
    }
    // Metrics first, verdict after: a failed check still leaves its numbers.
    if (!r.copy.empty()) std::printf("hostStreamCopyGBs=%.2f\n", cpubench::median(r.copy));
    if (!r.scale.empty()) std::printf("hostStreamScaleGBs=%.2f\n", cpubench::median(r.scale));
    if (!r.add.empty()) std::printf("hostStreamAddGBs=%.2f\n", cpubench::median(r.add));
    if (!r.triad.empty()) {
      const double triad = cpubench::median(r.triad);
      std::printf("hostStreamTriadGBs=%.2f\n", triad);
      // What each populated channel delivered. A missing channel lowers
      // memoryChannelsPopulated instead (the per-channel rate would not move),
      // so a profile gates both.
      if (pop.ok && pop.channelsKnown && pop.channels > 0) std::printf("hostStreamPerChannelGBs=%.2f\n", triad / pop.channels);
      else std::printf("hostStreamPerChannelGBs=n/a\n");
    }
    // The flat run allocated (it returned above otherwise); each node's run is
    // judged beside it by stream_verdict.h, so a node that could not allocate
    // is unjudged rather than reported as memory returning wrong values.
    std::vector<cpubench::StreamRun> runs = {{true, r.verified, r.why}};
    if (perNode) {
      // STREAM per node: first touch puts each node's arrays on that node, so
      // this is the node's local memory bandwidth, and it is verified like the
      // flat run.
      std::vector<double> perNodeTriad;
      for (const auto &n : nodes) {
        StreamResult nr = stream(n.cpus, arrayBytes, streamSlice);
        runs.push_back({nr.allocated, nr.verified, "node " + std::to_string(n.id) + ": " + nr.why});
        if (nr.triad.empty()) continue;
        const double g = cpubench::median(nr.triad);
        perNodeTriad.push_back(g);
        std::printf("hostStreamTriadNode%dGBs=%.2f\n", n.id, g);
      }
      if (perNodeTriad.size() >= 2) {
        std::printf("hostStreamTriadNodeMinGBs=%.2f\n", *std::min_element(perNodeTriad.begin(), perNodeTriad.end()));
        std::printf("hostStreamTriadNodeMaxGBs=%.2f\n", *std::max_element(perNodeTriad.begin(), perNodeTriad.end()));
        std::printf("hostStreamTriadNodeSpreadPct=%.2f\n", cpubench::spreadPct(perNodeTriad));
      }
    } else {
      std::printf("hostStreamTriadNodeMinGBs=n/a\nhostStreamTriadNodeMaxGBs=n/a\nhostStreamTriadNodeSpreadPct=n/a\n");
    }
    const cpubench::StreamJudgement judged = cpubench::judgeStream(runs);
    if (judged.outcome == cpubench::StreamOutcome::WrongValues) {
      reportSensors();
      return finish(1, "CPU_BENCH_FAIL", "STREAM produced wrong values: " + judged.why);
    }
    if (judged.outcome == cpubench::StreamOutcome::Unmeasured) streamUnmeasured = judged.why;
  }
  reportSensors();
  if (mce.uncorrected > 0) {
    return finish(1, "CPU_BENCH_FAIL", mceFailMessage(mce.uncorrected));
  }
  if (coreMismatches > 0) {
    return finish(1, "CPU_BENCH_FAIL", std::to_string(coreMismatches) + " core(s) returned a different FMA result than most cores for the same input; see stderr for which");
  }
  // After every finding about the part: an unmeasured node is unjudged, which
  // a Fail found elsewhere on the same part must not be hidden behind.
  if (!streamUnmeasured.empty()) {
    return finish(3, "CPU_BENCH_ERROR", "per-node STREAM did not run, so that node's memory is unjudged: " + streamUnmeasured);
  }
  if (st.empty() || mt.empty() || coreGflops.empty()) return finish(3, "CPU_BENCH_ERROR", "an FMA phase completed no sample");
  std::fprintf(stderr, "cpu-bench: sink %g\n", gSink.load());  // keeps the FMA work observable
  return finish(0, "CPU_BENCH_PASS", "measured");
}
