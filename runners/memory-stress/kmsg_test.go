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
