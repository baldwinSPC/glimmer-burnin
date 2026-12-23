// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package nodetelemetry

import (
	"context"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/baldwinSPC/glimmer-burnin/pkg/nvml"
)

// fakeGPU is what NVML answers for one device.
type fakeGPU struct {
	temp, mW              uint32
	mem                   float64
	tempRC, memRC, mWRC   nvml.Return
	riseMW                uint32        // added to mW after each power read
	hold                  chan struct{} // when set, a power read blocks on it
	eccOn, eccCorrectable uint32
}

// fakeNVML is the nvml.Lib seam, so these tests run pkg/nvml's own reader and
// its classification of every nvmlReturn_t.
type fakeNVML struct {
	openErr error
	devs    map[string]*fakeGPU

	mu    sync.Mutex
	asked []string // every device lookup, one per device per read
	order []*fakeGPU
}

func (f *fakeNVML) Open() error { return f.openErr }

func (f *fakeNVML) DeviceByPCIBusID(id string) (nvml.Device, nvml.Return) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.asked = append(f.asked, id)
	d := f.devs[id]
	if d == nil {
		return 0, nvml.ErrNotFound
	}
	f.order = append(f.order, d)
	return nvml.Device(len(f.order)), nvml.Success
}

func (f *fakeNVML) dev(d nvml.Device) *fakeGPU {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.order[d-1]
}

func (f *fakeNVML) lookups() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.asked)
}

func (f *fakeNVML) Temperature(d nvml.Device) (uint32, nvml.Return) {
	return f.dev(d).temp, f.dev(d).tempRC
}

func (f *fakeNVML) MemoryTemperature(d nvml.Device) (float64, nvml.Return) {
	return f.dev(d).mem, f.dev(d).memRC
}

func (f *fakeNVML) PowerUsage(d nvml.Device) (uint32, nvml.Return) {
	g := f.dev(d)
	f.mu.Lock()
	hold := g.hold
	f.mu.Unlock()
	if hold != nil {
		<-hold
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	v := g.mW
	g.mW += g.riseMW
	return v, g.mWRC
}

func (f *fakeNVML) EccModeCurrent(d nvml.Device) (uint32, nvml.Return) {
	return f.dev(d).eccOn, nvml.Success
}

func (f *fakeNVML) VolatileEccTotal(d nvml.Device, uncorrected bool) (uint64, nvml.Return) {
	if uncorrected {
		return 0, nvml.Success
	}
	return uint64(f.dev(d).eccCorrectable), nvml.Success
}

func (f *fakeNVML) RemappedRows(nvml.Device) (bool, bool, nvml.Return) {
	return false, false, nvml.Success
}

func (f *fakeNVML) PCIeLink(nvml.Device, nvml.PCIeQuery) (uint32, nvml.Return) {
	return 5, nvml.Success
}

func (f *fakeNVML) ErrorString(rc nvml.Return) string {
	switch rc {
	case nvml.ErrNotSupported:
		return "Not Supported"
	case nvml.ErrNotFound:
		return "Not Found"
	case nvml.ErrGPUIsLost:
		return "GPU is lost"
	}
	return "Unknown Error"
}

// fakeClock is a clock the read goroutine and the test may both use.
type fakeClock struct{ ns atomic.Int64 }

func newFakeClock() *fakeClock {
	c := &fakeClock{}
	c.ns.Store(int64(1000 * time.Second))
	return c
}
func (c *fakeClock) now() time.Time          { return time.Unix(0, c.ns.Load()) }
func (c *fakeClock) advance(d time.Duration) { c.ns.Add(int64(d)) }

// newNVIDIA is the shared read over lib. A nil smi fails the read if
// nvidia-smi is started; a nil clock is a stopped one. The wait is long enough
// that a sample always carries the read it started, unless a test shortens it.
func newNVIDIA(lib *fakeNVML, smi func(context.Context) ([]byte, error), clock *fakeClock) *nvidiaMemCollector {
	if smi == nil {
		smi = fixed("", errors.New("nvidia-smi: executable file not found"))
	}
	if clock == nil {
		clock = newFakeClock()
	}
	return &nvidiaMemCollector{nvml: nvml.New(lib).Read, query: smi, now: clock.now, wait: time.Minute}
}

func nvidiaEnv(t *testing.T, addrs ...string) Env {
	t.Helper()
	devs := map[string]string{}
	for _, a := range addrs {
		devs[a] = "0x10de"
	}
	return fakePCI(t, devs)
}

// window folds n samples of cs over env, advancing the clock a second each.
func window(t *testing.T, env Env, clock *fakeClock, n int, cs ...Collector) (Aggregates, []Record) {
	t.Helper()
	s := New(Options{Env: env, Collectors: cs, Now: clock.now})
	w := s.Open("x", 1, nil)
	var recs []Record
	for range n {
		recs = append(recs, s.Sample(context.Background()))
		clock.advance(time.Second)
	}
	return s.Close(w), recs
}

const nv0, nv1, nv2, nv3 = "0000:01:00.0", "0000:02:00.0", "0000:03:00.0", "0000:04:00.0"

func wantUnreadable(t *testing.T, s *Sample, key string, parts ...string) {
	t.Helper()
	if v, ok := s.Values[key]; ok {
		t.Errorf("%s = %v, want unreadable", key, v)
	}
	if r, ok := s.NotApplicable[key]; ok {
		t.Errorf("%s is absent by design (%q), want a failed read", key, r)
	}
	r, ok := s.Unreadable[key]
	if !ok {
		t.Errorf("%s was omitted without a reason", key)
	}
	for _, p := range parts {
		if !strings.Contains(r, p) {
			t.Errorf("%s: reason %q does not contain %q", key, r, p)
		}
	}
}

// Every outcome NVML can give, one device each: every value read, no memory
// sensor, a failed read, and a GPU on the PCI bus that NVML does not know.
func TestGPUReadsNVIDIAThroughNVML(t *testing.T) {
	lib := &fakeNVML{devs: map[string]*fakeGPU{
		nv0: {temp: 45, mem: 62, mW: 120500},
		nv1: {temp: 51, memRC: nvml.ErrNotSupported, mW: 300000},
		nv2: {temp: 48, mem: 66, mWRC: nvml.ErrGPUIsLost},
	}}
	smi := func(context.Context) ([]byte, error) {
		t.Error("nvidia-smi ran although NVML answered")
		return nil, errors.New("unreachable")
	}
	c := gpuCollector{nvidia: newNVIDIA(lib, smi, nil)}
	s := collect(t, c, nvidiaEnv(t, nv0, nv1, nv2, nv3).SysfsRoot)

	wantValue(t, s, Key("gpu.edgeTempC", nv0), 45)
	wantValue(t, s, Key("gpu.memTempC", nv0), 62)
	wantValue(t, s, Key("gpu.powerW", nv0), 120.5)

	wantValue(t, s, Key("gpu.edgeTempC", nv1), 51)
	wantAbsent(t, s, Key("gpu.memTempC", nv1), "NVML_FI_DEV_MEMORY_TEMP")
	wantValue(t, s, Key("gpu.powerW", nv1), 300)

	wantValue(t, s, Key("gpu.memTempC", nv2), 66)
	wantUnreadable(t, s, Key("gpu.powerW", nv2), "nvmlDeviceGetPowerUsage", "GPU is lost")

	for _, f := range []string{"gpu.edgeTempC", "gpu.memTempC", "gpu.powerW"} {
		wantUnreadable(t, s, Key(f, nv3), "nvmlDeviceGetHandleByPciBusId", "Not Found")
	}
	// One die sensor fills one field.
	for _, a := range []string{nv0, nv1, nv2, nv3} {
		wantAbsent(t, s, Key("gpu.junctionTempC", a), "hotspot")
	}
}

// What the verdict sees: the hottest and highest device, n/a only where no
// device has the sensor, and no metric at all where the read failed.
func TestNVIDIAWindowAggregates(t *testing.T) {
	for _, tc := range []struct {
		name                   string
		devs                   map[string]*fakeGPU
		memTemp, memWhy, power string
		memOmitted, powerNo    bool
	}{
		{name: "every value read", devs: map[string]*fakeGPU{
			nv0: {temp: 45, mem: 62, mW: 120500}, nv1: {temp: 51, mem: 70, mW: 90000}},
			memTemp: "70", power: "120.5"},
		{name: "no memory sensor on any device", devs: map[string]*fakeGPU{
			nv0: {temp: 45, memRC: nvml.ErrNotSupported, mW: 120500},
			nv1: {temp: 51, memRC: nvml.ErrNotSupported, mW: 90000}},
			memTemp: NotAvailable, power: "120.5"},
		{name: "a memory temperature of 0", devs: map[string]*fakeGPU{
			nv0: {temp: 45, mW: 120500}, nv1: {temp: 51, mW: 90000}},
			memOmitted: true, memWhy: "0 °C is not a measurement", power: "120.5"},
		{name: "every device lost", devs: map[string]*fakeGPU{
			nv0: {tempRC: nvml.ErrGPUIsLost, memRC: nvml.ErrGPUIsLost, mWRC: nvml.ErrGPUIsLost},
			nv1: {tempRC: nvml.ErrGPUIsLost, memRC: nvml.ErrGPUIsLost, mWRC: nvml.ErrGPUIsLost}},
			memOmitted: true, memWhy: "GPU is lost", powerNo: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			clock := newFakeClock()
			c := newNVIDIA(&fakeNVML{devs: tc.devs}, nil, clock)
			agg, _ := window(t, nvidiaEnv(t, nv0, nv1), clock, 3, gpuCollector{nvidia: c})
			for _, m := range []struct {
				name, want, why string
				omitted         bool
			}{{"nodeGpuMemTempC", tc.memTemp, tc.memWhy, tc.memOmitted}, {"nodeGpuPowerW", tc.power, "GPU is lost", tc.powerNo}} {
				got, ok := agg.Metrics[m.name]
				if ok == m.omitted || got != m.want {
					t.Errorf("%s = %q (present %v), want %q", m.name, got, ok, m.want)
				}
				if m.omitted && !strings.Contains(agg.Reasons[m.name], m.why) {
					t.Errorf("%s reason = %q", m.name, agg.Reasons[m.name])
				}
			}
			if got := agg.Metrics["nodeGpuJunctionTempC"]; got != NotAvailable {
				t.Errorf("nodeGpuJunctionTempC = %q, want n/a", got)
			}
		})
	}
}

// Each sample carries the reading taken for it, and the gpu and nvidiamem
// sources share one NVML read of each device per sample.
func TestOneNVMLReadPerSampleServesBothSources(t *testing.T) {
	lib := &fakeNVML{devs: map[string]*fakeGPU{
		nv0: {temp: 45, mem: 62, mW: 100000, riseMW: 1000, eccOn: 1, eccCorrectable: 3},
		nv1: {temp: 45, mem: 62, mW: 100000, eccOn: 1},
	}}
	clock := newFakeClock()
	c := newNVIDIA(lib, nil, clock)
	const samples = 7
	_, recs := window(t, nvidiaEnv(t, nv0, nv1), clock, samples, gpuCollector{nvidia: c}, c)
	for i, r := range recs {
		if got, want := r.Values[Key("gpu.powerW", nv0)], float64(100+i); got != want {
			t.Errorf("sample %d carries power %v, want its own read's %v", i, got, want)
		}
		if got, ok := r.Values[Key("nvidiamem.eccCorrected", nv0)]; !ok || got != 3 {
			t.Errorf("sample %d: nvidiamem.eccCorrected = %v (present %v), want 3 from the same read", i, got, ok)
		}
	}
	if got, want := lib.lookups(), samples*2; got != want {
		t.Errorf("NVML looked up a device %d times in %d samples of 2 devices, want %d", got, samples, want)
	}
}

// Without libnvidia-ml both sources read one nvidia-smi process, started once
// per refresh interval and not once per sample.
func TestGPUFallsBackToTheSharedNvidiaSMI(t *testing.T) {
	var runs atomic.Int32
	smi := func(context.Context) ([]byte, error) {
		runs.Add(1)
		return []byte("00000000:01:00.0, Enabled, 3, 0, No, No, 5, 5, 16, 16, 45, 62, 120.50\n" +
			"00000000:02:00.0, Enabled, 0, 0, No, No, 5, 5, 16, 16, 51, [N/A], [Unknown Error]\n" +
			"00000000:04:00.0, Enabled, 0, 0, No, No, 5, 5, 16, 16, 51, 0, 90.00\n"), nil
	}
	clock := newFakeClock()
	c := newNVIDIA(&fakeNVML{openErr: errors.New("could not load libnvidia-ml.so.1")}, smi, clock)
	env := nvidiaEnv(t, nv0, nv1, nv2, nv3)

	s := collect(t, gpuCollector{nvidia: c}, env.SysfsRoot)
	wantValue(t, s, Key("gpu.edgeTempC", nv0), 45)
	wantValue(t, s, Key("gpu.memTempC", nv0), 62)
	wantValue(t, s, Key("gpu.powerW", nv0), 120.5)
	wantAbsent(t, s, Key("gpu.memTempC", nv1), "temperature.memory")
	wantUnreadable(t, s, Key("gpu.powerW", nv1), "power.draw", "Unknown Error")
	wantUnreadable(t, s, Key("gpu.edgeTempC", nv2), "nvidia-smi did not list this device")
	wantUnreadable(t, s, Key("gpu.memTempC", nv3), "temperature.memory", "0 °C is not a measurement")
	wantAbsent(t, s, Key("gpu.junctionTempC", nv0), "hotspot")

	_, recs := window(t, env, clock, 5, gpuCollector{nvidia: c}, c)
	if n := runs.Load(); n != 1 {
		t.Errorf("nvidia-smi ran %d times in the first %s, want 1", n, nvidiaMemRefresh)
	}
	if got := recs[4].Values[Key("nvidiamem.eccCorrected", nv0)]; got != 3 {
		t.Errorf("nvidiamem.eccCorrected = %v, want 3 from the shared read", got)
	}
	window(t, env, clock, 1, gpuCollector{nvidia: c}, c)
	settle(t, c)
	if n := runs.Load(); n != 2 {
		t.Errorf("nvidia-smi ran %d times once the read was %s old, want 2", n, nvidiaMemRefresh)
	}
}

// With neither NVML nor nvidia-smi nothing is known about the sensors, so the
// fields are failed reads that name both sources.
func TestGPUWithNoNVIDIASourceIsUnreadable(t *testing.T) {
	lib := &fakeNVML{openErr: errors.New("could not load libnvidia-ml.so.1")}
	clock := newFakeClock()
	c := newNVIDIA(lib, nil, clock)
	env := nvidiaEnv(t, nv0)
	s := collect(t, gpuCollector{nvidia: c}, env.SysfsRoot)
	for _, f := range []string{"gpu.edgeTempC", "gpu.memTempC", "gpu.powerW"} {
		wantUnreadable(t, s, Key(f, nv0), "nvidia-smi", "libnvidia-ml")
	}
	agg, _ := window(t, env, clock, 3, gpuCollector{nvidia: c})
	for _, m := range []string{"nodeGpuPowerW", "nodeGpuMemTempC"} {
		if v, ok := agg.Metrics[m]; ok || agg.Reasons[m] == "" {
			t.Errorf("%s = %q (present %v), reason %q; want it omitted with a reason", m, v, ok, agg.Reasons[m])
		}
	}
}

// A mixed node: the AMD accelerator's readings are its hwmon's, NVML is asked
// about the NVIDIA device alone, and each metric is the worst across vendors.
func TestMixedAMDAndNVIDIANode(t *testing.T) {
	const amd = "0000:c1:00.0"
	d := "bus/pci/devices/" + amd + "/"
	n := "bus/pci/devices/" + nv0 + "/"
	root := tree(t, map[string]string{
		d + "class": "0x038000", d + "vendor": "0x1002", d + "ras/umc_err_count": "ue: 0\nce: 0",
		d + "hwmon/hwmon9/name":         "amdgpu",
		d + "hwmon/hwmon9/temp1_input":  "40000",
		d + "hwmon/hwmon9/temp1_label":  "edge",
		d + "hwmon/hwmon9/temp2_input":  "52000",
		d + "hwmon/hwmon9/temp2_label":  "junction",
		d + "hwmon/hwmon9/temp3_input":  "58000",
		d + "hwmon/hwmon9/temp3_label":  "mem",
		d + "hwmon/hwmon9/power1_input": "512000000",
		n + "class":                     "0x030200", n + "vendor": "0x10de",
	})
	lib := &fakeNVML{devs: map[string]*fakeGPU{nv0: {temp: 71, mem: 80, mW: 300000}}}
	clock := newFakeClock()
	c := gpuCollector{nvidia: newNVIDIA(lib, nil, clock)}
	agg, recs := window(t, Env{SysfsRoot: root}, clock, 2, c)
	want := map[string]float64{
		Key("gpu.edgeTempC", amd): 40, Key("gpu.junctionTempC", amd): 52, Key("gpu.memTempC", amd): 58, Key("gpu.powerW", amd): 512,
		Key("gpu.edgeTempC", nv0): 71, Key("gpu.memTempC", nv0): 80, Key("gpu.powerW", nv0): 300,
	}
	if got := recs[1].Values; len(got) != len(want) {
		t.Errorf("%d values, want %d: %v", len(got), len(want), got)
	}
	for k, v := range want {
		if got, ok := recs[1].Values[k]; !ok || got != v {
			t.Errorf("%s = %v (present %v), want %v", k, got, ok, v)
		}
	}
	for m, v := range map[string]string{"nodeGpuPowerW": "512", "nodeGpuMemTempC": "80", "nodeGpuJunctionTempC": "52"} {
		if got := agg.Metrics[m]; got != v {
			t.Errorf("%s = %q, want %q", m, got, v)
		}
	}
	for _, a := range lib.asked {
		if a != nv0 {
			t.Errorf("NVML was asked about %s", a)
		}
	}
}

// A read that does not come back never holds the sampler up: the first is
// unreadable, and a later one leaves the previous reading in place only until
// it has been outstanding for nvidiaHung.
func TestAnNVMLReadThatHangs(t *testing.T) {
	gpu := &fakeGPU{temp: 45, mem: 62, mW: 120500, hold: make(chan struct{})}
	lib := &fakeNVML{devs: map[string]*fakeGPU{nv0: gpu}}
	clock := newFakeClock()
	c := newNVIDIA(lib, nil, clock)
	c.wait = time.Millisecond
	g := gpuCollector{nvidia: c}
	root := nvidiaEnv(t, nv0).SysfsRoot
	power := Key("gpu.powerW", nv0)

	wantUnreadable(t, collect(t, g, root), power, "the first NVML read has not finished")
	close(gpu.hold)
	settle(t, c)

	lib.mu.Lock()
	gpu.hold = make(chan struct{})
	lib.mu.Unlock()
	clock.advance(time.Second)
	wantValue(t, collect(t, g, root), power, 120.5) // starts the read that hangs
	clock.advance(nvidiaHung)
	wantValue(t, collect(t, g, root), power, 120.5)
	clock.advance(time.Second)
	wantUnreadable(t, collect(t, g, root), power, "started 16s ago has not finished")
	if n := lib.lookups(); n != 2 {
		t.Errorf("%d reads were started, want 2: none while one is outstanding", n)
	}
	close(gpu.hold)
	settle(t, c)
}

// settle waits for the read in flight, if any.
func settle(t *testing.T, c *nvidiaMemCollector) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		c.mu.Lock()
		busy := c.inflight
		c.mu.Unlock()
		if !busy {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("the read never landed")
		}
		time.Sleep(time.Millisecond)
	}
}

// The registered gpu source reads the registered nvidiamem source's cache, and
// waits for the reads it starts.
func TestRegisteredSourcesShareOneNVIDIARead(t *testing.T) {
	var gpu gpuCollector
	var mem *nvidiaMemCollector
	for _, c := range Collectors() {
		switch c := c.(type) {
		case gpuCollector:
			gpu = c
		case *nvidiaMemCollector:
			mem = c
		}
	}
	if mem == nil || gpu.nvidia != mem {
		t.Fatalf("gpu reads %p, nvidiamem is %p", gpu.nvidia, mem)
	}
	if mem.wait != nvmlWait || mem.nvml == nil || mem.query == nil {
		t.Errorf("wait %s, NVML set %v, nvidia-smi set %v", mem.wait, mem.nvml != nil, mem.query != nil)
	}
}
