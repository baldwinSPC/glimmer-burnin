// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package runners

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/baldwinSPC/glimmer-burnin/pkg/runner"
)

// gpudirect-storage on the host harness (hostharness_test.go). The runner is
// compiled against cufile.h only and dlopens the host's libcufile, so the
// stand-ins are a cufile.h declaring that ABI (cufileHeaderSource) and a
// libcufile built from fakeCufileSource, which moves bytes between the
// "device" buffer (host memory, under the CUDA stand-in) and the file with
// plain pread/pwrite, and answers the faults FAKE_CUFILE names.
//
// The fill kernel never runs here, so the file the stand-in writes holds
// zeros, not the pattern: the runner's independent host-side O_DIRECT read
// finds every word wrong, and a run that gets that far Fails. Every case
// either stops it earlier or is that Fail; none may Pass.
//
// GDS_PATH is {odirect}, a directory seen to take O_DIRECT I/O
// (hostharness_odirect_test.go), not the case's TMPDIR: on a CI runner whose
// TMPDIR refuses it, the rows that need a completed write stopped at the first
// cuFileWrite before their fault fired.
func init() {
	measurands := []string{"gds_write_bandwidth_gbs", "gds_read_bandwidth_gbs", "gds_write_latency_us",
		"gds_write_p99_latency_us", "gds_read_latency_us", "gds_read_p99_latency_us", "gds_miscompares",
		"gds_host_miscompares", "gds_io_errors", "gds_verified_gb", "gds_passes"}
	fail := []runner.Verdict{runner.VerdictFail}
	registerHostRunner(hostRunner{
		dir: "gpudirect-storage", kind: "gpudirect-storage", sources: []string{"gpudirect_storage.cu"},
		shimExtra:  gdsShimExtra,
		extraFiles: map[string]string{"cufile.h": cufileHeaderSource},
		env: map[string]string{"GDS_PATH": oDirectVar, "GDS_LIBCUFILE": "{dir}/cufile/libcufile.so.0",
			"GDS_SIZE_MB": "1", "GDS_IO_KB": "64"},
		cases: []hostCase{
			{
				id: caseNoDevice, name: "no device with a GPU allocated",
				env:  map[string]string{"FAKE_NVML_BUSES": ""},
				want: onlyError, marker: `^GPUDIRECT_STORAGE_ERROR: `,
			},
			{
				id: caseNoDevice, name: "no device and none allocated",
				env:  map[string]string{"FAKE_NVML_BUSES": "", "BURNIN_RESOURCE_LIMITS": unsetEnv},
				want: []runner.Verdict{runner.VerdictSkip}, marker: `^GPUDIRECT_STORAGE_SKIP: `,
			},
			{
				id: caseFewerDevices, name: "two GPUs allocated, one visible",
				env:   map[string]string{"BURNIN_RESOURCE_LIMITS": "nvidia.com/gpu=2"},
				setup: fakeCufile,
				want:  errorOrFail, marker: `^GPUDIRECT_STORAGE_(ERROR|FAIL): `,
			},
			{
				id: caseToolNotFound, name: "no libcufile mounted from the host",
				want: onlyError, marker: `^GPUDIRECT_STORAGE_ERROR: the host's libcufile is not at `,
			},
			{
				id: caseToolNotFound, name: "the GPUDirect Storage driver path is not loaded",
				env:   map[string]string{"FAKE_CUFILE": "open-fails"},
				setup: fakeCufile,
				want:  onlyError, marker: `^GPUDIRECT_STORAGE_ERROR: cuFileDriverOpen: `,
			},
			{
				id: caseToolNotFound, name: "no CUDA driver library on the node",
				env:   map[string]string{"CUDASHIM_DRIVER": "missing"},
				setup: fakeCufile,
				want:  onlyError, marker: `^GPUDIRECT_STORAGE_ERROR: cudaGetDeviceCount`,
			},
			{
				id: caseCounterUnreadable, name: "the driver's properties cannot be read",
				env:   map[string]string{"FAKE_CUFILE": "props-fail"},
				setup: fakeCufile,
				want:  onlyError, marker: `^GPUDIRECT_STORAGE_ERROR: cuFileDriverGetProperties failed`,
			},
			{
				id: caseFaultMidWindow, name: "cuFileWrite answers EIO",
				env:   map[string]string{"FAKE_CUFILE": "eio-write"},
				setup: fakeCufile,
				want:  fail, marker: `^GPUDIRECT_STORAGE_FAIL: .*1 I/O error`,
				positive: []string{"gds_io_errors"},
			},
			{
				id: caseFaultMidWindow, name: "the fill kernel faults",
				env:   map[string]string{"CUDASHIM_FAULT": "illegal-address"},
				setup: fakeCufile,
				want:  onlyError, marker: `^GPUDIRECT_STORAGE_ERROR: .*fill kernel`,
			},
			{
				id: caseFaultMidWindow, name: "what reached storage is not what the device wrote",
				setup: fakeCufile,
				want:  fail, marker: `^GPUDIRECT_STORAGE_FAIL: .*wrong read back by the host`,
				positive: []string{"gds_host_miscompares"},
			},
			{
				id: caseTruncatedOutput, name: "cuFileRead comes back short",
				env:   map[string]string{"FAKE_CUFILE": "short-read"},
				setup: fakeCufile,
				want:  onlyError, marker: `^GPUDIRECT_STORAGE_ERROR: .*cuFileRead at offset 0 moved \d+ of \d+ bytes`,
			},
			{
				id: caseTimeout, name: "a cuFileWrite that never returns",
				env:      map[string]string{"FAKE_CUFILE": "hang-write"},
				setup:    fakeCufile,
				deadline: 10 * time.Second,
				want:     onlyError,
			},
			{
				id: caseSIGTERM, name: "SIGTERM while a transfer is in flight",
				env:    map[string]string{"FAKE_CUFILE": "hang-write", "BURNIN_DURATION_SECONDS": "60"},
				setup:  fakeCufile,
				during: sigtermAfter(1500 * time.Millisecond),
				want:   onlyError,
			},
		},
	}, measurands...)
	declareNotApplicable("gpudirect-storage", caseTelemetryMissing,
		"samples no telemetry: cuFile's own transfers and the two read-backs are the whole measurement")
}

// fakeCufile builds the stand-in libcufile at {dir}/cufile/libcufile.so.0.
func fakeCufile(t *testing.T, c *caseDirs) {
	t.Helper()
	src := c.file(t, "fake_cufile.cc", fakeCufileSource)
	hdr := filepath.Join(c.dir, "cufile-include")
	writeFile(t, filepath.Join(hdr, "cufile.h"), cufileHeaderSource)
	buildCxx(t, compiler(t), nil, filepath.Join(c.dir, "cufile", "libcufile.so.0"),
		"-std=c++17", "-shared", "-fPIC", "-I", hdr, src)
}

// gdsShimExtra: O_DIRECT and fdatasync are Linux's; on a developer's macOS
// build they are a plain open and fsync, which change nothing the cases look
// at. Never on the linux CI host.
const gdsShimExtra = `#pragma once
#if defined(__APPLE__)
#ifndef O_DIRECT
#define O_DIRECT 0
#endif
inline int fdatasync(int fd) { return fsync(fd); }
#endif
`

// cufileHeaderSource is the slice of cufile.h's ABI the runner compiles
// against: the types, the enumerators gds_plan.h restates (same values), and
// the entry points it resolves with dlsym.
const cufileHeaderSource = `// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.
// A host stand-in for cufile.h (runners/hostharness_gpudirectstorage_test.go).
#pragma once
#include <sys/types.h>
#ifdef __cplusplus
extern "C" {
#endif
typedef enum CUfileOpError {
  CU_FILE_SUCCESS = 0,
  CU_FILE_DRIVER_NOT_INITIALIZED = 5001,
  CU_FILE_INVALID_VALUE = 5002,
  CU_FILE_IO_NOT_SUPPORTED = 5016,
  CU_FILE_INTERNAL_ERROR = 5030,
} CUfileOpError;
typedef int CUresult;
typedef struct CUfileError { CUfileOpError err; CUresult cu_err; } CUfileError_t;
#define IS_CUDA_ERR(e) ((e).cu_err != 0)
enum CUfileDriverStatusFlags {
  CU_FILE_LUSTRE_SUPPORTED = 0,
  CU_FILE_NVME_SUPPORTED = 4,
  CU_FILE_NVMEOF_SUPPORTED = 5,
  CU_FILE_NVME_P2P_SUPPORTED = 11,
};
enum CUfileDriverControlFlags { CU_FILE_USE_POLL_MODE = 0, CU_FILE_ALLOW_COMPAT_MODE = 1 };
typedef enum CUfileFileHandleType { CU_FILE_HANDLE_TYPE_OPAQUE_FD = 1 } CUfileFileHandleType;
typedef struct CUfileDescr {
  CUfileFileHandleType type;
  union { int fd; void *handle; } handle;
  const void *fs_ops;
} CUfileDescr_t;
typedef void *CUfileHandle_t;
typedef struct CUfileDrvProps {
  struct {
    unsigned int major_version, minor_version;
    size_t poll_thresh_size, max_direct_io_size;
    unsigned int dstatusflags, dcontrolflags;
  } nvfs;
  unsigned int fflags, max_device_cache_size, per_buffer_cache_size, max_device_pinned_mem_size;
  unsigned int max_batch_io_size, max_batch_io_timeout_msecs;
} CUfileDrvProps_t;
typedef enum CUFileSizeTConfigParameter_t { CUFILE_PARAM_PROPERTIES_MAX_DIRECT_IO_SIZE_KB = 0 } CUFileSizeTConfigParameter_t;
typedef enum CUFileBoolConfigParameter_t {
  CUFILE_PARAM_PROPERTIES_USE_POLL_MODE = 0,
  CUFILE_PARAM_PROPERTIES_ALLOW_COMPAT_MODE = 1,
  CUFILE_PARAM_FORCE_COMPAT_MODE = 2,
} CUFileBoolConfigParameter_t;

CUfileError_t cuFileDriverOpen(void);
CUfileError_t cuFileDriverClose(void);
CUfileError_t cuFileDriverClose_v2(void);
CUfileError_t cuFileDriverGetProperties(CUfileDrvProps_t *props);
CUfileError_t cuFileHandleRegister(CUfileHandle_t *fh, CUfileDescr_t *descr);
void cuFileHandleDeregister(CUfileHandle_t fh);
CUfileError_t cuFileBufRegister(const void *buf, size_t length, int flags);
CUfileError_t cuFileBufDeregister(const void *buf);
ssize_t cuFileRead(CUfileHandle_t fh, void *buf, size_t size, off_t fileOffset, off_t bufOffset);
ssize_t cuFileWrite(CUfileHandle_t fh, const void *buf, size_t size, off_t fileOffset, off_t bufOffset);
CUfileError_t cuFileGetVersion(int *version);
CUfileError_t cuFileSetParameterBool(CUFileBoolConfigParameter_t param, bool value);
CUfileError_t cuFileGetParameterBool(CUFileBoolConfigParameter_t param, bool *value);
#ifdef __cplusplus
}
static inline const char *cufileop_status_error(CUfileOpError e) {
  switch (e) {
    case CU_FILE_SUCCESS: return "cufile success";
    case CU_FILE_DRIVER_NOT_INITIALIZED: return "nvidia-fs driver is not loaded";
    case CU_FILE_IO_NOT_SUPPORTED: return "operation not supported";
    default: return "cufile internal error";
  }
}
#endif
`

// fakeCufileSource is the stand-in libcufile. FAKE_CUFILE, read at call time:
//
//	ok (default)  a direct NVMe path; transfers move bytes with pread/pwrite
//	open-fails    cuFileDriverOpen answers that nvidia-fs is not loaded
//	props-fail    cuFileDriverGetProperties fails
//	eio-write     every cuFileWrite fails with EIO
//	short-read    every cuFileRead moves half of what it was asked
//	hang-write    cuFileWrite never returns
const fakeCufileSource = `// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.
#include <errno.h>
#include <stdlib.h>
#include <string.h>
#include <unistd.h>
#include "cufile.h"

namespace {
bool mode(const char *want) {
  const char *v = getenv("FAKE_CUFILE");
  return v != nullptr && strcmp(v, want) == 0;
}
CUfileError_t ok() { return CUfileError_t{CU_FILE_SUCCESS, 0}; }
CUfileError_t bad(CUfileOpError e) { return CUfileError_t{e, 0}; }
struct Handle { int fd; };
} // namespace

extern "C" {
CUfileError_t cuFileDriverOpen(void) { return mode("open-fails") ? bad(CU_FILE_DRIVER_NOT_INITIALIZED) : ok(); }
CUfileError_t cuFileDriverClose_v2(void) { return ok(); }
CUfileError_t cuFileDriverClose(void) { return ok(); }
CUfileError_t cuFileDriverGetProperties(CUfileDrvProps_t *p) {
  if (mode("props-fail")) return bad(CU_FILE_INTERNAL_ERROR);
  memset(p, 0, sizeof(*p));
  p->nvfs.major_version = 2;
  p->nvfs.minor_version = 17;
  p->nvfs.dstatusflags = 1u << CU_FILE_NVME_SUPPORTED;
  return ok();
}
CUfileError_t cuFileHandleRegister(CUfileHandle_t *fh, CUfileDescr_t *d) {
  *fh = new Handle{d->handle.fd};
  return ok();
}
void cuFileHandleDeregister(CUfileHandle_t fh) { delete static_cast<Handle *>(fh); }
CUfileError_t cuFileBufRegister(const void *, size_t, int) { return ok(); }
CUfileError_t cuFileBufDeregister(const void *) { return ok(); }
ssize_t cuFileWrite(CUfileHandle_t fh, const void *buf, size_t n, off_t off, off_t bufOff) {
  if (mode("hang-write")) for (;;) sleep(1);
  if (mode("eio-write")) {
    errno = EIO;
    return -1;
  }
  return pwrite(static_cast<Handle *>(fh)->fd, static_cast<const char *>(buf) + bufOff, n, off);
}
ssize_t cuFileRead(CUfileHandle_t fh, void *buf, size_t n, off_t off, off_t bufOff) {
  if (mode("short-read")) n /= 2;
  return pread(static_cast<Handle *>(fh)->fd, static_cast<char *>(buf) + bufOff, n, off);
}
CUfileError_t cuFileGetVersion(int *v) {
  *v = 1170;
  return ok();
}
CUfileError_t cuFileSetParameterBool(CUFileBoolConfigParameter_t, bool) { return ok(); }
CUfileError_t cuFileGetParameterBool(CUFileBoolConfigParameter_t, bool *v) {
  *v = false;
  return ok();
}
}
`
