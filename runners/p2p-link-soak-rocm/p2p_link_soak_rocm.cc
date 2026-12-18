// p2p_link_soak_rocm.cc — the "p2p-link-soak" TestKind on AMD: sustained
// GPU-to-GPU traffic over every XGMI/Infinity Fabric (or PCIe) peer link of
// the node, judged per directed link. Selected per node through
// spec.runner.imagesByVendor ({vendor: amd}), never as a kind of its own.
//
// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.
//
// This file is original work licensed under Apache-2.0 and uses no third-party
// source. The soak, the windows, the aggregation and the verdict live in
// p2p_soak.h, shared byte-for-byte with runners/p2p-link-soak; this file is
// only the HIP backend: peer access, the copies (hipMemcpyPeerAsync, so the
// SDMA engines drive the link), the on-device pattern fill and verify, and the
// XGMI error counters read from the amdgpu RAS sysfs (xgmi_ras.h).

#include <hip/hip_runtime.h>

#include <cstdio>
#include <cstdlib>
#include <ctime>
#include <string>
#include <vector>

#include "amd_ras.h"
#include "device_fold.h"
#include "gfx_offload.h"
#include "p2p_soak.h"
#include "xgmi_ras.h"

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

std::string hipWhy(const char *what, hipError_t e) {
  return std::string(what) + ": " + hipGetErrorName(e) + " (" + hipGetErrorString(e) + ")";
}

double monotonicSeconds() {
  timespec ts{};
  clock_gettime(CLOCK_MONOTONIC, &ts);
  return static_cast<double>(ts.tv_sec) + static_cast<double>(ts.tv_nsec) / 1e9;
}

std::string sysfsRoot() {
  const char *r = std::getenv("BURNIN_SYSFS_ROOT");
  return (r != nullptr && *r != '\0') ? std::string(r) : std::string("/sys");
}

class HipBackend : public p2psoak::Backend {
 public:
  struct Dev {
    uint32_t *send = nullptr;
    uint32_t *recv = nullptr;
    unsigned long long *bad = nullptr;
    hipStream_t stream = nullptr;
    hipEvent_t start = nullptr, stop = nullptr;
    std::filesystem::path card;
  };

  explicit HipBackend(int n) : devs_(n) {}

  ~HipBackend() override {
    for (size_t d = 0; d < devs_.size(); ++d) {
      auto &x = devs_[d];
      if (hipSetDevice(static_cast<int>(d)) != hipSuccess) continue;
      if (x.send) (void)hipFree(x.send);
      if (x.recv) (void)hipFree(x.recv);
      if (x.bad) (void)hipFree(x.bad);
      if (x.start) (void)hipEventDestroy(x.start);
      if (x.stop) (void)hipEventDestroy(x.stop);
      if (x.stream) (void)hipStreamDestroy(x.stream);
    }
  }

  void setCard(int d, const std::filesystem::path &card) { devs_[d].card = card; }

  bool peerAccess(int src, int dst, bool *possible, std::string *err) override {
    int can = 0;
    const hipError_t e = hipDeviceCanAccessPeer(&can, src, dst);
    if (e != hipSuccess) return fail(err, hipWhy("hipDeviceCanAccessPeer", e));
    *possible = can != 0;
    return true;
  }

  bool enablePeer(int src, int dst, std::string *err) override {
    hipError_t e = hipSetDevice(src);
    if (e != hipSuccess) return fail(err, hipWhy("hipSetDevice", e));
    e = hipDeviceEnablePeerAccess(dst, 0);
    if (e == hipErrorPeerAccessAlreadyEnabled) {
      (void)hipGetLastError();  // not sticky; clear it
      return true;
    }
    if (e != hipSuccess) return fail(err, hipWhy("hipDeviceEnablePeerAccess", e));
    return true;
  }

  bool prepare(int dev, size_t bytes, std::string *err) override {
    auto &x = devs_[dev];
    bytes_ = bytes;
    hipError_t e;
    if ((e = hipSetDevice(dev)) != hipSuccess) return fail(err, hipWhy("hipSetDevice", e));
    if ((e = hipStreamCreateWithFlags(&x.stream, hipStreamNonBlocking)) != hipSuccess)
      return fail(err, hipWhy("hipStreamCreate", e));
    if ((e = hipEventCreate(&x.start)) != hipSuccess || (e = hipEventCreate(&x.stop)) != hipSuccess)
      return fail(err, hipWhy("hipEventCreate", e));
    if ((e = hipMalloc(&x.send, bytes)) != hipSuccess) return fail(err, hipWhy("hipMalloc(send)", e));
    if ((e = hipMalloc(&x.recv, bytes)) != hipSuccess) return fail(err, hipWhy("hipMalloc(recv)", e));
    if ((e = hipMalloc(&x.bad, sizeof(unsigned long long))) != hipSuccess)
      return fail(err, hipWhy("hipMalloc(count)", e));
    fillPattern<<<kBlocks, kThreads, 0, x.stream>>>(x.send, bytes / sizeof(uint32_t), dev);
    if ((e = hipGetLastError()) != hipSuccess) return fail(err, hipWhy("fillPattern launch", e));
    if ((e = hipStreamSynchronize(x.stream)) != hipSuccess) return fail(err, hipWhy("fillPattern", e));
    return true;
  }

  bool clear(int dst, std::string *err) override {
    auto &x = devs_[dst];
    hipError_t e;
    if ((e = hipSetDevice(dst)) != hipSuccess) return fail(err, hipWhy("hipSetDevice", e));
    if ((e = hipMemsetAsync(x.recv, 0, bytes_, x.stream)) != hipSuccess) return fail(err, hipWhy("hipMemsetAsync", e));
    if ((e = hipStreamSynchronize(x.stream)) != hipSuccess) return fail(err, hipWhy("clear", e));
    return true;
  }

  bool copy(int src, int dst, size_t bytes, int reps, double *seconds, std::string *err) override {
    auto &s = devs_[src];
    hipError_t e;
    if ((e = hipSetDevice(src)) != hipSuccess) return fail(err, hipWhy("hipSetDevice", e));
    if ((e = hipEventRecord(s.start, s.stream)) != hipSuccess) return fail(err, hipWhy("hipEventRecord", e));
    for (int i = 0; i < reps; ++i) {
      e = hipMemcpyPeerAsync(devs_[dst].recv, dst, s.send, src, bytes, s.stream);
      if (e != hipSuccess) return fail(err, hipWhy("hipMemcpyPeerAsync", e));
    }
    if ((e = hipEventRecord(s.stop, s.stream)) != hipSuccess) return fail(err, hipWhy("hipEventRecord", e));
    if ((e = hipEventSynchronize(s.stop)) != hipSuccess) return fail(err, hipWhy("peer copy", e));
    float ms = 0;
    if ((e = hipEventElapsedTime(&ms, s.start, s.stop)) != hipSuccess)
      return fail(err, hipWhy("hipEventElapsedTime", e));
    *seconds = static_cast<double>(ms) / 1e3;
    return true;
  }

  bool verify(int src, int dst, size_t bytes, unsigned long long *mismatches, std::string *err) override {
    auto &x = devs_[dst];
    hipError_t e;
    if ((e = hipSetDevice(dst)) != hipSuccess) return fail(err, hipWhy("hipSetDevice", e));
    if ((e = hipMemsetAsync(x.bad, 0, sizeof(unsigned long long), x.stream)) != hipSuccess)
      return fail(err, hipWhy("hipMemsetAsync", e));
    countMismatches<<<kBlocks, kThreads, 0, x.stream>>>(x.recv, bytes / sizeof(uint32_t), src, x.bad);
    if ((e = hipGetLastError()) != hipSuccess) return fail(err, hipWhy("verify launch", e));
    unsigned long long host = 0;
    if ((e = hipMemcpyAsync(&host, x.bad, sizeof(host), hipMemcpyDeviceToHost, x.stream)) != hipSuccess)
      return fail(err, hipWhy("hipMemcpyAsync", e));
    if ((e = hipStreamSynchronize(x.stream)) != hipSuccess) return fail(err, hipWhy("verify", e));
    *mismatches = host;
    return true;
  }

  p2psoak::ErrorSnapshot errors(int dev) override { return xgmiras::Read(devs_[dev].card); }

 private:
  static bool fail(std::string *err, const std::string &why) {
    *err = why;
    return false;
  }

  std::vector<Dev> devs_;
  size_t bytes_ = 0;
};

}  // namespace

// finish prints the RAS deltas as evidence on every path (a no-op once the pass
// path has printed and judged them), then the marker.
static int finish(p2psoak::Result::Outcome o, const std::string &reason) {
  amdras::process().Close(stdout, nullptr);
  return p2psoak::finish(stdout, o, reason);
}

int main() {
  // RAS per block around the whole run (amd_ras.h, #953): a ue or de rise on a
  // card this pod drove is a measured fault, so it turns a pass into a Fail.
  amdras::process().Open();
  p2psoak::Config cfg;
  std::string err;
  if (!p2psoak::configFromEnv(&cfg, &err)) return finish(p2psoak::Result::Error, err);

  // ── which devices ─────────────────────────────────────────────────────────
  int visible = 0;
  const hipError_t ce = hipGetDeviceCount(&visible);
  if (ce == hipErrorNoDevice) {
    visible = 0;
  } else if (ce != hipSuccess) {
    return finish(p2psoak::Result::Error, hipWhy("hipGetDeviceCount", ce));
  }
  const devices::Budget budget = devices::parseBudget(std::getenv("BURNIN_RESOURCE_LIMITS"), devices::amdResources());
  const devices::Plan plan = devices::planIteration(visible, budget, devices::parseExpected(std::getenv(devices::kExpectedEnv)));
  if (plan.outcome == devices::Plan::Fail) return finish(p2psoak::Result::Fail, plan.message);
  if (plan.outcome == devices::Plan::Skip) return finish(p2psoak::Result::Skip, plan.message);
  if (plan.outcome == devices::Plan::Error) return finish(p2psoak::Result::Error, plan.message);
  const int n = plan.count;

  HipBackend backend(n);
  std::vector<devices::DeviceReport> reps(n);
  std::vector<std::string> busIds;
  for (int d = 0; d < n; ++d) {
    reps[d].index = d;
    hipDeviceProp_t prop{};
    if (hipGetDeviceProperties(&prop, d) != hipSuccess)
      return finish(p2psoak::Result::Error,
                             "could not read HIP device properties for device " + std::to_string(d));
    reps[d].name = prop.name;
    reps[d].computeCap = prop.gcnArchName;
    reps[d].identityRead = true;
    // #564: refused BEFORE the first launch — see gfx_offload.h for why after
    // is too late.
    if (const std::string why = gfxoffload::refusal(gfxoffload::kBuiltTargets, prop.gcnArchName); !why.empty())
      return finish(p2psoak::Result::Error, "device " + std::to_string(d) + ": " + why);
    char bus[32];
    std::snprintf(bus, sizeof(bus), "%04x:%02x:%02x.0", static_cast<unsigned>(prop.pciDomainID),
                  static_cast<unsigned>(prop.pciBusID), static_cast<unsigned>(prop.pciDeviceID));
    reps[d].busId = bus;
    busIds.push_back(bus);
    const auto card = xgmiras::CardDevice(sysfsRoot(), bus);
    if (card.empty())
      std::fprintf(stderr, "# no amdgpu sysfs card matches device %d (%s); its XGMI counters will be omitted\n", d,
                   bus);
    backend.setCard(d, card);
  }

  // ── the soak ─────────────────────────────────────────────────────────────
  p2psoak::KernelWatch kmsg;
  kmsg.amd = true;
  double lastDrain = monotonicSeconds();
  const p2psoak::Result r = p2psoak::run(backend, n, cfg, monotonicSeconds, [&] {
    const double t = monotonicSeconds();
    if (t - lastDrain >= 5.0) {
      kmsg.drain();
      lastDrain = t;
    }
  });
  if (r.outcome == p2psoak::Result::Skip) return finish(r.outcome, r.reason);

  p2psoak::printMetrics(stdout, r, &reps, visible, cfg);
  const long fatal = kmsg.emit(stdout, busIds);
  if (r.measured) {
    std::fputs(p2psoak::renderTelemetry(r).c_str(), stdout);
    std::fputs(devices::renderPerDeviceArtifact(reps).c_str(), stdout);
  }
  if (r.outcome != p2psoak::Result::Pass) return finish(r.outcome, r.reason);
  if (fatal > 0)
    return finish(p2psoak::Result::Fail,
                           std::to_string(fatal) + " fatal kernel event(s) against a device under test during the "
                                                   "soak: " + kmsg.tally.FatalLabel());
  // The shared watch's NVSwitch count, failed on as the NVIDIA build does; an
  // AMD node has no NVSwitch, so this is the fail-closed reading of a line
  // nothing here expects.
  if (kmsg.sxidFatal() > 0)
    return finish(p2psoak::Result::Fail, std::to_string(kmsg.sxidFatal()) +
                                             " fatal NVSwitch SXid event(s) during the soak: " +
                                             kmsg.tally.SXidLabel());
  if (std::string why; amdras::process().Close(stdout, &why)) return finish(p2psoak::Result::Fail, why);
  return finish(p2psoak::Result::Pass, "");
}
