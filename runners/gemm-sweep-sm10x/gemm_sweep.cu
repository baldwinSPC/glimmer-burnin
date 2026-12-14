// gemm_sweep.cu — one GEMM, one precision per execution, for NVIDIA Blackwell:
// SM120/SM121 in the gemm-sweep image (GB10 / DGX Spark on arm64, RTX PRO 6000
// Blackwell and the other x86 SM120 parts on amd64), and SM100/SM103 in the
// gemm-sweep-sm10x image (B200, GB200, B300, GB300), built from this same file
// with BURNIN_GEMM_KERNEL_FAMILY=10.
//
// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.
//
// This file is original work licensed under Apache-2.0. It depends on NVIDIA
// CUTLASS (BSD-3-Clause) as a header-only library; no CUTLASS source is
// redistributed here.
//
// compute-smoke proves one thing precisely: that the NVFP4 block-scaled path
// executes and produces correct numbers. This runner asks the same question of
// the REST of the compute surface, one precision per execution, selected by the
// `precision` variant axis (BURNIN_VARIANT_PRECISION). A part can pass FP4 and
// fail FP64; tensor-core paths and CUDA-core paths are different silicon and
// fail independently.
//
// Which silicon each cell exercises, and why:
//
//   fp4   CUTLASS block-scaled NVFP4 tensor-core path (as compute-smoke):
//         Sm120 in gemm-sweep, Sm100 (tcgen05) in gemm-sweep-sm10x
//   fp8   CUTLASS dense e4m3 tensor-core path, Sm120 or Sm100 likewise
//   bf16  mma.sync bf16 tensor-core path (CUTLASS 2.x Sm80 kernels; the
//         instruction is native on every part this image can land on)
//   tf32  mma.sync tf32 tensor-core path (same vintage, different unit)
//   fp64  the CUDA cores. The SM12x consumer parts this image targets have no
//         FP64 tensor pipe, so SIMT IS the native double path here — using a
//         tensor-op double kernel would measure an emulation, not the part. On
//         SM10x the same SIMT kernel measures the vector FP64 path, not the
//         FP64 tensor core (B300 / GB300 have almost no FP64 either way:
//         pkg/hwcatalog records 1.25 and 1.39 TFLOPS per GPU).
//
// OUTPUT CONTRACT
//   metrics as key=value lines, then one of
//     GEMM_SWEEP_PASS           exit 0   measured, and the answer is right
//     GEMM_SWEEP_FAIL:  <why>   exit 1   we MEASURED the part and it fell short
//     GEMM_SWEEP_SKIP:  <why>   exit 2   this hardware is out of scope
//     GEMM_SWEEP_ERROR: <why>   exit 3   we could not measure; UNJUDGED
//
// The full exit table, and the reasoning that must survive every future edit,
// lives beside the constants in precision.h. The short form: exit 1 is a
// hardware verdict the operator never retries, so it is reserved for the three
// things this test measures about the silicon — NaN/Inf in the device output,
// an all-zero device output, a result outside tolerance. A sweep has strictly
// more error surface than compute-smoke (per precision, per kernel family, per
// tile config), and compute-smoke v0.1.0 shipped reporting three
// failures-to-measure as exit 1. Every such path here is exit 3, or a DECLARED
// exit 2 where the shortfall is a positively established property of the part.
//
// DURATION. This kind is NOT burst-only: BURNIN_DURATION_SECONDS bounds a
// window in which the same GEMM is launched repeatedly, every iteration checked
// against the host reference. The window buys repeated correctness trials and a
// stable throughput figure — it is NOT a thermal soak and does not pretend to
// be one (the per-iteration readback keeps GPU duty well under saturation;
// thermal-soak and gpu-burn own sustained load). One kind, one job.
//
// MULTI-DEVICE
// ------------
// Iterates every device the pod was allocated (docs/dev/multi-device.md).
// Sequential by default — this is a MEASUREMENT kind, one precision cell run
// per device, and dividing BURNIN_DURATION_SECONDS across devices is what
// isolating one device's throughput requires. BURNIN_DEVICE_CONCURRENCY=all
// overrides it: every device gets the FULL window, in its own thread, exactly
// as clockprobe's concurrent mode — CUDA's per-calling-thread current-device
// semantics mean each device's own CUTLASS pipeline is already self-contained,
// so no lockstep polling is needed the way the soak family's single kernel
// launch per window requires it.
//
// What used to be main()'s body — the scope/kernel/arch gates, then the
// precision-cell dispatch — is now processDevice(), called once per device
// (in its own thread under `all`) with cudaSetDevice(index) already done.
// measureWindow() and the three precision cells (fp4cell::run, fp8cell::run,
// runDense2x) keep their exact control flow; they no longer print or decide
// directly, they record into that device's own DeviceResult, and main() prints
// ONE combined marker at the end (device_fold.h's combineExitCodes: Fail >
// Error > Skip > Pass — a device is a PART, and a device whose gate refused it
// leaves the WHOLE test unjudged for that device, so folding over an
// unlaunched device is not a verdict).
//
// nonfiniteCount (Sum), maxAbsError (Max), maxRelativeError (Max — the
// precision-specific ACCEPTANCE gate, and the fold's primaryKey since it is
// always reported and is what a threshold actually turns on), achievedTflops
// (Min — the throughput floor), totalKernelMs (Sum) and iterationsCompleted
// (Sum) are the fold across devices. gemm_shape/gemm_precision/window_seconds/
// built_cuda_arch are whole-run constants, printed once, identical for every
// device by construction — not per-device evidence at all.

#ifndef BURNIN_GEMM_KERNEL_FAMILY
// The compute-capability major whose tensor-core path the fp4 and fp8 cells are
// compiled for (#651). 12 — arch::Sm120, CC 12.0/12.1 — is the gemm-sweep
// image; gemm-sweep-sm10x's Dockerfile passes 10 — arch::Sm100, tcgen05, CC
// 10.0/10.3. The two images build THIS file, byte-identical (a test holds the
// copies together), and nothing else differs between them.
#define BURNIN_GEMM_KERNEL_FAMILY 12
#endif
#if BURNIN_GEMM_KERNEL_FAMILY != 10 && BURNIN_GEMM_KERNEL_FAMILY != 12
#error "BURNIN_GEMM_KERNEL_FAMILY must be 10 (Sm100) or 12 (Sm120)"
#endif

#ifndef BURNIN_CUDA_ARCH
// The Dockerfile passes the real value. The fallback keeps a hand-built binary
// compiling, and says plainly that it does not know rather than naming an arch
// it was not built for — precision.h's archCovers answers Unknown for it, so
// the image gate runs on and leaves the runtime to speak.
#define BURNIN_CUDA_ARCH "unknown"
#endif

#include <chrono>
#include <cmath>
#include <cstdio>
#include <cstdlib>
#include <cstring>
#include <map>
#include <memory>
#include <string>
#include <thread>
#include <vector>

// Host-only and CUDA-free: every decision that can produce a wrong VERDICT —
// which precision was asked for, whether this part supports it, whether this
// image covers this part, and what each refusal says — lives in precision.h so
// a plain C++ test can drive it exhaustively without a GPU.
#include "precision.h"
#include "device_fold.h"
#include "load_envelope.h"
#include "mem_health.h"
#include "nvml_dynamic.h"

#include <atomic>

#include "cutlass/cutlass.h"
#include "cute/tensor.hpp"
#include "cutlass/gemm/dispatch_policy.hpp"
#include "cutlass/gemm/collective/collective_builder.hpp"
#include "cutlass/epilogue/collective/collective_builder.hpp"
#include "cutlass/gemm/device/gemm_universal_adapter.h"
#include "cutlass/gemm/kernel/gemm_universal.hpp"
#include "cutlass/detail/sm100_blockscaled_layout.hpp"

// The 2.x device-level API, for the cells whose native instruction predates the
// collective builders (bf16 and tf32 arrived with Ampere; SIMT doubles predate
// everything). These kernels are guarded upstream by __CUDA_ARCH__ >= 800, so
// an sm_120a / sm_121a build compiles the real tensor-core paths.
#include "cutlass/gemm/device/gemm.h"

#include "cutlass/util/host_tensor.h"
#include "cutlass/util/packed_stride.hpp"
#include "cutlass/util/device_memory.h"
#include "cutlass/util/reference/host/tensor_fill.h"
#include "cutlass/util/reference/host/gett.hpp"

namespace {

namespace devices = burnin::devices;

// The BASE shape: the problem the host reference is computed for, the same size
// as compute-smoke — small enough that the host reference is seconds rather than
// minutes. The TIMED problem is this one replicated along M and N to fill the
// device (burnin::problemScale) and is echoed as gemm_shape=, so two throughput
// figures are only ever compared when they measured the same problem.
constexpr int kM = 1024, kN = 1024, kK = 1024;

// Operands are drawn as INTEGERS in [-2, 2] (TensorFillRandomUniform with
// bits=0), which every element type here represents exactly. Every product and
// every partial sum is then exactly representable in the fp32/fp64 accumulator
// (magnitudes stay far under 2^24), so a healthy device result matches the
// double host reference EXACTLY, in any accumulation order. The bound below is
// nonzero only to be a bound: any real defect perturbs an integer product by at
// least 1, a relative error around 1/4096 here — five orders of magnitude
// above it. This is what lets the tolerance be a fact rather than a guess.
constexpr double kDenseTolerance = 1e-6;

// The fp4 cell is the exception: its output element is BF16, whose 8-bit
// mantissa rounds values of this magnitude to ~0.4% steps. Same bound as
// compute-smoke, for the same measured reason.
constexpr double kFp4Tolerance = 0.01;

using burnin::kExitError;
using burnin::kExitFail;
using burnin::kExitPass;
using burnin::kExitSkip;
using burnin::Precision;

constexpr const char *kBuiltArch = BURNIN_CUDA_ARCH;

// DeviceResult is one device's whole outcome. gCurrent points at the one
// currently being processed — read only from the calling thread's own device,
// under `all` concurrency each thread's device is distinct so there is no
// shared mutable state between them, exactly as clockprobe's runOneDevice.
struct DeviceResult {
  int index = 0;
  int exitCode = kExitPass;
  std::string reason;

  bool identityRead = false;
  std::string busId, name, computeCap;

  std::map<std::string, double> values;  // nonfinite_count, max_abs_error, max_relative_error,
                                         // total_kernel_ms, gemm_iterations, achieved_tflops
  bool ranGemm = false;                 // false for a device that never reached measureWindow
  std::string shape;                    // "MxNxK" of the TIMED problem on this device
  double maxAbsRef = 0.0;
  // Throttle reasons seen while the timed loop ran (#544). Not in `values`:
  // a bit mask does not fold by Min/Max/Sum, it unions.
  bool haveReasons = false;
  unsigned long long reasonMask = 0;
};

// NVML, opened once in main() before any device runs and read-only after, so
// every device's sampler thread may use it. gNvmlOk false means no envelope is
// reported: the fields are omitted, never zeroed (#544).
nvmlrt::Library gNvml;
bool gNvmlOk = false;

// LoadSampler reads NVML for ONE device every 250 ms while the timed loop runs.
// It is RAII on purpose: measureWindow returns early on any error, and a
// std::thread destroyed while still joinable terminates the whole process.
class LoadSampler {
 public:
  explicit LoadSampler(const DeviceResult *d) {
    if (!gNvmlOk || !d->identityRead || gNvml.deviceGetHandleByPciBusId == nullptr) return;
    if (gNvml.deviceGetHandleByPciBusId(d->busId.c_str(), &dev_) != nvmlrt::kSuccess) return;
    thread_ = std::thread([this] {
      while (!stop_.load()) {
        sample();
        for (int i = 0; i < 10 && !stop_.load(); ++i) std::this_thread::sleep_for(std::chrono::milliseconds(25));
      }
    });
  }
  ~LoadSampler() { finish(); }
  // finish stops the thread; after it, env() is stable.
  void finish() {
    stop_.store(true);
    if (thread_.joinable()) thread_.join();
  }
  const loadenv::Envelope &env() const { return env_; }

 private:
  void sample() {
    unsigned int v = 0;
    if (gNvml.deviceGetClockInfo != nullptr && gNvml.deviceGetClockInfo(dev_, nvmlrt::kClockSM, &v) == nvmlrt::kSuccess)
      env_.addClock(v);
    if (gNvml.deviceGetTemperature != nullptr &&
        gNvml.deviceGetTemperature(dev_, nvmlrt::kTemperatureGpu, &v) == nvmlrt::kSuccess)
      env_.addTemp(v);
    if (gNvml.deviceGetPowerUsage != nullptr && gNvml.deviceGetPowerUsage(dev_, &v) == nvmlrt::kSuccess)
      env_.addPower(v / 1000.0);
    if (gNvml.deviceGetEnforcedPowerLimit != nullptr && gNvml.deviceGetEnforcedPowerLimit(dev_, &v) == nvmlrt::kSuccess)
      env_.addLimit(v / 1000.0);
    unsigned long long m = 0;
    if (gNvml.deviceGetCurrentClocksThrottleReasons != nullptr &&
        gNvml.deviceGetCurrentClocksThrottleReasons(dev_, &m) == nvmlrt::kSuccess)
      env_.addMask(m);
  }
  nvmlrt::Device dev_ = nullptr;
  std::thread thread_;
  std::atomic<bool> stop_{false};
  loadenv::Envelope env_;
};

// gCurrent is thread-local: under `all` concurrency, each worker thread runs
// its own device's whole pipeline start to finish before another device's
// gCurrent is ever set on that thread, but two DIFFERENT threads must never
// see or clobber each other's pointer.
thread_local DeviceResult *gCurrent = nullptr;

// fail() is ONLY for a measured verdict about the silicon. If you are reaching
// for it because something went wrong, you want errored(). The table in
// precision.h is the contract; this comment is the tap on the shoulder.
int fail(const std::string &why) {
  if (gCurrent != nullptr) {
    gCurrent->exitCode = kExitFail;
    gCurrent->reason = why;
  }
  return kExitFail;
}

// errored() is every path where the measurement did not happen. The hardware is
// unjudged, and saying so is the whole point.
int errored(const std::string &why) {
  if (gCurrent != nullptr) {
    gCurrent->exitCode = kExitError;
    gCurrent->reason = why;
  }
  return kExitError;
}

int skip(const std::string &why) {
  if (gCurrent != nullptr) {
    gCurrent->exitCode = kExitSkip;
    gCurrent->reason = why;
  }
  return kExitSkip;
}

// stripMarkerPrefix removes precision.h's baked-in "GEMM_SWEEP_XXX: " marker
// from a message meant for ONE device's `reason`. The combined marker for the
// whole test is decided once, in main(), from every device's exit code — a
// per-device reason that already carried its own marker would print a
// confusing "GEMM_SWEEP_SKIP: device 0: GEMM_SWEEP_SKIP: fp4 needs …". The
// precision.h functions are also used directly, unstripped, for the one
// whole-run refusal that happens before any device exists (BURNIN_VARIANT_
// PRECISION missing or unrecognised) — there the baked-in marker IS the
// marker.
std::string stripMarkerPrefix(const std::string &s) {
  const auto pos = s.find(": ");
  return pos == std::string::npos ? s : s.substr(pos + 2);
}

// A CUDA error is never a hardware verdict here: it stopped the measurement, it
// is not the measurement. The arch gate in processDevice has already refused
// the one case (a wrong-arch image) where the runtime's own message would
// mislead, so this is only the translation to the contract.
int cudaErrored(const char *where, cudaError_t err) {
  char buf[512];
  std::snprintf(buf, sizeof(buf),
                "CUDA error at %s: %s — the measurement did not happen and the part is UNJUDGED "
                "(this is a problem with the run, not a finding about the node)",
                where, err == cudaSuccess ? "no error latched" : cudaGetErrorString(err));
  return errored(buf);
}

// A CUTLASS status failure: the actionable detail is usually the CUDA error
// underneath it.
int cutlassErrored(const char *where) { return cudaErrored(where, cudaGetLastError()); }

// toDouble widens a device element for comparison WITHOUT losing what it had:
// double passes through untouched (a static_cast via float would silently round
// the fp64 cell's own output), float widens, and the narrow types go through
// their float conversion.
inline double toDouble(double v) { return v; }
inline double toDouble(float v) { return static_cast<double>(v); }
template <class T> inline double toDouble(T v) {
  return static_cast<double>(static_cast<float>(v));
}

// ── the measurement window ───────────────────────────────────────────────────

struct WindowStats {
  long iterations = 0;
  double totalKernelMs = 0.0;  // event-timed GEMM kernel time only: no verification, no readback
  double wallSeconds = 0.0;    // the whole timed loop, launch to final synchronise
  double maxAbsErr = 0.0;      // worst deviation across ALL iterations
  long long nonfinite = 0;     // NaN/Inf across ALL iterations
  double sumAbsFirst = 0.0;    // first iteration's magnitude, for the all-zeros check
};

// ── device-side verification (#657) ──────────────────────────────────────────
//
// The output used to be copied to the host and compared there after EVERY
// launch: 4 MB of readback plus a million-element host loop per iteration, so
// on a large part the GPU spent most of the window idle and achieved_tflops
// described launch overhead (the GB10 bf16 capture: 13,329 iterations in 616 ms
// of kernel time). Now a reduction kernel compares the whole output against the
// host-computed reference — uploaded once — straight from device memory, and
// only a 24-byte accumulator ever comes back. Every iteration is still checked
// in full; what changed is where the comparison runs, not what it compares
// against: the reference is still the host's double-precision GEMM, which no
// device path can vouch for.
//
// The timed problem can be larger than the problem the host reference was
// computed for (see burnin::problemScale): its operands repeat the base
// operands, so output element (i, j) must equal reference element
// (i % M0, j % N0). The kernel reads the reference through that modulus.
// The kernel and its accumulator live in a NAMED namespace on purpose: nvcc's
// generated host stub cannot name a kernel template instantiated with a type
// from another namespace when the template sits in an anonymous one.
}  // namespace

namespace gemmverify {

struct VerifyAcc {
  unsigned long long maxAbsErrBits;  // bit pattern of a non-negative double: orders as an integer
  unsigned long long nonfinite;
  double sumAbs;
};

template <class T> __host__ __device__ inline double devToDouble(T v) {
  return static_cast<double>(static_cast<float>(v));
}
__host__ __device__ inline double devToDouble(double v) { return v; }
__host__ __device__ inline double devToDouble(float v) { return static_cast<double>(v); }

template <class T>
__global__ void verifyKernel(const T *got, const double *ref, unsigned int cols,
                             unsigned int refRows, unsigned int refCols, unsigned long long total,
                             VerifyAcc *acc) {
  double maxErr = 0.0, sumAbs = 0.0;
  unsigned long long bad = 0;
  const unsigned long long stride = static_cast<unsigned long long>(gridDim.x) * blockDim.x;
  for (unsigned long long idx = static_cast<unsigned long long>(blockIdx.x) * blockDim.x + threadIdx.x;
       idx < total; idx += stride) {
    const unsigned int i = static_cast<unsigned int>(idx / cols);
    const unsigned int j = static_cast<unsigned int>(idx % cols);
    const double g = devToDouble(got[idx]);
    if (isnan(g) || isinf(g)) {
      ++bad;
      continue;
    }
    sumAbs += fabs(g);
    const double e = fabs(g - ref[static_cast<unsigned long long>(i % refRows) * refCols + (j % refCols)]);
    maxErr = fmax(maxErr, e);
  }
  // Every thread reaches here (the loop has no early exit), so the full-warp
  // shuffles are safe.
  for (int off = 16; off > 0; off >>= 1) {
    maxErr = fmax(maxErr, __shfl_down_sync(0xffffffffu, maxErr, off));
    sumAbs += __shfl_down_sync(0xffffffffu, sumAbs, off);
    bad += __shfl_down_sync(0xffffffffu, bad, off);
  }
  if ((threadIdx.x & 31) == 0) {
    if (bad != 0) atomicAdd(&acc->nonfinite, bad);
    if (sumAbs != 0.0) atomicAdd(&acc->sumAbs, sumAbs);
    if (maxErr > 0.0) atomicMax(&acc->maxAbsErrBits, static_cast<unsigned long long>(__double_as_longlong(maxErr)));
  }
}

}  // namespace gemmverify

namespace {

using gemmverify::VerifyAcc;
using gemmverify::verifyKernel;

// Verifier owns the device copy of the reference and two accumulators: slot 0
// takes the first iteration alone (the all-zeros check is judged on it), slot 1
// every later one. RAII: measureWindow returns early on any error.
class Verifier {
 public:
  Verifier() = default;
  Verifier(const Verifier &) = delete;
  Verifier &operator=(const Verifier &) = delete;
  ~Verifier() {
    if (ref_ != nullptr) cudaFree(ref_);
    if (acc_ != nullptr) cudaFree(acc_);
  }

  // init uploads the host reference. Records the error and returns false on any
  // failure — an allocation that fails here stopped the measurement, it is not
  // a finding about the part.
  bool init(const std::vector<double> &ref, unsigned int refRows, unsigned int refCols) {
    refRows_ = refRows;
    refCols_ = refCols;
    const std::size_t bytes = ref.size() * sizeof(double);
    if (cudaError_t e = cudaMalloc(reinterpret_cast<void **>(&ref_), bytes); e != cudaSuccess) {
      ref_ = nullptr;
      cudaErrored("cudaMalloc (device reference)", e);
      return false;
    }
    if (cudaError_t e = cudaMemcpy(ref_, ref.data(), bytes, cudaMemcpyHostToDevice); e != cudaSuccess) {
      cudaErrored("cudaMemcpy (device reference)", e);
      return false;
    }
    if (cudaError_t e = cudaMalloc(reinterpret_cast<void **>(&acc_), 2 * sizeof(VerifyAcc)); e != cudaSuccess) {
      acc_ = nullptr;
      cudaErrored("cudaMalloc (verify accumulators)", e);
      return false;
    }
    if (cudaError_t e = cudaMemset(acc_, 0, 2 * sizeof(VerifyAcc)); e != cudaSuccess) {
      cudaErrored("cudaMemset (verify accumulators)", e);
      return false;
    }
    return true;
  }

  // enqueue puts one comparison of `got` (rows x cols, row-major, packed) on the
  // default stream, behind the GEMM that wrote it. Returns -1 to continue or an
  // exit code it has already recorded.
  template <class T>
  int enqueue(const T *got, unsigned int rows, unsigned int cols, bool first) {
    const unsigned long long total = static_cast<unsigned long long>(rows) * cols;
    unsigned long long blocks = (total + 255) / 256;
    if (blocks > 8192) blocks = 8192;
    verifyKernel<T><<<static_cast<unsigned int>(blocks), 256>>>(got, ref_, cols, refRows_, refCols_,
                                                              total, acc_ + (first ? 0 : 1));
    if (cudaError_t e = cudaGetLastError(); e != cudaSuccess) return cudaErrored("verify kernel launch", e);
    return -1;
  }

  // read copies both accumulators back; call after the window has synchronised.
  bool read(WindowStats *s) {
    VerifyAcc h[2];
    if (cudaError_t e = cudaMemcpy(h, acc_, sizeof(h), cudaMemcpyDeviceToHost); e != cudaSuccess) {
      cudaErrored("cudaMemcpy (verify accumulators)", e);
      return false;
    }
    s->nonfinite = static_cast<long long>(h[0].nonfinite + h[1].nonfinite);
    s->sumAbsFirst = h[0].sumAbs;
    double m0 = 0.0, m1 = 0.0;
    std::memcpy(&m0, &h[0].maxAbsErrBits, sizeof(m0));
    std::memcpy(&m1, &h[1].maxAbsErrBits, sizeof(m1));
    s->maxAbsErr = std::fmax(m0, m1);
    return true;
  }

 private:
  double *ref_ = nullptr;
  VerifyAcc *acc_ = nullptr;
  unsigned int refRows_ = 1, refCols_ = 1;
};

// DevArray is a plain device allocation that reports failure instead of
// throwing: the timed problem's C/D buffers can be hundreds of megabytes.
template <class T>
class DevArray {
 public:
  DevArray() = default;
  DevArray(const DevArray &) = delete;
  DevArray &operator=(const DevArray &) = delete;
  ~DevArray() {
    if (p_ != nullptr) cudaFree(p_);
  }
  bool alloc(std::size_t count, const char *what) {
    if (cudaError_t e = cudaMalloc(reinterpret_cast<void **>(&p_), count * sizeof(T)); e != cudaSuccess) {
      p_ = nullptr;
      cudaErrored(what, e);
      return false;
    }
    if (cudaError_t e = cudaMemset(p_, 0, count * sizeof(T)); e != cudaSuccess) {
      cudaErrored(what, e);
      return false;
    }
    return true;
  }
  T *get() const { return p_; }

 private:
  T *p_ = nullptr;
};

// An RAII CUDA event: measureWindow's many early returns must not leak them.
struct Event {
  cudaEvent_t e = nullptr;
  Event() = default;
  Event(const Event &) = delete;
  Event &operator=(const Event &) = delete;
  ~Event() {
    if (e != nullptr) cudaEventDestroy(e);
  }
};

// Iterations are issued in batches and synchronised once per batch, so the GPU
// is never waiting on the host between launches. A batch aims at this much wall
// time, which also bounds how far the window can overshoot.
constexpr double kBatchTargetMs = 250.0;
constexpr int kMaxBatch = 64;

// measureWindow runs launch() until the wall-clock window closes (at least
// once), verifying every iteration on the device, then records the evidence and
// judges into `out`. launch() returns -1 to continue or an exit code it has
// already recorded (via fail/errored/cudaErrored/cutlassErrored, into gCurrent
// == out) — only the TERMINAL step stores rather than prints.
//
// Two throughputs are recorded and they answer different questions:
//   achieved_tflops  FLOPs over GEMM kernel time alone: what the silicon
//                    delivers while it is computing. Unchanged in meaning.
//   wall_tflops      FLOPs over the whole timed loop, verification included:
//                    what the part sustained as a load. kernel_duty_pct is the
//                    ratio, so a figure dominated by non-GEMM time says so.
//
// The metrics are recorded BEFORE the decision, so a failing or erroring run
// still leaves its full evidence behind in `out`.
template <class LaunchFn, class VerifyFn>
void measureWindow(long windowSeconds, double flopsPerIteration, double tolerance,
                   double maxAbsRef, DeviceResult *out, LaunchFn &&launch, Verifier &ver,
                   VerifyFn &&verify) {
  std::vector<Event> beg(kMaxBatch), end(kMaxBatch);
  for (int i = 0; i < kMaxBatch; ++i) {
    if (cudaError_t e = cudaEventCreate(&beg[static_cast<std::size_t>(i)].e); e != cudaSuccess) {
      beg[static_cast<std::size_t>(i)].e = nullptr;
      cudaErrored("cudaEventCreate", e);
      return;
    }
    if (cudaError_t e = cudaEventCreate(&end[static_cast<std::size_t>(i)].e); e != cudaSuccess) {
      end[static_cast<std::size_t>(i)].e = nullptr;
      cudaErrored("cudaEventCreate", e);
      return;
    }
  }

  WindowStats s;
  LoadSampler sampler(out);  // watches the timed loop only, not setup
  const auto wallStart = std::chrono::steady_clock::now();
  int batch = 1;  // the first batch is one iteration: it measures what to size the rest by
  for (;;) {
    for (int b = 0; b < batch; ++b) {
      cudaEventRecord(beg[static_cast<std::size_t>(b)].e);
      if (int rc = launch(); rc >= 0) { (void)rc; return; }
      cudaEventRecord(end[static_cast<std::size_t>(b)].e);
      if (int rc = verify(s.iterations == 0 && b == 0); rc >= 0) {
        (void)rc;
        return;
      }
    }
    // Surfaces any asynchronous fault from the launches and the verifier.
    if (cudaError_t e = cudaDeviceSynchronize(); e != cudaSuccess) {
      cudaErrored("cudaDeviceSynchronize", e);
      return;
    }
    for (int b = 0; b < batch; ++b) {
      float ms = 0.f;
      cudaEventElapsedTime(&ms, beg[static_cast<std::size_t>(b)].e, end[static_cast<std::size_t>(b)].e);
      s.totalKernelMs += ms;
    }
    s.iterations += batch;

    s.wallSeconds = std::chrono::duration<double>(std::chrono::steady_clock::now() - wallStart).count();
    if (windowSeconds <= 0 || s.wallSeconds >= static_cast<double>(windowSeconds)) break;

    const double perIterMs = std::fmax(s.wallSeconds * 1e3 / static_cast<double>(s.iterations), 1e-3);
    const double remainingMs = (static_cast<double>(windowSeconds) - s.wallSeconds) * 1e3;
    const double want = std::fmin(kBatchTargetMs, remainingMs) / perIterMs;
    batch = want < 1.0 ? 1 : (want > kMaxBatch ? kMaxBatch : static_cast<int>(want));
  }

  sampler.finish();
  sampler.env().store(&out->values);
  out->haveReasons = sampler.env().haveMask;
  out->reasonMask = sampler.env().mask;

  if (!ver.read(&s)) return;

  const double maxRelError = maxAbsRef > 0.0 ? s.maxAbsErr / maxAbsRef : INFINITY;
  out->ranGemm = true;
  out->maxAbsRef = maxAbsRef;
  out->values["nonfinite_count"] = static_cast<double>(s.nonfinite);
  out->values["max_abs_error"] = s.maxAbsErr;
  out->values["max_relative_error"] = maxRelError;
  out->values["total_kernel_ms"] = s.totalKernelMs;
  out->values["gemm_iterations"] = static_cast<double>(s.iterations);
  // A rate needs a nonzero denominator; if the clock measured nothing, the
  // honest move is to OMIT the key, never to record a number nobody measured.
  if (s.totalKernelMs > 0.0) {
    out->values["achieved_tflops"] =
        flopsPerIteration * static_cast<double>(s.iterations) / (s.totalKernelMs * 1e-3) / 1e12;
  }
  if (s.wallSeconds > 0.0) {
    out->values["wall_tflops"] =
        flopsPerIteration * static_cast<double>(s.iterations) / s.wallSeconds / 1e12;
    if (s.totalKernelMs > 0.0) {
      out->values["kernel_duty_pct"] = 100.0 * (s.totalKernelMs * 1e-3) / s.wallSeconds;
    }
  }

  // The verdict itself — the one place exit 0 and exit 1 are told apart — is
  // pure logic and lives in precision.h, where a test that cannot execute this
  // file drives it exhaustively (ordering included).
  switch (burnin::judgeWindow(s.nonfinite, maxAbsRef, s.sumAbsFirst, maxRelError, tolerance)) {
    case burnin::Judgement::FailNonfinite:
      fail("output contains NaN/Inf");
      return;
    case burnin::Judgement::ErrorNoYardstick:
      // An Error emits no measurand: without a yardstick the error figures
      // are not measurements, so this device is not folded or reported.
      out->ranGemm = false;
      errored("the host reference GEMM came out all zeros; the comparison has no yardstick "
             "and nothing was measured about this part");
      return;
    case burnin::Judgement::FailAllZeros:
      fail("device output is all zeros");
      return;
    case burnin::Judgement::FailMismatch:
      fail("numerical mismatch exceeds tolerance");
      return;
    case burnin::Judgement::Pass:
      break;
  }
  if (gCurrent != nullptr) {
    gCurrent->exitCode = kExitPass;
    gCurrent->reason.clear();
  }
}

// hostReference computes D = A×B on the host in double, from the EXACT operand
// values the device saw, and returns max|ref|. Independent of every device
// path: a broken tensor core cannot vouch for itself. UNCHANGED.
template <class TensorA, class TensorB>
double hostReference(TensorA &A, TensorB &B, std::vector<double> &ref) {
  std::vector<double> a(static_cast<std::size_t>(kM) * kK);
  std::vector<double> b(static_cast<std::size_t>(kK) * kN);
  for (int i = 0; i < kM; ++i)
    for (int k = 0; k < kK; ++k)
      a[static_cast<std::size_t>(i) * kK + k] = toDouble(A.host_ref().at({i, k}));
  for (int k = 0; k < kK; ++k)
    for (int j = 0; j < kN; ++j)
      b[static_cast<std::size_t>(k) * kN + j] = toDouble(B.host_ref().at({k, j}));

  ref.assign(static_cast<std::size_t>(kM) * kN, 0.0);
  for (int i = 0; i < kM; ++i) {
    double *r = &ref[static_cast<std::size_t>(i) * kN];
    for (int k = 0; k < kK; ++k) {
      const double av = a[static_cast<std::size_t>(i) * kK + k];
      const double *bp = &b[static_cast<std::size_t>(k) * kN];
      for (int j = 0; j < kN; ++j) r[j] += av * bp[j];
    }
  }
  double maxAbsRef = 0.0;
  for (double v : ref) maxAbsRef = std::fmax(maxAbsRef, std::fabs(v));
  return maxAbsRef;
}

// ── the 2.x cells: bf16, tf32, fp64 ──────────────────────────────────────────
//
// One template, three instantiations; the differences are exactly the element
// types, the op class and the TILE SHAPES, which are spelled out per cell
// below rather than left to DefaultGemmConfiguration. Two measured reasons:
//
//   1. The generic Sm80 tensor-op default hardcodes InstructionShape<16,8,16>,
//      a 16-bit-operand mma that does not exist for tf32 — there is no tf32
//      specialization at all, so the tf32 cell died as an incomplete
//      arch::Mma on both CI platforms, twice (once through float, once
//      through tfloat32_t).
//   2. The generic ThreadblockShape<128,256,64> at three stages needs ~144 KB
//      of shared memory — sized for A100-class parts. The SM12x consumer
//      parts this image targets have ~99 KB per block, so a cell built on the
//      default COMPILES everywhere and then errors at runtime on the exact
//      fleet it exists to measure. The tiles below stay under 64 KB.
// Fill big(i, k) = base(i % baseRows, k) — the base operand repeated down the
// rows (A) — and the column form for B. See burnin::problemScale for why the
// timed problem is the verified one replicated.
template <class Big, class Base>
void replicateRows(Big &big, Base &base, int bigRows, int cols, int baseRows) {
  for (int i = 0; i < bigRows; ++i)
    for (int k = 0; k < cols; ++k) big.host_ref().at({i, k}) = base.host_ref().at({i % baseRows, k});
}
template <class Big, class Base>
void replicateCols(Big &big, Base &base, int rows, int bigCols, int baseCols) {
  for (int k = 0; k < rows; ++k)
    for (int j = 0; j < bigCols; ++j) big.host_ref().at({k, j}) = base.host_ref().at({k, j % baseCols});
}

// timedScale sizes the timed problem to this device. A failure to read free
// memory is an Error (the measurement did not happen), never a smaller guess.
bool timedScale(int smCount, std::size_t abBytes, std::size_t cdBytes, int *scale) {
  std::size_t freeB = 0, totalB = 0;
  if (cudaError_t e = cudaMemGetInfo(&freeB, &totalB); e != cudaSuccess) {
    cudaErrored("cudaMemGetInfo", e);
    return false;
  }
  *scale = burnin::problemScale(smCount, static_cast<unsigned long long>(freeB), kM, kN, kK, abBytes, cdBytes);
  return true;
}

std::string shapeString(int m, int n, int k) {
  return std::to_string(m) + "x" + std::to_string(n) + "x" + std::to_string(k);
}

template <class Gemm>
void runDense2x(long windowSeconds, int smCount, DeviceResult *out) {
  using ElementAB = typename Gemm::ElementA;
  using ElementCD = typename Gemm::ElementC;
  using ElementAcc = typename Gemm::ElementAccumulator;
  using LayoutA = typename Gemm::LayoutA;
  using LayoutB = typename Gemm::LayoutB;
  using LayoutC = typename Gemm::LayoutC;

  int scale = 1;
  if (!timedScale(smCount, sizeof(ElementAB), sizeof(ElementCD), &scale)) return;
  const int bigM = kM * scale, bigN = kN * scale;
  out->shape = shapeString(bigM, bigN, kK);

  // The BASE operands: the problem the host reference is computed for.
  cutlass::gemm::GemmCoord baseProblem(kM, kN, kK);
  cutlass::HostTensor<ElementAB, LayoutA> A0(baseProblem.mk());
  cutlass::HostTensor<ElementAB, LayoutB> B0(baseProblem.kn());
  // Integer grid points; see kDenseTolerance for why this makes the comparison
  // exact rather than tolerance-shaped.
  cutlass::reference::host::TensorFillRandomUniform(A0.host_view(), 2024, 2.0, -2.0, 0);
  cutlass::reference::host::TensorFillRandomUniform(B0.host_view(), 2025, 2.0, -2.0, 0);

  // The TIMED operands: the base ones repeated `scale` times along M and N.
  // With scale == 1 this is a plain copy.
  cutlass::gemm::GemmCoord problem(bigM, bigN, kK);
  cutlass::HostTensor<ElementAB, LayoutA> A(problem.mk());
  cutlass::HostTensor<ElementAB, LayoutB> B(problem.kn());
  replicateRows(A, A0, bigM, kK, kM);
  replicateCols(B, B0, kK, bigN, kN);
  A.sync_device();
  B.sync_device();

  // C and D are device-only: at the scaled size they are hundreds of megabytes
  // and no host copy of either is ever read.
  DevArray<ElementCD> C, D;
  const std::size_t outElems = static_cast<std::size_t>(bigM) * static_cast<std::size_t>(bigN);
  if (!C.alloc(outElems, "cudaMalloc (C)") || !D.alloc(outElems, "cudaMalloc (D)")) return;
  const auto extent = cutlass::MatrixCoord(bigM, bigN);
  cutlass::TensorRef<ElementCD, LayoutC> cRef(C.get(), LayoutC::packed(extent));
  cutlass::TensorRef<ElementCD, LayoutC> dRef(D.get(), LayoutC::packed(extent));

  typename Gemm::Arguments args(problem, A.device_ref(), B.device_ref(), cRef, dRef,
                                {ElementAcc(1), ElementAcc(0)});

  // Everything from here to the comparison is SETUP: none of it measures the
  // part, so none of it may report a hardware verdict.
  Gemm gemm;
  if (Gemm::can_implement(args) != cutlass::Status::kSuccess) {
    cutlassErrored("can_implement rejected the problem");
    return;
  }
  cutlass::device_memory::allocation<uint8_t> workspace(Gemm::get_workspace_size(args));
  if (gemm.initialize(args, workspace.get()) != cutlass::Status::kSuccess) {
    cutlassErrored("gemm.initialize failed");
    return;
  }
  if (gemm() != cutlass::Status::kSuccess) {
    cutlassErrored("warmup gemm.run failed");
    return;
  }
  if (cudaError_t e = cudaDeviceSynchronize(); e != cudaSuccess) {
    cudaErrored("warmup cudaDeviceSynchronize", e);
    return;
  }

  std::vector<double> ref;
  const double maxAbsRef = hostReference(A0, B0, ref);
  Verifier ver;
  if (!ver.init(ref, kM, kN)) return;

  auto launch = [&]() -> int {
    if (gemm() != cutlass::Status::kSuccess) return cutlassErrored("gemm.run failed");
    return -1;
  };
  measureWindow(windowSeconds, 2.0 * bigM * bigN * kK, kDenseTolerance, maxAbsRef, out, launch, ver,
                [&](bool first) { return ver.enqueue(static_cast<const ElementCD *>(D.get()),
                                                     static_cast<unsigned int>(bigM),
                                                     static_cast<unsigned int>(bigN), first); });
}

}  // namespace

// ── the tensor-core cells: fp4 (block-scaled) and fp8 (dense) ────────────────
//
// Whether this build has its family's MMA path at all. Decided ONCE for both
// cells; two #if conditions that must agree eventually stop agreeing.
//
// The family is BURNIN_GEMM_KERNEL_FAMILY (see the top of this file): 12 builds
// the Sm120 kernels the gemm-sweep image ships, 10 the Sm100 (tcgen05) kernels
// the gemm-sweep-sm10x image ships. Each image's Dockerfile keys its own guard
// on its own family's macro and its own ASSUME switch.
//
// BURNIN_GEMM_ASSUME_NO_SM120_MMA / _SM100_MMA force the fallback and exist for
// COMPILE COVERAGE ONLY: the #else below would otherwise never be compiled by
// any build (measured on CUTLASS v4.6.1 / CUDA 13.0.1, the SM120/SM121 macros
// are defined even for -arch=sm_80, so no arch flag reaches it — only an older
// CUTLASS would; compute-smoke-sm10x records the same of the SM100 macro). Each
// Dockerfile compiles both sides of this switch on every image build and
// refuses to ship a binary that took the #else.
#if BURNIN_GEMM_KERNEL_FAMILY == 10
#if defined(BURNIN_GEMM_ASSUME_NO_SM100_MMA)
#define BURNIN_GEMM_HAVE_TC_MMA 0
#elif defined(CUTLASS_ARCH_MMA_SM100_SUPPORTED)
#define BURNIN_GEMM_HAVE_TC_MMA 1
#else
#define BURNIN_GEMM_HAVE_TC_MMA 0
#endif
#else
#if defined(BURNIN_GEMM_ASSUME_NO_SM120_MMA)
#define BURNIN_GEMM_HAVE_TC_MMA 0
#elif defined(CUTLASS_ARCH_MMA_SM120_SUPPORTED) || defined(CUTLASS_ARCH_MMA_SM121_SUPPORTED)
#define BURNIN_GEMM_HAVE_TC_MMA 1
#else
#define BURNIN_GEMM_HAVE_TC_MMA 0
#endif
#endif

#if BURNIN_GEMM_HAVE_TC_MMA

using namespace cute;

// The per-family kernel choice, and NOTHING else differs between the images:
// the operand types, alignments, scale-factor layout (Sm1xxBlkScaledConfig is
// shared by both families), host reference, tolerance and verdict are one code.
//
//   SM12x (gemm-sweep): arch::Sm120, warp-level block-scaled mma.sync, the
//     128x128x128 tile and ping-pong schedule compute-smoke verified on GB10.
//   SM10x (gemm-sweep-sm10x): arch::Sm100, tcgen05.mma accumulating in TMEM.
//     fp4 takes compute-smoke-sm10x's single-SM 128x128x256 tile (K=256, as
//     CUTLASS's own NVFP4 example 72a); fp8 a single-SM 128x128x128 tile, as
//     CUTLASS's dense Blackwell examples. Both a 1x1x1 cluster and the
//     builder's auto schedule: a correctness-checked sweep cell has no use for
//     the 2-SM pair or the multicast a peak-throughput configuration buys, so
//     the achieved TFLOPS on SM10x is NOT a peak figure. NOT YET RUN ON
//     SILICON (#651): the image build is the only thing that has compiled it.
namespace tcfamily {
#if BURNIN_GEMM_KERNEL_FAMILY == 10
using ArchTag          = cutlass::arch::Sm100;
using Fp4TileShape     = Shape<_128, _128, _256>;
using Fp8TileShape     = Shape<_128, _128, _128>;
using MainloopSchedule = cutlass::gemm::collective::KernelScheduleAuto;
#else
using ArchTag          = cutlass::arch::Sm120;
using Fp4TileShape     = Shape<_128, _128, _128>;
using Fp8TileShape     = Shape<_128, _128, _128>;
using MainloopSchedule = cutlass::gemm::KernelTmaWarpSpecializedPingpong;
#endif
}  // namespace tcfamily

// The fp4 cell: block-scaled NVFP4, the same configuration compute-smoke has
// verified on real SM121 silicon. Duplicated deliberately rather than imported:
// each runner is its own Docker build context, and this cell must keep working
// even when compute-smoke's evolves.
namespace fp4cell {

using ElementA   = cutlass::nv_float4_t<cutlass::float_e2m1_t>;
using ElementB   = cutlass::nv_float4_t<cutlass::float_e2m1_t>;
using ElementC   = cutlass::bfloat16_t;
using ElementD   = cutlass::bfloat16_t;
using ElementAcc = float;

using LayoutATag = cutlass::layout::RowMajor;
using LayoutBTag = cutlass::layout::ColumnMajor;
using LayoutCTag = cutlass::layout::RowMajor;

constexpr int kAlignA = 32;
constexpr int kAlignB = 32;
constexpr int kAlignC = 128 / cutlass::sizeof_bits<ElementC>::value;
constexpr int kAlignD = 128 / cutlass::sizeof_bits<ElementD>::value;

using ArchTag      = tcfamily::ArchTag;
using OpClass      = cutlass::arch::OpClassBlockScaledTensorOp;
using TileShape    = tcfamily::Fp4TileShape;
using ClusterShape = Shape<_1, _1, _1>;

using CollectiveEpilogue = typename cutlass::epilogue::collective::CollectiveBuilder<
    ArchTag, OpClass, TileShape, ClusterShape,
    cutlass::epilogue::collective::EpilogueTileAuto,
    ElementAcc, ElementAcc,
    ElementC, LayoutCTag, kAlignC,
    ElementD, LayoutCTag, kAlignD,
    cutlass::epilogue::collective::EpilogueScheduleAuto>::CollectiveOp;

using CollectiveMainloop = typename cutlass::gemm::collective::CollectiveBuilder<
    ArchTag, OpClass,
    ElementA, LayoutATag, kAlignA,
    ElementB, LayoutBTag, kAlignB,
    ElementAcc, TileShape, ClusterShape,
    cutlass::gemm::collective::StageCountAutoCarveout<
        static_cast<int>(sizeof(typename CollectiveEpilogue::SharedStorage))>,
    tcfamily::MainloopSchedule>::CollectiveOp;

using GemmKernel = cutlass::gemm::kernel::GemmUniversal<
    Shape<int, int, int, int>, CollectiveMainloop, CollectiveEpilogue, void>;
using Gemm = cutlass::gemm::device::GemmUniversalAdapter<GemmKernel>;

using StrideA   = typename Gemm::GemmKernel::StrideA;
using StrideB   = typename Gemm::GemmKernel::StrideB;
using StrideD   = typename Gemm::GemmKernel::StrideD;
using LayoutSFA = typename Gemm::GemmKernel::CollectiveMainloop::LayoutSFA;
using LayoutSFB = typename Gemm::GemmKernel::CollectiveMainloop::LayoutSFB;
using SFConfig  = typename Gemm::GemmKernel::CollectiveMainloop::Sm1xxBlkScaledConfig;

template <class T> auto iter(T *p) { return cute::recast_ptr<T>(p); }

// One independent copy of the base problem: its own operands, scale factors and
// output, all separately allocated. Every set is filled from the same seeds, so
// all sets share one host reference (the host GETT is the slow part) while
// remaining physically independent allocations the GPU works on concurrently.
using PVL = cutlass::layout::PackedVectorLayout;
struct OperandSet {
  cutlass::HostTensor<typename ElementA::DataType, PVL>        A;
  cutlass::HostTensor<typename ElementB::DataType, PVL>        B;
  cutlass::HostTensor<typename ElementA::ScaleFactorType, PVL> SFA;
  cutlass::HostTensor<typename ElementB::ScaleFactorType, PVL> SFB;
  cutlass::HostTensor<ElementD, PVL>                           D;
  cutlass::device_memory::allocation<uint8_t>                  workspace;
  Gemm gemm;
  cudaStream_t stream = nullptr;
  OperandSet(int nA, int nB, int nSFA, int nSFB, int nD)
      : A(cutlass::make_Coord(nA)), B(cutlass::make_Coord(nB)), SFA(cutlass::make_Coord(nSFA)),
        SFB(cutlass::make_Coord(nSFB)), D(cutlass::make_Coord(nD)) {}
  OperandSet(const OperandSet &) = delete;
  OperandSet &operator=(const OperandSet &) = delete;
  ~OperandSet() {
    if (stream != nullptr) cudaStreamDestroy(stream);
  }
};

void run(long windowSeconds, int smCount, DeviceResult *out) {
  const auto shape = cute::make_shape(kM, kN, kK, 1);

  auto stride_A = cutlass::make_cute_packed_stride(StrideA{}, {kM, kK, 1});
  auto stride_B = cutlass::make_cute_packed_stride(StrideB{}, {kN, kK, 1});
  auto stride_D = cutlass::make_cute_packed_stride(StrideD{}, {kM, kN, 1});
  auto layout_A = make_layout(make_shape(kM, kK, 1), stride_A);
  auto layout_B = make_layout(make_shape(kN, kK, 1), stride_B);
  auto layout_D = make_layout(make_shape(kM, kN, 1), stride_D);
  LayoutSFA layout_SFA = SFConfig::tile_atom_to_shape_SFA(shape);
  LayoutSFB layout_SFB = SFConfig::tile_atom_to_shape_SFB(shape);

  const int nA = size(layout_A), nB = size(layout_B), nD = size(layout_D);
  const int nSFA = size(filter_zeros(layout_SFA)), nSFB = size(filter_zeros(layout_SFB));

  // How many independent sets fill this device. The fp4 operands cannot be
  // replicated into one bigger GEMM (the scale-factor layout is an
  // atom-interleaved blob), so the device is filled with concurrent GEMMs
  // instead. A set is ~A+B at 4 bits, the scale factors, and a bf16 D.
  std::size_t freeB = 0, totalB = 0;
  if (cudaError_t e = cudaMemGetInfo(&freeB, &totalB); e != cudaSuccess) {
    cudaErrored("cudaMemGetInfo", e);
    return;
  }
  const unsigned long long perSet = (static_cast<unsigned long long>(nA) + nB) / 2 + nSFA + nSFB +
                                    static_cast<unsigned long long>(nD) * sizeof(ElementD) +
                                    (1ULL << 20);  // workspace and slack
  const int sets = burnin::independentSets(smCount, static_cast<unsigned long long>(freeB), kM, kN, perSet);
  out->shape = std::to_string(sets) + "x(" + std::to_string(kM) + "x" + std::to_string(kN) + "x" +
               std::to_string(kK) + ")";

  // Operands land on exact e2m1 grid points; scale factors stay in a benign
  // e4m3 range. Same seeds as compute-smoke so a divergence between the two
  // runners on the same part is a real finding, not noise.
  std::vector<std::unique_ptr<OperandSet>> set;
  set.reserve(static_cast<std::size_t>(sets));
  for (int i = 0; i < sets; ++i) {
    set.emplace_back(new OperandSet(nA, nB, nSFA, nSFB, nD));
    OperandSet &o = *set.back();
    cutlass::reference::host::TensorFillRandomUniform(o.A.host_view(), 2024, 2.0, -2.0, 0);
    cutlass::reference::host::TensorFillRandomUniform(o.B.host_view(), 2025, 2.0, -2.0, 0);
    cutlass::reference::host::TensorFillRandomUniform(o.SFA.host_view(), 2026, 2.0, 0.5, 0);
    cutlass::reference::host::TensorFillRandomUniform(o.SFB.host_view(), 2027, 2.0, 0.5, 0);
    o.A.sync_device(); o.B.sync_device(); o.SFA.sync_device(); o.SFB.sync_device();

    typename Gemm::Arguments args{
        cutlass::gemm::GemmUniversalMode::kGemm,
        {kM, kN, kK, 1},
        {o.A.device_data(), stride_A, o.B.device_data(), stride_B,
         o.SFA.device_data(), layout_SFA, o.SFB.device_data(), layout_SFB},
        {{1.0f, 0.0f}, nullptr, stride_D, o.D.device_data(), stride_D}};

    o.workspace.reset(Gemm::get_workspace_size(args));
    if (o.gemm.can_implement(args) != cutlass::Status::kSuccess) {
      cutlassErrored("can_implement rejected the problem");
      return;
    }
    if (o.gemm.initialize(args, o.workspace.get()) != cutlass::Status::kSuccess) {
      cutlassErrored("gemm.initialize failed");
      return;
    }
    // A BLOCKING stream: work in it is ordered against the legacy default
    // stream the timing events and the verify kernels run on, which is what
    // lets one event pair bracket all the concurrent GEMMs.
    if (cudaError_t e = cudaStreamCreate(&o.stream); e != cudaSuccess) {
      o.stream = nullptr;
      cudaErrored("cudaStreamCreate", e);
      return;
    }
  }

  // Warmup, all sets.
  for (auto &o : set) {
    if (o->gemm.run(o->stream) != cutlass::Status::kSuccess) {
      cutlassErrored("warmup gemm.run failed");
      return;
    }
  }
  if (cudaError_t e = cudaDeviceSynchronize(); e != cudaSuccess) {
    cudaErrored("warmup cudaDeviceSynchronize", e);
    return;
  }

  // Independent reference: CUTLASS host block-scaled GETT, fp32 accumulate.
  // One reference serves every set (identical contents).
  OperandSet &o0 = *set.front();
  cutlass::HostTensor<ElementAcc, PVL> Ref(cutlass::make_Coord(nD));
  auto tA = make_tensor(iter(o0.A.host_data()), layout_A);
  auto tB = make_tensor(iter(o0.B.host_data()), layout_B);
  auto tSFA = make_tensor(o0.SFA.host_data(), layout_SFA);
  auto tSFB = make_tensor(o0.SFB.host_data(), layout_SFB);
  auto tRef = make_tensor(iter(Ref.host_data()), layout_D);
  cutlass::reference::host::GettBlockScalingMainloopParams<
      ElementAcc, decltype(tA), decltype(tSFA), decltype(tB), decltype(tSFB)>
      mainloop{tA, tSFA, tB, tSFB};
  cutlass::reference::host::GettBlockScalingEpilogueParams<
      ElementAcc, ElementAcc, ElementAcc, decltype(tRef), decltype(tRef)>
      epilogue{1.0f, 0.0f, tRef, tRef};
  cutlass::reference::host::Gemm3x(mainloop, epilogue);

  std::vector<double> ref(static_cast<std::size_t>(nD));
  double maxAbsRef = 0.0;
  for (int i = 0; i < nD; ++i) {
    ref[i] = static_cast<double>(Ref.host_data()[i]);
    maxAbsRef = std::fmax(maxAbsRef, std::fabs(ref[i]));
  }

  Verifier ver;
  if (!ver.init(ref, kM, kN)) return;

  // One iteration = every set's GEMM, each on its own stream, so the sets run
  // concurrently; the timing event pair on the default stream waits for all of
  // them. Each set's output is verified in full, every iteration.
  auto launch = [&]() -> int {
    for (auto &o : set) {
      if (o->gemm.run(o->stream) != cutlass::Status::kSuccess) return cutlassErrored("gemm.run failed");
    }
    return -1;
  };
  auto verify = [&](bool first) -> int {
    for (auto &o : set) {
      if (int rc = ver.enqueue(static_cast<const ElementD *>(o->D.device_data()),
                               static_cast<unsigned int>(kM), static_cast<unsigned int>(kN), first);
          rc >= 0)
        return rc;
    }
    return -1;
  };
  measureWindow(windowSeconds, 2.0 * kM * kN * kK * sets, kFp4Tolerance, maxAbsRef, out, launch, ver,
                verify);
}

}  // namespace fp4cell

// The fp8 cell: dense e4m3, fp32 accumulate, fp32 out, through the family's
// (Sm120 or Sm100) non-block-scaled collective builder. Output in fp32 on purpose: it removes
// the output-rounding term from the comparison, so this cell keeps the exact
// integer-operand property the 2.x cells have.
namespace fp8cell {

using ElementA   = cutlass::float_e4m3_t;
using ElementB   = cutlass::float_e4m3_t;
using ElementC   = float;
using ElementD   = float;
using ElementAcc = float;

using LayoutATag = cutlass::layout::RowMajor;
using LayoutBTag = cutlass::layout::ColumnMajor;
using LayoutCTag = cutlass::layout::RowMajor;

constexpr int kAlignA = 128 / cutlass::sizeof_bits<ElementA>::value;  // 16
constexpr int kAlignB = 128 / cutlass::sizeof_bits<ElementB>::value;  // 16
constexpr int kAlignC = 128 / cutlass::sizeof_bits<ElementC>::value;  // 4
constexpr int kAlignD = 128 / cutlass::sizeof_bits<ElementD>::value;  // 4

using ArchTag      = tcfamily::ArchTag;
using OpClass      = cutlass::arch::OpClassTensorOp;
using TileShape    = tcfamily::Fp8TileShape;
using ClusterShape = Shape<_1, _1, _1>;

using CollectiveEpilogue = typename cutlass::epilogue::collective::CollectiveBuilder<
    ArchTag, OpClass, TileShape, ClusterShape,
    cutlass::epilogue::collective::EpilogueTileAuto,
    ElementAcc, ElementAcc,
    ElementC, LayoutCTag, kAlignC,
    ElementD, LayoutCTag, kAlignD,
    cutlass::epilogue::collective::EpilogueScheduleAuto>::CollectiveOp;

using CollectiveMainloop = typename cutlass::gemm::collective::CollectiveBuilder<
    ArchTag, OpClass,
    ElementA, LayoutATag, kAlignA,
    ElementB, LayoutBTag, kAlignB,
    ElementAcc, TileShape, ClusterShape,
    cutlass::gemm::collective::StageCountAutoCarveout<
        static_cast<int>(sizeof(typename CollectiveEpilogue::SharedStorage))>,
    tcfamily::MainloopSchedule>::CollectiveOp;

using GemmKernel = cutlass::gemm::kernel::GemmUniversal<
    Shape<int, int, int, int>, CollectiveMainloop, CollectiveEpilogue, void>;
using Gemm = cutlass::gemm::device::GemmUniversalAdapter<GemmKernel>;

using StrideA = typename Gemm::GemmKernel::StrideA;
using StrideB = typename Gemm::GemmKernel::StrideB;
using StrideC = typename Gemm::GemmKernel::StrideC;
using StrideD = typename Gemm::GemmKernel::StrideD;

void run(long windowSeconds, int smCount, DeviceResult *out) {
  int scale = 1;
  if (!timedScale(smCount, sizeof(ElementA), sizeof(ElementD), &scale)) return;
  const int bigM = kM * scale, bigN = kN * scale;
  out->shape = shapeString(bigM, bigN, kK);

  auto stride_A = cutlass::make_cute_packed_stride(StrideA{}, {bigM, kK, 1});
  auto stride_B = cutlass::make_cute_packed_stride(StrideB{}, {bigN, kK, 1});
  auto stride_C = cutlass::make_cute_packed_stride(StrideC{}, {bigM, bigN, 1});
  auto stride_D = cutlass::make_cute_packed_stride(StrideD{}, {bigM, bigN, 1});

  // Base operands (what the host reference is computed for), then the timed
  // operands as the base repeated along M and N.
  cutlass::gemm::GemmCoord baseProblem(kM, kN, kK);
  cutlass::HostTensor<ElementA, cutlass::layout::RowMajor>    A0(baseProblem.mk());
  cutlass::HostTensor<ElementB, cutlass::layout::ColumnMajor> B0(baseProblem.kn());
  cutlass::reference::host::TensorFillRandomUniform(A0.host_view(), 2024, 2.0, -2.0, 0);
  cutlass::reference::host::TensorFillRandomUniform(B0.host_view(), 2025, 2.0, -2.0, 0);

  cutlass::gemm::GemmCoord problem(bigM, bigN, kK);
  cutlass::HostTensor<ElementA, cutlass::layout::RowMajor>    A(problem.mk());
  cutlass::HostTensor<ElementB, cutlass::layout::ColumnMajor> B(problem.kn());
  replicateRows(A, A0, bigM, kK, kM);
  replicateCols(B, B0, kK, bigN, kN);
  A.sync_device();
  B.sync_device();

  DevArray<ElementD> D;
  if (!D.alloc(static_cast<std::size_t>(bigM) * static_cast<std::size_t>(bigN), "cudaMalloc (D)")) return;

  typename Gemm::Arguments args{
      cutlass::gemm::GemmUniversalMode::kGemm,
      {bigM, bigN, kK, 1},
      {A.device_data(), stride_A, B.device_data(), stride_B},
      {{1.0f, 0.0f}, nullptr, stride_C, D.get(), stride_D}};

  Gemm gemm;
  cutlass::device_memory::allocation<uint8_t> workspace(Gemm::get_workspace_size(args));
  if (gemm.can_implement(args) != cutlass::Status::kSuccess) {
    cutlassErrored("can_implement rejected the problem");
    return;
  }
  if (gemm.initialize(args, workspace.get()) != cutlass::Status::kSuccess) {
    cutlassErrored("gemm.initialize failed");
    return;
  }
  if (gemm.run() != cutlass::Status::kSuccess) {
    cutlassErrored("warmup gemm.run failed");
    return;
  }
  if (cudaError_t e = cudaDeviceSynchronize(); e != cudaSuccess) {
    cudaErrored("warmup cudaDeviceSynchronize", e);
    return;
  }

  std::vector<double> ref;
  const double maxAbsRef = hostReference(A0, B0, ref);
  Verifier ver;
  if (!ver.init(ref, kM, kN)) return;

  auto launch = [&]() -> int {
    if (gemm.run() != cutlass::Status::kSuccess) return cutlassErrored("gemm.run failed");
    return -1;
  };
  measureWindow(windowSeconds, 2.0 * bigM * bigN * kK, kDenseTolerance, maxAbsRef, out, launch, ver,
                [&](bool first) { return ver.enqueue(static_cast<const ElementD *>(D.get()),
                                                     static_cast<unsigned int>(bigM),
                                                     static_cast<unsigned int>(bigN), first); });
}

}  // namespace fp8cell

#endif  // BURNIN_GEMM_HAVE_TC_MMA

namespace {

long readWindowSeconds() {
  const char *s = std::getenv("BURNIN_DURATION_SECONDS");
  if (s == nullptr || *s == '\0') return 0;
  char *end = nullptr;
  const long v = std::strtol(s, &end, 10);
  if (end == s || v < 0) return 0;
  return v;
}

// processDevice is what main() used to be, scoped to one device, from the
// point cudaGetDevice(&dev) used to run — dev is now `index`, explicitly set.
// Every early `return` here means "stop processing THIS device": the arch
// gates and the precision-cell dispatch are UNCHANGED in substance from the
// single-device engine; only the wrapping is new. `p` and `raw` are already
// resolved once, globally, before any device — a precision is the execution's
// identity and does not vary per device.
void processDevice(int index, long windowSecondsForThisDevice, Precision p, const std::string &raw,
                   DeviceResult *out) {
  out->index = index;
  gCurrent = out;

  if (cudaError_t e = cudaSetDevice(index); e != cudaSuccess) {
    cudaErrored("cudaSetDevice", e);
    return;
  }
  cudaDeviceProp props{};
  // No device is an ERROR, not a failure: a pod that got no GPU has told us
  // nothing at all about the node's compute paths.
  if (cudaError_t e = cudaGetDeviceProperties(&props, index); e != cudaSuccess) {
    cudaErrored("no usable CUDA device (cudaGetDeviceProperties)", e);
    return;
  }
  char busId[32] = {0};
  out->identityRead = cudaDeviceGetPCIBusId(busId, sizeof(busId), index) == cudaSuccess;
  if (out->identityRead) out->busId = busId;
  out->name = props.name;

#if defined(BURNIN_GEMM_FORCE_CC_MAJOR) && defined(BURNIN_GEMM_FORCE_CC_MINOR)
  // TEST-ONLY, and never present in a published image. The Skip path below can
  // only be taken by a part that lacks a precision, and the fleet in front of
  // this project supports all five — so defining these two macros builds the
  // SAME source with the SAME toolchain and runs it on a REAL GPU while telling
  // it the part reports a capability it does not have. Compile-time so no
  // environment variable can reach it; no Dockerfile may define it
  // (runners/pins_test.go); and the build announces itself in a key=value line
  // that rides into the stored result, so any verdict it produced is
  // self-identifying forever.
  props.major = BURNIN_GEMM_FORCE_CC_MAJOR;
  props.minor = BURNIN_GEMM_FORCE_CC_MINOR;
  if (index == 0) std::printf("forced_compute_cap=%d.%d\n", props.major, props.minor);
#endif

  char cc[16];
  std::snprintf(cc, sizeof(cc), "%d.%d", props.major, props.minor);
  out->computeCap = cc;
  const int cc_int = props.major * 10 + props.minor;

  // The gates, in an order that is load-bearing (precision.h documents each):
  //
  //   1. scopeOf — does the PART support this precision at all? A shortfall
  //      here is a positively established property of the silicon, so it
  //      outranks any statement about the image: fp4 on an H100 is a Skip even
  //      when the image is also wrong for the part, because NVFP4 acceptance
  //      genuinely does not apply to Hopper.
  //   2. kernelFamilyCovers — for fp4 and fp8 only: does this SOURCE's kernel
  //      implement the part's tensor-core path (Sm120 in gemm-sweep, Sm100 in
  //      gemm-sweep-sm10x)? Before archCovers because a CC 10.x part fails both
  //      against the SM12x image and only this answer is actionable: the
  //      cubin answer invites a CUDA_ARCH rebuild that compiles the wrong
  //      kernel (#651, compute-smoke's #10 loop).
  //   3. archCovers — the part is in scope, so does this IMAGE carry code for
  //      it? A mismatch is an Error, never a Skip: a B200 supports every
  //      precision here, and reporting "out of scope" would certify a fleet as
  //      exempt from the very capability it has (issue #10's lesson). Answered
  //      BEFORE any launch because the runtime does not answer it reliably —
  //      an sm_120a image LOADS on a CC 12.1 GB10 and asserts inside the
  //      kernel, stickily, under several hundred lines of CUTLASS spew that
  //      would overwrite this diagnosis in the stored result.
  //
  // The two message-composing functions bake their own "GEMM_SWEEP_XXX: "
  // marker in; stripMarkerPrefix removes it here because the marker for the
  // WHOLE test is decided once, in main(), from every device's exit code.
  switch (burnin::scopeOf(p, cc_int)) {
    case burnin::Scope::Refuse:
      errored(stripMarkerPrefix(burnin::refuseMessage(p, raw, cc_int)));
      return;
    case burnin::Scope::Skip:
      skip(stripMarkerPrefix(burnin::skipMessage(p, cc_int)));
      return;
    case burnin::Scope::Run:
      break;
  }

  if (burnin::kernelFamilyCovers(p, BURNIN_GEMM_KERNEL_FAMILY, cc_int) ==
      burnin::FamilyCover::WrongFamily) {
    errored(stripMarkerPrefix(burnin::wrongFamilyMessage(p, BURNIN_GEMM_KERNEL_FAMILY, cc_int)));
    return;
  }

  if (burnin::archCovers(kBuiltArch, cc_int) == burnin::ArchCover::Mismatch) {
    errored(stripMarkerPrefix(burnin::mismatchMessage(kBuiltArch, cc_int)));
    return;
  }

  switch (p) {
#if BURNIN_GEMM_HAVE_TC_MMA
    case Precision::FP4:
      fp4cell::run(windowSecondsForThisDevice, props.multiProcessorCount, out);
      return;
    case Precision::FP8:
      fp8cell::run(windowSecondsForThisDevice, props.multiProcessorCount, out);
      return;
#else
    case Precision::FP4:
    case Precision::FP8:
      // A build-flag or toolchain mistake in the image, not a fault in the
      // silicon: the part is in scope and UNJUDGED. The exact wording is
      // asserted by the Dockerfile, which compiles this branch on every build
      // and refuses to ship a binary that took it.
#if BURNIN_GEMM_KERNEL_FAMILY == 10
      errored(
          "this binary was not compiled with SM100/SM103 tensor-core MMA support (need CUTLASS "
          "with SM100 support and -arch=sm_100a/sm_100f/sm_103a/sm_103f); the part is in scope and "
          "UNJUDGED");
#else
      errored(
          "this binary was not compiled with SM120/SM121 tensor-core MMA support (need CUTLASS "
          ">= v4.5.0 and -arch=sm_120a/sm_120f/sm_121a); the part is in scope and UNJUDGED");
#endif
      return;
#endif
    case Precision::BF16: {
      // 128x128x32 / 64x64x32 / 16x8x16 at the default three stages: ~48 KB of
      // shared memory, comfortably inside the consumer budget (see the
      // runDense2x comment for why the library default is not usable here).
      using Bf16Gemm = cutlass::gemm::device::Gemm<
          cutlass::bfloat16_t, cutlass::layout::RowMajor,
          cutlass::bfloat16_t, cutlass::layout::ColumnMajor,
          float, cutlass::layout::RowMajor, float,
          cutlass::arch::OpClassTensorOp, cutlass::arch::Sm80,
          cutlass::gemm::GemmShape<128, 128, 32>, cutlass::gemm::GemmShape<64, 64, 32>,
          cutlass::gemm::GemmShape<16, 8, 16>>;
      runDense2x<Bf16Gemm>(windowSecondsForThisDevice, props.multiProcessorCount, out);
      return;
    }
    case Precision::TF32: {
      // The tf32 cell feeds the tensor cores tf32 OPERANDS directly (stored in
      // 32-bit containers): passing float leaves the element type f32 all the
      // way down to the instruction, for which no mma.sync exists. Integer
      // operands are exact in tf32's 10-bit mantissa, so the exact-match
      // property is unchanged, and the claim — the tf32 instruction path
      // computes correct numbers — is precisely what storing tf32 asserts.
      // 16x8x8 is the tf32 mma; 128x128x16 at three stages is ~49 KB.
      using Tf32Gemm = cutlass::gemm::device::Gemm<
          cutlass::tfloat32_t, cutlass::layout::RowMajor,
          cutlass::tfloat32_t, cutlass::layout::ColumnMajor,
          float, cutlass::layout::RowMajor, float,
          cutlass::arch::OpClassTensorOp, cutlass::arch::Sm80,
          cutlass::gemm::GemmShape<128, 128, 16>, cutlass::gemm::GemmShape<64, 64, 16>,
          cutlass::gemm::GemmShape<16, 8, 8>>;
      runDense2x<Tf32Gemm>(windowSecondsForThisDevice, props.multiProcessorCount, out);
      return;
    }
    case Precision::FP64: {
      // SIMT double takes the generic SIMT configuration (128x128x8, two
      // stages, ~32 KB): the CUDA cores are the native double path on every
      // part this image can land on, and the SIMT defaults are element-size
      // aware in a way the tensor-op ones are not.
      using Fp64Gemm = cutlass::gemm::device::Gemm<
          double, cutlass::layout::RowMajor, double, cutlass::layout::ColumnMajor,
          double, cutlass::layout::RowMajor, double,
          cutlass::arch::OpClassSimt, cutlass::arch::Sm80>;
      runDense2x<Fp64Gemm>(windowSecondsForThisDevice, props.multiProcessorCount, out);
      return;
    }
    case Precision::Unknown:
      break;  // unreachable: refused before any device was touched
  }
  errored("unreachable precision dispatch — this is a bug in the runner, not the part");
}

devices::DeviceReport toDeviceReport(const DeviceResult &r) {
  devices::DeviceReport rep;
  rep.index = r.index;
  rep.busId = r.busId;
  rep.name = r.name;
  rep.computeCap = r.computeCap;
  rep.identityRead = r.identityRead;
  rep.values = r.values;
  return rep;
}

// wholeRunError/wholeRunSkip are for the two decisions made BEFORE any device
// exists to attribute them to: how many devices are visible and whether the
// plan allows the run to proceed. fail()/errored()/skip() record into
// gCurrent, which is null at this point in main(), so these print the marker
// directly instead.
int wholeRunError(const std::string &why) {
  std::printf("GEMM_SWEEP_ERROR: %s\n", burnin::devices::sanitizeValue(why).c_str());
  return kExitError;
}
int wholeRunFail(const std::string &why) {
  std::printf("GEMM_SWEEP_FAIL: %s\n", burnin::devices::sanitizeValue(why).c_str());
  return kExitFail;
}
int wholeRunSkip(const std::string &why) {
  std::printf("GEMM_SWEEP_SKIP: %s\n", burnin::devices::sanitizeValue(why).c_str());
  return kExitSkip;
}

}  // namespace

int main() {
  // Emitted first so every exit below — including the ones that never reach a
  // kernel — leaves the arch this image was built for on the record. gemm_shape
  // is printed after the devices ran: the timed problem is sized to each device.
  std::printf("built_cuda_arch=%s\n", kBuiltArch);

  // The precision is the execution's identity and needs no hardware to read,
  // so it is settled before anything is asked of any device. This is a
  // WHOLE-RUN refusal, never a per-device one: guessing a precision per device
  // could disagree between devices, and it would produce a measurement gated
  // by thresholds written for a different one everywhere.
  const char *rawEnv = std::getenv("BURNIN_VARIANT_PRECISION");
  const std::string raw = rawEnv == nullptr ? "" : rawEnv;
  if (raw.empty()) {
    return wholeRunError(
        "BURNIN_VARIANT_PRECISION is not set. gemm-sweep runs ONE precision per execution; give "
        "the profile entry variants with axes {precision: fp4|fp8|bf16|tf32|fp64}, one per cell. "
        "Guessing a precision here would produce a measurement gated by thresholds written for a "
        "different one");
  }
  const Precision p = burnin::parsePrecision(raw);
  if (p == Precision::Unknown) {
    // refuseMessage already carries its own "GEMM_SWEEP_ERROR: " marker — this
    // IS the whole-run marker, printed as-is rather than through wholeRunError
    // (which would add a second one).
    std::printf("%s\n", burnin::devices::sanitizeValue(burnin::refuseMessage(p, raw, 0)).c_str());
    return kExitError;
  }
  std::printf("gemm_precision=%s\n", burnin::devices::sanitizeValue(burnin::precisionName(p)).c_str());

  const long windowSecondsTotal = readWindowSeconds();
  std::printf("window_seconds=%ld\n", windowSecondsTotal);

  // ── how many devices, and how ────────────────────────────────────────────
  int visible = 0;
  const cudaError_t countErr = cudaGetDeviceCount(&visible);
  if (countErr != cudaSuccess && countErr != cudaErrorNoDevice) {
    char buf[512];
    std::snprintf(buf, sizeof(buf), "no usable CUDA device (cudaGetDeviceCount): %s",
                 cudaGetErrorString(countErr));
    return wholeRunError(buf);
  }
  if (countErr == cudaErrorNoDevice) visible = 0;

  const devices::Budget budget =
      devices::parseBudget(std::getenv("BURNIN_RESOURCE_LIMITS"), devices::nvidiaResources());
  const devices::Plan plan = devices::planIteration(visible, budget, devices::parseExpected(std::getenv(devices::kExpectedEnv)));
  if (plan.outcome == devices::Plan::Fail) return wholeRunFail(plan.message);
  if (plan.outcome == devices::Plan::Skip) return wholeRunSkip(plan.message);
  if (plan.outcome == devices::Plan::Error) return wholeRunError(plan.message);
  const int planCount = plan.count;

  const char *concEnv = std::getenv("BURNIN_DEVICE_CONCURRENCY");
  const devices::ConcurrencyChoice conc =
      devices::resolveConcurrency(concEnv, devices::Concurrency::Sequential);
  if (concEnv != nullptr && *concEnv != '\0' && !conc.recognised) {
    std::printf(
        "config_warnings=BURNIN_DEVICE_CONCURRENCY=\"%s\" is neither \"all\" nor \"sequential\"\n",
        burnin::devices::sanitizeValue(concEnv).c_str());
  }
  // windowSecondsTotal <= 0 keeps its single-device meaning — "run once,
  // untimed" — on EVERY device, rather than being divided/floored to a bogus
  // 1-second window: deviceWindowSeconds floors any input below 1 up to 1,
  // which would silently turn "no duration set" into "run repeatedly for up
  // to a second" instead of the one untimed correctness pass the unsegmented
  // path has always meant.
  const long windowS = windowSecondsTotal <= 0
                           ? 0
                           : devices::deviceWindowSeconds(windowSecondsTotal, planCount, conc.mode);
  std::printf("device_window_s=%ld\n", windowS);
  std::printf("device_concurrency=%s\n", burnin::devices::sanitizeValue(devices::concurrencyName(conc.mode)).c_str());

  // NVML for the load envelope (#544). Its absence costs the envelope and
  // nothing else: the GEMM verdict never depends on it.
  {
    std::string nvmlErr;
    gNvmlOk = gNvml.open(&nvmlErr) && gNvml.init != nullptr && gNvml.init() == nvmlrt::kSuccess;
    if (!gNvmlOk) std::fprintf(stderr, "gemm-sweep: no NVML (%s); clock/temp/power envelope omitted\n", nvmlErr.c_str());
  }

  // ── memory health around the window (#952) ──────────────────────────────
  // ECC, the row remapper, the PCIe link and the kernel log's Xid lines, read
  // immediately before the sweep and after it (mem_health.h). Without NVML
  // every NVML key is omitted; the kernel-log watch does not need it.
  std::vector<std::string> busIds(static_cast<std::size_t>(planCount));
  for (int i = 0; i < planCount; ++i) {
    char bus[32] = {0};
    if (cudaDeviceGetPCIBusId(bus, sizeof(bus), i) == cudaSuccess) busIds[static_cast<std::size_t>(i)] = bus;
  }
  burnin::memhealth::Window health(gNvmlOk ? &gNvml : nullptr, busIds);

  // ── run every device ─────────────────────────────────────────────────────
  std::vector<DeviceResult> results(planCount);
  if (conc.mode == devices::Concurrency::All) {
    std::vector<std::thread> threads;
    threads.reserve(static_cast<std::size_t>(planCount));
    for (int i = 0; i < planCount; ++i) {
      threads.emplace_back(processDevice, i, windowS, p, std::cref(raw), &results[static_cast<std::size_t>(i)]);
    }
    for (auto &t : threads) t.join();
  } else {
    for (int i = 0; i < planCount; ++i) {
      processDevice(i, windowS, p, raw, &results[static_cast<std::size_t>(i)]);
    }
  }
  health.end();
  const burnin::memhealth::Summary memSummary = health.summarize();

  // Device 0's identity, printed once AFTER every worker has joined — see
  // device_fold.h's design note on why identity keys keep the first device's
  // meaning, and clockprobe's runOneDevice for why this print happens here
  // rather than inside processDevice: under `all` concurrency processDevice
  // runs on a worker thread, and printf from several threads at once is not
  // something to rely on being safe merely because glibc happens to serialise
  // it.
  if (!results.empty() && results.front().identityRead) {
    const DeviceResult &d0 = results.front();
    std::printf("gpu_name=%s\n", burnin::devices::sanitizeValue(d0.name).c_str());
    std::printf("compute_cap=%s\n", burnin::devices::sanitizeValue(d0.computeCap).c_str());
    std::printf("pci_bus_id=%s\n", burnin::devices::sanitizeValue(d0.busId).c_str());
  }

  // ── fold and report ──────────────────────────────────────────────────────
  std::vector<devices::DeviceReport> reports;
  for (auto &r : results) {
    if (!r.ranGemm) continue;  // never reached measureWindow: gated out or errored first
    reports.push_back(toDeviceReport(r));
  }
  static const std::vector<devices::FoldRule> kDeviceFold = {
      {"nonfinite_count", devices::Fold::Sum},
      {"max_abs_error", devices::Fold::Max},
      {"max_relative_error", devices::Fold::Max},
      {"achieved_tflops", devices::Fold::Min},
      {"total_kernel_ms", devices::Fold::Sum},
      {"gemm_iterations", devices::Fold::Sum},
      // #657: sustained (wall) throughput and how much of the window the GEMM
      // occupied; the worst device describes the board.
      {"wall_tflops", devices::Fold::Min},
      {"kernel_duty_pct", devices::Fold::Min},
      {"samples_taken", devices::Fold::Sum},
      {"throttled_samples", devices::Fold::Sum},
      {"throttle_events", devices::Fold::Sum},
      {"power_cap_samples", devices::Fold::Sum},
      // #544: the state the part was in while the GEMM ran, worst device.
      {"sm_clock_mhz", devices::Fold::Min},
      {"gpu_temp_c", devices::Fold::Max},
      {"power_draw_w", devices::Fold::Max},
      {"enforced_power_limit_w", devices::Fold::Min},
  };
  // primaryKey is max_relative_error, not achieved_tflops: max_relative_error
  // is ALWAYS reported (achieved_tflops is omitted whenever total_kernel_ms is
  // zero) and is the registered, PRECISION-SPECIFIC Acceptance gate this kind
  // is built around — the "worst device" a verdict names should be the device
  // the actual gate turns on.
  const devices::Folded folded = devices::fold(reports, kDeviceFold, "max_relative_error");

  for (const char *key : {"nonfinite_count", "max_abs_error", "max_relative_error",
                          "achieved_tflops", "wall_tflops", "kernel_duty_pct", "total_kernel_ms",
                          "gemm_iterations", "samples_taken", "throttled_samples", "throttle_events",
                          "power_cap_samples", "sm_clock_mhz", "gpu_temp_c", "power_draw_w", "enforced_power_limit_w"}) {
    if (auto it = folded.values.find(key); it != folded.values.end()) {
      std::printf("%s=%.6g\n", key, it->second);
    }
  }
  // Throttle reasons latched on ANY device while the GEMM ran: a union, so a
  // reason on one card of eight is not hidden by the seven that were clean.
  {
    bool any = false;
    unsigned long long mask = 0;
    for (auto &r : results) {
      if (!r.ranGemm || !r.haveReasons) continue;
      any = true;
      mask |= r.reasonMask;
    }
    if (any) {
      std::printf("throttle_reasons_mask=%llu\n", mask);
      std::printf("throttle_reasons=%s\n", burnin::devices::sanitizeValue(loadenv::reasonLabels(mask)).c_str());
    }
  }
  // The timed problem's shape, device 0's. It is sized to each device, so a board
  // whose devices differ (or whose free memory differs) says so rather than
  // letting two throughput figures be compared as one measurement.
  {
    std::string first;
    bool differ = false;
    for (auto &r : results) {
      if (!r.ranGemm) continue;
      if (first.empty()) first = r.shape;
      else if (r.shape != first) differ = true;
    }
    if (!first.empty()) std::printf("gemm_shape=%s\n", burnin::devices::sanitizeValue(first).c_str());
    if (differ) std::printf("config_warnings=the timed GEMM shape differs between devices\n");
  }
  // Evidence: device 0's, exactly as the single-device engine always reported.
  for (auto &r : results) {
    if (!r.ranGemm) continue;
    std::printf("max_abs_ref=%g\n", r.maxAbsRef);
    break;
  }

  // gemmThroughputSpreadPct is achieved_tflops' spread across devices in one
  // window of the same GEMM at the same precision — an ABSOLUTE figure
  // (TFLOP/s), not a percentage of a per-part rating, so a heterogeneous
  // board reports n/a rather than a number that compares unlike parts.
  const std::vector<devices::SpreadSpec> spreads = {
      {"gemmThroughputSpreadPct", "achieved_tflops", /*absoluteFigure=*/true},
  };
  devices::printFold(stdout, reports, visible, windowS, conc.mode, folded, spreads,
                     /*underMig=*/false);
  if (reports.size() > 1) {
    std::fputs(devices::renderPerDeviceArtifact(reports).c_str(), stdout);
  }

  burnin::memhealth::print(stdout, memSummary);

  std::vector<int> codes;
  for (auto &r : results) codes.push_back(r.exitCode);
  // An uncorrected ECC error or a fatal Xid on a device under test during the
  // window is a measured fact about the hardware: it fails the node whatever
  // the GEMMs returned, and outranks an Error (mem_health.h, ecc_gate.h).
  const std::string memFail = burnin::memhealth::failReason(memSummary);
  if (!memFail.empty()) codes.push_back(kExitFail);
  // A device that declared the test inapplicable to ITSELF is set aside, not
  // allowed to turn a board whose other devices were measured into a Skip: the
  // measured devices are judged, and the set-aside ones are counted and named
  // (device_fold.h, combineDeviceOutcomes).
  const devices::Combined outcome = devices::combineDeviceOutcomes(codes);
  const int combined = outcome.code;
  if (combined != kExitSkip) {
    std::printf("devices_unjudged=%d\n", outcome.unjudged);
    for (const auto &r : results) {
      if (r.exitCode == kExitSkip) {
        std::fprintf(stderr, "# device %d is not judged by this run: %s\n", r.index, r.reason.c_str());
      }
    }
  }

  if (combined == kExitPass) {
    std::printf("GEMM_SWEEP_PASS\n");
    return kExitPass;
  }
  std::string reasons;
  for (auto &r : results) {
    if (r.exitCode == combined && !r.reason.empty()) {
      if (!reasons.empty()) reasons += "; ";
      reasons += "device " + std::to_string(r.index) + ": " + r.reason;
    }
  }
  if (combined == kExitFail && !memFail.empty()) reasons += (reasons.empty() ? "" : "; ") + memFail;
  if (reasons.empty()) reasons = "no device could be measured";
  const char *marker = combined == kExitFail   ? "GEMM_SWEEP_FAIL"
                      : combined == kExitSkip ? "GEMM_SWEEP_SKIP"
                                              : "GEMM_SWEEP_ERROR";
  std::printf("%s: %s\n", marker, burnin::devices::sanitizeValue(reasons).c_str());
  return combined;
}
