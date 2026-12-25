// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package nodetelemetry

import (
	"context"
	"encoding/csv"
	"errors"
	"fmt"
	"os/exec"
	"strings"
	"sync"
	"time"

	"github.com/baldwinSPC/glimmer-burnin/pkg/nvml"
)

// NVIDIA devices in the gpu source (#647): temperature and power, read through
// NVML in process (pkg/nvml) where the binary can load it, else with one
// nvidia-smi call for the whole host. It applies the node agent snapshot's
// rules: NVML first, nvidia-smi when NVML is not available, and when both fail
// every NVIDIA value is unreadable with both reasons, never zero.
//
// Collect is synchronous and must return within the sampling interval, but
// nvmlInit can take seconds on a large node and an nvidia-smi call a second or
// more. So Collect never reads a device. It reports the cache, and each call
// starts the next read on its own goroutine when none is running: the cache is
// refreshed at the sampling period. NVML is initialised once, by the first of
// those reads, in the background. While an NVML call (the first one is
// nvmlInit) has not answered within nvidiaGPUNVMLWait, the read falls back to
// nvidia-smi and the NVML call is left to finish; no second one is started
// behind it.
//
// A cached read older than the stale bound is unreadable, not reported: a
// read that hangs (a lost GPU can stall the driver) must not keep publishing
// the last temperature it saw.
//
// Which field: NVML_TEMPERATURE_GPU (nvidia-smi temperature.gpu) is the GPU
// die sensor. It is not the hotspot that gpu.junctionTempC and its
// acceptance metric nodeGpuJunctionTempC promise, and a die reading there
// would understate a hotspot ceiling. It fills gpu.edgeTempC, which has no
// window metric.
//
// gpu.junctionTempC is NVML_TEMPERATURE_GPU_MAX, the hottest part of the die,
// which NVML added in v615 (#1270). It is read through NVML only: a driver or
// part without it is n/a, never the die temperature, and a failed read is
// unreadable. The nvidia-smi fallback has no hotspot, so a node where NVML has
// never answered reports it n/a; once NVML has answered on this node, a read
// without an NVML answer is unreadable, so a hung NVML cannot turn a measured
// hotspot into n/a. gpu.memTempC has no source in this reader and stays n/a.

const (
	// nvidiaGPUNVMLWait is how long one refresh waits on NVML before it reads
	// nvidia-smi instead. nvmlInit on a large node can take seconds.
	nvidiaGPUNVMLWait = 5 * time.Second
	// nvidiaGPUStaleFloor is the least age at which a cached read is stale:
	// an nvidia-smi fallback can take a second or more, longer than a 1 s
	// sampling period. Otherwise the bound is three sampling periods.
	nvidiaGPUStaleFloor = 15 * time.Second
)

// nvidiaGPUColumns are the nvidia-smi --query-gpu fields the fallback reads.
var nvidiaGPUColumns = []string{"pci.bus_id", "temperature.gpu", "power.draw"}

func queryNvidiaGPU(ctx context.Context) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, nvidiaMemTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, "nvidia-smi",
		"--query-gpu="+strings.Join(nvidiaGPUColumns, ","), "--format=csv,noheader,nounits")
	out, err := cmd.Output()
	if err != nil {
		var ee *exec.ExitError
		if errors.As(err, &ee) && len(ee.Stderr) > 0 {
			return nil, fmt.Errorf("nvidia-smi: %v: %s", err, strings.TrimSpace(string(ee.Stderr)))
		}
		return nil, fmt.Errorf("nvidia-smi: %w", err)
	}
	return out, nil
}

// nvidiaGPUReading is one device's temperature and power, already judged.
type nvidiaGPUReading struct {
	temp, power nvidiaCell
	// hotspot is NVML_TEMPERATURE_GPU_MAX; set only when NVML answered.
	hotspot nvidiaCell
}

// nvidiaGPU is the gpu source's cache of NVIDIA readings.
type nvidiaGPU struct {
	// nvml reads in process; nil reads nvidia-smi only.
	nvml  nvml.ReadFunc
	query func(context.Context) ([]byte, error)
	now   func() time.Time
	// nvmlWait bounds one refresh's wait on NVML; zero is nvidiaGPUNVMLWait.
	nvmlWait time.Duration

	mu       sync.Mutex
	readings map[string]nvidiaGPUReading // normalised PCI address
	err      error
	// viaNVML: the cached readings came from NVML, so they carry the hotspot.
	viaNVML bool
	// nvmlSeen: NVML has answered a read on this node at least once.
	nvmlSeen bool
	// nvmlErr is why the cached read did not come from NVML.
	nvmlErr  error
	at       time.Time // when the cached read finished
	have     bool
	inflight bool
	started  time.Time // when the running read started
	// lastCollect and period measure the sampling period, which the stale
	// bound follows.
	lastCollect time.Time
	period      time.Duration
	// nvmlBusy: an NVML call (perhaps a slow nvmlInit) has not returned.
	nvmlBusy  bool
	nvmlSince time.Time
}

func newNvidiaGPU(read nvml.ReadFunc, query func(context.Context) ([]byte, error)) *nvidiaGPU {
	return &nvidiaGPU{nvml: read, query: query, now: time.Now}
}

// collect reports every NVIDIA device in addrs from the cache, and starts the
// next read if none is running. It never waits on a read.
func (c *nvidiaGPU) collect(ctx context.Context, addrs []string, s *Sample) {
	for _, addr := range addrs {
		s.Absent("gpu.memTempC", addr, "NVIDIA: NVML's GPU temperatures are the die and its hottest part, not a memory sensor; this reader has none")
	}

	now := c.now()
	c.mu.Lock()
	if !c.lastCollect.IsZero() && now.After(c.lastCollect) {
		c.period = now.Sub(c.lastCollect)
	}
	c.lastCollect = now
	if !c.inflight {
		c.inflight, c.started = true, now
		// The read outlives this Collect call, so it keeps the sample's values
		// but not its cancellation; nvidiaMemTimeout bounds nvidia-smi and
		// nvmlWait bounds the wait on NVML.
		go c.refresh(context.WithoutCancel(ctx), addrs)
	}
	have, readings, err, at, started, inflight := c.have, c.readings, c.err, c.at, c.started, c.inflight
	viaNVML, nvmlSeen, nvmlErr := c.viaNVML, c.nvmlSeen, c.nvmlErr
	stale := max(3*c.period, nvidiaGPUStaleFloor)
	c.mu.Unlock()

	reason := ""
	switch {
	case !have:
		reason = fmt.Sprintf("NVIDIA: the first read (NVML, else nvidia-smi) has not finished; it started %s ago", now.Sub(started).Round(time.Millisecond))
	case now.Sub(at) > stale:
		reason = fmt.Sprintf("NVIDIA: the last read finished %s ago, longer than %s, so it is not reported", now.Sub(at).Round(time.Millisecond), stale)
		if inflight {
			reason += fmt.Sprintf("; the next has been running for %s", now.Sub(started).Round(time.Millisecond))
		}
	case err != nil:
		reason = "NVIDIA: " + err.Error()
	}
	for _, addr := range addrs {
		r, ok := readings[addr]
		switch {
		case reason != "":
			s.Unread("gpu.edgeTempC", addr, reason)
			s.Unread("gpu.powerW", addr, reason)
		case !ok:
			s.Unread("gpu.edgeTempC", addr, "NVIDIA: the read did not list this device")
			s.Unread("gpu.powerW", addr, "NVIDIA: the read did not list this device")
		default:
			emitCell(s, "gpu.edgeTempC", addr, r.temp)
			emitCell(s, "gpu.powerW", addr, r.power)
		}
		switch {
		case reason == "" && ok && viaNVML:
			emitCell(s, "gpu.junctionTempC", addr, r.hotspot)
		case nvmlSeen:
			// NVML has answered here before, so the hotspot is a source this
			// node has, and this sample did not get it.
			why := reason
			switch {
			case why == "" && !ok:
				why = "NVIDIA: the read did not list this device"
			case why == "":
				why = "NVIDIA: the hotspot is read only through NVML, and this read fell back to nvidia-smi"
				if nvmlErr != nil {
					why += ": " + nvmlErr.Error()
				}
			}
			s.Unread("gpu.junctionTempC", addr, why)
		default:
			why := "NVIDIA: the hotspot (NVML_TEMPERATURE_GPU_MAX) is read only through NVML, which has not answered on this node"
			if nvmlErr != nil {
				why += ": " + nvmlErr.Error()
			}
			s.Absent("gpu.junctionTempC", addr, why)
		}
	}
}

func emitCell(s *Sample, f, addr string, c nvidiaCell) {
	switch {
	case c.why == "":
		s.Set(f, addr, c.v)
	case c.absent:
		s.Absent(f, addr, c.why)
	default:
		s.Unread(f, addr, c.why)
	}
}

// refresh runs one read, NVML first, and stores it.
func (c *nvidiaGPU) refresh(ctx context.Context, addrs []string) {
	var readings map[string]nvidiaGPUReading
	var nvErr, err error
	if c.nvml != nil {
		var got map[string]nvml.Reading
		if got, nvErr = c.readNVML(addrs); nvErr == nil {
			readings = make(map[string]nvidiaGPUReading, len(got))
			for addr, r := range got {
				readings[normalisePCI(addr)] = nvidiaGPUReading{temp: nvmlCell(r.TemperatureC), power: nvmlCell(r.PowerW), hotspot: nvmlCell(r.HotspotC)}
			}
		}
	}
	viaNVML := readings != nil
	if readings == nil {
		var out []byte
		if out, err = c.query(ctx); err == nil {
			readings, err = parseNvidiaGPU(out)
		}
		if err != nil && nvErr != nil {
			err = fmt.Errorf("%w (and %v)", err, nvErr)
		}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.readings, c.err, c.at, c.have, c.inflight = readings, err, c.now(), true, false
	c.viaNVML, c.nvmlErr = viaNVML, nvErr
	if viaNVML {
		c.nvmlSeen = true
	}
}

// readNVML calls NVML, waiting at most nvmlWait. A call that has not answered
// by then is left running, and until it returns no other is started: NVML
// reports itself unavailable for this read and the caller uses nvidia-smi.
func (c *nvidiaGPU) readNVML(addrs []string) (map[string]nvml.Reading, error) {
	c.mu.Lock()
	if c.nvmlBusy {
		since := c.nvmlSince
		c.mu.Unlock()
		return nil, fmt.Errorf("%w: an NVML call started %s ago has not returned (nvmlInit can take seconds)",
			nvml.ErrUnavailable, c.now().Sub(since).Round(time.Millisecond))
	}
	c.nvmlBusy, c.nvmlSince = true, c.now()
	c.mu.Unlock()

	type result struct {
		got map[string]nvml.Reading
		err error
	}
	done := make(chan result, 1)
	go func() {
		got, err := c.nvml(addrs)
		c.mu.Lock()
		c.nvmlBusy = false
		c.mu.Unlock()
		done <- result{got, err}
	}()
	wait := c.nvmlWait
	if wait <= 0 {
		wait = nvidiaGPUNVMLWait
	}
	t := time.NewTimer(wait)
	defer t.Stop()
	select {
	case r := <-done:
		return r.got, r.err
	case <-t.C:
		return nil, fmt.Errorf("%w: NVML did not answer within %s (nvmlInit can take seconds)", nvml.ErrUnavailable, wait)
	}
}

// nvmlCell judges one NVML value: only NOT_SUPPORTED is n/a.
func nvmlCell(v nvml.Value) nvidiaCell {
	switch v.State {
	case nvml.Read:
		return nvidiaCell{v: v.V}
	case nvml.NotSupported:
		return nvidiaCell{absent: true, why: "NVML: " + v.Why}
	default:
		return nvidiaCell{why: "NVML: " + v.Why}
	}
}

// parseNvidiaGPU reads the fallback's csv, keyed by normalised PCI address,
// with nvidiamem's cell rules: a number is a value, nvidia-smi's [N/A] or
// [Not Supported] is n/a, and anything else is unreadable.
func parseNvidiaGPU(out []byte) (map[string]nvidiaGPUReading, error) {
	r := csv.NewReader(strings.NewReader(string(out)))
	r.TrimLeadingSpace = true
	r.FieldsPerRecord = -1
	recs, err := r.ReadAll()
	if err != nil {
		return nil, fmt.Errorf("parsing nvidia-smi csv: %w", err)
	}
	rows := map[string]nvidiaGPUReading{}
	for _, rec := range recs {
		if len(rec) != len(nvidiaGPUColumns) {
			return nil, fmt.Errorf("nvidia-smi returned %d values for %d fields", len(rec), len(nvidiaGPUColumns))
		}
		rows[normalisePCI(rec[0])] = nvidiaGPUReading{temp: smiCell(nvidiaGPUColumns[1], rec[1]), power: smiCell(nvidiaGPUColumns[2], rec[2])}
	}
	return rows, nil
}

func smiCell(col, raw string) nvidiaCell {
	v, why := smiNumber(raw)
	if why == "" {
		return nvidiaCell{v: v}
	}
	return nvidiaCell{why: "nvidia-smi " + col + ": " + why, absent: notSupported(strings.ToLower(strings.TrimSpace(raw)))}
}
