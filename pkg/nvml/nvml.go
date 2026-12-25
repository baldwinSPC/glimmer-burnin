// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

// Package nvml reads NVIDIA device health in process, through libnvidia-ml
// loaded with dlopen at run time (#647).
//
// The node agent used to shell out to nvidia-smi for every reading. In the
// DaemonSet that never worked: the operator image was distroless/static, and a
// host's nvidia-smi is a glibc binary, so NVIDIA telemetry reported
// "nvidia-smi: not on PATH". The agent is now built with cgo on a glibc
// distroless base, which is what lets it dlopen the driver's own
// libnvidia-ml.so.1 (the maintainer's decision of 20 Dec 2026).
//
// The library is never linked. A binary built without cgo, or run on a host
// with no NVIDIA driver, still starts: Reader.Read returns an error that says
// NVML is not available and why, and every caller treats that as "not read",
// never as a zero. It mirrors runners/common/nvml_dynamic.h, the C++ runners'
// loader: the entry points are declared here rather than taken from nvml.h,
// and the constants are NVML's published ABI values.
//
// Lib is the seam. Production is the dlopen'd library (lib_cgo.go); a test
// hands Reader a fake and drives every outcome without a driver.
package nvml

import (
	"errors"
	"fmt"
	"strings"
	"sync"
)

// Return is an nvmlReturn_t.
type Return int

// The nvmlReturn_t values this package branches on.
const (
	Success            Return = 0
	ErrUninitialized   Return = 1
	ErrInvalidArgument Return = 2
	ErrNotSupported    Return = 3
	ErrNotFound        Return = 6
	ErrFunctionMiss    Return = 13 // NVML_ERROR_FUNCTION_NOT_FOUND
	ErrGPUIsLost       Return = 15
	ErrUnknown         Return = 999
)

// Device is an opaque handle a Lib hands out for one GPU. Its value means
// nothing outside the Lib that returned it.
type Device uintptr

// PCIeQuery picks one of the four PCIe link reads.
type PCIeQuery int

// The PCIe link reads, in nvidia-smi's column order.
const (
	PCIeGenCurrent PCIeQuery = iota
	PCIeGenMax
	PCIeWidthCurrent
	PCIeWidthMax
)

// Lib is the NVML surface Reader uses. Every method but Open and ErrorString
// is one NVML call, and returns its nvmlReturn_t unchanged: classifying it is
// Reader's job, so a fake decides only what the driver would have said.
type Lib interface {
	// Open loads the library and calls nvmlInit. It is called before every
	// read until it succeeds, and must be cheap to repeat after a failure. Its
	// error says why NVML is unavailable.
	Open() error
	// DeviceByPCIBusID is nvmlDeviceGetHandleByPciBusId_v2.
	DeviceByPCIBusID(busID string) (Device, Return)
	// Temperature is nvmlDeviceGetTemperature(NVML_TEMPERATURE_GPU), °C.
	Temperature(Device) (uint32, Return)
	// HotspotTemperature is
	// nvmlDeviceGetTemperature(NVML_TEMPERATURE_GPU_MAX), °C: the hottest
	// part of the GPU die. NVML added the sensor in v615; an older driver
	// answers INVALID_ARGUMENT for it.
	HotspotTemperature(Device) (uint32, Return)
	// PowerUsage is nvmlDeviceGetPowerUsage, milliwatts.
	PowerUsage(Device) (uint32, Return)
	// EccModeCurrent is the current mode from nvmlDeviceGetEccMode: 1 on, 0 off.
	EccModeCurrent(Device) (uint32, Return)
	// VolatileEccTotal is nvmlDeviceGetTotalEccErrors(type, NVML_VOLATILE_ECC).
	VolatileEccTotal(d Device, uncorrected bool) (uint64, Return)
	// RemappedRows is the pending and failure flags of nvmlDeviceGetRemappedRows.
	RemappedRows(Device) (pending, failure bool, r Return)
	// PCIeLink is one of nvmlDeviceGet{Curr,Max}PcieLink{Generation,Width}.
	PCIeLink(Device, PCIeQuery) (uint32, Return)
	// ErrorString is nvmlErrorString; it never returns "".
	ErrorString(Return) string
}

// ErrUnavailable is wrapped by every error Read returns when NVML itself
// could not be used: no library, a library without a required entry point,
// nvmlInit refused, or a binary built without cgo.
var ErrUnavailable = errors.New("NVML not available")

// State is what became of one read.
type State int

const (
	// Read carries a value.
	Read State = iota
	// NotSupported is the driver positively saying this part has no such
	// reading (NVML_ERROR_NOT_SUPPORTED). It is the only outcome a caller may
	// report as n/a.
	NotSupported
	// Failed is everything else: a lost GPU, an unknown error, an entry point
	// this library lacks. It is "could not look", never n/a and never zero.
	Failed
)

// Value is one reading and its outcome. Why is set unless State is Read.
type Value struct {
	V     float64
	State State
	Why   string
}

// EccMode is whether a part has ECC and whether it is switched on.
type EccMode int

const (
	// EccUnknown: the mode could not be read.
	EccUnknown EccMode = iota
	// EccEnabled: ECC is on, so its counters are a measurement.
	EccEnabled
	// EccDisabled: the part has ECC and it is switched off.
	EccDisabled
	// EccAbsent: the driver answered NOT_SUPPORTED: no ECC subsystem.
	EccAbsent
)

// Reading is one device's values. ECC counters and the remap flags are read
// only when Ecc is EccEnabled; otherwise they are left Failed with the mode as
// the reason, and a caller decides from Ecc whether that is n/a.
type Reading struct {
	// TemperatureC is the die sensor (NVML_TEMPERATURE_GPU).
	TemperatureC Value
	// HotspotC is the hottest part of the die (NVML_TEMPERATURE_GPU_MAX).
	// A driver whose NVML predates the sensor leaves it NotSupported, never
	// a copy of TemperatureC.
	HotspotC Value
	PowerW   Value

	Ecc    EccMode
	EccWhy string // why Ecc is not EccEnabled

	EccCorrected   Value
	EccUncorrected Value
	RemapPending   Value
	RemapFailure   Value

	PCIeGen      Value
	PCIeGenMax   Value
	PCIeWidth    Value
	PCIeWidthMax Value
}

// Reader reads devices through a Lib. It is safe for concurrent use; NVML is
// thread-safe, and Open is serialised here.
type Reader struct {
	lib Lib

	mu     sync.Mutex
	opened bool
}

// New returns a Reader over lib.
func New(lib Lib) *Reader { return &Reader{lib: lib} }

var (
	defaultOnce sync.Once
	defaultRdr  *Reader
)

// Default is the process's Reader over the real libnvidia-ml: one load and
// one nvmlInit per process, shared by every caller.
func Default() *Reader {
	defaultOnce.Do(func() { defaultRdr = New(systemLib()) })
	return defaultRdr
}

// ReadFunc is Default().Read's shape, the seam callers keep.
type ReadFunc func(addrs []string) (map[string]Reading, error)

// Read returns a Reading for each PCI address (sysfs spelling,
// "0000:01:00.0"), keyed by that address as given. It returns an error
// wrapping ErrUnavailable, and no readings, when NVML cannot be used at all;
// a device NVML does not know gets a Reading with every value Failed.
func (r *Reader) Read(addrs []string) (map[string]Reading, error) {
	if err := r.open(); err != nil {
		return nil, err
	}
	out := make(map[string]Reading, len(addrs))
	for _, a := range addrs {
		out[a] = r.readOne(a)
	}
	return out, nil
}

func (r *Reader) open() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.opened {
		return nil
	}
	if err := r.lib.Open(); err != nil {
		if errors.Is(err, ErrUnavailable) {
			return err
		}
		return fmt.Errorf("%w: %v", ErrUnavailable, err)
	}
	r.opened = true
	return nil
}

func (r *Reader) readOne(addr string) Reading {
	dev, rc := r.lib.DeviceByPCIBusID(addr)
	if rc != Success {
		why := "nvmlDeviceGetHandleByPciBusId: " + r.lib.ErrorString(rc)
		return allFailed(why)
	}
	var g Reading
	g.TemperatureC = r.u32(r.lib.Temperature(dev))
	g.TemperatureC.Why = prefix("nvmlDeviceGetTemperature", g.TemperatureC.Why)
	g.HotspotC = r.hotspot(r.lib.HotspotTemperature(dev))
	g.PowerW = r.u32(r.lib.PowerUsage(dev))
	g.PowerW.Why = prefix("nvmlDeviceGetPowerUsage", g.PowerW.Why)
	if g.PowerW.State == Read {
		g.PowerW.V /= 1000 // mW
	}

	for _, q := range []struct {
		q    PCIeQuery
		name string
		dst  *Value
	}{
		{PCIeGenCurrent, "nvmlDeviceGetCurrPcieLinkGeneration", &g.PCIeGen},
		{PCIeGenMax, "nvmlDeviceGetMaxPcieLinkGeneration", &g.PCIeGenMax},
		{PCIeWidthCurrent, "nvmlDeviceGetCurrPcieLinkWidth", &g.PCIeWidth},
		{PCIeWidthMax, "nvmlDeviceGetMaxPcieLinkWidth", &g.PCIeWidthMax},
	} {
		*q.dst = r.u32(r.lib.PCIeLink(dev, q.q))
		q.dst.Why = prefix(q.name, q.dst.Why)
	}

	mode, rc := r.lib.EccModeCurrent(dev)
	switch {
	case rc == ErrNotSupported:
		g.Ecc, g.EccWhy = EccAbsent, "no ECC subsystem (nvmlDeviceGetEccMode: "+r.lib.ErrorString(rc)+")"
	case rc != Success:
		g.Ecc, g.EccWhy = EccUnknown, "ECC mode unreadable: nvmlDeviceGetEccMode: "+r.lib.ErrorString(rc)
	case mode == 0:
		g.Ecc, g.EccWhy = EccDisabled, "ECC is switched off, so its counters are not a measurement"
	case mode == 1:
		g.Ecc = EccEnabled
	default:
		g.Ecc, g.EccWhy = EccUnknown, fmt.Sprintf("ECC mode unreadable: nvmlDeviceGetEccMode returned mode %d", mode)
	}
	if g.Ecc != EccEnabled {
		f := Value{State: Failed, Why: g.EccWhy}
		g.EccCorrected, g.EccUncorrected, g.RemapPending, g.RemapFailure = f, f, f, f
		return g
	}
	g.EccCorrected = r.u64(r.lib.VolatileEccTotal(dev, false))
	g.EccCorrected.Why = prefix("nvmlDeviceGetTotalEccErrors(corrected, volatile)", g.EccCorrected.Why)
	g.EccUncorrected = r.u64(r.lib.VolatileEccTotal(dev, true))
	g.EccUncorrected.Why = prefix("nvmlDeviceGetTotalEccErrors(uncorrected, volatile)", g.EccUncorrected.Why)
	pending, failure, rc := r.lib.RemappedRows(dev)
	g.RemapPending, g.RemapFailure = r.flag(pending, rc), r.flag(failure, rc)
	g.RemapPending.Why = prefix("nvmlDeviceGetRemappedRows", g.RemapPending.Why)
	g.RemapFailure.Why = prefix("nvmlDeviceGetRemappedRows", g.RemapFailure.Why)
	return g
}

func allFailed(why string) Reading {
	f := Value{State: Failed, Why: why}
	return Reading{
		TemperatureC: f, HotspotC: f, PowerW: f, Ecc: EccUnknown, EccWhy: why,
		EccCorrected: f, EccUncorrected: f, RemapPending: f, RemapFailure: f,
		PCIeGen: f, PCIeGenMax: f, PCIeWidth: f, PCIeWidthMax: f,
	}
}

func (r *Reader) classify(rc Return) Value {
	switch rc {
	case Success:
		return Value{State: Read}
	case ErrNotSupported:
		return Value{State: NotSupported, Why: r.lib.ErrorString(rc)}
	case ErrFunctionMiss:
		// An entry point this library lacks is "could not look": an old
		// driver must not pass a gate by being too old to answer.
		return Value{State: Failed, Why: "this libnvidia-ml has no such entry point"}
	default:
		return Value{State: Failed, Why: r.lib.ErrorString(rc)}
	}
}

// hotspotCall names the hotspot read in its reasons.
const hotspotCall = "nvmlDeviceGetTemperature(NVML_TEMPERATURE_GPU_MAX)"

// hotspot judges the NVML_TEMPERATURE_GPU_MAX read. NVML documents
// INVALID_ARGUMENT for a sensorType it does not know, and the sensor is the
// only argument that differs from the die read on the same handle, so from
// this call it means the driver's NVML predates the sensor (v615): n/a, like
// NOT_SUPPORTED. Every other error is a failed read.
func (r *Reader) hotspot(v uint32, rc Return) Value {
	if rc == ErrInvalidArgument {
		return Value{State: NotSupported, Why: hotspotCall + ": " + r.lib.ErrorString(rc) +
			": this driver's NVML predates the sensor (added in NVML v615)"}
	}
	out := r.u32(v, rc)
	out.Why = prefix(hotspotCall, out.Why)
	return out
}

func (r *Reader) u32(v uint32, rc Return) Value {
	out := r.classify(rc)
	if out.State == Read {
		out.V = float64(v)
	}
	return out
}

func (r *Reader) u64(v uint64, rc Return) Value {
	out := r.classify(rc)
	if out.State == Read {
		out.V = float64(v)
	}
	return out
}

func (r *Reader) flag(b bool, rc Return) Value {
	out := r.classify(rc)
	if out.State == Read && b {
		out.V = 1
	}
	return out
}

func prefix(call, why string) string {
	if why == "" || strings.HasPrefix(why, call) {
		return why
	}
	return call + ": " + why
}

// errorString is the fallback for a library without nvmlErrorString.
func errorString(rc Return) string {
	switch rc {
	case Success:
		return "success"
	case ErrInvalidArgument:
		return "Invalid Argument"
	case ErrNotSupported:
		return "Not Supported"
	case ErrFunctionMiss:
		return "Function Not Found"
	case ErrGPUIsLost:
		return "GPU is lost"
	}
	return fmt.Sprintf("NVML error %d", int(rc))
}
