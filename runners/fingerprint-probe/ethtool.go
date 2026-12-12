// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package main

import (
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"time"
)

// FEC statistics and optic health through the ethtool ioctl (#725).
//
// The ioctl is SIOCETHTOOL through the standard library's syscall package (see
// ethtool_linux.go); there is no new dependency. Two halves, with different
// privilege:
//
//   - Driver statistics (ETHTOOL_GSSET_INFO, GSTRINGS, GSTATS) are open to any
//     caller. They are read twice, over the same window as the PHY counters.
//   - Module EEPROM (ETHTOOL_GMODULEINFO, GMODULEEEPROM) is NOT: the kernel
//     requires CAP_NET_ADMIN (net/ethtool/ioctl.c, the list of commands allowed
//     to anyone). A runner without it gets EPERM and every optic metric is n/a.
//     The runner never asks for the capability.
//
// FEC counters are matched by a per-driver table of the names the DRIVER puts in
// its statistics string set. The names are the drivers' own, taken from the
// upstream kernel source (cited on each entry), and a driver not in the table is
// not guessed at.
//
// WHAT THE IOCTL CANNOT REACH. FEC block counts for ice (and mlx5's) are only
// exposed through the get_fec_stats operation, i.e. ETHTOOL_MSG_FEC_GET over
// generic netlink, not through GSTATS; this runner does not speak generic
// netlink, so on those drivers the corresponding metric is n/a. CMIS per-lane
// Tx/Rx power and bias live on page 11h, which the ioctl's flat window cannot
// address (net/ethtool/eeprom.c maps flat offsets to pages 0-3 only), so a CMIS
// module reports module-level temperature and Vcc and no lane data.

var errNoEthtool = errors.New("ethtool ioctl unavailable")

// fecNames is the set of GSTATS names one driver uses. An empty name means the
// driver does not offer that figure through GSTATS.
type fecNames struct {
	correctedBits, symbolErrors, correctedBlocks, uncorrectableBlocks string
	// bits is the received-bit counter pre-FEC BER is taken against, times
	// bitsScale (a byte counter is scaled by 8).
	bits      string
	bitsScale uint64
}

// fecTable is keyed by the kernel driver name under /sys/class/net/<if>/device/driver.
var fecTable = map[string]fecNames{
	// drivers/net/ethernet/mellanox/mlx5/core/en_stats.c:
	// pport_phy_statistical_stats_desc has rx_pcs_symbol_err_phy and
	// rx_corrected_bits_phy; the received-bit total is derived from
	// rx_bytes_phy (a_octets_received_ok), so the BER is per frame-octet bit and
	// slightly overstated. Block counts are reported only through get_fec_stats
	// (fec_set_block_stats), so they are not here. These counters exist only on
	// devices that support the physical-layer statistical group.
	"mlx5_core": {correctedBits: "rx_corrected_bits_phy", symbolErrors: "rx_pcs_symbol_err_phy",
		bits: "rx_bytes_phy", bitsScale: 8},
	// drivers/net/ethernet/broadcom/bnxt/bnxt_ethtool.c: bnxt_port_stats_ext_arr
	// has rx_bits, rx_pcs_symbol_err, rx_corrected_bits, rx_fec_corrected_blocks
	// and rx_fec_uncorrectable_blocks.
	"bnxt_en": {correctedBits: "rx_corrected_bits", symbolErrors: "rx_pcs_symbol_err",
		correctedBlocks: "rx_fec_corrected_blocks", uncorrectableBlocks: "rx_fec_uncorrectable_blocks",
		bits: "rx_bits", bitsScale: 1},
	// drivers/net/ethernet/intel/ice/ice_ethtool.c: FEC corrected and
	// uncorrectable counts come from ice_get_fec_stats (get_fec_stats), not from
	// the statistics string set, whose only PHY-error entry is rx_crc_errors.nic.
	"ice": {},
	// drivers/net/ethernet/pensando/ionic/ionic_stats.c: no FEC entry in the
	// statistics string set (ionic_stats.h/.c list frames_rx_* port counters).
	"ionic": {},
}

func (n fecNames) any() bool {
	return n.correctedBits != "" || n.symbolErrors != "" || n.correctedBlocks != "" ||
		n.uncorrectableBlocks != "" || n.bits != ""
}

// ethtoolAPI is what the runner needs of the ioctl; tests inject a fake.
type ethtoolAPI struct {
	stats  func(iface string) (map[string]uint64, error)
	module func(iface string) (typ uint32, eeprom []byte, err error)
}

var realEthtool = ethtoolAPI{stats: readEthtoolStats, module: readEthtoolModule}

func driverOf2(sysfs, iface string) string {
	t, err := os.Readlink(filepath.Join(sysfs, "class", "net", iface, "device", "driver"))
	if err != nil {
		return ""
	}
	return filepath.Base(t)
}

// fecSnapshot holds, per port with a table driver offering any FEC name, the
// statistics read; skipped lists physical ports not read (driver not in the
// table with FEC names, or the ioctl failed).
type fecSnapshot struct {
	drivers map[string]string
	stats   map[string]map[string]uint64
	skipped []string
}

func snapshotFEC(sysfs string, ports []string, api ethtoolAPI) fecSnapshot {
	s := fecSnapshot{drivers: map[string]string{}, stats: map[string]map[string]uint64{}}
	for _, p := range ports {
		drv := driverOf2(sysfs, p)
		names, ok := fecTable[drv]
		if !ok || !names.any() {
			s.skipped = append(s.skipped, p)
			continue
		}
		st, err := api.stats(p)
		if err != nil {
			logf("fingerprint-probe: ethtool statistics for %s (%s): %v", p, drv, err)
			s.skipped = append(s.skipped, p)
			continue
		}
		s.drivers[p], s.stats[p] = drv, st
	}
	return s
}

// fecSum totals one figure over the ports read. pick chooses the driver's name
// and scale. ok is false when no port was read, or any port read lacks the
// figure in either snapshot, or a value went backwards: a partial sum is not
// the total.
func fecSum(before, after fecSnapshot, delta bool, pick func(fecNames) (string, uint64)) (uint64, bool) {
	if len(after.stats) == 0 {
		return 0, false
	}
	var sum uint64
	for p, st := range after.stats {
		name, scale := pick(fecTable[after.drivers[p]])
		if name == "" {
			return 0, false
		}
		a, ok := st[name]
		if !ok {
			return 0, false
		}
		if delta {
			b, bok := before.stats[p][name]
			if !bok || a < b {
				return 0, false
			}
			a -= b
		}
		sum += a * scale
	}
	return sum, true
}

func fecMetrics(before, after fecSnapshot, window time.Duration) []kv {
	picks := []struct {
		key  string
		pick func(fecNames) (string, uint64)
	}{
		{"fecCorrectedBitsDelta", func(n fecNames) (string, uint64) { return n.correctedBits, 1 }},
		{"fecPcsSymbolErrorsDelta", func(n fecNames) (string, uint64) { return n.symbolErrors, 1 }},
		{"fecCorrectedBlocksDelta", func(n fecNames) (string, uint64) { return n.correctedBlocks, 1 }},
		{"fecUncorrectableBlocksDelta", func(n fecNames) (string, uint64) { return n.uncorrectableBlocks, 1 }},
	}
	var out []kv
	for _, p := range picks {
		if window <= 0 {
			out = append(out, kv{p.key, notAvailable})
			continue
		}
		v, ok := fecSum(before, after, true, p.pick)
		out = append(out, kv{p.key, u(v, ok)})
	}
	ber := notAvailable
	if window > 0 {
		c, cok := fecSum(before, after, true, picks[0].pick)
		b, bok := fecSum(before, after, true, func(n fecNames) (string, uint64) { return n.bits, n.bitsScale })
		if cok && bok && b > 0 {
			ber = strconv.FormatFloat(float64(c)/float64(b), 'g', 4, 64)
		}
	}
	out = append(out, kv{"preFecBer", ber}, kv{"fecPortsRead", strconv.Itoa(len(after.stats))},
		kv{"fecPortsSkipped", strconv.Itoa(len(after.skipped))})
	return out
}

// --- Module EEPROM ---

// Identifiers from SFF-8024, as ethtool's module-common.h lists them.
const (
	idQSFP, idQSFPPlus, idQSFP28 = 0x0c, 0x0d, 0x11
)

func isCMIS(id byte) bool {
	switch id {
	case 0x18, 0x19, 0x1b, 0x1e, 0x1f, 0x20: // QSFP-DD, OSFP, DSFP, QSFP+/CMIS, SFP-DD, SFP+/CMIS
		return true
	}
	return false
}

type threshold struct {
	hAlarm, lAlarm, hWarn, lWarn float64
	present                      bool
}

// classify says 2 for an alarm, 1 for a warning, 0 for neither.
func (t threshold) classify(v float64) int {
	if !t.present {
		return 0
	}
	switch {
	case v > t.hAlarm || v < t.lAlarm:
		return 2
	case v > t.hWarn || v < t.lWarn:
		return 1
	}
	return 0
}

type opticLane struct {
	rxMW, txMW, biasMA float64
	txOK               bool
}

type optic struct {
	port, kind              string
	tempC, vccV             float64
	lanes                   []opticLane
	laneData                bool
	temp, vcc, rx, tx, bias threshold
}

func be16(b []byte, off int) uint16 { return binary.BigEndian.Uint16(b[off:]) }

// u16thr reads an unsigned threshold quadruple at off, scaled.
func thr(b []byte, off int, signed bool, scale float64) threshold {
	rd := func(o int) float64 {
		if signed {
			return float64(int16(be16(b, o))) * scale
		}
		return float64(be16(b, o)) * scale
	}
	t := threshold{hAlarm: rd(off), lAlarm: rd(off + 2), hWarn: rd(off + 4), lWarn: rd(off + 6)}
	// A module that implements no thresholds reads all zero.
	t.present = t.hAlarm != 0 || t.lAlarm != 0 || t.hWarn != 0 || t.lWarn != 0
	return t
}

// parseModule decodes the flat EEPROM window the kernel returns. Offsets are from
// SFF-8636 (QSFP+/QSFP28) and CMIS as ethtool's qsfp.h and cmis.h define them:
//
//	SFF-8636 lower page: temperature 0x16 (int16, 1/256 C), Vcc 0x1a (uint16,
//	100 uV), Rx power 0x22+2n (0.1 uW), Tx bias 0x2a+2n (2 uA), Tx power 0x32+2n
//	(0.1 uW); thresholds on page 03h, which is flat offset 512 + (addr-128), when
//	the module is paged (status byte 2 bit 2 clear) and the window is 640 bytes.
//	CMIS lower page: temperature 0x0e, Vcc 0x10; thresholds on page 02h at flat
//	384 + (addr-128).
func parseModule(port string, e []byte) (optic, error) {
	if len(e) < 128 {
		return optic{}, fmt.Errorf("EEPROM window of %d bytes is too short", len(e))
	}
	o := optic{port: port}
	switch id := e[0]; {
	case id == idQSFP || id == idQSFPPlus || id == idQSFP28:
		o.kind = "sff8636"
		o.tempC = float64(int16(be16(e, 0x16))) / 256
		o.vccV = float64(be16(e, 0x1a)) / 10000
		if raw := be16(e, 0x16); raw == 0 || raw == 0xffff {
			return optic{}, errors.New("module implements no digital diagnostics")
		}
		o.laneData = true
		for i := 0; i < 4; i++ {
			o.lanes = append(o.lanes, opticLane{
				rxMW:   float64(be16(e, 0x22+2*i)) / 10000,
				biasMA: float64(be16(e, 0x2a+2*i)) * 2 / 1000,
				txMW:   float64(be16(e, 0x32+2*i)) / 10000,
			})
		}
		if e[2]&(1<<2) == 0 && len(e) >= 640 { // paged, and page 03h in the window
			p3 := 512 - 128
			o.temp = thr(e, p3+0x80, true, 1.0/256)
			o.vcc = thr(e, p3+0x90, false, 1.0/10000)
			o.rx = thr(e, p3+0xb0, false, 1.0/10000)
			o.bias = thr(e, p3+0xb8, false, 2.0/1000)
			o.tx = thr(e, p3+0xc0, false, 1.0/10000)
		}
		for i := range o.lanes {
			o.lanes[i].txOK = o.tx.present
		}
	case isCMIS(id):
		o.kind = "cmis"
		raw := be16(e, 0x0e)
		if raw == 0 || raw == 0xffff {
			return optic{}, errors.New("module implements no digital diagnostics")
		}
		o.tempC = float64(int16(raw)) / 256
		o.vccV = float64(be16(e, 0x10)) / 10000
		if len(e) >= 640 {
			p2 := 384 - 128
			o.temp = thr(e, p2+0x80, true, 1.0/256)
			o.vcc = thr(e, p2+0x88, false, 1.0/10000)
		}
	default:
		return optic{}, fmt.Errorf("module identifier 0x%02x is not SFF-8636 or CMIS", id)
	}
	return o, nil
}

func dbm(mw float64) float64 {
	if mw <= 0 {
		return -40 // no light; ethtool prints -inf, which is not a number a gate can compare
	}
	return math.Max(-40, 10*math.Log10(mw))
}

type opticSummary struct {
	read, noLane, alarms, warns int
	tempMax, vccMin             float64
	rxMin, txMin, biasMax       float64
	haveTemp, haveVcc           bool
	haveRx, haveTx, haveBias    bool
	detail                      []string
}

func summarizeOptics(mods []optic) opticSummary {
	var s opticSummary
	flag := func(m optic, what string, v float64, t threshold, unit string) {
		switch t.classify(v) {
		case 2:
			s.alarms++
			s.detail = append(s.detail, fmt.Sprintf("%s %s %.4g%s ALARM", m.port, what, v, unit))
		case 1:
			s.warns++
			s.detail = append(s.detail, fmt.Sprintf("%s %s %.4g%s warning", m.port, what, v, unit))
		}
	}
	for _, m := range mods {
		s.read++
		if !s.haveTemp || m.tempC > s.tempMax {
			s.tempMax, s.haveTemp = m.tempC, true
		}
		if !s.haveVcc || m.vccV < s.vccMin {
			s.vccMin, s.haveVcc = m.vccV, true
		}
		flag(m, "temperature", m.tempC, m.temp, "C")
		flag(m, "vcc", m.vccV, m.vcc, "V")
		if !m.laneData {
			s.noLane++
			continue
		}
		for i, l := range m.lanes {
			rx := dbm(l.rxMW)
			if !s.haveRx || rx < s.rxMin {
				s.rxMin, s.haveRx = rx, true
			}
			if !s.haveBias || l.biasMA > s.biasMax {
				s.biasMax, s.haveBias = l.biasMA, true
			}
			flag(m, fmt.Sprintf("lane%d rx", i+1), l.rxMW, m.rx, "mW")
			flag(m, fmt.Sprintf("lane%d bias", i+1), l.biasMA, m.bias, "mA")
			if l.txOK {
				tx := dbm(l.txMW)
				if !s.haveTx || tx < s.txMin {
					s.txMin, s.haveTx = tx, true
				}
				flag(m, fmt.Sprintf("lane%d tx", i+1), l.txMW, m.tx, "mW")
			}
		}
	}
	return s
}

func opticMetrics(mods []optic) []kv {
	if len(mods) == 0 {
		names := []string{"opticModulesRead", "opticTempMaxC", "opticVccMinV", "opticRxPowerMinDbm",
			"opticTxPowerMinDbm", "opticTxBiasMaxMa", "opticAlarms", "opticWarnings", "opticModulesWithoutLaneData"}
		out := make([]kv, len(names))
		for i, n := range names {
			out[i] = kv{n, notAvailable}
		}
		return out
	}
	s := summarizeOptics(mods)
	f := func(v float64, ok bool) string {
		if !ok {
			return notAvailable
		}
		return strconv.FormatFloat(v, 'f', 2, 64)
	}
	out := []kv{
		{"opticModulesRead", strconv.Itoa(s.read)},
		{"opticTempMaxC", f(s.tempMax, s.haveTemp)},
		{"opticVccMinV", f(s.vccMin, s.haveVcc)},
		{"opticRxPowerMinDbm", f(s.rxMin, s.haveRx)},
		{"opticTxPowerMinDbm", f(s.txMin, s.haveTx)},
		{"opticTxBiasMaxMa", f(s.biasMax, s.haveBias)},
		{"opticAlarms", strconv.Itoa(s.alarms)},
		{"opticWarnings", strconv.Itoa(s.warns)},
		{"opticModulesWithoutLaneData", strconv.Itoa(s.noLane)},
	}
	if len(s.detail) > 0 {
		out = append(out, kv{"opticDetail", joinLimited(s.detail)})
	}
	return out
}

// snapshotOptics reads every port's module once; a port whose module cannot be
// read or parsed is logged and absent.
func snapshotOptics(ports []string, api ethtoolAPI) (mods []optic) {
	sort.Strings(ports)
	for _, p := range ports {
		_, e, err := api.module(p)
		if err == nil {
			var o optic
			if o, err = parseModule(p, e); err == nil {
				mods = append(mods, o)
				continue
			}
		}
		logf("fingerprint-probe: module EEPROM for %s: %v", p, err)
	}
	return
}
