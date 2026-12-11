// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package main

import (
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
)

// Host platform conformance (#728): the CPU, firmware and kernel settings a
// fleet is supposed to share and a load test never notices. A node with SMT
// switched off, a powersave governor, an old microcode, a CPU stuck offline or
// a kernel that has already oopsed passes every kernel in this project and
// lands in the fleet as a slow outlier nobody can explain.
//
// THIS FILE HOLDS NO EXPECTATIONS. It reports what the host says, as numbers a
// profile threshold can gate ("cpuOnlineCount GreaterThanOrEqual 128",
// "smtActive Equal 1", "kernelTaintFaultBits Equal 0"). The value that is
// right for a platform belongs in the profile, which is where somebody decided
// it; a constant here would be a verdict about hardware this runner has never
// seen.
//
// Same rule as host.go: a value that could not be read is "n/a", never zero. A
// zero would certify a guess, and the default Required applicability turns n/a
// into a failed gate rather than a pass.

const (
	defaultProcfs = "/proc"
	notAvailable  = "n/a"
)

// kv is one metric in emission order.
type kv struct{ key, val string }

// reportPlatform is the only entry point main.go needs. It reads from sysfs
// (the mount the runner already requires), procfs (the container's own /proc,
// which on Linux shows the host's CPU, memory and kernel facts) and the
// firmware tables under sysfs, and prints one line per metric.
func reportPlatform(sysfs string, devices []device) {
	procfs := strings.TrimSpace(os.Getenv("FINGERPRINT_PROBE_PROCFS"))
	if procfs == "" {
		procfs = defaultProcfs
	}
	for _, m := range readPlatform(sysfs, procfs, devices) {
		metric(m.key, m.val)
	}
}

func readPlatform(sysfs, procfs string, devices []device) []kv {
	var out []kv
	num := func(k string, v int64, ok bool) {
		if ok {
			out = append(out, kv{k, strconv.FormatInt(v, 10)})
		} else {
			out = append(out, kv{k, notAvailable})
		}
	}
	// Evidence strings are omitted, not "n/a", when unknown: nothing gates on
	// them, and an "n/a" model name reads as a model called n/a.
	label := func(k, v string) {
		if v != "" {
			out = append(out, kv{k, v})
		}
	}

	cpuDir := filepath.Join(sysfs, "devices", "system", "cpu")

	// --- CPUs: online against present, sockets, SMT. ---
	present, presentOK := readCPUList(filepath.Join(cpuDir, "present"))
	online, onlineOK := readCPUList(filepath.Join(cpuDir, "online"))
	num("cpuOnlineCount", int64(len(online)), onlineOK)
	num("cpuOfflineCount", int64(len(present)-len(online)), onlineOK && presentOK && len(present) >= len(online))
	sockets, socketsOK := socketCount(cpuDir)
	num("cpuSocketCount", int64(sockets), socketsOK)
	smt, smtOK := readSmallInt(filepath.Join(cpuDir, "smt", "active"))
	num("smtActive", smt, smtOK && (smt == 0 || smt == 1))

	// --- /proc/cpuinfo: model, stepping, microcode. ---
	info := parseCPUInfo(filepath.Join(procfs, "cpuinfo"))
	label("cpuModel", strings.Join(info.models, ","))
	label("cpuStepping", strings.Join(info.steppings, ","))
	num("cpuMicrocodeMin", info.microMin, info.microOK)
	num("cpuMicrocodeDistinct", int64(info.microDistinct), info.microOK)
	if info.microOK {
		label("cpuMicrocode", strings.Join(info.microHex, ","))
	}

	// --- cpufreq: governor and boost. ---
	govs, govOK := cpuGovernors(cpuDir)
	var distinct []string
	perf := int64(0)
	seen := map[string]bool{}
	for _, g := range govs {
		if g == "performance" {
			perf++
		}
		if !seen[g] {
			seen[g] = true
			distinct = append(distinct, g)
		}
	}
	sort.Strings(distinct)
	num("cpuGovernorsDistinct", int64(len(distinct)), govOK)
	num("cpuPerformanceGovernorCount", perf, govOK)
	label("cpuGovernors", strings.Join(distinct, ","))
	boost, boostOK := boostEnabled(cpuDir)
	num("cpuBoostEnabled", boost, boostOK)

	// --- NUMA. ---
	nodes := numaInfo(sysfs)
	num("numaNodeCount", int64(nodes.count), nodes.countOK)
	num("numaNodeCpusMin", int64(nodes.cpusMin), nodes.cpusOK)
	unbound, unboundOK := acceleratorsWithoutNuma(sysfs, devices, nodes)
	num("acceleratorsNumaUnbound", int64(unbound), unboundOK)

	// --- Kernel taint. ---
	mask, maskOK := readSmallInt(filepath.Join(procfs, "sys", "kernel", "tainted"))
	num("kernelTaintMask", mask, maskOK)
	num("kernelTaintFaultBits", mask&taintFaultMask, maskOK)
	if maskOK {
		label("kernelTaintFlags", taintFlags(mask))
	}

	// --- Hugepages. ---
	hp := readHugepages(procfs)
	num("hugepagesTotal", hp.total, hp.totalOK)
	num("hugepagesFree", hp.free, hp.freeOK)
	if hp.totalOK && hp.sizeOK {
		out = append(out, kv{"hugepagesReservedGB", strconv.FormatFloat(float64(hp.total)*float64(hp.sizeKiB)*1024/1e9, 'f', 1, 64)})
	} else {
		out = append(out, kv{"hugepagesReservedGB", notAvailable})
	}
	if hp.sizeOK {
		out = append(out, kv{"hugepageSizeKiB", strconv.FormatInt(hp.sizeKiB, 10)})
	}
	label("transparentHugepages", thpMode(sysfs))

	out = append(out, clockMetrics()...)
	out = append(out, cmdlineMetrics(procfs)...)
	return append(out, readDIMMs(sysfs)...)
}

func readCPUList(path string) ([]int, bool) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, false
	}
	cpus, err := parseCPUList(strings.TrimSpace(string(b)))
	return cpus, err == nil
}

func readSmallInt(path string) (int64, bool) {
	b, err := os.ReadFile(path)
	if err != nil {
		return 0, false
	}
	v, err := strconv.ParseInt(strings.TrimSpace(string(b)), 10, 64)
	return v, err == nil
}

func readTrim(path string) string {
	b, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}

// socketCount counts distinct physical_package_id among the CPUs that publish
// one. Offline CPUs have no topology directory, so a socket whose CPUs are all
// offline is not counted, which cpuOnlineCount shows as well.
func socketCount(cpuDir string) (int, bool) {
	files, _ := filepath.Glob(filepath.Join(cpuDir, "cpu[0-9]*", "topology", "physical_package_id"))
	ids := map[int64]bool{}
	for _, f := range files {
		v, ok := readSmallInt(f)
		if !ok || v < 0 {
			return 0, false
		}
		ids[v] = true
	}
	return len(ids), len(ids) > 0
}

type cpuInfo struct {
	models, steppings, microHex []string
	microMin                    int64
	microDistinct               int
	microOK                     bool
}

// parseCPUInfo reads the per-processor "key : value" records. x86 carries
// "model name", "stepping" and "microcode"; arm64 carries neither a name nor a
// microcode line, so its identity is the implementer and part IDs and its
// microcode is unknown (n/a), which is true: firmware revision is not in /proc.
func parseCPUInfo(path string) cpuInfo {
	var ci cpuInfo
	b, err := os.ReadFile(path)
	if err != nil {
		return ci
	}
	models, steps, hex := map[string]bool{}, map[string]bool{}, map[string]bool{}
	var impl, part string
	var micro []int64
	for _, line := range strings.Split(string(b), "\n") {
		k, v, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		k, v = strings.TrimSpace(k), strings.TrimSpace(v)
		switch k {
		case "model name":
			models[v] = true
		case "stepping":
			steps[v] = true
		case "microcode":
			n, err := strconv.ParseUint(v, 0, 63)
			if err != nil {
				return cpuInfo{models: ci.models} // a garbled value is not a measurement
			}
			micro = append(micro, int64(n))
			hex[v] = true
		case "CPU implementer":
			impl = v
		case "CPU part":
			part = v
			if impl != "" {
				models["arm implementer "+impl+" part "+part] = true
			}
		}
	}
	ci.models, ci.steppings = sortedSet(models), sortedSet(steps)
	if len(micro) > 0 {
		ci.microOK, ci.microMin = true, micro[0]
		for _, m := range micro {
			if m < ci.microMin {
				ci.microMin = m
			}
		}
		ci.microHex = sortedSet(hex)
		ci.microDistinct = len(ci.microHex)
	}
	return ci
}

func sortedSet(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// cpuGovernors returns one governor per CPU that has cpufreq. A VM or a part
// with no cpufreq driver has none, and that is unknown rather than "no
// governor".
func cpuGovernors(cpuDir string) ([]string, bool) {
	files, _ := filepath.Glob(filepath.Join(cpuDir, "cpu[0-9]*", "cpufreq", "scaling_governor"))
	var out []string
	for _, f := range files {
		g := readTrim(f)
		if g == "" {
			return nil, false
		}
		out = append(out, g)
	}
	return out, len(out) > 0
}

// boostEnabled: the generic cpufreq knob (acpi-cpufreq, amd-pstate) says
// boost=1 for turbo on; intel_pstate says no_turbo=1 for turbo OFF.
func boostEnabled(cpuDir string) (int64, bool) {
	if v, ok := readSmallInt(filepath.Join(cpuDir, "cpufreq", "boost")); ok && (v == 0 || v == 1) {
		return v, true
	}
	if v, ok := readSmallInt(filepath.Join(cpuDir, "intel_pstate", "no_turbo")); ok && (v == 0 || v == 1) {
		return 1 - v, true
	}
	return 0, false
}

type numaTopology struct {
	count   int
	countOK bool
	cpusMin int
	cpusOK  bool
}

func numaInfo(sysfs string) numaTopology {
	var t numaTopology
	dirs, _ := filepath.Glob(filepath.Join(sysfs, "devices", "system", "node", "node[0-9]*"))
	if len(dirs) == 0 {
		return t
	}
	t.count, t.countOK = len(dirs), true
	t.cpusOK = true
	first := true
	for _, d := range dirs {
		raw, err := os.ReadFile(filepath.Join(d, "cpulist"))
		if err != nil {
			t.cpusOK = false
			break
		}
		s := strings.TrimSpace(string(raw))
		if s == "" {
			continue // a memory-only node (CXL, HBM) owns no CPUs
		}
		cpus, err := parseCPUList(s)
		if err != nil {
			t.cpusOK = false
			break
		}
		if first || len(cpus) < t.cpusMin {
			t.cpusMin, first = len(cpus), false
		}
	}
	if first {
		t.cpusOK = false
	}
	return t
}

// acceleratorsWithoutNuma counts accelerators the kernel has not placed on a
// NUMA node (numa_node -1) on a host that has more than one. Such a card's
// traffic crosses sockets unpredictably, which no throughput figure explains.
// On a single-node host there is nothing to bind to, so the answer is 0.
func acceleratorsWithoutNuma(sysfs string, devices []device, t numaTopology) (int, bool) {
	if !t.countOK {
		return 0, false
	}
	if t.count <= 1 {
		return 0, true
	}
	n := 0
	for _, d := range devices {
		v, ok := readSmallInt(filepath.Join(sysfs, "bus", "pci", "devices", d.PCIAddress, "numa_node"))
		if !ok {
			return 0, false
		}
		if v < 0 {
			n++
		}
	}
	return n, true
}

// Linux taint bits, in bit order (Documentation/admin-guide/tainted-kernels).
const taintLetters = "PFSRMBUDAWCIOELKXTN"

// taintFaultMask selects the bits that mean the machine misbehaved: machine
// check (4), bad page (5), kernel died/oops (7) and soft lockup (14). The
// others describe how the kernel was built or loaded (proprietary or
// out-of-tree modules, unsigned modules, a firmware workaround), which a GPU
// host has by design. Gate kernelTaintFaultBits Equal 0 for "no hardware
// misbehaviour since boot", and kernelTaintMask for an exact fleet value.
const taintFaultMask = 1<<4 | 1<<5 | 1<<7 | 1<<14

func taintFlags(mask int64) string {
	var s []byte
	for i := 0; i < len(taintLetters); i++ {
		if mask&(1<<i) != 0 {
			s = append(s, taintLetters[i])
		}
	}
	if len(s) == 0 {
		return "none"
	}
	return string(s)
}

type hugepages struct {
	total, free, sizeKiB    int64
	totalOK, freeOK, sizeOK bool
}

func readHugepages(procfs string) hugepages {
	var h hugepages
	b, err := os.ReadFile(filepath.Join(procfs, "meminfo"))
	if err != nil {
		return h
	}
	for _, line := range strings.Split(string(b), "\n") {
		f := strings.Fields(line)
		if len(f) < 2 {
			continue
		}
		v, err := strconv.ParseInt(f[1], 10, 64)
		if err != nil {
			continue
		}
		switch f[0] {
		case "HugePages_Total:":
			h.total, h.totalOK = v, true
		case "HugePages_Free:":
			h.free, h.freeOK = v, true
		case "Hugepagesize:":
			if len(f) == 3 && f[2] == "kB" {
				h.sizeKiB, h.sizeOK = v, true
			}
		}
	}
	return h
}

// thpMode extracts the selected word from "always [madvise] never".
func thpMode(sysfs string) string {
	s := readTrim(filepath.Join(sysfs, "kernel", "mm", "transparent_hugepage", "enabled"))
	if i := strings.Index(s, "["); i >= 0 {
		if j := strings.Index(s[i:], "]"); j > 0 {
			return s[i+1 : i+j]
		}
	}
	return ""
}
