// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package runners

// THE HOST STAND-INS FOR THE CUDA AND HIP RUNTIMES (#629, #771).
//
// A C++ runner's device code is the only part of it a host cannot run; its
// entry logic — the device count, the plan, the driver reads, the fold, the
// verdict in main() — is ordinary host code compiled in the same translation
// unit. soakharness_test.go and hostharness_test.go build each runner's real
// sources as a host program against these headers instead of the vendor's
// runtime. Kernel launches are rewritten to stubbedLaunch (rewriteDeviceSyntax)
// and never run, so NOTHING the program prints about the load was measured:
// every case built on these shims injects a fault and must settle Fail or
// Error, never Pass.
//
// The runtime's own behaviour is driven from the environment, read at call
// time, so one binary serves every case:
//
//	FAKE_NVML_BUSES          comma-separated PCI addresses: one device each (the
//	                         stand-in libnvidia-ml.so.1 reads the same list)
//	CUDASHIM_DRIVER          ok (default) | missing: the user-space driver
//	                         library (libcuda.so.1, ROCm's HSA runtime) is not
//	                         on the node, so every call answers
//	                         cudaErrorInsufficientDriver, as cudart does
//	CUDASHIM_HANG            set: a kernel never completes — stream and event
//	                         queries answer NotReady and every synchronize blocks
//	CUDASHIM_FAULT           illegal-address | ecc | launch-failure: once
//	CUDASHIM_FAULT_AFTER     (default 1) completions have been asked for, the
//	                         context faults, and that call and every later one
//	                         answers the fault, as a real sticky context error
//	CUDASHIM_COPY_MARK       a file path: one byte is appended to it for each of
//	                         the first eight memcpy calls the runner makes, so
//	                         a test can tell how far the runner has got
//	CUDASHIM_LAUNCH_MARK     N: once the runner has issued N kernel launches the
//	                         shim prints "cudashim: N kernel launches issued" to
//	                         stderr, unbuffered: the runner's stdout is only
//	                         flushed at its snapshots, so this is how a test
//	                         learns the load is running, in place of a sleep
//	CUDASHIM_CC              compute capability "major.minor" (default 9.0)
//	HIPSHIM_GFX              gcnArchName (default gfx942:sramecc+:xnack-)
//
// A "completion" is anything that waits on device work: a stream or event
// synchronize or query, a device synchronize, or a device-to-host copy.

// cudaShimSource stands in for cuda_runtime.h: the runtime calls the C++
// runners make, answered on the host, and the kernel-side vocabulary their
// kernels are written in, so that they compile (they are never launched).
const cudaShimSource = `// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.
// A host stand-in for cuda_runtime.h (runners/hostshim_test.go).
#pragma once
#include <math.h>
#include <sys/mman.h>
#include <time.h>
#include <unistd.h>
#include <atomic>
#include <cerrno>
#include <cmath>
#include <cstddef>
#include <cstdint>
#include <cstdio>
#include <cstdlib>
#include <cstring>
#include <string>
#include <vector>

typedef int cudaError_t;
enum : int {
  cudaSuccess = 0,
  cudaErrorInvalidValue = 1,
  cudaErrorMemoryAllocation = 2,
  cudaErrorInitializationError = 3,
  cudaErrorInsufficientDriver = 35,
  cudaErrorNoDevice = 100,
  cudaErrorInvalidDevice = 101,
  cudaErrorNoKernelImageForDevice = 209,
  cudaErrorECCUncorrectable = 214,
  cudaErrorPeerAccessUnsupported = 217,
  cudaErrorNotReady = 600,
  cudaErrorIllegalAddress = 700,
  cudaErrorPeerAccessAlreadyEnabled = 704,
  cudaErrorLaunchFailure = 719,
};
enum cudaMemcpyKind { cudaMemcpyHostToHost, cudaMemcpyHostToDevice, cudaMemcpyDeviceToHost, cudaMemcpyDeviceToDevice, cudaMemcpyDefault };
const unsigned int cudaStreamNonBlocking = 1;
const unsigned int cudaHostAllocDefault = 0;
const unsigned int cudaHostAllocPortable = 1;
const unsigned int cudaHostAllocMapped = 2;
const unsigned int cudaMemAttachGlobal = 1;
const unsigned int cudaEventDefault = 0;
const unsigned int cudaEventBlockingSync = 1;
const unsigned int cudaEventDisableTiming = 2;
struct CUstream_st { int unused; };
struct CUevent_st { double at; };
typedef CUstream_st *cudaStream_t;
typedef CUevent_st *cudaEvent_t;

struct cudaDeviceProp {
  char name[256];
  char gcnArchName[256];
  int major, minor;
  size_t totalGlobalMem;
  int multiProcessorCount;
  int pciDomainID, pciBusID, pciDeviceID;
  int integrated;
  int clockRate, memoryClockRate, memoryBusWidth;
  int l2CacheSize;
  int warpSize;
  int maxThreadsPerBlock;
  size_t sharedMemPerBlock;
  int ECCEnabled;
  int unifiedAddressing;
  int managedMemory;
  int concurrentManagedAccess;
  int pageableMemoryAccess;
  int canMapHostMemory;
};

namespace cudashim {
inline const char *env(const char *k, const char *def) {
  const char *v = std::getenv(k);
  return v != nullptr && *v != '\0' ? v : def;
}
// One device per address in FAKE_NVML_BUSES, the stand-in driver's own list.
inline std::vector<std::string> buses() {
  std::vector<std::string> out;
  const char *s = std::getenv("FAKE_NVML_BUSES");
  std::string cur;
  for (; s != nullptr && *s != '\0'; ++s) {
    if (*s == ',') { out.push_back(cur); cur.clear(); } else { cur += *s; }
  }
  if (!cur.empty()) out.push_back(cur);
  return out;
}
inline double now() {
  timespec ts{};
  clock_gettime(CLOCK_MONOTONIC, &ts);
  return ts.tv_sec + ts.tv_nsec * 1e-9;
}
inline int &current() { static int d = 0; return d; }
inline bool driverMissing() { return std::strcmp(env("CUDASHIM_DRIVER", "ok"), "missing") == 0; }
inline bool hung() { return std::getenv("CUDASHIM_HANG") != nullptr; }
inline int deviceCount() { return static_cast<int>(buses().size()); }
inline bool validDevice(int d) { return d >= 0 && d < deviceCount(); }
// copied appends a byte to CUDASHIM_COPY_MARK for each of the first eight copy
// calls: the file's size is how many copies the runner has issued, the
// evidence a test waits on instead of a sleep.
inline void copied() {
  static std::atomic<int> n{0};
  const char *p = std::getenv("CUDASHIM_COPY_MARK");
  if (p == nullptr || *p == '\0' || n.fetch_add(1) >= 8) return;
  if (FILE *f = std::fopen(p, "a")) {
    std::fputc('.', f);
    std::fclose(f);
  }
}
// launched counts kernel launches and, at CUDASHIM_LAUNCH_MARK of them, says
// so on stderr (see the header).
inline void launched() {
  static std::atomic<long> n{0};
  static const long at = std::strtol(env("CUDASHIM_LAUNCH_MARK", "0"), nullptr, 10);
  if (at > 0 && n.fetch_add(1) + 1 == at) std::fprintf(stderr, "cudashim: %ld kernel launches issued\n", at);
}
// faultCode is the sticky error the context answers once it has faulted.
inline cudaError_t faultCode() {
  const char *f = env("CUDASHIM_FAULT", "");
  if (std::strcmp(f, "illegal-address") == 0) return cudaErrorIllegalAddress;
  if (std::strcmp(f, "ecc") == 0) return cudaErrorECCUncorrectable;
  if (std::strcmp(f, "launch-failure") == 0) return cudaErrorLaunchFailure;
  return cudaSuccess;
}
// complete is called wherever the host waits on device work. It answers the
// injected fault once FAKE_FAULT_AFTER completions have been asked for, and
// blocks forever under CUDASHIM_HANG when wait is true.
inline cudaError_t complete(bool wait) {
  if (driverMissing()) return cudaErrorInsufficientDriver;
  static std::atomic<long> calls{0};
  const cudaError_t f = faultCode();
  if (f != cudaSuccess && ++calls >= std::strtol(env("CUDASHIM_FAULT_AFTER", "1"), nullptr, 10)) return f;
  if (hung()) {
    if (!wait) return cudaErrorNotReady;
    for (;;) sleep(1);
  }
  return cudaSuccess;
}
// gate is the answer of every call that needs a driver and a context.
inline cudaError_t gate() {
  if (driverMissing()) return cudaErrorInsufficientDriver;
  return cudaSuccess;
}
} // namespace cudashim

inline const char *cudaGetErrorString(cudaError_t e) {
  switch (e) {
    case cudaSuccess: return "no error";
    case cudaErrorInsufficientDriver: return "CUDA driver version is insufficient for CUDA runtime version";
    case cudaErrorNoDevice: return "no CUDA-capable device is detected";
    case cudaErrorNotReady: return "device not ready";
    case cudaErrorMemoryAllocation: return "out of memory";
    case cudaErrorIllegalAddress: return "an illegal memory access was encountered";
    case cudaErrorECCUncorrectable: return "uncorrectable ECC error encountered";
    case cudaErrorLaunchFailure: return "unspecified launch failure";
    default: return "harness stand-in error";
  }
}
inline const char *cudaGetErrorName(cudaError_t e) {
  switch (e) {
    case cudaSuccess: return "cudaSuccess";
    case cudaErrorInsufficientDriver: return "cudaErrorInsufficientDriver";
    case cudaErrorNoDevice: return "cudaErrorNoDevice";
    case cudaErrorNotReady: return "cudaErrorNotReady";
    case cudaErrorMemoryAllocation: return "cudaErrorMemoryAllocation";
    case cudaErrorIllegalAddress: return "cudaErrorIllegalAddress";
    case cudaErrorECCUncorrectable: return "cudaErrorECCUncorrectable";
    case cudaErrorLaunchFailure: return "cudaErrorLaunchFailure";
    default: return "cudaErrorUnknown";
  }
}
inline cudaError_t cudaGetLastError() { return cudashim::gate(); }
inline cudaError_t cudaPeekAtLastError() { return cudashim::gate(); }
inline cudaError_t cudaDriverGetVersion(int *v) { *v = cudashim::driverMissing() ? 0 : 13000; return cudaSuccess; }
inline cudaError_t cudaRuntimeGetVersion(int *v) { *v = 13000; return cudaSuccess; }
inline cudaError_t cudaGetDeviceCount(int *n) {
  *n = 0;
  if (cudashim::driverMissing()) return cudaErrorInsufficientDriver;
  *n = cudashim::deviceCount();
  return *n > 0 ? cudaSuccess : cudaErrorNoDevice;
}
inline cudaError_t cudaSetDevice(int d) {
  if (cudaError_t e = cudashim::gate()) return e;
  if (!cudashim::validDevice(d)) return cudaErrorInvalidDevice;
  cudashim::current() = d;
  return cudaSuccess;
}
inline cudaError_t cudaGetDevice(int *d) { *d = cudashim::current(); return cudashim::gate(); }
inline cudaError_t cudaGetDeviceProperties(cudaDeviceProp *p, int d) {
  if (cudaError_t e = cudashim::gate()) return e;
  if (!cudashim::validDevice(d)) return cudaErrorInvalidDevice;
  std::memset(p, 0, sizeof(*p));
  std::snprintf(p->name, sizeof(p->name), "%s", "harness stand-in device");
  std::snprintf(p->gcnArchName, sizeof(p->gcnArchName), "%s", cudashim::env("HIPSHIM_GFX", "gfx942:sramecc+:xnack-"));
  const char *cc = cudashim::env("CUDASHIM_CC", "9.0");
  p->major = std::atoi(cc);
  const char *dot = std::strchr(cc, '.');
  p->minor = dot != nullptr ? std::atoi(dot + 1) : 0;
  p->totalGlobalMem = 16ULL << 30;
  p->multiProcessorCount = 4;
  unsigned dom = 0, bus = 0, dev = 0, fn = 0;
  const auto b = cudashim::buses();
  std::sscanf(b[static_cast<size_t>(d)].c_str(), "%x:%x:%x.%x", &dom, &bus, &dev, &fn);
  p->pciDomainID = static_cast<int>(dom);
  p->pciBusID = static_cast<int>(bus);
  p->pciDeviceID = static_cast<int>(dev);
  p->clockRate = 1500000;
  p->memoryClockRate = 1500000;
  p->memoryBusWidth = 4096;
  p->l2CacheSize = 32 << 20;
  p->warpSize = 32;
  p->maxThreadsPerBlock = 1024;
  p->sharedMemPerBlock = 48 << 10;
  p->ECCEnabled = 1;
  p->unifiedAddressing = 1;
  p->managedMemory = 1;
  p->concurrentManagedAccess = 1;
  p->canMapHostMemory = 1;
  return cudaSuccess;
}
inline cudaError_t cudaDeviceGetPCIBusId(char *out, int len, int d) {
  if (cudaError_t e = cudashim::gate()) return e;
  const auto b = cudashim::buses();
  if (d < 0 || d >= static_cast<int>(b.size())) return cudaErrorInvalidDevice;
  std::snprintf(out, static_cast<size_t>(len), "%s", b[static_cast<size_t>(d)].c_str());
  return cudaSuccess;
}
inline cudaError_t cudaMemGetInfo(size_t *freeBytes, size_t *totalBytes) {
  if (cudaError_t e = cudashim::gate()) return e;
  *freeBytes = 8ULL << 30;
  *totalBytes = 16ULL << 30;
  return cudaSuccess;
}
inline cudaError_t cudaMalloc(void **p, size_t n) {
  *p = nullptr;
  if (cudaError_t e = cudashim::gate()) return e;
  // Page-aligned, as a device allocation is at least: a runner that hands the
  // pointer to an O_DIRECT transfer (gpudirect-storage through the stand-in
  // libcufile) needs that alignment, and calloc's 16 bytes make a block
  // filesystem answer EINVAL before the case's fault is reached.
  //
  // An anonymous mapping, not posix_memalign and memset: vram-pattern and
  // its kin size their working set from cudaMemGetInfo's 8 GiB free, and a
  // memset commits every page of it, so parallel rows exhaust the host's RAM.
  // A fresh mapping is zero-filled on first touch, as calloc's large blocks
  // were. Its length sits in a header page just below the returned pointer.
  const size_t page = static_cast<size_t>(sysconf(_SC_PAGESIZE));
  const size_t bytes = n > 0 ? n : 1;
  const size_t total = page + (bytes + page - 1) / page * page;
  void *base = mmap(nullptr, total, PROT_READ | PROT_WRITE, MAP_PRIVATE | MAP_ANON, -1, 0);
  if (base == MAP_FAILED) return cudaErrorMemoryAllocation;
  *static_cast<size_t *>(base) = total;
  *p = static_cast<char *>(base) + page;
  return cudaSuccess;
}
namespace cudashim {
inline void unmap(void *p) {
  if (p == nullptr) return;
  char *base = static_cast<char *>(p) - static_cast<size_t>(sysconf(_SC_PAGESIZE));
  munmap(base, *reinterpret_cast<size_t *>(base));
}
}  // namespace cudashim
template <class T> cudaError_t cudaMalloc(T **p, size_t n) { return cudaMalloc(reinterpret_cast<void **>(p), n); }
inline cudaError_t cudaMallocManaged(void **p, size_t n, unsigned int = 1) { return cudaMalloc(p, n); }
template <class T> cudaError_t cudaMallocManaged(T **p, size_t n, unsigned int = 1) {
  return cudaMalloc(reinterpret_cast<void **>(p), n);
}
inline cudaError_t cudaMallocHost(void **p, size_t n) { return cudaMalloc(p, n); }
template <class T> cudaError_t cudaMallocHost(T **p, size_t n) { return cudaMalloc(reinterpret_cast<void **>(p), n); }
inline cudaError_t cudaHostAlloc(void **p, size_t n, unsigned int) { return cudaMalloc(p, n); }
template <class T> cudaError_t cudaHostAlloc(T **p, size_t n, unsigned int) {
  return cudaMalloc(reinterpret_cast<void **>(p), n);
}
inline cudaError_t cudaFree(void *p) { cudashim::unmap(p); return cudaSuccess; }
inline cudaError_t cudaFreeHost(void *p) { cudashim::unmap(p); return cudaSuccess; }
inline cudaError_t cudaMemcpy(void *dst, const void *src, size_t n, cudaMemcpyKind k) {
  if (k == cudaMemcpyDeviceToHost || k == cudaMemcpyDefault) {
    if (cudaError_t e = cudashim::complete(true)) return e;
  } else if (cudaError_t e = cudashim::gate()) {
    return e;
  }
  cudashim::copied();
  std::memcpy(dst, src, n);
  return cudaSuccess;
}
inline cudaError_t cudaMemcpyAsync(void *dst, const void *src, size_t n, cudaMemcpyKind, cudaStream_t = nullptr) {
  if (cudaError_t e = cudashim::gate()) return e;
  cudashim::copied();
  std::memcpy(dst, src, n);
  return cudaSuccess;
}
inline cudaError_t cudaMemcpyPeer(void *dst, int, const void *src, int, size_t n) {
  if (cudaError_t e = cudashim::gate()) return e;
  cudashim::copied();
  std::memcpy(dst, src, n);
  return cudaSuccess;
}
inline cudaError_t cudaMemcpyPeerAsync(void *dst, int, const void *src, int, size_t n, cudaStream_t = nullptr) {
  return cudaMemcpyPeer(dst, 0, src, 0, n);
}
inline cudaError_t cudaMemset(void *p, int v, size_t n) {
  if (cudaError_t e = cudashim::gate()) return e;
  std::memset(p, v, n);
  return cudaSuccess;
}
inline cudaError_t cudaMemsetAsync(void *p, int v, size_t n, cudaStream_t = nullptr) { return cudaMemset(p, v, n); }
inline cudaError_t cudaMemPrefetchAsync(const void *, size_t, int, cudaStream_t = nullptr) { return cudashim::gate(); }
inline cudaError_t cudaDeviceCanAccessPeer(int *can, int a, int b) {
  *can = 0;
  if (cudaError_t e = cudashim::gate()) return e;
  if (!cudashim::validDevice(a) || !cudashim::validDevice(b)) return cudaErrorInvalidDevice;
  *can = a != b ? 1 : 0;
  return cudaSuccess;
}
inline cudaError_t cudaDeviceEnablePeerAccess(int, unsigned int) { return cudashim::gate(); }
inline cudaError_t cudaDeviceDisablePeerAccess(int) { return cudashim::gate(); }
inline cudaError_t cudaStreamCreate(cudaStream_t *s) {
  *s = nullptr;
  if (cudaError_t e = cudashim::gate()) return e;
  *s = new CUstream_st{0};
  return cudaSuccess;
}
inline cudaError_t cudaStreamCreateWithFlags(cudaStream_t *s, unsigned int) { return cudaStreamCreate(s); }
inline cudaError_t cudaStreamDestroy(cudaStream_t s) { delete s; return cudaSuccess; }
inline cudaError_t cudaStreamQuery(cudaStream_t) { return cudashim::complete(false); }
inline cudaError_t cudaStreamSynchronize(cudaStream_t) { return cudashim::complete(true); }
inline cudaError_t cudaDeviceSynchronize() { return cudashim::complete(true); }
inline cudaError_t cudaDeviceReset() { return cudaSuccess; }
inline cudaError_t cudaEventCreate(cudaEvent_t *e) {
  *e = nullptr;
  if (cudaError_t r = cudashim::gate()) return r;
  *e = new CUevent_st{0};
  return cudaSuccess;
}
inline cudaError_t cudaEventCreateWithFlags(cudaEvent_t *e, unsigned int) { return cudaEventCreate(e); }
inline cudaError_t cudaEventDestroy(cudaEvent_t e) { delete e; return cudaSuccess; }
inline cudaError_t cudaEventRecord(cudaEvent_t e, cudaStream_t = nullptr) {
  if (cudaError_t r = cudashim::gate()) return r;
  e->at = cudashim::now();
  return cudaSuccess;
}
inline cudaError_t cudaEventSynchronize(cudaEvent_t) { return cudashim::complete(true); }
inline cudaError_t cudaEventQuery(cudaEvent_t) { return cudashim::complete(false); }
inline cudaError_t cudaEventElapsedTime(float *ms, cudaEvent_t a, cudaEvent_t b) {
  *ms = static_cast<float>((b->at - a->at) * 1000.0);
  return cudaSuccess;
}
template <class F> cudaError_t cudaOccupancyMaxActiveBlocksPerMultiprocessor(int *n, F, int, size_t) {
  *n = 1;
  return cudashim::gate();
}
template <class F> cudaError_t cudaFuncSetAttribute(F, int, int) { return cudashim::gate(); }

// A rewritten launch: the arguments are evaluated, nothing runs.
template <class... A> inline void stubbedLaunch(A &&...) { cudashim::launched(); }

// The kernel-side vocabulary, so a kernel body compiles as host code.
#define __global__
#define __device__
#define __host__
#define __constant__ static
#define __forceinline__ inline
#define __noinline__
#define __restrict__
#define __shared__ static
#define __launch_bounds__(...)
struct dim3 {
  unsigned int x, y, z;
  constexpr dim3(unsigned int a = 1, unsigned int b = 1, unsigned int c = 1) : x(a), y(b), z(c) {}
};
static const dim3 threadIdx(0, 0, 0), blockIdx(0, 0, 0), blockDim(1, 1, 1), gridDim(1, 1, 1);
struct float2 { float x, y; };
struct float4 { float x, y, z, w; };
struct uint4 { unsigned int x, y, z, w; };
struct int4 { int x, y, z, w; };
struct double2 { double x, y; };
inline float2 make_float2(float x, float y) { return float2{x, y}; }
inline float4 make_float4(float x, float y, float z, float w) { return float4{x, y, z, w}; }
inline uint4 make_uint4(unsigned x, unsigned y, unsigned z, unsigned w) { return uint4{x, y, z, w}; }
inline void __syncthreads() {}
inline void __syncwarp(unsigned = 0xffffffffu) {}
inline void __threadfence() {}
inline void __threadfence_system() {}
inline unsigned int __float_as_uint(float f) { unsigned int u; std::memcpy(&u, &f, sizeof(u)); return u; }
inline float __uint_as_float(unsigned int u) { float f; std::memcpy(&f, &u, sizeof(f)); return f; }
inline int __float_as_int(float f) { int u; std::memcpy(&u, &f, sizeof(u)); return u; }
inline float __int_as_float(int u) { float f; std::memcpy(&f, &u, sizeof(f)); return f; }
inline long long __double_as_longlong(double d) { long long u; std::memcpy(&u, &d, sizeof(u)); return u; }
inline double __longlong_as_double(long long u) { double d; std::memcpy(&d, &u, sizeof(d)); return d; }
inline float __fmaf_rn(float a, float b, float c) { return std::fma(a, b, c); }
inline double __fma_rn(double a, double b, double c) { return std::fma(a, b, c); }
inline int __popc(unsigned int v) { return __builtin_popcount(v); }
inline int __popcll(unsigned long long v) { return __builtin_popcountll(v); }
inline long long clock64() { return 0; }
inline unsigned int __ldg(const unsigned int *p) { return *p; }
template <class T> T __ldg(const T *p) { return *p; }
template <class T> T __shfl_xor_sync(unsigned, T v, int, int = 32) { return v; }
template <class T> T __shfl_down_sync(unsigned, T v, unsigned, int = 32) { return v; }
template <class T> T __shfl_sync(unsigned, T v, int, int = 32) { return v; }
template <class T, class U> T atomicAdd(T *p, U v) { T o = *p; *p = static_cast<T>(o + v); return o; }
template <class T, class U> T atomicMin(T *p, U v) { T o = *p; if (static_cast<T>(v) < o) *p = static_cast<T>(v); return o; }
template <class T, class U> T atomicMax(T *p, U v) { T o = *p; if (static_cast<T>(v) > o) *p = static_cast<T>(v); return o; }
template <class T, class U> T atomicOr(T *p, U v) { T o = *p; *p = static_cast<T>(o | v); return o; }
template <class T, class U> T atomicExch(T *p, U v) { T o = *p; *p = static_cast<T>(v); return o; }
template <class T, class U, class V> T atomicCAS(T *p, U cmp, V v) { T o = *p; if (o == static_cast<T>(cmp)) *p = static_cast<T>(v); return o; }

#if defined(__APPLE__)
// pulse_train.cuh sleeps with clock_nanosleep, which macOS lacks; only for a
// developer's laptop, never on the linux CI host.
#ifndef TIMER_ABSTIME
#define TIMER_ABSTIME 1
#endif
inline int clock_nanosleep(clockid_t c, int flags, const timespec *t, timespec *) {
  timespec rel = *t;
  if (flags & TIMER_ABSTIME) {
    timespec nowTs{};
    clock_gettime(c, &nowTs);
    long long ns = (t->tv_sec - nowTs.tv_sec) * 1000000000LL + (t->tv_nsec - nowTs.tv_nsec);
    if (ns <= 0) return 0;
    rel.tv_sec = ns / 1000000000LL;
    rel.tv_nsec = ns % 1000000000LL;
  }
  return nanosleep(&rel, nullptr) == 0 ? 0 : errno;
}
#endif

// A runner's own additions to this stand-in (hostRunner.shimExtra).
#if __has_include("shim_extra.h")
#include "shim_extra.h"
#endif
`

// hipShimSource stands in for hip/hip_runtime.h. HIP's runtime API is CUDA's
// renamed, so it is the CUDA stand-in under HIP's names: the same devices, the
// same injected faults, the same knobs.
const hipShimSource = `// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.
// A host stand-in for hip/hip_runtime.h (runners/hostshim_test.go).
#pragma once
#include "../cuda_runtime.h"

typedef cudaError_t hipError_t;
#define hipSuccess cudaSuccess
#define hipErrorInvalidValue cudaErrorInvalidValue
#define hipErrorOutOfMemory cudaErrorMemoryAllocation
#define hipErrorInsufficientDriver cudaErrorInsufficientDriver
#define hipErrorNoDevice cudaErrorNoDevice
#define hipErrorInvalidDevice cudaErrorInvalidDevice
#define hipErrorNoBinaryForGpu cudaErrorNoKernelImageForDevice
#define hipErrorECCNotCorrectable cudaErrorECCUncorrectable
#define hipErrorNotReady cudaErrorNotReady
#define hipErrorIllegalAddress cudaErrorIllegalAddress
#define hipErrorPeerAccessAlreadyEnabled cudaErrorPeerAccessAlreadyEnabled
#define hipErrorLaunchFailure cudaErrorLaunchFailure
#define hipMemcpyKind cudaMemcpyKind
#define hipMemcpyHostToHost cudaMemcpyHostToHost
#define hipMemcpyHostToDevice cudaMemcpyHostToDevice
#define hipMemcpyDeviceToHost cudaMemcpyDeviceToHost
#define hipMemcpyDeviceToDevice cudaMemcpyDeviceToDevice
#define hipMemcpyDefault cudaMemcpyDefault
#define hipStreamNonBlocking cudaStreamNonBlocking
#define hipHostMallocDefault cudaHostAllocDefault
#define hipHostMallocPortable cudaHostAllocPortable
#define hipHostMallocMapped cudaHostAllocMapped
#define hipMemAttachGlobal cudaMemAttachGlobal
#define hipEventDefault cudaEventDefault
#define hipEventBlockingSync cudaEventBlockingSync
#define hipEventDisableTiming cudaEventDisableTiming
#define hipStream_t cudaStream_t
#define hipEvent_t cudaEvent_t
#define hipDeviceProp_t cudaDeviceProp
#define hipGetErrorString cudaGetErrorString
#define hipGetErrorName cudaGetErrorName
#define hipGetLastError cudaGetLastError
#define hipPeekAtLastError cudaPeekAtLastError
#define hipDriverGetVersion cudaDriverGetVersion
#define hipRuntimeGetVersion cudaRuntimeGetVersion
#define hipGetDeviceCount cudaGetDeviceCount
#define hipSetDevice cudaSetDevice
#define hipGetDevice cudaGetDevice
#define hipGetDeviceProperties cudaGetDeviceProperties
#define hipDeviceGetPCIBusId cudaDeviceGetPCIBusId
#define hipMemGetInfo cudaMemGetInfo
#define hipMalloc cudaMalloc
#define hipMallocManaged cudaMallocManaged
#define hipFree cudaFree
#define hipHostFree cudaFreeHost
#define hipMemcpy cudaMemcpy
#define hipMemcpyAsync cudaMemcpyAsync
#define hipMemcpyPeer cudaMemcpyPeer
#define hipMemcpyPeerAsync cudaMemcpyPeerAsync
#define hipMemset cudaMemset
#define hipMemsetAsync cudaMemsetAsync
#define hipMemPrefetchAsync cudaMemPrefetchAsync
#define hipDeviceCanAccessPeer cudaDeviceCanAccessPeer
#define hipDeviceEnablePeerAccess cudaDeviceEnablePeerAccess
#define hipDeviceDisablePeerAccess cudaDeviceDisablePeerAccess
#define hipStreamCreate cudaStreamCreate
#define hipStreamCreateWithFlags cudaStreamCreateWithFlags
#define hipStreamDestroy cudaStreamDestroy
#define hipStreamQuery cudaStreamQuery
#define hipStreamSynchronize cudaStreamSynchronize
#define hipDeviceSynchronize cudaDeviceSynchronize
#define hipDeviceReset cudaDeviceReset
#define hipEventCreate cudaEventCreate
#define hipEventCreateWithFlags cudaEventCreateWithFlags
#define hipEventDestroy cudaEventDestroy
#define hipEventRecord cudaEventRecord
#define hipEventSynchronize cudaEventSynchronize
#define hipEventQuery cudaEventQuery
#define hipEventElapsedTime cudaEventElapsedTime
#define hipOccupancyMaxActiveBlocksPerMultiprocessor cudaOccupancyMaxActiveBlocksPerMultiprocessor
#define hipFuncSetAttribute cudaFuncSetAttribute

inline hipError_t hipHostMalloc(void **p, size_t n, unsigned int = 0) { return cudaMalloc(p, n); }
template <class T> hipError_t hipHostMalloc(T **p, size_t n, unsigned int = 0) {
  return cudaMalloc(reinterpret_cast<void **>(p), n);
}
// Every pair of distinct devices is one XGMI hop apart.
inline hipError_t hipExtGetLinkTypeAndHopCount(int a, int b, unsigned int *linkType, unsigned int *hops) {
  if (hipError_t e = cudashim::gate()) return e;
  if (!cudashim::validDevice(a) || !cudashim::validDevice(b)) return hipErrorInvalidDevice;
  *linkType = 4; // HSA_AMD_LINK_INFO_TYPE_XGMI
  *hops = a == b ? 0 : 1;
  return hipSuccess;
}

// hipLaunchKernelGGL(kernel, grid, block, shm, stream, args...): the
// arguments are evaluated, nothing runs.
#define hipLaunchKernelGGL(kernel, grid, block, shm, stream, ...) stubbedLaunch(__VA_ARGS__)
`
