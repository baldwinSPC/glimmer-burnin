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
//   0000:01:00.0  every read answers: 45 C on the die, 58 C at the hotspot
//                 (NVML_TEMPERATURE_GPU_MAX), 120500 mW, ECC on, 3 corrected and
//                 1 uncorrected volatile errors, a remap pending, PCIe 4 of 5
//                 and x8 of x16.
//   0000:02:00.0  no ECC subsystem and no die or hotspot sensor (NOT_SUPPORTED),
//                 and a power read that finds the GPU lost.
// Any other bus id is NOT_FOUND. Built with -DNO_INIT it lacks nvmlInit, and
// with -DINIT_FAILS its nvmlInit answers DRIVER_NOT_LOADED. Built with
// -DNO_GPU_MAX it is a driver older than NVML v615: it does not know sensor 1
// and answers INVALID_ARGUMENT, as NVML documents for an unknown sensorType.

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
  case 2: return "Invalid Argument";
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
#ifdef NO_GPU_MAX
  if (sensor != 0) return 2;
#else
  if (sensor != 0 && sensor != 1) return 2;
#endif
  if (dev(d) != 1) return 3;
  *t = sensor == 0 ? 45 : 58;
  return 0;
}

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
