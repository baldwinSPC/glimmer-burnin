// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

//go:build cgo && (linux || darwin)

package nvml

/*
#cgo linux LDFLAGS: -ldl
#include <dlfcn.h>
#include <stdint.h>
#include <stdlib.h>

// The entry points are called through void* so this file needs no nvml.h
// (runners/common/nvml_dynamic.h gives the reason). A device handle crosses
// into Go as uintptr_t, never as a pointer: it is an opaque value NVML owns,
// and Go's stack copier rejects an unsafe.Pointer holding a small integer,
// which is what a fake library's handles are.

static int gb_call_v(void *f) { return ((int (*)(void))f)(); }
static const char *gb_call_errstr(void *f, int r) { return ((const char *(*)(int))f)(r); }
static int gb_call_bypci(void *f, const char *id, uintptr_t *d) {
	void *p = 0;
	int rc = ((int (*)(const char *, void **))f)(id, &p);
	*d = (uintptr_t)p;
	return rc;
}
static int gb_call_u(void *f, uintptr_t d, unsigned int *v) {
	return ((int (*)(void *, unsigned int *))f)((void *)d, v);
}
static int gb_call_i_u(void *f, uintptr_t d, int t, unsigned int *v) {
	return ((int (*)(void *, int, unsigned int *))f)((void *)d, t, v);
}
static int gb_call_u_u(void *f, uintptr_t d, unsigned int *a, unsigned int *b) {
	return ((int (*)(void *, unsigned int *, unsigned int *))f)((void *)d, a, b);
}
static int gb_call_ecc(void *f, uintptr_t d, int type, int counter, unsigned long long *v) {
	return ((int (*)(void *, int, int, unsigned long long *))f)((void *)d, type, counter, v);
}
static int gb_call_remap(void *f, uintptr_t d, unsigned int *c, unsigned int *u, unsigned int *p, unsigned int *x) {
	return ((int (*)(void *, unsigned int *, unsigned int *, unsigned int *, unsigned int *))f)((void *)d, c, u, p, x);
}

// nvmlFieldValue_t. Field order and types are ABI, as in
// runners/common/nvml_dynamic.h.
typedef struct {
	unsigned int field, scope;
	long long timestamp, latency_us;
	int type, rc;
	union { double d; int i; unsigned int u; unsigned long ul; unsigned long long ull; long long ll; unsigned short us; } v;
} gb_field_value;
_Static_assert(sizeof(gb_field_value) == 40, "nvmlFieldValue_t is 40 bytes on LP64");

// gb_call_field reads one field and returns the call's nvmlReturn_t, else the
// field's. rc starts as NVML_ERROR_UNKNOWN, so a field the library left alone
// is a failed read; so is a value type this function does not decode.
static int gb_call_field(void *f, uintptr_t d, unsigned int field, double *out) {
	gb_field_value v = {0};
	v.field = field;
	v.rc = 999;
	int rc = ((int (*)(void *, int, gb_field_value *))f)((void *)d, 1, &v);
	if (rc != 0) return rc;
	if (v.rc != 0) return v.rc;
	switch (v.type) {
	case 0: *out = v.v.d; return 0;
	case 1: *out = v.v.u; return 0;
	case 2: *out = (double)v.v.ul; return 0;
	case 3: *out = (double)v.v.ull; return 0;
	case 4: *out = (double)v.v.ll; return 0;
	case 5: *out = v.v.i; return 0;
	case 6: *out = v.v.us; return 0;
	}
	return 999;
}
*/
import "C"

import (
	"fmt"
	"strings"
	"sync"
	"unsafe"
)

// NVML's published ABI values (nvml.h), not values this package chooses.
const (
	temperatureGPU     = 0  // NVML_TEMPERATURE_GPU
	memErrCorrected    = 0  // NVML_MEMORY_ERROR_TYPE_CORRECTED
	memErrUncorrected  = 1  // NVML_MEMORY_ERROR_TYPE_UNCORRECTED
	volatileEccCounter = 0  // NVML_VOLATILE_ECC
	fieldMemoryTemp    = 82 // NVML_FI_DEV_MEMORY_TEMP
)

// libCandidates is tried in order: the SONAME the container toolkit injects,
// then the bare name a hand-built image with a dev symlink has. A test
// replaces it with the path of a stand-in library.
var libCandidates = []string{"libnvidia-ml.so.1", "libnvidia-ml.so"}

func systemLib() Lib { return &dlLib{} }

// dlLib is libnvidia-ml resolved with dlopen/dlsym.
type dlLib struct {
	mu     sync.Mutex
	handle unsafe.Pointer
	inited bool

	init, errstr, byPCI                        unsafe.Pointer
	temp, power, eccMode, eccTotal, remap      unsafe.Pointer
	fields                                     unsafe.Pointer
	pcieGen, pcieGenMax, pcieWidth, pcieWidMax unsafe.Pointer
}

func (l *dlLib) sym(names ...string) unsafe.Pointer {
	for _, n := range names {
		cs := C.CString(n)
		p := C.dlsym(l.handle, cs)
		C.free(unsafe.Pointer(cs))
		if p != nil {
			return p
		}
	}
	return nil
}

// Open loads the library once and calls nvmlInit until it succeeds. A library
// that lacks a required entry point is unloaded and reported, so a later Open
// tries again from the start.
func (l *dlLib) Open() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.inited {
		return nil
	}
	if l.handle == nil {
		var errs []string
		for _, name := range libCandidates {
			cs := C.CString(name)
			h := C.dlopen(cs, C.RTLD_NOW|C.RTLD_LOCAL)
			C.free(unsafe.Pointer(cs))
			if h != nil {
				l.handle = h
				break
			}
			if e := C.dlerror(); e != nil {
				errs = append(errs, C.GoString(e))
			}
		}
		if l.handle == nil {
			return fmt.Errorf("%w: could not load libnvidia-ml.so.1: %s", ErrUnavailable, strings.Join(errs, "; "))
		}
		l.init = l.sym("nvmlInit_v2", "nvmlInit")
		l.byPCI = l.sym("nvmlDeviceGetHandleByPciBusId_v2", "nvmlDeviceGetHandleByPciBusId")
		l.errstr = l.sym("nvmlErrorString")
		l.temp = l.sym("nvmlDeviceGetTemperature")
		l.fields = l.sym("nvmlDeviceGetFieldValues")
		l.power = l.sym("nvmlDeviceGetPowerUsage")
		l.eccMode = l.sym("nvmlDeviceGetEccMode_v2", "nvmlDeviceGetEccMode")
		l.eccTotal = l.sym("nvmlDeviceGetTotalEccErrors_v2", "nvmlDeviceGetTotalEccErrors")
		l.remap = l.sym("nvmlDeviceGetRemappedRows")
		l.pcieGen = l.sym("nvmlDeviceGetCurrPcieLinkGeneration")
		l.pcieGenMax = l.sym("nvmlDeviceGetMaxPcieLinkGeneration")
		l.pcieWidth = l.sym("nvmlDeviceGetCurrPcieLinkWidth")
		l.pcieWidMax = l.sym("nvmlDeviceGetMaxPcieLinkWidth")
		missing := ""
		switch {
		case l.init == nil:
			missing = "nvmlInit_v2"
		case l.byPCI == nil:
			missing = "nvmlDeviceGetHandleByPciBusId_v2"
		}
		if missing != "" {
			C.dlclose(l.handle)
			l.handle = nil
			return fmt.Errorf("%w: libnvidia-ml is loaded but lacks required symbol %s", ErrUnavailable, missing)
		}
	}
	if rc := Return(C.gb_call_v(l.init)); rc != Success {
		return fmt.Errorf("%w: nvmlInit: %s", ErrUnavailable, l.errorString(rc))
	}
	l.inited = true
	return nil
}

func (l *dlLib) errorString(rc Return) string {
	if l.errstr != nil {
		if s := C.gb_call_errstr(l.errstr, C.int(rc)); s != nil {
			if g := C.GoString(s); g != "" {
				return g
			}
		}
	}
	return errorString(rc)
}

func (l *dlLib) ErrorString(rc Return) string { return l.errorString(rc) }

func (l *dlLib) DeviceByPCIBusID(busID string) (Device, Return) {
	cs := C.CString(busID)
	defer C.free(unsafe.Pointer(cs))
	var d C.uintptr_t
	rc := Return(C.gb_call_bypci(l.byPCI, cs, &d))
	return Device(d), rc
}

func (l *dlLib) Temperature(d Device) (uint32, Return) {
	if l.temp == nil {
		return 0, ErrFunctionMiss
	}
	var v C.uint
	rc := Return(C.gb_call_i_u(l.temp, C.uintptr_t(d), temperatureGPU, &v))
	return uint32(v), rc
}

func (l *dlLib) MemoryTemperature(d Device) (float64, Return) {
	if l.fields == nil {
		return 0, ErrFunctionMiss
	}
	var v C.double
	rc := Return(C.gb_call_field(l.fields, C.uintptr_t(d), fieldMemoryTemp, &v))
	return float64(v), rc
}

func (l *dlLib) PowerUsage(d Device) (uint32, Return) { return l.callU(l.power, d) }

func (l *dlLib) EccModeCurrent(d Device) (uint32, Return) {
	if l.eccMode == nil {
		return 0, ErrFunctionMiss
	}
	var cur, pending C.uint
	rc := Return(C.gb_call_u_u(l.eccMode, C.uintptr_t(d), &cur, &pending))
	return uint32(cur), rc
}

func (l *dlLib) VolatileEccTotal(d Device, uncorrected bool) (uint64, Return) {
	if l.eccTotal == nil {
		return 0, ErrFunctionMiss
	}
	typ := memErrCorrected
	if uncorrected {
		typ = memErrUncorrected
	}
	var v C.ulonglong
	rc := Return(C.gb_call_ecc(l.eccTotal, C.uintptr_t(d), C.int(typ), volatileEccCounter, &v))
	return uint64(v), rc
}

func (l *dlLib) RemappedRows(d Device) (pending, failure bool, r Return) {
	if l.remap == nil {
		return false, false, ErrFunctionMiss
	}
	var corr, unc, p, f C.uint
	rc := Return(C.gb_call_remap(l.remap, C.uintptr_t(d), &corr, &unc, &p, &f))
	return p != 0, f != 0, rc
}

func (l *dlLib) PCIeLink(d Device, q PCIeQuery) (uint32, Return) {
	switch q {
	case PCIeGenCurrent:
		return l.callU(l.pcieGen, d)
	case PCIeGenMax:
		return l.callU(l.pcieGenMax, d)
	case PCIeWidthCurrent:
		return l.callU(l.pcieWidth, d)
	case PCIeWidthMax:
		return l.callU(l.pcieWidMax, d)
	}
	return 0, ErrFunctionMiss
}

func (l *dlLib) callU(f unsafe.Pointer, d Device) (uint32, Return) {
	if f == nil {
		return 0, ErrFunctionMiss
	}
	var v C.uint
	rc := Return(C.gb_call_u(f, C.uintptr_t(d), &v))
	return uint32(v), rc
}
