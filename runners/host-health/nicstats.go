package main

import (
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
)

// ---------------------------------------------------------------------------
// driver-independent NIC health: netdev error counters, NIC temperature,
// firmware version, driver name
// ---------------------------------------------------------------------------
//
// What this reads, and why only this. Everything here is a plain sysfs file the
// kernel documents, so it works for a ConnectX, a BlueField function seen from
// the host, and a Pensando ionic port alike, with no vendor tool and no
// dependency.
//
// What it deliberately does NOT read, and why:
//
//   - devlink health reporters and `devlink dev info`: generic netlink only,
//     there is no sysfs form. Left for a follow-up that carries a netlink client.
//   - FEC corrected/uncorrectable counters, per-lane BER, module DOM
//     (temperature, TX/RX power): ethtool -S / ethtool netlink only.
//   - ionic RDMA hw_counters: their NAMES are supplied by the device firmware
//     at runtime (drivers/infiniband/hw/ionic), so a fixed table would be a
//     guess. mlx5's are already in fabricCounters.
//   - BlueField DPU mode and the Arm-side firmware: only visible from the
//     DPU's own Arm cores or through vendor tooling.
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

	drivers  map[string]bool
	fw       map[string]string // infiniband device -> fw_ver
	tempC    float64
	tempSeen bool
}

// probeNICHealth scans physical interfaces (those with a backing device, the
// same filter as probeNIC) and the InfiniBand devices.
func probeNICHealth(sysfsRoot string) nicHealthSample {
	s := nicHealthSample{
		counters: map[string]int64{}, ok: map[string]bool{},
		drivers: map[string]bool{}, fw: map[string]string{},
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
		if v, ok := readSysfsString(filepath.Join(sysfsRoot, "class", "infiniband", d.Name(), "fw_ver")); ok && v != "" {
			s.fw[d.Name()] = v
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

func emitNICHealth(out *emitter, before, after nicHealthSample) {
	if after.ifaces == 0 && len(after.fw) == 0 {
		return // nothing visible; nic_status already says so
	}
	if len(after.drivers) > 0 {
		out.set("nic_drivers", joinSorted(after.drivers))
	}
	if len(after.fw) > 0 {
		devs := make([]string, 0, len(after.fw))
		for d := range after.fw {
			devs = append(devs, d)
		}
		sort.Strings(devs)
		for i, d := range devs {
			devs[i] = d + "=" + after.fw[d]
		}
		out.set("nic_firmware_versions", strings.Join(devs, ","))
	}
	if after.tempSeen {
		out.set("nic_temp_c", strconv.FormatFloat(after.tempC, 'f', 1, 64))
	}
	if after.ifaces == 0 {
		return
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
