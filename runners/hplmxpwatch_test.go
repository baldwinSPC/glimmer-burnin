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
	"testing"

	"github.com/baldwinSPC/glimmer-burnin/pkg/runner"
)

// HPL-MXP'S NVML READS AGAINST A FAKE LIBNVIDIA-ML (#629, #771).
//
// hpl-mxp's solver samples every allocated device's power and temperature
// over the solve window (`hpl-mxp-solver watch`). Those reads used to be
// inline in hpl_mxp.cu, which only nvcc builds, and a GPU-less run stops at
// the device count before ever reaching them, so the image stage (#1063)
// cannot see them either. They now live in hpl-mxp/hplmxp_watch.h, CUDA-free,
// and this test compiles that header into a small host program that does what
// runWatch does once CUDA has named the devices: open NVML, resolve each
// device by PCI bus id, take one sample (a window closed at once, as runWatch's
// first sampleAll before its loop), and print the fold.
//
// It runs against fakeNVMLSource (fakenvml_test.go) and proves:
//
//   - telemetry source missing: no libnvidia-ml, a driver that refuses
//     nvmlInit, or a library without a required entry point leaves every key
//     OMITTED — never 0, never n/a — and says so on stderr;
//   - counter unreadable: power and temperature reads the driver answers with
//     an error (UNKNOWN, or GPU_IS_LOST), or a driver that knows no device at
//     the runtime's address, omit every key;
//   - and a control: a readable driver prints the three keys as numbers. The
//     stand-in's figures are fixed, not measured; the control shows only that
//     the omissions above are not the harness failing to load the library.
//
// For every omitted key, a gate on it is put through pkg/verdict and must fail
// closed (gateProblems, conformance_exec_test.go).

const hplMxpWatchTest = "hplmxpwatch_test.go:TestHPLMXPWatchAgainstAFakeLibnvidiaML"

func init() {
	closeGap("hpl-mxp", caseCounterUnreadable, hplMxpWatchTest)
	closeGap("hpl-mxp", caseTelemetryMissing, hplMxpWatchTest)
}

// hplMxpWatchKeys are every key hplmxp_watch.h folds and prints. Each must stay
// a string literal in the header (checked below), or an "absent" assertion on
// it would pass forever after a rename.
var hplMxpWatchKeys = []string{"power_draw_w", "gpu_temp_c", "mean_temp_under_load_c"}

type hplMxpWatchCase struct {
	name                string
	buses               []string
	env                 map[string]string
	noLibrary, noClocks bool

	wantMissingNote bool              // "omitted, not zero" on stderr
	wantValues      map[string]string // keys printed with exactly this value
	wantAbsent      bool              // every watch key omitted
}

func hplMxpWatchCases() []hplMxpWatchCase {
	readable := map[string]string{"power_draw_w": "250.0", "gpu_temp_c": "70.0", "mean_temp_under_load_c": "70.0"}
	return []hplMxpWatchCase{
		{
			name:  "control: a readable driver prints every key",
			buses: []string{busA, busB}, env: map[string]string{"FAKE_NVML_BUSES": busA + "," + busB},
			wantValues: readable,
		},
		{
			name:  "telemetry source missing: no libnvidia-ml on the node",
			buses: []string{busA}, noLibrary: true,
			wantMissingNote: true, wantAbsent: true,
		},
		{
			name:  "telemetry source missing: the driver is not loaded",
			buses: []string{busA}, env: map[string]string{"FAKE_NVML_BUSES": busA, "FAKE_NVML_INIT": "driver-not-loaded"},
			wantMissingNote: true, wantAbsent: true,
		},
		{
			name:  "telemetry source missing: a library without a required entry point",
			buses: []string{busA}, noClocks: true, env: map[string]string{"FAKE_NVML_BUSES": busA},
			wantMissingNote: true, wantAbsent: true,
		},
		{
			name:       "counter unreadable: the driver answers every read with an error",
			buses:      []string{busA, busB},
			env:        map[string]string{"FAKE_NVML_BUSES": busA + "," + busB, "FAKE_NVML_TELEMETRY": "unknown"},
			wantAbsent: true,
		},
		{
			name:       "counter unreadable: the device fell off the bus",
			buses:      []string{busA},
			env:        map[string]string{"FAKE_NVML_BUSES": busA, "FAKE_NVML_TELEMETRY": "lost"},
			wantAbsent: true,
		},
		{
			name:       "counter unreadable: the driver knows no device at the runtime's address",
			buses:      []string{busA},
			env:        map[string]string{"FAKE_NVML_BUSES": busB},
			wantAbsent: true,
		},
	}
}

func TestHPLMXPWatchAgainstAFakeLibnvidiaML(t *testing.T) {
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		t.Skipf("the stand-in is loaded with dlopen through LD_LIBRARY_PATH or DYLD_LIBRARY_PATH; not on %s", runtime.GOOS)
	}
	header, err := os.ReadFile(filepath.Join("hpl-mxp", "hplmxp_watch.h"))
	if err != nil {
		t.Fatal(err)
	}
	for _, k := range hplMxpWatchKeys {
		if !bytes.Contains(header, []byte(`"`+k+`"`)) {
			t.Fatalf("hpl-mxp/hplmxp_watch.h no longer prints %q; rename it here, or every absence below is vacuous", k)
		}
	}
	cu, err := os.ReadFile(filepath.Join("hpl-mxp", "hpl_mxp.cu"))
	if err != nil {
		t.Fatal(err)
	}
	if !regexp.MustCompile(`(?m)^#include "hplmxp_watch\.h"`).Match(cu) || !bytes.Contains(cu, []byte("hplmxp::NvmlWatch")) {
		t.Fatal("hpl_mxp.cu no longer watches through hplmxp_watch.h; this test would prove nothing about the solver")
	}

	cxx := compiler(t)
	common, err := filepath.Abs(commonDir)
	if err != nil {
		t.Fatal(err)
	}
	hplDir, err := filepath.Abs("hpl-mxp")
	if err != nil {
		t.Fatal(err)
	}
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
	harness := filepath.Join(work, "hplmxp_watch_harness.cc")
	writeFile(t, harness, hplMxpWatchHarnessSource)
	bin := filepath.Join(work, "harness")
	var link []string
	if runtime.GOOS == "linux" {
		link = []string{"-ldl"}
	}
	buildCxx(t, cxx, link, bin, "-std=c++17", "-O1", "-Wall", "-Wextra", "-I", hplDir, "-I", common, harness)

	for _, c := range hplMxpWatchCases() {
		t.Run(c.name, func(t *testing.T) {
			libDir := lib
			switch {
			case c.noLibrary:
				libDir = empty
			case c.noClocks:
				libDir = libNoClocks
			}
			cmd := exec.Command(bin, c.buses...)
			cmd.Env = []string{"LD_LIBRARY_PATH=" + libDir, "DYLD_LIBRARY_PATH=" + libDir, "PATH=/usr/bin:/bin"}
			for k, v := range c.env {
				cmd.Env = append(cmd.Env, k+"="+v)
			}
			var stdout, stderr bytes.Buffer
			cmd.Stdout, cmd.Stderr = &stdout, &stderr
			if err := cmd.Run(); err != nil {
				t.Fatalf("harness: %v\nstdout:\n%s\nstderr:\n%s", err, stdout.String(), stderr.String())
			}
			out, diag := stdout.String(), stderr.String()
			const missing = "power and temperature are omitted, not zero"
			if c.noLibrary && !strings.Contains(diag, missing) {
				t.Skip("this host has a real libnvidia-ml.so.1 on the default loader path, so absence cannot be staged")
			}
			c.judge(t, out, diag)
		})
	}
}

func (c hplMxpWatchCase) judge(t *testing.T, out, diag string) {
	t.Helper()
	defer func() {
		if t.Failed() {
			t.Logf("stdout:\n%s\nstderr:\n%s", out, diag)
		}
	}()
	keys := map[string]string{}
	for _, line := range strings.Split(out, "\n") {
		if k, v, ok := strings.Cut(line, "="); ok {
			if _, dup := keys[k]; dup {
				t.Errorf("%s printed twice", k)
			}
			keys[k] = v
		}
	}
	if got, want := keys["device_count"], len(c.buses); got != strconv.Itoa(want) {
		t.Errorf("device_count=%s, want %d: the watch must account for every device it was given", got, want)
	}
	if c.wantMissingNote != strings.Contains(diag, "power and temperature are omitted, not zero") {
		t.Errorf("stderr says NVML is unusable = %v, want %v", !c.wantMissingNote, c.wantMissingNote)
	}
	for k, want := range c.wantValues {
		if got, ok := keys[k]; !ok || got != want {
			t.Errorf("%s = %q (printed %v), want %s", k, got, ok, want)
		}
	}
	if !c.wantAbsent {
		return
	}
	res := runner.Parse("hpl-mxp", out, 0)
	for _, k := range hplMxpWatchKeys {
		if v, ok := keys[k]; ok {
			t.Errorf("%s=%s printed; a reading nobody could take must be omitted, never 0 or n/a", k, v)
		}
		for _, p := range gateProblems(canonical("hpl-mxp", k), res, false) {
			t.Error(p)
		}
	}
}

// hplMxpWatchHarnessSource is runWatch with CUDA taken out: the devices are the
// PCI addresses in argv (what cudaDeviceGetPCIBusId would have read), one
// sample is taken, and the fold is printed exactly as the solver prints it.
const hplMxpWatchHarnessSource = `// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.
#include <cstdio>
#include <string>
#include <vector>

#include "hplmxp_watch.h"

int main(int argc, char **argv) {
  std::vector<burnin::devices::DeviceReport> reps(static_cast<size_t>(argc - 1));
  for (int d = 0; d < argc - 1; ++d) {
    reps[d].index = d;
    reps[d].busId = argv[d + 1];
    reps[d].name = "stand-in";
    reps[d].computeCap = "9.0";
    reps[d].identityRead = true;
  }
  hplmxp::NvmlWatch watch(reps);
  watch.sample();
  watch.report(&reps, argc - 1, 0, stdout);
  return 0;
}
`
