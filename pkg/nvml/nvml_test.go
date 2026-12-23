// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package nvml

import (
	"errors"
	"fmt"
	"strings"
	"testing"
)

// fakeDev is what one device's driver answers.
type fakeDev struct {
	temp, power      uint32
	tempRC, powerRC  Return
	memTemp          float64
	memTempRC        Return
	ecc              uint32
	eccRC            Return
	corr, unc        uint64
	corrRC, uncRC    Return
	pending, failure bool
	remapRC          Return
	link             [4]uint32
	linkRC           [4]Return
	eccTotalCalls    int
}

// fakeLib is the seam: a driver that answers whatever each fakeDev says.
type fakeLib struct {
	openErrs []error // returned by successive Opens; nil after they run out
	opens    int
	devs     map[string]*fakeDev
	order    []*fakeDev
}

func (f *fakeLib) Open() error {
	f.opens++
	if len(f.openErrs) > 0 {
		err := f.openErrs[0]
		f.openErrs = f.openErrs[1:]
		return err
	}
	return nil
}

func (f *fakeLib) dev(d Device) *fakeDev { return f.order[int(d)-1] }

func (f *fakeLib) DeviceByPCIBusID(id string) (Device, Return) {
	d, ok := f.devs[id]
	if !ok {
		return 0, ErrNotFound
	}
	for i, o := range f.order {
		if o == d {
			return Device(i + 1), Success
		}
	}
	f.order = append(f.order, d)
	return Device(len(f.order)), Success
}
func (f *fakeLib) Temperature(d Device) (uint32, Return) { return f.dev(d).temp, f.dev(d).tempRC }
func (f *fakeLib) MemoryTemperature(d Device) (float64, Return) {
	return f.dev(d).memTemp, f.dev(d).memTempRC
}
func (f *fakeLib) PowerUsage(d Device) (uint32, Return) { return f.dev(d).power, f.dev(d).powerRC }
func (f *fakeLib) EccModeCurrent(d Device) (uint32, Return) {
	return f.dev(d).ecc, f.dev(d).eccRC
}
func (f *fakeLib) VolatileEccTotal(d Device, unc bool) (uint64, Return) {
	x := f.dev(d)
	x.eccTotalCalls++
	if unc {
		return x.unc, x.uncRC
	}
	return x.corr, x.corrRC
}
func (f *fakeLib) RemappedRows(d Device) (bool, bool, Return) {
	x := f.dev(d)
	return x.pending, x.failure, x.remapRC
}
func (f *fakeLib) PCIeLink(d Device, q PCIeQuery) (uint32, Return) {
	return f.dev(d).link[q], f.dev(d).linkRC[q]
}
func (f *fakeLib) ErrorString(rc Return) string { return errorString(rc) }

func healthy() *fakeDev {
	return &fakeDev{temp: 45, memTemp: 62, power: 120500, ecc: 1, corr: 3, unc: 1, pending: true, link: [4]uint32{4, 5, 8, 16}}
}

func want(t *testing.T, name string, v Value, state State, val float64) {
	t.Helper()
	if v.State != state || (state == Read && v.V != val) {
		t.Errorf("%s = %+v, want state %d value %v", name, v, state, val)
	}
	if state != Read && v.Why == "" {
		t.Errorf("%s: an unread value must say why", name)
	}
	if state != Read && v.V != 0 {
		t.Errorf("%s: an unread value carries %v", name, v.V)
	}
}

func TestReadEveryValue(t *testing.T) {
	lib := &fakeLib{devs: map[string]*fakeDev{"0000:01:00.0": healthy()}}
	got, err := New(lib).Read([]string{"0000:01:00.0"})
	if err != nil {
		t.Fatal(err)
	}
	g := got["0000:01:00.0"]
	want(t, "temperature", g.TemperatureC, Read, 45)
	want(t, "memory temperature", g.MemoryTempC, Read, 62)
	want(t, "power (mW to W)", g.PowerW, Read, 120.5)
	if g.Ecc != EccEnabled || g.EccWhy != "" {
		t.Errorf("ecc = %d %q", g.Ecc, g.EccWhy)
	}
	want(t, "eccCorrected", g.EccCorrected, Read, 3)
	want(t, "eccUncorrected", g.EccUncorrected, Read, 1)
	want(t, "remapPending", g.RemapPending, Read, 1)
	want(t, "remapFailure", g.RemapFailure, Read, 0)
	want(t, "pcieGen", g.PCIeGen, Read, 4)
	want(t, "pcieGenMax", g.PCIeGenMax, Read, 5)
	want(t, "pcieWidth", g.PCIeWidth, Read, 8)
	want(t, "pcieWidthMax", g.PCIeWidthMax, Read, 16)
}

// Only NOT_SUPPORTED is n/a. A lost GPU, an unknown error or an entry point
// the library lacks is a failed read, never a zero and never n/a.
func TestOnlyNotSupportedIsNotApplicable(t *testing.T) {
	d := healthy()
	d.tempRC, d.powerRC = ErrNotSupported, ErrGPUIsLost
	d.memTempRC = ErrNotSupported
	d.uncRC, d.remapRC = ErrFunctionMiss, ErrUnknown
	d.linkRC[PCIeWidthMax] = ErrNotSupported
	lib := &fakeLib{devs: map[string]*fakeDev{"0000:01:00.0": d}}
	got, err := New(lib).Read([]string{"0000:01:00.0", "0000:99:00.0"})
	if err != nil {
		t.Fatal(err)
	}
	g := got["0000:01:00.0"]
	want(t, "temperature", g.TemperatureC, NotSupported, 0)
	want(t, "memory temperature", g.MemoryTempC, NotSupported, 0)
	want(t, "power", g.PowerW, Failed, 0)
	want(t, "eccCorrected", g.EccCorrected, Read, 3)
	want(t, "eccUncorrected", g.EccUncorrected, Failed, 0)
	want(t, "remapPending", g.RemapPending, Failed, 0)
	want(t, "pcieWidthMax", g.PCIeWidthMax, NotSupported, 0)
	if !strings.Contains(g.PowerW.Why, "nvmlDeviceGetPowerUsage") {
		t.Errorf("the reason must name the call: %q", g.PowerW.Why)
	}
	if !strings.Contains(g.MemoryTempC.Why, "NVML_FI_DEV_MEMORY_TEMP") {
		t.Errorf("the reason must name the field: %q", g.MemoryTempC.Why)
	}

	unknown := got["0000:99:00.0"]
	for name, v := range map[string]Value{"temperature": unknown.TemperatureC, "power": unknown.PowerW,
		"memory temperature": unknown.MemoryTempC,
		"eccUncorrected":     unknown.EccUncorrected, "pcieGen": unknown.PCIeGen} {
		want(t, "a device NVML does not know: "+name, v, Failed, 0)
	}
}

// ECC switched off and ECC absent are different answers, and neither reads
// the counters as a measurement.
func TestEccModes(t *testing.T) {
	off, none, broken := healthy(), healthy(), healthy()
	off.ecc = 0
	none.eccRC = ErrNotSupported
	broken.eccRC = ErrUnknown
	lib := &fakeLib{devs: map[string]*fakeDev{"0000:01:00.0": off, "0000:02:00.0": none, "0000:03:00.0": broken}}
	got, err := New(lib).Read([]string{"0000:01:00.0", "0000:02:00.0", "0000:03:00.0"})
	if err != nil {
		t.Fatal(err)
	}
	for addr, mode := range map[string]EccMode{"0000:01:00.0": EccDisabled, "0000:02:00.0": EccAbsent, "0000:03:00.0": EccUnknown} {
		g := got[addr]
		if g.Ecc != mode || g.EccWhy == "" {
			t.Errorf("%s: ecc %d %q, want %d with a reason", addr, g.Ecc, g.EccWhy, mode)
		}
		want(t, addr+" eccUncorrected", g.EccUncorrected, Failed, 0)
		want(t, addr+" remapFailure", g.RemapFailure, Failed, 0)
		want(t, addr+" the link is still read", g.PCIeGen, Read, 4)
	}
	if off.eccTotalCalls+none.eccTotalCalls+broken.eccTotalCalls != 0 {
		t.Error("ECC counters were read on a part whose ECC is not on")
	}
}

// No library is an error and no readings, never a map of zeros; Open is tried
// again on the next Read, so a driver loaded after the agent starts is found.
func TestUnavailableIsAnErrorAndIsRetried(t *testing.T) {
	lib := &fakeLib{
		openErrs: []error{errors.New("could not load libnvidia-ml.so.1: no such file")},
		devs:     map[string]*fakeDev{"0000:01:00.0": healthy()},
	}
	r := New(lib)
	got, err := r.Read([]string{"0000:01:00.0"})
	if !errors.Is(err, ErrUnavailable) || got != nil {
		t.Fatalf("got %v, %v; want no readings and ErrUnavailable", got, err)
	}
	if !strings.Contains(err.Error(), "no such file") {
		t.Errorf("the reason was lost: %v", err)
	}
	if got, err = r.Read([]string{"0000:01:00.0"}); err != nil || got["0000:01:00.0"].PowerW.State != Read {
		t.Fatalf("second Read: %v %+v", err, got)
	}
	if _, err = r.Read(nil); err != nil || lib.opens != 2 {
		t.Errorf("Open ran %d times; once it succeeds it is not repeated", lib.opens)
	}
}

// The default reader of a binary that cannot dlopen (or a host without the
// driver) says so; it never fabricates a device.
func TestDefaultWithoutADriver(t *testing.T) {
	if _, err := New(systemLib()).Read([]string{"0000:01:00.0"}); err == nil {
		t.Skip("this host has a working libnvidia-ml")
	} else if !errors.Is(err, ErrUnavailable) {
		t.Errorf("want ErrUnavailable, got %v", err)
	}
}

// NVML succeeds with 0 °C on some parts that have no memory sensor, and a 0
// would pass every ceiling.
func TestAMemoryTemperatureOfZeroIsAFailedRead(t *testing.T) {
	for _, v := range []float64{0, -1} {
		d := healthy()
		d.memTemp = v
		got, err := New(&fakeLib{devs: map[string]*fakeDev{"0000:01:00.0": d}}).Read([]string{"0000:01:00.0"})
		if err != nil {
			t.Fatal(err)
		}
		g := got["0000:01:00.0"]
		want(t, "memory temperature", g.MemoryTempC, Failed, 0)
		if !strings.Contains(g.MemoryTempC.Why, "NVML_FI_DEV_MEMORY_TEMP): "+fmt.Sprint(v)+" °C is not a measurement") {
			t.Errorf("why = %q", g.MemoryTempC.Why)
		}
		want(t, "temperature", g.TemperatureC, Read, 45)
	}
}
