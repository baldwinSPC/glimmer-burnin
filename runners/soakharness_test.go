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
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/baldwinSPC/glimmer-burnin/pkg/contract"
	"github.com/baldwinSPC/glimmer-burnin/pkg/runner"
	"github.com/baldwinSPC/glimmer-burnin/pkg/verdict"
)

// THE CUDA SOAK FAMILY AGAINST A FAKE DRIVER, WITH ITS KERNELS STUBBED (#629, #771).
//
// thermal-soak, gpu-burn and power-swing read NVML from soak_core.cuh: the SM
// clock, temperature, power, utilization and clock-event reasons every sample,
// the volatile ECC counters at both ends of the window, and the kernel log for
// Xids. That code is host code, but it sits in one nvcc translation unit with
// the load's kernels, so no fault in it had ever been driven: what the soak
// does when the driver answers a read with an error, or reports an uncorrected
// ECC error or a protective throttle mid-window, was known only from reading
// it.
//
// This test builds each runner's REAL sources — its own .cu and every shared
// header, unedited but for two mechanical rewrites — as an ordinary host
// program, and runs it against the stand-in libnvidia-ml.so.1 of
// fakenvml_test.go. The rewrites are the two things no host compiler parses:
//
//   - a kernel launch, `kernel<<<grid, block, shm, stream>>>(args)`, becomes a
//     call that evaluates its arguments and runs nothing (stubbedLaunch);
//   - inline PTX, `asm volatile(...)`, becomes nothing.
//
// cuda_runtime.h is replaced by cudaShimSource: one device per PCI address in
// FAKE_NVML_BUSES, host memory for device memory, a stream that is always
// done, events that read the host clock. Everything between the kernels — the
// plan, setupDevice's ECC classification, the sampler, the fold, the output,
// and each kind's own verdict in its main() — is the code the image ships.
//
// THE KERNELS DO NOTHING, so nothing this harness prints about the load
// (iterations, miscompares, throughput) was measured, and no case may PASS: a
// Pass here would be a verdict about a device that never ran. Every case
// injects a fault, and where the fault under test is one a kind deliberately
// does not judge (an unreadable counter is omitted, not failed; gpu-burn and
// power-swing do not fail on a throttle), a fatal Xid on the device under test
// is injected beside it so the run settles Fail. TestSoakRunnersAgainstAFakeDriver
// fails any case whose verdict is Pass.
//
// What each case proves, for each runner:
//
//   - telemetry source missing: no libnvidia-ml, or a driver that refuses
//     nvmlInit, with a device visible, is an Error and no measurand is printed;
//   - counter unreadable: an ECC counter, the ECC mode, temperature, power,
//     utilization or the clock-event reasons that the driver answers with an
//     error is OMITTED — never 0, never n/a — and a gate on it fails closed
//     through pkg/verdict;
//   - kernel fault mid-window: an uncorrected ECC count that rises across the
//     window fails the run (each kind's own ecc rule); a fatal Xid naming the
//     device under test fails it; a protective throttle fails thermal-soak and
//     is reported as a non-zero count by the two kinds that leave it to a gate.

const soakHarnessTest = "soakharness_test.go:TestSoakRunnersAgainstAFakeDriver"

// caseEveryDeviceMIG is the soak family's one Skip a host with a device can
// reach: MIG enabled on every allocated device. It is not a required case; it
// is executed so the Skip's marker and its empty metric set are judged.
const caseEveryDeviceMIG caseID = "every device MIG-enabled"

// soakRunner is one CUDA soak image as the harness builds it.
type soakRunner struct {
	dir, main, kind, marker string
	// Printed keys, in the runner's own spelling (its soak::Keys).
	temp, power, throttle, tflops string
	// failsOnThrottle mirrors the kind's main(): only thermal-soak fails
	// itself on a protective throttle.
	failsOnThrottle bool
	env             map[string]string
}

var soakRunners = []soakRunner{
	{dir: "thermal-soak", main: "thermal_soak.cu", kind: "thermal-soak", marker: "THERMAL_SOAK",
		temp: "peak_temp_c", power: "peak_power_w", throttle: "throttle_count", tflops: "sustained_throughput_tflops",
		failsOnThrottle: true},
	{dir: "gpu-burn", main: "gpu_burn.cu", kind: "gpu-burn", marker: "GPU_BURN",
		temp: "gpu_temp_c", power: "power_draw_w", throttle: "throttle_events", tflops: "tflops"},
	{dir: "power-swing", main: "power_swing.cu", kind: "power-swing", marker: "POWER_SWING",
		temp: "peak_temp_c", power: "peak_power_w", throttle: "throttle_count", tflops: "sustained_throughput_tflops",
		// Two full 1s+1s cycles fit the soak's 15s floor.
		env: map[string]string{"BURNIN_POWER_SWING_ON_SECONDS": "1", "BURNIN_POWER_SWING_OFF_SECONDS": "1",
			"BURNIN_POWER_SWING_RAMP_WINDOW_S": "1"}},
}

var eccPrinted = []string{"ecc_errors", "ecc_corrected", "ecc_uncorrected"}

// The device under test, and the kernel-log record that says it is gone: Xid
// 79 is fatal in kmsg/kernsig_table.h.
const (
	soakBus      = "0000:18:00.0"
	fatalXidLine = "NVRM: Xid (PCI:0000:18:00): 79, pid=1, GPU has fallen off the bus."
)

type soakCase struct {
	id   caseID
	name string
	env  map[string]string
	// noLibrary leaves libnvidia-ml.so.1 off the loader path.
	noLibrary bool
	// fatalXid appends fatalXidLine to the kernel log once the load runs.
	fatalXid bool

	want   runner.Verdict
	marker string // a regexp a stdout line must match
	// absent are keys left unread: omitted, and a gate on each fails closed.
	absent func(r soakRunner) []string
	// positive are keys that must be printed with a value above zero.
	positive func(r soakRunner) []string
	// unsupported must appear in nvml_unsupported=.
	unsupported string
}

func soakCases(r soakRunner) []soakCase {
	measurands := func(r soakRunner) []string {
		return append([]string{r.temp, r.power, r.throttle, r.tflops, "sustained_clock_pct", "miscompares",
			"errors", "nonfinite_count"}, eccPrinted...)
	}
	ecc := func(soakRunner) []string { return eccPrinted }
	cases := []soakCase{
		{
			id: caseTelemetryMissing, name: "no libnvidia-ml with a device visible",
			noLibrary: true,
			want:      runner.VerdictError, marker: `^` + r.marker + `_ERROR: .*libnvidia-ml`,
			absent: measurands,
		},
		{
			id: caseTelemetryMissing, name: "the driver refuses nvmlInit",
			env:  map[string]string{"FAKE_NVML_INIT": "driver-not-loaded"},
			want: runner.VerdictError, marker: `^` + r.marker + `_ERROR: nvmlInit`,
			absent: measurands,
		},
		{
			id: caseCounterUnreadable, name: "the ECC counters answer with an error",
			env:      map[string]string{"FAKE_NVML_COUNTERS": "unknown"},
			fatalXid: true,
			want:     runner.VerdictFail, absent: ecc, unsupported: "eccCounters",
		},
		{
			id: caseCounterUnreadable, name: "the ECC mode cannot be read",
			env:      map[string]string{"FAKE_NVML_ECC": "unknown"},
			fatalXid: true,
			want:     runner.VerdictFail, absent: ecc, unsupported: "eccMode",
		},
		{
			id: caseCounterUnreadable, name: "temperature, power and utilization answer with an error",
			env:      map[string]string{"FAKE_NVML_TELEMETRY": "unknown"},
			fatalXid: true,
			want:     runner.VerdictFail,
			absent:   func(r soakRunner) []string { return []string{r.temp, r.power} },
		},
		{
			id: caseCounterUnreadable, name: "the device fell off the bus for every telemetry read",
			env:      map[string]string{"FAKE_NVML_TELEMETRY": "lost", "FAKE_NVML_THROTTLE": "unknown"},
			fatalXid: true,
			want:     runner.VerdictFail,
			absent:   func(r soakRunner) []string { return []string{r.temp, r.power, r.throttle} },
		},
		{
			id: caseCounterUnreadable, name: "the clock-event reasons answer with an error",
			env:      map[string]string{"FAKE_NVML_THROTTLE": "unknown"},
			fatalXid: true,
			want:     runner.VerdictFail,
			absent:   func(r soakRunner) []string { return []string{r.throttle} },
		},
		{
			id: caseFaultMidWindow, name: "an uncorrected ECC error during the window",
			env:  map[string]string{"FAKE_NVML_UNCORRECTED_STEP": "1"},
			want: runner.VerdictFail, marker: `^` + r.marker + `_FAIL: .*uncorrected ECC`,
			positive: func(soakRunner) []string { return []string{"ecc_uncorrected", "ecc_errors"} },
		},
		{
			id: caseFaultMidWindow, name: "a fatal Xid on the device under test",
			fatalXid: true,
			want:     runner.VerdictFail, marker: `^` + r.marker + `_FAIL: .*fatal kernel-log event`,
			positive: func(soakRunner) []string { return []string{"xid_count", "xid_fatal_count"} },
		},
	}
	cases = append(cases, soakCase{
		id: caseEveryDeviceMIG, name: "MIG enabled on the only device",
		env:  map[string]string{"FAKE_NVML_MIG": "enabled"},
		want: runner.VerdictSkip, marker: `^` + r.marker + `_SKIP: every allocated device is MIG-enabled`,
		absent: measurands,
	})
	throttle := soakCase{
		id: caseFaultMidWindow, name: "a protective throttle during the window",
		env:      map[string]string{"FAKE_NVML_THROTTLE": "hw-slowdown"},
		want:     runner.VerdictFail,
		positive: func(r soakRunner) []string { return []string{r.throttle} },
	}
	if r.failsOnThrottle {
		throttle.marker = `^` + r.marker + `_FAIL: the part throttled to protect itself`
	} else {
		// This kind leaves a throttle to a profile's gate; the count is shown
		// to reach it, and the Xid keeps the run from settling Pass.
		throttle.fatalXid = true
	}
	return append(cases, throttle)
}

func TestSoakRunnersAgainstAFakeDriver(t *testing.T) {
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		t.Skipf("the stand-in driver is loaded with dlopen through LD_LIBRARY_PATH or DYLD_LIBRARY_PATH; not on %s", runtime.GOOS)
	}
	if testing.Short() {
		t.Skip("each case is a 15s soak (the engine's floor); not under -short")
	}
	cxx := compiler(t)
	work := t.TempDir()
	src := filepath.Join(work, "fake_nvml.cc")
	writeFile(t, src, fakeNVMLSource)
	lib := filepath.Join(work, "lib")
	buildCxx(t, cxx, nil, filepath.Join(lib, "libnvidia-ml.so.1"), "-shared", "-fPIC", src)
	empty := filepath.Join(work, "lib-empty")
	if err := os.MkdirAll(empty, 0o755); err != nil {
		t.Fatal(err)
	}

	for _, r := range soakRunners {
		t.Run(r.dir, func(t *testing.T) {
			t.Parallel()
			bin := buildSoakHarness(t, cxx, r)
			for _, c := range soakCases(r) {
				t.Run(string(c.id)+": "+c.name, func(t *testing.T) {
					t.Parallel()
					dir := t.TempDir()
					kmsg := filepath.Join(dir, "kmsg")
					writeFile(t, kmsg, "")
					libDir := lib
					if c.noLibrary {
						libDir = empty
					}
					env := map[string]string{
						"LD_LIBRARY_PATH": libDir, "DYLD_LIBRARY_PATH": libDir, "PATH": "/usr/bin:/bin",
						"BURNIN_DURATION_SECONDS": "15", "BURNIN_SOAK_MATRIX_N": "512",
						"BURNIN_SOAK_SAMPLE_INTERVAL_MS": "100", "BURNIN_SOAK_PROGRESS_INTERVAL_S": "5",
						"BURNIN_RESOURCE_LIMITS": "nvidia.com/gpu=1", "BURNIN_KMSG_PATH": kmsg,
						"FAKE_NVML_BUSES": soakBus,
					}
					for k, v := range r.env {
						env[k] = v
					}
					for k, v := range c.env {
						env[k] = v
					}
					if c.fatalXid {
						env["FAKE_NVML_XID_KMSG"] = kmsg
						env["FAKE_NVML_XID_LINE"] = fatalXidLine
						env["FAKE_NVML_XID_AFTER"] = "3"
					}
					cmd := exec.Command(bin)
					for k, v := range env {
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
					out := stdout.String()
					if c.noLibrary && !strings.Contains(out, "libnvidia-ml") {
						t.Skip("this host has a real libnvidia-ml.so.1 on the default loader path, so absence cannot be staged")
					}
					if problems := c.judge(r, out, code); len(problems) > 0 {
						t.Errorf("exit %d:\n  - %s\nstdout:\n%s\nstderr:\n%s", code, strings.Join(problems, "\n  - "),
							head(out, 6000), head(stderr.String(), 2000))
					} else {
						t.Logf("exit %d\n%s", code, head(out, 4000))
					}
				})
			}
		})
	}
}

func (c soakCase) judge(r soakRunner, stdout string, code int) []string {
	var problems []string
	res := runner.Parse(r.kind, stdout, code)
	if res.Verdict == runner.VerdictPass {
		problems = append(problems, "the run PASSED: the harness's kernels do nothing, so a Pass is a verdict "+
			"about a device that never ran; every case must settle Fail or Error")
	}
	if res.Verdict != c.want {
		problems = append(problems, "verdict "+string(res.Verdict)+", want "+string(c.want))
	}
	if code > 3 {
		problems = append(problems, "exit "+strconv.Itoa(code)+" is not a code a runner writes deliberately")
	}
	if c.marker != "" && !regexp.MustCompile(`(?m)`+c.marker).MatchString(stdout) {
		problems = append(problems, "no stdout line matches "+c.marker)
	}
	if c.absent != nil {
		for _, k := range c.absent(r) {
			name := canonical(r.kind, k)
			if v, ok := res.Metrics[name]; ok {
				problems = append(problems, k+"="+v+" printed, but the driver never answered for it: an unread "+
					"counter is omitted, never a number")
			}
			if res.Unmeasurable[name] {
				problems = append(problems, k+" declared n/a, but nobody established the part lacks it")
			}
			if res.Verdict == runner.VerdictFail {
				problems = append(problems, gateProblems(name, res, false)...)
			}
		}
	}
	if c.positive != nil {
		for _, k := range c.positive(r) {
			name := canonical(r.kind, k)
			v, ok := res.Metrics[name]
			f, err := strconv.ParseFloat(v, 64)
			if !ok || err != nil || f <= 0 {
				problems = append(problems, k+"="+v+", want a count above zero: the injected fault must reach the record")
				continue
			}
			// The count reaches a gate, and a gate that asks for none fails.
			th := contract.Threshold{Metric: name, Comparison: contract.EQ, Value: "0"}
			if out := verdict.Evaluate(res.Metrics, res.Unmeasurable, []contract.Threshold{th}); len(out.Violations) != 1 {
				problems = append(problems, "a gate of "+name+" Equal 0 was satisfied by "+v)
			}
		}
	}
	if c.unsupported != "" {
		listed := regexp.MustCompile(`(?m)^nvml_unsupported=(.*)$`).FindStringSubmatch(stdout)
		if listed == nil || !strings.Contains(","+listed[1]+",", ","+c.unsupported+",") {
			problems = append(problems, "nvml_unsupported= should name "+c.unsupported)
		}
	}
	return problems
}

var (
	soakBuildMu sync.Mutex
	soakBuilds  = map[string]string{}
)

// buildSoakHarness compiles runners/<dir>'s main source as a host program:
// its own files and runners/common's, with kernel launches and inline PTX
// rewritten (rewriteDeviceSyntax), against cudaShimSource.
func buildSoakHarness(t *testing.T, cxx string, r soakRunner) string {
	t.Helper()
	soakBuildMu.Lock()
	defer soakBuildMu.Unlock()
	if bin, ok := soakBuilds[r.dir]; ok {
		return bin
	}
	work, err := os.MkdirTemp("", "soak-harness-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(work) })
	overlay := filepath.Join(work, "src")
	shim := filepath.Join(work, "shim")
	writeFile(t, filepath.Join(shim, "cuda_runtime.h"), cudaShimSource)

	// The overlay holds a rewritten copy of every file that needs one, from
	// the runner's directory and from common/. Quoted includes search the
	// including file's directory first, so the runner's own sources are
	// copied too: one of them including a rewritten header then finds the
	// overlay's copy.
	rewrote := 0
	copyInto := func(from string) {
		entries, err := os.ReadDir(from)
		if err != nil {
			t.Fatal(err)
		}
		for _, e := range entries {
			name := e.Name()
			if e.IsDir() || !(strings.HasSuffix(name, ".cu") || strings.HasSuffix(name, ".cuh") || strings.HasSuffix(name, ".h")) {
				continue
			}
			body, err := os.ReadFile(filepath.Join(from, name)) //nolint:gosec // a path under runners/
			if err != nil {
				t.Fatal(err)
			}
			out, n := rewriteDeviceSyntax(string(body))
			if n == 0 && from != r.dir {
				continue
			}
			rewrote += n
			if strings.Contains(out, "<<<") || regexp.MustCompile(`\basm\s+volatile\b`).MatchString(out) {
				t.Fatalf("%s/%s still holds device syntax after the rewrite; extend rewriteDeviceSyntax", from, name)
			}
			writeFile(t, filepath.Join(overlay, name), out)
		}
	}
	copyInto(r.dir)
	copyInto(commonDir)
	if rewrote == 0 {
		t.Fatalf("rewrote no kernel launch for %s: the soak engine's launches moved, and this harness would compile "+
			"something other than what the image runs", r.dir)
	}

	common, err := filepath.Abs(commonDir)
	if err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(work, r.dir)
	args := []string{"-std=c++17", "-O1", "-w", "-DBURNIN_BUILT_TARGETS=\"sm_90\"",
		"-I", overlay, "-I", shim, "-I", common, "-I", filepath.Join(common, "kmsg"),
		"-x", "c++", filepath.Join(overlay, r.main), "-o", bin}
	if runtime.GOOS == "linux" {
		args = append(args, "-ldl", "-lpthread")
	}
	if out, err := exec.Command(cxx, args...).CombinedOutput(); err != nil {
		t.Fatalf("building %s as a host program: %v\n%s", r.dir, err, out)
	}
	soakBuilds[r.dir] = bin
	return bin
}

var (
	// kernel<<<grid, block[, shm[, stream]]>>>(  — the configuration never
	// holds a ';', and may span lines.
	launchSyntax = regexp.MustCompile(`(?s)\b[A-Za-z_][A-Za-z0-9_]*\s*<<<[^;]*?>>>\s*\(`)
	// asm volatile("...;" : ...);  — a ';' may sit inside the string.
	inlinePTX = regexp.MustCompile(`\basm\s+volatile\s*\((?:[^;"]|"[^"]*")*\)\s*;`)
)

// rewriteDeviceSyntax replaces every kernel launch with stubbedLaunch( and
// every inline PTX statement with nothing, and says how many it rewrote.
func rewriteDeviceSyntax(src string) (string, int) {
	n := len(launchSyntax.FindAllStringIndex(src, -1)) + len(inlinePTX.FindAllStringIndex(src, -1))
	src = launchSyntax.ReplaceAllString(src, "stubbedLaunch(")
	src = inlinePTX.ReplaceAllString(src, "/* inline PTX: not run on the host */")
	return src, n
}

func TestRewriteDeviceSyntax(t *testing.T) {
	in := "fill<<<blocks, 256, 0, d->stream.get()>>>(a, n);\n" +
		"sgemm<<<dim3(n / 64, n / 64),\n    dim3(16, 16), 0, s>>>(\n    a, b);\n" +
		"asm volatile(\"mov.u64 %0, %%globaltimer;\" : \"=l\"(t));\n" +
		"if (a < b && c >> 2) x = y;\n"
	out, n := rewriteDeviceSyntax(in)
	want := "stubbedLaunch(a, n);\n" +
		"stubbedLaunch(\n    a, b);\n" +
		"/* inline PTX: not run on the host */\n" +
		"if (a < b && c >> 2) x = y;\n"
	if out != want || n != 3 {
		t.Errorf("rewrote %d:\n%s\nwant 3:\n%s", n, out, want)
	}
}

func init() {
	for _, r := range soakRunners {
		for _, id := range []caseID{caseTelemetryMissing, caseCounterUnreadable, caseFaultMidWindow} {
			closeGap(r.dir, id, soakHarnessTest)
		}
	}
}

// cudaShimSource stands in for cuda_runtime.h: the runtime calls the soak
// family makes, answered on the host, and the kernel-side vocabulary its
// kernels are written in, so that they compile (they are never launched).
const cudaShimSource = `// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.
// A host stand-in for cuda_runtime.h (runners/soakharness_test.go).
#pragma once
#include <math.h>
#include <time.h>
#include <cerrno>
#include <cmath>
#include <cstddef>
#include <cstdio>
#include <cstdlib>
#include <cstring>
#include <string>
#include <vector>

typedef int cudaError_t;
enum : int {
  cudaSuccess = 0,
  cudaErrorInvalidValue = 1,
  cudaErrorMemoryAllocation = 2,
  cudaErrorInvalidDevice = 101,
  cudaErrorNoDevice = 100,
  cudaErrorNoKernelImageForDevice = 209,
  cudaErrorNotReady = 600,
};
enum cudaMemcpyKind { cudaMemcpyHostToHost, cudaMemcpyHostToDevice, cudaMemcpyDeviceToHost, cudaMemcpyDeviceToDevice, cudaMemcpyDefault };
const unsigned int cudaStreamNonBlocking = 1;
struct CUstream_st { int unused; };
struct CUevent_st { double at; };
typedef CUstream_st *cudaStream_t;
typedef CUevent_st *cudaEvent_t;

struct cudaDeviceProp {
  char name[256];
  int major, minor;
  size_t totalGlobalMem;
  int multiProcessorCount;
  int pciDomainID, pciBusID, pciDeviceID;
};

namespace cudashim {
// One device per address in FAKE_NVML_BUSES, the stand-in driver's own list.
inline std::vector<std::string> buses() {
  std::vector<std::string> out;
  const char *s = std::getenv("FAKE_NVML_BUSES");
  std::string cur;
  for (; s != nullptr && *s != '\0'; ++s) {
    if (*s == ',') { out.push_back(cur); cur.clear(); } else { cur += *s; }
  }
  if (!cur.empty()) out.push_back(cur);
  return out;
}
inline double now() {
  timespec ts{};
  clock_gettime(CLOCK_MONOTONIC, &ts);
  return ts.tv_sec + ts.tv_nsec * 1e-9;
}
inline int &current() { static int d = 0; return d; }
} // namespace cudashim

inline const char *cudaGetErrorString(cudaError_t e) {
  switch (e) {
    case cudaSuccess: return "no error";
    case cudaErrorNoDevice: return "no CUDA-capable device is detected";
    case cudaErrorNotReady: return "device not ready";
    case cudaErrorMemoryAllocation: return "out of memory";
    default: return "harness stand-in error";
  }
}
inline cudaError_t cudaGetLastError() { return cudaSuccess; }
inline cudaError_t cudaPeekAtLastError() { return cudaSuccess; }
inline cudaError_t cudaGetDeviceCount(int *n) {
  *n = static_cast<int>(cudashim::buses().size());
  return *n > 0 ? cudaSuccess : cudaErrorNoDevice;
}
inline cudaError_t cudaSetDevice(int d) {
  if (d < 0 || d >= static_cast<int>(cudashim::buses().size())) return cudaErrorInvalidDevice;
  cudashim::current() = d;
  return cudaSuccess;
}
inline cudaError_t cudaGetDeviceProperties(cudaDeviceProp *p, int d) {
  if (d < 0 || d >= static_cast<int>(cudashim::buses().size())) return cudaErrorInvalidDevice;
  std::memset(p, 0, sizeof(*p));
  std::snprintf(p->name, sizeof(p->name), "%s", "harness stand-in device");
  p->major = 9;
  p->minor = 0;
  p->totalGlobalMem = 16ULL << 30;
  p->multiProcessorCount = 4;
  return cudaSuccess;
}
inline cudaError_t cudaDeviceGetPCIBusId(char *out, int len, int d) {
  const auto b = cudashim::buses();
  if (d < 0 || d >= static_cast<int>(b.size())) return cudaErrorInvalidDevice;
  std::snprintf(out, static_cast<size_t>(len), "%s", b[static_cast<size_t>(d)].c_str());
  return cudaSuccess;
}
inline cudaError_t cudaMemGetInfo(size_t *freeBytes, size_t *totalBytes) {
  *freeBytes = 8ULL << 30;
  *totalBytes = 16ULL << 30;
  return cudaSuccess;
}
inline cudaError_t cudaMalloc(void **p, size_t n) {
  *p = std::calloc(1, n > 0 ? n : 1);
  return *p != nullptr ? cudaSuccess : cudaErrorMemoryAllocation;
}
template <class T> cudaError_t cudaMalloc(T **p, size_t n) { return cudaMalloc(reinterpret_cast<void **>(p), n); }
inline cudaError_t cudaMallocManaged(void **p, size_t n, unsigned int = 1) { return cudaMalloc(p, n); }
template <class T> cudaError_t cudaMallocManaged(T **p, size_t n, unsigned int = 1) {
  return cudaMalloc(reinterpret_cast<void **>(p), n);
}
inline cudaError_t cudaFree(void *p) { std::free(p); return cudaSuccess; }
inline cudaError_t cudaMemcpy(void *dst, const void *src, size_t n, cudaMemcpyKind) {
  std::memcpy(dst, src, n);
  return cudaSuccess;
}
inline cudaError_t cudaMemset(void *p, int v, size_t n) { std::memset(p, v, n); return cudaSuccess; }
inline cudaError_t cudaStreamCreate(cudaStream_t *s) { *s = new CUstream_st{0}; return cudaSuccess; }
inline cudaError_t cudaStreamCreateWithFlags(cudaStream_t *s, unsigned int) { return cudaStreamCreate(s); }
inline cudaError_t cudaStreamDestroy(cudaStream_t s) { delete s; return cudaSuccess; }
inline cudaError_t cudaStreamQuery(cudaStream_t) { return cudaSuccess; }
inline cudaError_t cudaStreamSynchronize(cudaStream_t) { return cudaSuccess; }
inline cudaError_t cudaDeviceSynchronize() { return cudaSuccess; }
inline cudaError_t cudaEventCreate(cudaEvent_t *e) { *e = new CUevent_st{0}; return cudaSuccess; }
inline cudaError_t cudaEventDestroy(cudaEvent_t e) { delete e; return cudaSuccess; }
inline cudaError_t cudaEventRecord(cudaEvent_t e, cudaStream_t = nullptr) { e->at = cudashim::now(); return cudaSuccess; }
inline cudaError_t cudaEventElapsedTime(float *ms, cudaEvent_t a, cudaEvent_t b) {
  *ms = static_cast<float>((b->at - a->at) * 1000.0);
  return cudaSuccess;
}
template <class F> cudaError_t cudaOccupancyMaxActiveBlocksPerMultiprocessor(int *n, F, int, size_t) {
  *n = 1;
  return cudaSuccess;
}

// A rewritten launch: the arguments are evaluated, nothing runs.
template <class... A> inline void stubbedLaunch(A &&...) {}

// The kernel-side vocabulary, so a kernel body compiles as host code.
#define __global__
#define __device__
#define __host__
#define __forceinline__ inline
#define __shared__ static
#define __launch_bounds__(...)
struct dim3 {
  unsigned int x, y, z;
  constexpr dim3(unsigned int a = 1, unsigned int b = 1, unsigned int c = 1) : x(a), y(b), z(c) {}
};
static const dim3 threadIdx(0, 0, 0), blockIdx(0, 0, 0), blockDim(1, 1, 1), gridDim(1, 1, 1);
struct float4 { float x, y, z, w; };
inline float4 make_float4(float x, float y, float z, float w) { return float4{x, y, z, w}; }
inline void __syncthreads() {}
inline unsigned int __float_as_uint(float f) { unsigned int u; std::memcpy(&u, &f, sizeof(u)); return u; }
inline float __uint_as_float(unsigned int u) { float f; std::memcpy(&f, &u, sizeof(f)); return f; }
inline float __fmaf_rn(float a, float b, float c) { return std::fma(a, b, c); }
template <class T, class U> T atomicAdd(T *p, U v) { T o = *p; *p = static_cast<T>(o + v); return o; }
template <class T, class U> T atomicMin(T *p, U v) { T o = *p; if (static_cast<T>(v) < o) *p = static_cast<T>(v); return o; }

#if defined(__APPLE__)
// pulse_train.cuh sleeps with clock_nanosleep, which macOS lacks; only for a
// developer's laptop, never on the linux CI host.
#ifndef TIMER_ABSTIME
#define TIMER_ABSTIME 1
#endif
inline int clock_nanosleep(clockid_t c, int flags, const timespec *t, timespec *) {
  timespec rel = *t;
  if (flags & TIMER_ABSTIME) {
    timespec nowTs{};
    clock_gettime(c, &nowTs);
    long long ns = (t->tv_sec - nowTs.tv_sec) * 1000000000LL + (t->tv_nsec - nowTs.tv_nsec);
    if (ns <= 0) return 0;
    rel.tv_sec = ns / 1000000000LL;
    rel.tv_nsec = ns % 1000000000LL;
  }
  return nanosleep(&rel, nullptr) == 0 ? 0 : errno;
}
#endif
`
