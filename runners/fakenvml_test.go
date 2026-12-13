// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package runners

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strings"
	"testing"
)

// A FAKE libnvidia-ml FOR THE C++ HOST CODE (#629, #771).
//
// The simulated devices of #771 (internal/simdevice) stop at the container
// boundary: they synthesise what a device runner would print, and say so — "a
// fake NVML shared library for the C++ host harnesses" is outside them. So no
// C++ runner's NVML reads had ever run against a driver that answers through
// the real ABI: nvml_dynamic.h's dlopen of libnvidia-ml.so.1, its versioned
// dlsym fallbacks, its required-symbol refusal, and mem_health.h's Nvml and
// Window on top of them were reached only through hand-filled function
// pointers.
//
// This test builds a stand-in libnvidia-ml.so.1 (fakeNVMLSource, below) and a
// small host program around mem_health.h (memHealthHarnessSource), compiles the
// program against EVERY copy of mem_health.h a runner builds with, and runs it
// with the stand-in first on the loader path. The program does what the
// runners do — open NVML with memhealth::Nvml, open a Window on the devices'
// PCI addresses, close it, print the summary, fail on failReason — so its
// stdout is the memory-health block those runners print.
//
// What it proves, per copy:
//
//   - counter unreadable: an ECC, row-remap or PCIe-link read that the driver
//     answers with an error (NVML_ERROR_UNKNOWN, or GPU_IS_LOST from a device
//     that fell off mid-run) OMITS the key. It is never printed as 0 and never
//     as n/a, and an unread counter is not a Fail either.
//   - telemetry source missing: no libnvidia-ml at all, a driver that refuses
//     nvmlInit, or a library without a required entry point leaves NVML
//     unusable, and every NVML key is omitted rather than zeroed.
//   - n/a only when positively established: only a part that answers
//     NOT_SUPPORTED for its ECC mode prints n/a for the ECC keys.
//   - the controls: a readable driver prints every key with a number, and an
//     uncorrected count that rises across the window fails the run — so the
//     omissions above are not the harness failing to load the stand-in.
//
// What it does NOT reach: a runner's own "no device" decision. That is
// cudaGetDeviceCount or hipGetDeviceCount inside code only nvcc or hipcc can
// build, and no host-only header makes it. It stays a gap in the matrix.

const fakeNVMLTest = "fakenvml_test.go:TestMemHealthAgainstAFakeLibnvidiaML"

// memHealthKeys are every NVML-backed key mem_health.h can print. Each must
// stay a string literal in the header (checked below), or an "absent"
// assertion on it would pass forever after a rename.
var memHealthKeys = []string{
	"ecc_errors", "ecc_corrected", "ecc_uncorrected",
	"ecc_corrected_dram", "ecc_uncorrected_dram", "ecc_corrected_sram", "ecc_uncorrected_sram",
	"ecc_corrected_lifetime", "ecc_uncorrected_lifetime",
	"remapped_rows", "remapped_rows_pending", "remapped_rows_failure",
	"pcie_link_gen_deficit", "pcie_link_width_deficit",
}

var eccKeys = []string{
	"ecc_errors", "ecc_corrected", "ecc_uncorrected",
	"ecc_corrected_dram", "ecc_uncorrected_dram", "ecc_corrected_sram", "ecc_uncorrected_sram",
	"ecc_corrected_lifetime", "ecc_uncorrected_lifetime",
	"remapped_rows", "remapped_rows_pending", "remapped_rows_failure",
}

var linkKeys = []string{"pcie_link_gen_deficit", "pcie_link_width_deficit"}

const (
	busA = "0000:18:00.0"
	busB = "0000:28:00.0"
)

type fakeNVMLCase struct {
	name string
	// buses are the PCI addresses the runtime showed (the harness's argv);
	// env drives the stand-in driver (see fakeNVMLSource).
	buses []string
	env   map[string]string
	// noLibrary leaves libnvidia-ml.so.1 off the loader path entirely;
	// noClocks loads a build that lacks a required entry point.
	noLibrary, noClocks bool

	wantNVML   bool   // memhealth::Nvml opened and initialised
	wantWhy    string // when it did not, a substring of why()
	wantExit   int
	wantNumber []string // keys printed with a decimal value
	wantNA     []string // keys printed as n/a
	wantAbsent []string // keys not printed at all
}

func fakeNVMLCases() []fakeNVMLCase {
	return []fakeNVMLCase{
		{
			name:  "control: a readable driver prints every key",
			buses: []string{busA, busB}, env: map[string]string{"FAKE_NVML_BUSES": busA + "," + busB},
			wantNVML: true, wantNumber: memHealthKeys,
		},
		{
			name:     "control: an uncorrected error during the window fails the run",
			buses:    []string{busA},
			env:      map[string]string{"FAKE_NVML_BUSES": busA, "FAKE_NVML_UNCORRECTED_STEP": "1"},
			wantNVML: true, wantExit: 1, wantNumber: []string{"ecc_uncorrected", "ecc_errors"},
		},
		{
			name:  "n/a: a part with no ECC subsystem",
			buses: []string{busA}, env: map[string]string{"FAKE_NVML_BUSES": busA, "FAKE_NVML_ECC": "absent"},
			wantNVML: true, wantNA: eccKeys, wantNumber: linkKeys,
		},
		{
			name:     "counter unreadable: the driver answers every read with an error",
			buses:    []string{busA, busB},
			env:      map[string]string{"FAKE_NVML_BUSES": busA + "," + busB, "FAKE_NVML_COUNTERS": "unknown"},
			wantNVML: true, wantAbsent: memHealthKeys,
		},
		{
			name:  "counter unreadable: one of two devices answers with an error",
			buses: []string{busA, busB},
			env: map[string]string{"FAKE_NVML_BUSES": busA + "," + busB, "FAKE_NVML_COUNTERS": "unknown",
				"FAKE_NVML_BAD_BUS": busB},
			wantNVML: true, wantAbsent: memHealthKeys,
		},
		{
			name:     "counter unreadable: the device fell off the bus",
			buses:    []string{busA},
			env:      map[string]string{"FAKE_NVML_BUSES": busA, "FAKE_NVML_COUNTERS": "lost"},
			wantNVML: true, wantAbsent: memHealthKeys,
		},
		{
			name:  "counter unreadable: the ECC mode cannot be read",
			buses: []string{busA}, env: map[string]string{"FAKE_NVML_BUSES": busA, "FAKE_NVML_ECC": "unknown"},
			wantNVML: true, wantAbsent: eccKeys, wantNumber: linkKeys,
		},
		{
			name:  "counter unreadable: ECC switched off is not n/a",
			buses: []string{busA}, env: map[string]string{"FAKE_NVML_BUSES": busA, "FAKE_NVML_ECC": "disabled"},
			wantNVML: true, wantAbsent: eccKeys, wantNumber: linkKeys,
		},
		{
			name:  "counter unreadable: the driver knows no device at the runtime's address",
			buses: []string{busA}, env: map[string]string{"FAKE_NVML_BUSES": busB},
			wantNVML: true, wantAbsent: memHealthKeys,
		},
		{
			name:  "telemetry source missing: no libnvidia-ml on the node",
			buses: []string{busA}, noLibrary: true,
			wantWhy: "could not load libnvidia-ml.so.1", wantAbsent: memHealthKeys,
		},
		{
			name:    "telemetry source missing: the driver is not loaded",
			buses:   []string{busA},
			env:     map[string]string{"FAKE_NVML_BUSES": busA, "FAKE_NVML_INIT": "driver-not-loaded"},
			wantWhy: "nvmlInit", wantAbsent: memHealthKeys,
		},
		{
			name:  "telemetry source missing: a library without a required entry point",
			buses: []string{busA}, noClocks: true, env: map[string]string{"FAKE_NVML_BUSES": busA},
			wantWhy: "lacks required symbol", wantAbsent: memHealthKeys,
		},
	}
}

// fakeNVMLDelegators are the matrix rows that delegate to this test, and for
// which case. Each runner's sources must include mem_health.h, or the
// delegation proves nothing about it (TestFakeNVMLDelegationsAreHonest).
var fakeNVMLDelegators = map[caseID][]string{
	caseCounterUnreadable: {"clockprobe", "compute-smoke", "compute-smoke-sm10x", "gemm-sweep", "memory-bw", "vram-pattern"},
	// clockprobe and gemm-sweep open NVML themselves for their own
	// measurement, so whether they run without it is decided in their .cu,
	// not here. These four reach NVML only through memhealth::Nvml.
	caseTelemetryMissing: {"compute-smoke", "compute-smoke-sm10x", "memory-bw", "vram-pattern"},
}

func init() {
	for id, dirs := range fakeNVMLDelegators {
		for _, dir := range dirs {
			closeGap(dir, id, fakeNVMLTest)
		}
	}
}

// closeGap delegates a case that a cxxRow had left as a gap.
func closeGap(dir string, id caseID, refs ...string) {
	row := conformanceMatrix[dir]
	delete(row.gaps, id)
	conformanceMatrix[dir] = row
	addDelegated(dir, id, refs...)
}

func TestMemHealthAgainstAFakeLibnvidiaML(t *testing.T) {
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		t.Skipf("the stand-in is loaded with dlopen through LD_LIBRARY_PATH or DYLD_LIBRARY_PATH; not on %s", runtime.GOOS)
	}
	copies := memHealthCopies(t)
	cxx := compiler(t)
	work := t.TempDir()

	src := filepath.Join(work, "fake_nvml.cc")
	writeFile(t, src, fakeNVMLSource)
	lib := filepath.Join(work, "lib")
	libNoClocks := filepath.Join(work, "lib-noclocks")
	empty := filepath.Join(work, "lib-empty")
	buildCxx(t, cxx, nil, filepath.Join(lib, "libnvidia-ml.so.1"), "-shared", "-fPIC", src)
	buildCxx(t, cxx, nil, filepath.Join(libNoClocks, "libnvidia-ml.so.1"), "-shared", "-fPIC", "-DFAKE_NVML_WITHOUT_CLOCKS", src)
	if err := os.MkdirAll(empty, 0o755); err != nil {
		t.Fatal(err)
	}
	harness := filepath.Join(work, "mem_health_harness.cc")
	writeFile(t, harness, memHealthHarnessSource)
	kmsg := filepath.Join(work, "kmsg")
	writeFile(t, kmsg, "")

	for _, dir := range copies {
		t.Run(dir, func(t *testing.T) {
			src, err := os.ReadFile(filepath.Join(dir, "mem_health.h"))
			if err != nil {
				t.Fatal(err)
			}
			for _, k := range memHealthKeys {
				if !bytes.Contains(src, []byte(`"`+k+`"`)) {
					t.Fatalf("%s/mem_health.h no longer prints %q; rename it here, or every absence below is vacuous", dir, k)
				}
			}
			bin := filepath.Join(t.TempDir(), "harness")
			var link []string
			if runtime.GOOS == "linux" {
				link = []string{"-ldl"}
			}
			buildCxx(t, cxx, link, bin, "-std=c++17", "-O1", "-Wall", "-Wextra", "-I", dir, harness)

			for _, c := range fakeNVMLCases() {
				t.Run(c.name, func(t *testing.T) {
					libDir := lib
					switch {
					case c.noLibrary:
						libDir = empty
					case c.noClocks:
						libDir = libNoClocks
					}
					cmd := exec.Command(bin, c.buses...)
					cmd.Env = []string{
						"LD_LIBRARY_PATH=" + libDir, "DYLD_LIBRARY_PATH=" + libDir,
						"BURNIN_KMSG_PATH=" + kmsg, "PATH=/usr/bin:/bin",
					}
					for k, v := range c.env {
						cmd.Env = append(cmd.Env, k+"="+v)
					}
					var stdout, stderr bytes.Buffer
					cmd.Stdout, cmd.Stderr = &stdout, &stderr
					err := cmd.Run()
					code := 0
					if ee, ok := err.(*exec.ExitError); ok {
						code = ee.ExitCode()
					} else if err != nil {
						t.Fatal(err)
					}
					out, diag := stdout.String(), stderr.String()
					if c.noLibrary && strings.Contains(diag, "nvml=open") {
						t.Skip("this host has a real libnvidia-ml.so.1 on the default loader path, so absence cannot be staged")
					}
					c.judge(t, out, diag, code)
				})
			}
		})
	}
}

func (c fakeNVMLCase) judge(t *testing.T, out, diag string, code int) {
	t.Helper()
	defer func() {
		if t.Failed() {
			t.Logf("stdout:\n%s\nstderr:\n%s", out, diag)
		}
	}()
	if code != c.wantExit {
		t.Errorf("exit %d, want %d", code, c.wantExit)
	}
	if c.wantNVML != strings.Contains(diag, "nvml=open") {
		t.Errorf("NVML opened = %v, want %v", !c.wantNVML, c.wantNVML)
	}
	if c.wantWhy != "" && !strings.Contains(diag, c.wantWhy) {
		t.Errorf("why NVML is unusable should mention %q", c.wantWhy)
	}
	keys := map[string]string{}
	for _, line := range strings.Split(out, "\n") {
		if k, v, ok := strings.Cut(line, "="); ok && !strings.HasPrefix(line, "#") {
			if _, dup := keys[k]; dup {
				t.Errorf("%s printed twice", k)
			}
			keys[k] = v
		}
	}
	number := regexp.MustCompile(`^[0-9]+$`)
	for _, k := range c.wantNumber {
		if v, ok := keys[k]; !ok || !number.MatchString(v) {
			t.Errorf("%s = %q (printed %v), want a measured number", k, v, ok)
		}
	}
	for _, k := range c.wantNA {
		if v := keys[k]; v != "n/a" {
			t.Errorf("%s = %q, want n/a: the part positively has no such counter", k, v)
		}
	}
	for _, k := range c.wantAbsent {
		if v, ok := keys[k]; ok {
			t.Errorf("%s=%s printed; a counter nobody could read must be omitted, never 0 or n/a", k, v)
		}
	}
	if c.wantExit == 0 && strings.Contains(diag, "FAIL:") {
		t.Errorf("an unread counter is not a finding against the node")
	}
	if c.wantExit == 1 && !strings.Contains(diag, "FAIL: 1 uncorrected ECC") {
		t.Errorf("the Fail should carry ecc_gate.h's reason")
	}
}

// memHealthCopies lists every directory holding a mem_health.h a runner builds
// with: each runner's own copy today, or the one shared copy under common/
// once the headers move there. Each is compiled and run separately, so a copy
// that drifted is tested as itself.
func memHealthCopies(t *testing.T) []string {
	t.Helper()
	paths, err := filepath.Glob(filepath.Join("*", "mem_health.h"))
	if err != nil {
		t.Fatal(err)
	}
	var dirs []string
	for _, p := range paths {
		dirs = append(dirs, filepath.Dir(p))
	}
	sort.Strings(dirs)
	if len(dirs) == 0 {
		t.Fatal("no runners/*/mem_health.h found; if the header moved, point memHealthCopies at it")
	}
	return dirs
}

// TestFakeNVMLDelegationsAreHonest holds every row that delegates to the fake
// NVML test to a runner that really builds mem_health.h, from a copy the test
// compiled.
func TestFakeNVMLDelegationsAreHonest(t *testing.T) {
	copies := map[string]bool{}
	for _, d := range memHealthCopies(t) {
		copies[d] = true
	}
	include := regexp.MustCompile(`(?m)^\s*#\s*include\s+"mem_health\.h"`)
	for id, dirs := range fakeNVMLDelegators {
		for _, dir := range dirs {
			if !contains(conformanceMatrix[dir].delegated[id], fakeNVMLTest) {
				t.Errorf("runners/%s %q does not delegate to %s", dir, id, fakeNVMLTest)
			}
			if !copies[dir] && !copies["common"] {
				t.Errorf("runners/%s delegates %q to the fake NVML test, which compiled no mem_health.h it builds with", dir, id)
			}
			found := false
			for _, glob := range []string{"*.cu", "*.cc", "*.cuh"} {
				paths, err := filepath.Glob(filepath.Join(dir, glob))
				if err != nil {
					t.Fatal(err)
				}
				for _, p := range paths {
					if strings.HasSuffix(p, "_test.cc") {
						continue
					}
					b, err := os.ReadFile(p)
					if err != nil {
						t.Fatal(err)
					}
					if include.Match(b) {
						found = true
					}
				}
			}
			if !found {
				t.Errorf("runners/%s delegates %q to the fake NVML test, but none of its sources includes mem_health.h", dir, id)
			}
		}
	}
}

func writeFile(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

func buildCxx(t *testing.T, cxx string, link []string, out string, args ...string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(out), 0o755); err != nil {
		t.Fatal(err)
	}
	argv := append(append([]string{}, args...), "-o", out)
	argv = append(argv, link...)
	if b, err := exec.Command(cxx, argv...).CombinedOutput(); err != nil {
		t.Fatalf("%s %s: %v\n%s", cxx, strings.Join(argv, " "), err, b)
	}
}

// fakeNVMLSource is the stand-in libnvidia-ml.so.1. It exports, under NVML's
// own symbol names and ABI shapes, every entry point nvml_dynamic.h and
// mem_health.h resolve. Behaviour comes from the environment, read at call
// time:
//
//	FAKE_NVML_INIT              ok (default) | driver-not-loaded
//	FAKE_NVML_BUSES             comma-separated PCI addresses the driver knows
//	FAKE_NVML_ECC               enabled (default) | disabled | absent | unknown
//	FAKE_NVML_ECC_BUS           limit FAKE_NVML_ECC to this one device; the others answer enabled
//	FAKE_NVML_COUNTERS          ok (default) | unknown | lost
//	FAKE_NVML_BAD_BUS           limit FAKE_NVML_COUNTERS to this one device
//	FAKE_NVML_UNCORRECTED_STEP  added to a device's volatile uncorrected count on every read
//	FAKE_NVML_TELEMETRY         ok (default) | unknown | lost: temperature, power and utilization
//	FAKE_NVML_THROTTLE          none (default) | hw-slowdown | unknown: the clock-event reasons
//	FAKE_NVML_MIG               disabled (default) | enabled
//	FAKE_NVML_XID_KMSG          a file to append FAKE_NVML_XID_LINE to, once, as a kernel-log
//	                            record, on the FAKE_NVML_XID_AFTER'th SM-clock read (default 1)
//
// The telemetry the soak family and hpl-mxp sample (soakharness_test.go,
// hplmxpwatch_test.go) is answered with fixed stand-in values. They are not
// measurements: every case that reads them injects a fault and must end in
// Fail or Error, never Pass.
//
// Built with -DFAKE_NVML_WITHOUT_CLOCKS it lacks nvmlDeviceGetClockInfo, a
// required entry point. Return codes are NVML's published values.
const fakeNVMLSource = `// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.
#include <cstdio>
#include <cstdlib>
#include <cstring>
#include <strings.h>

namespace {
typedef int Return;
const Return kSuccess = 0, kErrInvalid = 2, kErrNotSupported = 3, kErrNotFound = 6,
             kErrDriverNotLoaded = 9, kErrGpuLost = 15, kErrUnknown = 999;
const int kMaxDevices = 8;

struct Gpu {
  char bus[32];
  unsigned long long uncorrectedReads;
};
Gpu gpus[kMaxDevices];
int ngpus = -1;

const char *env(const char *k, const char *def) {
  const char *v = std::getenv(k);
  return v != nullptr && *v != '\0' ? v : def;
}
bool is(const char *k, const char *def, const char *want) { return std::strcmp(env(k, def), want) == 0; }

void load() {
  if (ngpus >= 0) return;
  ngpus = 0;
  const char *list = env("FAKE_NVML_BUSES", "");
  while (*list != '\0' && ngpus < kMaxDevices) {
    const char *end = std::strchr(list, ',');
    size_t n = end != nullptr ? static_cast<size_t>(end - list) : std::strlen(list);
    if (n >= sizeof(gpus[0].bus)) n = sizeof(gpus[0].bus) - 1;
    std::memcpy(gpus[ngpus].bus, list, n);
    gpus[ngpus].bus[n] = '\0';
    gpus[ngpus].uncorrectedReads = 0;
    ngpus++;
    list = end != nullptr ? end + 1 : list + n;
  }
}

Gpu *gpu(void *d) { return static_cast<Gpu *>(d); }

// counterRc is what a counter read on d returns before any value is written.
Return counterRc(void *d) {
  const char *bad = env("FAKE_NVML_BAD_BUS", "");
  if (*bad != '\0' && strcasecmp(bad, gpu(d)->bus) != 0) return kSuccess;
  if (is("FAKE_NVML_COUNTERS", "ok", "unknown")) return kErrUnknown;
  if (is("FAKE_NVML_COUNTERS", "ok", "lost")) return kErrGpuLost;
  return kSuccess;
}

// telemetryRc is what a temperature, power or utilization read returns.
Return telemetryRc() {
  if (is("FAKE_NVML_TELEMETRY", "ok", "unknown")) return kErrUnknown;
  if (is("FAKE_NVML_TELEMETRY", "ok", "lost")) return kErrGpuLost;
  return kSuccess;
}

// xidAfterClockReads appends one kernel-log record, once, when the SM clock
// has been read FAKE_NVML_XID_AFTER times: a fault the driver logs while the
// load runs, as the kernel's /dev/kmsg would carry it.
void xidAfterClockReads() {
  static long reads = 0;
  static bool written = false;
  const char *path = env("FAKE_NVML_XID_KMSG", "");
  if (written || *path == '\0') return;
  if (++reads < std::strtol(env("FAKE_NVML_XID_AFTER", "1"), nullptr, 10)) return;
  written = true;
  if (FILE *f = std::fopen(path, "a")) {
    std::fprintf(f, "3,%ld,%ld,-;%s\n", reads, reads * 1000, env("FAKE_NVML_XID_LINE", ""));
    std::fclose(f);
  }
}
} // namespace

extern "C" {
Return nvmlInit_v2() { return is("FAKE_NVML_INIT", "ok", "driver-not-loaded") ? kErrDriverNotLoaded : kSuccess; }
Return nvmlShutdown() { return kSuccess; }
const char *nvmlErrorString(Return r) {
  switch (r) {
    case kSuccess: return "Success";
    case kErrNotSupported: return "Not Supported";
    case kErrNotFound: return "Not Found";
    case kErrDriverNotLoaded: return "Driver Not Loaded";
    case kErrGpuLost: return "GPU is lost";
    default: return "Unknown Error";
  }
}
Return nvmlDeviceGetCount_v2(unsigned *n) {
  load();
  *n = static_cast<unsigned>(ngpus);
  return kSuccess;
}
Return nvmlDeviceGetHandleByIndex_v2(unsigned i, void **out) {
  load();
  if (static_cast<int>(i) >= ngpus) return kErrInvalid;
  *out = &gpus[i];
  return kSuccess;
}
Return nvmlDeviceGetHandleByPciBusId_v2(const char *bus, void **out) {
  load();
  for (int i = 0; i < ngpus; i++) {
    if (strcasecmp(bus, gpus[i].bus) == 0) {
      *out = &gpus[i];
      return kSuccess;
    }
  }
  return kErrNotFound;
}
#ifndef FAKE_NVML_WITHOUT_CLOCKS
Return nvmlDeviceGetClockInfo(void *, int type, unsigned *mhz) {
  if (type == 1) xidAfterClockReads(); // NVML_CLOCK_SM
  *mhz = 1500;
  return kSuccess;
}
#endif
Return nvmlSystemGetDriverVersion(char *out, unsigned n) {
  std::snprintf(out, n, "%s", "580.82.09");
  return kSuccess;
}
Return nvmlDeviceGetTemperature(void *, int, unsigned *c) {
  if (Return r = telemetryRc()) return r;
  *c = 70;
  return kSuccess;
}
Return nvmlDeviceGetPowerUsage(void *, unsigned *mw) {
  if (Return r = telemetryRc()) return r;
  *mw = 250000;
  return kSuccess;
}
struct Utilization {
  unsigned gpu, memory;
};
Return nvmlDeviceGetUtilizationRates(void *, Utilization *u) {
  if (Return r = telemetryRc()) return r;
  u->gpu = 100;
  u->memory = 60;
  return kSuccess;
}
Return nvmlDeviceGetMigMode(void *, unsigned *current, unsigned *pending) {
  *current = *pending = is("FAKE_NVML_MIG", "disabled", "enabled") ? 1 : 0;
  return kSuccess;
}
Return nvmlDeviceGetCurrentClocksThrottleReasons(void *, unsigned long long *mask) {
  if (is("FAKE_NVML_THROTTLE", "none", "unknown")) return kErrUnknown;
  *mask = is("FAKE_NVML_THROTTLE", "none", "hw-slowdown") ? 0x8ULL : 0ULL; // nvmlClocksEventReasonHwSlowdown
  return kSuccess;
}
Return nvmlDeviceGetMaxClockInfo(void *, int, unsigned *mhz) {
  *mhz = 2000;
  return kSuccess;
}
Return nvmlDeviceGetEccMode(void *d, unsigned *current, unsigned *pending) {
  const char *only = env("FAKE_NVML_ECC_BUS", "");
  const char *mode = *only == '\0' || strcasecmp(only, gpu(d)->bus) == 0 ? env("FAKE_NVML_ECC", "enabled") : "enabled";
  if (std::strcmp(mode, "absent") == 0) return kErrNotSupported;
  if (std::strcmp(mode, "unknown") == 0) return kErrUnknown;
  *current = *pending = std::strcmp(mode, "disabled") == 0 ? 0 : 1;
  return kSuccess;
}
Return nvmlDeviceGetTotalEccErrors(void *d, int type, int counter, unsigned long long *n) {
  if (Return r = counterRc(d)) return r;
  *n = 0;
  if (type == 1 && counter == 0) *n = gpu(d)->uncorrectedReads++ * std::strtoull(env("FAKE_NVML_UNCORRECTED_STEP", "0"), nullptr, 10);
  return kSuccess;
}
Return nvmlDeviceGetMemoryErrorCounter(void *d, int, int, int, unsigned long long *n) {
  if (Return r = counterRc(d)) return r;
  *n = 0;
  return kSuccess;
}
Return nvmlDeviceGetRemappedRows(void *d, unsigned *c, unsigned *u, unsigned *p, unsigned *f) {
  if (Return r = counterRc(d)) return r;
  *c = *u = *p = *f = 0;
  return kSuccess;
}
Return nvmlDeviceGetCurrPcieLinkGeneration(void *d, unsigned *v) {
  if (Return r = counterRc(d)) return r;
  *v = 5;
  return kSuccess;
}
Return nvmlDeviceGetMaxPcieLinkGeneration(void *d, unsigned *v) {
  if (Return r = counterRc(d)) return r;
  *v = 5;
  return kSuccess;
}
Return nvmlDeviceGetCurrPcieLinkWidth(void *d, unsigned *v) {
  if (Return r = counterRc(d)) return r;
  *v = 16;
  return kSuccess;
}
Return nvmlDeviceGetMaxPcieLinkWidth(void *d, unsigned *v) {
  if (Return r = counterRc(d)) return r;
  *v = 16;
  return kSuccess;
}
}
`

// memHealthHarnessSource is the runners' memory-health sequence with the load
// taken out: open NVML, open the window on the devices the runtime showed
// (argv), close it, print the block, and fail on its reason (exit 1, as the
// runners do). Whether NVML opened goes to stderr, as the runners log it.
const memHealthHarnessSource = `// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.
#include <cstdio>
#include <string>
#include <vector>

#include "mem_health.h"

namespace memhealth = burnin::memhealth;

int main(int argc, char **argv) {
  std::vector<std::string> buses(argv + 1, argv + argc);
  memhealth::Nvml nvml;
  if (nvml.get() != nullptr) {
    std::fprintf(stderr, "nvml=open\n");
  } else {
    std::fprintf(stderr, "nvml=unavailable: %s\n", nvml.why().c_str());
  }
  memhealth::Window health(nvml.get(), buses);
  health.end();
  const memhealth::Summary s = health.summarize();
  memhealth::print(stdout, s);
  const std::string why = memhealth::failReason(s);
  if (!why.empty()) {
    std::fprintf(stderr, "FAIL: %s\n", why.c_str());
    return 1;
  }
  return 0;
}
`
