// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package runners

import (
	"time"

	"github.com/baldwinSPC/glimmer-burnin/pkg/runner"
)

// A HOST STAND-IN FOR THE CUTLASS NAMES THE GEMM RUNNERS USE (hostharness_test.go).
//
// compute-smoke, compute-smoke-sm10x and gemm-sweep build their GEMMs from
// CUTLASS and CuTe, which the image build fetches and this repository does not
// carry. Their entry logic — the device plan, the three arch gates, the NVML
// window, the measurement loop, the yardstick and the verdict — is the code
// under test, and it only NAMES CUTLASS: it instantiates a GEMM type, fills its
// operands, runs it, and compares the output with a host reference.
//
// This stand-in is this project's own minimal declaration of those names,
// written from how the runners call them; no CUTLASS source is copied. It
// answers as a library over a device that never computes:
//
//   - a GEMM's run() launches nothing (it answers the stand-in runtime's
//     driver gate, so a missing driver still fails there), and its output
//     buffer is never written;
//   - TensorFillRandomUniform fills nothing, and the block-scaled host
//     reference (Gemm3x) computes nothing.
//
// So every reference the runners build from these operands is all zeros, and a
// runner that reaches its comparison has no yardstick: that is an Error by the
// runners' own rule (precision.h's judgeWindow, compute-smoke's run()), never a
// Pass. Nothing here can manufacture a measurement.

var cutlassStandInHeaders = func() map[string]string {
	files := map[string]string{"cutlass_standin.h": cutlassStandInSource}
	for _, h := range []string{
		"cutlass/cutlass.h", "cute/tensor.hpp", "cutlass/gemm/dispatch_policy.hpp",
		"cutlass/gemm/collective/collective_builder.hpp", "cutlass/epilogue/collective/collective_builder.hpp",
		"cutlass/gemm/device/gemm_universal_adapter.h", "cutlass/gemm/kernel/gemm_universal.hpp",
		"cutlass/detail/sm100_blockscaled_layout.hpp", "cutlass/gemm/device/gemm.h", "cutlass/util/host_tensor.h",
		"cutlass/util/packed_stride.hpp", "cutlass/util/device_memory.h",
		"cutlass/util/reference/host/tensor_fill.h", "cutlass/util/reference/host/gett.hpp",
	} {
		files[h] = "#pragma once\n#include \"cutlass_standin.h\"\n"
	}
	return files
}()

// cutlassShimExtra names the two runtime errors the GEMM runners translate that
// the base stand-in runtime does not define.
const cutlassShimExtra = `#pragma once
const cudaError_t cudaErrorInvalidDeviceFunction = 98;
const cudaError_t cudaErrorAssert = 710;
`

const cutlassStandInSource = `// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.
// A host stand-in for the CUTLASS and CuTe names the GEMM runners use
// (runners/hostharness_cutlass_test.go). No kernel runs and no reference is
// computed: every result built on it has no yardstick.
#pragma once
#include <cuda_runtime.h>
#include <cstdint>
#include <cstring>
#include <initializer_list>
#include <vector>

#define CUTLASS_ARCH_MMA_SM100_SUPPORTED 1
#define CUTLASS_ARCH_MMA_SM120_SUPPORTED 1
#define CUTLASS_ARCH_MMA_SM121_SUPPORTED 1

namespace cute {
template <int N> struct Int { static constexpr int value = N; };
using _1 = Int<1>;
using _128 = Int<128>;
using _256 = Int<256>;
template <class... T> struct Shape {};
struct RtShape { std::vector<long> dims; };
template <class... T> RtShape make_shape(T... d) { return RtShape{{static_cast<long>(d)...}}; }
struct Stride { long s[3] = {0, 0, 0}; };
struct Layout { long n = 0; };
inline Layout make_layout(const RtShape &s, const Stride &) {
  long n = 1;
  for (long d : s.dims) n *= d;
  return Layout{n};
}
inline long size(const Layout &l) { return l.n; }
inline Layout filter_zeros(const Layout &l) { return l; }
template <class T, class P> P *recast_ptr(P *p) { return p; }
template <class P> struct Tensor { P *p; Layout l; };
template <class P> Tensor<P> make_tensor(P *p, const Layout &l) { return Tensor<P>{p, l}; }
} // namespace cute

namespace cutlass {
enum class Status { kSuccess, kErrorInternal };

// Narrow element types: storage only, read back through float.
struct bfloat16_t {
  uint16_t bits = 0;
  bfloat16_t() = default;
  explicit bfloat16_t(float f) { uint32_t u; std::memcpy(&u, &f, 4); bits = static_cast<uint16_t>(u >> 16); }
  explicit operator float() const { uint32_t u = static_cast<uint32_t>(bits) << 16; float f; std::memcpy(&f, &u, 4); return f; }
};
struct tfloat32_t {
  float v = 0.f;
  tfloat32_t() = default;
  explicit tfloat32_t(float f) : v(f) {}
  explicit operator float() const { return v; }
};
struct float_e4m3_t {
  uint8_t bits = 0;
  explicit operator float() const { return bits == 0 ? 0.f : 1.f; }
};
struct float_ue4m3_t {
  uint8_t bits = 0;
  explicit operator float() const { return bits == 0 ? 0.f : 1.f; }
};
struct float_e2m1_t {
  uint8_t bits = 0;
  explicit operator float() const { return bits == 0 ? 0.f : 1.f; }
};
template <class T> struct nv_float4_t {
  using DataType = T;
  using ScaleFactorType = float_ue4m3_t;
};
template <class T> struct sizeof_bits { static constexpr int value = static_cast<int>(sizeof(T) * 8); };

namespace arch {
struct Sm80 {};
struct Sm100 {};
struct Sm120 {};
struct OpClassTensorOp {};
struct OpClassSimt {};
struct OpClassBlockScaledTensorOp {};
} // namespace arch

struct Coord { long rows = 0, cols = 0; };
inline Coord make_Coord(long n) { return Coord{n, 1}; }
struct MatrixCoord { long r, c; MatrixCoord(long a, long b) : r(a), c(b) {} };

namespace layout {
struct RowMajor {
  long ld = 0;
  static RowMajor packed(const MatrixCoord &e) { return RowMajor{e.c}; }
  static long index(const Coord &c, long i, long j) { return i * c.cols + j; }
};
struct ColumnMajor {
  long ld = 0;
  static ColumnMajor packed(const MatrixCoord &e) { return ColumnMajor{e.r}; }
  static long index(const Coord &c, long i, long j) { return j * c.rows + i; }
};
struct PackedVectorLayout {
  static long index(const Coord &, long i, long) { return i; }
};
} // namespace layout

template <class T, class L> struct TensorRef {
  T *p = nullptr;
  L layout{};
  TensorRef() = default;
  TensorRef(T *ptr, L l) : p(ptr), layout(l) {}
};

struct HostIndex { long i, j; };

// HostTensor keeps a host copy and a stand-in device copy, as CUTLASS's does.
template <class T, class L> class HostTensor {
 public:
  explicit HostTensor(Coord c) : c_(c), host_(static_cast<size_t>(c.rows * c.cols)) {
    if (cudaMalloc(reinterpret_cast<void **>(&dev_), host_.size() * sizeof(T)) != cudaSuccess) dev_ = nullptr;
  }
  HostTensor(const HostTensor &) = delete;
  HostTensor &operator=(const HostTensor &) = delete;
  ~HostTensor() { if (dev_ != nullptr) cudaFree(dev_); }
  struct Ref {
    HostTensor *t;
    T &at(HostIndex x) { return t->host_[static_cast<size_t>(L::index(t->c_, x.i, x.j))]; }
  };
  struct View { HostTensor *t; };
  Ref host_ref() { return Ref{this}; }
  View host_view() { return View{this}; }
  T *host_data() { return host_.data(); }
  T *device_data() { return dev_; }
  TensorRef<T, L> device_ref() { return TensorRef<T, L>(dev_, L{}); }
  void sync_device() {
    if (dev_ != nullptr) cudaMemcpy(dev_, host_.data(), host_.size() * sizeof(T), cudaMemcpyHostToDevice);
  }
  void sync_host() {
    if (dev_ != nullptr) cudaMemcpy(host_.data(), dev_, host_.size() * sizeof(T), cudaMemcpyDeviceToHost);
  }

 private:
  Coord c_;
  std::vector<T> host_;
  T *dev_ = nullptr;
};

template <class S> S make_cute_packed_stride(S s, std::initializer_list<long>) { return s; }

namespace device_memory {
template <class T> class allocation {
 public:
  allocation() = default;
  explicit allocation(size_t n) { reset(n); }
  allocation(const allocation &) = delete;
  allocation &operator=(const allocation &) = delete;
  ~allocation() { if (p_ != nullptr) cudaFree(p_); }
  void reset(size_t n) {
    if (p_ != nullptr) cudaFree(p_);
    p_ = nullptr;
    if (n > 0 && cudaMalloc(reinterpret_cast<void **>(&p_), n * sizeof(T)) != cudaSuccess) p_ = nullptr;
  }
  T *get() const { return p_; }

 private:
  T *p_ = nullptr;
};
} // namespace device_memory

// Every launch: nothing runs; the runtime's driver gate still answers.
inline Status standInLaunch() { return cudashim::gate() == cudaSuccess ? Status::kSuccess : Status::kErrorInternal; }

namespace gemm {
enum class GemmUniversalMode { kGemm };
struct KernelTmaWarpSpecializedPingpong {};
struct GemmCoord {
  long m, n, k;
  GemmCoord(long a, long b, long c) : m(a), n(b), k(c) {}
  Coord mk() const { return Coord{m, k}; }
  Coord kn() const { return Coord{k, n}; }
};
template <int M, int N, int K> struct GemmShape {};

namespace collective {
struct KernelScheduleAuto {};
template <int Carveout> struct StageCountAutoCarveout {};
template <class Arch, class Op, class EA, class LA, int AlignA, class EB, class LB, int AlignB, class EAcc, class Tile,
          class Cluster, class Stages, class Schedule>
struct CollectiveBuilder {
  struct CollectiveOp {
    using LayoutSFA = cute::Layout;
    using LayoutSFB = cute::Layout;
    struct Sm1xxBlkScaledConfig {
      static cute::Layout tile_atom_to_shape_SFA(const cute::RtShape &s) { return cute::Layout{s.dims[0] * s.dims[2] / 16}; }
      static cute::Layout tile_atom_to_shape_SFB(const cute::RtShape &s) { return cute::Layout{s.dims[1] * s.dims[2] / 16}; }
    };
  };
};
} // namespace collective

namespace kernel {
template <class Problem, class Mainloop, class Epilogue, class Sched> struct GemmUniversal {
  using StrideA = cute::Stride;
  using StrideB = cute::Stride;
  using StrideC = cute::Stride;
  using StrideD = cute::Stride;
  using CollectiveMainloop = Mainloop;
};
} // namespace kernel

namespace device {
// The 3.x adapter.
template <class Kernel> class GemmUniversalAdapter {
 public:
  using GemmKernel = Kernel;
  struct Arguments {
    GemmUniversalMode mode;
    struct { long m, n, k, l; } problem;
    struct {
      const void *a; cute::Stride sa; const void *b; cute::Stride sb;
      const void *sfa; cute::Layout lsfa; const void *sfb; cute::Layout lsfb;
    } mainloop;
    struct {
      struct { float alpha, beta; } thread;
      const void *c; cute::Stride sc; void *d; cute::Stride sd;
    } epilogue;
  };
  static size_t get_workspace_size(const Arguments &) { return 0; }
  static Status can_implement(const Arguments &) { return Status::kSuccess; }
  Status initialize(const Arguments &, void *, cudaStream_t = nullptr) { return standInLaunch(); }
  Status run(cudaStream_t = nullptr) { return standInLaunch(); }
  Status operator()(cudaStream_t = nullptr) { return standInLaunch(); }
};

// The 2.x device-wide GEMM.
template <class EA, class LA, class EB, class LB, class EC, class LC, class EAcc, class Op = arch::OpClassSimt,
          class Arch = arch::Sm80, class TB = void, class W = void, class I = void>
class Gemm {
 public:
  using ElementA = EA;
  using ElementC = EC;
  using ElementAccumulator = EAcc;
  using LayoutA = LA;
  using LayoutB = LB;
  using LayoutC = LC;
  struct EpilogueParams { EAcc alpha, beta; };
  struct Arguments {
    Arguments(GemmCoord, TensorRef<EA, LA>, TensorRef<EB, LB>, TensorRef<EC, LC>, TensorRef<EC, LC>, EpilogueParams) {}
  };
  static size_t get_workspace_size(const Arguments &) { return 0; }
  static Status can_implement(const Arguments &) { return Status::kSuccess; }
  Status initialize(const Arguments &, void *, cudaStream_t = nullptr) { return standInLaunch(); }
  Status run(cudaStream_t = nullptr) { return standInLaunch(); }
  Status operator()(cudaStream_t = nullptr) { return standInLaunch(); }
};
} // namespace device
} // namespace gemm

namespace epilogue {
namespace collective {
struct EpilogueTileAuto {};
struct EpilogueScheduleAuto {};
template <class Arch, class Op, class Tile, class Cluster, class EpiTile, class EAcc, class ECompute, class EC, class LC,
          int AlignC, class ED, class LD, int AlignD, class Schedule>
struct CollectiveBuilder {
  struct CollectiveOp {
    struct SharedStorage { char unused[64]; };
  };
};
} // namespace collective
} // namespace epilogue

namespace reference {
namespace host {
// Fills nothing: the stand-in generates no operands.
template <class View> void TensorFillRandomUniform(View, uint64_t, double, double, int) {}
template <class Acc, class TA, class TSFA, class TB, class TSFB> struct GettBlockScalingMainloopParams {
  TA a; TSFA sfa; TB b; TSFB sfb;
};
template <class A, class B, class C, class TC, class TD> struct GettBlockScalingEpilogueParams {
  float alpha, beta; TC c; TD d;
};
// Computes nothing: the stand-in has no host reference.
template <class M, class E> void Gemm3x(M &, E &) {}
} // namespace host
} // namespace reference
} // namespace cutlass
`

// gemmHostCases are the faults every CUTLASS GEMM runner answers on the host
// harness. marker is its marker stem (FP4_GEMM, GEMM_SWEEP); a run that gets
// as far as its comparison ends in Error (no yardstick, see above), so every
// fault is shown to land on the path it names rather than on that one.
func gemmHostCases(marker string) []hostCase {
	errorMarker := `^` + marker + `_ERROR: `
	someFault := `^` + marker + `_(ERROR|FAIL): `
	return []hostCase{
		{
			id: caseNoDevice, name: "no device with a GPU allocated",
			env:  map[string]string{"FAKE_NVML_BUSES": ""},
			want: onlyError, marker: errorMarker,
		},
		{
			id: caseNoDevice, name: "no device and none allocated",
			env:  map[string]string{"FAKE_NVML_BUSES": "", "BURNIN_RESOURCE_LIMITS": unsetEnv},
			want: []runner.Verdict{runner.VerdictSkip}, marker: `^` + marker + `_SKIP: `,
		},
		{
			id: caseFewerDevices, name: "two GPUs allocated, one visible",
			env:  map[string]string{"BURNIN_RESOURCE_LIMITS": "nvidia.com/gpu=2"},
			want: errorOrFail, marker: someFault,
		},
		{
			id: caseToolNotFound, name: "no CUDA driver library on the node",
			env:  map[string]string{"CUDASHIM_DRIVER": "missing"},
			want: onlyError, marker: errorMarker + `.*cudaGetDeviceCount`,
		},
		{
			id: caseSIGTERM, name: "SIGTERM while the GEMM is in flight",
			env:    map[string]string{"CUDASHIM_HANG": "1", "BURNIN_DURATION_SECONDS": "30"},
			during: sigtermAfter(1500 * time.Millisecond),
			want:   onlyError,
		},
		{
			id: caseTimeout, name: "a GEMM that never completes",
			env:      map[string]string{"CUDASHIM_HANG": "1", "BURNIN_DURATION_SECONDS": "2"},
			deadline: 8 * time.Second,
			want:     onlyError,
		},
		{
			id: caseTruncatedOutput, name: "the device answers the warmup, then faults before the result is read back",
			env:  map[string]string{"CUDASHIM_FAULT": "illegal-address", "CUDASHIM_FAULT_AFTER": "2"},
			want: onlyError, marker: errorMarker + `.*illegal memory access`,
		},
		{
			id: caseFaultMidWindow, name: "an uncorrectable ECC error surfaces at the first synchronise",
			env:  map[string]string{"CUDASHIM_FAULT": "ecc"},
			want: onlyError, marker: errorMarker + `.*uncorrectable ECC`,
		},
		{
			id: caseFaultMidWindow, name: "the uncorrected ECC count rises across the run",
			env:  map[string]string{"FAKE_NVML_UNCORRECTED_STEP": "1"},
			want: []runner.Verdict{runner.VerdictFail}, marker: `^` + marker + `_FAIL: .*uncorrected ECC`,
			positive: []string{"ecc_uncorrected", "ecc_errors"},
		},
		{
			id: caseCounterUnreadable, name: "the ECC, row-remap and link counters answer with an error",
			env:  map[string]string{"FAKE_NVML_COUNTERS": "unknown"},
			want: onlyError, absent: memHealthKeys,
		},
		{
			id: caseCounterUnreadable, name: "the device fell off the bus for every counter read",
			env:  map[string]string{"FAKE_NVML_COUNTERS": "lost"},
			want: onlyError, absent: memHealthKeys,
		},
		{
			id: caseCounterUnreadable, name: "the ECC mode cannot be read",
			env:  map[string]string{"FAKE_NVML_ECC": "unknown"},
			want: onlyError, absent: eccKeys,
		},
		{
			id: caseTelemetryMissing, name: "no libnvidia-ml on the node",
			noNVML: true,
			want:   onlyError, absent: memHealthKeys,
		},
		{
			id: caseTelemetryMissing, name: "the driver refuses nvmlInit",
			env:  map[string]string{"FAKE_NVML_INIT": "driver-not-loaded"},
			want: onlyError, absent: memHealthKeys,
		},
	}
}

// archHostCases are the arch gates of an FP4 smoke runner: a part outside
// NVFP4's scope Skips with the marker; a part the kernel family does not cover,
// or an image built for another arch, is an Error — never a Skip, never run.
func archHostCases(outOfFamilyCC, mismatchCC string) []hostCase {
	return []hostCase{
		{
			id: caseNoDevice, name: "the only device is outside NVFP4's scope (CC 9.0)",
			env:  map[string]string{"CUDASHIM_CC": "9.0"},
			want: []runner.Verdict{runner.VerdictSkip}, marker: `^FP4_GEMM_SKIP: `,
		},
		{
			id: caseUnusableRequest, name: "the part needs the other FP4 kernel family (CC " + outOfFamilyCC + ")",
			env:  map[string]string{"CUDASHIM_CC": outOfFamilyCC},
			want: onlyError, marker: `^FP4_GEMM_ERROR: `,
		},
		{
			id: caseUnusableRequest, name: "the image was built for another arch (CC " + mismatchCC + ")",
			env:  map[string]string{"CUDASHIM_CC": mismatchCC},
			want: onlyError, marker: `^FP4_GEMM_ERROR: `,
		},
	}
}
