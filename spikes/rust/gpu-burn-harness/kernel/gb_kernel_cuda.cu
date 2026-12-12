// gb_kernel_cuda.cu — gb_kernel.h over soak_core.cuh's UNCHANGED kernels.
// SPIKE CODE (#696). NOT COMPILED OR RUN in the spike: written on a machine
// with no nvcc. `GB_KERNEL=cuda cargo build` compiles it (build.rs), with
// runners/gpu-burn on the include path so the .cuh is used as-is.
//
// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.
//
// It is a transliteration of setupDevice / launchOne / the poll branch of
// runActiveDevices, with every host-side concern (NVML, stdout, the fold, the
// verdict) removed — those are the Rust side's.

#include "gb_kernel.h"

#include "soak_core.cuh"

#include <cstdio>
#include <cstring>

namespace {
thread_local char lastError[256];

int fail(const char *what, cudaError_t e) {
  std::snprintf(lastError, sizeof(lastError), "%s%s", what, e == cudaSuccess ? "" : cudaGetErrorString(e));
  return 1;
}
} // namespace

struct gb_dev {
  int index = 0;
  int n = 0;
  size_t elems = 0;
  int verifyBlocks = 1;
  float *dA = nullptr, *dB = nullptr, *dC = nullptr, *dRef = nullptr;
  unsigned long long *dCounters = nullptr;
  cudaStream_t stream = nullptr;
  cudaEvent_t evStart = nullptr, evStop = nullptr;
};

extern "C" const char *gb_last_error(void) { return lastError; }

extern "C" int gb_device_count(int *count) {
  const cudaError_t e = cudaGetDeviceCount(count);
  if (e == cudaErrorNoDevice) {
    *count = 0;
    fail("", e);
    return GB_NO_DEVICE;
  }
  return e == cudaSuccess ? 0 : fail("", e);
}

extern "C" int gb_device_identity(int index, gb_identity *out) {
  std::memset(out, 0, sizeof(*out));
  cudaDeviceProp p{};
  cudaError_t e = cudaSetDevice(index);
  if (e == cudaSuccess) e = cudaGetDeviceProperties(&p, index);
  if (e != cudaSuccess) return fail("could not read CUDA device properties: ", e);
  std::snprintf(out->name, sizeof(out->name), "%s", p.name);
  if (cudaDeviceGetPCIBusId(out->bus_id, sizeof(out->bus_id), index) != cudaSuccess) out->bus_id[0] = '\0';
  out->cc_major = p.major;
  out->cc_minor = p.minor;
  size_t freeB = 0, totalB = 0;
  if (cudaMemGetInfo(&freeB, &totalB) == cudaSuccess) out->free_bytes = freeB;
  return 0;
}

extern "C" void gb_device_release(gb_dev *d) {
  if (d == nullptr) return;
  cudaSetDevice(d->index);
  if (d->evStart) cudaEventDestroy(d->evStart);
  if (d->evStop) cudaEventDestroy(d->evStop);
  if (d->stream) cudaStreamDestroy(d->stream);
  cudaFree(d->dA);
  cudaFree(d->dB);
  cudaFree(d->dC);
  cudaFree(d->dRef);
  cudaFree(d->dCounters);
  delete d;
}

extern "C" int gb_device_setup(int index, int n, long inject, gb_dev **out) {
  using namespace soak;
  gb_dev *d = new gb_dev;
  d->index = index;
  d->n = n;
  d->elems = static_cast<size_t>(n) * static_cast<size_t>(n);
  const size_t bytes = d->elems * sizeof(float);
  cudaDeviceProp p{};
  cudaSetDevice(index);
  cudaGetDeviceProperties(&p, index);
  d->verifyBlocks = std::min(65535, std::max(1, p.multiProcessorCount * 32));

  unsigned long long init[kCounterSlots] = {0, 0, ~0ULL};
  if (cudaMalloc(&d->dA, bytes) != cudaSuccess || cudaMalloc(&d->dB, bytes) != cudaSuccess ||
      cudaMalloc(&d->dC, bytes) != cudaSuccess || cudaMalloc(&d->dRef, bytes) != cudaSuccess ||
      cudaMalloc(&d->dCounters, sizeof(init)) != cudaSuccess) {
    gb_device_release(d);
    return fail("could not allocate device memory for the soak buffers", cudaSuccess);
  }
  if (cudaMemcpy(d->dCounters, init, sizeof(init), cudaMemcpyHostToDevice) != cudaSuccess ||
      cudaStreamCreate(&d->stream) != cudaSuccess || cudaEventCreate(&d->evStart) != cudaSuccess ||
      cudaEventCreate(&d->evStop) != cudaSuccess) {
    gb_device_release(d);
    return fail("could not create CUDA stream/events", cudaSuccess);
  }
  fillKernel<<<d->verifyBlocks, 256, 0, d->stream>>>(d->dA, d->elems, 0x9E3779B9u);
  fillKernel<<<d->verifyBlocks, 256, 0, d->stream>>>(d->dB, d->elems, 0x85EBCA6Bu);
  sgemmKernel<<<dim3(n / kTileN, n / kTileM), dim3(kBlockDim, kBlockDim), 0, d->stream>>>(d->dA, d->dB, d->dRef, n);
  verifyKernel<<<d->verifyBlocks, 256, 0, d->stream>>>(d->dRef, d->dRef, d->elems, d->dCounters);
  if (inject > static_cast<long>(d->elems)) inject = static_cast<long>(d->elems);
  if (inject > 0) injectKernel<<<256, 256, 0, d->stream>>>(d->dRef, d->elems, inject);
  cudaError_t e = cudaGetLastError();
  if (e == cudaSuccess) e = cudaStreamSynchronize(d->stream);
  if (e != cudaSuccess) {
    gb_device_release(d);
    return fail("reference setup failed: ", e);
  }
  *out = d;
  return 0;
}

extern "C" int gb_launch(gb_dev *d) {
  using namespace soak;
  cudaSetDevice(d->index);
  cudaEventRecord(d->evStart, d->stream);
  sgemmKernel<<<dim3(d->n / kTileN, d->n / kTileM), dim3(kBlockDim, kBlockDim), 0, d->stream>>>(d->dA, d->dB,
                                                                                             d->dC, d->n);
  cudaEventRecord(d->evStop, d->stream);
  verifyKernel<<<d->verifyBlocks, 256, 0, d->stream>>>(d->dC, d->dRef, d->elems, d->dCounters);
  const cudaError_t e = cudaGetLastError();
  return e == cudaSuccess ? 0 : fail("soak launch failed: ", e);
}

extern "C" int gb_poll(gb_dev *d, int *done, float *gemm_ms, unsigned long long counters[GB_COUNTER_SLOTS]) {
  cudaSetDevice(d->index);
  const cudaError_t q = cudaStreamQuery(d->stream);
  if (q == cudaErrorNotReady) {
    *done = 0;
    return 0;
  }
  if (q != cudaSuccess) return fail("soak kernel failed: ", q);
  *done = 1;
  float ms = 0.0f;
  *gemm_ms = cudaEventElapsedTime(&ms, d->evStart, d->evStop) == cudaSuccess ? ms : 0.0f;
  const cudaError_t e =
      cudaMemcpy(counters, d->dCounters, GB_COUNTER_SLOTS * sizeof(unsigned long long), cudaMemcpyDeviceToHost);
  return e == cudaSuccess ? 0 : fail("could not read the device counter block", cudaSuccess);
}
