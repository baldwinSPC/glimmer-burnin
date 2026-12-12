// gpudirect_storage.cu — the runner for the "gpudirect-storage" TestKind:
// sustain writes and reads between NVMe (local or NVMe-oF) and GPU memory
// through GPUDirect Storage, verify every byte end to end, and report the
// per-device minimum bandwidth, latency and errors.
//
// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.
//
// LICENSING — WHY libcufile IS dlopen-ed FROM THE HOST AND NEVER SHIPPED.
// cuFile (libcufile.so) is closed-source and governed by the CUDA Toolkit EULA,
// which lists it in Attachment A as an NVIDIA *redistributable* — exactly the
// category CLAUDE.md forbids in a runner image. So this binary does not link
// it: it is compiled against cufile.h at build time only (the same posture as
// cuda_runtime.h), loads the HOST's libcufile with dlopen from a path the
// BurnInTest mounts read-only through spec.runner.hostPaths, and the
// Dockerfile's ldd guard fails the build if libcufile ever appears in the
// final binary's dependencies. No NVIDIA library is in the image.
//
// WHAT A PASS CLAIMS. On every device the pod was allocated, every complete
// pass wrote a file of GDS_SIZE_MB from GPU memory to GDS_PATH through cuFile,
// read it back through cuFile into a DIFFERENT GPU buffer, and both (a) the
// GPU-side verify kernel and (b) an independent host-side O_DIRECT read of the
// same file found every 32-bit word equal to the pattern for that seed, pass,
// device and offset. (b) is what makes the check end to end: it proves the
// bytes reached the storage in the right place, not merely that cuFile agreed
// with itself.
//
// NO FALLBACK. cuFile's compatibility mode silently routes a transfer through
// a host bounce buffer — which measures memcpy and certifies a direct path that
// is not there. This runner disables it before the driver opens, refuses (exit
// 3, naming why) if the host's library still allows or forces it, and refuses
// if the driver reports no NVMe backend. Every refusal is an Error, never a
// skip and never a quieter number.
//
// Exit codes: 0 every device clean; 1 a miscompare (GPU- or host-side) or an
// EIO on any device; 2 no accelerator allocated, declared with
// GPUDIRECT_STORAGE_SKIP; 3 the measurement could not be taken (no direct
// path, no libcufile, no space, a configuration error, a driver error).

#include <cuda_runtime.h>
#include <cufile.h>
#include <dlfcn.h>
#include <fcntl.h>
#include <sys/stat.h>
#include <sys/statvfs.h>
#include <unistd.h>

#include <algorithm>
#include <cerrno>
#include <cstdint>
#include <cstdio>
#include <cstdlib>
#include <cstring>
#include <ctime>
#include <functional>
#include <string>
#include <thread>
#include <vector>

#include "device_fold.h"
#include "gds_plan.h"

namespace {

namespace devices = burnin::devices;
namespace gds = burnin::gds;

// The constants gds_plan.h restates so it can stay free of cufile.h. A header
// that renumbers them fails the image build here rather than mis-reading a
// flag at run time.
static_assert(gds::kStatusNvme == CU_FILE_NVME_SUPPORTED, "cufile.h renumbered CU_FILE_NVME_SUPPORTED");
static_assert(gds::kStatusNvmeOf == CU_FILE_NVMEOF_SUPPORTED, "cufile.h renumbered CU_FILE_NVMEOF_SUPPORTED");
static_assert(gds::kStatusNvmeP2P == CU_FILE_NVME_P2P_SUPPORTED, "cufile.h renumbered CU_FILE_NVME_P2P_SUPPORTED");
static_assert(gds::kControlAllowCompat == CU_FILE_ALLOW_COMPAT_MODE, "cufile.h renumbered CU_FILE_ALLOW_COMPAT_MODE");

// ── the host's libcufile, by dlopen ──────────────────────────────────────────

struct CuFile {
  void *handle = nullptr;
  decltype(&::cuFileDriverOpen) driverOpen = nullptr;
  CUfileError_t (*driverClose)() = nullptr;
  decltype(&::cuFileDriverGetProperties) getProperties = nullptr;
  decltype(&::cuFileHandleRegister) handleRegister = nullptr;
  decltype(&::cuFileHandleDeregister) handleDeregister = nullptr;
  decltype(&::cuFileBufRegister) bufRegister = nullptr;
  decltype(&::cuFileBufDeregister) bufDeregister = nullptr;
  decltype(&::cuFileRead) read = nullptr;
  decltype(&::cuFileWrite) write = nullptr;
  // Optional: absent from older libraries. Their absence is handled, never
  // assumed harmless — see directPathRefusal.
  decltype(&::cuFileGetVersion) getVersion = nullptr;
  decltype(&::cuFileSetParameterBool) setBool = nullptr;
  decltype(&::cuFileGetParameterBool) getBool = nullptr;
};

template <typename F>
bool bind(void *h, const char *name, F *out, std::string *missing) {
  *out = reinterpret_cast<F>(dlsym(h, name));
  if (*out == nullptr && missing != nullptr) *missing += (missing->empty() ? "" : ", ") + std::string(name);
  return *out != nullptr;
}

bool loadCuFile(const std::string &path, CuFile *cf, std::string *err) {
  struct stat st {};
  if (stat(path.c_str(), &st) != 0) {
    *err = "the host's libcufile is not at " + path +
           " — mount the host's CUDA library directory there through spec.runner.hostPaths (readOnly), or name it in "
           "GDS_LIBCUFILE; the image deliberately ships no NVIDIA library";
    return false;
  }
  cf->handle = dlopen(path.c_str(), RTLD_NOW | RTLD_LOCAL);
  if (cf->handle == nullptr) {
    const char *why = dlerror();
    *err = "dlopen " + path + ": " + (why != nullptr ? why : "unknown error");
    return false;
  }
  std::string missing;
  bind(cf->handle, "cuFileDriverOpen", &cf->driverOpen, &missing);
  if (!bind(cf->handle, "cuFileDriverClose_v2", &cf->driverClose, nullptr)) {
    bind(cf->handle, "cuFileDriverClose", &cf->driverClose, &missing);
  }
  bind(cf->handle, "cuFileDriverGetProperties", &cf->getProperties, &missing);
  bind(cf->handle, "cuFileHandleRegister", &cf->handleRegister, &missing);
  bind(cf->handle, "cuFileHandleDeregister", &cf->handleDeregister, &missing);
  bind(cf->handle, "cuFileBufRegister", &cf->bufRegister, &missing);
  bind(cf->handle, "cuFileBufDeregister", &cf->bufDeregister, &missing);
  bind(cf->handle, "cuFileRead", &cf->read, &missing);
  bind(cf->handle, "cuFileWrite", &cf->write, &missing);
  bind(cf->handle, "cuFileGetVersion", &cf->getVersion, nullptr);
  bind(cf->handle, "cuFileSetParameterBool", &cf->setBool, nullptr);
  bind(cf->handle, "cuFileGetParameterBool", &cf->getBool, nullptr);
  if (!missing.empty()) {
    *err = path + " does not export " + missing + "; is it libcufile?";
    return false;
  }
  return true;
}

std::string cfErr(CUfileError_t e) {
  std::string s = cufileop_status_error(e.err);
  if (IS_CUDA_ERR(e)) s += " (CUresult " + std::to_string(static_cast<int>(e.cu_err)) + ")";
  return s;
}

// ── device code ──────────────────────────────────────────────────────────────

__global__ void fillKernel(std::uint32_t *p, std::uint64_t words, std::uint32_t seed, std::uint32_t pass,
                           std::uint32_t device) {
  const std::uint64_t stride = static_cast<std::uint64_t>(gridDim.x) * blockDim.x;
  for (std::uint64_t i = static_cast<std::uint64_t>(blockIdx.x) * blockDim.x + threadIdx.x; i < words; i += stride) {
    p[i] = gds::expectedWord(seed, pass, device, i);
  }
}

// c[0] counts wrong words; c[1] holds the lowest wrong index (atomicMin).
__global__ void verifyKernel(const std::uint32_t *p, std::uint64_t words, std::uint32_t seed, std::uint32_t pass,
                             std::uint32_t device, unsigned long long *c) {
  const std::uint64_t stride = static_cast<std::uint64_t>(gridDim.x) * blockDim.x;
  for (std::uint64_t i = static_cast<std::uint64_t>(blockIdx.x) * blockDim.x + threadIdx.x; i < words; i += stride) {
    if (p[i] != gds::expectedWord(seed, pass, device, i)) {
      atomicAdd(&c[0], 1ULL);
      atomicMin(&c[1], static_cast<unsigned long long>(i));
    }
  }
}

// ── host side ────────────────────────────────────────────────────────────────

double nowSeconds() {
  timespec ts{};
  clock_gettime(CLOCK_MONOTONIC, &ts);
  return static_cast<double>(ts.tv_sec) + static_cast<double>(ts.tv_nsec) * 1e-9;
}

struct DeviceResult {
  int index = 0;
  int exitCode = gds::kExitError;
  std::string reason;
  std::string name, busId, computeCap;
  bool identityRead = false;

  gds::Tally tally;
  double writeGBsMin = -1, readGBsMin = -1;
  gds::Latency writeLat, readLat;
  std::uint64_t verifiedBytes = 0;
  bool haveFirst = false;
  std::uint64_t firstOffset = 0;
  const char *firstSide = "";
};

// hostVerify re-reads the whole file with plain O_DIRECT, bypassing cuFile and
// the page cache, and checks every word. It shares nothing with the cuFile
// path but the file.
bool hostVerify(int fd, const gds::Config &cfg, std::uint32_t pass, std::uint32_t device, gds::Check *c,
                std::string *err) {
  void *buf = nullptr;
  if (posix_memalign(&buf, gds::kAlign, cfg.ioBytes) != 0) {
    *err = "posix_memalign for the host cross-check failed";
    return false;
  }
  bool ok = true;
  for (std::uint64_t off = 0; off < cfg.sizeBytes && ok; off += cfg.ioBytes) {
    const ssize_t n = pread(fd, buf, cfg.ioBytes, static_cast<off_t>(off));
    if (n != static_cast<ssize_t>(cfg.ioBytes)) {
      *err = n < 0 ? std::string("host O_DIRECT read: ") + std::strerror(errno) : "host O_DIRECT read came up short";
      ok = false;
      break;
    }
    gds::verifyHost(static_cast<const std::uint32_t *>(buf), cfg.ioBytes / 4, off / 4, cfg.seed, pass, device, c);
  }
  std::free(buf);
  return ok;
}

// injectFaults flips bit 0 of the chosen words IN THE FILE, after the cuFile
// write, so both checks must find exactly that many. A run that injects says
// so on stdout and is not a verdict.
bool injectFaults(int fd, const gds::Config &cfg, std::string *err) {
  void *blk = nullptr;
  if (posix_memalign(&blk, gds::kAlign, gds::kAlign) != 0) {
    *err = "posix_memalign for fault injection failed";
    return false;
  }
  bool ok = true;
  for (std::uint64_t w : gds::injectedWords(cfg.sizeBytes / 4, cfg.injectFaults)) {
    const off_t base = static_cast<off_t>((w * 4) / gds::kAlign * gds::kAlign);
    if (pread(fd, blk, gds::kAlign, base) != static_cast<ssize_t>(gds::kAlign)) {
      ok = false;
      break;
    }
    static_cast<std::uint32_t *>(blk)[(w * 4 - static_cast<std::uint64_t>(base)) / 4] ^= 1u;
    if (pwrite(fd, blk, gds::kAlign, base) != static_cast<ssize_t>(gds::kAlign)) {
      ok = false;
      break;
    }
  }
  if (ok && fdatasync(fd) != 0) ok = false;
  if (!ok) *err = std::string("fault injection: ") + std::strerror(errno);
  std::free(blk);
  return ok;
}

// transfer runs one direction over the whole file. It returns false and fills
// the tally when a transfer fails: EIO is a measured I/O error (a Fail),
// anything else is machinery (an Error).
bool transfer(const CuFile &cf, CUfileHandle_t fh, std::uint32_t *buf, const gds::Config &cfg, bool isWrite,
              gds::Latency *lat, double *seconds, gds::Tally *t) {
  const double start = nowSeconds();
  for (std::uint64_t off = 0; off < cfg.sizeBytes; off += cfg.ioBytes) {
    const double t0 = nowSeconds();
    const ssize_t n = isWrite ? cf.write(fh, buf, cfg.ioBytes, static_cast<off_t>(off), static_cast<off_t>(off))
                              : cf.read(fh, buf, cfg.ioBytes, static_cast<off_t>(off), static_cast<off_t>(off));
    lat->add((nowSeconds() - t0) * 1e6);
    const char *dir = isWrite ? "cuFileWrite" : "cuFileRead";
    if (n == static_cast<ssize_t>(cfg.ioBytes)) continue;
    if (n == -1 && errno == EIO) {
      ++t->ioErrors;
      t->machineryError = std::string(dir) + " at offset " + std::to_string(off) + ": EIO";
    } else if (n == -1) {
      t->machineryError = std::string(dir) + " at offset " + std::to_string(off) + ": " + std::strerror(errno);
    } else if (n < 0) {
      t->machineryError = std::string(dir) + " at offset " + std::to_string(off) + ": " +
                          cufileop_status_error(static_cast<CUfileOpError>(-n));
    } else {
      t->machineryError = std::string(dir) + " at offset " + std::to_string(off) + " moved " + std::to_string(n) +
                          " of " + std::to_string(cfg.ioBytes) + " bytes";
    }
    return false;
  }
  *seconds = nowSeconds() - start;
  return true;
}

void runDevice(int index, const CuFile &cf, const gds::Config &cfg, long windowSeconds, DeviceResult *r) {
  r->index = index;
  gds::Tally &t = r->tally;
  auto finish = [&]() {
    r->exitCode = gds::deviceVerdict(t);
    if (r->exitCode == gds::kExitFail) {
      r->reason = std::to_string(t.gpuMiscompares) + " word(s) wrong read back into GPU memory, " +
                  std::to_string(t.hostMiscompares) + " wrong read back by the host, " + std::to_string(t.ioErrors) +
                  " I/O error(s)";
    } else if (r->exitCode == gds::kExitError) {
      r->reason = t.machineryError.empty() ? "no complete pass" : t.machineryError;
    }
  };

  cudaDeviceProp props{};
  if (cudaSetDevice(index) != cudaSuccess || cudaGetDeviceProperties(&props, index) != cudaSuccess) {
    t.machineryError = "could not read CUDA device properties";
    return finish();
  }
  r->name = props.name;
  char cc[16];
  std::snprintf(cc, sizeof(cc), "%d.%d", props.major, props.minor);
  r->computeCap = cc;
  char bus[32] = {0};
  if (cudaDeviceGetPCIBusId(bus, sizeof(bus), index) == cudaSuccess) r->busId = bus;
  r->identityRead = !r->busId.empty();

  const std::string file = cfg.path + "/.glimmer-gpudirect-storage-" + std::to_string(getpid()) + "-" +
                           std::to_string(index);
  // O_EXCL: a leftover is a refusal, never an overwrite. O_DIRECT: cuFile
  // requires it, and the host cross-check must not read the page cache.
  const int fd = open(file.c_str(), O_CREAT | O_EXCL | O_RDWR | O_DIRECT | O_CLOEXEC, 0600);
  if (fd < 0) {
    t.machineryError = "open " + file + ": " + std::strerror(errno);
    return finish();
  }

  std::uint32_t *bufW = nullptr, *bufR = nullptr;
  unsigned long long *dCounters = nullptr;
  bool regW = false, regR = false;
  CUfileHandle_t fh = nullptr;
  auto release = [&]() {
    if (regW) cf.bufDeregister(bufW);
    if (regR) cf.bufDeregister(bufR);
    if (fh != nullptr) cf.handleDeregister(fh);
    cudaFree(bufW);
    cudaFree(bufR);
    cudaFree(dCounters);
    close(fd);
    unlink(file.c_str());
  };

  // Registration is where cuFile decides whether THIS file can take the
  // direct path. With compatibility mode off, a file it cannot serve directly
  // is refused here, and that refusal is the Error the issue asks for.
  CUfileDescr_t descr{};
  descr.handle.fd = fd;
  descr.type = CU_FILE_HANDLE_TYPE_OPAQUE_FD;
  CUfileError_t ce = cf.handleRegister(&fh, &descr);
  if (ce.err != CU_FILE_SUCCESS) {
    fh = nullptr;
    release();
    t.machineryError = "cuFileHandleRegister refused " + file + ": " + cfErr(ce) +
                       " — the direct path is unavailable for this file (filesystem, mount or device), and this runner "
                       "does not fall back to a bounce buffer";
    return finish();
  }

  if (cudaMalloc(&bufW, cfg.sizeBytes) != cudaSuccess || cudaMalloc(&bufR, cfg.sizeBytes) != cudaSuccess ||
      cudaMalloc(&dCounters, 2 * sizeof(unsigned long long)) != cudaSuccess) {
    cudaGetLastError();
    release();
    t.machineryError = "could not allocate 2 x " + std::to_string(cfg.sizeBytes >> 20) + " MiB of GPU memory";
    return finish();
  }
  if ((ce = cf.bufRegister(bufW, cfg.sizeBytes, 0)).err != CU_FILE_SUCCESS) {
    release();
    t.machineryError = "cuFileBufRegister: " + cfErr(ce) + " (BAR1 too small for GDS_SIZE_MB?)";
    return finish();
  }
  regW = true;
  if ((ce = cf.bufRegister(bufR, cfg.sizeBytes, 0)).err != CU_FILE_SUCCESS) {
    release();
    t.machineryError = "cuFileBufRegister: " + cfErr(ce) + " (BAR1 too small for GDS_SIZE_MB?)";
    return finish();
  }
  regR = true;

  const std::uint64_t words = cfg.sizeBytes / 4;
  const int blocks = std::min(65535, std::max(1, props.multiProcessorCount * 8));
  const double deadline = nowSeconds() + static_cast<double>(windowSeconds);
  const std::uint32_t dev = static_cast<std::uint32_t>(index);

  // The FIRST pass always completes: absence of a fault over a partial pass is
  // not a pass. A pass is seconds on NVMe.
  for (std::uint32_t pass = 0;; ++pass) {
    fillKernel<<<blocks, 256>>>(bufW, words, cfg.seed, pass, dev);
    cudaError_t e = cudaDeviceSynchronize();
    if (e != cudaSuccess) {
      t.machineryError = std::string("fill kernel: ") + cudaGetErrorString(e);
      break;
    }

    double wSec = 0, rSec = 0;
    if (!transfer(cf, fh, bufW, cfg, true, &r->writeLat, &wSec, &t)) break;
    // Durability is part of the write: the bandwidth is to storage, not to a
    // controller cache that has not yet promised anything.
    const double syncStart = nowSeconds();
    if (fdatasync(fd) != 0) {
      if (errno == EIO) ++t.ioErrors;
      t.machineryError = std::string("fdatasync: ") + std::strerror(errno);
      break;
    }
    wSec += nowSeconds() - syncStart;

    if (pass == 0 && cfg.injectFaults > 0) {
      std::string err;
      if (!injectFaults(fd, cfg, &err)) {
        t.machineryError = err;
        break;
      }
    }

    // A different buffer, poisoned first, so a read that moved nothing cannot
    // verify against the data the write left behind.
    unsigned long long reset[2] = {0, ~0ULL};
    if ((e = cudaMemset(bufR, 0xA5, cfg.sizeBytes)) != cudaSuccess ||
        (e = cudaMemcpy(dCounters, reset, sizeof(reset), cudaMemcpyHostToDevice)) != cudaSuccess ||
        (e = cudaDeviceSynchronize()) != cudaSuccess) {
      t.machineryError = std::string("poisoning the read buffer: ") + cudaGetErrorString(e);
      break;
    }
    if (!transfer(cf, fh, bufR, cfg, false, &r->readLat, &rSec, &t)) break;

    verifyKernel<<<blocks, 256>>>(bufR, words, cfg.seed, pass, dev, dCounters);
    unsigned long long host[2] = {0, 0};
    if ((e = cudaDeviceSynchronize()) != cudaSuccess ||
        (e = cudaMemcpy(host, dCounters, sizeof(host), cudaMemcpyDeviceToHost)) != cudaSuccess) {
      t.machineryError = std::string("verify kernel: ") + cudaGetErrorString(e);
      break;
    }
    gds::Check hc;
    std::string err;
    if (!hostVerify(fd, cfg, pass, dev, &hc, &err)) {
      t.machineryError = err;
      break;
    }

    t.gpuMiscompares += host[0];
    t.hostMiscompares += hc.miscompares;
    if (!r->haveFirst && host[0] > 0) {
      r->haveFirst = true;
      r->firstOffset = host[1] * 4;
      r->firstSide = "gpu";
    } else if (!r->haveFirst && hc.haveFirst) {
      r->haveFirst = true;
      r->firstOffset = hc.firstWord * 4;
      r->firstSide = "host";
    }
    const double wGBs = gds::gbPerSecond(cfg.sizeBytes, wSec), rGBs = gds::gbPerSecond(cfg.sizeBytes, rSec);
    r->writeGBsMin = r->writeGBsMin < 0 ? wGBs : std::min(r->writeGBsMin, wGBs);
    r->readGBsMin = r->readGBsMin < 0 ? rGBs : std::min(r->readGBsMin, rGBs);
    r->verifiedBytes += cfg.sizeBytes;
    t.passes = static_cast<long>(pass) + 1;
    std::fprintf(stderr, "# gpudirect-storage device %d: pass %u write %.2f GB/s read %.2f GB/s\n", index, pass + 1,
                 wGBs, rGBs);
    if (nowSeconds() >= deadline) break;
  }

  release();
  finish();
}

devices::DeviceReport toReport(const DeviceResult &r) {
  devices::DeviceReport rep;
  rep.index = r.index;
  rep.busId = r.busId;
  rep.name = r.name;
  rep.computeCap = r.computeCap;
  rep.identityRead = r.identityRead;
  rep.values["gds_write_bandwidth_gbs"] = r.writeGBsMin;
  rep.values["gds_read_bandwidth_gbs"] = r.readGBsMin;
  rep.values["gds_write_latency_us"] = r.writeLat.mean();
  rep.values["gds_write_p99_latency_us"] = r.writeLat.percentile(99);
  rep.values["gds_read_latency_us"] = r.readLat.mean();
  rep.values["gds_read_p99_latency_us"] = r.readLat.percentile(99);
  rep.values["gds_miscompares"] = static_cast<double>(r.tally.gpuMiscompares);
  rep.values["gds_host_miscompares"] = static_cast<double>(r.tally.hostMiscompares);
  rep.values["gds_io_errors"] = static_cast<double>(r.tally.ioErrors);
  rep.values["gds_verified_gb"] = static_cast<double>(r.verifiedBytes) / 1e9;
  rep.values["gds_passes"] = static_cast<double>(r.tally.passes);
  return rep;
}

// marker is always one of the four literals, so the skip marker is greppable
// (runners/pins_test.go reads it) and never composed.
int wholeRun(const char *marker, int code, const std::string &why) {
  std::printf("%s: %s\n", marker, burnin::devices::sanitizeValue(why).c_str());
  return code;
}

}  // namespace

int main() {
  // ── configuration ─────────────────────────────────────────────────────────
  const gds::EnvLookup env = [](const char *n) -> const char * { return std::getenv(n); };
  const gds::ConfigResult parsed = gds::parseConfig(env);
  if (!parsed.ok) return wholeRun("GPUDIRECT_STORAGE_ERROR", gds::kExitError, parsed.error);
  const gds::Config &cfg = parsed.cfg;

  // ── how many devices ──────────────────────────────────────────────────────
  int visible = 0;
  const cudaError_t countErr = cudaGetDeviceCount(&visible);
  if (countErr != cudaSuccess && countErr != cudaErrorNoDevice) {
    return wholeRun("GPUDIRECT_STORAGE_ERROR", gds::kExitError, std::string("cudaGetDeviceCount: ") + cudaGetErrorString(countErr));
  }
  if (countErr == cudaErrorNoDevice) visible = 0;
  const devices::Budget budget =
      devices::parseBudget(std::getenv("BURNIN_RESOURCE_LIMITS"), devices::nvidiaResources());
  const devices::Plan plan = devices::planIteration(visible, budget, devices::parseExpected(std::getenv(devices::kExpectedEnv)));
  if (plan.outcome == devices::Plan::Fail) return wholeRun("GPUDIRECT_STORAGE_FAIL", gds::kExitFail, plan.message);
  if (plan.outcome == devices::Plan::Skip) return wholeRun("GPUDIRECT_STORAGE_SKIP", gds::kExitSkip, plan.message);
  if (plan.outcome == devices::Plan::Error) return wholeRun("GPUDIRECT_STORAGE_ERROR", gds::kExitError, plan.message);

  // ── space, before anything is written ────────────────────────────────────
  struct statvfs vfs {};
  if (statvfs(cfg.path.c_str(), &vfs) != 0) {
    return wholeRun("GPUDIRECT_STORAGE_ERROR", gds::kExitError, "statvfs " + cfg.path + ": " + std::strerror(errno));
  }
  const std::string space = gds::spaceRefusal(static_cast<std::uint64_t>(vfs.f_bavail) * vfs.f_frsize,
                                              cfg.sizeBytes, plan.count);
  if (!space.empty()) return wholeRun("GPUDIRECT_STORAGE_ERROR", gds::kExitError, space);

  // ── the host's cuFile, with the bounce buffer switched off ──────────────
  CuFile cf;
  std::string err;
  if (!loadCuFile(cfg.libcufile, &cf, &err)) return wholeRun("GPUDIRECT_STORAGE_ERROR", gds::kExitError, err);

  gds::DriverFacts facts;
  facts.forceCompatEnv = gds::forceCompatFromEnv(env);
  if (cf.setBool != nullptr) {
    // Staged before the driver opens, which is when cuFile applies them. A
    // failure is not fatal here: the properties read after open decide.
    cf.setBool(CUFILE_PARAM_PROPERTIES_ALLOW_COMPAT_MODE, false);
    cf.setBool(CUFILE_PARAM_FORCE_COMPAT_MODE, false);
  }
  CUfileError_t ce = cf.driverOpen();
  if (ce.err != CU_FILE_SUCCESS) {
    return wholeRun("GPUDIRECT_STORAGE_ERROR", gds::kExitError,
                    "cuFileDriverOpen: " + cfErr(ce) +
                        " — the GPUDirect Storage driver path is unavailable on this node (is nvidia-fs loaded and "
                        "/dev/nvidia-fs* mounted into the pod, or the kernel built with PCI P2PDMA?)");
  }
  CUfileDrvProps_t props{};
  facts.propsRead = cf.getProperties(&props).err == CU_FILE_SUCCESS;
  facts.statusFlags = props.nvfs.dstatusflags;
  facts.controlFlags = props.nvfs.dcontrolflags;
  if (cf.getBool != nullptr) {
    bool v = false;
    if (cf.getBool(CUFILE_PARAM_FORCE_COMPAT_MODE, &v).err == CU_FILE_SUCCESS) {
      facts.forceCompatKnown = true;
      facts.forceCompat = v;
    }
  }
  const std::string refusal = gds::directPathRefusal(facts);
  if (!refusal.empty()) {
    cf.driverClose();
    return wholeRun("GPUDIRECT_STORAGE_ERROR", gds::kExitError, refusal);
  }

  // Sequential by default: the devices share the storage, so concurrent
  // passes would report each device's SHARE of the drive, and the floor would
  // describe the split rather than any device's path. `all` is the
  // contention test, on request.
  const char *concEnv = std::getenv("BURNIN_DEVICE_CONCURRENCY");
  const devices::ConcurrencyChoice conc = devices::resolveConcurrency(concEnv, devices::Concurrency::Sequential);
  const long windowS = devices::deviceWindowSeconds(cfg.durationSeconds, plan.count, conc.mode);

  std::printf("duration_requested_s=%ld\n", cfg.durationSeconds);
  std::printf("gds_size_mib=%llu\n", static_cast<unsigned long long>(cfg.sizeBytes >> 20));
  std::printf("gds_io_kib=%llu\n", static_cast<unsigned long long>(cfg.ioBytes >> 10));
  std::printf("gds_seed=%u\n", cfg.seed);
  std::printf("gds_backends=%s\n", burnin::devices::sanitizeValue(gds::directModes(facts.statusFlags)).c_str());
  std::printf("gds_nvfs_version=%u.%u\n", props.nvfs.major_version, props.nvfs.minor_version);
  if (cf.getVersion != nullptr) {
    int v = 0;
    if (cf.getVersion(&v).err == CU_FILE_SUCCESS) std::printf("cufile_version=%d\n", v);
  }
  std::printf("faults_injected=%ld\n", cfg.injectFaults);
  if (!conc.recognised) {
    std::printf("config_warnings=BURNIN_DEVICE_CONCURRENCY=\"%s\" is neither \"all\" nor \"sequential\"; using sequential\n",
                burnin::devices::sanitizeValue(concEnv).c_str());
  }
  if (cfg.injectFaults > 0) {
    std::printf("# GDS_INJECT_FAULTS=%ld corrupted the file on purpose; this run is a self-test of the detector "
                "and is NOT a verdict about this hardware\n",
                cfg.injectFaults);
  }

  // ── run ─────────────────────────────────────────────────────────────────
  std::vector<DeviceResult> results(plan.count);
  if (conc.mode == devices::Concurrency::All) {
    std::vector<std::thread> threads;
    for (int i = 0; i < plan.count; ++i) {
      threads.emplace_back(runDevice, i, std::cref(cf), std::cref(cfg), windowS, &results[i]);
    }
    for (auto &t : threads) t.join();
  } else {
    for (int i = 0; i < plan.count; ++i) runDevice(i, cf, cfg, windowS, &results[i]);
  }
  cf.driverClose();

  // ── report ──────────────────────────────────────────────────────────────
  for (const auto &r : results) {
    if (r.index != 0) continue;
    if (!r.name.empty()) std::printf("gpu_name=%s\n", burnin::devices::sanitizeValue(r.name).c_str());
    if (!r.computeCap.empty()) std::printf("compute_cap=%s\n", burnin::devices::sanitizeValue(r.computeCap).c_str());
    if (!r.busId.empty()) std::printf("pci_bus_id=%s\n", burnin::devices::sanitizeValue(r.busId).c_str());
  }

  // Only devices with a complete pass report a bandwidth: a number from a
  // partial pass is not a floor of anything.
  std::vector<devices::DeviceReport> reports;
  for (const auto &r : results) {
    if (r.tally.passes > 0) reports.push_back(toReport(r));
  }
  static const std::vector<devices::FoldRule> kDeviceFold = {
      {"gds_write_bandwidth_gbs", devices::Fold::Min},
      {"gds_read_bandwidth_gbs", devices::Fold::Min},
      {"gds_write_latency_us", devices::Fold::Max},
      {"gds_write_p99_latency_us", devices::Fold::Max},
      {"gds_read_latency_us", devices::Fold::Max},
      {"gds_read_p99_latency_us", devices::Fold::Max},
      {"gds_miscompares", devices::Fold::Sum},
      {"gds_host_miscompares", devices::Fold::Sum},
      {"gds_io_errors", devices::Fold::Sum},
      {"gds_verified_gb", devices::Fold::Sum},
      {"gds_passes", devices::Fold::Min},
  };
  const devices::Folded folded = devices::fold(reports, kDeviceFold, "gds_read_bandwidth_gbs");
  auto printFolded = [&](const char *key, const char *fmt) {
    if (auto it = folded.values.find(key); it != folded.values.end()) std::printf(fmt, key, it->second);
  };
  printFolded("gds_write_bandwidth_gbs", "%s=%.3f\n");
  printFolded("gds_read_bandwidth_gbs", "%s=%.3f\n");
  printFolded("gds_write_latency_us", "%s=%.1f\n");
  printFolded("gds_write_p99_latency_us", "%s=%.1f\n");
  printFolded("gds_read_latency_us", "%s=%.1f\n");
  printFolded("gds_read_p99_latency_us", "%s=%.1f\n");
  printFolded("gds_miscompares", "%s=%.0f\n");
  printFolded("gds_host_miscompares", "%s=%.0f\n");
  // gds_io_errors is the one finding a device can make without completing a
  // pass (an EIO ends the device's run), so it is totalled over EVERY device
  // rather than folded over the measured ones: an EIO must never be dropped
  // because it was what stopped the pass.
  {
    std::uint64_t ioTotal = 0;
    for (const auto &r : results) ioTotal += r.tally.ioErrors;
    if (!reports.empty() || ioTotal > 0) std::printf("gds_io_errors=%llu\n", static_cast<unsigned long long>(ioTotal));
  }
  printFolded("gds_verified_gb", "%s=%.3f\n");
  printFolded("gds_passes", "%s=%.0f\n");

  for (const auto &r : results) {
    if (!r.haveFirst) continue;
    std::printf("gds_first_fault_device=%d\n", r.index);
    std::printf("gds_first_fault_offset=0x%llx\n", static_cast<unsigned long long>(r.firstOffset));
    std::printf("gds_first_fault_side=%s\n", burnin::devices::sanitizeValue(r.firstSide).c_str());
    break;
  }

  devices::printFold(stdout, reports, visible, windowS, conc.mode, folded, /*spreads=*/{}, /*underMig=*/false);
  if (reports.size() > 1) std::fputs(devices::renderPerDeviceArtifact(reports).c_str(), stdout);

  std::vector<int> codes;
  for (const auto &r : results) codes.push_back(r.exitCode);
  const int combined = devices::combineExitCodes(codes);
  if (combined == gds::kExitPass) {
    std::printf("GPUDIRECT_STORAGE_PASS\n");
    return gds::kExitPass;
  }
  std::string reasons;
  for (const auto &r : results) {
    if (r.exitCode == combined && !r.reason.empty()) {
      reasons += (reasons.empty() ? "" : "; ") + ("device " + std::to_string(r.index) + ": " + r.reason);
    }
  }
  if (reasons.empty()) reasons = "no device could be measured";
  const char *marker = combined == gds::kExitFail   ? "GPUDIRECT_STORAGE_FAIL"
                       : combined == gds::kExitSkip ? "GPUDIRECT_STORAGE_SKIP"
                                                    : "GPUDIRECT_STORAGE_ERROR";
  return wholeRun(marker, combined, reasons);
}
