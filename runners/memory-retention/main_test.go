// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package main

import (
	"bytes"
	"strings"
	"testing"
)

func metricsOf(out string) map[string]string {
	m := map[string]string{}
	for _, line := range strings.Split(out, "\n") {
		key, value, ok := strings.Cut(line, "=")
		if !ok || strings.ContainsAny(key, " \t") {
			continue
		}
		m[key] = value
	}
	return m
}

func TestExecuteEndToEndCleanRunPasses(t *testing.T) {
	// The real floor (minHoldSeconds) is 30s per pattern by design; shrunk here
	// so this test exercises the real end-to-end path in about a second
	// instead of a minute, the same reason memory-stress's own tests shrink
	// its hardCapGrace var.
	old := minHoldSeconds
	minHoldSeconds = 1
	defer func() { minHoldSeconds = old }()

	root := fakeRoot(t, map[string]string{"proc/meminfo": meminfo128G})
	vars := map[string]string{
		"BURNIN_DURATION_SECONDS":       "60",
		"BURNIN_RETENTION_MB":           "1",
		"BURNIN_RETENTION_HOLD_SECONDS": "1", // real, but short — two patterns is ~2s
	}
	var out, errOut bytes.Buffer
	code, reason := execute(&out, &errOut, env(vars), root)
	if code != exitPass {
		t.Fatalf("execute = %d (%q), want exitPass\nstderr:\n%s", code, reason, errOut.String())
	}
	m := metricsOf(out.String())
	if m["region_mb"] != "1" {
		t.Errorf("region_mb = %q, want \"1\"", m["region_mb"])
	}
	if m["retention_covered_pct"] != "0.00" { // 1 MiB of about 120 GiB
		t.Errorf("retention_covered_pct = %q, want the region as a share of MemAvailable (0.00 for 1 MiB)", m["retention_covered_pct"])
	}
	if m["retention_patterns_completed"] != "2" {
		t.Errorf("retention_patterns_completed = %q, want \"2\"", m["retention_patterns_completed"])
	}
	if m["retention_bit_flips"] != "0" {
		t.Errorf("retention_bit_flips = %q, want \"0\" on a clean run", m["retention_bit_flips"])
	}
	if _, present := m["retention_first_flip_offset"]; present {
		t.Error("first_flip_offset was reported on a clean run — a metric with nothing behind it")
	}
}

func TestExecuteSkipsATooSmallMachine(t *testing.T) {
	root := fakeRoot(t, map[string]string{"proc/meminfo": "MemTotal: 10240 kB\nMemAvailable: 8192 kB\n"})
	code, reason := execute(&bytes.Buffer{}, &bytes.Buffer{}, env(nil), root)
	if code != exitSkip {
		t.Fatalf("execute on a genuinely tiny machine = %d (%q), want exitSkip", code, reason)
	}
}

func TestExecuteErrorsOnAConfigMistake(t *testing.T) {
	root := fakeRoot(t, map[string]string{"proc/meminfo": meminfo128G})
	code, reason := execute(&bytes.Buffer{}, &bytes.Buffer{}, env(map[string]string{
		"BURNIN_RETENTION_FRACTION": "not a number",
	}), root)
	if code != exitError {
		t.Fatalf("execute with a malformed env var = %d (%q), want exitError", code, reason)
	}
}

func TestExecuteErrorsWhenMeminfoIsUnreadable(t *testing.T) {
	root := t.TempDir() // no proc/meminfo at all
	code, reason := execute(&bytes.Buffer{}, &bytes.Buffer{}, env(nil), root)
	if code != exitError {
		t.Fatalf("execute with no /proc/meminfo = %d (%q), want exitError — the node was not judged, not skipped", code, reason)
	}
}

func TestMarkerFormatsEveryExitCode(t *testing.T) {
	cases := []struct {
		code int
		want string
	}{
		{exitPass, markerPass},
		{exitFail, markerFail + ": why"},
		{exitSkip, markerSkip + ": why"},
		{exitError, markerError + ": why"},
		{99, markerError + ": why"}, // anything unrecognised is an Error, never a silent pass
	}
	for _, c := range cases {
		reason := "why"
		if c.code == exitPass {
			reason = ""
		}
		if got := marker(c.code, reason); got != c.want {
			t.Errorf("marker(%d, %q) = %q, want %q", c.code, reason, got, c.want)
		}
	}
}

// The EDAC counters bracket the hold: a decayed cell that ECC corrected on the
// read-back is invisible to the bit-flip count, and only ce_count saw it.
func TestExecuteReportsEDACDeltas(t *testing.T) {
	old := minHoldSeconds
	minHoldSeconds = 1
	defer func() { minHoldSeconds = old }()
	vars := map[string]string{
		"BURNIN_DURATION_SECONDS":       "60",
		"BURNIN_RETENTION_MB":           "1",
		"BURNIN_RETENTION_HOLD_SECONDS": "1",
	}

	// One controller with two DIMMs, as amd64_edac or ghes_edac publish it.
	mc := "sys/devices/system/edac/mc/mc0/"
	root := fakeRoot(t, map[string]string{
		"proc/meminfo":             meminfo128G,
		mc + "ce_count":            "0",
		mc + "ue_count":            "0",
		mc + "dimm0/dimm_ce_count": "0",
		mc + "dimm0/dimm_ue_count": "0",
		mc + "dimm0/dimm_label":    "DIMM_A1",
		mc + "dimm1/dimm_ce_count": "0",
		mc + "dimm1/dimm_ue_count": "0",
		mc + "dimm1/dimm_label":    "DIMM_B1",
	})
	var out, errOut bytes.Buffer
	if code, reason := execute(&out, &errOut, env(vars), root); code != exitPass {
		t.Fatalf("execute = %d (%q)\nstderr:\n%s", code, reason, errOut.String())
	}
	m := metricsOf(out.String())
	if m["edac_ce_delta"] != "0" || m["edac_ue_delta"] != "0" || m["dimm_uncorrected_delta"] != "0" || m["edac_dimms"] != "2" {
		t.Errorf("EDAC metrics = %v", m)
	}
	if _, ok := m["dimm_corrected_per_hour"]; !ok {
		t.Error("dimm_corrected_per_hour missing")
	}

	// No EDAC tree: omitted, never 0 and never n/a (an empty EDAC directory
	// cannot tell non-ECC RAM from an unloaded driver), so a gate fails closed.
	root = fakeRoot(t, map[string]string{"proc/meminfo": meminfo128G})
	out.Reset()
	if code, reason := execute(&out, &errOut, env(vars), root); code != exitPass {
		t.Fatalf("execute = %d (%q)", code, reason)
	}
	m = metricsOf(out.String())
	for _, k := range []string{"edac_ce_delta", "edac_ue_delta", "dimm_uncorrected_delta", "dimm_corrected_per_hour", "edac_dimms"} {
		if v, ok := m[k]; ok {
			t.Errorf("%s = %q without EDAC; it must be omitted", k, v)
		}
	}
	if m["edac_status"] != "absent" {
		t.Errorf("edac_status = %q, want absent", m["edac_status"])
	}
}
