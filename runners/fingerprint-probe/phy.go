// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package main

import (
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
)

// PHY error counters as before/after deltas (#725).
//
// A marginal optic or cable passes a bandwidth test and then drops frames. The
// kernel counts the evidence — CRC errors on Ethernet, symbol errors and link
// error recoveries on InfiniBand — in plain sysfs files, and this file reads
// them twice, FINGERPRINT_PROBE_PHY_WINDOW_SECONDS apart, and reports what
// moved in between.
//
// WHAT IS DELIBERATELY NOT HERE. FEC corrected/uncorrected counts and pre/post
// FEC bit error rates are driver-keyed ethtool statistics (ethtool -S, or the
// ethtool netlink family), and module DOM (temperature, power, bias) is the
// module EEPROM behind ETHTOOL_GMODULEEEPROM. Neither is in sysfs; reading them
// means an ioctl or a generic-netlink client plus per-driver counter names that
// have to be confirmed against real hardware. None of that is emitted, so a
// gate on such a name fails closed. See the README.
//
// A DELTA IS ONLY HONEST OVER A WINDOW. With no window configured the deltas
// are "n/a", not 0: a node nobody watched did not have zero errors. The
// since-boot totals are reported as Evidence in every case.
//
// A counter that went backwards (driver reload, device reset) makes its delta
// "n/a"; it is not clamped to zero.

// envPhyWindow is how long, in seconds, the runner waits between its two reads
// of the counters. Unset or 0 means no window and no deltas.
const envPhyWindow = "FINGERPRINT_PROBE_PHY_WINDOW_SECONDS"

// maxPhyWindow bounds the wait: this is a probe, not a soak. A fabric soak runs
// the traffic; this runner only brackets it.
const maxPhyWindow = 600

var ethPhyCounters = []string{"rx_crc_errors", "rx_errors", "tx_errors"}

var ibPhyCounters = []string{"symbol_error", "link_error_recovery", "link_downed", "port_rcv_errors"}

// phySnapshot maps "eth|<iface>|<counter>" and "ib|<dev>/<port>|<counter>" to
// its value. A counter that could not be read is absent.
type phySnapshot struct {
	vals map[string]uint64
	// listed is false when the directory holding the class could not be read
	// at all, as opposed to holding no ports.
	ethListed, ibListed bool
	ethPorts, ibPorts   []string
}

func snapshotPhy(sysfs string, cfg linkConfig) phySnapshot {
	s := phySnapshot{vals: map[string]uint64{}}
	eth, ok := ethPorts(sysfs, cfg)
	s.ethListed = ok
	for _, p := range eth {
		s.ethPorts = append(s.ethPorts, p.name)
		for _, c := range ethPhyCounters {
			if v, ok := readCounter(filepath.Join(sysfs, "class", "net", p.name, "statistics", c)); ok {
				s.vals["eth|"+p.name+"|"+c] = v
			}
		}
	}
	ib, ok := ibPorts(sysfs, cfg)
	s.ibListed = ok
	for _, p := range ib {
		s.ibPorts = append(s.ibPorts, p.name)
		dev, num, _ := strings.Cut(p.name, "/")
		for _, c := range ibPhyCounters {
			if v, ok := readCounter(filepath.Join(sysfs, "class", "infiniband", dev, "ports", num, "counters", c)); ok {
				s.vals["ib|"+p.name+"|"+c] = v
			}
		}
	}
	return s
}

func readCounter(path string) (uint64, bool) {
	v, err := strconv.ParseUint(readTrim(path), 10, 64)
	return v, err == nil
}

// sumCounter totals one counter over the ports of a class. ok is false when the
// class could not be listed, a port is missing the counter in either snapshot,
// or any value went backwards: a partial sum is not the total. delta selects
// after-before; otherwise the since-boot value in `after`.
func sumCounter(kind string, ports []string, counter string, before, after phySnapshot, delta bool) (sum uint64, ok bool) {
	for _, p := range ports {
		k := kind + "|" + p + "|" + counter
		a, aok := after.vals[k]
		if !aok {
			return 0, false
		}
		if !delta {
			sum += a
			continue
		}
		b, bok := before.vals[k]
		if !bok || a < b {
			return 0, false
		}
		sum += a - b
	}
	return sum, true
}

func u(v uint64, ok bool) string {
	if !ok {
		return notAvailable
	}
	return strconv.FormatUint(v, 10)
}

// phyMetrics turns two snapshots and the window actually waited into metrics.
// window 0 means a single read.
func phyMetrics(before, after phySnapshot, window time.Duration) []kv {
	haveWindow := window > 0
	var out []kv

	type spec struct {
		kind, counter, delta, total string
		ports                       []string
		listed                      bool
	}
	specs := []spec{
		{"eth", "rx_crc_errors", "ethRxCrcErrorsDelta", "ethRxCrcErrorsTotal", after.ethPorts, after.ethListed},
		{"eth", "rx_errors", "ethRxErrorsDelta", "", after.ethPorts, after.ethListed},
		{"eth", "tx_errors", "ethTxErrorsDelta", "", after.ethPorts, after.ethListed},
		{"ib", "symbol_error", "ibSymbolErrorsDelta", "ibSymbolErrorsTotal", after.ibPorts, after.ibListed},
		{"ib", "link_error_recovery", "ibLinkErrorRecoveryDelta", "", after.ibPorts, after.ibListed},
		{"ib", "link_downed", "ibLinkDownedDelta", "", after.ibPorts, after.ibListed},
		{"ib", "port_rcv_errors", "ibPortRcvErrorsDelta", "", after.ibPorts, after.ibListed},
	}
	for _, sp := range specs {
		if sp.total != "" {
			v, ok := sumCounter(sp.kind, sp.ports, sp.counter, before, after, false)
			out = append(out, kv{sp.total, u(v, ok && sp.listed)})
		}
		if !haveWindow || !sp.listed {
			out = append(out, kv{sp.delta, notAvailable})
			continue
		}
		v, ok := sumCounter(sp.kind, sp.ports, sp.counter, before, after, true)
		out = append(out, kv{sp.delta, u(v, ok)})
	}
	if haveWindow {
		out = append(out, kv{"phyWindowS", trimFloat(window.Seconds())})
	} else {
		out = append(out, kv{"phyWindowS", "0"})
	}

	if haveWindow {
		if d := phyDetail(before, after); d != "" {
			out = append(out, kv{"phyErrorDetail", d})
		}
	}
	return out
}

// phyDetail names the ports whose counters moved, worst first.
func phyDetail(before, after phySnapshot) string {
	type moved struct {
		name string
		n    uint64
	}
	var ms []moved
	add := func(kind string, ports []string, counters []string) {
		for _, p := range ports {
			var parts []string
			var total uint64
			for _, c := range counters {
				k := kind + "|" + p + "|" + c
				a, aok := after.vals[k]
				b, bok := before.vals[k]
				if aok && bok && a > b {
					parts = append(parts, c+" +"+strconv.FormatUint(a-b, 10))
					total += a - b
				}
			}
			if len(parts) > 0 {
				ms = append(ms, moved{p + " " + strings.Join(parts, " "), total})
			}
		}
	}
	add("eth", after.ethPorts, ethPhyCounters)
	add("ib", after.ibPorts, ibPhyCounters)
	sort.SliceStable(ms, func(i, j int) bool { return ms[i].n > ms[j].n })
	items := make([]string, len(ms))
	for i, m := range ms {
		items[i] = m.name
	}
	return joinLimited(items)
}

func loadPhyWindow() time.Duration {
	n := 0
	if strings.TrimSpace(os.Getenv(envPhyWindow)) != "" {
		n = envInt(envPhyWindow, 0)
	}
	if n > maxPhyWindow {
		logf("fingerprint-probe: %s=%d is above the %d second limit; using %d", envPhyWindow, n, maxPhyWindow, maxPhyWindow)
		n = maxPhyWindow
	}
	return time.Duration(n) * time.Second
}
