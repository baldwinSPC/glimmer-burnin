// kernel_cpu_stub.c — a CPU implementation of gb_kernel.h. SPIKE CODE (#696).
//
// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.
//
// It stands in for the CUDA kernel so that the Rust harness can be linked and
// its runner contract exercised on a machine with no nvcc and no GPU. It keeps
// the semantics that matter to the HOST: the same operand fill hash, a
// reference computed once and then compared bitwise against every later
// result, the same fault-injection placement, and the same counter block.
//
// Knobs (test-only):
//   GB_STUB_DEVICES   visible device count (default 1); "broken" makes the
//                     count call fail the way a missing driver does
//   GB_STUB_MAX_N     cap on the dimension actually computed (default 128),
//                     so a test does not spend minutes in an O(n^3) CPU loop
//   GB_STUB_NO_BUSID  1 = the bus id cannot be read

#include "gb_kernel.h"

#include <math.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <time.h>

static char lastError[256];

static int fail(const char *msg) {
  snprintf(lastError, sizeof(lastError), "%s", msg);
  return 1;
}

const char *gb_last_error(void) { return lastError; }

int gb_device_count(int *count) {
  const char *v = getenv("GB_STUB_DEVICES");
  if (v != NULL && strcmp(v, "broken") == 0) {
    return fail("CUDA driver version is insufficient for CUDA runtime version");
  }
  *count = (v == NULL || *v == '\0') ? 1 : atoi(v);
  if (*count == 0) {
    fail("no CUDA-capable device is detected");
    return GB_NO_DEVICE;
  }
  return 0;
}

int gb_device_identity(int index, gb_identity *out) {
  memset(out, 0, sizeof(*out));
  snprintf(out->name, sizeof(out->name), "CPU stub %d", index);
  const char *nb = getenv("GB_STUB_NO_BUSID");
  if (nb == NULL || strcmp(nb, "1") != 0) {
    snprintf(out->bus_id, sizeof(out->bus_id), "00000000:%02X:00.0", index + 1);
  }
  out->cc_major = 0;
  out->cc_minor = 0;
  out->free_bytes = (size_t)64 << 30;
  return 0;
}

struct gb_dev {
  int n;
  size_t elems;
  float *a, *b, *c, *ref;
  unsigned long long counters[GB_COUNTER_SLOTS];
  float lastMs;
};

static void fill(float *m, size_t total, unsigned int seed) {
  for (size_t i = 0; i < total; ++i) {
    unsigned int h = (unsigned int)i * 2654435761u + seed;
    h ^= h >> 15;
    h *= 2246822519u;
    h ^= h >> 13;
    m[i] = 0.5f + (float)(h >> 8) * (1.0f / 16777216.0f);
  }
}

static void gemm(const float *a, const float *b, float *c, int n) {
  for (int i = 0; i < n; ++i) {
    for (int j = 0; j < n; ++j) {
      float acc = 0.0f;
      for (int k = 0; k < n; ++k) acc = fmaf(a[(size_t)i * n + k], b[(size_t)k * n + j], acc);
      c[(size_t)i * n + j] = acc;
    }
  }
}

static unsigned int bits(float f) {
  unsigned int u;
  memcpy(&u, &f, sizeof(u));
  return u;
}

static void verify(const float *c, const float *ref, size_t total, unsigned long long *ctr) {
  for (size_t i = 0; i < total; ++i) {
    if (!isfinite(c[i])) ctr[GB_COUNTER_NONFINITE]++;
    if (bits(c[i]) != bits(ref[i])) {
      ctr[GB_COUNTER_MISCOMPARES]++;
      if (i < ctr[GB_COUNTER_FIRST_BAD]) ctr[GB_COUNTER_FIRST_BAD] = i;
    }
  }
}

int gb_device_setup(int index, int n, long inject, gb_dev **out) {
  (void)index;
  const char *cap = getenv("GB_STUB_MAX_N");
  int maxN = (cap == NULL || *cap == '\0') ? 128 : atoi(cap);
  if (maxN < 16) maxN = 16;
  gb_dev *d = calloc(1, sizeof(*d));
  if (d == NULL) return fail("could not allocate device memory for the soak buffers");
  d->n = n < maxN ? n : maxN;
  d->elems = (size_t)d->n * (size_t)d->n;
  d->a = malloc(d->elems * sizeof(float));
  d->b = malloc(d->elems * sizeof(float));
  d->c = malloc(d->elems * sizeof(float));
  d->ref = malloc(d->elems * sizeof(float));
  if (!d->a || !d->b || !d->c || !d->ref) {
    gb_device_release(d);
    return fail("could not allocate device memory for the soak buffers");
  }
  d->counters[GB_COUNTER_FIRST_BAD] = ~0ULL;
  fill(d->a, d->elems, 0x9E3779B9u);
  fill(d->b, d->elems, 0x85EBCA6Bu);
  gemm(d->a, d->b, d->ref, d->n);
  verify(d->ref, d->ref, d->elems, d->counters);
  if (inject > (long)d->elems) inject = (long)d->elems;
  for (long i = 0; i < inject; ++i) {
    const size_t idx = (d->elems / (size_t)inject) * (size_t)i;
    if (idx >= d->elems) continue;
    unsigned int u = bits(d->ref[idx]) ^ 1u;
    memcpy(&d->ref[idx], &u, sizeof(u));
  }
  *out = d;
  return 0;
}

int gb_launch(gb_dev *d) {
  struct timespec t0, t1;
  clock_gettime(CLOCK_MONOTONIC, &t0);
  gemm(d->a, d->b, d->c, d->n);
  clock_gettime(CLOCK_MONOTONIC, &t1);
  d->lastMs = (float)((t1.tv_sec - t0.tv_sec) * 1e3 + (t1.tv_nsec - t0.tv_nsec) / 1e6);
  verify(d->c, d->ref, d->elems, d->counters);
  return 0;
}

int gb_poll(gb_dev *d, int *done, float *gemm_ms, unsigned long long counters[GB_COUNTER_SLOTS]) {
  *done = 1; // the CPU stub completes synchronously inside gb_launch
  *gemm_ms = d->lastMs;
  memcpy(counters, d->counters, sizeof(d->counters));
  return 0;
}

void gb_device_release(gb_dev *d) {
  if (d == NULL) return;
  free(d->a);
  free(d->b);
  free(d->c);
  free(d->ref);
  free(d);
}
