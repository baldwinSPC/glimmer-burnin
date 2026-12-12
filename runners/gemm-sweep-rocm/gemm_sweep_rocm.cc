// gemm_sweep_rocm.cc — the AMD runner image for the "gemm-sweep" TestKind:
// one GEMM, one precision per execution, selected per node via
// spec.runner.imagesByVendor ({vendor: amd}).
//
// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.
//
// This file is original work licensed under Apache-2.0. It links only the ROCm
// HIP runtime (MIT) and issues the compiler's own AMDGPU matrix builtins
// directly — no rocBLAS, no hipBLASLt, no rocWMMA. A library would pick its own
// kernel per part and could fall back to a path that is not the one this cell
// claims to measure; and rocWMMA refuses to compile for gfx1151 at all (see
// compute-smoke-rocm/wmma_tile.h).
//
// It is a port of runners/gemm-sweep/gemm_sweep.cu and keeps that runner's
// contract exactly: the same precision axis (precision.h, shared byte for
// byte), the same problem (1024 x 1024 x 1024, integer operands in [-2, 2], a
// double-precision host reference every iteration is checked against), the
// same window, the same verdict function, the same multi-device fold, and the
// same stdout vocabulary — so a mixed fleet's cells land on the same canonical
// metric names whichever vendor ran them.
//
// WHICH SILICON EACH CELL EXERCISES
//
//   bf16  gfx11 (RDNA3/3.5): v_wmma_f32_16x16x16_bf16, wave32
//         gfx90a/gfx94x/gfx950 (CDNA2+): v_mfma_f32_16x16x16bf16_1k, wave64
//   fp8   gfx94x/gfx950 (CDNA3+): v_mfma_f32_16x16x32_fp8_fp8. Operands are
//         converted to fp8 ON THE DEVICE with v_cvt_pk_fp8_f32, so each part
//         uses its own encoding (FNUZ e4m3 on gfx942, OCP e4m3 on gfx950) and
//         the host never has to know which.
//   tf32  gfx94x (CDNA3): v_mfma_f32_16x16x8_xf32. The closest AMD has to
//         tf32: a reduced-mantissa fp32 matrix path. gfx950 removed it.
//   fp64  the vector ALUs, every target — SIMT, as the NVIDIA cell is. On CDNA
//         that is NOT the FP64 MFMA path; see the README.
//   fp4   no kernel. gfx950's MX-scaled fp4 MFMA is a capability the part has
//         and this image does not implement, so it is an Error, never a Skip.
//
// gfx_precision.h holds the per-target table and decides Run / Skip / Error
// before anything is launched, in the order its header documents.
//
// OUTPUT CONTRACT
//   metrics as key=value lines, then one of
//     GEMM_SWEEP_PASS           exit 0   measured, and the answer is right
//     GEMM_SWEEP_FAIL:  <why>   exit 1   we MEASURED the part and it fell short
//     GEMM_SWEEP_SKIP:  <why>   exit 2   this hardware has no path for the cell
//     GEMM_SWEEP_ERROR: <why>   exit 3   we could not measure; UNJUDGED

#include <hip/hip_runtime.h>

#include <algorithm>
#include <atomic>
#include <cctype>
#include <chrono>
#include <cmath>
#include <cstdint>
#include <cstdio>
#include <cstdlib>
#include <cstring>
#include <filesystem>
#include <fstream>
#include <functional>
#include <map>
#include <optional>
#include <sstream>
#include <string>
#include <thread>
#include <vector>

#include "amd_ras.h"
#include "device_fold.h"
#include "gfx_offload.h"
#include "gfx_precision.h"
#include "load_envelope.h"
#include "precision.h"
#include "tile_layout.h"

namespace {

namespace devices = burnin::devices;
namespace gfxprec = burnin::gfxprec;
namespace tl = burnin::tile;

using burnin::kExitError;
using burnin::kExitFail;
using burnin::kExitPass;
using burnin::kExitSkip;
using burnin::Precision;

// One shape for every precision and both vendors, echoed as gemm_shape=.
constexpr int kM = 1024, kN = 1024, kK = 1024;

// Integer operands in [-2, 2]: exact in fp8, bf16, xf32 and fp64, every product
// and partial sum exact in the fp32/fp64 accumulator, so a healthy part matches
// the double host reference EXACTLY in any accumulation order. Same bound and
// same reasoning as gemm_sweep.cu's kDenseTolerance.
constexpr double kTolerance = 1e-6;

// ── device code ──────────────────────────────────────────────────────────────
//
// Each kernel's body exists only for the targets whose instruction it issues;
// for every other offload target it compiles to nothing. gfx_precision.h never
// chooses a kernel for a part it cannot run on, and the `ran` flag below turns
// a gate bug into an Error rather than an all-zeros FAIL: a kernel whose body
// was compiled out never sets it.
#if defined(__gfx1100__) || defined(__gfx1101__) || defined(__gfx1102__) || defined(__gfx1103__) || \
    defined(__gfx1150__) || defined(__gfx1151__) || defined(__gfx1152__) || defined(__gfx1153__)
#define BURNIN_HAVE_WMMA_GFX11 1
#endif
#if defined(__gfx90a__) || defined(__gfx940__) || defined(__gfx941__) || defined(__gfx942__) || \
    defined(__gfx950__)
#define BURNIN_HAVE_MFMA_BF16_1K 1
#endif
#if defined(__gfx940__) || defined(__gfx941__) || defined(__gfx942__) || defined(__gfx950__)
#define BURNIN_HAVE_MFMA_FP8 1
#endif
#if defined(__gfx940__) || defined(__gfx941__) || defined(__gfx942__)
#define BURNIN_HAVE_MFMA_XF32 1
#endif

typedef float v2f __attribute__((ext_vector_type(2)));
typedef float v4f __attribute__((ext_vector_type(4)));
typedef float v8f __attribute__((ext_vector_type(8)));
typedef short v4s __attribute__((ext_vector_type(4)));
typedef short v16s __attribute__((ext_vector_type(16)));

__device__ inline void markRan(int *ran) {
	if (threadIdx.x == 0 && threadIdx.y == 0 && blockIdx.x == 0 && blockIdx.y == 0) *ran = 1;
}

// One wave32 per 16x16 output tile; grid (N/16, M/16).
__global__ void bf16WmmaKernel(const float *a, const float *bt, float *d, int n, int k, int *ran) {
#if defined(BURNIN_HAVE_WMMA_GFX11)
	const int lane = static_cast<int>(threadIdx.x);
	const int tc = static_cast<int>(blockIdx.x), tr = static_cast<int>(blockIdx.y);
	v8f acc = {0, 0, 0, 0, 0, 0, 0, 0};
	for (int k0 = 0; k0 < k; k0 += tl::kWmmaK) {
		v16s af, bf;
		for (int e = 0; e < tl::kWmmaFragElems; e++) {
			af[e] = static_cast<short>(tl::bf16Bits(a[tl::wmmaA(tr, k0, lane, e, k)]));
			bf[e] = static_cast<short>(tl::bf16Bits(bt[tl::wmmaB(tc, k0, lane, e, k)]));
		}
		acc = __builtin_amdgcn_wmma_f32_16x16x16_bf16_w32(af, bf, acc);
	}
	for (int e = 0; e < tl::kWmmaAccElems; e++) d[tl::wmmaD(tr, tc, lane, e, n)] = acc[e];
	markRan(ran);
#else
	(void)a, (void)bt, (void)d, (void)n, (void)k, (void)ran;
#endif
}

// One wave64 per 16x16 output tile; grid (N/16, M/16).
__global__ void bf16MfmaKernel(const float *a, const float *bt, float *d, int n, int k, int *ran) {
#if defined(BURNIN_HAVE_MFMA_BF16_1K)
	constexpr int E = tl::kMfmaBf16PerLane;
	const int lane = static_cast<int>(threadIdx.x);
	const int tc = static_cast<int>(blockIdx.x), tr = static_cast<int>(blockIdx.y);
	v4f acc = {0, 0, 0, 0};
	for (int k0 = 0; k0 < k; k0 += tl::mfmaK(E)) {
		v4s af, bf;
		for (int e = 0; e < E; e++) {
			af[e] = static_cast<short>(tl::bf16Bits(a[tl::mfmaA(tr, k0, lane, e, E, k)]));
			bf[e] = static_cast<short>(tl::bf16Bits(bt[tl::mfmaB(tc, k0, lane, e, E, k)]));
		}
		acc = __builtin_amdgcn_mfma_f32_16x16x16bf16_1k(af, bf, acc, 0, 0, 0);
	}
	for (int i = 0; i < tl::kMfmaAccElems; i++) d[tl::mfmaD(tr, tc, lane, i, n)] = acc[i];
	markRan(ran);
#else
	(void)a, (void)bt, (void)d, (void)n, (void)k, (void)ran;
#endif
}

#if defined(BURNIN_HAVE_MFMA_FP8)
// packFp8 converts eight floats to eight fp8 bytes in the part's own encoding.
// The byte order inside the word is the instruction's business; A and B are
// packed by the same function, so any order permutes K identically on both
// sides and the dot product is unchanged.
__device__ inline long packFp8(const float *v) {
	int lo = __builtin_amdgcn_cvt_pk_fp8_f32(v[0], v[1], 0, false);
	lo = __builtin_amdgcn_cvt_pk_fp8_f32(v[2], v[3], lo, true);
	int hi = __builtin_amdgcn_cvt_pk_fp8_f32(v[4], v[5], 0, false);
	hi = __builtin_amdgcn_cvt_pk_fp8_f32(v[6], v[7], hi, true);
	return static_cast<long>((static_cast<unsigned long>(static_cast<unsigned int>(hi)) << 32) |
	                         static_cast<unsigned long>(static_cast<unsigned int>(lo)));
}
#endif

__global__ void fp8MfmaKernel(const float *a, const float *bt, float *d, int n, int k, int *ran) {
#if defined(BURNIN_HAVE_MFMA_FP8)
	constexpr int E = tl::kMfmaFp8PerLane;
	const int lane = static_cast<int>(threadIdx.x);
	const int tc = static_cast<int>(blockIdx.x), tr = static_cast<int>(blockIdx.y);
	v4f acc = {0, 0, 0, 0};
	for (int k0 = 0; k0 < k; k0 += tl::mfmaK(E)) {
		float av[E], bv[E];
		for (int e = 0; e < E; e++) {
			av[e] = a[tl::mfmaA(tr, k0, lane, e, E, k)];
			bv[e] = bt[tl::mfmaB(tc, k0, lane, e, E, k)];
		}
		acc = __builtin_amdgcn_mfma_f32_16x16x32_fp8_fp8(packFp8(av), packFp8(bv), acc, 0, 0, 0);
	}
	for (int i = 0; i < tl::kMfmaAccElems; i++) d[tl::mfmaD(tr, tc, lane, i, n)] = acc[i];
	markRan(ran);
#else
	(void)a, (void)bt, (void)d, (void)n, (void)k, (void)ran;
#endif
}

__global__ void xf32MfmaKernel(const float *a, const float *bt, float *d, int n, int k, int *ran) {
#if defined(BURNIN_HAVE_MFMA_XF32)
	constexpr int E = tl::kMfmaXf32PerLane;
	const int lane = static_cast<int>(threadIdx.x);
	const int tc = static_cast<int>(blockIdx.x), tr = static_cast<int>(blockIdx.y);
	v4f acc = {0, 0, 0, 0};
	for (int k0 = 0; k0 < k; k0 += tl::mfmaK(E)) {
		v2f af, bf;
		for (int e = 0; e < E; e++) {
			af[e] = a[tl::mfmaA(tr, k0, lane, e, E, k)];
			bf[e] = bt[tl::mfmaB(tc, k0, lane, e, E, k)];
		}
		acc = __builtin_amdgcn_mfma_f32_16x16x8_xf32(af, bf, acc, 0, 0, 0);
	}
	for (int i = 0; i < tl::kMfmaAccElems; i++) d[tl::mfmaD(tr, tc, lane, i, n)] = acc[i];
	markRan(ran);
#else
	(void)a, (void)bt, (void)d, (void)n, (void)k, (void)ran;
#endif
}

// fp64: a 16x16 thread block per 16x16 output tile, through LDS. Plain vector
// FMAs on every target, so no guard.
__global__ void fp64SimtKernel(const double *a, const double *bt, double *d, int n, int k, int *ran) {
	__shared__ double as[tl::kTile][tl::kTile];
	__shared__ double bs[tl::kTile][tl::kTile];
	const int tx = static_cast<int>(threadIdx.x), ty = static_cast<int>(threadIdx.y);
	const int row = static_cast<int>(blockIdx.y) * tl::kTile + ty;
	const int colBase = static_cast<int>(blockIdx.x) * tl::kTile;
	double acc = 0.0;
	for (int k0 = 0; k0 < k; k0 += tl::kTile) {
		as[ty][tx] = a[static_cast<long>(row) * k + k0 + tx];
		bs[ty][tx] = bt[static_cast<long>(colBase + ty) * k + k0 + tx];  // bs[col][k]
		__syncthreads();
		for (int kk = 0; kk < tl::kTile; kk++) acc += as[ty][kk] * bs[tx][kk];
		__syncthreads();
	}
	d[static_cast<long>(row) * n + colBase + tx] = acc;
	markRan(ran);
}

// ── per-device bookkeeping ──────────────────────────────────────────────────

constexpr const char *kBuiltTargets = gfxoffload::kBuiltTargets;

// DeviceResult is one device's whole outcome, as gemm_sweep.cu's.
struct DeviceResult {
	int index = 0;
	int exitCode = kExitPass;
	std::string reason;

	bool identityRead = false;
	std::string busId, name, gfxTarget;

	std::map<std::string, double> values;
	bool ranGemm = false;
	double maxAbsRef = 0.0;
};

thread_local DeviceResult *gCurrent = nullptr;

// fail() is ONLY for a measured verdict about the silicon; everything that
// stopped the measurement is errored(). The table in precision.h is the
// contract.
int fail(const std::string &why) {
	if (gCurrent != nullptr) {
		gCurrent->exitCode = kExitFail;
		gCurrent->reason = why;
	}
	return kExitFail;
}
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

int hipErrored(const char *where, hipError_t err) {
	char buf[512];
	std::snprintf(buf, sizeof(buf),
	              "HIP error at %s: %s — the measurement did not happen and the part is UNJUDGED "
	              "(this is a problem with the run, not a finding about the node)",
	              where, err == hipSuccess ? "no error latched" : hipGetErrorString(err));
	return errored(buf);
}

// ── the load envelope, from sysfs ───────────────────────────────────────────
//
// gemm_sweep.cu samples NVML while the timed loop runs (#544). The AMD
// equivalent is the amdgpu sysfs card whose PCI address matches the HIP
// device — matched by address, never by enumeration order, the same rule
// soak_core_rocm.h documents. No throttle-reason mask exists to sample, so
// throttle_reasons is never printed here: absent, not "none".

std::string sysfsRoot() {
	const char *r = std::getenv("BURNIN_SYSFS_ROOT");
	return (r != nullptr && *r != '\0') ? std::string(r) : std::string("/sys");
}

std::optional<std::string> readTrim(const std::filesystem::path &p) {
	std::ifstream f(p);
	if (!f) return std::nullopt;
	std::stringstream ss;
	ss << f.rdbuf();
	std::string s = ss.str();
	while (!s.empty() && std::isspace(static_cast<unsigned char>(s.back()))) s.pop_back();
	return s;
}

std::optional<double> readNumber(const std::filesystem::path &p) {
	const auto s = readTrim(p);
	if (!s || s->empty()) return std::nullopt;
	char *end = nullptr;
	const double v = std::strtod(s->c_str(), &end);
	if (end == s->c_str()) return std::nullopt;
	return v;
}

struct Card {
	std::filesystem::path device, hwmon;
	bool found = false;
};

Card findCard(const std::string &pciAddress) {
	Card c;
	const auto drm = std::filesystem::path(sysfsRoot()) / "class" / "drm";
	std::error_code ec;
	for (const auto &e : std::filesystem::directory_iterator(drm, ec)) {
		const std::string name = e.path().filename().string();
		if (name.rfind("card", 0) != 0 || name.find('-') != std::string::npos) continue;
		const auto dev = e.path() / "device";
		const auto vendor = readTrim(dev / "vendor");
		if (!vendor || *vendor != "0x1002") continue;
		std::error_code linkEc;
		const auto resolved = std::filesystem::canonical(dev, linkEc);
		if (linkEc || resolved.filename().string() != pciAddress) continue;
		c.device = dev;
		c.found = true;
		std::vector<std::filesystem::path> hwmons;
		std::error_code hEc;
		for (const auto &h : std::filesystem::directory_iterator(dev / "hwmon", hEc)) hwmons.push_back(h.path());
		if (!hwmons.empty()) {
			std::sort(hwmons.begin(), hwmons.end());
			c.hwmon = hwmons.front();
		}
		return c;
	}
	return c;
}

// activeSclkMHz parses pp_dpm_sclk's active level ("1: 2900Mhz *").
std::optional<double> activeSclkMHz(const Card &c) {
	const auto text = readTrim(c.device / "pp_dpm_sclk");
	if (!text) return std::nullopt;
	std::istringstream in(*text);
	std::string line;
	while (std::getline(in, line)) {
		while (!line.empty() && (line.back() == '\r' || line.back() == ' ')) line.pop_back();
		if (line.empty() || line.back() != '*') continue;
		const auto colon = line.find(':');
		if (colon == std::string::npos) continue;
		const double mhz = std::strtod(line.c_str() + colon + 1, nullptr);
		if (mhz > 0) return mhz;
	}
	return std::nullopt;
}

// LoadSampler reads sysfs for ONE device every 250 ms while the timed loop
// runs. RAII for gemm_sweep.cu's reason: an early return must not destroy a
// joinable thread.
class LoadSampler {
public:
	explicit LoadSampler(const DeviceResult *d) {
		if (!d->identityRead) return;
		card_ = findCard(d->busId);
		if (!card_.found) return;
		thread_ = std::thread([this] {
			while (!stop_.load()) {
				sample();
				for (int i = 0; i < 10 && !stop_.load(); ++i)
					std::this_thread::sleep_for(std::chrono::milliseconds(25));
			}
		});
	}
	~LoadSampler() { finish(); }
	void finish() {
		stop_.store(true);
		if (thread_.joinable()) thread_.join();
	}
	const loadenv::Envelope &env() const { return env_; }

private:
	void sample() {
		if (const auto mhz = activeSclkMHz(card_)) env_.addClock(static_cast<unsigned int>(*mhz));
		if (card_.hwmon.empty()) return;
		if (const auto t = readNumber(card_.hwmon / "temp1_input")) env_.addTemp(*t / 1000.0);
		if (const auto p = readNumber(card_.hwmon / "power1_average")) {
			env_.addPower(*p / 1e6);
		} else if (const auto p2 = readNumber(card_.hwmon / "power1_input")) {
			env_.addPower(*p2 / 1e6);
		}
		if (const auto cap = readNumber(card_.hwmon / "power1_cap"); cap && *cap > 0) env_.addLimit(*cap / 1e6);
	}
	Card card_;
	std::thread thread_;
	std::atomic<bool> stop_{false};
	loadenv::Envelope env_;
};

// ── operands and the host reference ─────────────────────────────────────────

// Operands, computed once for the whole run and read-only afterwards, so every
// device's thread may use them. A is row-major M x K; B is stored transposed,
// N x K. Integers in [-2, 2] from a fixed hash: reproducible from source.
struct Operands {
	std::vector<float> a, bt;
	std::vector<double> ad, btd;
	std::vector<double> ref;  // D = A x B, row-major M x N, in double
	double maxAbsRef = 0.0;
};

float operand(std::size_t i, unsigned salt) {
	unsigned h = static_cast<unsigned>(i) * 2654435761u + salt;
	h ^= h >> 15;
	h *= 2246822519u;
	h ^= h >> 13;
	return static_cast<float>(static_cast<int>(h % 5u) - 2);
}

Operands buildOperands() {
	Operands o;
	o.a.resize(static_cast<std::size_t>(kM) * kK);
	o.bt.resize(static_cast<std::size_t>(kN) * kK);
	for (std::size_t i = 0; i < o.a.size(); i++) o.a[i] = operand(i, 0x9E3779B9u);
	for (std::size_t i = 0; i < o.bt.size(); i++) o.bt[i] = operand(i, 0x85EBCA6Bu);
	o.ad.assign(o.a.begin(), o.a.end());
	o.btd.assign(o.bt.begin(), o.bt.end());
	o.ref.assign(static_cast<std::size_t>(kM) * kN, 0.0);
	for (int r = 0; r < kM; r++) {
		const double *ar = &o.ad[static_cast<std::size_t>(r) * kK];
		for (int c = 0; c < kN; c++) {
			const double *bc = &o.btd[static_cast<std::size_t>(c) * kK];
			double s = 0.0;
			for (int k = 0; k < kK; k++) s += ar[k] * bc[k];
			o.ref[static_cast<std::size_t>(r) * kN + c] = s;
		}
	}
	for (double v : o.ref) o.maxAbsRef = std::fmax(o.maxAbsRef, std::fabs(v));
	return o;
}

// ── the measurement window ───────────────────────────────────────────────────

struct WindowStats {
	long iterations = 0;
	double totalKernelMs = 0.0;
	double maxAbsErr = 0.0;
	long long nonfinite = 0;
	double sumAbsFirst = 0.0;
};

template <class T>
void compareIteration(const std::vector<T> &got, const std::vector<double> &ref, WindowStats &s, bool first) {
	double sumAbs = 0.0;
	for (std::size_t i = 0; i < ref.size(); ++i) {
		const double g = static_cast<double>(got[i]);
		if (std::isnan(g) || std::isinf(g)) {
			++s.nonfinite;
			continue;
		}
		sumAbs += std::fabs(g);
		const double e = std::fabs(g - ref[i]);
		if (e > s.maxAbsErr) s.maxAbsErr = e;
	}
	if (first) s.sumAbsFirst = sumAbs;
}

// DeviceBuffers owns one device's allocations, freed on every exit path.
struct DeviceBuffers {
	void *a = nullptr, *bt = nullptr, *d = nullptr;
	int *ran = nullptr;
	hipEvent_t beg = nullptr, end = nullptr;
	~DeviceBuffers() {
		if (a) (void)hipFree(a);
		if (bt) (void)hipFree(bt);
		if (d) (void)hipFree(d);
		if (ran) (void)hipFree(ran);
		if (beg) (void)hipEventDestroy(beg);
		if (end) (void)hipEventDestroy(end);
	}
};

// measureWindow launches the chosen kernel until the wall-clock window closes
// (at least once), checks EVERY iteration against the host reference, records
// the evidence, then judges with precision.h's judgeWindow — the one place
// exit 0 and exit 1 are told apart, shared with the NVIDIA runner.
template <class T>
void measureWindow(long windowSeconds, gfxprec::Path path, const std::vector<T> &hostA,
                   const std::vector<T> &hostBt, const Operands &ops, DeviceResult *out) {
	DeviceBuffers b;
	const std::size_t aBytes = hostA.size() * sizeof(T), bBytes = hostBt.size() * sizeof(T);
	const std::size_t dElems = static_cast<std::size_t>(kM) * kN, dBytes = dElems * sizeof(T);
	hipError_t e;
	if ((e = hipMalloc(&b.a, aBytes)) != hipSuccess) { hipErrored("hipMalloc A", e); return; }
	if ((e = hipMalloc(&b.bt, bBytes)) != hipSuccess) { hipErrored("hipMalloc B", e); return; }
	if ((e = hipMalloc(&b.d, dBytes)) != hipSuccess) { hipErrored("hipMalloc D", e); return; }
	if ((e = hipMalloc(&b.ran, sizeof(int))) != hipSuccess) { hipErrored("hipMalloc flag", e); return; }
	if ((e = hipMemcpy(b.a, hostA.data(), aBytes, hipMemcpyHostToDevice)) != hipSuccess) { hipErrored("hipMemcpy A", e); return; }
	if ((e = hipMemcpy(b.bt, hostBt.data(), bBytes, hipMemcpyHostToDevice)) != hipSuccess) { hipErrored("hipMemcpy B", e); return; }
	if ((e = hipEventCreate(&b.beg)) != hipSuccess) { hipErrored("hipEventCreate", e); return; }
	if ((e = hipEventCreate(&b.end)) != hipSuccess) { hipErrored("hipEventCreate", e); return; }

	const dim3 grid(kN / tl::kTile, kM / tl::kTile);
	auto launch = [&]() {
		switch (path) {
		case gfxprec::Path::WmmaGfx11:
			hipLaunchKernelGGL(bf16WmmaKernel, grid, dim3(32), 0, nullptr, static_cast<const float *>(b.a),
			                   static_cast<const float *>(b.bt), static_cast<float *>(b.d), kN, kK, b.ran);
			break;
		case gfxprec::Path::MfmaBf16:
			hipLaunchKernelGGL(bf16MfmaKernel, grid, dim3(64), 0, nullptr, static_cast<const float *>(b.a),
			                   static_cast<const float *>(b.bt), static_cast<float *>(b.d), kN, kK, b.ran);
			break;
		case gfxprec::Path::MfmaFp8:
			hipLaunchKernelGGL(fp8MfmaKernel, grid, dim3(64), 0, nullptr, static_cast<const float *>(b.a),
			                   static_cast<const float *>(b.bt), static_cast<float *>(b.d), kN, kK, b.ran);
			break;
		case gfxprec::Path::MfmaXf32:
			hipLaunchKernelGGL(xf32MfmaKernel, grid, dim3(64), 0, nullptr, static_cast<const float *>(b.a),
			                   static_cast<const float *>(b.bt), static_cast<float *>(b.d), kN, kK, b.ran);
			break;
		case gfxprec::Path::Simt:
			hipLaunchKernelGGL(fp64SimtKernel, grid, dim3(tl::kTile, tl::kTile), 0, nullptr,
			                   static_cast<const double *>(b.a), static_cast<const double *>(b.bt),
			                   static_cast<double *>(b.d), kN, kK, b.ran);
			break;
		case gfxprec::Path::None:
			break;
		}
	};

	WindowStats s;
	std::vector<T> got(dElems);
	LoadSampler sampler(out);  // the timed loop only, never setup
	const auto wallStart = std::chrono::steady_clock::now();
	for (;;) {
		// Cleared every iteration, so a launch that silently did nothing can
		// never be judged against the previous iteration's correct result.
		if ((e = hipMemset(b.d, 0, dBytes)) != hipSuccess) { hipErrored("hipMemset D", e); return; }
		if ((e = hipMemset(b.ran, 0, sizeof(int))) != hipSuccess) { hipErrored("hipMemset flag", e); return; }
		hipEventRecord(b.beg, nullptr);
		launch();
		// #564: a launch is checked where it is made; a synchronize does not
		// report a launch that never started.
		if ((e = hipGetLastError()) != hipSuccess) { hipErrored("gemm launch", e); return; }
		hipEventRecord(b.end, nullptr);
		if ((e = hipEventSynchronize(b.end)) != hipSuccess) { hipErrored("hipEventSynchronize", e); return; }
		float ms = 0.f;
		(void)hipEventElapsedTime(&ms, b.beg, b.end);
		s.totalKernelMs += ms;

		int ran = 0;
		if ((e = hipMemcpy(&ran, b.ran, sizeof(int), hipMemcpyDeviceToHost)) != hipSuccess) { hipErrored("hipMemcpy flag", e); return; }
		if (ran != 1) {
			errored(std::string("the ") + gfxprec::pathName(path) + " kernel has no body for " + out->gfxTarget +
			        " in this image, so it wrote nothing — a gate or build bug in the runner, not a "
			        "finding about the part, which is UNJUDGED");
			return;
		}
		if ((e = hipMemcpy(got.data(), b.d, dBytes, hipMemcpyDeviceToHost)) != hipSuccess) { hipErrored("hipMemcpy D", e); return; }
		compareIteration(got, ops.ref, s, s.iterations == 0);
		++s.iterations;

		const double elapsed = std::chrono::duration<double>(std::chrono::steady_clock::now() - wallStart).count();
		if (windowSeconds <= 0 || elapsed >= static_cast<double>(windowSeconds)) break;
	}

	sampler.finish();
	sampler.env().store(&out->values);

	const double maxRelError = ops.maxAbsRef > 0.0 ? s.maxAbsErr / ops.maxAbsRef : INFINITY;
	out->ranGemm = true;
	out->maxAbsRef = ops.maxAbsRef;
	out->values["nonfinite_count"] = static_cast<double>(s.nonfinite);
	out->values["max_abs_error"] = s.maxAbsErr;
	out->values["max_relative_error"] = maxRelError;
	out->values["total_kernel_ms"] = s.totalKernelMs;
	out->values["gemm_iterations"] = static_cast<double>(s.iterations);
	if (s.totalKernelMs > 0.0) {
		const double flops = 2.0 * kM * static_cast<double>(kN) * kK;
		out->values["achieved_tflops"] = flops * static_cast<double>(s.iterations) / (s.totalKernelMs * 1e-3) / 1e12;
	}

	switch (burnin::judgeWindow(s.nonfinite, ops.maxAbsRef, s.sumAbsFirst, maxRelError, kTolerance)) {
	case burnin::Judgement::FailNonfinite:
		fail("output contains NaN/Inf");
		return;
	case burnin::Judgement::ErrorNoYardstick:
		errored("the host reference GEMM came out all zeros; the comparison has no yardstick and "
		        "nothing was measured about this part");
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
	out->exitCode = kExitPass;
	out->reason.clear();
}

long readWindowSeconds() {
	const char *s = std::getenv("BURNIN_DURATION_SECONDS");
	if (s == nullptr || *s == '\0') return 0;
	char *end = nullptr;
	const long v = std::strtol(s, &end, 10);
	if (end == s || v < 0) return 0;
	return v;
}

// processDevice is gemm_sweep.cu's, with gfx_precision.h's four questions in
// place of the compute-capability gates.
void processDevice(int index, long windowSeconds, Precision p, const Operands *ops, DeviceResult *out) {
	out->index = index;
	gCurrent = out;

	hipError_t e;
	if ((e = hipSetDevice(index)) != hipSuccess) {
		hipErrored("hipSetDevice", e);
		return;
	}
	hipDeviceProp_t props{};
	if ((e = hipGetDeviceProperties(&props, index)) != hipSuccess) {
		hipErrored("no usable HIP device (hipGetDeviceProperties)", e);
		return;
	}
	char bus[32];
	std::snprintf(bus, sizeof(bus), "%04x:%02x:%02x.0", props.pciDomainID, props.pciBusID, props.pciDeviceID);
	out->busId = bus;
	out->name = props.name;
	out->gfxTarget = props.gcnArchName;
	out->identityRead = true;

	const gfxprec::Decision dec = gfxprec::decide(p, props.gcnArchName, kBuiltTargets);
	switch (dec.outcome) {
	case gfxprec::Outcome::Run:
		break;
	case gfxprec::Outcome::Skip:
		skip(dec.reason);
		return;
	case gfxprec::Outcome::UnknownTarget:
	case gfxprec::Outcome::NotBuilt:
	case gfxprec::Outcome::Unimplemented:
	case gfxprec::Outcome::UnknownPrecision:
		errored(dec.reason);
		return;
	}

	// The wave size the kernel was written for must be the one the part runs:
	// an MFMA kernel on a wave32 configuration, or the gfx11 WMMA form under
	// wave64, would compute nonsense and report it as a FAIL.
	const int wantWave = gfxprec::waveSize(dec.path);
	if (wantWave != 0 && props.warpSize != wantWave) {
		char buf[256];
		std::snprintf(buf, sizeof(buf),
		              "the %s kernel is written for wave%d and %s reports wave%d; nothing was launched "
		              "and the part is UNJUDGED",
		              gfxprec::pathName(dec.path), wantWave, props.gcnArchName, props.warpSize);
		errored(buf);
		return;
	}

	if (dec.path == gfxprec::Path::Simt) {
		measureWindow(windowSeconds, dec.path, ops->ad, ops->btd, *ops, out);
	} else {
		measureWindow(windowSeconds, dec.path, ops->a, ops->bt, *ops, out);
	}
}

devices::DeviceReport toDeviceReport(const DeviceResult &r) {
	devices::DeviceReport rep;
	rep.index = r.index;
	rep.busId = r.busId;
	rep.name = r.name;
	rep.computeCap = r.gfxTarget;
	rep.identityRead = r.identityRead;
	rep.values = r.values;
	return rep;
}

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

int runMain() {
	std::printf("built_gfx_targets=%s\n", kBuiltTargets);
	std::printf("gemm_shape=%dx%dx%d\n", kM, kN, kK);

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
		std::printf("%s\n", burnin::devices::sanitizeValue(burnin::refuseMessage(p, raw, 0)).c_str());
		return kExitError;
	}
	std::printf("gemm_precision=%s\n", devices::sanitizeValue(burnin::precisionName(p)).c_str());

	const long windowSecondsTotal = readWindowSeconds();
	std::printf("window_seconds=%ld\n", windowSecondsTotal);

	int visible = 0;
	const hipError_t countErr = hipGetDeviceCount(&visible);
	if (countErr != hipSuccess && countErr != hipErrorNoDevice) {
		return wholeRunError(std::string("no usable HIP device (hipGetDeviceCount): ") + hipGetErrorString(countErr));
	}
	if (countErr == hipErrorNoDevice) visible = 0;

	const devices::Budget budget = devices::parseBudget(std::getenv("BURNIN_RESOURCE_LIMITS"), devices::amdResources());
	const devices::Plan plan = devices::planIteration(visible, budget, devices::parseExpected(std::getenv(devices::kExpectedEnv)));
	if (plan.outcome == devices::Plan::Fail) return wholeRunFail(plan.message);
	if (plan.outcome == devices::Plan::Skip) return wholeRunSkip(plan.message);
	if (plan.outcome == devices::Plan::Error) return wholeRunError(plan.message);
	const int planCount = plan.count;

	const char *concEnv = std::getenv("BURNIN_DEVICE_CONCURRENCY");
	const devices::ConcurrencyChoice conc = devices::resolveConcurrency(concEnv, devices::Concurrency::Sequential);
	if (concEnv != nullptr && *concEnv != '\0' && !conc.recognised) {
		std::printf("config_warnings=BURNIN_DEVICE_CONCURRENCY=\"%s\" is neither \"all\" nor \"sequential\"\n",
		            burnin::devices::sanitizeValue(concEnv).c_str());
	}
	// Zero keeps its single-device meaning, one untimed correctness pass, on
	// every device — see gemm_sweep.cu's identical comment.
	const long windowS =
	    windowSecondsTotal <= 0 ? 0 : devices::deviceWindowSeconds(windowSecondsTotal, planCount, conc.mode);
	std::printf("device_window_s=%ld\n", windowS);
	std::printf("device_concurrency=%s\n", devices::sanitizeValue(devices::concurrencyName(conc.mode)).c_str());

	// The reference is the same for every device, so it is computed once,
	// before any device is touched, and shared read-only.
	const Operands ops = buildOperands();

	std::vector<DeviceResult> results(static_cast<std::size_t>(planCount));
	if (conc.mode == devices::Concurrency::All) {
		std::vector<std::thread> threads;
		threads.reserve(static_cast<std::size_t>(planCount));
		for (int i = 0; i < planCount; ++i) {
			threads.emplace_back(processDevice, i, windowS, p, &ops, &results[static_cast<std::size_t>(i)]);
		}
		for (auto &t : threads) t.join();
	} else {
		for (int i = 0; i < planCount; ++i) processDevice(i, windowS, p, &ops, &results[static_cast<std::size_t>(i)]);
	}

	if (!results.empty() && results.front().identityRead) {
		const DeviceResult &d0 = results.front();
		std::printf("gpu_name=%s\n", devices::sanitizeValue(d0.name).c_str());
		std::printf("gfx_target=%s\n", devices::sanitizeValue(d0.gfxTarget).c_str());
		std::printf("pci_bus_id=%s\n", devices::sanitizeValue(d0.busId).c_str());
	}

	std::vector<devices::DeviceReport> reports;
	for (auto &r : results) {
		if (!r.ranGemm) continue;
		reports.push_back(toDeviceReport(r));
	}
	static const std::vector<devices::FoldRule> kDeviceFold = {
	    {"nonfinite_count", devices::Fold::Sum},
	    {"max_abs_error", devices::Fold::Max},
	    {"max_relative_error", devices::Fold::Max},
	    {"achieved_tflops", devices::Fold::Min},
	    {"total_kernel_ms", devices::Fold::Sum},
	    {"gemm_iterations", devices::Fold::Sum},
	    {"sm_clock_mhz", devices::Fold::Min},
	    {"gpu_temp_c", devices::Fold::Max},
	    {"power_draw_w", devices::Fold::Max},
	    {"enforced_power_limit_w", devices::Fold::Min},
	};
	const devices::Folded folded = devices::fold(reports, kDeviceFold, "max_relative_error");

	// The same list, in the same order, as gemm-sweep's: a key this image does
	// not measure (wall_tflops, kernel_duty_pct, the throttle accounting) is
	// absent from folded.values and so is not printed.
	for (const char *key : {"nonfinite_count", "max_abs_error", "max_relative_error",
	                        "achieved_tflops", "wall_tflops", "kernel_duty_pct", "total_kernel_ms",
	                        "gemm_iterations", "samples_taken", "throttled_samples", "throttle_events",
	                        "power_cap_samples", "sm_clock_mhz", "gpu_temp_c", "power_draw_w", "enforced_power_limit_w"}) {
		if (auto it = folded.values.find(key); it != folded.values.end()) {
			std::printf("%s=%.6g\n", key, it->second);
		}
	}
	for (auto &r : results) {
		if (!r.ranGemm) continue;
		std::printf("max_abs_ref=%g\n", r.maxAbsRef);
		break;
	}

	const std::vector<devices::SpreadSpec> spreads = {
	    {"gemmThroughputSpreadPct", "achieved_tflops", /*absoluteFigure=*/true},
	};
	devices::printFold(stdout, reports, visible, windowS, conc.mode, folded, spreads, /*underMig=*/false);
	if (reports.size() > 1) std::fputs(devices::renderPerDeviceArtifact(reports).c_str(), stdout);

	std::vector<int> codes;
	for (auto &r : results) codes.push_back(r.exitCode);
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
	// RAS per block around the whole run (amd_ras.h, #953): a ue or de rise on
	// a card this pod drove is a measured fault, so it turns a pass into a Fail.
	if (combined == kExitPass) {
		if (std::string why; amdras::process().Close(stdout, &why)) {
			std::printf("GEMM_SWEEP_FAIL: %s\n", burnin::devices::sanitizeValue(why).c_str());
			return kExitFail;
		}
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
	if (reasons.empty()) reasons = "no device could be measured";
	const char *marker = combined == kExitFail   ? "GEMM_SWEEP_FAIL"
	                     : combined == kExitSkip ? "GEMM_SWEEP_SKIP"
	                                             : "GEMM_SWEEP_ERROR";
	std::printf("%s: %s\n", marker, burnin::devices::sanitizeValue(reasons).c_str());
	return combined;
}

}  // namespace

// Line-buffered stdout and std::_Exit, for the reason every -rocm runner
// records (#564): a crash must not take the printed diagnosis with it, and the
// HIP runtime's teardown must not replace the exit code this runner decided.
int main() {
	std::setvbuf(stdout, nullptr, _IOLBF, 0);
	amdras::process().Open();
	const int rc = runMain();
	// The RAS deltas as evidence on every path; a no-op once the pass path
	// has already printed and judged them.
	amdras::process().Close(stdout, nullptr);
	std::fflush(stdout);
	std::fflush(stderr);
	std::_Exit(rc);
}
