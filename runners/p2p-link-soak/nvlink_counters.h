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
// The NVML ABI used, with its published values (nvml.h from the NVML 13.5.37
// development archive, https://developer.download.nvidia.com/compute/cuda/redist/cuda_nvml_dev/):
//
//   nvmlReturn_t nvmlDeviceGetNvLinkState(nvmlDevice_t, unsigned int link,
//                                         nvmlEnableState_t *isActive);
//   nvmlReturn_t nvmlDeviceGetNvLinkErrorCounter(nvmlDevice_t, unsigned int link,
//                                                nvmlNvLinkErrorCounter_t,
//                                                unsigned long long *value);
//   nvmlReturn_t nvmlDeviceGetFieldValues(nvmlDevice_t, int valuesCount,
//                                         nvmlFieldValue_t *values);
//
//   NVML_NVLINK_MAX_LINKS 36 (it was 18 before the NVML 13 headers; a link
//   index past the device's last answers INVALID_ARGUMENT, so walking 36 is
//   safe on an 18-link part); NVML_SUCCESS 0, NVML_ERROR_INVALID_ARGUMENT 2,
//   NVML_ERROR_NOT_SUPPORTED 3; NVML_FEATURE_ENABLED 1; legacy counters
//   DL_REPLAY 0, DL_RECOVERY 1, DL_CRC_FLIT 2, DL_CRC_DATA 3, DL_ECC_DATA 4.
//
// BLACKWELL (NVLink 5). The header marks the legacy data-link counters
// "unsupported for Blackwell+" and names the NVML_FI_DEV_NVLINK_COUNT_* field
// ids as the replacement, each read per link with the link in scopeId. When the
// legacy counters are supported on no active link, Read falls back to the
// error-class NVLink 5 fields:
//
//   206 MALFORMED_PACKET_ERRORS  207 BUFFER_OVERRUN_ERRORS  208 RCV_ERRORS
//   209 RCV_REMOTE_ERRORS        210 RCV_GENERAL_ERRORS
//   211 LOCAL_LINK_INTEGRITY_ERRORS  212 XMIT_DISCARDS
//   215 LINK_RECOVERY_EVENTS (up -> recovery, whatever the outcome)
//
// SYMBOL_ERRORS (221) and EFFECTIVE_ERRORS (219) are left out on purpose: they
// count errors the link's FEC absorbs, which a healthy link raises at a rate
// nobody here has measured, and folding them into one sum would hide a real
// packet error under that noise. The *_BER fields are encoded exponents, not
// counts. A field id the driver does not know answers INVALID_ARGUMENT and,
// like NOT_SUPPORTED, is skipped.
//
#ifndef GLIMMER_BURNIN_NVLINK_COUNTERS_H
#define GLIMMER_BURNIN_NVLINK_COUNTERS_H

#include "p2p_soak.h"

namespace nvlinkctr {

constexpr unsigned kMaxLinks = 36;
constexpr int kSuccess = 0;
constexpr int kErrorInvalidArgument = 2;
constexpr int kErrorNotSupported = 3;
constexpr unsigned kFeatureEnabled = 1;
constexpr int kCounters[] = {0, 1, 2, 3, 4};  // replay, recovery, CRC flit, CRC data, ECC data

constexpr unsigned kNvLink5Fields[] = {206, 207, 208, 209, 210, 211, 212, 215};
constexpr int kFieldCount = sizeof(kNvLink5Fields) / sizeof(kNvLink5Fields[0]);

// nvmlFieldValue_t and nvmlValue_t, restated so this header needs no NVML
// header (nvml_dynamic.h's FieldValue is the same layout; both assert it).
union FieldScalar {
  double dVal;
  int siVal;
  unsigned int uiVal;
  unsigned long ulVal;
  unsigned long long ullVal;
  long long sllVal;
  unsigned short usVal;
};
struct FieldValue {
  unsigned int fieldId;
  unsigned int scopeId;
  long long timestamp;
  long long latencyUsec;
  int valueType;  // nvmlValueType_t: 0 double, 1 uint, 2 ulong, 3 ull, 4 sll, 5 int, 6 ushort
  int nvmlReturn;
  FieldScalar value;
};
static_assert(sizeof(FieldValue) == 40, "nvmlFieldValue_t is 40 bytes on LP64");

typedef int (*StateFn)(void *device, unsigned link, unsigned *isActive);
typedef int (*CounterFn)(void *device, unsigned link, int counter, unsigned long long *value);
typedef int (*FieldsFn)(void *device, int count, FieldValue *values);

// fieldCount decodes one successful field as a count, or returns false for a
// value type a count cannot be (a double, or a negative signed value).
inline bool fieldCount(const FieldValue &f, unsigned long long *out) {
  switch (f.valueType) {
    case 1: *out = f.value.uiVal; return true;
    case 2: *out = f.value.ulVal; return true;
    case 3: *out = f.value.ullVal; return true;
    case 4: if (f.value.sllVal < 0) return false; *out = static_cast<unsigned long long>(f.value.sllVal); return true;
    case 5: if (f.value.siVal < 0) return false; *out = static_cast<unsigned long long>(f.value.siVal); return true;
    case 6: *out = f.value.usVal; return true;
    default: return false;
  }
}

// readFields sums the NVLink 5 error fields over the given active links.
// Returns false (Unknown) on any failure other than "not supported";
// *supported counts the fields that answered.
inline bool readFields(void *device, FieldsFn fields, const unsigned *links, int nlinks,
                       int *supported, unsigned long long *sum) {
  for (int i = 0; i < nlinks; ++i) {
    FieldValue v[kFieldCount];
    for (int k = 0; k < kFieldCount; ++k) {
      v[k] = FieldValue{};
      v[k].fieldId = kNvLink5Fields[k];
      v[k].scopeId = links[i];
    }
    const int rc = fields(device, kFieldCount, v);
    if (rc == kErrorNotSupported) continue;
    if (rc != kSuccess) return false;
    for (int k = 0; k < kFieldCount; ++k) {
      if (v[k].nvmlReturn == kErrorNotSupported || v[k].nvmlReturn == kErrorInvalidArgument) continue;
      if (v[k].nvmlReturn != kSuccess) return false;
      unsigned long long n = 0;
      if (!fieldCount(v[k], &n)) return false;
      (*supported)++;
      *sum += n;
    }
  }
  return true;
}

// Read sums every counter over every active link of one device: the legacy
// data-link counters where the driver supports them, else the NVLink 5 fields
// when fields is non-null.
inline p2psoak::Counter Read(void *device, StateFn state, CounterFn counter, FieldsFn fields = nullptr) {
  p2psoak::Counter out;
  if (device == nullptr || state == nullptr || counter == nullptr) return out;  // Unknown
  unsigned activeLinks[kMaxLinks];
  int active = 0;
  int supported = 0;
  unsigned long long sum = 0;
  for (unsigned link = 0; link < kMaxLinks; ++link) {
    unsigned on = 0;
    const int rc = state(device, link, &on);
    if (rc == kErrorNotSupported || rc == kErrorInvalidArgument) continue;  // not an NVLink, or past the last
    if (rc != kSuccess) return out;
    if (on != kFeatureEnabled) continue;
    activeLinks[active++] = link;
    for (int c : kCounters) {
      unsigned long long v = 0;
      const int crc = counter(device, link, c, &v);
      // With a valid device and an active link, INVALID_ARGUMENT can only be
      // the counter itself: a driver that no longer knows it.
      if (crc == kErrorNotSupported || crc == kErrorInvalidArgument) continue;
      if (crc != kSuccess) return out;
      supported++;
      sum += v;
    }
  }
  if (active > 0 && supported == 0 && fields != nullptr) {
    if (!readFields(device, fields, activeLinks, active, &supported, &sum)) return out;  // Unknown
  }
  if (active == 0 || supported == 0) {
    out.state = p2psoak::CounterState::Absent;
    return out;
  }
  out.state = p2psoak::CounterState::Value;
  out.value = sum;
  return out;
}

// ActiveLinks counts one device's NVLinks that are up. Value is that count,
// zero included (a part whose links all exist but none is up); Absent when no
// link index answers at all (a PCIe part); Unknown when a state query fails.
inline p2psoak::Counter ActiveLinks(void *device, StateFn state) {
  p2psoak::Counter out;
  if (device == nullptr || state == nullptr) return out;  // Unknown
  int exists = 0;
  unsigned long long up = 0;
  for (unsigned link = 0; link < kMaxLinks; ++link) {
    unsigned on = 0;
    const int rc = state(device, link, &on);
    if (rc == kErrorNotSupported || rc == kErrorInvalidArgument) continue;
    if (rc != kSuccess) return out;
    exists++;
    if (on == kFeatureEnabled) up++;
  }
  if (exists == 0) {
    out.state = p2psoak::CounterState::Absent;
    return out;
  }
  out.state = p2psoak::CounterState::Value;
  out.value = up;
  return out;
}

}  // namespace nvlinkctr

#endif  // GLIMMER_BURNIN_NVLINK_COUNTERS_H
