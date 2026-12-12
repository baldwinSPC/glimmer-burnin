// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package main

import (
	"encoding/hex"
	"errors"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// fixture reads a SMART log page from testdata: hex, 16 bytes a line, '#'
// comment lines ignored.
func fixture(t *testing.T, name string) []byte {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("testdata", name))
	if err != nil {
		t.Fatal(err)
	}
	var sb strings.Builder
	for _, line := range strings.Split(string(raw), "\n") {
		if strings.HasPrefix(line, "#") {
			continue
		}
		sb.WriteString(strings.Join(strings.Fields(line), ""))
	}
	b, err := hex.DecodeString(sb.String())
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestAHealthyDrivesLogIsDecoded(t *testing.T) {
	s, err := parseSmartLog(fixture(t, "smart_healthy.hex"))
	if err != nil {
		t.Fatal(err)
	}
	// 314 K on the wire is 41 C: nvme-cli's JSON shows the Kelvin figure and
	// reading it as Celsius reports a drive that would have melted.
	if !s.tempC.ok || s.tempC.v != 41 {
		t.Errorf("temperature = %+v, want 41 C from 314 K", s.tempC)
	}
	want := smartLog{criticalWarning: 0, availableSpare: 100, percentUsed: 3, unsafeShutdowns: 12, mediaErrors: 0, errorLogEntries: 0}
	s.tempC = opt[int]{}
	if s != want {
		t.Errorf("decoded %+v, want %+v", s, want)
	}
}

func TestAFailingDrivesLogIsDecoded(t *testing.T) {
	s, err := parseSmartLog(fixture(t, "smart_degraded.hex"))
	if err != nil {
		t.Fatal(err)
	}
	if s.criticalWarning != 0x04 || s.mediaErrors != 5 || s.availableSpare != 8 ||
		s.percentUsed != 104 || s.unsafeShutdowns != 300 || s.errorLogEntries != 77 || s.tempC.v != 70 {
		t.Errorf("decoded %+v", s)
	}
}

func TestAShortLogIsRefusedNotPaddedWithZeroes(t *testing.T) {
	if _, err := parseSmartLog(make([]byte, 511)); err == nil {
		t.Error("a truncated log was decoded, and its missing counters would read as zero")
	}
}

func TestAZeroTemperatureIsNotReported(t *testing.T) {
	b := fixture(t, "smart_healthy.hex")
	b[1], b[2] = 0, 0
	s, _ := parseSmartLog(b)
	if s.tempC.ok {
		t.Errorf("a controller that reports no temperature was read as %d C", s.tempC.v)
	}
}

func TestACounterBeyond64BitsSaturatesRatherThanWrapping(t *testing.T) {
	b := fixture(t, "smart_healthy.hex")
	b[160+9] = 1 // media errors: bit 72 set, low 64 bits zero
	s, _ := parseSmartLog(b)
	if s.mediaErrors != math.MaxUint64 {
		t.Errorf("media errors = %d: wrapping would make a huge count read as a clean drive", s.mediaErrors)
	}
}

// buildSys lays out a sysfs tree for the named controllers.
func buildSys(t *testing.T, ctrls map[string]map[string]string) string {
	t.Helper()
	root := t.TempDir()
	for name, files := range ctrls {
		for rel, content := range files {
			p := filepath.Join(root, name, rel)
			if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
				t.Fatal(err)
			}
		}
	}
	return root
}

func TestNoControllerMeansNoPrivilegedCall(t *testing.T) {
	calls := 0
	read := func(string) ([]byte, error) { calls++; return nil, errors.New("must not be called") }

	if ds := readNVMeHealth(filepath.Join(t.TempDir(), "absent"), "/dev", read); len(ds) != 0 {
		t.Errorf("drives from a missing sysfs: %v", ds)
	}
	// A sysfs with only a subsystem entry and a fabrics controller.
	sys := buildSys(t, map[string]map[string]string{
		"nvme-subsys0": {"model": "x"},
		"nvme0":        {"transport": "tcp\n", "model": "remote"},
	})
	if ds := readNVMeHealth(sys, "/dev", read); len(ds) != 0 {
		t.Errorf("a fabrics controller was read as a local drive: %v", ds)
	}
	if calls != 0 {
		t.Errorf("%d SMART reads on a node with no local NVMe, each a denial in the host's log", calls)
	}
	if got := nvmeMetrics(nil, nil); len(got) != 0 {
		t.Errorf("metrics for no drives: %v", got)
	}
}

func TestSysfsSuppliesTemperatureAndFirmwareWithoutPrivilege(t *testing.T) {
	sys := buildSys(t, map[string]map[string]string{
		"nvme0": {
			"transport":          "pcie\n",
			"model":              "Example 4TB\n",
			"firmware_rev":       "ABC12345\n",
			"hwmon3/temp1_input": "41850\n",
			"hwmon3/temp1_max":   "84850\n",
		},
	})
	deny := func(string) ([]byte, error) { return nil, errors.New("operation not permitted") }
	ds := readNVMeHealth(sys, "/dev", deny)
	if len(ds) != 1 {
		t.Fatalf("drives = %v", ds)
	}
	d := ds[0]
	if !d.firmware.ok || d.firmware.v != "ABC12345" || d.model != "Example 4TB" {
		t.Errorf("identity = %+v", d)
	}
	if !d.tempC.ok || d.tempC.v != 42 {
		t.Errorf("hwmon temperature = %+v, want 42 from 41850 millidegrees", d.tempC)
	}
	// The SMART fields are n/a, not zero.
	if d.criticalWarning.ok || d.mediaErrors.ok || d.percentUsed.ok || d.smartErr == nil {
		t.Errorf("SMART fields were filled in without a log: %+v", d)
	}
	got := nvmeMetrics(ds, ds)
	keys := map[string]string{}
	for _, m := range got {
		keys[m.key] = m.value
	}
	for _, absent := range []string{"nvmeCriticalWarning", "nvmeMediaErrors", "nvmeMediaErrorsDelta",
		"nvmeWearPct", "nvmeAvailableSparePct", "nvmeUnsafeShutdowns", "nvmeErrorLogEntries"} {
		if v, present := keys[absent]; present {
			t.Errorf("%s=%s was emitted for a drive whose log was never read", absent, v)
		}
	}
	if keys["nvmeTempC"] != "42" || keys["nvmeFirmwareRevisions"] != "nvme0=ABC12345" || keys["nvmeSmartDrives"] != "0" {
		t.Errorf("metrics = %v", keys)
	}
}

func twoDrives(t *testing.T, devs map[string][]byte) []driveHealth {
	t.Helper()
	sys := buildSys(t, map[string]map[string]string{
		"nvme0":  {"model": "A", "firmware_rev": "F1"},
		"nvme1":  {"model": "B", "firmware_rev": "F2"},
		"nvme10": {"model": "C", "firmware_rev": "F3"},
	})
	return readNVMeHealth(sys, "/dev", func(p string) ([]byte, error) {
		if b, ok := devs[filepath.Base(p)]; ok {
			return b, nil
		}
		return nil, errors.New("no such device")
	})
}

func metricMap(ms []nvmeMetric) map[string]string {
	m := map[string]string{}
	for _, x := range ms {
		m[x.key] = x.value
	}
	return m
}

func TestControllersAreOrderedNumerically(t *testing.T) {
	ds := twoDrives(t, nil)
	var names []string
	for _, d := range ds {
		names = append(names, d.name)
	}
	if strings.Join(names, ",") != "nvme0,nvme1,nvme10" {
		t.Errorf("order = %v", names)
	}
}

func TestAHealthyNodeReportsZeroWarningsAndZeroDelta(t *testing.T) {
	h := fixture(t, "smart_healthy.hex")
	ds := twoDrives(t, map[string][]byte{"nvme0": h, "nvme1": h, "nvme10": h})
	m := metricMap(nvmeMetrics(ds, ds))
	want := map[string]string{
		"nvmeSmartDrives": "3", "nvmeCriticalWarning": "0", "nvmeMediaErrors": "0", "nvmeMediaErrorsDelta": "0",
		"nvmeTempC": "41", "nvmeWearPct": "3", "nvmeAvailableSparePct": "100",
		"nvmeUnsafeShutdowns": "36", "nvmeErrorLogEntries": "0",
		"nvmeFirmwareRevisions": "nvme0=F1,nvme1=F2,nvme10=F3",
	}
	for k, v := range want {
		if m[k] != v {
			t.Errorf("%s = %q, want %q", k, m[k], v)
		}
	}
}

func TestTheWorstDriveDecidesTheNode(t *testing.T) {
	h, bad := fixture(t, "smart_healthy.hex"), fixture(t, "smart_degraded.hex")
	ds := twoDrives(t, map[string][]byte{"nvme0": h, "nvme1": bad, "nvme10": h})
	m := metricMap(nvmeMetrics(ds, ds))
	if m["nvmeCriticalWarning"] != "4" || m["nvmeTempC"] != "70" || m["nvmeWearPct"] != "104" ||
		m["nvmeAvailableSparePct"] != "8" || m["nvmeMediaErrors"] != "5" {
		t.Errorf("metrics = %v", m)
	}
}

// Two drives, one of which cannot be asked. The other's clean counters must not
// stand for the node.
func TestAnUnreadableDriveLeavesTheNodeFiguresAbsentNotClean(t *testing.T) {
	h := fixture(t, "smart_healthy.hex")
	ds := twoDrives(t, map[string][]byte{"nvme0": h, "nvme10": h}) // nvme1 unreadable
	m := metricMap(nvmeMetrics(ds, ds))
	if m["nvmeSmartDrives"] != "2" {
		t.Errorf("smart drives = %q", m["nvmeSmartDrives"])
	}
	for _, k := range []string{"nvmeCriticalWarning", "nvmeMediaErrors", "nvmeMediaErrorsDelta", "nvmeWearPct", "nvmeAvailableSparePct"} {
		if v, ok := m[k]; ok {
			t.Errorf("%s=%s reported although one of three drives could not be read", k, v)
		}
	}
}

func TestMediaErrorsAreGatedOnTheChangeNotTheLifetimeTotal(t *testing.T) {
	// A used drive carrying 5 errors from last year is not failing now.
	old := fixture(t, "smart_degraded.hex")
	ds := twoDrives(t, map[string][]byte{"nvme0": old, "nvme1": old, "nvme10": old})
	m := metricMap(nvmeMetrics(ds, ds))
	if m["nvmeMediaErrors"] != "15" || m["nvmeMediaErrorsDelta"] != "0" {
		t.Errorf("lifetime %s delta %s", m["nvmeMediaErrors"], m["nvmeMediaErrorsDelta"])
	}

	// One more during the run is the finding.
	grown := append([]byte{}, old...)
	grown[160] = 6
	after := twoDrives(t, map[string][]byte{"nvme0": old, "nvme1": grown, "nvme10": old})
	m = metricMap(nvmeMetrics(ds, after))
	if m["nvmeMediaErrorsDelta"] != "1" {
		t.Errorf("delta = %q, want 1", m["nvmeMediaErrorsDelta"])
	}

	// A counter that went down was reset; the change is unknowable.
	reset := append([]byte{}, old...)
	reset[160] = 0
	after = twoDrives(t, map[string][]byte{"nvme0": old, "nvme1": reset, "nvme10": old})
	if _, ok := metricMap(nvmeMetrics(ds, after))["nvmeMediaErrorsDelta"]; ok {
		t.Error("a delta was reported across a counter reset")
	}

	// No reading before the run: nothing to difference.
	if _, ok := metricMap(nvmeMetrics(nil, ds))["nvmeMediaErrorsDelta"]; ok {
		t.Error("a delta was reported with no starting reading")
	}
}

func TestAWarningRaisedAndClearedDuringTheRunIsStillReported(t *testing.T) {
	h, bad := fixture(t, "smart_healthy.hex"), fixture(t, "smart_degraded.hex")
	before := twoDrives(t, map[string][]byte{"nvme0": bad, "nvme1": h, "nvme10": h})
	after := twoDrives(t, map[string][]byte{"nvme0": h, "nvme1": h, "nvme10": h})
	if got := metricMap(nvmeMetrics(before, after))["nvmeCriticalWarning"]; got != "4" {
		t.Errorf("critical warning = %q, want 4", got)
	}
	// The peak temperature likewise.
	if got := metricMap(nvmeMetrics(before, after))["nvmeTempC"]; got != "70" {
		t.Errorf("temperature = %q, want the 70 seen before the run", got)
	}
}
