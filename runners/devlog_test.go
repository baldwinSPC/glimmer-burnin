// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package runners

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/baldwinSPC/glimmer-burnin/pkg/runner"
)

// devlogSoaks are the runners that keep the per-device series and event log
// (#755): every soak engine, both vendors.
//
// sharedsource_test.go already fails if two copies of devlog.h differ. What it
// cannot see is a copy that is MISSING, or one that is present and never
// built or never emitted — the image would ship the old record and nothing
// would say so. This is that half.
var devlogSoaks = map[string]string{
	"thermal-soak":      "soak_core.cuh",
	"gpu-burn":          "soak_core.cuh",
	"power-swing":       "soak_core.cuh",
	"thermal-soak-rocm": "thermal_soak_rocm.cc",
	"gpu-burn-rocm":     "gpu_burn_rocm.cc",
	"power-swing-rocm":  "power_swing_rocm.cc",
}

// devlogGoSoaks carry the Go copy, devlog.go; the file named is where each
// renders it.
var devlogGoSoaks = map[string]string{
	"fabric-soak":      "main.go",
	"memory-stress":    "main.go",
	"memory-retention": "main.go",
}

func TestEveryGoSoakKeepsTheDeviceLog(t *testing.T) {
	for dir, emitter := range devlogGoSoaks {
		if _, err := os.Stat(filepath.Join(dir, "devlog.go")); err != nil {
			t.Errorf("%s has no devlog.go: %v", dir, err)
			continue
		}
		src, err := os.ReadFile(filepath.Join(dir, emitter))
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(src), "devlogArtifact(") {
			t.Errorf("%s/%s never emits the devlog.ndjson artifact", dir, emitter)
		}
	}
}

func TestEverySoakKeepsTheDeviceLog(t *testing.T) {
	for dir, emitter := range devlogSoaks {
		if _, err := os.Stat(filepath.Join(dir, "devlog.h")); err != nil {
			t.Errorf("%s has no devlog.h: %v", dir, err)
			continue
		}
		docker, err := os.ReadFile(filepath.Join(dir, "Dockerfile"))
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(docker), "COPY devlog.h /src/devlog.h") {
			t.Errorf("%s/Dockerfile does not copy devlog.h into the build; the image would not compile", dir)
		}
		src, err := os.ReadFile(filepath.Join(dir, emitter))
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(src), "devlog::process().render(devlog::kArtifactBudget)") {
			t.Errorf("%s/%s never emits the devlog.ndjson artifact", dir, emitter)
		}
	}
}

// TestDevlogArtifactIsValidNDJSON renders a log through the real header and
// hands it to the same pkg/runner parser both dispatchers use. The C++ test
// checks the shape line by line; only a real JSON decoder can say a reader
// will accept it, and only the real parser can say the fence survives intact
// beside metric lines.
func TestDevlogArtifactIsValidNDJSON(t *testing.T) {
	cxx := compiler(t)
	inc, err := filepath.Abs("gpu-burn")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	src := filepath.Join(dir, "render.cc")
	const program = `#include "devlog.h"
int main() {
  devlog::Log log(1.0);
  for (int i = 0; i < 20000; ++i) {
    for (int dev = 0; dev < 8; ++dev) {
      devlog::Sample s;
      s.haveTemp = true; s.tempC = 60 + dev;
      s.havePower = dev % 2 == 0; s.powerW = 350.5;
      s.haveSm = true; s.smMHz = 1980;
      s.haveMask = true; s.throttleMask = (i / 97) % 2 ? 4 : 0;
      log.sample(dev, 1796947200.0 + i * 0.5, s);
    }
  }
  log.event(-1, 1796947300.0, "xid", "NVRM: Xid (PCI:0000:3b:00): 79, pid=1 \"x\"\\ \x01\xff");
  log.event(2, 1796947400.0, "miscompare", "3 new miscompare(s), first bad index 17");
  std::fputs("sustainedThroughputTflops=812.5\n", stdout);
  std::fputs(log.render(devlog::kArtifactBudget).c_str(), stdout);
  std::fputs("samples_taken=20000\n", stdout);
}
`
	if err := os.WriteFile(src, []byte(program), 0o644); err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(dir, "render")
	if out, err := exec.Command(cxx, "-std=c++17", "-O1", "-Wall", "-Wextra", "-I", inc, "-o", bin, src).CombinedOutput(); err != nil {
		t.Fatalf("compiling: %v\n%s", err, out)
	}
	out, err := exec.Command(bin).Output()
	if err != nil {
		t.Fatalf("running: %v", err)
	}

	res := runner.Parse("thermal-soak", string(out), 0)
	var art *runner.Artifact
	for i := range res.Artifacts {
		if res.Artifacts[i].Name == "devlog.ndjson" {
			art = &res.Artifacts[i]
		}
	}
	if art == nil || art.Dropped != "" {
		t.Fatalf("devlog.ndjson not extracted: %+v", res.Artifacts)
	}
	if art.MediaType != "application/x-ndjson" {
		t.Errorf("media type %q", art.MediaType)
	}
	if len(res.Metrics) == 0 {
		t.Errorf("the metric lines around the fence were lost: %v", res.Metrics)
	}

	lines := strings.Split(strings.TrimRight(art.Payload, "\n"), "\n")
	var header struct {
		Schema  int    `json:"schema"`
		Kind    string `json:"kind"`
		Devices []struct {
			Device  int     `json:"device"`
			BucketS float64 `json:"bucketS"`
			Buckets int     `json:"buckets"`
		} `json:"devices"`
	}
	if err := json.Unmarshal([]byte(lines[0]), &header); err != nil {
		t.Fatalf("header %q: %v", lines[0], err)
	}
	if header.Schema != 1 || header.Kind != "devlog" || len(header.Devices) != 8 {
		t.Fatalf("header %+v", header)
	}
	kinds := map[string]int{}
	for i, l := range lines[1:] {
		var rec struct {
			Type   string    `json:"type"`
			T      string    `json:"t"`
			Kind   string    `json:"kind"`
			TempC  []float64 `json:"tempC"`
			Detail string    `json:"detail"`
		}
		if err := json.Unmarshal([]byte(l), &rec); err != nil {
			t.Fatalf("line %d is not JSON: %q: %v", i+2, l, err)
		}
		if !strings.HasSuffix(rec.T, "Z") {
			t.Errorf("line %d is not UTC: %q", i+2, rec.T)
		}
		if rec.Type == "bucket" && len(rec.TempC) != 3 {
			t.Errorf("line %d: tempC is not [min,mean,max]: %v", i+2, rec.TempC)
		}
		kinds[rec.Type+"/"+rec.Kind]++
	}
	if kinds["bucket/"] == 0 || kinds["event/xid"] != 1 || kinds["event/miscompare"] != 1 || kinds["event/throttle"] == 0 {
		t.Errorf("records by type: %v", kinds)
	}
}
