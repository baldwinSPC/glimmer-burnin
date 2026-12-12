// gb_kernel.h — the C ABI between the Rust host harness and the GEMM kernel.
// SPIKE CODE (issue #696); not built into any image.
//
// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.
//
// This is the whole FFI boundary. Everything on the far side is device work
// that soak_core.cuh does today (fill, reference GEMM, verify, inject, the
// timed GEMM+verify launch); everything on the near side — NVML, the kmsg
// watch, the device fold, config, stdout, the verdict — is Rust.
//
// Two implementations exist:
//   kernel_cpu_stub.c  — a plain-C CPU stand-in, built by build.rs with the
//                        system C compiler; what `cargo test` links.
//   gb_kernel_cuda.cu  — the same ABI over soak_core.cuh's unchanged
//                        __global__ kernels. NOT COMPILED in this spike: there
//                        is no nvcc on the machine it was written on. Building
//                        it is `GB_KERNEL=cuda cargo build` with nvcc on PATH.
//
// Every call returns 0 on success; non-zero is an error whose text
// gb_last_error() returns (thread-local in the CUDA build, static in the stub).

#ifndef GB_KERNEL_H
#define GB_KERNEL_H

#include <stddef.h>

#ifdef __cplusplus
extern "C" {
#endif

// The counter block soak_core.cuh's verifyKernel maintains, in the same slot
// order (kCounterMiscompares, kCounterNonfinite, kCounterFirstBadIndex).
enum { GB_COUNTER_MISCOMPARES = 0, GB_COUNTER_NONFINITE = 1, GB_COUNTER_FIRST_BAD = 2, GB_COUNTER_SLOTS = 3 };

// gb_device_count: *count devices. Returns 0, or GB_NO_DEVICE when the driver
// answered that there is no accelerator (cudaErrorNoDevice → Skip), or any
// other non-zero for "the driver is not usable" (→ Error).
enum { GB_NO_DEVICE = 100 };
int gb_device_count(int *count);

typedef struct {
  char name[256];
  char bus_id[32]; // empty when the bus id could not be read
  int cc_major;
  int cc_minor;
  size_t free_bytes; // 0 when unknown
} gb_identity;

int gb_device_identity(int index, gb_identity *out);

typedef struct gb_dev gb_dev;

// gb_device_setup allocates, fills, computes and self-verifies the reference
// and injects `inject` faults, exactly as setupDevice does. n is already
// rounded and shrunk by the host.
int gb_device_setup(int index, int n, long inject, gb_dev **out);

// gb_launch queues one timed GEMM + verify. gb_poll reports whether it
// finished; when it did, *gemm_ms is the GEMM's event time (0 if unknown) and
// counters[] the cumulative counter block.
int gb_launch(gb_dev *d);
int gb_poll(gb_dev *d, int *done, float *gemm_ms, unsigned long long counters[GB_COUNTER_SLOTS]);

void gb_device_release(gb_dev *d);

const char *gb_last_error(void);

#ifdef __cplusplus
}
#endif

#endif // GB_KERNEL_H
