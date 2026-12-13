// hplmxp_watch.h — the NVML half of the NVIDIA hpl-mxp solver's `watch` mode,
// free of CUDA.
//
// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.
//
// `hpl-mxp-solver watch` samples every allocated device's power and temperature
// for the length of the solve window and prints the worst device, folded through
// device_fold.h. Which devices those are is CUDA's to say (hpl_mxp.cu's runWatch
// enumerates them and reads each one's PCI bus id); everything after that — open
// NVML, resolve a handle by bus id, read power and temperature, decide what is
// printed and what is omitted — is here, written so that a plain C++ compiler
// builds it. runners/hplmxpwatch_test.go compiles it against a stand-in
// libnvidia-ml.so.1 (runners/fakenvml_test.go) and drives the fail-closed cases
// no GPU-less host could otherwise reach: a driver that is missing, refuses
// nvmlInit, lacks a required entry point, answers every read with an error, has
// lost the device, or knows no device at the runtime's address.
//
// THE RULE: a reading the driver did not give is OMITTED, never printed as 0 and
// never as n/a. A device whose reads all failed is simply absent from the fold
// (device_fold.h: an absent contribution is an omission); a board on which no
// device answered prints none of the three keys, so a gate on any of them fails
// closed.

#ifndef GLIMMER_BURNIN_HPLMXP_WATCH_H
#define GLIMMER_BURNIN_HPLMXP_WATCH_H

#include <cstdio>
#include <iterator>
#include <string>
#include <vector>

#include "device_fold.h"
#include "nvml_dynamic.h"

namespace hplmxp {

// The per-device fold of what `watch` measures. Every entry is a ceiling —
// the hottest, most power-hungry device describes the node — which is the
// registry's Aggregation for all three (runners/devicefold_test.go checks).
static const burnin::devices::FoldRule kDeviceFold[] = {
    {"power_draw_w", burnin::devices::Fold::Max},
    {"gpu_temp_c", burnin::devices::Fold::Max},
    {"mean_temp_under_load_c", burnin::devices::Fold::Max},
};

// NvmlWatch is one watch window over the devices in reps (their busId already
// read by the caller). Construct it, sample() on the period until the window
// ends, then report().
class NvmlWatch {
 public:
  explicit NvmlWatch(const std::vector<burnin::devices::DeviceReport> &reps) : w_(reps.size()) {
    std::string nvmlErr;
    haveNvml_ = nvml_.open(&nvmlErr);
    if (haveNvml_ && nvml_.init() != nvmlrt::kSuccess) {
      nvmlErr = "nvmlInit failed";
      haveNvml_ = false;
    }
    if (!haveNvml_) std::fprintf(stderr, "[hpl-mxp] watch: %s; power and temperature are omitted, not zero\n", nvmlErr.c_str());
    for (size_t d = 0; d < reps.size(); ++d) {
      // By PCI bus id, never by index: NVML's order and CUDA's need not agree.
      if (haveNvml_ && nvml_.deviceGetHandleByPciBusId != nullptr && !reps[d].busId.empty()) {
        if (nvml_.deviceGetHandleByPciBusId(reps[d].busId.c_str(), &w_[d].handle) != nvmlrt::kSuccess) w_[d].handle = nullptr;
      }
    }
  }

  NvmlWatch(const NvmlWatch &) = delete;
  NvmlWatch &operator=(const NvmlWatch &) = delete;

  // sample reads every resolved device once. A read the driver refuses leaves
  // that device's figure as it was: never a zero.
  void sample() {
    for (auto &x : w_) {
      if (x.handle == nullptr) continue;
      unsigned v = 0;
      if (nvml_.deviceGetPowerUsage != nullptr && nvml_.deviceGetPowerUsage(x.handle, &v) == nvmlrt::kSuccess) {
        const double watts = v / 1000.0;
        if (!x.havePower || watts > x.peakPowerW) x.peakPowerW = watts;
        x.havePower = true;
      }
      if (nvml_.deviceGetTemperature != nullptr &&
          nvml_.deviceGetTemperature(x.handle, nvmlrt::kTemperatureGpu, &v) == nvmlrt::kSuccess) {
        const double c = static_cast<double>(v);
        if (x.tempN == 0 || c > x.peakTempC) x.peakTempC = c;
        x.sumTempC += c;
        ++x.tempN;
      }
    }
  }

  // report writes what was read into reps, folds it, prints the folded keys
  // and device_fold.h's bookkeeping to out, and closes NVML.
  void report(std::vector<burnin::devices::DeviceReport> *reps, int visible, long windowS, std::FILE *out) {
    for (size_t d = 0; d < reps->size() && d < w_.size(); ++d) {
      if (w_[d].havePower) (*reps)[d].values["power_draw_w"] = w_[d].peakPowerW;
      if (w_[d].tempN > 0) {
        (*reps)[d].values["gpu_temp_c"] = w_[d].peakTempC;
        (*reps)[d].values["mean_temp_under_load_c"] = w_[d].sumTempC / static_cast<double>(w_[d].tempN);
      }
    }
    const std::vector<burnin::devices::FoldRule> rules(std::begin(kDeviceFold), std::end(kDeviceFold));
    const burnin::devices::Folded f = burnin::devices::fold(*reps, rules, "gpu_temp_c");
    for (const auto &kv : f.values) std::fprintf(out, "%s=%.1f\n", kv.first.c_str(), kv.second);
    burnin::devices::printFold(out, *reps, visible, windowS, burnin::devices::Concurrency::All, f, {}, false);
    std::fflush(out);
    if (haveNvml_) {
      nvml_.close();
      haveNvml_ = false;
    }
  }

 private:
  struct Watched {
    nvmlrt::Device handle = nullptr;
    double peakPowerW = 0;
    bool havePower = false;
    double peakTempC = 0, sumTempC = 0;
    long tempN = 0;
  };

  nvmlrt::Library nvml_;
  bool haveNvml_ = false;
  std::vector<Watched> w_;
};

}  // namespace hplmxp

#endif  // GLIMMER_BURNIN_HPLMXP_WATCH_H
