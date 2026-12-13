// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package runners

import (
	"bytes"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/baldwinSPC/glimmer-burnin/pkg/runner"
)

// A DEVICE FOLD OVER A DRIVER THAT CANNOT READ ONE DEVICE (#1125).
//
// device_fold.h used to fold a per-device key over the devices that reported
// it. With one GPU of eight unable to read a counter, the node figure was the
// other seven's, printed as if it covered all eight, and a gate on it passed.
//
// This test runs the reads through the real ABI: nvml_dynamic.h dlopens the
// stand-in libnvidia-ml.so.1 from fakenvml_test.go. A host program reads each
// device's PCIe link the way the soak engine does, builds one DeviceReport per
// device, folds them with devices::fold, and prints them as emitTelemetry and
// printFold do. FAKE_NVML_BAD_BUS makes one device's counter reads fail. Then:
//
//   - the partial key is omitted, never a number and never n/a;
//   - the worst device named is the one that could not read it;
//   - a gate on it, judged by pkg/runner.Parse and pkg/verdict.Evaluate, fails
//     closed as NotReported under every applicability.
//
// The control: with every device readable every key is printed, so the
// omission is not the harness failing to load the stand-in.

const foldHarnessSource = `// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.
#include <cstdio>
#include <string>
#include <vector>

#include "device_fold.h"
#include "nvml_dynamic.h"

namespace devices = burnin::devices;

int main(int argc, char **argv) {
  nvmlrt::Library nvml;
  std::string why;
  if (!nvml.open(&why)) {
    std::fprintf(stderr, "nvml=unavailable: %s\n", why.c_str());
    return 3;
  }
  nvmlrt::Session session(nvml);
  if (!session.ok()) {
    std::fprintf(stderr, "nvml=unavailable: nvmlInit\n");
    return 3;
  }
  std::fprintf(stderr, "nvml=open\n");

  std::vector<devices::DeviceReport> reports;
  for (int i = 1; i < argc; i++) {
    devices::DeviceReport r;
    r.index = i - 1;
    r.busId = argv[i];
    r.name = "stand-in";
    r.computeCap = "9.0";
    r.identityRead = true;
    nvmlrt::Device dev = nullptr;
    unsigned gen = 0, width = 0;
    nvmlrt::Read rg = nvmlrt::Read::Failed, rw = nvmlrt::Read::Failed;
    if (nvml.deviceGetHandleByPciBusId(argv[i], &dev) == nvmlrt::kSuccess) {
      rg = nvmlrt::classify(nvml.deviceGetCurrPcieLinkGeneration(dev, &gen));
      rw = nvmlrt::classify(nvml.deviceGetCurrPcieLinkWidth(dev, &width));
    }
    if (rg == nvmlrt::Read::Ok && rw == nvmlrt::Read::Ok) {
      r.values["min_pcie_link_gen"] = gen;
      r.values["min_pcie_link_width"] = width;
    }
    r.values["miscompares"] = 0;  // read by the host on every device: the control
    reports.push_back(r);
  }

  const std::vector<devices::FoldRule> rules = {
      {"min_pcie_link_gen", devices::Fold::Min},
      {"min_pcie_link_width", devices::Fold::Min},
      {"miscompares", devices::Fold::Sum},
  };
  const devices::Folded f = devices::fold(reports, rules, "min_pcie_link_gen");
  for (const auto &rule : rules) {
    if (auto it = f.values.find(rule.key); it != f.values.end()) {
      std::printf("%s=%.0f\n", rule.key, it->second);
    }
  }
  devices::printFold(stdout, reports, static_cast<int>(reports.size()), 60, devices::Concurrency::All, f, {}, false);
  return 0;
}
`

func TestDeviceFoldAgainstAFakeLibnvidiaML(t *testing.T) {
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		t.Skipf("the stand-in is loaded with dlopen through LD_LIBRARY_PATH or DYLD_LIBRARY_PATH; not on %s", runtime.GOOS)
	}
	cxx := compiler(t)
	common, err := filepath.Abs(commonDir)
	if err != nil {
		t.Fatal(err)
	}
	work := t.TempDir()
	lib := filepath.Join(work, "lib")
	src := filepath.Join(work, "fake_nvml.cc")
	writeFile(t, src, fakeNVMLSource)
	buildCxx(t, cxx, nil, filepath.Join(lib, "libnvidia-ml.so.1"), "-shared", "-fPIC", src)
	harness := filepath.Join(work, "fold_harness.cc")
	writeFile(t, harness, foldHarnessSource)
	bin := filepath.Join(work, "harness")
	var link []string
	if runtime.GOOS == "linux" {
		link = []string{"-ldl"}
	}
	buildCxx(t, cxx, link, bin, "-std=c++17", "-O1", "-Wall", "-Wextra", "-I", common, harness)

	const busC, busD = "0000:38:00.0", "0000:48:00.0"
	buses := []string{busA, busB, busC, busD}
	all := strings.Join(buses, ",")
	partial := []string{"min_pcie_link_gen", "min_pcie_link_width"}

	cases := []struct {
		name       string
		env        map[string]string
		wantNumber []string
		wantAbsent []string
		wantWorst  string
	}{
		{
			name:       "control: every device readable",
			env:        map[string]string{"FAKE_NVML_BUSES": all},
			wantNumber: append([]string{"miscompares"}, partial...),
		},
		{
			name:       "one of four devices cannot read its link",
			env:        map[string]string{"FAKE_NVML_BUSES": all, "FAKE_NVML_COUNTERS": "unknown", "FAKE_NVML_BAD_BUS": busC},
			wantNumber: []string{"miscompares"}, wantAbsent: partial, wantWorst: "2",
		},
		{
			name:       "one of four devices fell off the bus",
			env:        map[string]string{"FAKE_NVML_BUSES": all, "FAKE_NVML_COUNTERS": "lost", "FAKE_NVML_BAD_BUS": busD},
			wantNumber: []string{"miscompares"}, wantAbsent: partial, wantWorst: "3",
		},
		{
			name:       "the driver knows no device at one runtime address",
			env:        map[string]string{"FAKE_NVML_BUSES": busA + "," + busB + "," + busC},
			wantNumber: []string{"miscompares"}, wantAbsent: partial, wantWorst: "3",
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			cmd := exec.Command(bin, buses...)
			cmd.Env = []string{"LD_LIBRARY_PATH=" + lib, "DYLD_LIBRARY_PATH=" + lib, "PATH=/usr/bin:/bin"}
			for k, v := range c.env {
				cmd.Env = append(cmd.Env, k+"="+v)
			}
			var stdout, stderr bytes.Buffer
			cmd.Stdout, cmd.Stderr = &stdout, &stderr
			if err := cmd.Run(); err != nil {
				t.Fatalf("%v\nstdout:\n%s\nstderr:\n%s", err, stdout.String(), stderr.String())
			}
			out, diag := stdout.String(), stderr.String()
			defer func() {
				if t.Failed() {
					t.Logf("stdout:\n%s\nstderr:\n%s", out, diag)
				}
			}()
			if !strings.Contains(diag, "nvml=open") {
				t.Fatal("the harness did not open the stand-in libnvidia-ml")
			}
			keys := map[string]string{}
			for _, line := range strings.Split(out, "\n") {
				if k, v, ok := strings.Cut(line, "="); ok {
					keys[k] = v
				}
			}
			if keys["device_count"] != "4" {
				t.Errorf("device_count=%q, want 4: every device is in the fold", keys["device_count"])
			}
			for _, k := range c.wantNumber {
				if v, ok := keys[k]; !ok || v == "n/a" {
					t.Errorf("%s = %q (printed %v), want a measured number", k, v, ok)
				}
			}
			res := runner.Parse("thermal-soak", out, 0)
			for _, k := range c.wantAbsent {
				if v, ok := keys[k]; ok {
					t.Errorf("%s=%s printed: a figure over the devices that could read it is not the node's; it must be omitted", k, v)
				}
				if !strings.Contains(diag, "# fold "+k+" not reported: 1 of 4 device(s)") {
					t.Errorf("stderr does not say why %s was omitted", k)
				}
				for _, p := range gateProblems(canonical("thermal-soak", k), res, false) {
					t.Error(p)
				}
			}
			if c.wantWorst != "" && keys["worst_device_index"] != c.wantWorst {
				t.Errorf("worst_device_index=%q, want %s: the device that could not read the attributed key",
					keys["worst_device_index"], c.wantWorst)
			}
		})
	}
}
