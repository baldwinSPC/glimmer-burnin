// p2p_link_soak.cu — the "p2p-link-soak" TestKind on NVIDIA: sustained
// GPU-to-GPU traffic over every peer link of the node, judged per directed link.
//
// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.
//
// This file is original work licensed under Apache-2.0 and uses no third-party
// source. The soak, the windows, the aggregation and the verdict live in
// p2p_soak.h, shared byte-for-byte with runners/p2p-link-soak-rocm; this file
// is only the CUDA backend: peer access, the copies (cudaMemcpyPeerAsync, so
// the copy engines drive the link), the on-device pattern fill and verify, and
// every NVLink's state, speed and error counters read through NVML at both ends
// of the window (nvlink_health.h).
//
// No cuBLAS and no NVIDIA library is linked: libcudart is static, and NVML is
// resolved with dlopen from the driver the container toolkit injects (see
// nvml_dynamic.h). The Dockerfile's ldd assertion enforces it.

#include <cuda_runtime.h>

#include <cstdio>
#include <cstdlib>
#include <ctime>
#include <string>
#include <vector>

#include "device_fold.h"
#include "nvlink_health.h"
#include "nvml_dynamic.h"
#include "p2p_soak.h"

namespace {

namespace devices = burnin::devices;

__global__ void fillPattern(uint32_t *p, size_t words, int src) {
  for (size_t i = blockIdx.x * static_cast<size_t>(blockDim.x) + threadIdx.x; i < words;
       i += static_cast<size_t>(gridDim.x) * blockDim.x)
    p[i] = p2psoak::patternWord(src, i);
}

__global__ void countMismatches(const uint32_t *p, size_t words, int src, unsigned long long *bad) {
  unsigned long long mine = 0;
  for (size_t i = blockIdx.x * static_cast<size_t>(blockDim.x) + threadIdx.x; i < words;
       i += static_cast<size_t>(gridDim.x) * blockDim.x)
    mine += p[i] != p2psoak::patternWord(src, i);
  if (mine != 0) atomicAdd(bad, mine);
}

constexpr int kThreads = 256;
constexpr int kBlocks = 1024;

std::string cudaWhy(const char *what, cudaError_t e) {
  return std::string(what) + ": " + cudaGetErrorName(e) + " (" + cudaGetErrorString(e) + ")";
}

double monotonicSeconds() {
  timespec ts{};
  clock_gettime(CLOCK_MONOTONIC, &ts);
  return static_cast<double>(ts.tv_sec) + static_cast<double>(ts.tv_nsec) / 1e9;
}

class CudaBackend : public p2psoak::Backend {
 public:
  struct Dev {
    uint32_t *send = nullptr;
    uint32_t *recv = nullptr;
    unsigned long long *bad = nullptr;
    cudaStream_t stream = nullptr;
    cudaEvent_t start = nullptr, stop = nullptr;
    nvmlrt::Device nvml = nullptr;
    // The NVLink snapshots at the two ends of the window: run() reads each
    // device's errors exactly twice, before the first copy and after the last.
    bool haveFirst = false, haveLast = false;
    nvlinkhealth::Snapshot first, last;
  };

  CudaBackend(int n, const nvlinkhealth::Api &api) : devs_(n), api_(api) {}

  ~CudaBackend() override {
    for (size_t d = 0; d < devs_.size(); ++d) {
      auto &x = devs_[d];
      if (cudaSetDevice(static_cast<int>(d)) != cudaSuccess) continue;
      if (x.send) cudaFree(x.send);
      if (x.recv) cudaFree(x.recv);
      if (x.bad) cudaFree(x.bad);
      if (x.start) cudaEventDestroy(x.start);
      if (x.stop) cudaEventDestroy(x.stop);
      if (x.stream) cudaStreamDestroy(x.stream);
    }
  }

  void setNvml(int d, nvmlrt::Device h) { devs_[d].nvml = h; }

  bool peerAccess(int src, int dst, bool *possible, std::string *err) override {
    int can = 0;
    const cudaError_t e = cudaDeviceCanAccessPeer(&can, src, dst);
    if (e != cudaSuccess) return fail(err, cudaWhy("cudaDeviceCanAccessPeer", e));
    *possible = can != 0;
    return true;
  }

  bool enablePeer(int src, int dst, std::string *err) override {
    cudaError_t e = cudaSetDevice(src);
    if (e != cudaSuccess) return fail(err, cudaWhy("cudaSetDevice", e));
    e = cudaDeviceEnablePeerAccess(dst, 0);
    if (e == cudaErrorPeerAccessAlreadyEnabled) {
      cudaGetLastError();  // not sticky; clear it
      return true;
    }
    if (e != cudaSuccess) return fail(err, cudaWhy("cudaDeviceEnablePeerAccess", e));
    return true;
  }

  bool prepare(int dev, size_t bytes, std::string *err) override {
    auto &x = devs_[dev];
    bytes_ = bytes;
    cudaError_t e;
    if ((e = cudaSetDevice(dev)) != cudaSuccess) return fail(err, cudaWhy("cudaSetDevice", e));
    if ((e = cudaStreamCreateWithFlags(&x.stream, cudaStreamNonBlocking)) != cudaSuccess)
      return fail(err, cudaWhy("cudaStreamCreate", e));
    if ((e = cudaEventCreate(&x.start)) != cudaSuccess || (e = cudaEventCreate(&x.stop)) != cudaSuccess)
      return fail(err, cudaWhy("cudaEventCreate", e));
    if ((e = cudaMalloc(&x.send, bytes)) != cudaSuccess) return fail(err, cudaWhy("cudaMalloc(send)", e));
    if ((e = cudaMalloc(&x.recv, bytes)) != cudaSuccess) return fail(err, cudaWhy("cudaMalloc(recv)", e));
    if ((e = cudaMalloc(&x.bad, sizeof(unsigned long long))) != cudaSuccess)
      return fail(err, cudaWhy("cudaMalloc(count)", e));
    fillPattern<<<kBlocks, kThreads, 0, x.stream>>>(x.send, bytes / sizeof(uint32_t), dev);
    if ((e = cudaGetLastError()) != cudaSuccess) return fail(err, cudaWhy("fillPattern launch", e));
    if ((e = cudaStreamSynchronize(x.stream)) != cudaSuccess) return fail(err, cudaWhy("fillPattern", e));
    return true;
  }

  bool clear(int dst, std::string *err) override {
    auto &x = devs_[dst];
    cudaError_t e;
    if ((e = cudaSetDevice(dst)) != cudaSuccess) return fail(err, cudaWhy("cudaSetDevice", e));
    if ((e = cudaMemsetAsync(x.recv, 0, bytes_, x.stream)) != cudaSuccess)
      return fail(err, cudaWhy("cudaMemsetAsync", e));
    if ((e = cudaStreamSynchronize(x.stream)) != cudaSuccess) return fail(err, cudaWhy("clear", e));
    return true;
  }

  bool copy(int src, int dst, size_t bytes, int reps, double *seconds, std::string *err) override {
    auto &s = devs_[src];
    cudaError_t e;
    if ((e = cudaSetDevice(src)) != cudaSuccess) return fail(err, cudaWhy("cudaSetDevice", e));
    if ((e = cudaEventRecord(s.start, s.stream)) != cudaSuccess) return fail(err, cudaWhy("cudaEventRecord", e));
    for (int i = 0; i < reps; ++i) {
      e = cudaMemcpyPeerAsync(devs_[dst].recv, dst, s.send, src, bytes, s.stream);
      if (e != cudaSuccess) return fail(err, cudaWhy("cudaMemcpyPeerAsync", e));
    }
    if ((e = cudaEventRecord(s.stop, s.stream)) != cudaSuccess) return fail(err, cudaWhy("cudaEventRecord", e));
    if ((e = cudaEventSynchronize(s.stop)) != cudaSuccess) return fail(err, cudaWhy("peer copy", e));
    float ms = 0;
    if ((e = cudaEventElapsedTime(&ms, s.start, s.stop)) != cudaSuccess)
      return fail(err, cudaWhy("cudaEventElapsedTime", e));
    *seconds = static_cast<double>(ms) / 1e3;
    return true;
  }

  bool verify(int src, int dst, size_t bytes, unsigned long long *mismatches, std::string *err) override {
    auto &x = devs_[dst];
    cudaError_t e;
    if ((e = cudaSetDevice(dst)) != cudaSuccess) return fail(err, cudaWhy("cudaSetDevice", e));
    if ((e = cudaMemsetAsync(x.bad, 0, sizeof(unsigned long long), x.stream)) != cudaSuccess)
      return fail(err, cudaWhy("cudaMemsetAsync", e));
    countMismatches<<<kBlocks, kThreads, 0, x.stream>>>(x.recv, bytes / sizeof(uint32_t), src, x.bad);
    if ((e = cudaGetLastError()) != cudaSuccess) return fail(err, cudaWhy("verify launch", e));
    unsigned long long host = 0;
    if ((e = cudaMemcpyAsync(&host, x.bad, sizeof(host), cudaMemcpyDeviceToHost, x.stream)) != cudaSuccess)
      return fail(err, cudaWhy("cudaMemcpyAsync", e));
    if ((e = cudaStreamSynchronize(x.stream)) != cudaSuccess) return fail(err, cudaWhy("verify", e));
    *mismatches = host;
    return true;
  }

  // errors reads every NVLink of the device. The first read is the baseline
  // (zero, in whatever state the part's counters are in); the second is the
  // per-link change over the window, folded, so p2p_soak.h's own difference of
  // the two is exactly that change. Folding per link rather than differencing
  // two node sums is what keeps a link that went down mid-window from silently
  // taking its counts out of the after-sum.
  p2psoak::ErrorSnapshot errors(int dev) override {
    auto &x = devs_[dev];
    nvlinkhealth::Snapshot s = nvlinkhealth::Take(x.nvml, api_);
    p2psoak::ErrorSnapshot out;
    if (!x.haveFirst) {
      x.first = s;
      x.haveFirst = true;
      const nvlinkhealth::Totals t = nvlinkhealth::Cumulative(s);
      out.linkErrors = counter(t.errors, true);
      out.uncorrected = counter(t.uncorrected, true);
      out.activeLinks = counter(nvlinkhealth::ActiveLinks(s), false);
      return out;
    }
    x.last = s;
    x.haveLast = true;
    const nvlinkhealth::Window w = nvlinkhealth::Compare(x.first, x.last);
    out.linkErrors = counter(w.errors, false);
    // On a Legacy (NVLink 4 and earlier) part NVML has no uncorrected NVLink
    // counter: Absent, and an uncorrectable fault surfaces as Xid 74, which the
    // kernel-log watch judges. On NVLink 5 it is the failed-recovery count.
    out.uncorrected = counter(w.uncorrected, false);
    // The links up at the end of the soak: p2p_soak.h folds these into
    // p2p_active_links_min (not a delta, so never a baseline of zero).
    out.activeLinks = counter(nvlinkhealth::ActiveLinks(s), false);
    return out;
  }

  // windows is every device's per-link change over the soak; Unknown for a
  // device whose second read never happened.
  std::vector<nvlinkhealth::Window> windows() const {
    std::vector<nvlinkhealth::Window> ws(devs_.size());
    for (size_t d = 0; d < devs_.size(); ++d) {
      if (devs_[d].haveFirst && devs_[d].haveLast) ws[d] = nvlinkhealth::Compare(devs_[d].first, devs_[d].last);
    }
    return ws;
  }

 private:
  static bool fail(std::string *err, const std::string &why) {
    *err = why;
    return false;
  }

  // counter maps a reading onto p2p_soak.h's three answers; a baseline is
  // zero, so the engine's difference of the two reads is the second.
  static p2psoak::Counter counter(const nvlinkhealth::Reading &r, bool baseline) {
    p2psoak::Counter c;
    if (r.got == nvlinkhealth::Got::Absent) c.state = p2psoak::CounterState::Absent;
    if (r.got == nvlinkhealth::Got::Value) {
      c.state = p2psoak::CounterState::Value;
      c.value = baseline ? 0 : r.v;
    }
    return c;
  }

  std::vector<Dev> devs_;
  nvlinkhealth::Api api_;
  size_t bytes_ = 0;
};

}  // namespace

int main() {
  p2psoak::Config cfg;
  std::string err;
  if (!p2psoak::configFromEnv(&cfg, &err)) return p2psoak::finish(stdout, p2psoak::Result::Error, err);

  // ── which devices ─────────────────────────────────────────────────────────
  int visible = 0;
  const cudaError_t ce = cudaGetDeviceCount(&visible);
  // Only cudaErrorNoDevice means "no device". An insufficient driver on a node
  // whose pod was handed GPUs is a broken node, and a Skip would certify it.
  if (ce == cudaErrorNoDevice) {
    visible = 0;
  } else if (ce != cudaSuccess) {
    return p2psoak::finish(stdout, p2psoak::Result::Error, cudaWhy("cudaGetDeviceCount", ce));
  }
  const devices::Budget budget =
      devices::parseBudget(std::getenv("BURNIN_RESOURCE_LIMITS"), devices::nvidiaResources());
  const devices::Plan plan = devices::planIteration(visible, budget, devices::parseExpected(std::getenv(devices::kExpectedEnv)));
  if (plan.outcome == devices::Plan::Fail) return p2psoak::finish(stdout, p2psoak::Result::Fail, plan.message);
  if (plan.outcome == devices::Plan::Skip) return p2psoak::finish(stdout, p2psoak::Result::Skip, plan.message);
  if (plan.outcome == devices::Plan::Error) return p2psoak::finish(stdout, p2psoak::Result::Error, plan.message);
  const int n = plan.count;

  std::vector<devices::DeviceReport> reps(n);
  std::vector<std::string> busIds;
  for (int d = 0; d < n; ++d) {
    reps[d].index = d;
    cudaDeviceProp prop{};
    char bus[32] = {0};
    if (cudaGetDeviceProperties(&prop, d) == cudaSuccess) {
      reps[d].name = prop.name;
      reps[d].computeCap = std::to_string(prop.major) + "." + std::to_string(prop.minor);
      reps[d].identityRead = true;
    }
    if (cudaDeviceGetPCIBusId(bus, sizeof(bus), d) == cudaSuccess) {
      reps[d].busId = bus;
      busIds.push_back(bus);
    }
  }
  if (static_cast<int>(busIds.size()) != n) busIds.clear();  // unknown: every fatal line counts

  // ── NVML, for the NVLink health only ─────────────────────────────────────
  // Optional: without it the NVLink figures are omitted (and a gate on them
  // fails closed); the soak itself does not need NVML.
  nvmlrt::Library nvml;
  std::string nvmlErr;
  const bool nvmlOpen = nvml.open(&nvmlErr);
  nvlinkhealth::Api api;
  if (nvmlOpen) {
    void *p = dlsym(nvml.handle, "nvmlDeviceGetNvLinkState");
    __builtin_memcpy(&api.state, &p, sizeof(api.state));
    p = dlsym(nvml.handle, "nvmlDeviceGetNvLinkErrorCounter");
    __builtin_memcpy(&api.counter, &p, sizeof(api.counter));
    api.fields = nvml.deviceGetFieldValues;
  } else {
    std::fprintf(stderr, "# NVML unavailable, NVLink health will be omitted: %s\n", nvmlErr.c_str());
  }
  nvmlrt::Session session(nvml);

  CudaBackend backend(n, api);
  if (nvmlOpen && session.ok() && nvml.deviceGetHandleByPciBusId != nullptr) {
    for (int d = 0; d < n; ++d) {
      nvmlrt::Device h = nullptr;
      if (!reps[d].busId.empty() && nvml.deviceGetHandleByPciBusId(reps[d].busId.c_str(), &h) == nvmlrt::kSuccess)
        backend.setNvml(d, h);
    }
  }

  // ── the soak ─────────────────────────────────────────────────────────────
  p2psoak::KernelWatch kmsg;
  kmsg.amd = false;
  double lastDrain = monotonicSeconds();
  const p2psoak::Result r = p2psoak::run(backend, n, cfg, monotonicSeconds, [&] {
    const double t = monotonicSeconds();
    if (t - lastDrain >= 5.0) {
      kmsg.drain();
      lastDrain = t;
    }
  });
  if (r.outcome == p2psoak::Result::Skip) return p2psoak::finish(stdout, r.outcome, r.reason);

  p2psoak::printMetrics(stdout, r, &reps, visible, cfg);
  std::vector<nvlinkhealth::Window> links;
  if (r.measured) {
    links = backend.windows();
    nvlinkhealth::PrintNode(stdout, nvlinkhealth::Fold(links));
    for (int d = 0; d < n && d < static_cast<int>(links.size()); ++d) {
      if (links[d].got != nvlinkhealth::Got::Value) continue;
      reps[d].values["nvlink_links_down"] = links[d].down;
      reps[d].values["nvlink_links_slowed"] = links[d].slowed;
    }
  }
  const long fatal = kmsg.emit(stdout, busIds);
  if (r.measured) {
    std::fputs(p2psoak::renderTelemetry(r).c_str(), stdout);
    std::fputs(devices::renderPerDeviceArtifact(reps).c_str(), stdout);
    std::vector<std::string> ids;
    for (const auto &rep : reps) ids.push_back(rep.busId);
    std::fputs(nvlinkhealth::RenderLinks(links, ids).c_str(), stdout);
  }
  if (r.outcome != p2psoak::Result::Pass) return p2psoak::finish(stdout, r.outcome, r.reason);
  if (fatal > 0)
    return p2psoak::finish(stdout, p2psoak::Result::Fail,
                           std::to_string(fatal) + " fatal kernel event(s) against a device under test during the "
                                                   "soak: " + kmsg.tally.FatalLabel());
  if (kmsg.sxidFatal() > 0)
    return p2psoak::finish(stdout, p2psoak::Result::Fail,
                           std::to_string(kmsg.sxidFatal()) + " fatal NVSwitch SXid event(s) during the soak: " +
                               kmsg.tally.SXidLabel());
  return p2psoak::finish(stdout, p2psoak::Result::Pass, "");
}
