// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package main

import (
	"github.com/baldwinSPC/glimmer-burnin/pkg/runner"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// satThatLogs is a stressapptest whose run is the moment the kernel logs a
// fault: it appends to the captured kmsg file while "loading".
func satThatLogs(t *testing.T, kmsg, line string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "stressapptest")
	script := "#!/bin/sh\nprintf '%s\\n' '" + line + "' >> '" + kmsg + "'\ncat <<'SATEOF'\n" + cleanRun + "\nSATEOF\nexit 0\n"
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestXidDuringTheLoadWindowIsCountedAndHistoryIsNot(t *testing.T) {
	kmsg := filepath.Join(t.TempDir(), "kmsg")
	if err := os.WriteFile(kmsg, []byte("3,1,10,-;NVRM: Xid (PCI:0000:01:00): 31, before the load\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv(kmwEnvAfterSeq, "")
	_, _, stdout, stderr := runExecute(t, cleanRun, 0, map[string]string{
		"BURNIN_KMSG_PATH":         kmsg,
		"BURNIN_STRESSAPPTEST_BIN": satThatLogs(t, kmsg, "3,2,20,-;NVRM: Xid (PCI:0000:01:00): 48, during the load"),
	})
	m := metrics(t, stdout)
	if m["xid_source"] != "kmsg" || m["xid_count"] != "1" || m["last_xid_code"] != "48" {
		t.Errorf("want exactly the in-window Xid 48; got source=%q count=%q code=%q\nstdout:\n%s\nstderr:\n%s",
			m["xid_source"], m["xid_count"], m["last_xid_code"], stdout, stderr)
	}
}

func TestAnUnreadableKernelLogFailsTheCounterClosed(t *testing.T) {
	_, _, stdout, _ := runExecute(t, cleanRun, 0, map[string]string{
		"BURNIN_KMSG_PATH": filepath.Join(t.TempDir(), "absent"),
	})
	m := metrics(t, stdout)
	if m["xid_source"] != "none" || !strings.Contains(m["xid_source_detail"], "hostPaths") {
		t.Errorf("xid_source=%q detail=%q, want none with a remedy", m["xid_source"], m["xid_source_detail"])
	}
	if _, ok := m["xid_count"]; ok {
		t.Error("xid_count must be absent, not zero, when the log could not be read")
	}
}

// The kernel-log keys must reach the operator under registered names: a key
// that normalises to something else is silently ungateable.
func TestKernelLogKeysParseToRegisteredNames(t *testing.T) {
	kmsg := filepath.Join(t.TempDir(), "kmsg")
	if err := os.WriteFile(kmsg, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv(kmwEnvAfterSeq, "")
	code, _, stdout, _ := runExecute(t, cleanRun, 0, map[string]string{
		"BURNIN_KMSG_PATH":         kmsg,
		"BURNIN_STRESSAPPTEST_BIN": satThatLogs(t, kmsg, "3,2,20,-;NVRM: Xid (PCI:0000:01:00): 48, during the load"),
	})
	res := runner.Parse("memory-stress", stdout, code)
	if len(res.InvalidNames) != 0 {
		t.Fatalf("invalid names: %v", res.InvalidNames)
	}
	for _, name := range []string{"xidEvents", "lastXidCode", "kernelHwErrors", "kernelFatalErrors", "kmsgSxidEvents", "kmsgAerUncorrectedEvents", "kmsgLastSeq", "kmsgEventDetail", "xidSource"} {
		if _, ok := res.Metrics[name]; !ok {
			t.Errorf("%s did not reach the result (metrics: %v)", name, res.Metrics)
		}
	}
	if res.Metrics["xidEvents"] != "1" {
		t.Errorf("xidEvents = %v, want 1", res.Metrics["xidEvents"])
	}
}

// satKilledByMemoryFault is a stressapptest the kernel kills mid-load: it
// appends lines to the captured kmsg file, as the machine-check path would,
// and then raises SIGBUS on itself.
func satKilledByMemoryFault(t *testing.T, kmsg string, lines ...string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "stressapptest")
	script := "#!/bin/sh\n"
	for _, l := range lines {
		script += "printf '%s\\n' '" + l + "' >> '" + kmsg + "'\n"
	}
	script += "kill -BUS $$\n"
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return path
}

// End to end, with no EDAC sysfs at all: the kernel log alone corroborates the
// SIGBUS and names the DIMM; a corrected error, or an uncorrected one from
// before the window, does not.
func TestSIGBUSIsCorroboratedByTheKernelLog(t *testing.T) {
	const before = "2,1,10,-;mce: [Hardware Error]: CPU 3: Machine Check: 0 Bank 5: bd80000000100134"
	for _, tc := range []struct {
		name     string
		lines    []string
		wantCode int
		says     []string
	}{
		{"x86 uncorrected machine check, EDAC decode and memory failure", []string{
			"2,2,20,-;mce: [Hardware Error]: CPU 3: Machine Check: 0 Bank 5: bd80000000100134",
			"2,3,21,-;mce: [Hardware Error]: TSC 0 ADDR 1fffff000 MISC 8c ",
			"0,4,22,-;EDAC MC1: 1 UE memory read error on CPU_SrcID#1_Ha#0_Chan#2_DIMM#0 (channel:2 slot:0 page:0x1fffff offset:0x0 grain:32 syndrome:0x0)",
			"3,5,23,-;Memory failure: 0x1fffff: Sending SIGBUS to stressapptest:4242 due to hardware memory corruption",
		}, exitFail, []string{
			"3 uncorrected machine-check line(s)",
			"attributed to mce_addr=1fffff000; edac_dimm=MC1 CPU_SrcID#1_Ha#0_Chan#2_DIMM#0 channel:2 slot:0; memory_failure_pfn=0x1fffff",
		}},
		{"firmware-first record on an Arm server", []string{
			"2,2,20,-;{1}[Hardware Error]: event severity: recoverable",
			"2,3,21,-;{1}[Hardware Error]:   DIMM location: P0_Node0_Channel1_Dimm0 DIMM_B1 ",
		}, exitFail, []string{"attributed to ghes_dimm=P0_Node0_Channel1_Dimm0 DIMM_B1"}},
		{"a corrected error on another DIMM is not blamed", []string{
			"2,2,20,-;{1}[Hardware Error]: event severity: corrected",
			"2,3,21,-;{1}[Hardware Error]:   DIMM location: P0_Node0_Channel0_Dimm0 DIMM_A1 ",
		}, exitError, []string{"no uncorrected machine-check line was logged during the run"}},
		{"history before the window is not charged to it", nil,
			exitError, []string{"no uncorrected machine-check line was logged during the run"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			kmsg := filepath.Join(t.TempDir(), "kmsg")
			if err := os.WriteFile(kmsg, []byte(before+"\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			t.Setenv(kmwEnvAfterSeq, "")
			code, reason, stdout, stderr := runExecute(t, "", 0, map[string]string{
				"BURNIN_KMSG_PATH":         kmsg,
				"BURNIN_STRESSAPPTEST_BIN": satKilledByMemoryFault(t, kmsg, tc.lines...),
			})
			if code != tc.wantCode {
				t.Fatalf("exit = %d (%s), want %d\nstderr:\n%s", code, reason, tc.wantCode, stderr)
			}
			for _, s := range append([]string{"SIGBUS"}, tc.says...) {
				if !strings.Contains(reason, s) {
					t.Errorf("reason %q does not say %q", reason, s)
				}
			}
			if m := metrics(t, stdout); m["xid_source"] != "kmsg" {
				t.Errorf("xid_source = %q, want kmsg", m["xid_source"])
			}
		})
	}
}

// A SIGBUS on a node whose kernel log cannot be opened says that it could not
// look, rather than that nothing was logged.
func TestSIGBUSWithAnUnreadableKernelLogSaysSo(t *testing.T) {
	kmsg := filepath.Join(t.TempDir(), "absent")
	code, reason, _, _ := runExecute(t, "", 0, map[string]string{
		"BURNIN_KMSG_PATH":         kmsg,
		"BURNIN_STRESSAPPTEST_BIN": satKilledByMemoryFault(t, filepath.Join(t.TempDir(), "elsewhere")),
	})
	if code != exitError || !strings.Contains(reason, "no machine-check line could be checked (the kernel log could not be opened") {
		t.Errorf("exit = %d (%s), want an Error saying the kernel log could not be opened", code, reason)
	}
}
