// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package main

import (
	"os"
	"path/filepath"
	"testing"
)

// testdata/healthy and testdata/degraded are small fixture trees in the shape
// of a two-socket host: sys/ stands for /sys, proc/ for /proc. degraded is the
// same host after everything this file gates went wrong at once.

func platform(t *testing.T, tree string) map[string]string {
	t.Helper()
	root := filepath.Join("testdata", tree)
	got := map[string]string{}
	for _, m := range readPlatform(filepath.Join(root, "sys"), filepath.Join(root, "proc"), nil) {
		got[m.key] = m.val
	}
	return got
}

func expect(t *testing.T, got map[string]string, want map[string]string) {
	t.Helper()
	for k, v := range want {
		g, ok := got[k]
		if !ok {
			t.Errorf("%s was not emitted, want %q", k, v)
		} else if g != v {
			t.Errorf("%s = %q, want %q", k, g, v)
		}
	}
}

func TestAHealthyHostReadsAsItIs(t *testing.T) {
	expect(t, platform(t, "healthy"), map[string]string{
		"cpuOnlineCount": "4", "cpuOfflineCount": "0", "cpuSocketCount": "2", "smtActive": "1",
		"cpuModel": "AMD EPYC 9654 96-Core Processor", "cpuStepping": "1",
		"cpuMicrocodeMin": "168825160", "cpuMicrocodeDistinct": "1", "cpuMicrocode": "0xa101148",
		"cpuGovernorsDistinct": "1", "cpuPerformanceGovernorCount": "4", "cpuGovernors": "performance",
		"cpuBoostEnabled": "1",
		"numaNodeCount":   "2", "numaNodeCpusMin": "2", "acceleratorsNumaUnbound": "0",
		"kernelTaintMask": "0", "kernelTaintFaultBits": "0", "kernelTaintFlags": "none",
		"hugepagesTotal": "4", "hugepagesFree": "4", "hugepageSizeKiB": "2048",
		"hugepagesReservedGB": "0.0", "transparentHugepages": "madvise",
		"dimmCount": "3", "dimmSlotCount": "4", "dimmTotalGB": "51.5", "dimmsBelowRatedSpeed": "0",
		"dimmManufacturers": "Samsung", "dimmConfiguredSpeeds": "4800",
	})
}

func TestADegradedHostShowsEveryFault(t *testing.T) {
	expect(t, platform(t, "degraded"), map[string]string{
		"cpuOnlineCount": "3", "cpuOfflineCount": "1", "smtActive": "0",
		"cpuMicrocodeMin": "168825156", "cpuGovernors": "powersave", "cpuPerformanceGovernorCount": "0",
		"cpuBoostEnabled": "0",
		// cpu3 is offline, so node1 holds one CPU against node0's two.
		"kernelTaintMask": "4224", "kernelTaintFaultBits": "128", "kernelTaintFlags": "DO",
		"hugepagesTotal": "0", "transparentHugepages": "never",
		// One module missing, one trained at 4400 against a rated 4800.
		"dimmCount": "2", "dimmSlotCount": "4", "dimmsBelowRatedSpeed": "1",
	})
}

func TestNothingReadableIsNotApplicableNeverZero(t *testing.T) {
	// Every number the runner could not read must be "n/a": a 0 would pass a
	// `Equal 0` gate on a host nobody looked at.
	empty := t.TempDir()
	got := map[string]string{}
	for _, m := range readPlatform(empty, empty, nil) {
		got[m.key] = m.val
	}
	for _, k := range []string{
		"cpuOnlineCount", "cpuOfflineCount", "cpuSocketCount", "smtActive", "cpuMicrocodeMin",
		"cpuMicrocodeDistinct", "cpuGovernorsDistinct", "cpuPerformanceGovernorCount", "cpuBoostEnabled",
		"numaNodeCount", "numaNodeCpusMin", "acceleratorsNumaUnbound", "kernelTaintMask",
		"kernelTaintFaultBits", "hugepagesTotal", "hugepagesFree", "hugepagesReservedGB",
		"dimmCount", "dimmSlotCount", "dimmTotalGB", "dimmsBelowRatedSpeed",
	} {
		if got[k] != "n/a" {
			t.Errorf("%s = %q on an unreadable host, want n/a", k, got[k])
		}
	}
	for _, k := range []string{"cpuModel", "cpuGovernors", "kernelTaintFlags", "dimmPartNumbers"} {
		if v, ok := got[k]; ok {
			t.Errorf("evidence string %s = %q was emitted with nothing to read", k, v)
		}
	}
}

func TestAnUnreadableDMITableIsNotZeroDIMMs(t *testing.T) {
	// The table is root-only. The runner as an unprivileged user gets EACCES,
	// which is the same shape as a missing file here.
	root := t.TempDir()
	got := readDIMMs(root)
	if got[0].key != "dimmCount" || got[0].val != "n/a" {
		t.Errorf("dimmCount = %+v, want n/a", got[0])
	}
}

func TestATruncatedOrUnknownSizeTableDropsTheWholeReading(t *testing.T) {
	good, err := os.ReadFile("testdata/healthy/sys/firmware/dmi/tables/DMI")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := parseSMBIOSMemory(good[:len(good)-9]); err == nil {
		t.Error("a table cut off before its end-of-table record parsed")
	}
	// Size 0xFFFF is "unknown", as in cpu-bench's memory_population.h: neither
	// installed nor empty, so the count is unknown.
	unknown := append([]byte(nil), good...)
	for i := 0; i+14 < len(unknown); i++ {
		if unknown[i] == 17 && unknown[i+1] == 0x22 { // first type 17 header
			unknown[i+12], unknown[i+13] = 0xFF, 0xFF
			break
		}
	}
	if _, err := parseSMBIOSMemory(unknown); err == nil {
		t.Error("an unknown module size was counted")
	}
}

func TestExtendedAndKilobyteSizes(t *testing.T) {
	f := make([]byte, 0x22)
	f[0], f[1] = 17, 0x22
	f[0x0C], f[0x0D] = 0xFF, 0x7F // 0x7FFF: see the extended size
	f[0x1C] = 0x00
	f[0x1D] = 0x00
	f[0x1E] = 0x02 // 0x00020000 MB = 128 GiB
	d, err := parseMemoryDevice(f, nil)
	if err != nil || d.sizeMB != 131072 {
		t.Errorf("extended size = %d (%v), want 131072", d.sizeMB, err)
	}
	f[0x0C], f[0x0D] = 0x00, 0x84 // bit 15 set: 0x0400 KB
	if d, _ := parseMemoryDevice(f, nil); d.sizeMB != 1 {
		t.Errorf("kilobyte size = %d MB, want 1", d.sizeMB)
	}
}

func TestSerialsAreDigestedNeverEmitted(t *testing.T) {
	for _, m := range readDIMMs("testdata/healthy/sys") {
		if m.key == "dimmSerialDigests" && (len(m.val) != 3*16+2 || m.val == "S1,S2,S3") {
			t.Errorf("dimmSerialDigests = %q, want three 16-hex digests", m.val)
		}
	}
}

func TestUnboundAcceleratorOnAMultiNodeHost(t *testing.T) {
	root := t.TempDir()
	writeFile(t, filepath.Join(root, "devices", "system", "node", "node0", "cpulist"), "0-1\n")
	writeFile(t, filepath.Join(root, "devices", "system", "node", "node1", "cpulist"), "2-3\n")
	writeFile(t, filepath.Join(root, "bus", "pci", "devices", "0000:01:00.0", "numa_node"), "1\n")
	writeFile(t, filepath.Join(root, "bus", "pci", "devices", "0000:02:00.0", "numa_node"), "-1\n")
	devs := []device{{PCIAddress: "0000:01:00.0"}, {PCIAddress: "0000:02:00.0"}}
	n, ok := acceleratorsWithoutNuma(root, devs, numaInfo(root))
	if !ok || n != 1 {
		t.Errorf("unbound = %d (%v), want 1", n, ok)
	}
	// An unreadable numa_node is unknown, not bound.
	if _, ok := acceleratorsWithoutNuma(root, append(devs, device{PCIAddress: "0000:03:00.0"}), numaInfo(root)); ok {
		t.Error("a device whose numa_node could not be read was counted as measured")
	}
}

func TestIntelPstateNoTurboInvertsToBoost(t *testing.T) {
	root := t.TempDir()
	writeFile(t, filepath.Join(root, "intel_pstate", "no_turbo"), "1\n")
	if v, ok := boostEnabled(root); !ok || v != 0 {
		t.Errorf("no_turbo=1 gave boost %d (%v), want 0", v, ok)
	}
}

func TestCmdlineParametersAreBooleansAndTheLineIsDigested(t *testing.T) {
	expect(t, platform(t, "healthy"), map[string]string{
		"cmdlineMitigationsOff": "0", "cmdlineIsolcpus": "1", "cmdlineHugepagesSet": "1", "cmdlineIommuOn": "1",
	})
	expect(t, platform(t, "degraded"), map[string]string{
		"cmdlineMitigationsOff": "1", "cmdlineIsolcpus": "0", "cmdlineHugepagesSet": "0", "cmdlineIommuOn": "0",
	})
	got := platform(t, "healthy")
	if len(got["cmdlineDigest"]) != 16 || got["cmdline"] == "" {
		t.Errorf("cmdline %q digest %q", got["cmdline"], got["cmdlineDigest"])
	}
	// An unreadable command line is unknown: 0 would say "mitigations are on".
	for _, m := range cmdlineMetrics(t.TempDir()) {
		if m.val != "n/a" {
			t.Errorf("%s = %q with no cmdline, want n/a", m.key, m.val)
		}
	}
}

func TestInterpretTimex(t *testing.T) {
	cases := []struct {
		state  int
		status int32
		off    int64
		sync   string
		us     string
	}{
		{0, 0, -250, "1", "250"},
		{timeError, staUnsync, 0, "0", "0"},
		{0, staUnsync, 10, "0", "10"},
		{0, staNano, -3_000_000, "1", "3000"}, // nanoseconds
	}
	for _, c := range cases {
		got := interpretTimex(c.state, c.status, c.off)
		if got[0].val != c.sync || got[1].val != c.us {
			t.Errorf("%+v -> %+v", c, got)
		}
	}
}
