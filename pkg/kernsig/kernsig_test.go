// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package kernsig

import (
	"regexp"
	"strings"
	"testing"
)

// Every pattern must be valid RE2 and stay inside the subset C++ std::regex
// (ECMAScript) reads the same way. The generated header is compiled in a
// container build nobody runs on a laptop, so the subset is enforced here.
func TestPatternsAreInTheSharedSubset(t *testing.T) {
	pats := []string{XidLine, AMDGPUDevice}
	for _, r := range AMDGPUs {
		pats = append(pats, r.Pattern)
	}
	for _, r := range MachineChecks {
		pats = append(pats, r.Pattern)
	}
	for _, p := range pats {
		if _, err := regexp.Compile(p); err != nil {
			t.Errorf("pattern %q does not compile: %v", p, err)
		}
		if strings.Contains(p, "`") {
			t.Errorf("pattern %q contains a backtick; the generated Go raw string cannot hold it", p)
		}
		rest := p
		for {
			i := strings.Index(rest, "(?")
			if i < 0 {
				break
			}
			if !strings.HasPrefix(rest[i:], "(?:") {
				t.Errorf("pattern %q uses a group form ECMAScript does not share: %q", p, rest[i:i+3])
			}
			rest = rest[i+2:]
		}
		for _, bad := range []string{`\A`, `\z`, `\pL`, `[[:`, `\Q`} {
			if strings.Contains(p, bad) {
				t.Errorf("pattern %q uses %s, which is not shared", p, bad)
			}
		}
	}
}

func TestEveryRowHasClassAndSource(t *testing.T) {
	seen := map[int]bool{}
	for _, x := range Xids {
		if x.Class == "" || x.Source == "" || seen[x.Code] {
			t.Errorf("xid row %d: empty class or source, or duplicate", x.Code)
		}
		seen[x.Code] = true
	}
	classes := map[string]bool{}
	for _, r := range AMDGPUs {
		if r.Class == "" || r.Pattern == "" || r.Source == "" || classes[r.Class] {
			t.Errorf("amdgpu row %q: empty field or duplicate class", r.Class)
		}
		classes[r.Class] = true
	}
}

func TestMachineCheckRows(t *testing.T) {
	classes := map[string]bool{}
	for _, r := range MachineChecks {
		if r.Class == "" || r.Pattern == "" || r.Source == "" || classes[r.Class] {
			t.Errorf("machine-check row %q: empty field or duplicate class", r.Class)
		}
		if r.Severity != Warn && r.Severity != Fatal {
			t.Errorf("machine-check row %q: severity must be Warn (corrected) or Fatal (uncorrected)", r.Class)
		}
		classes[r.Class] = true
	}
}

// classifyMachineCheck is the first-match-wins walk the C++ copy makes
// (runners/cpu-bench/machine_check.h); the same lines are asserted there.
func classifyMachineCheck(line string) (MachineCheck, bool) {
	for _, r := range MachineChecks {
		if r.Requires != "" && !strings.Contains(line, r.Requires) {
			continue
		}
		if regexp.MustCompile(r.Pattern).MatchString(line) {
			return r, true
		}
	}
	return MachineCheck{}, false
}

func TestMachineCheckLinesClassify(t *testing.T) {
	for line, want := range map[string]string{
		// x86 bank records: UC is bit 61 of the status, the first hex digit.
		"mce: [Hardware Error]: CPU 3: Machine Check: 0 Bank 5: 9c00000000800400":           "mce_corrected",
		"mce: [Hardware Error]: CPU 3: Machine Check: 0 Bank 5: 8c00000000800400":           "mce_corrected",
		"mce: [Hardware Error]: CPU 3: Machine Check: 0 Bank 5: bd80000000100134":           "mce_uncorrected",
		"mce: [Hardware Error]: CPU 0: Machine Check: 0 Bank 1: f200000000000000":           "mce_uncorrected",
		"mce: [Hardware Error]: CPU 0: Machine Check Exception: 5 Bank 4: 9000000000000000": "mce_exception",
		"mce: [Hardware Error]: Machine check events logged":                                "mce_events_logged",
		// Firmware-first, on x86 and on Arm servers alike.
		"{1}[Hardware Error]: event severity: corrected":   "ghes_corrected",
		"{2}[Hardware Error]: event severity: recoverable": "ghes_uncorrected",
		"{3}[Hardware Error]: event severity: fatal":       "ghes_uncorrected",
		"EDAC MC0: 1 CE memory read error on CPU_SrcID#0_Ha#0_Chan#0_DIMM#0 (channel:0 slot:0 page:0x1 offset:0x0 grain:32 syndrome:0x0)": "edac_corrected",
		"EDAC MC1: 2 UE memory read error on CPU_SrcID#1_Ha#0_Chan#2_DIMM#0 (channel:2 slot:0 page:0x1 offset:0x0 grain:32 syndrome:0x0)": "edac_uncorrected",
		"Memory failure: 0x1a2b3c: recovery action for dirty LRU page: Recovered":                                                         "memory_failure",
	} {
		got, ok := classifyMachineCheck(line)
		if !ok || got.Class != want {
			t.Errorf("%q classified %q (matched %v), want %q", line, got.Class, ok, want)
		}
	}
	for _, line := range []string{
		"{1}[Hardware Error]: event severity: info",
		"mce: CPU0: Thermal monitoring enabled (TM2)",
		"EDAC MC0: Giving out device to module skx_edac controller Skylake Socket#0 IMC#0",
		"NVRM: Xid (PCI:0000:01:00): 79, GPU has fallen off the bus",
	} {
		if got, ok := classifyMachineCheck(line); ok {
			t.Errorf("%q classified %q; it reports no hardware error", line, got.Class)
		}
	}
}
