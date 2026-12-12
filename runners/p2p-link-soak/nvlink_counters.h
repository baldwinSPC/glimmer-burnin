// nvlink_counters.h — one device's NVLink error counters through NVML, folded
// into the three answers p2p_soak.h prints (a number, n/a, or omitted).
//
// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.
//
// Free of CUDA and of the NVML header: the two entry points arrive as function
// pointers (resolved with dlsym from the driver's libnvidia-ml.so.1 by the
// runner, see nvml_dynamic.h for why nothing is linked), so
// nvlink_counters_test.cc drives every branch with fakes.
//
// The NVML ABI used, with its published values:
//
//   nvmlReturn_t nvmlDeviceGetNvLinkState(nvmlDevice_t, unsigned int link,
//                                         nvmlEnableState_t *isActive);
//   nvmlReturn_t nvmlDeviceGetNvLinkErrorCounter(nvmlDevice_t, unsigned int link,
//                                                nvmlNvLinkErrorCounter_t,
//                                                unsigned long long *value);
//
//   NVML_NVLINK_MAX_LINKS 18; NVML_SUCCESS 0, NVML_ERROR_INVALID_ARGUMENT 2,
//   NVML_ERROR_NOT_SUPPORTED 3; NVML_FEATURE_ENABLED 1; counters
//   DL_REPLAY 0, DL_RECOVERY 1, DL_CRC_FLIT 2, DL_CRC_DATA 3, DL_ECC_DATA 4.
//
// THE ANSWERS
//   Value    at least one link is active and every supported counter on every
//            active link was read: their sum.
//   Absent   the driver positively says there is nothing to count: no link
//            is NVLink (every state query is NOT_SUPPORTED or out of range,
//            as on a PCIe part), or no counter is supported on any active
//            link (newer parts that moved the counters elsewhere in NVML).
//   Unknown  the library or a symbol is missing, or any query failed any
//            other way. The key is omitted and a gate on it fails closed.

#ifndef GLIMMER_BURNIN_NVLINK_COUNTERS_H
#define GLIMMER_BURNIN_NVLINK_COUNTERS_H

#include "p2p_soak.h"

namespace nvlinkctr {

constexpr unsigned kMaxLinks = 18;
constexpr int kSuccess = 0;
constexpr int kErrorInvalidArgument = 2;
constexpr int kErrorNotSupported = 3;
constexpr unsigned kFeatureEnabled = 1;
constexpr int kCounters[] = {0, 1, 2, 3, 4};  // replay, recovery, CRC flit, CRC data, ECC data

typedef int (*StateFn)(void *device, unsigned link, unsigned *isActive);
typedef int (*CounterFn)(void *device, unsigned link, int counter, unsigned long long *value);

// Read sums every counter over every active link of one device.
inline p2psoak::Counter Read(void *device, StateFn state, CounterFn counter) {
  p2psoak::Counter out;
  if (device == nullptr || state == nullptr || counter == nullptr) return out;  // Unknown
  int active = 0;
  int supported = 0;
  unsigned long long sum = 0;
  for (unsigned link = 0; link < kMaxLinks; ++link) {
    unsigned on = 0;
    const int rc = state(device, link, &on);
    if (rc == kErrorNotSupported || rc == kErrorInvalidArgument) continue;  // not an NVLink, or past the last
    if (rc != kSuccess) return out;
    if (on != kFeatureEnabled) continue;
    active++;
    for (int c : kCounters) {
      unsigned long long v = 0;
      const int crc = counter(device, link, c, &v);
      if (crc == kErrorNotSupported) continue;
      if (crc != kSuccess) return out;
      supported++;
      sum += v;
    }
  }
  if (active == 0 || supported == 0) {
    out.state = p2psoak::CounterState::Absent;
    return out;
  }
  out.state = p2psoak::CounterState::Value;
  out.value = sum;
  return out;
}

}  // namespace nvlinkctr

#endif  // GLIMMER_BURNIN_NVLINK_COUNTERS_H
