// fake_nvml.c — a stand-in libnvidia-ml for the F9 spikes' tests. SPIKE CODE.
//
// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.
//
// Exports the handful of NVML entry points the gpu-burn harness spike and the
// node sampler spike resolve with dlopen/dlsym, with the published ABI shapes
// (nvmlReturn_t is an int, nvmlDevice_t an opaque pointer). It exists so that
// the "NVML loaded" path of both spikes runs on a machine with no NVIDIA
// driver, and so that the Go and Rust samplers can be checked against the SAME
// library. It is never shipped; the tests compile it into a temp directory:
//
//   cc -shared -fPIC -o libfake-nvml.so fake_nvml.c
//
// Behaviour is driven by environment variables read at call time:
//   FAKE_NVML_DEVICES    device count (default 1)
//   FAKE_NVML_ECC        unsupported | enabled | error (default unsupported)
//   FAKE_NVML_ECC_STEP   added to the volatile ECC total on every read (default 0)
//   FAKE_NVML_MIG        1 = MIG enabled on every device (default 0)
//   FAKE_NVML_UTIL       GPU utilisation percent (default 100)
//   FAKE_NVML_TEMP       temperature in C (default 65; device i reads +i)
//   FAKE_NVML_POWER_MW   power draw in mW (default 250000)

#include <stdio.h>
#include <stdlib.h>
#include <string.h>

typedef void *nvmlDevice_t;
typedef struct {
  unsigned int gpu;
  unsigned int memory;
} nvmlUtilization_t;

static long envl(const char *name, long dflt) {
  const char *v = getenv(name);
  return (v == NULL || *v == '\0') ? dflt : strtol(v, NULL, 10);
}

static int devIndex(nvmlDevice_t d) { return (int)((unsigned long)d) - 1; }

static unsigned long long eccTotal;

int nvmlInit_v2(void) { return 0; }
int nvmlShutdown(void) { return 0; }
const char *nvmlErrorString(int r) { return r == 0 ? "Success" : "Fake NVML error"; }

int nvmlSystemGetDriverVersion(char *buf, unsigned int len) {
  snprintf(buf, len, "%s", "999.99-fake");
  return 0;
}

int nvmlDeviceGetCount_v2(unsigned int *count) {
  *count = (unsigned int)envl("FAKE_NVML_DEVICES", 1);
  return 0;
}

int nvmlDeviceGetHandleByIndex_v2(unsigned int i, nvmlDevice_t *d) {
  if ((long)i >= envl("FAKE_NVML_DEVICES", 1)) return 2; // INVALID_ARGUMENT
  *d = (nvmlDevice_t)(unsigned long)(i + 1);
  return 0;
}

// Bus ids are "00000000:XX:00.0" with XX = index + 1, matching the CPU kernel
// stub's identity so a handle resolves by bus id the way it does on hardware.
int nvmlDeviceGetHandleByPciBusId_v2(const char *bus, nvmlDevice_t *d) {
  unsigned int dom = 0, b = 0;
  if (sscanf(bus, "%8x:%2x", &dom, &b) != 2 || b == 0) return 2;
  return nvmlDeviceGetHandleByIndex_v2(b - 1, d);
}

int nvmlDeviceGetName(nvmlDevice_t d, char *buf, unsigned int len) {
  snprintf(buf, len, "Fake GPU %d", devIndex(d));
  return 0;
}

int nvmlDeviceGetClockInfo(nvmlDevice_t d, int type, unsigned int *mhz) {
  (void)d;
  *mhz = type == 2 ? 5000u : 1800u; // mem : sm
  return 0;
}

int nvmlDeviceGetMaxClockInfo(nvmlDevice_t d, int type, unsigned int *mhz) {
  (void)d;
  *mhz = type == 2 ? 5000u : 2000u;
  return 0;
}

int nvmlDeviceGetTemperature(nvmlDevice_t d, int sensor, unsigned int *c) {
  (void)sensor;
  *c = (unsigned int)(envl("FAKE_NVML_TEMP", 65) + devIndex(d));
  return 0;
}

int nvmlDeviceGetPowerUsage(nvmlDevice_t d, unsigned int *mw) {
  (void)d;
  *mw = (unsigned int)envl("FAKE_NVML_POWER_MW", 250000);
  return 0;
}

int nvmlDeviceGetUtilizationRates(nvmlDevice_t d, nvmlUtilization_t *u) {
  (void)d;
  u->gpu = (unsigned int)envl("FAKE_NVML_UTIL", 100);
  u->memory = 40;
  return 0;
}

int nvmlDeviceGetMigMode(nvmlDevice_t d, unsigned int *cur, unsigned int *pending) {
  (void)d;
  *cur = *pending = (unsigned int)envl("FAKE_NVML_MIG", 0);
  return 0;
}

int nvmlDeviceGetEccMode(nvmlDevice_t d, unsigned int *cur, unsigned int *pending) {
  (void)d;
  const char *m = getenv("FAKE_NVML_ECC");
  if (m == NULL || strcmp(m, "unsupported") == 0) return 3; // NOT_SUPPORTED
  if (strcmp(m, "error") == 0) return 999;                  // UNKNOWN
  *cur = *pending = 1;
  return 0;
}

int nvmlDeviceGetTotalEccErrors(nvmlDevice_t d, int type, int counter, unsigned long long *n) {
  (void)d;
  (void)counter;
  if (type == 0) eccTotal += (unsigned long long)envl("FAKE_NVML_ECC_STEP", 0);
  *n = type == 0 ? eccTotal : 0;
  return 0;
}
