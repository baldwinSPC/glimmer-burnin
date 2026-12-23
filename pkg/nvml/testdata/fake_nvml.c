// fake_nvml.c — a stand-in libnvidia-ml for pkg/nvml's loader test. TEST ONLY:
// never shipped. lib_cgo_test.go compiles it into a temp directory
//
//   cc -shared -fPIC -o libnvidia-ml.so.1 fake_nvml.c
//
// and points the loader at it, so the dlopen, the dlsym fallbacks and the
// calling conventions in lib_cgo.go run against the published ABI shapes
// (nvmlReturn_t is an int, nvmlDevice_t an opaque pointer) on a machine with
// no NVIDIA driver.
//
// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.
//
// Two devices:
//   0000:01:00.0  every read answers: 45 C, memory 62 C, 120500 mW, ECC on, 3
//                 corrected and 1 uncorrected volatile errors, a remap
//                 pending, PCIe 4 of 5 and x8 of x16.
//   0000:02:00.0  no ECC subsystem and no temperature sensors (NOT_SUPPORTED),
//                 and a power read that finds the GPU lost.
// Any other bus id is NOT_FOUND. Built with -DNO_INIT it lacks nvmlInit, and
// with -DINIT_FAILS its nvmlInit answers DRIVER_NOT_LOADED. For
// nvmlDeviceGetFieldValues, -DNO_FIELDS leaves it out, -DFIELDS_FAIL makes the
// whole call find the GPU lost, -DFIELD_UNTOUCHED makes it succeed without
// filling the value in, and -DFIELD_TYPE_UNKNOWN tags the value with a type no
// header defines.

#include <string.h>

typedef void *nvmlDevice_t;

#ifndef NO_INIT
int nvmlInit_v2(void) {
#ifdef INIT_FAILS
  return 9;
#else
  return 0;
#endif
}
#endif

const char *nvmlErrorString(int r) {
  switch (r) {
  case 0: return "Success";
  case 3: return "Not Supported";
  case 6: return "Not Found";
  case 9: return "Driver Not Loaded";
  case 15: return "GPU is lost";
  }
  return "Unknown Error";
}

static int dev(nvmlDevice_t d) { return (int)(unsigned long)d; }

// Only the unversioned name, so the _v2 lookup has to fall back.
int nvmlDeviceGetHandleByPciBusId(const char *id, nvmlDevice_t *d) {
  if (strcmp(id, "0000:01:00.0") == 0) { *d = (nvmlDevice_t)1; return 0; }
  if (strcmp(id, "0000:02:00.0") == 0) { *d = (nvmlDevice_t)2; return 0; }
  return 6;
}

int nvmlDeviceGetTemperature(nvmlDevice_t d, int sensor, unsigned int *t) {
  if (sensor != 0) return 2;
  if (dev(d) != 1) return 3;
  *t = 45;
  return 0;
}

#ifndef NO_FIELDS
typedef struct {
  unsigned int fieldId, scopeId;
  long long timestamp, latencyUsec;
  int valueType, nvmlReturn;
  union { double dVal; unsigned int uiVal; unsigned long long ullVal; } value;
} nvmlFieldValue_t;

int nvmlDeviceGetFieldValues(nvmlDevice_t d, int n, nvmlFieldValue_t *v) {
#ifdef FIELDS_FAIL
  return 15;
#endif
#ifdef FIELD_UNTOUCHED
  return 0;
#endif
  for (int i = 0; i < n; i++) {
    v[i].nvmlReturn = v[i].fieldId != 82 ? 2 : dev(d) != 1 ? 3 : 0;
    v[i].valueType = 1;
#ifdef FIELD_TYPE_UNKNOWN
    v[i].valueType = 42;
#endif
    v[i].value.uiVal = 62;
  }
  return 0;
}
#endif

int nvmlDeviceGetPowerUsage(nvmlDevice_t d, unsigned int *mw) {
  if (dev(d) != 1) return 15;
  *mw = 120500;
  return 0;
}

int nvmlDeviceGetEccMode(nvmlDevice_t d, unsigned int *cur, unsigned int *pending) {
  if (dev(d) != 1) return 3;
  *cur = 1;
  *pending = 1;
  return 0;
}

int nvmlDeviceGetTotalEccErrors(nvmlDevice_t d, int type, int counter, unsigned long long *n) {
  if (dev(d) != 1) return 3;
  if (counter != 0) return 2; // only the volatile counter is asked for
  *n = type == 0 ? 3 : 1;
  return 0;
}

int nvmlDeviceGetRemappedRows(nvmlDevice_t d, unsigned int *corr, unsigned int *unc,
                              unsigned int *pending, unsigned int *failure) {
  if (dev(d) != 1) return 3;
  *corr = 2;
  *unc = 1;
  *pending = 1;
  *failure = 0;
  return 0;
}

int nvmlDeviceGetCurrPcieLinkGeneration(nvmlDevice_t d, unsigned int *v) { *v = 4; (void)d; return 0; }
int nvmlDeviceGetMaxPcieLinkGeneration(nvmlDevice_t d, unsigned int *v) { *v = 5; (void)d; return 0; }
int nvmlDeviceGetCurrPcieLinkWidth(nvmlDevice_t d, unsigned int *v) { *v = 8; (void)d; return 0; }
int nvmlDeviceGetMaxPcieLinkWidth(nvmlDevice_t d, unsigned int *v) { *v = 16; (void)d; return 0; }
