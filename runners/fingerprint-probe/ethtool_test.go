// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package main

import (
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// testdata/optics/*.hex are EEPROM dumps as the kernel's flat window returns
// them (lower page, page 00h upper, then pages 01h-03h), laid out from the
// SFF-8636 and CMIS offsets in ethtool's qsfp.h and cmis.h.

func eeprom(t *testing.T, name string) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", "optics", name+".hex"))
	if err != nil {
		t.Fatal(err)
	}
	out, err := hex.DecodeString(strings.Join(strings.Fields(string(b)), ""))
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func opticsFrom(t *testing.T, files map[string]string) map[string]string {
	t.Helper()
	api := ethtoolAPI{module: func(p string) (uint32, []byte, error) {
		f, ok := files[p]
		if !ok {
			return 0, nil, errors.New("operation not permitted")
		}
		return 3, eeprom(t, f), nil
	}}
	var ports []string
	for p := range files {
		ports = append(ports, p)
	}
	ports = append(ports, "ethX") // refused
	return phyKV(opticMetrics(snapshotOptics(ports, api)))
}

func TestHealthyQSFP28(t *testing.T) {
	got := opticsFrom(t, map[string]string{"eth0": "qsfp28-healthy"})
	expect(t, got, map[string]string{
		"opticModulesRead": "1", "opticTempMaxC": "38.50", "opticVccMinV": "3.30",
		"opticRxPowerMinDbm": "-3.01", "opticTxPowerMinDbm": "-2.22", "opticTxBiasMaxMa": "7.00",
		"opticAlarms": "0", "opticWarnings": "0", "opticModulesWithoutLaneData": "0",
	})
	if d, ok := got["opticDetail"]; ok {
		t.Errorf("opticDetail = %q on a healthy module", d)
	}
}

func TestDegradedQSFP28AgainstTheModulesOwnThresholds(t *testing.T) {
	got := opticsFrom(t, map[string]string{"eth0": "qsfp28-degraded"})
	// 78 C is over the 75 C high alarm; lane 3 at 0.04 mW is under the 0.05 mW low
	// alarm; lane 2 at 0.09 mW is under the 0.1 mW low warning only; lane 1 bias
	// 11.5 mA is over the 11 mA high warning only.
	expect(t, got, map[string]string{"opticAlarms": "2", "opticWarnings": "2", "opticTempMaxC": "78.00",
		"opticRxPowerMinDbm": "-13.98", "opticTxBiasMaxMa": "11.50"})
	d := got["opticDetail"]
	for _, want := range []string{"eth0 temperature 78C ALARM", "lane3 rx 0.04mW ALARM", "lane2 rx 0.09mW warning"} {
		if !strings.Contains(d, want) {
			t.Errorf("opticDetail = %q, missing %q", d, want)
		}
	}
}

func TestFlatQSFPHasReadingsButNoThresholds(t *testing.T) {
	got := opticsFrom(t, map[string]string{"eth0": "qsfp28-flat"})
	expect(t, got, map[string]string{"opticModulesRead": "1", "opticAlarms": "0", "opticRxPowerMinDbm": "-3.01"})
	// No thresholds, so no Tx power verdict basis: the figure is not emitted.
	if got["opticTxPowerMinDbm"] != notAvailable {
		t.Errorf("opticTxPowerMinDbm = %q without thresholds, want n/a", got["opticTxPowerMinDbm"])
	}
}

func TestCMISReportsModuleLevelOnly(t *testing.T) {
	got := opticsFrom(t, map[string]string{"eth0": "cmis-healthy"})
	expect(t, got, map[string]string{"opticModulesRead": "1", "opticTempMaxC": "45.00", "opticVccMinV": "3.30",
		"opticRxPowerMinDbm": "n/a", "opticTxBiasMaxMa": "n/a", "opticModulesWithoutLaneData": "1",
		"opticAlarms": "0"})
	got = opticsFrom(t, map[string]string{"eth0": "cmis-hot"})
	expect(t, got, map[string]string{"opticAlarms": "1", "opticTempMaxC": "82.00"})
}

func TestUnreadableOrUnsupportedModulesAreNA(t *testing.T) {
	for _, f := range []string{"sfp", "qsfp28-nodom"} {
		got := opticsFrom(t, map[string]string{"eth0": f})
		for k, v := range got {
			if v != notAvailable {
				t.Errorf("%s: %s = %q, want n/a", f, k, v)
			}
		}
	}
	// Every port refused (no CAP_NET_ADMIN): n/a, never a clean 0.
	got := phyKV(opticMetrics(snapshotOptics([]string{"eth0"}, ethtoolAPI{module: func(string) (uint32, []byte, error) {
		return 0, nil, errors.New("operation not permitted")
	}})))
	if got["opticAlarms"] != notAvailable || got["opticModulesRead"] != notAvailable {
		t.Errorf("refused ioctl gave %v", got)
	}
}

func TestShortEEPROMIsAnError(t *testing.T) {
	if _, err := parseModule("eth0", make([]byte, 64)); err == nil {
		t.Error("64-byte window parsed")
	}
}

// --- FEC ---

func fecTree(t *testing.T, drivers map[string]string) string {
	t.Helper()
	root := t.TempDir()
	for p, d := range drivers {
		dir := filepath.Join(root, "class", "net", p, "device")
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		target := filepath.Join(root, "bus", "pci", "drivers", d)
		_ = os.MkdirAll(target, 0o755)
		if err := os.Symlink(target, filepath.Join(dir, "driver")); err != nil {
			t.Fatal(err)
		}
	}
	return root
}

func fakeStats(m map[string]map[string]uint64) ethtoolAPI {
	return ethtoolAPI{stats: func(p string) (map[string]uint64, error) {
		if s, ok := m[p]; ok {
			return s, nil
		}
		return nil, errors.New("no such device")
	}}
}

func TestFECDeltasAndPreFecBerFromDriverNames(t *testing.T) {
	root := fecTree(t, map[string]string{"eth0": "bnxt_en", "eth1": "bnxt_en", "mgmt": "ice"})
	ports := []string{"eth0", "eth1", "mgmt"}
	mk := func(cb, bits, cblk, ublk uint64) map[string]uint64 {
		return map[string]uint64{"rx_corrected_bits": cb, "rx_pcs_symbol_err": 0, "rx_bits": bits,
			"rx_fec_corrected_blocks": cblk, "rx_fec_uncorrectable_blocks": ublk}
	}
	before := snapshotFEC(root, ports, fakeStats(map[string]map[string]uint64{
		"eth0": mk(100, 1e12, 10, 0), "eth1": mk(0, 1e12, 0, 0), "mgmt": {"rx_crc_errors.nic": 0}}))
	after := snapshotFEC(root, ports, fakeStats(map[string]map[string]uint64{
		"eth0": mk(2100, 3e12, 50, 1), "eth1": mk(0, 3e12, 0, 0), "mgmt": {}}))
	got := phyKV(fecMetrics(before, after, time.Minute))
	expect(t, got, map[string]string{
		"fecCorrectedBitsDelta": "2000", "fecCorrectedBlocksDelta": "40", "fecUncorrectableBlocksDelta": "1",
		"fecPcsSymbolErrorsDelta": "0",
		// 2000 corrected bits over 4e12 received bits.
		"preFecBer": "5e-10", "fecPortsRead": "2", "fecPortsSkipped": "1",
	})
	if got2 := phyKV(fecMetrics(before, after, 0)); got2["fecCorrectedBitsDelta"] != notAvailable || got2["preFecBer"] != notAvailable {
		t.Errorf("no window gave %v", got2)
	}
}

func TestFECMlx5HasBitsAndSymbolsButNoBlocks(t *testing.T) {
	root := fecTree(t, map[string]string{"eth0": "mlx5_core"})
	st := func(cb, sym, bytes uint64) map[string]map[string]uint64 {
		return map[string]map[string]uint64{"eth0": {"rx_corrected_bits_phy": cb, "rx_pcs_symbol_err_phy": sym, "rx_bytes_phy": bytes}}
	}
	b := snapshotFEC(root, []string{"eth0"}, fakeStats(st(10, 1, 0)))
	a := snapshotFEC(root, []string{"eth0"}, fakeStats(st(30, 4, 1e9)))
	got := phyKV(fecMetrics(b, a, time.Second))
	expect(t, got, map[string]string{"fecCorrectedBitsDelta": "20", "fecPcsSymbolErrorsDelta": "3",
		"fecCorrectedBlocksDelta": "n/a", "fecUncorrectableBlocksDelta": "n/a", "preFecBer": "2.5e-09"})
}

func TestFECUnreadableMissingOrBackwardsIsNA(t *testing.T) {
	root := fecTree(t, map[string]string{"eth0": "bnxt_en"})
	full := map[string]uint64{"rx_corrected_bits": 10, "rx_pcs_symbol_err": 0, "rx_bits": 100,
		"rx_fec_corrected_blocks": 0, "rx_fec_uncorrectable_blocks": 0}
	b := snapshotFEC(root, []string{"eth0"}, fakeStats(map[string]map[string]uint64{"eth0": full}))
	back := map[string]uint64{"rx_corrected_bits": 5, "rx_pcs_symbol_err": 0, "rx_bits": 200}
	a := snapshotFEC(root, []string{"eth0"}, fakeStats(map[string]map[string]uint64{"eth0": back}))
	got := phyKV(fecMetrics(b, a, time.Second))
	for _, k := range []string{"fecCorrectedBitsDelta", "fecUncorrectableBlocksDelta", "preFecBer"} {
		if got[k] != notAvailable {
			t.Errorf("%s = %q, want n/a", k, got[k])
		}
	}
	// ioctl refused: nothing read, everything n/a, the port counted as skipped.
	s := snapshotFEC(root, []string{"eth0"}, ethtoolAPI{stats: func(string) (map[string]uint64, error) { return nil, errNoEthtool }})
	got = phyKV(fecMetrics(s, s, time.Second))
	if got["fecCorrectedBitsDelta"] != notAvailable || got["fecPortsRead"] != "0" || got["fecPortsSkipped"] != "1" {
		t.Errorf("refused ioctl gave %v", got)
	}
}
