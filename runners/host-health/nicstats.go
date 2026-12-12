package main

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
)

// ---------------------------------------------------------------------------
// driver-independent NIC health: netdev error counters, NIC temperature,
// driver name, RDMA hw_counters
// ---------------------------------------------------------------------------
//
// What this reads. Plain sysfs files the kernel documents, so it works for a
// ConnectX, a BlueField function seen from the host, and a Pensando ionic port
// alike, with no vendor tool. devlink health reporters are in devlink.go.
//
// What it deliberately does NOT read, and why:
//
//   - Firmware inventory (/sys/class/infiniband/*/fw_ver and the like) is owned
//     by the firmware inventory work in #834; it is not duplicated here.
//   - FEC corrected/uncorrectable counters and module DOM are ethtool-only and
//     are being added by #833.
//   - devlink dev info: the version strings are firmware inventory, #834's.
//   - BlueField DPU mode and the Arm-side OS, firmware and health: visible only
//     from the DPU's own Arm cores or through vendor tooling, so out of scope
//     for a host-side runner.
//
// The netdev counters are the kernel's generic rtnl_link_stats64 set, documented
// in Documentation/ABI/testing/sysfs-class-net-statistics, and every driver
// fills the ones it can. That is the "other drivers" answer: one table keyed on
// the kernel's names rather than on the vendor's.

// netErrCounters are the error counters worth a gate. rx_dropped and tx_dropped
// are left out on purpose: a drop is routinely benign (unknown protocol, a
// closed socket) and would make `Equal 0` a gate that condemns healthy nodes.
var netErrCounters = []struct{ file, key string }{
	{"rx_errors", "nic_rx_errors"},
	{"tx_errors", "nic_tx_errors"},
	{"rx_crc_errors", "nic_rx_crc_errors"},
	{"rx_missed_errors", "nic_rx_missed_errors"},
}

type nicHealthSample struct {
	// ifaces is how many physical interfaces were scanned.
	ifaces int
	// counters holds the per-key sum over every interface; ok is false for a
	// key unreadable on any interface, so the aggregate is omitted, never
	// under-reported.
	counters map[string]int64
	ok       map[string]bool

	drivers map[string]bool
	// rdma is every hw_counters file NOT already handled by fabricCounters,
	// summed by name across devices and ports. Names are whatever the driver
	// (or, for ionic, the device firmware) publishes, so they are evidence.
	rdma     map[string]int64
	tempC    float64
	tempSeen bool
}

// probeNICHealth scans physical interfaces (those with a backing device, the
// same filter as probeNIC) and the InfiniBand devices.
func probeNICHealth(sysfsRoot string) nicHealthSample {
	s := nicHealthSample{
		counters: map[string]int64{}, ok: map[string]bool{},
		drivers: map[string]bool{}, rdma: map[string]int64{},
	}
	for _, c := range netErrCounters {
		s.ok[c.key] = true
	}
	entries, _ := os.ReadDir(filepath.Join(sysfsRoot, "class", "net"))
	for _, e := range entries {
		if e.Name() == "lo" {
			continue
		}
		ifdir := filepath.Join(sysfsRoot, "class", "net", e.Name())
		if _, err := os.Stat(filepath.Join(ifdir, "device")); err != nil {
			continue // virtual interface
		}
		s.ifaces++
		if target, err := os.Readlink(filepath.Join(ifdir, "device", "driver")); err == nil {
			s.drivers[filepath.Base(target)] = true
		}
		for _, c := range netErrCounters {
			if n, ok := readSysfsInt(filepath.Join(ifdir, "statistics", c.file)); ok {
				s.counters[c.key] += n
			} else {
				s.ok[c.key] = false
			}
		}
		s.readHwmonTemp(filepath.Join(ifdir, "device"))
	}
	ibDevs, _ := os.ReadDir(filepath.Join(sysfsRoot, "class", "infiniband"))
	for _, d := range ibDevs {
		devdir := filepath.Join(sysfsRoot, "class", "infiniband", d.Name())
		s.readRDMAHwCounters(filepath.Join(devdir, "hw_counters"))
		ports, _ := os.ReadDir(filepath.Join(devdir, "ports"))
		for _, p := range ports {
			s.readRDMAHwCounters(filepath.Join(devdir, "ports", p.Name(), "hw_counters"))
		}
	}
	return s
}

// readHwmonTemp folds the hottest temp*_input under <device>/hwmon/hwmon*/ into
// the sample. The attribute is millidegrees Celsius (Documentation/hwmon/
// sysfs-interface). A NIC whose driver or firmware registers no hwmon device
// simply contributes nothing, which is omission rather than a zero.
func (s *nicHealthSample) readHwmonTemp(devdir string) {
	files, _ := filepath.Glob(filepath.Join(devdir, "hwmon", "hwmon*", "temp*_input"))
	for _, f := range files {
		raw, ok := readSysfsString(f)
		if !ok {
			continue
		}
		milli, err := strconv.ParseInt(raw, 10, 64)
		if err != nil {
			continue
		}
		c := float64(milli) / 1000
		if !s.tempSeen || c > s.tempC {
			s.tempC, s.tempSeen = c, true
		}
	}
}

// readRDMAHwCounters folds every numeric file of one hw_counters directory into
// the sample. The directory may sit under the device, the port, or both
// (Documentation/ABI/stable/sysfs-class-infiniband). `lifespan` is the refresh
// interval control, not a counter. Counters fabricCounters already reads are
// skipped so nothing is reported twice.
func (s *nicHealthSample) readRDMAHwCounters(dir string) {
	files, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, f := range files {
		name := f.Name()
		if name == "lifespan" || fabricHwCounterFiles[name] {
			continue
		}
		if n, ok := readSysfsInt(filepath.Join(dir, name)); ok {
			s.rdma[name] += n
		}
	}
}

// maxRDMAEvidence bounds the label; firmware-defined sets can run to hundreds.
const maxRDMAEvidence = 48

// emitRDMAHwCounters reports, as ONE evidence label, every non-allow-listed
// counter that moved during the window. A per-counter metric would need a
// registered name per counter, and gating on a name a driver may rename or drop
// is exactly what the allow-list (fabricCounters) exists to avoid.
func emitRDMAHwCounters(out *emitter, before, after nicHealthSample) {
	if len(after.rdma) == 0 {
		return
	}
	var moved []string
	for name, a := range after.rdma {
		if b, ok := before.rdma[name]; ok {
			if d, _ := delta(b, a, true, true); d > 0 {
				moved = append(moved, fmt.Sprintf("%s=%d", sanitizeLabel(name), d))
			}
		}
	}
	sort.Strings(moved)
	if len(moved) > maxRDMAEvidence {
		moved = append(moved[:maxRDMAEvidence], "truncated")
	}
	if len(moved) == 0 {
		out.set("rdma_hw_counters", "none")
		return
	}
	out.set("rdma_hw_counters", strings.Join(moved, ","))
}

// sanitizeLabel keeps a firmware-supplied counter name from breaking the
// one-line key=value output.
func sanitizeLabel(s string) string {
	return strings.Map(func(r rune) rune {
		if r <= ' ' || r == ',' || r == '=' || r > '~' {
			return '_'
		}
		return r
	}, s)
}

func emitNICHealth(out *emitter, before, after nicHealthSample) {
	emitRDMAHwCounters(out, before, after)
	if after.ifaces == 0 {
		return // nothing visible; nic_status already says so
	}
	if len(after.drivers) > 0 {
		out.set("nic_drivers", joinSorted(after.drivers))
	}
	if after.tempSeen {
		out.set("nic_temp_c", strconv.FormatFloat(after.tempC, 'f', 1, 64))
	}
	for _, c := range netErrCounters {
		if !after.ok[c.key] {
			continue
		}
		out.setInt(c.key+"_total", after.counters[c.key])
		if d, ok := delta(before.counters[c.key], after.counters[c.key],
			before.ok[c.key] && before.ifaces > 0, true); ok {
			out.setInt(c.key, d)
		}
	}
}

func joinSorted(set map[string]bool) string {
	l := make([]string, 0, len(set))
	for k := range set {
		l = append(l, k)
	}
	sort.Strings(l)
	return strings.Join(l, ",")
}

// fabricHwCounterFiles is the set of hw_counters file names fabricCounters
// already reads, for the generic evidence scan to skip.
var fabricHwCounterFiles = func() map[string]bool {
	m := map[string]bool{}
	for _, c := range fabricCounters {
		if c.dir == "hw_counters" {
			m[c.file] = true
		}
	}
	return m
}()
