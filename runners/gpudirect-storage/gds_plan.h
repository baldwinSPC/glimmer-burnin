// gds_plan.h — every decision gpudirect-storage makes that can change a
// verdict, without CUDA and without cuFile.
//
// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.
//
// CUDA-free so a plain C++ compiler checks it (gds_plan_test.cc, run by
// runners/cxxtests_test.go). The one function the device also runs,
// expectedWord, is marked GDS_HD, which is __host__ __device__ under nvcc and
// nothing otherwise — so the GPU-side verify kernel, the host-side cross-check
// and the unit test compute the SAME expected value from the SAME source.
//
// What lives here:
//   - the configuration, parsed strictly (a value that does not parse is an
//     Error, never a default: guessing would run a different test);
//   - the data pattern, keyed by seed, pass, device and word index, so stale
//     data from an earlier pass, a block from the wrong offset and a block
//     from another device's file all read back wrong;
//   - the DIRECT-PATH REFUSAL: given what the host's libcufile reports, the
//     reason this run must not proceed, or nothing. There is no fallback: a
//     cuFile read in compatibility mode bounces through host memory, measures
//     a memcpy, and would certify a GPUDirect Storage path that is not there;
//   - the latency and bandwidth arithmetic and the space check.
//
// It deliberately does NOT include cufile.h. That header is NVIDIA-licensed;
// the runner compiles against it at build time only, and the handful of
// numeric constants needed here are restated below and static_assert-ed
// against the header in gpudirect_storage.cu, so drift fails the image build.

#ifndef BURNIN_GDS_PLAN_H
#define BURNIN_GDS_PLAN_H

#include <algorithm>
#include <cctype>
#include <cerrno>
#include <cstdint>
#include <cstdio>
#include <cstdlib>
#include <functional>
#include <string>
#include <vector>

#if defined(__CUDACC__) || defined(__HIPCC__)
#define GDS_HD __host__ __device__
#else
#define GDS_HD
#endif

namespace burnin {
namespace gds {

constexpr std::uint64_t kKiB = 1024;
constexpr std::uint64_t kMiB = 1024 * kKiB;
constexpr std::uint64_t kGiB = 1024 * kMiB;

// The file is refused unless it fits with this much still free afterwards —
// disk-io's rule, for disk-io's reason: a burn-in that fills a volume has
// damaged the node while measuring it.
constexpr std::uint64_t kHeadroomBytes = 2 * kGiB;

// O_DIRECT and cuFile both want 4 KiB alignment of size and offset.
constexpr std::uint64_t kAlign = 4 * kKiB;

constexpr long kDefaultDurationSeconds = 300;
constexpr std::uint64_t kDefaultSizeMiB = 1024;
constexpr std::uint64_t kDefaultIoKiB = 1024;
constexpr std::uint64_t kMaxIoKiB = 16 * 1024;  // cuFile's default max_direct_io_size
constexpr std::uint32_t kDefaultSeed = 0x6D5;

// Where the host's libcufile is expected when GDS_LIBCUFILE is unset: the
// directory the BurnInTest mounts the host's CUDA library directory at
// (runners/gpudirect-storage/README.md). The image ships no libcufile.
constexpr const char *kDefaultLibcufile = "/host/cufile/libcufile.so.0";

// ── the constants restated from cufile.h (static_assert-ed in the .cu) ─────
constexpr unsigned kStatusNvme = 4;      // CU_FILE_NVME_SUPPORTED
constexpr unsigned kStatusNvmeOf = 5;    // CU_FILE_NVMEOF_SUPPORTED
constexpr unsigned kStatusNvmeP2P = 11;  // CU_FILE_NVME_P2P_SUPPORTED
constexpr unsigned kControlAllowCompat = 1;  // CU_FILE_ALLOW_COMPAT_MODE

// ── configuration ──────────────────────────────────────────────────────────

struct Config {
  long durationSeconds = kDefaultDurationSeconds;
  std::string path;  // directory on the NVMe (or NVMe-oF) filesystem under test
  std::string libcufile = kDefaultLibcufile;
  std::uint64_t sizeBytes = kDefaultSizeMiB * kMiB;  // per device
  std::uint64_t ioBytes = kDefaultIoKiB * kKiB;
  std::uint32_t seed = kDefaultSeed;
  long injectFaults = 0;
};

struct ConfigResult {
  bool ok = false;
  Config cfg;
  std::string error;
};

using EnvLookup = std::function<const char *(const char *)>;

namespace detail {
inline bool parseNonNegative(const char *name, const char *v, long long *out, std::string *err) {
  if (v == nullptr || *v == '\0') return true;  // keep the default
  errno = 0;
  char *end = nullptr;
  const long long n = std::strtoll(v, &end, 0);
  if (end == v || *end != '\0' || n < 0 || errno == ERANGE) {
    *err = std::string(name) + "=\"" + v + "\" is not a non-negative integer";
    return false;
  }
  *out = n;
  return true;
}

inline bool truthy(const char *v) {
  if (v == nullptr) return false;
  std::string s(v);
  std::transform(s.begin(), s.end(), s.begin(), [](unsigned char c) { return static_cast<char>(std::tolower(c)); });
  return s == "1" || s == "true" || s == "yes" || s == "on";
}
}  // namespace detail

// parseConfig reads the environment through `env` (getenv in the runner, a
// table in the test). Every refusal is a configuration Error.
inline ConfigResult parseConfig(const EnvLookup &env) {
  ConfigResult r;
  Config &c = r.cfg;

  long long duration = c.durationSeconds, sizeMiB = kDefaultSizeMiB, ioKiB = kDefaultIoKiB, seed = c.seed,
            inject = 0;
  if (!detail::parseNonNegative("BURNIN_DURATION_SECONDS", env("BURNIN_DURATION_SECONDS"), &duration, &r.error) ||
      !detail::parseNonNegative("GDS_SIZE_MB", env("GDS_SIZE_MB"), &sizeMiB, &r.error) ||
      !detail::parseNonNegative("GDS_IO_KB", env("GDS_IO_KB"), &ioKiB, &r.error) ||
      !detail::parseNonNegative("GDS_SEED", env("GDS_SEED"), &seed, &r.error) ||
      !detail::parseNonNegative("GDS_INJECT_FAULTS", env("GDS_INJECT_FAULTS"), &inject, &r.error)) {
    return r;
  }

  // No invented path, the disk-io rule: what this runner writes and where is
  // the site's decision, made in hostPaths and named here.
  const char *path = env("GDS_PATH");
  if (path == nullptr || *path == '\0') {
    r.error = "GDS_PATH is unset: name a directory on the NVMe or NVMe-oF filesystem to test (mounted read-write "
              "through spec.runner.hostPaths); this runner never guesses where to write";
    return r;
  }
  if (path[0] != '/') {
    r.error = std::string("GDS_PATH=\"") + path + "\" is not an absolute path";
    return r;
  }
  c.path = path;

  if (const char *lib = env("GDS_LIBCUFILE"); lib != nullptr && *lib != '\0') {
    if (lib[0] != '/') {
      r.error = std::string("GDS_LIBCUFILE=\"") + lib +
                "\" is not an absolute path; the host's libcufile is loaded from where the pod mounted it, never "
                "searched for";
      return r;
    }
    c.libcufile = lib;
  }

  if (sizeMiB == 0 || ioKiB == 0) {
    r.error = "GDS_SIZE_MB and GDS_IO_KB must be positive";
    return r;
  }
  if (ioKiB % (kAlign / kKiB) != 0 || static_cast<std::uint64_t>(ioKiB) > kMaxIoKiB) {
    r.error = "GDS_IO_KB=" + std::to_string(ioKiB) + " must be a multiple of 4 and at most " +
              std::to_string(kMaxIoKiB);
    return r;
  }
  c.sizeBytes = static_cast<std::uint64_t>(sizeMiB) * kMiB;
  c.ioBytes = static_cast<std::uint64_t>(ioKiB) * kKiB;
  if (c.sizeBytes % c.ioBytes != 0) {
    r.error = "GDS_SIZE_MB (" + std::to_string(sizeMiB) + " MiB) is not a whole number of GDS_IO_KB (" +
              std::to_string(ioKiB) + " KiB) transfers";
    return r;
  }
  if (seed > 0xFFFFFFFFLL) {
    r.error = "GDS_SEED=" + std::to_string(seed) + " does not fit in 32 bits";
    return r;
  }
  c.durationSeconds = static_cast<long>(duration);
  c.seed = static_cast<std::uint32_t>(seed);
  c.injectFaults = static_cast<long>(inject);
  r.ok = true;
  return r;
}

// ── the data pattern ───────────────────────────────────────────────────────

GDS_HD inline std::uint32_t mix32(std::uint64_t x) {
  x ^= x >> 33;
  x *= 0xff51afd7ed558ccdULL;
  x ^= x >> 33;
  x *= 0xc4ceb9fe1a85ec53ULL;
  x ^= x >> 33;
  return static_cast<std::uint32_t>(x);
}

// expectedWord is the value of 32-bit word `index` of `device`'s file during
// `pass`. Every input is in the key: a block left over from the previous pass,
// a block read from the wrong offset, and a block from another device's file
// are all wrong, not coincidentally right.
GDS_HD inline std::uint32_t expectedWord(std::uint32_t seed, std::uint32_t pass, std::uint32_t device,
                                         std::uint64_t index) {
  const std::uint64_t key = (static_cast<std::uint64_t>(seed) << 32) ^
                            (static_cast<std::uint64_t>(pass) * 0x9E3779B97F4A7C15ULL) ^
                            (static_cast<std::uint64_t>(device) << 56);
  return mix32(key ^ (index * 0xD1B54A32D192ED03ULL));
}

struct Check {
  std::uint64_t miscompares = 0;
  bool haveFirst = false;
  std::uint64_t firstWord = 0;  // word index within the file
};

// verifyHost compares `words` words read from the file at word offset `base`.
inline void verifyHost(const std::uint32_t *p, std::uint64_t words, std::uint64_t base, std::uint32_t seed,
                       std::uint32_t pass, std::uint32_t device, Check *c) {
  for (std::uint64_t i = 0; i < words; ++i) {
    if (p[i] != expectedWord(seed, pass, device, base + i)) {
      if (!c->haveFirst) {
        c->haveFirst = true;
        c->firstWord = base + i;
      }
      ++c->miscompares;
    }
  }
}

// injectedWords is where GDS_INJECT_FAULTS flips bits: `count` evenly spaced
// word indices of a file of `words` words. Distinct while count <= words.
inline std::vector<std::uint64_t> injectedWords(std::uint64_t words, long count) {
  std::vector<std::uint64_t> out;
  if (count <= 0 || words == 0) return out;
  const std::uint64_t n = std::min<std::uint64_t>(static_cast<std::uint64_t>(count), words);
  const std::uint64_t step = words / n;
  for (std::uint64_t i = 0; i < n; ++i) out.push_back(i * step);
  return out;
}

// ── the direct path ────────────────────────────────────────────────────────

// DriverFacts is what the runner learned from the host's libcufile, plus the
// environment the library will also read. Each *Known flag is false when the
// host's library is too old to answer the question.
struct DriverFacts {
  bool forceCompatEnv = false;  // CUFILE_FORCE_COMPAT_MODE in the environment
  bool propsRead = false;
  unsigned statusFlags = 0;   // CUfileDrvProps_t.nvfs.dstatusflags
  unsigned controlFlags = 0;  // CUfileDrvProps_t.nvfs.dcontrolflags
  bool forceCompatKnown = false;
  bool forceCompat = false;  // cuFileGetParameterBool(CUFILE_PARAM_FORCE_COMPAT_MODE)
};

inline bool forceCompatFromEnv(const EnvLookup &env) { return detail::truthy(env("CUFILE_FORCE_COMPAT_MODE")); }

// directPathRefusal returns why this run must not proceed, or "" if the host's
// cuFile is configured so that every read and write either takes the direct
// path or fails. Compatibility mode is the bounce buffer; it is never allowed.
inline std::string directPathRefusal(const DriverFacts &f) {
  if (f.forceCompatEnv) {
    return "CUFILE_FORCE_COMPAT_MODE is set: every cuFile transfer would bounce through host memory, which is not "
           "GPUDirect Storage; unset it";
  }
  if (!f.propsRead) return "cuFileDriverGetProperties failed, so the direct path cannot be confirmed";
  if (f.forceCompatKnown && f.forceCompat) {
    return "the host's cuFile reports force_compat_mode: every transfer would bounce through host memory; set "
           "properties.force_compat_mode=false in the cufile.json the host uses";
  }
  if (f.controlFlags & (1u << kControlAllowCompat)) {
    return "the host's cuFile still allows compatibility mode after this runner disabled it (a libcufile too old "
           "for cuFileSetParameterBool, or a cufile.json that overrides it): a transfer could silently bounce "
           "through host memory; set properties.allow_compat_mode=false in the cufile.json the host uses";
  }
  const unsigned nvme = (1u << kStatusNvme) | (1u << kStatusNvmeOf) | (1u << kStatusNvmeP2P);
  if ((f.statusFlags & nvme) == 0) {
    return "the host's cuFile driver supports neither NVMe, NVMe-oF nor NVMe P2PDMA (dstatusflags=0x" +
           [](unsigned v) {
             char b[16];
             std::snprintf(b, sizeof(b), "%x", v);
             return std::string(b);
           }(f.statusFlags) +
           "): is the nvidia-fs module loaded, or the kernel built with PCI P2PDMA?";
  }
  return "";
}

// directModes names the direct-path backends the driver reports, for the
// gds_backends label.
inline std::string directModes(unsigned statusFlags) {
  std::string s;
  auto add = [&](unsigned bit, const char *name) {
    if (statusFlags & (1u << bit)) s += (s.empty() ? "" : ",") + std::string(name);
  };
  add(kStatusNvme, "nvme");
  add(kStatusNvmeOf, "nvmeof");
  add(kStatusNvmeP2P, "nvme-p2pdma");
  return s.empty() ? "none" : s;
}

// ── space ──────────────────────────────────────────────────────────────────

// spaceRefusal returns why the files would not fit with headroom, or "".
inline std::string spaceRefusal(std::uint64_t availBytes, std::uint64_t perDevice, int devices) {
  const std::uint64_t need = perDevice * static_cast<std::uint64_t>(devices) + kHeadroomBytes;
  if (availBytes >= need) return "";
  return "GDS_PATH has " + std::to_string(availBytes / kMiB) + " MiB available; " + std::to_string(devices) +
         " file(s) of " + std::to_string(perDevice / kMiB) + " MiB plus the " + std::to_string(kHeadroomBytes / kMiB) +
         " MiB reserve need " + std::to_string(need / kMiB) + " MiB";
}

// ── timing ─────────────────────────────────────────────────────────────────

struct Latency {
  std::vector<double> us;  // one sample per transfer
  void add(double v) { us.push_back(v); }
  bool empty() const { return us.empty(); }
  double mean() const {
    if (us.empty()) return 0;
    double s = 0;
    for (double v : us) s += v;
    return s / static_cast<double>(us.size());
  }
  // percentile by nearest rank, p in (0, 100].
  double percentile(double p) const {
    if (us.empty()) return 0;
    std::vector<double> v = us;
    std::sort(v.begin(), v.end());
    std::size_t rank = static_cast<std::size_t>((p / 100.0) * static_cast<double>(v.size()) + 0.999999999);
    if (rank < 1) rank = 1;
    if (rank > v.size()) rank = v.size();
    return v[rank - 1];
  }
};

inline double gbPerSecond(std::uint64_t bytes, double seconds) {
  return seconds > 0 ? static_cast<double>(bytes) / seconds / 1e9 : 0;
}

// ── the per-device verdict ─────────────────────────────────────────────────

constexpr int kExitPass = 0;
constexpr int kExitFail = 1;
constexpr int kExitSkip = 2;
constexpr int kExitError = 3;

struct Tally {
  long passes = 0;                     // complete write-read-verify passes
  std::uint64_t gpuMiscompares = 0;    // read back into GPU memory through cuFile
  std::uint64_t hostMiscompares = 0;   // the same file read back by the host with O_DIRECT
  std::uint64_t ioErrors = 0;          // EIO from a transfer: the device was reached and failed
  std::string machineryError;          // anything else that stopped the measurement
};

// deviceVerdict: corruption or an I/O error that was MEASURED is a Fail even
// if the run was later cut short, because a finding is never lost to an
// interruption. Otherwise a machinery error, or no complete pass, is an Error:
// absence of a fault over part of the plan is not a pass.
inline int deviceVerdict(const Tally &t) {
  if (t.gpuMiscompares > 0 || t.hostMiscompares > 0 || t.ioErrors > 0) return kExitFail;
  if (!t.machineryError.empty() || t.passes == 0) return kExitError;
  return kExitPass;
}

}  // namespace gds
}  // namespace burnin

#endif  // BURNIN_GDS_PLAN_H
