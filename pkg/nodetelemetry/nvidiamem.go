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

	"github.com/baldwinSPC/glimmer-burnin/pkg/nvml"
)

// NVIDIA device-memory health in the node series (#952): the volatile ECC
// counters, the row remapper's pending and failure states, and the PCIe link as
// trained against its maximum. The CUDA runners read the same through NVML
// around their own windows (runners/*/mem_health.h); this is the node-wide
// reading over every test's window, including the Go soaks that never open a
// GPU.
//
// It reads NVML in process (pkg/nvml, #647) where the binary can load it: the
// node agent is built with cgo on a glibc base for exactly this, and dlopens
// the driver's libnvidia-ml, never linking it. Where NVML is not available —
// a binary built without cgo, as the runner images and the released CLI are,
// or no libnvidia-ml on the loader path — it falls back to nvidia-smi, the
// driver's own tool, for host-health's reason (runners/host-health/nvidia.go).
// Both report the same fields with the same rules.
//
// An nvidia-smi call walks every GPU and can take a second or more, longer
// than the sampling interval, so the collector owns a cache: each sample
// reports the most recent completed read and, when that is older than
// nvidiaMemRefresh, starts the next one in the background. A sample before
// the first read has finished records every device unreadable with that
// reason, never a zero.
//
// The rules are the runners': ECC switched off is unreadable (its counters are
// not a measurement, and turning ECC off must not pass an ECC gate); a part
// with no ECC subsystem is unreadable with that reason, which the window fold
// turns into n/a.
func init() {
	for _, f := range []Field{
		{Name: "nvidiamem.eccCorrected", Kind: Counter, Fold: FoldIncrease, Metric: "nodeGpuEccCorrectedErrors",
			Help: "NVML volatile corrected ECC total (nvidia-smi ecc.errors.corrected.volatile.total)"},
		{Name: "nvidiamem.eccUncorrected", Kind: Counter, Fold: FoldIncrease, Metric: "nodeGpuEccUncorrectedErrors",
			Help: "NVML volatile uncorrected ECC total (nvidia-smi ecc.errors.uncorrected.volatile.total)"},
		{Name: "nvidiamem.remapPending", Kind: Gauge, Fold: FoldMax, Metric: "nodeGpuRemapPending",
			Help: "NVML remapped rows pending (nvidia-smi remapped_rows.pending): 1 while a row remap awaits a GPU reset"},
		{Name: "nvidiamem.remapFailure", Kind: Gauge, Fold: FoldMax, Metric: "nodeGpuRemapFailure",
			Help: "NVML remapped rows failure (nvidia-smi remapped_rows.failure): 1 once a row remap has failed (no spare rows left)"},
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
	RegisterCollector(&nvidiaMemCollector{query: queryNvidiaSMI, nvml: nvml.Default().Read, now: time.Now})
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
	// nvml reads in process; nil reads nvidia-smi only.
	nvml nvml.ReadFunc
	now  func() time.Time

	mu       sync.Mutex
	rows     map[string]nvidiaRow // normalised PCI address -> the device's cells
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
		go c.refresh(context.WithoutCancel(ctx), addrs)
	}
	have, rows, err := c.have, c.rows, c.err
	c.mu.Unlock()

	for _, addr := range addrs {
		switch {
		case !have:
			unreadAll(s, addr, c.firstRead())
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

func (c *nvidiaMemCollector) firstRead() string {
	if c.nvml != nil {
		return "the first NVML read has not finished"
	}
	return "the first nvidia-smi read has not finished"
}

// refresh runs one read, NVML first, and stores it.
func (c *nvidiaMemCollector) refresh(ctx context.Context, addrs []string) {
	var rows map[string]nvidiaRow
	var nvErr error
	if c.nvml != nil {
		var got map[string]nvml.Reading
		if got, nvErr = c.nvml(addrs); nvErr == nil {
			rows = make(map[string]nvidiaRow, len(got))
			for addr, r := range got {
				rows[normalisePCI(addr)] = nvmlRow(r)
			}
		}
	}
	var err error
	if rows == nil {
		var out []byte
		if out, err = c.query(ctx); err == nil {
			var smi map[string][]string
			if smi, err = parseNvidiaMem(out); err == nil {
				rows = make(map[string]nvidiaRow, len(smi))
				for addr, row := range smi {
					rows[addr] = smiRow(row)
				}
			}
		}
		if err != nil && nvErr != nil {
			err = fmt.Errorf("%w (and %v)", err, nvErr)
		}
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

// nvidiaRow is one device's reading from either source, already judged.
type nvidiaRow struct {
	// eccWhy is why the ECC columns are not a measurement; "" when ECC is on.
	eccWhy string
	// eccAbsent: ECC is switched off or the part has none, so the ECC columns
	// are n/a; otherwise a set eccWhy leaves them unreadable.
	eccAbsent bool
	// cells holds every column after the address and the mode.
	cells map[string]nvidiaCell
}

// nvidiaCell is one column: a value when why is "", else n/a (absent) or a
// failed read.
type nvidiaCell struct {
	v      float64
	absent bool
	why    string
}

// smiRow judges one nvidia-smi csv row.
func smiRow(row []string) nvidiaRow {
	out := nvidiaRow{cells: map[string]nvidiaCell{}}
	mode := strings.ToLower(strings.TrimSpace(row[1]))
	switch {
	case mode == "enabled":
	case mode == "disabled":
		out.eccWhy, out.eccAbsent = "ECC is switched off, so its counters are not a measurement", true
	case notSupported(mode):
		out.eccWhy, out.eccAbsent = "no ECC subsystem (nvidia-smi reports "+strings.TrimSpace(row[1])+" for the ECC mode)", true
	default:
		out.eccWhy = "ECC mode unreadable: " + strings.TrimSpace(row[1])
	}
	for i := 2; i < len(nvidiaMemColumns); i++ {
		col := nvidiaMemColumns[i]
		v, why := smiNumber(row[i])
		c := nvidiaCell{v: v}
		if why != "" {
			c = nvidiaCell{why: col + ": " + why, absent: notSupported(strings.ToLower(strings.TrimSpace(row[i])))}
		}
		out.cells[col] = c
	}
	return out
}

// nvmlRow judges one NVML reading with the same rules: only NOT_SUPPORTED is
// n/a, and ECC switched off or absent leaves the ECC columns n/a.
func nvmlRow(r nvml.Reading) nvidiaRow {
	out := nvidiaRow{cells: map[string]nvidiaCell{}}
	switch r.Ecc {
	case nvml.EccEnabled:
	case nvml.EccDisabled, nvml.EccAbsent:
		out.eccWhy, out.eccAbsent = r.EccWhy, true
	default:
		out.eccWhy = r.EccWhy
	}
	for col, v := range map[string]nvml.Value{
		"ecc.errors.corrected.volatile.total":   r.EccCorrected,
		"ecc.errors.uncorrected.volatile.total": r.EccUncorrected,
		"remapped_rows.pending":                 r.RemapPending,
		"remapped_rows.failure":                 r.RemapFailure,
		"pcie.link.gen.current":                 r.PCIeGen,
		"pcie.link.gen.max":                     r.PCIeGenMax,
		"pcie.link.width.current":               r.PCIeWidth,
		"pcie.link.width.max":                   r.PCIeWidthMax,
	} {
		switch v.State {
		case nvml.Read:
			out.cells[col] = nvidiaCell{v: v.V}
		case nvml.NotSupported:
			out.cells[col] = nvidiaCell{absent: true, why: "NVML: " + v.Why}
		default:
			out.cells[col] = nvidiaCell{why: "NVML: " + v.Why}
		}
	}
	return out
}

func emitNvidiaRow(s *Sample, addr string, row nvidiaRow) {
	for i := 2; i < len(nvidiaMemColumns); i++ {
		col := nvidiaMemColumns[i]
		f := nvidiaMemFields[col]
		if eccColumns[col] && row.eccWhy != "" {
			if row.eccAbsent {
				// No ECC on this part, or switched off: nothing to read.
				s.Absent(f, addr, row.eccWhy)
			} else {
				s.Unread(f, addr, row.eccWhy)
			}
			continue
		}
		c, ok := row.cells[col]
		switch {
		case !ok:
			s.Unread(f, addr, col+": not read")
		case c.why == "":
			s.Set(f, addr, c.v)
		case c.absent:
			s.Absent(f, addr, c.why)
		default:
			s.Unread(f, addr, c.why)
		}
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
