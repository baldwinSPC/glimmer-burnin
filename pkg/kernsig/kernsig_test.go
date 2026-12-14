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
	pats := []string{XidLine, XidAny, SXidLine, AMDGPUDevice, PCIAddress, MachineCheckCPU}
	for _, r := range AMDGPUs {
		pats = append(pats, r.Pattern)
	}
	for _, r := range Hosts {
		pats = append(pats, r.Pattern)
	}
	for _, r := range MachineChecks {
		pats = append(pats, r.Pattern)
	}
	for _, r := range MemoryLocations {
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

func TestEveryHostRowIsWellFormed(t *testing.T) {
	name := regexp.MustCompile(`^[a-z0-9]+(?:_[a-z0-9]+)*$`)
	classes := map[string]bool{XidUnparsed: true, XidUnclassified: true}
	for _, r := range AMDGPUs {
		classes[r.Class] = true
	}
	for _, r := range Hosts {
		if r.Class == "" || r.Pattern == "" || r.Source == "" || !name.MatchString(r.Class) {
			t.Errorf("host row %q: empty field or a class that is not snake_case", r.Class)
		}
		// A host class may not reuse an amdgpu or another host class: a class
		// names one row, so a consumer reading it knows which pattern fired.
		if classes[r.Class] {
			t.Errorf("host row %q: class already used", r.Class)
		}
		classes[r.Class] = true
		if r.Counter != "" && !name.MatchString(r.Counter) {
			t.Errorf("host row %q: counter %q is not snake_case (it becomes kmsg_<counter>_events)", r.Class, r.Counter)
		}
		// The aggregates and the per-GPU totals are their own names.
		switch r.Counter {
		case "xid", "hw", "fatal", "xid_fatal", "amdgpu_fatal":
			t.Errorf("host row %q: counter %q collides with an aggregate", r.Class, r.Counter)
		}
	}
	if len(HostCounters()) == 0 {
		t.Error("no host counters")
	}
}

// Ordering is part of the table: a narrower or more severe row must precede
// the wider one, or the wider one claims its lines. Each case names a line and
// the row that must win; a reorder that breaks one fails here, before the
// corpus in testdata/kmsg (which the runners assert) is even consulted.
func TestHostRowOrderLetsTheNarrowerRowWin(t *testing.T) {
	first := func(line string) string {
		for _, r := range Hosts {
			p := r.Pattern
			if r.Fold {
				p = "(?i)" + p
			}
			if (r.Requires == "" || strings.Contains(line, r.Requires)) && regexp.MustCompile(p).MatchString(line) {
				return r.Class
			}
		}
		return ""
	}
	for line, want := range map[string]string{
		"nvidia-nvswitch0: SXid (PCI:0000:05:00.0): 28002, Fatal, Link 5":         "sxid_fatal",
		"nvidia-nvswitch0: SXid (PCI:0000:05:00.0): 20034, Non-fatal, Link 12":    "sxid",
		"pcieport 0000:00:01.0: AER: Uncorrected (Fatal) error received: 01:00.0": "aer_uncorrected_fatal",
		"pcieport 0000:00:01.0: AER: Uncorrected (Non-Fatal) error received":      "aer_uncorrected",
		"pcieport 0000:00:01.0: AER: Corrected error received: 0000:01:00.0":      "aer_corrected",
		"{1}[Hardware Error]: event severity: recoverable":                        "ghes_uncorrected",
		"{1}[Hardware Error]: event severity: corrected":                          "hardware_error",
		"mce: [Hardware Error]: CPU 3: Machine Check Exception: 4 Bank 7":         "mce_uncorrected",
		"mce: [Hardware Error]: Machine check events logged":                      "mce",
		"EDAC MC0: 1 UE memory read error on DIMM#0":                              "edac_ue",
		"amdgpu 0000:03:00.0: amdgpu: RAS: uncorrectable error detected in umc":   "uncorrectable_error",
		"amdgpu 0000:43:00.0: amdgpu: GPU reset(5) succeeded!":                    "amdgpu_unclassified",
		"pcieport 0000:00:01.0: AER: enabled with IRQ 25":                         "",
		"ghes_edac: GHES probing device list is empty":                            "",
	} {
		if got := first(line); got != want {
			t.Errorf("%q: first row %q, want %q", line, got, want)
		}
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

// memoryLocation is the first-match-wins walk the Go copy makes
// (kmwMemoryLocation in internal/kernsigstamp/matcher.go.src).
func memoryLocation(line string) (string, string, bool) {
	for _, r := range MemoryLocations {
		if r.Requires != "" && !strings.Contains(line, r.Requires) {
			continue
		}
		m := regexp.MustCompile(r.Pattern).FindStringSubmatch(line)
		if m == nil {
			continue
		}
		var parts []string
		for _, g := range m[1:] {
			if g = strings.Join(strings.Fields(g), " "); g != "" {
				parts = append(parts, g)
			}
		}
		return r.Class, strings.Join(parts, " "), true
	}
	return "", "", false
}

func TestMemoryLocationRows(t *testing.T) {
	classes := map[string]bool{}
	for _, r := range MemoryLocations {
		if r.Class == "" || r.Pattern == "" || r.Source == "" || classes[r.Class] {
			t.Errorf("memory-location row %q: empty field or duplicate class", r.Class)
		}
		if regexp.MustCompile(r.Pattern).NumSubexp() == 0 {
			t.Errorf("memory-location row %q: the pattern captures nothing", r.Class)
		}
		classes[r.Class] = true
	}
}

func TestMemoryLocationLines(t *testing.T) {
	for line, want := range map[string][2]string{
		"EDAC MC1: 2 UE memory read error on CPU_SrcID#1_Ha#0_Chan#2_DIMM#0 (channel:2 slot:0 page:0x1 offset:0x0 grain:32 syndrome:0x0 - err_code:0x0000:0x0090 (x) on y)": {"edac_dimm", "MC1 CPU_SrcID#1_Ha#0_Chan#2_DIMM#0 channel:2 slot:0"},
		"EDAC MC0: 1 UE on P0 DIMM B0 (csrow:3 channel:1 page:0x2 offset:0x0 grain:64)":                                                                                     {"edac_dimm", "MC0 P0 DIMM B0 csrow:3 channel:1"},
		"EDAC MC0: 1 UE ECC error on unknown memory (page:0x0 offset:0x0 grain:0)":                                                                                          {"edac_dimm", "MC0 unknown memory"},
		"{2}[Hardware Error]:   DIMM location: P0_Node0_Channel1_Dimm0 DIMM_B1 ":                                                                                            {"ghes_dimm", "P0_Node0_Channel1_Dimm0 DIMM_B1"},
		"{2}[Hardware Error]:   node:0 card:1 module:0 rank:0 bank:3 row:1 column:8 ":                                                                                       {"ghes_node", "node:0 card:1 module:0 rank:0 bank:3 row:1 column:8"},
		"Memory failure: 0x1a2b3c: Sending SIGBUS to stressapptest:4242 due to hardware memory corruption":                                                                  {"memory_failure_pfn", "0x1a2b3c"},
		"mce: [Hardware Error]: TSC 0 ADDR 1fffff000 MISC 8c ":                                                                                                              {"mce_addr", "1fffff000"},
	} {
		class, loc, ok := memoryLocation(line)
		if !ok || class != want[0] || loc != want[1] {
			t.Errorf("%q located %q %q (matched %v), want %q %q", line, class, loc, ok, want[0], want[1])
		}
	}
	for _, line := range []string{
		"EDAC MC0: 1 CE memory read error on CPU_SrcID#0_Ha#0_Chan#0_DIMM#0 (channel:0 slot:0 page:0x1 offset:0x0 grain:32 syndrome:0x0)",
		"{1}[Hardware Error]: event severity: corrected",
		"mce: [Hardware Error]: Machine check events logged",
	} {
		if class, loc, ok := memoryLocation(line); ok {
			t.Errorf("%q located %q %q; it names no memory location of an uncorrected error", line, class, loc)
		}
	}
}

// MachineCheckCPU names the CPU of every x86 bank record, and of nothing the
// other rows match: those are counted without a socket.
func TestMachineCheckCPU(t *testing.T) {
	re := regexp.MustCompile(MachineCheckCPU)
	for line, want := range map[string]string{
		"mce: [Hardware Error]: CPU 3: Machine Check: 0 Bank 5: 9c00000000800400":           "3",
		"mce: [Hardware Error]: CPU 127: Machine Check: 0 Bank 4: bd80000000100134":         "127",
		"mce: [Hardware Error]: CPU 0: Machine Check Exception: 5 Bank 4: 9000000000000000": "0",
	} {
		m := re.FindStringSubmatch(line)
		if m == nil || m[1] != want {
			t.Errorf("%q: cpu %v, want %s", line, m, want)
		}
		if r, ok := classifyMachineCheck(line); !ok || !strings.HasPrefix(r.Class, "mce_") {
			t.Errorf("%q: not a bank record row", line)
		}
	}
	for _, line := range []string{
		"mce: [Hardware Error]: Machine check events logged",
		"{1}[Hardware Error]: event severity: corrected",
		"EDAC MC0: 1 CE memory read error on CPU_SrcID#0_Ha#0_Chan#0_DIMM#0 (channel:0 slot:0 page:0x1 offset:0x0 grain:32 syndrome:0x0)",
		"mce: CPU0: Thermal monitoring enabled (TM2)",
	} {
		if re.MatchString(line) {
			t.Errorf("%q: attributed to a CPU; it names none", line)
		}
	}
}

// TestSXidLine pins what SXidLine takes out of the Fabric Manager user guide's
// own example lines, and what it leaves alone.
func TestSXidLine(t *testing.T) {
	re := regexp.MustCompile("(?i)" + SXidLine)
	for _, c := range []struct {
		line                 string
		bdf, code, sev, link string
	}{
		// The guide's example, verbatim.
		{"nvidia-nvswitch3: SXid (PCI:0000:c1:00.0): 28006, Non-fatal, Link 46 MC TS crumbstore MCTO (First)",
			"0000:c1:00.0", "28006", "Non-fatal", "46"},
		{"nvidia-nvswitch0: SXid (PCI:0000:05:00.0): 28002, Fatal, Link 5 TLC Rx Fatal Error",
			"0000:05:00.0", "28002", "Fatal", "5"},
		{"nvidia-nvswitch0: SXid (PCI:0000:05:00.0): 20034, Non-fatal, informational",
			"0000:05:00.0", "20034", "Non-fatal", ""},
	} {
		m := re.FindStringSubmatch(c.line)
		if m == nil {
			t.Errorf("%q: no match", c.line)
			continue
		}
		if m[1] != c.bdf || m[2] != c.code || m[3] != c.sev || m[4] != c.link {
			t.Errorf("%q: got bdf=%q code=%q sev=%q link=%q", c.line, m[1], m[2], m[3], m[4])
		}
	}
	// The guide's follow-on lines for the same event carry no severity word:
	// one event is named once.
	for _, line := range []string{
		"nvidia-nvswitch3: SXid (PCI:0000:c1:00.0): 28006, Severity 0 Engine instance 46 Sub-engine instance 00",
		"nvidia-nvswitch3: SXid (PCI:0000:c1:00.0): 28006, Data {0x00140004, 0x00100000, 0x00000000}",
		"NVRM: Xid (PCI:0000:34:00): 45, Ch 00000010",
	} {
		if re.MatchString(line) {
			t.Errorf("%q matched; only the severity line of an SXid event names it", line)
		}
	}
}
