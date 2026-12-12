// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

// Package fabriccounters is the one reader of fabric port health: the RDMA
// port counters and hw_counters under /sys/class/infiniband, the driver's
// ethtool statistics (per-priority pause, FEC, PHY errors) and the pluggable
// module's digital diagnostics (temperature, Vcc, per-lane power and bias, and
// the module's own alarm flags).
//
// It is read twice around a measurement for a before/after delta, and once per
// window by fabric-soak for a series. The fabric runners cannot import a
// package (each image builds a throwaway module from its own directory), so
// internal/fabriccountersstamp renders these files into them as
// zz_fabriccounters*.go, byte-identical, and its test fails when a copy drifts.
// Every identifier here is prefixed (Fabric, fabric) because the copies share
// package main with the runner that carries them.
//
// THE RULES, which every consumer inherits:
//
//   - A counter that could not be read is OMITTED, never zero. A delta needs a
//     reading at both ends; a counter present only after is ignored.
//   - A counter that went BACKWARDS, a port that VANISHED, or a counter that
//     vanished while its source still read, is Broken: there is no honest delta
//     over that window, and the runner reports the run unjudged (Error).
//   - Only the error class gates by default (fabricErrorDelta Equal 0).
//     Congestion (pause, ECN, CNP, out-of-sequence) moves on a healthy fabric
//     under load and is evidence; pre-FEC corrections are the FEC doing its job
//     and are gated as a RATE, never Equal 0.
package fabriccounters

import (
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
)

// FabricPort names one port a runner exercises: an RDMA device port, or a bare
// network interface (Device empty) for a fabric that is only a netdev.
type FabricPort struct {
	Device string // RDMA device, "mlx5_0"; empty for a netdev-only port
	Port   int    // 1-based RDMA port number
	Netdev string // the netdev behind it; resolved from sysfs when empty
}

// Key is how the port is named in metrics, details and the series.
func (p FabricPort) Key() string {
	if p.Device == "" {
		return p.Netdev
	}
	return p.Device + "/" + strconv.Itoa(p.Port)
}

// FabricEthtool is what the reader needs of SIOCETHTOOL; tests inject a fake.
type FabricEthtool interface {
	// Stats is ETHTOOL_GSTATS by name: open to an unprivileged caller.
	Stats(ifname string) (map[string]uint64, error)
	// Module is the module EEPROM's flat window: needs CAP_NET_ADMIN.
	Module(ifname string) ([]byte, error)
}

// FabricSystemEthtool is the real ioctl on Linux, and a refusal elsewhere.
func FabricSystemEthtool() FabricEthtool { return fabricIoctl{} }

// FabricSysfsRoot is where the reader looks for /sys: BURNIN_FABRIC_SYSFS when
// set (a test points it at a fixture tree), otherwise /sys.
func FabricSysfsRoot() string {
	if v := strings.TrimSpace(os.Getenv("BURNIN_FABRIC_SYSFS")); v != "" {
		return v
	}
	return "/sys"
}

// The three sources a counter comes from, as the prefix of its key.
const (
	fabricSrcCounters = "counters/"    // /sys/class/infiniband/<dev>/ports/<n>/counters
	fabricSrcHW       = "hw_counters/" // .../ports/<n>/hw_counters
	fabricSrcEthtool  = "ethtool/"     // ETHTOOL_GSTATS on the port's netdev
)

// FabricPortReading is one port at one moment.
type FabricPortReading struct {
	Key      string
	Netdev   string
	Driver   string
	RateGbps float64 // 0 when the kernel did not say
	// Counters is keyed "<source>/<name>": counters/symbol_error,
	// hw_counters/np_cnp_sent, ethtool/rx_prio3_pause.
	Counters map[string]uint64
	// Sources records which sources were READ (the directory listed, the ioctl
	// answered), so a counter missing from a source that read is told apart
	// from a source that did not.
	Sources map[string]bool
	Optic   *FabricOptic
}

// FabricReading is every exercised port at one moment.
type FabricReading struct {
	At    time.Time
	Ports map[string]*FabricPortReading
}

// ReadFabric reads every port. A port whose sysfs entry does not exist is
// absent from the reading; one whose sources all failed is present and empty.
func ReadFabric(sysfs string, ports []FabricPort, et FabricEthtool, now time.Time) FabricReading {
	r := FabricReading{At: now, Ports: map[string]*FabricPortReading{}}
	for _, p := range ports {
		if pr := fabricReadPort(sysfs, p, et); pr != nil {
			r.Ports[pr.Key] = pr
		}
	}
	return r
}

func fabricReadPort(sysfs string, p FabricPort, et FabricEthtool) *FabricPortReading {
	pr := &FabricPortReading{Key: p.Key(), Netdev: p.Netdev, Counters: map[string]uint64{}, Sources: map[string]bool{}}
	if p.Device != "" {
		dev := filepath.Join(sysfs, "class", "infiniband", p.Device)
		base := filepath.Join(dev, "ports", strconv.Itoa(p.Port))
		if _, err := os.Stat(base); err != nil {
			return nil
		}
		for _, src := range []string{fabricSrcCounters, fabricSrcHW} {
			if fabricReadDir(filepath.Join(base, strings.TrimSuffix(src, "/")), src, pr.Counters) {
				pr.Sources[src] = true
			}
		}
		if g, ok := fabricParseIBRate(fabricReadTrim(filepath.Join(base, "rate"))); ok {
			pr.RateGbps = g
		}
		if pr.Netdev == "" {
			pr.Netdev = fabricFirstEntry(filepath.Join(dev, "device", "net"))
		}
	} else if _, err := os.Stat(filepath.Join(sysfs, "class", "net", p.Netdev)); err != nil {
		return nil
	}
	if pr.Netdev == "" {
		return pr
	}
	nd := filepath.Join(sysfs, "class", "net", pr.Netdev)
	if t, err := os.Readlink(filepath.Join(nd, "device", "driver")); err == nil {
		pr.Driver = filepath.Base(t)
	}
	if pr.RateGbps == 0 {
		if mbps, err := strconv.Atoi(fabricReadTrim(filepath.Join(nd, "speed"))); err == nil && mbps > 0 {
			pr.RateGbps = float64(mbps) / 1000
		}
	}
	if et == nil {
		return pr
	}
	if st, err := et.Stats(pr.Netdev); err == nil {
		pr.Sources[fabricSrcEthtool] = true
		for name, v := range st {
			pr.Counters[fabricSrcEthtool+name] = v
		}
	}
	if e, err := et.Module(pr.Netdev); err == nil {
		if o, err := ParseFabricModule(e); err == nil {
			pr.Optic = &o
		}
	}
	return pr
}

// fabricReadDir reads every regular file in dir as an unsigned counter. ok is
// false when the directory could not be listed. A file that does not parse
// (some drivers expose write-only or textual entries) is skipped.
func fabricReadDir(dir, prefix string, into map[string]uint64) bool {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return false
	}
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		v, err := strconv.ParseUint(fabricReadTrim(filepath.Join(dir, e.Name())), 10, 64)
		if err != nil {
			continue
		}
		into[prefix+e.Name()] = v
	}
	return true
}

func fabricReadTrim(path string) string {
	b, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}

func fabricFirstEntry(dir string) string {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return ""
	}
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	sort.Strings(names)
	if len(names) == 0 {
		return ""
	}
	return names[0]
}

// fabricParseIBRate reads drivers/infiniband/core/sysfs.c's rate line,
// "100 Gb/sec (4X EDR)". ok is false for anything else.
func fabricParseIBRate(s string) (float64, bool) {
	num, _, found := strings.Cut(s, " Gb/sec")
	if !found {
		return 0, false
	}
	g, err := strconv.ParseFloat(strings.TrimSpace(num), 64)
	if err != nil || g <= 0 {
		return 0, false
	}
	return g, true
}

// FabricClass is what a counter means to a verdict.
type FabricClass int

const (
	FabricClassNone FabricClass = iota
	// FabricClassError must not move on a healthy link: gated Equal 0.
	FabricClassError
	FabricClassPause
	FabricClassEcn
	FabricClassCnpSent
	FabricClassCnpHandled
	FabricClassOutOfSequence
	// FabricClassFecCorrectedBits is pre-FEC: gated as a rate.
	FabricClassFecCorrectedBits
	// FabricClassFecUncorrectable is post-FEC loss, and also an error.
	FabricClassFecUncorrectable
	// FabricClassSymbolErrors are pre-FEC PCS symbol errors: a rate.
	FabricClassSymbolErrors
	// FabricClassRxBits is a received-bits denominator (see fabricBitsScale).
	FabricClassRxBits
)

// fabricIBCounters classifies /sys/class/infiniband/<dev>/ports/<n>/counters,
// which is the same file set on every RDMA driver (drivers/infiniband/core/
// sysfs.c, the PortCounters attribute group). The error class is the physical
// one: every entry moves on a marginal optic, cable or seat, and none moves for
// ordinary congestion.
var fabricIBCounters = map[string]FabricClass{
	"symbol_error":                    FabricClassError,
	"link_error_recovery":             FabricClassError,
	"link_downed":                     FabricClassError,
	"port_rcv_errors":                 FabricClassError,
	"port_rcv_remote_physical_errors": FabricClassError,
	"local_link_integrity_errors":     FabricClassError,
	"excessive_buffer_overrun_errors": FabricClassError,
	"port_rcv_data":                   FabricClassRxBits, // 4-octet words
}

// FabricErrorCounters lists the sysfs error counters, sorted: the set the
// nccl-rocm C++ reader must match (internal/fabriccounters' test holds it).
func FabricErrorCounters() []string {
	var out []string
	for n, c := range fabricIBCounters {
		if c == FabricClassError {
			out = append(out, n)
		}
	}
	sort.Strings(out)
	return out
}

// fabricHWCounters classifies the RoCE congestion entries of hw_counters
// (drivers/infiniband/hw/mlx5/counters.c names them; other RoCE drivers that
// expose hw_counters use the same spelling for the same events).
var fabricHWCounters = map[string]FabricClass{
	"np_ecn_marked_roce_packets": FabricClassEcn,
	"np_cnp_sent":                FabricClassCnpSent,
	"rp_cnp_handled":             FabricClassCnpHandled,
	"out_of_sequence":            FabricClassOutOfSequence,
	"packet_seq_err":             FabricClassOutOfSequence,
}

// fabricEthtoolNames is keyed by the kernel driver under
// /sys/class/net/<if>/device/driver, with the names the driver puts in its
// ETHTOOL_GSTATS string set. A driver not here is not guessed at.
var fabricEthtoolNames = map[string]map[string]FabricClass{
	// drivers/net/ethernet/mellanox/mlx5/core/en_stats.c: the 802.3 group
	// (rx_crc_errors_phy, rx_symbol_err_phy are post-FEC frame errors), the
	// physical statistical group (rx_corrected_bits_phy, rx_pcs_symbol_err_phy),
	// and the per-priority pause group. FEC block counts are get_fec_stats
	// (netlink) only on mlx5.
	"mlx5_core": {
		"rx_crc_errors_phy":     FabricClassError,
		"rx_symbol_err_phy":     FabricClassError,
		"rx_corrected_bits_phy": FabricClassFecCorrectedBits,
		"rx_pcs_symbol_err_phy": FabricClassSymbolErrors,
		"rx_bytes_phy":          FabricClassRxBits,
		"rx_pause_ctrl_phy":     FabricClassPause,
		"tx_pause_ctrl_phy":     FabricClassPause,
	},
	// drivers/net/ethernet/broadcom/bnxt/bnxt_ethtool.c: bnxt_port_stats_arr
	// and bnxt_port_stats_ext_arr.
	"bnxt_en": {
		"rx_fcs_err_frames":           FabricClassError,
		"rx_fec_uncorrectable_blocks": FabricClassFecUncorrectable,
		"rx_corrected_bits":           FabricClassFecCorrectedBits,
		"rx_pcs_symbol_err":           FabricClassSymbolErrors,
		"rx_bits":                     FabricClassRxBits,
		"rx_pause_frames":             FabricClassPause,
		"tx_pause_frames":             FabricClassPause,
	},
}

// fabricBitsScale converts a received-data counter to bits.
func fabricBitsScale(key string) uint64 {
	switch key {
	case fabricSrcCounters + "port_rcv_data":
		return 32 // 4-octet words
	case fabricSrcEthtool + "rx_bytes_phy":
		return 8
	}
	return 1
}

// ClassifyFabricCounter says what one "<source>/<name>" key means on a driver.
func ClassifyFabricCounter(driver, key string) FabricClass {
	switch {
	case strings.HasPrefix(key, fabricSrcCounters):
		return fabricIBCounters[strings.TrimPrefix(key, fabricSrcCounters)]
	case strings.HasPrefix(key, fabricSrcHW):
		return fabricHWCounters[strings.TrimPrefix(key, fabricSrcHW)]
	case strings.HasPrefix(key, fabricSrcEthtool):
		name := strings.TrimPrefix(key, fabricSrcEthtool)
		if c, ok := fabricEthtoolNames[driver][name]; ok {
			return c
		}
		if fabricPerPriorityPause(driver, name) {
			return FabricClassPause
		}
	}
	return FabricClassNone
}

// fabricPerPriorityPause matches the per-priority (PFC) pause names:
// mlx5's rx_prio<N>_pause / tx_prio<N>_pause, bnxt's
// {rx,tx}_pfc_ena_frames_pri<N>.
func fabricPerPriorityPause(driver, name string) bool {
	var pre, post string
	switch driver {
	case "mlx5_core":
		for _, d := range []string{"rx_prio", "tx_prio"} {
			if strings.HasPrefix(name, d) && strings.HasSuffix(name, "_pause") {
				pre, post = d, "_pause"
			}
		}
	case "bnxt_en":
		for _, d := range []string{"rx_pfc_ena_frames_pri", "tx_pfc_ena_frames_pri"} {
			if strings.HasPrefix(name, d) {
				pre = d
			}
		}
	}
	if pre == "" {
		return false
	}
	n := strings.TrimSuffix(strings.TrimPrefix(name, pre), post)
	i, err := strconv.Atoi(n)
	return err == nil && i >= 0 && i <= 7
}

// FabricPortDelta is one port's movement between two readings.
type FabricPortDelta struct {
	Key, Driver string
	RateGbps    float64
	Moved       map[string]uint64 // every key present at both ends, moved or not
	Before      *FabricOptic
	After       *FabricOptic
}

// FabricDelta is every port's movement, and what made a delta impossible.
type FabricDelta struct {
	Seconds float64
	Ports   []FabricPortDelta // sorted by key
	// Broken names each counter that went backwards or vanished, and each
	// port that vanished. Non-empty means the run is unjudged.
	Broken []string
}

// DiffFabric differences two readings of the same ports.
func DiffFabric(before, after FabricReading) FabricDelta {
	d := FabricDelta{Seconds: after.At.Sub(before.At).Seconds()}
	keys := make([]string, 0, len(before.Ports))
	for k := range before.Ports {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		b := before.Ports[k]
		a, ok := after.Ports[k]
		if !ok {
			d.Broken = append(d.Broken, k+" vanished")
			continue
		}
		pd := FabricPortDelta{Key: k, Driver: a.Driver, RateGbps: a.RateGbps, Moved: map[string]uint64{},
			Before: b.Optic, After: a.Optic}
		names := make([]string, 0, len(b.Counters))
		for n := range b.Counters {
			names = append(names, n)
		}
		sort.Strings(names)
		for _, n := range names {
			bv := b.Counters[n]
			av, ok := a.Counters[n]
			if !ok {
				// Unreadable now is an omission; missing from a source that
				// still read is a counter that disappeared.
				if src := fabricSourceOf(n); a.Sources[src] {
					d.Broken = append(d.Broken, fmt.Sprintf("%s %s disappeared", k, n))
				}
				continue
			}
			if av < bv {
				d.Broken = append(d.Broken, fmt.Sprintf("%s %s went backwards (%d -> %d)", k, n, bv, av))
				continue
			}
			pd.Moved[n] = av - bv
		}
		d.Ports = append(d.Ports, pd)
	}
	return d
}

func fabricSourceOf(key string) string {
	if i := strings.Index(key, "/"); i >= 0 {
		return key[:i+1]
	}
	return ""
}

// FabricSummary is a delta reduced to the figures a verdict and a series use.
// A Have* flag false means no port carried that figure: the metric is omitted.
type FabricSummary struct {
	PortsRead int
	// ErrorCounters is how many error-class counters were read at both ends.
	ErrorCounters int
	Errors        uint64
	ErrorDetail   []string // "mlx5_0/1 counters/symbol_error +3", worst first

	Pause, Ecn, CnpSent, CnpHandled, OutOfSequence uint64
	HavePause, HaveEcn, HaveCnpSent                bool
	HaveCnpHandled, HaveOutOfSequence              bool

	FecCorrectedBits, FecUncorrectable  uint64
	HaveFecCorrected, HaveUncorrectable bool

	// PreFecBer and SymbolErrorRate are the worst port's, per bit received
	// (the driver's received-bit counter, or line rate times the window
	// where the driver has none).
	PreFecBer, SymbolErrorRate         float64
	HavePreFecBer, HaveSymbolErrorRate bool

	Optics FabricOpticSummary
}

// Summarize reduces a delta.
func (d FabricDelta) Summarize() FabricSummary {
	var s FabricSummary
	type moved struct {
		what string
		n    uint64
	}
	var ms []moved
	for _, p := range d.Ports {
		s.PortsRead++
		var corrected, symbols, bits uint64
		var haveCorrected, haveSymbols, haveBits bool
		var ibSymbols, ibBits uint64
		var haveIBSymbols, haveIBBits bool
		for n, v := range p.Moved {
			switch ClassifyFabricCounter(p.Driver, n) {
			case FabricClassError:
				s.ErrorCounters++
				s.Errors += v
				if v > 0 {
					ms = append(ms, moved{fmt.Sprintf("%s %s +%d", p.Key, n, v), v})
				}
				if n == fabricSrcCounters+"symbol_error" {
					ibSymbols, haveIBSymbols = v, true
				}
			case FabricClassFecUncorrectable:
				s.ErrorCounters++
				s.Errors += v
				s.FecUncorrectable += v
				s.HaveUncorrectable = true
				if v > 0 {
					ms = append(ms, moved{fmt.Sprintf("%s %s +%d", p.Key, n, v), v})
				}
			case FabricClassPause:
				s.Pause += v
				s.HavePause = true
			case FabricClassEcn:
				s.Ecn += v
				s.HaveEcn = true
			case FabricClassCnpSent:
				s.CnpSent += v
				s.HaveCnpSent = true
			case FabricClassCnpHandled:
				s.CnpHandled += v
				s.HaveCnpHandled = true
			case FabricClassOutOfSequence:
				s.OutOfSequence += v
				s.HaveOutOfSequence = true
			case FabricClassFecCorrectedBits:
				s.FecCorrectedBits += v
				s.HaveFecCorrected = true
				corrected, haveCorrected = v, true
			case FabricClassSymbolErrors:
				symbols, haveSymbols = v, true
			case FabricClassRxBits:
				if strings.HasPrefix(n, fabricSrcCounters) {
					ibBits, haveIBBits = v*fabricBitsScale(n), true
				} else {
					bits, haveBits = v*fabricBitsScale(n), true
				}
			}
		}
		// The denominator: bits the driver counted, else the line rate over
		// the window, which is what the FEC saw whether or not frames flowed.
		if !haveBits || bits == 0 {
			if p.RateGbps > 0 && d.Seconds > 0 {
				bits, haveBits = uint64(p.RateGbps*1e9*d.Seconds), true
			}
		}
		worse := func(v float64, cur *float64, have *bool) {
			if !*have || v > *cur {
				*cur, *have = v, true
			}
		}
		if haveCorrected && haveBits && bits > 0 {
			worse(float64(corrected)/float64(bits), &s.PreFecBer, &s.HavePreFecBer)
		}
		switch {
		case haveSymbols && haveBits && bits > 0:
			worse(float64(symbols)/float64(bits), &s.SymbolErrorRate, &s.HaveSymbolErrorRate)
		case haveIBSymbols && haveIBBits && ibBits > 0:
			worse(float64(ibSymbols)/float64(ibBits), &s.SymbolErrorRate, &s.HaveSymbolErrorRate)
		}
		s.Optics.add(p.Key, p.Before, p.After)
	}
	sort.SliceStable(ms, func(i, j int) bool { return ms[i].n > ms[j].n })
	for _, m := range ms {
		s.ErrorDetail = append(s.ErrorDetail, m.what)
	}
	return s
}

// FabricMetric is one key=value line a runner prints.
type FabricMetric struct{ Name, Value string }

// fabricDetailMax bounds the detail label, as fingerprint-probe's
// joinLimited does: a label is evidence, not a dump.
const fabricDetailMax = 8

// Metrics renders a summary as the registered names. serverEnd selects
// serverFabricErrorDelta for the error total, because a Pair's metrics merge
// with the client winning a shared key and the far end's errors must survive
// that. Nothing is emitted when no port was read, and the error total is
// omitted when no error counter was read: an unread counter is never a zero.
func (s FabricSummary) Metrics(serverEnd bool) []FabricMetric {
	if s.PortsRead == 0 {
		return nil
	}
	u := func(v uint64) string { return strconv.FormatUint(v, 10) }
	g := func(v float64) string { return strconv.FormatFloat(v, 'g', 4, 64) }
	f := func(v float64) string { return strconv.FormatFloat(v, 'f', 2, 64) }
	out := []FabricMetric{{"fabricPortsRead", strconv.Itoa(s.PortsRead)}}
	if s.ErrorCounters > 0 {
		name := "fabricErrorDelta"
		if serverEnd {
			name = "serverFabricErrorDelta"
		}
		out = append(out, FabricMetric{name, u(s.Errors)})
	}
	if len(s.ErrorDetail) > 0 {
		items := s.ErrorDetail
		more := ""
		if len(items) > fabricDetailMax {
			more = fmt.Sprintf("; +%d more", len(items)-fabricDetailMax)
			items = items[:fabricDetailMax]
		}
		out = append(out, FabricMetric{"fabricErrorDetail", strings.Join(items, "; ") + more})
	}
	add := func(name string, v uint64, ok bool) {
		if ok {
			out = append(out, FabricMetric{name, u(v)})
		}
	}
	add("fabricPauseFramesDelta", s.Pause, s.HavePause)
	add("fabricEcnMarkedDelta", s.Ecn, s.HaveEcn)
	add("fabricCnpSentDelta", s.CnpSent, s.HaveCnpSent)
	add("fabricCnpHandledDelta", s.CnpHandled, s.HaveCnpHandled)
	add("fabricOutOfSequenceDelta", s.OutOfSequence, s.HaveOutOfSequence)
	add("fabricFecCorrectedBitsDelta", s.FecCorrectedBits, s.HaveFecCorrected)
	add("fabricFecUncorrectableBlocksDelta", s.FecUncorrectable, s.HaveUncorrectable)
	if s.HavePreFecBer {
		out = append(out, FabricMetric{"fabricPreFecBer", g(s.PreFecBer)})
	}
	if s.HaveSymbolErrorRate {
		out = append(out, FabricMetric{"fabricSymbolErrorRate", g(s.SymbolErrorRate)})
	}
	if o := s.Optics; o.Read > 0 {
		out = append(out, FabricMetric{"fabricOpticModulesRead", strconv.Itoa(o.Read)},
			FabricMetric{"fabricOpticTempMaxC", f(o.TempMaxC)},
			FabricMetric{"fabricOpticAlarms", strconv.Itoa(o.Alarms)},
			FabricMetric{"fabricOpticWarnings", strconv.Itoa(o.Warnings)})
		if o.HaveRise {
			out = append(out, FabricMetric{"fabricOpticTempRiseC", f(o.TempRiseC)})
		}
		if o.HaveRx {
			out = append(out, FabricMetric{"fabricOpticRxPowerMinDbm", f(o.RxMinDbm)})
		}
		if o.HaveBias {
			out = append(out, FabricMetric{"fabricOpticTxBiasMaxMa", f(o.BiasMaxMA)})
		}
	}
	return out
}

// FabricWatch brackets a measurement: Start before the first byte, Finish
// after the last.
type FabricWatch struct {
	sysfs  string
	ports  []FabricPort
	et     FabricEthtool
	before FabricReading
}

// StartFabricWatch takes the baseline.
func StartFabricWatch(sysfs string, ports []FabricPort, et FabricEthtool) *FabricWatch {
	return &FabricWatch{sysfs: sysfs, ports: ports, et: et, before: ReadFabric(sysfs, ports, et, time.Now())}
}

// Finish reads again and differences against the baseline.
func (w *FabricWatch) Finish() FabricDelta {
	return DiffFabric(w.before, ReadFabric(w.sysfs, w.ports, w.et, time.Now()))
}

// FabricReport prints a delta's metrics through emit, logs the moved counters
// through logf, and returns a non-empty reason when the delta is Broken — the
// caller reports the run unjudged (Error) with it.
func FabricReport(d FabricDelta, serverEnd bool, emit func(name, value string), logf func(format string, args ...any)) string {
	s := d.Summarize()
	for _, m := range s.Metrics(serverEnd) {
		emit(m.Name, m.Value)
	}
	if s.PortsRead == 0 {
		logf("fabric counters: no exercised port could be read; the fabric counter metrics are omitted")
	}
	for _, line := range s.ErrorDetail {
		logf("fabric counters: %s", line)
	}
	if len(d.Broken) == 0 {
		return ""
	}
	items := d.Broken
	if len(items) > fabricDetailMax {
		items = items[:fabricDetailMax]
	}
	return "a fabric port counter went backwards or disappeared during the measurement (" +
		strings.Join(items, "; ") + "), so the port was reset or removed mid-run and the error delta " +
		"over the run does not exist; the link is unjudged"
}

// ── the per-window series ────────────────────────────────────────────────────

// FabricSeriesPoint is one port over one window. Absent figures are nil and
// omitted from the line, never written as zeros.
type FabricSeriesPoint struct {
	Port          string   `json:"port"`
	Window        int      `json:"window"`
	T             float64  `json:"t"`
	Errors        *uint64  `json:"errors,omitempty"`
	Pause         *uint64  `json:"pauseFrames,omitempty"`
	Ecn           *uint64  `json:"ecnMarked,omitempty"`
	CnpSent       *uint64  `json:"cnpSent,omitempty"`
	CnpHandled    *uint64  `json:"cnpHandled,omitempty"`
	OutOfSequence *uint64  `json:"outOfSequence,omitempty"`
	FecCorrected  *uint64  `json:"fecCorrectedBits,omitempty"`
	Uncorrectable *uint64  `json:"fecUncorrectableBlocks,omitempty"`
	PreFecBer     *float64 `json:"preFecBer,omitempty"`
	SymbolRate    *float64 `json:"symbolErrorRate,omitempty"`
	OpticTempC    *float64 `json:"opticTempC,omitempty"`
	OpticVccV     *float64 `json:"opticVccV,omitempty"`
	RxMinDbm      *float64 `json:"opticRxPowerMinDbm,omitempty"`
	TxMinDbm      *float64 `json:"opticTxPowerMinDbm,omitempty"`
	BiasMaxMA     *float64 `json:"opticTxBiasMaxMa,omitempty"`
	OpticAlarms   *int     `json:"opticAlarms,omitempty"`
	OpticWarnings *int     `json:"opticWarnings,omitempty"`
	Broken        string   `json:"broken,omitempty"`
}

// FabricSeriesPoints turns one window's delta into a point per port. t is the
// window's end in seconds since the series started.
func FabricSeriesPoints(window int, t float64, d FabricDelta) []FabricSeriesPoint {
	var out []FabricSeriesPoint
	for _, p := range d.Ports {
		one := FabricDelta{Seconds: d.Seconds, Ports: []FabricPortDelta{p}}
		s := one.Summarize()
		pt := FabricSeriesPoint{Port: p.Key, Window: window, T: math.Round(t*100) / 100}
		up := func(v uint64, ok bool) *uint64 {
			if !ok {
				return nil
			}
			return &v
		}
		fp := func(v float64, ok bool) *float64 {
			if !ok {
				return nil
			}
			return &v
		}
		pt.Errors = up(s.Errors, s.ErrorCounters > 0)
		pt.Pause = up(s.Pause, s.HavePause)
		pt.Ecn = up(s.Ecn, s.HaveEcn)
		pt.CnpSent = up(s.CnpSent, s.HaveCnpSent)
		pt.CnpHandled = up(s.CnpHandled, s.HaveCnpHandled)
		pt.OutOfSequence = up(s.OutOfSequence, s.HaveOutOfSequence)
		pt.FecCorrected = up(s.FecCorrectedBits, s.HaveFecCorrected)
		pt.Uncorrectable = up(s.FecUncorrectable, s.HaveUncorrectable)
		pt.PreFecBer = fp(s.PreFecBer, s.HavePreFecBer)
		pt.SymbolRate = fp(s.SymbolErrorRate, s.HaveSymbolErrorRate)
		if o := p.After; o != nil {
			sum := FabricOpticSummary{}
			sum.add(p.Key, nil, o)
			pt.OpticTempC = fp(o.TempC, true)
			pt.OpticVccV = fp(o.VccV, true)
			pt.RxMinDbm = fp(sum.RxMinDbm, sum.HaveRx)
			pt.TxMinDbm = fp(sum.TxMinDbm, sum.HaveTx)
			pt.BiasMaxMA = fp(sum.BiasMaxMA, sum.HaveBias)
			pt.OpticAlarms = &sum.Alarms
			pt.OpticWarnings = &sum.Warnings
		}
		out = append(out, pt)
	}
	for _, b := range d.Broken {
		port, _, _ := strings.Cut(b, " ")
		out = append(out, FabricSeriesPoint{Port: port, Window: window, T: math.Round(t*100) / 100, Broken: b})
	}
	return out
}

// FabricSeries keeps at most fabricSeriesMax windows. When full it drops every
// other window and doubles its stride, so a week-long soak keeps an evenly
// spaced record of the whole run, as soak_series.h does for the GPU soaks.
type FabricSeries struct {
	windows [][]FabricSeriesPoint
	stride  int
	seen    int
	dropped int
}

const fabricSeriesMax = 1024

// Add records one window's points.
func (s *FabricSeries) Add(pts []FabricSeriesPoint) {
	if s.stride == 0 {
		s.stride = 1
	}
	s.seen++
	if (s.seen-1)%s.stride != 0 {
		s.dropped++
		return
	}
	s.windows = append(s.windows, pts)
	if len(s.windows) > fabricSeriesMax {
		kept := make([][]FabricSeriesPoint, 0, fabricSeriesMax/2+1)
		for i := 0; i < len(s.windows); i += 2 {
			kept = append(kept, s.windows[i])
		}
		s.dropped += len(s.windows) - len(kept)
		s.windows = kept
		s.stride *= 2
	}
}

// Len is how many windows are kept.
func (s *FabricSeries) Len() int { return len(s.windows) }

// FabricSeriesArtifact is the artifact's name.
const FabricSeriesArtifact = "fabric-counters.jsonl"

// Artifact renders the kept windows as a fenced artifact: a header line, then
// one JSON object per port per window. Empty when nothing was recorded.
func (s *FabricSeries) Artifact() string {
	if len(s.windows) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("-----BEGIN BURNIN ARTIFACT " + FabricSeriesArtifact + " application/x-ndjson-----\n")
	hdr, _ := json.Marshal(map[string]any{"schema": "fabric-counters/v1", "windows": s.seen,
		"windowsKept": len(s.windows), "windowStride": s.stride})
	b.Write(hdr)
	b.WriteByte('\n')
	for _, w := range s.windows {
		for _, p := range w {
			line, err := json.Marshal(p)
			if err != nil {
				continue
			}
			b.Write(line)
			b.WriteByte('\n')
		}
	}
	b.WriteString("-----END BURNIN ARTIFACT " + FabricSeriesArtifact + "-----\n")
	return b.String()
}

// ── module digital diagnostics ───────────────────────────────────────────────

// FabricThreshold is one alarm/warning quadruple from the module's own table.
type FabricThreshold struct {
	HighAlarm, LowAlarm, HighWarn, LowWarn float64
	Present                                bool
}

// classify says 2 for an alarm, 1 for a warning, 0 for neither.
func (t FabricThreshold) classify(v float64) int {
	if !t.Present {
		return 0
	}
	switch {
	case v > t.HighAlarm || v < t.LowAlarm:
		return 2
	case v > t.HighWarn || v < t.LowWarn:
		return 1
	}
	return 0
}

// FabricOpticLane is one lane's power and bias.
type FabricOpticLane struct {
	RxMW, TxMW, BiasMA float64
}

// FabricOptic is a decoded module.
type FabricOptic struct {
	Kind         string // "sff8636" or "cmis"
	TempC, VccV  float64
	Lanes        []FabricOpticLane // empty when the window carries no lane data
	TxPower      bool              // the lanes' TxMW is meaningful
	Temp, Vcc    FabricThreshold
	Rx, Tx, Bias FabricThreshold
	// FlagAlarms and FlagWarnings count the module's OWN latched flags
	// (SFF-8636 bytes 6-14, CMIS byte 9), which a module raises on excursions
	// the instantaneous reading has since recovered from.
	FlagAlarms, FlagWarnings int
}

func fabricBE16(b []byte, off int) uint16 { return binary.BigEndian.Uint16(b[off:]) }

func fabricThr(b []byte, off int, signed bool, scale float64) FabricThreshold {
	rd := func(o int) float64 {
		if signed {
			return float64(int16(fabricBE16(b, o))) * scale
		}
		return float64(fabricBE16(b, o)) * scale
	}
	t := FabricThreshold{HighAlarm: rd(off), LowAlarm: rd(off + 2), HighWarn: rd(off + 4), LowWarn: rd(off + 6)}
	t.Present = t.HighAlarm != 0 || t.LowAlarm != 0 || t.HighWarn != 0 || t.LowWarn != 0
	return t
}

// fabricFlagBits counts alarm (high/low) and warning (high/low) flags in one
// flag nibble laid out alarm-hi, alarm-lo, warn-hi, warn-lo from bit hi down.
func fabricFlagBits(b byte, hi uint) (alarms, warns int) {
	if b&(1<<hi) != 0 {
		alarms++
	}
	if b&(1<<(hi-1)) != 0 {
		alarms++
	}
	if b&(1<<(hi-2)) != 0 {
		warns++
	}
	if b&(1<<(hi-3)) != 0 {
		warns++
	}
	return
}

var errFabricNoDOM = errors.New("module implements no digital diagnostics")

// ParseFabricModule decodes the flat EEPROM window ETHTOOL_GMODULEEEPROM
// returns. Offsets are SFF-8636 (QSFP/QSFP+/QSFP28) and CMIS as ethtool's
// qsfp.h and cmis.h define them:
//
//	SFF-8636 lower page: flags 0x06 (temperature, bits 7-4), 0x07 (Vcc,
//	bits 7-4), 0x09-0x0e (Rx power, Tx bias, Tx power, two lanes per byte);
//	temperature 0x16 (int16, 1/256 C), Vcc 0x1a (100 uV), Rx power 0x22+2n
//	(0.1 uW), Tx bias 0x2a+2n (2 uA), Tx power 0x32+2n (0.1 uW); thresholds on
//	page 03h at flat 512+(addr-128) when the module is paged.
//	CMIS lower page: module flags 0x09 (temperature bits 0-3, Vcc bits 4-7),
//	temperature 0x0e, Vcc 0x10; thresholds on page 02h at flat 384+(addr-128).
//	CMIS lane data is on page 11h, which the flat window cannot address.
func ParseFabricModule(e []byte) (FabricOptic, error) {
	if len(e) < 128 {
		return FabricOptic{}, fmt.Errorf("EEPROM window of %d bytes is too short", len(e))
	}
	var o FabricOptic
	switch id := e[0]; {
	case id == 0x0c || id == 0x0d || id == 0x11:
		raw := fabricBE16(e, 0x16)
		if raw == 0 || raw == 0xffff {
			return FabricOptic{}, errFabricNoDOM
		}
		o.Kind = "sff8636"
		o.TempC = float64(int16(raw)) / 256
		o.VccV = float64(fabricBE16(e, 0x1a)) / 10000
		for i := 0; i < 4; i++ {
			o.Lanes = append(o.Lanes, FabricOpticLane{
				RxMW:   float64(fabricBE16(e, 0x22+2*i)) / 10000,
				BiasMA: float64(fabricBE16(e, 0x2a+2*i)) * 2 / 1000,
				TxMW:   float64(fabricBE16(e, 0x32+2*i)) / 10000,
			})
		}
		if e[2]&(1<<2) == 0 && len(e) >= 640 {
			p3 := 512 - 128
			o.Temp = fabricThr(e, p3+0x80, true, 1.0/256)
			o.Vcc = fabricThr(e, p3+0x90, false, 1.0/10000)
			o.Rx = fabricThr(e, p3+0xb0, false, 1.0/10000)
			o.Bias = fabricThr(e, p3+0xb8, false, 2.0/1000)
			o.Tx = fabricThr(e, p3+0xc0, false, 1.0/10000)
		}
		o.TxPower = o.Tx.Present
		for _, off := range []int{0x06, 0x07} {
			a, w := fabricFlagBits(e[off], 7)
			o.FlagAlarms, o.FlagWarnings = o.FlagAlarms+a, o.FlagWarnings+w
		}
		for off := 0x09; off <= 0x0e; off++ {
			for _, hi := range []uint{7, 3} {
				a, w := fabricFlagBits(e[off], hi)
				o.FlagAlarms, o.FlagWarnings = o.FlagAlarms+a, o.FlagWarnings+w
			}
		}
	case id == 0x18 || id == 0x19 || id == 0x1b || id == 0x1e || id == 0x1f || id == 0x20:
		raw := fabricBE16(e, 0x0e)
		if raw == 0 || raw == 0xffff {
			return FabricOptic{}, errFabricNoDOM
		}
		o.Kind = "cmis"
		o.TempC = float64(int16(raw)) / 256
		o.VccV = float64(fabricBE16(e, 0x10)) / 10000
		if len(e) >= 640 {
			p2 := 384 - 128
			o.Temp = fabricThr(e, p2+0x80, true, 1.0/256)
			o.Vcc = fabricThr(e, p2+0x88, false, 1.0/10000)
		}
		// Byte 9: bit 0 high alarm, 1 low alarm, 2 high warning, 3 low
		// warning for temperature; bits 4-7 the same for Vcc.
		for bit := uint(0); bit < 8; bit++ {
			if e[0x09]&(1<<bit) == 0 {
				continue
			}
			if bit%4 < 2 {
				o.FlagAlarms++
			} else {
				o.FlagWarnings++
			}
		}
	default:
		return FabricOptic{}, fmt.Errorf("module identifier 0x%02x is not SFF-8636 or CMIS", id)
	}
	return o, nil
}

// fabricDbm converts milliwatts; no light reads as -40 dBm, a number a gate
// can compare, where ethtool prints -inf.
func fabricDbm(mw float64) float64 {
	if mw <= 0 {
		return -40
	}
	return math.Max(-40, 10*math.Log10(mw))
}

// FabricOpticSummary reduces the modules of every port.
type FabricOpticSummary struct {
	Read                     int
	TempMaxC, TempRiseC      float64
	RxMinDbm, TxMinDbm       float64
	BiasMaxMA                float64
	HaveRise, HaveRx, HaveTx bool
	HaveBias                 bool
	Alarms, Warnings         int
}

func (s *FabricOpticSummary) add(_ string, before, after *FabricOptic) {
	if after == nil {
		return
	}
	o := after
	if s.Read == 0 || o.TempC > s.TempMaxC {
		s.TempMaxC = o.TempC
	}
	s.Read++
	if before != nil {
		if r := o.TempC - before.TempC; !s.HaveRise || r > s.TempRiseC {
			s.TempRiseC, s.HaveRise = r, true
		}
	}
	tally := func(c int) {
		switch c {
		case 2:
			s.Alarms++
		case 1:
			s.Warnings++
		}
	}
	tally(o.Temp.classify(o.TempC))
	tally(o.Vcc.classify(o.VccV))
	s.Alarms += o.FlagAlarms
	s.Warnings += o.FlagWarnings
	for _, l := range o.Lanes {
		if rx := fabricDbm(l.RxMW); !s.HaveRx || rx < s.RxMinDbm {
			s.RxMinDbm, s.HaveRx = rx, true
		}
		if !s.HaveBias || l.BiasMA > s.BiasMaxMA {
			s.BiasMaxMA, s.HaveBias = l.BiasMA, true
		}
		tally(o.Rx.classify(l.RxMW))
		tally(o.Bias.classify(l.BiasMA))
		if o.TxPower {
			if tx := fabricDbm(l.TxMW); !s.HaveTx || tx < s.TxMinDbm {
				s.TxMinDbm, s.HaveTx = tx, true
			}
			tally(o.Tx.classify(l.TxMW))
		}
	}
}

// ── the node telemetry collector (#949) ──────────────────────────────────────

// FabricTelemetryField describes one field the node telemetry sampler
// records from this reader. The string values are pkg/nodetelemetry's own
// (Kind "counter"/"gauge", Fold "" for series-only), so its collector is a
// one-to-one mapping and this package never imports the sampler. Every field
// is series-only: the verdict reads the runners' deltas, which are scoped to
// the ports a test exercised, not the sampler's node-wide view.
type FabricTelemetryField struct {
	Name, Kind, Instance, Help string
}

// FabricTelemetryFields is the sampler's field set from this reader.
func FabricTelemetryFields() []FabricTelemetryField {
	c := func(name, help string) FabricTelemetryField {
		return FabricTelemetryField{Name: "fabric." + name, Kind: "counter", Instance: "port", Help: help}
	}
	g := func(name, help string) FabricTelemetryField {
		return FabricTelemetryField{Name: "fabric." + name, Kind: "gauge", Instance: "port", Help: help}
	}
	return []FabricTelemetryField{
		c("errors", "sum of the error-class fabric counters on an ACTIVE RDMA port (internal/fabriccounters: RDMA port error counters, the driver's post-FEC frame errors and uncorrectable FEC blocks)"),
		c("pauseFrames", "pause frames sent and received, link-level and every PFC priority, from the port's netdev ethtool statistics (mlx5_core, bnxt_en)"),
		c("ecnMarked", "RoCE packets received ECN-marked (hw_counters np_ecn_marked_roce_packets)"),
		c("cnpSent", "RoCE congestion notification packets sent (hw_counters np_cnp_sent)"),
		c("cnpHandled", "RoCE congestion notification packets handled (hw_counters rp_cnp_handled)"),
		c("outOfSequence", "RoCE packets received out of sequence (hw_counters out_of_sequence, packet_seq_err)"),
		c("fecCorrectedBits", "bits corrected by FEC (ethtool rx_corrected_bits_phy on mlx5_core, rx_corrected_bits on bnxt_en)"),
		c("fecUncorrectableBlocks", "FEC blocks the code could not correct (bnxt_en rx_fec_uncorrectable_blocks)"),
		g("opticTempC", "pluggable module temperature from its EEPROM; needs CAP_NET_ADMIN"),
		g("opticRxPowerMinDbm", "weakest lane receive power of the module in dBm (SFF-8636 modules)"),
		g("opticAlarms", "module alarms: readings past its own thresholds plus its latched alarm flags"),
	}
}

// DiscoverFabricPorts is every ACTIVE RDMA port under sysfs: the node-wide
// view a sampler takes when no runner has named the ports it exercises.
func DiscoverFabricPorts(sysfs string) []FabricPort {
	ib := filepath.Join(sysfs, "class", "infiniband")
	devs, err := os.ReadDir(ib)
	if err != nil {
		return nil
	}
	var out []FabricPort
	for _, d := range devs {
		ports, err := os.ReadDir(filepath.Join(ib, d.Name(), "ports"))
		if err != nil {
			continue
		}
		for _, p := range ports {
			n, err := strconv.Atoi(p.Name())
			if err != nil {
				continue
			}
			if !strings.Contains(strings.ToUpper(fabricReadTrim(filepath.Join(ib, d.Name(), "ports", p.Name(), "state"))), "ACTIVE") {
				continue
			}
			out = append(out, FabricPort{Device: d.Name(), Port: n})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Key() < out[j].Key() })
	return out
}

// FabricCollect reads every ACTIVE RDMA port once and reports each
// FabricTelemetryFields field through set (a value read) or unread (why not),
// exactly once per port, or once with id "" when there is no port at all. The
// signatures are pkg/nodetelemetry's Sample.Set and Sample.Unread. Counters
// are the ports' absolute values: the sampler takes the increase.
func FabricCollect(sysfs string, et FabricEthtool, set func(field, id string, v float64), unread func(field, id, reason string)) {
	fields := FabricTelemetryFields()
	ports := DiscoverFabricPorts(sysfs)
	if len(ports) == 0 {
		for _, f := range fields {
			unread(f.Name, "", "no ACTIVE RDMA port under "+filepath.Join(sysfs, "class", "infiniband"))
		}
		return
	}
	r := ReadFabric(sysfs, ports, et, time.Now())
	for _, p := range ports {
		id := p.Key()
		pr, ok := r.Ports[id]
		if !ok {
			for _, f := range fields {
				unread(f.Name, id, "the port's sysfs entry disappeared")
			}
			continue
		}
		sums := map[FabricClass]uint64{}
		have := map[FabricClass]bool{}
		for n, v := range pr.Counters {
			c := ClassifyFabricCounter(pr.Driver, n)
			if c == FabricClassFecUncorrectable {
				sums[FabricClassError] += v
				have[FabricClassError] = true
			}
			sums[c] += v
			have[c] = true
		}
		emit := func(field string, c FabricClass) {
			if have[c] {
				set(field, id, float64(sums[c]))
			} else {
				unread(field, id, "no such counter on this port (driver "+fabricOrDash(pr.Driver)+")")
			}
		}
		emit("fabric.errors", FabricClassError)
		emit("fabric.pauseFrames", FabricClassPause)
		emit("fabric.ecnMarked", FabricClassEcn)
		emit("fabric.cnpSent", FabricClassCnpSent)
		emit("fabric.cnpHandled", FabricClassCnpHandled)
		emit("fabric.outOfSequence", FabricClassOutOfSequence)
		emit("fabric.fecCorrectedBits", FabricClassFecCorrectedBits)
		emit("fabric.fecUncorrectableBlocks", FabricClassFecUncorrectable)
		if pr.Optic == nil {
			for _, f := range []string{"fabric.opticTempC", "fabric.opticRxPowerMinDbm", "fabric.opticAlarms"} {
				unread(f, id, "module EEPROM not read (no module, no digital diagnostics, or no CAP_NET_ADMIN)")
			}
			continue
		}
		var sum FabricOpticSummary
		sum.add(id, nil, pr.Optic)
		set("fabric.opticTempC", id, pr.Optic.TempC)
		if sum.HaveRx {
			set("fabric.opticRxPowerMinDbm", id, sum.RxMinDbm)
		} else {
			unread("fabric.opticRxPowerMinDbm", id, "the module's lane data is not in the EEPROM window (CMIS)")
		}
		set("fabric.opticAlarms", id, float64(sum.Alarms))
	}
}

func fabricOrDash(s string) string {
	if s == "" {
		return "unknown"
	}
	return s
}
