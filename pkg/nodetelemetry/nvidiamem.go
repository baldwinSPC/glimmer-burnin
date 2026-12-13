// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package nodetelemetry

import (
	"context"
	"encoding/csv"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// NVIDIA device-memory health in the node series (#952): the volatile ECC
// counters, the row remapper's pending and failure states, and the PCIe link as
// trained against its maximum. The CUDA runners read the same through NVML
// around their own windows (runners/*/mem_health.h); this is the node-wide
// reading over every test's window, including the Go soaks that never open a
// GPU.
//
// It reads nvidia-smi rather than NVML, for host-health's reason
// (runners/host-health/nvidia.go): this package links no NVIDIA library and
// uses no cgo, and nvidia-smi is the driver's own tool, present wherever the
// container runtime injects the "utility" capability.
//
// One call walks every GPU and can take a second or more, longer than the
// sampling interval, so the collector owns a cache: each sample reports the
// most recent completed read and, when that is older than nvidiaMemRefresh,
// starts the next one in the background. A sample before the first read has
// finished records every device unreadable with that reason, never a zero.
//
// The rules are the runners': ECC switched off is unreadable (its counters are
// not a measurement, and turning ECC off must not pass an ECC gate); a part
// with no ECC subsystem is unreadable with that reason, which the window fold
// turns into n/a.
func init() {
	for _, f := range []Field{
		{Name: "nvidiamem.eccCorrected", Kind: Counter, Fold: FoldIncrease, Metric: "nodeGpuEccCorrectedErrors",
			Help: "nvidia-smi ecc.errors.corrected.volatile.total (NVML volatile corrected ECC count)"},
		{Name: "nvidiamem.eccUncorrected", Kind: Counter, Fold: FoldIncrease, Metric: "nodeGpuEccUncorrectedErrors",
			Help: "nvidia-smi ecc.errors.uncorrected.volatile.total (NVML volatile uncorrected ECC count)"},
		{Name: "nvidiamem.remapPending", Kind: Gauge, Fold: FoldMax, Metric: "nodeGpuRemapPending",
			Help: "nvidia-smi remapped_rows.pending: 1 while a row remap awaits a GPU reset"},
		{Name: "nvidiamem.remapFailure", Kind: Gauge, Fold: FoldMax, Metric: "nodeGpuRemapFailure",
			Help: "nvidia-smi remapped_rows.failure: 1 once a row remap has failed (no spare rows left)"},
		{Name: "nvidiamem.pcieLinkGen", Kind: Gauge,
			Help: "nvidia-smi pcie.link.gen.current; drops at idle to save power, so read it beside the load"},
		{Name: "nvidiamem.pcieLinkGenMax", Kind: Gauge,
			Help: "nvidia-smi pcie.link.gen.max, the most the device and the slot allow"},
		{Name: "nvidiamem.pcieLinkWidth", Kind: Gauge, Help: "nvidia-smi pcie.link.width.current, lanes"},
		{Name: "nvidiamem.pcieLinkWidthMax", Kind: Gauge, Help: "nvidia-smi pcie.link.width.max, lanes"},
	} {
		f.Source, f.Instance = "nvidiamem", "device"
		RegisterField(f)
	}
	RegisterCollector(&nvidiaMemCollector{query: queryNvidiaSMI, now: time.Now})
}

// nvidiaMemColumns are the nvidia-smi --query-gpu fields, in order. Every one
// predates the remapper (R450), so no driver this project supports rejects the
// query as a whole.
var nvidiaMemColumns = []string{
	"pci.bus_id", "ecc.mode.current",
	"ecc.errors.corrected.volatile.total", "ecc.errors.uncorrected.volatile.total",
	"remapped_rows.pending", "remapped_rows.failure",
	"pcie.link.gen.current", "pcie.link.gen.max", "pcie.link.width.current", "pcie.link.width.max",
}

// nvidiaMemFields maps a column to the field it fills; the first two columns
// are the device and the ECC mode.
var nvidiaMemFields = map[string]string{
	"ecc.errors.corrected.volatile.total":   "nvidiamem.eccCorrected",
	"ecc.errors.uncorrected.volatile.total": "nvidiamem.eccUncorrected",
	"remapped_rows.pending":                 "nvidiamem.remapPending",
	"remapped_rows.failure":                 "nvidiamem.remapFailure",
	"pcie.link.gen.current":                 "nvidiamem.pcieLinkGen",
	"pcie.link.gen.max":                     "nvidiamem.pcieLinkGenMax",
	"pcie.link.width.current":               "nvidiamem.pcieLinkWidth",
	"pcie.link.width.max":                   "nvidiamem.pcieLinkWidthMax",
}

// eccColumns need ECC on to mean anything.
var eccColumns = map[string]bool{
	"ecc.errors.corrected.volatile.total": true, "ecc.errors.uncorrected.volatile.total": true,
	"remapped_rows.pending": true, "remapped_rows.failure": true,
}

const (
	// nvidiaMemRefresh is how old the cached read may get before the next one
	// starts. ECC and remap state change rarely; five seconds still puts several
	// reads inside the shortest test window.
	nvidiaMemRefresh = 5 * time.Second
	// nvidiaMemTimeout bounds one nvidia-smi call. A hung call leaves the cache
	// at its last read, which ages, rather than stalling the sampler.
	nvidiaMemTimeout = 60 * time.Second
)

func queryNvidiaSMI(ctx context.Context) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, nvidiaMemTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, "nvidia-smi",
		"--query-gpu="+strings.Join(nvidiaMemColumns, ","), "--format=csv,noheader,nounits")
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

type nvidiaMemCollector struct {
	query func(context.Context) ([]byte, error)
	now   func() time.Time

	mu       sync.Mutex
	rows     map[string][]string // normalised PCI address -> the row's columns
	err      error
	at       time.Time
	have     bool
	inflight bool
}

func (*nvidiaMemCollector) Name() string { return "nvidiamem" }

func (c *nvidiaMemCollector) Collect(ctx context.Context, env Env, s *Sample) {
	addrs := nvidiaAddrs(env)
	if len(addrs) == 0 {
		for _, f := range nvidiaMemFields {
			s.Absent(f, "", "no NVIDIA accelerator on the PCI bus")
		}
		return
	}

	c.mu.Lock()
	if !c.inflight && (!c.have || c.now().Sub(c.at) >= nvidiaMemRefresh) {
		c.inflight = true
		// The read outlives this Collect call, so it keeps the sample's values
		// but not its cancellation; nvidiaMemTimeout bounds it instead.
		go c.refresh(context.WithoutCancel(ctx))
	}
	have, rows, err := c.have, c.rows, c.err
	c.mu.Unlock()

	for _, addr := range addrs {
		switch {
		case !have:
			unreadAll(s, addr, "the first nvidia-smi read has not finished")
		case err != nil:
			unreadAll(s, addr, err.Error())
		default:
			row, ok := rows[addr]
			if !ok {
				unreadAll(s, addr, "nvidia-smi did not list this device")
				continue
			}
			emitNvidiaRow(s, addr, row)
		}
	}
}

// refresh runs one nvidia-smi read and stores it.
func (c *nvidiaMemCollector) refresh(ctx context.Context) {
	out, err := c.query(ctx)
	var rows map[string][]string
	if err == nil {
		rows, err = parseNvidiaMem(out)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.rows, c.err, c.at, c.have, c.inflight = rows, err, c.now(), true, false
}

func unreadAll(s *Sample, addr, reason string) {
	for _, f := range nvidiaMemFields {
		s.Unread(f, addr, reason)
	}
}

func emitNvidiaRow(s *Sample, addr string, row []string) {
	mode := strings.ToLower(strings.TrimSpace(row[1]))
	eccWhy := ""
	switch {
	case mode == "enabled":
	case mode == "disabled":
		eccWhy = "ECC is switched off, so its counters are not a measurement"
	case notSupported(mode):
		eccWhy = "no ECC subsystem (nvidia-smi reports " + strings.TrimSpace(row[1]) + " for the ECC mode)"
	default:
		eccWhy = "ECC mode unreadable: " + strings.TrimSpace(row[1])
	}
	for i := 2; i < len(nvidiaMemColumns); i++ {
		col := nvidiaMemColumns[i]
		f := nvidiaMemFields[col]
		if eccColumns[col] && eccWhy != "" {
			if mode == "disabled" || notSupported(mode) {
				// No ECC on this part, or switched off: nothing to read.
				s.Absent(f, addr, eccWhy)
			} else {
				s.Unread(f, addr, eccWhy)
			}
			continue
		}
		v, why := smiNumber(row[i])
		if why != "" {
			if notSupported(strings.ToLower(strings.TrimSpace(row[i]))) {
				s.Absent(f, addr, col+": "+why)
			} else {
				s.Unread(f, addr, col+": "+why)
			}
			continue
		}
		s.Set(f, addr, v)
	}
}

// smiNumber reads one nvidia-smi cell: a number, or yes/no for the remap
// states. Anything else is unreadable, with nvidia-smi's own word for it.
func smiNumber(raw string) (float64, string) {
	v := strings.TrimSpace(raw)
	switch strings.ToLower(v) {
	case "yes":
		return 1, ""
	case "no":
		return 0, ""
	}
	if notSupported(strings.ToLower(v)) {
		return 0, "nvidia-smi reports " + v
	}
	n, err := strconv.ParseFloat(v, 64)
	if err != nil {
		return 0, fmt.Sprintf("not a number: %q", v)
	}
	return n, ""
}

func notSupported(lower string) bool {
	return strings.Contains(lower, "n/a") || strings.Contains(lower, "not supported")
}

// parseNvidiaMem reads the csv, keyed by normalised PCI address.
func parseNvidiaMem(out []byte) (map[string][]string, error) {
	r := csv.NewReader(strings.NewReader(string(out)))
	r.TrimLeadingSpace = true
	r.FieldsPerRecord = -1
	recs, err := r.ReadAll()
	if err != nil {
		return nil, fmt.Errorf("parsing nvidia-smi csv: %w", err)
	}
	rows := map[string][]string{}
	for _, rec := range recs {
		if len(rec) != len(nvidiaMemColumns) {
			return nil, fmt.Errorf("nvidia-smi returned %d values for %d fields", len(rec), len(nvidiaMemColumns))
		}
		rows[normalisePCI(rec[0])] = rec
	}
	return rows, nil
}

// normalisePCI gives an address the sysfs spelling: lower case, a four-digit
// domain (nvidia-smi prints eight) and a function number.
func normalisePCI(raw string) string {
	a := strings.ToLower(strings.TrimSpace(raw))
	if i := strings.Index(a, ":"); i > 4 && strings.Trim(a[:i-4], "0") == "" {
		a = a[i-4:]
	}
	if !strings.Contains(a, ".") {
		a += ".0"
	}
	return a
}

// nvidiaAddrs lists the NVIDIA display and processing accelerators on the PCI
// bus, the same set gpu.go walks, sorted.
func nvidiaAddrs(env Env) []string {
	root := filepath.Join(env.Sysfs(), "bus", "pci", "devices")
	ents, _ := os.ReadDir(root)
	var out []string
	for _, e := range ents {
		dev := filepath.Join(root, e.Name())
		class := readString(filepath.Join(dev, "class"))
		if !strings.HasPrefix(class, "0x03") && !strings.HasPrefix(class, "0x1200") {
			continue
		}
		if readString(filepath.Join(dev, "vendor")) == "0x10de" {
			out = append(out, e.Name())
		}
	}
	sort.Strings(out)
	return out
}
