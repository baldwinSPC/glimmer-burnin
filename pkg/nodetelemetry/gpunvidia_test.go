// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package nodetelemetry

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/baldwinSPC/glimmer-burnin/pkg/nvml"
)

// fakeLib is the pkg/nvml Lib seam with a driver's answers per device. Open
// can be held (a slow nvmlInit) and a device's reads can be held (a hung
// driver) by closing over a channel.
type fakeLib struct {
	openGate chan struct{} // nil: Open returns at once
	openErr  error
	opens    atomic.Int32

	mu       sync.Mutex
	readGate chan struct{} // non-nil: every temperature read waits on it
	devs     map[string]int
	temp     map[int]struct {
		v  uint32
		rc nvml.Return
	}
	power map[int]struct {
		v  uint32
		rc nvml.Return
	}
}

func newFakeLib() *fakeLib {
	return &fakeLib{devs: map[string]int{}, temp: map[int]struct {
		v  uint32
		rc nvml.Return
	}{}, power: map[int]struct {
		v  uint32
		rc nvml.Return
	}{}}
}

// dev adds a device with a temperature (°C) and a power (mW) and their codes.
func (f *fakeLib) dev(addr string, t uint32, trc nvml.Return, mw uint32, prc nvml.Return) {
	f.mu.Lock()
	defer f.mu.Unlock()
	i := len(f.devs) + 1
	f.devs[addr] = i
	f.temp[i] = struct {
		v  uint32
		rc nvml.Return
	}{t, trc}
	f.power[i] = struct {
		v  uint32
		rc nvml.Return
	}{mw, prc}
}

func (f *fakeLib) Open() error {
	f.opens.Add(1)
	if f.openGate != nil {
		<-f.openGate
	}
	return f.openErr
}

func (f *fakeLib) DeviceByPCIBusID(addr string) (nvml.Device, nvml.Return) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if i, ok := f.devs[addr]; ok {
		return nvml.Device(i), nvml.Success
	}
	return 0, nvml.ErrNotFound
}

func (f *fakeLib) Temperature(d nvml.Device) (uint32, nvml.Return) {
	f.mu.Lock()
	gate := f.readGate
	r := f.temp[int(d)]
	f.mu.Unlock()
	if gate != nil {
		<-gate
	}
	return r.v, r.rc
}

func (f *fakeLib) PowerUsage(d nvml.Device) (uint32, nvml.Return) {
	f.mu.Lock()
	defer f.mu.Unlock()
	r := f.power[int(d)]
	return r.v, r.rc
}

func (f *fakeLib) EccModeCurrent(nvml.Device) (uint32, nvml.Return) { return 0, nvml.ErrNotSupported }
func (f *fakeLib) VolatileEccTotal(nvml.Device, bool) (uint64, nvml.Return) {
	return 0, nvml.ErrNotSupported
}
func (f *fakeLib) RemappedRows(nvml.Device) (bool, bool, nvml.Return) {
	return false, false, nvml.ErrNotSupported
}
func (f *fakeLib) PCIeLink(nvml.Device, nvml.PCIeQuery) (uint32, nvml.Return) {
	return 0, nvml.ErrNotSupported
}
func (f *fakeLib) ErrorString(rc nvml.Return) string {
	switch rc {
	case nvml.ErrNotSupported:
		return "Not Supported"
	case nvml.ErrGPUIsLost:
		return "GPU is lost"
	}
	return fmt.Sprintf("NVML error %d", int(rc))
}

// noSMI fails the test if nvidia-smi is run.
func noSMI(t *testing.T) func(context.Context) ([]byte, error) {
	return func(context.Context) ([]byte, error) {
		t.Error("nvidia-smi ran although NVML answered")
		return nil, errors.New("nvidia-smi: must not run")
	}
}

// settleGPU starts a read if none is running, waits until no read is running
// and one has landed, then collects the cache. Collect starts the next read
// whenever none is running, so the wait polls the cache, not Collect.
func settleGPU(t *testing.T, g gpuCollector, env Env) *Sample {
	t.Helper()
	g.Collect(context.Background(), env, NewSample())
	idle(t, g.nvidia)
	s := NewSample()
	g.Collect(context.Background(), env, s)
	return s
}

// idle waits until c holds a read and none is running.
func idle(t *testing.T, c *nvidiaGPU) {
	t.Helper()
	waitFor(t, "the NVIDIA read never landed", func() bool {
		c.mu.Lock()
		defer c.mu.Unlock()
		return c.have && !c.inflight
	})
}

// waitFor polls cond until it holds.
func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatal(what)
		}
		time.Sleep(2 * time.Millisecond)
	}
}

const nv1, nv2, nv3 = "0000:01:00.0", "0000:41:00.0", "0000:81:00.0"

// The gpu source reads NVIDIA temperature and power through NVML, never
// nvidia-smi, and only NOT_SUPPORTED is n/a.
func TestGPUNvidiaReadsNVML(t *testing.T) {
	env := fakePCI(t, map[string]string{nv1: "0x10de", nv2: "0x10de", nv3: "0x10de"})
	lib := newFakeLib()
	lib.dev(nv1, 61, nvml.Success, 412500, nvml.Success)
	lib.dev(nv2, 0, nvml.ErrNotSupported, 0, nvml.ErrGPUIsLost)
	lib.dev(nv3, 0, nvml.ErrUnknown, 0, nvml.ErrFunctionMiss)
	g := gpuCollector{nvidia: newNvidiaGPU(nvml.New(lib).Read, noSMI(t))}
	s := settleGPU(t, g, env)

	wantValue(t, s, Key("gpu.edgeTempC", nv1), 61)
	wantValue(t, s, Key("gpu.powerW", nv1), 412.5)
	wantAbsent(t, s, Key("gpu.edgeTempC", nv2), "Not Supported")
	wantUnread(t, s, Key("gpu.powerW", nv2), "GPU is lost")
	wantUnread(t, s, Key("gpu.edgeTempC", nv3), "NVML error 999")
	wantUnread(t, s, Key("gpu.powerW", nv3), "no such entry point")
	// The die sensor is not a hotspot: the junction gate is not fed from it.
	wantAbsent(t, s, Key("gpu.junctionTempC", nv1), "die sensor")
	wantAbsent(t, s, Key("gpu.memTempC", nv1), "die sensor")
}

// A slow nvmlInit never blocks Collect. The first samples say the read has not
// finished; once the NVML wait runs out they come from nvidia-smi; when init
// returns, NVML takes over, and it was initialised exactly once.
func TestGPUNvidiaSlowInitDoesNotBlock(t *testing.T) {
	env := fakePCI(t, map[string]string{nv1: "0x10de"})
	lib := newFakeLib()
	lib.dev(nv1, 70, nvml.Success, 300000, nvml.Success)
	lib.openGate = make(chan struct{})
	var smiCalls atomic.Int32
	smiGate := make(chan struct{})
	smi := func(context.Context) ([]byte, error) {
		<-smiGate
		smiCalls.Add(1)
		return []byte("00000000:01:00.0, 55, 250.00\n"), nil
	}
	c := newNvidiaGPU(nvml.New(lib).Read, smi)
	c.nvmlWait = 20 * time.Millisecond
	g := gpuCollector{nvidia: c}

	// nvmlInit is held, and so is nvidia-smi: Collect still returns at once.
	done := make(chan *Sample)
	go func() {
		s := NewSample()
		g.Collect(context.Background(), env, s)
		done <- s
	}()
	var s *Sample
	select {
	case s = <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("Collect blocked on nvmlInit")
	}
	wantUnread(t, s, Key("gpu.edgeTempC", nv1), "has not finished")
	wantUnread(t, s, Key("gpu.powerW", nv1), "has not finished")

	// The NVML wait runs out and the read falls back to nvidia-smi.
	close(smiGate)
	s = settleGPU(t, g, env)
	wantValue(t, s, Key("gpu.edgeTempC", nv1), 55)
	wantValue(t, s, Key("gpu.powerW", nv1), 250)
	if smiCalls.Load() == 0 {
		t.Fatal("nvidia-smi was not the fallback while nvmlInit was running")
	}

	// nvmlInit finishes; the next reads are NVML's.
	close(lib.openGate)
	waitFor(t, "NVML never took over from nvidia-smi", func() bool {
		s := settleGPU(t, g, env)
		return s.Values[Key("gpu.edgeTempC", nv1)] == 70
	})
	s = settleGPU(t, g, env)
	wantValue(t, s, Key("gpu.powerW", nv1), 300)
	if n := lib.opens.Load(); n != 1 {
		t.Errorf("nvmlInit ran %d times, want once", n)
	}
}

// A cached read older than the stale bound is unreadable, never reported as
// the current temperature, and the hung read is named.
func TestGPUNvidiaStaleCacheIsUnreadable(t *testing.T) {
	env := fakePCI(t, map[string]string{nv1: "0x10de"})
	lib := newFakeLib()
	lib.dev(nv1, 64, nvml.Success, 350000, nvml.Success)
	var clock atomic.Int64
	clock.Store(time.Unix(1000, 0).UnixNano())
	now := func() time.Time { return time.Unix(0, clock.Load()) }
	tick := func(d time.Duration) { clock.Add(int64(d)) }

	c := newNvidiaGPU(nvml.New(lib).Read, noSMI(t))
	c.now = now
	c.nvmlWait = time.Hour // the hung read is NVML's; no nvidia-smi fallback here
	g := gpuCollector{nvidia: c}
	s := settleGPU(t, g, env)
	wantValue(t, s, Key("gpu.edgeTempC", nv1), 64)

	// The driver hangs: the next read does not come back. Sampling goes on at
	// 1 s. The cached read is reported while it is younger than the bound
	// (three periods, at least nvidiaGPUStaleFloor), then it is unreadable.
	idle(t, c)
	gate := make(chan struct{})
	lib.mu.Lock()
	lib.readGate = gate
	lib.mu.Unlock()
	c.mu.Lock()
	at := c.at
	c.mu.Unlock()
	for i := 0; ; i++ {
		tick(time.Second)
		s = NewSample()
		g.Collect(context.Background(), env, s)
		age := now().Sub(at)
		if age <= nvidiaGPUStaleFloor {
			wantValue(t, s, Key("gpu.edgeTempC", nv1), 64)
			continue
		}
		wantUnread(t, s, Key("gpu.edgeTempC", nv1), "longer than 15s")
		wantUnread(t, s, Key("gpu.powerW", nv1), "the next has been running for")
		break
	}

	close(gate)
	waitFor(t, "the hung read never landed", func() bool {
		c.mu.Lock()
		defer c.mu.Unlock()
		return !c.inflight
	})
}

// Without NVML the gpu source reads nvidia-smi with the same rules; with
// neither source every NVIDIA value is unreadable with both reasons.
func TestGPUNvidiaFallsBackToNvidiaSMI(t *testing.T) {
	env := fakePCI(t, map[string]string{nv1: "0x10de", nv2: "0x10de", nv3: "0x10de"})
	unavailable := func([]string) (map[string]nvml.Reading, error) {
		return nil, fmt.Errorf("%w: could not load libnvidia-ml.so.1", nvml.ErrUnavailable)
	}
	g := gpuCollector{nvidia: newNvidiaGPU(unavailable, fixed(
		"00000000:01:00.0, 48, 120.50\n"+
			"00000000:41:00.0, [N/A], [Unknown Error]\n", nil))}
	s := settleGPU(t, g, env)
	wantValue(t, s, Key("gpu.edgeTempC", nv1), 48)
	wantValue(t, s, Key("gpu.powerW", nv1), 120.5)
	wantAbsent(t, s, Key("gpu.edgeTempC", nv2), "[N/A]")
	wantUnread(t, s, Key("gpu.powerW", nv2), "Unknown Error")
	wantUnread(t, s, Key("gpu.powerW", nv3), "did not list this device")

	g = gpuCollector{nvidia: newNvidiaGPU(unavailable, fixed("", errors.New("nvidia-smi: executable file not found")))}
	s = settleGPU(t, g, env)
	for _, f := range []string{"gpu.edgeTempC", "gpu.powerW"} {
		r := s.Unreadable[Key(f, nv1)]
		if !strings.Contains(r, "nvidia-smi") || !strings.Contains(r, "libnvidia-ml") {
			t.Errorf("%s: with neither source the reason names both: %q", f, r)
		}
	}
	if len(s.Values) != 0 {
		t.Errorf("with neither source nothing is read: %v", s.Values)
	}
}

// nvidiaNotSupported is an NVML that answers NOT_SUPPORTED for every NVIDIA
// device's temperature and power.
func nvidiaNotSupported(addrs []string) (map[string]nvml.Reading, error) {
	out := map[string]nvml.Reading{}
	for _, a := range addrs {
		na := nvml.Value{State: nvml.NotSupported, Why: "Not Supported"}
		out[a] = nvml.Reading{TemperatureC: na, PowerW: na}
	}
	return out, nil
}

// settledGPUCollector is a gpu collector whose NVIDIA cache already holds a
// read of root's NVIDIA devices from read.
func settledGPUCollector(t *testing.T, root string, read nvml.ReadFunc) gpuCollector {
	t.Helper()
	g := gpuCollector{nvidia: newNvidiaGPU(read, noSMI(t))}
	if env := (Env{SysfsRoot: root}); len(nvidiaAddrs(env)) > 0 {
		settleGPU(t, g, env)
	}
	return g
}
