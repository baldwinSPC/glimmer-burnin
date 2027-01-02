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

// memory-bw ships nvbandwidth (Apache-2.0) with vendored argparse and JsonCpp
// (MIT) on a shell-less distroless base. Licences and base-image records must
// be verified in the build stage and copied into /licenses in the final stage.
func TestMemoryBWDockerfileShipsLicences(t *testing.T) {
	b, err := os.ReadFile(filepath.Join("memory-bw", "Dockerfile"))
	if err != nil {
		t.Fatal(err)
	}
	df := string(b)

	last := strings.LastIndex(df, "\nFROM ")
	if last < 0 {
		t.Fatal("memory-bw/Dockerfile has no FROM line")
	}
	buildStage := df[:last]
	finalStage := df[last:]

	for _, want := range []string{
		"ARG RUNTIME_IMAGE",
		"/nvbandwidth/LICENSE",
		"/nvbandwidth/Licenses.txt",
		"/out/licenses/nvbandwidth-LICENSE",
		"/out/licenses/nvbandwidth-Licenses.txt",
		"/usr/local/cuda/EULA.txt",
		"/usr/share/doc/cuda-cudart-*/copyright",
		"End User License Agreement",
		"/out/licenses/CUDA-EULA.txt",
		"/out/licenses/BASE-IMAGE.txt",
		"${RUNTIME_IMAGE}",
	} {
		if !strings.Contains(buildStage, want) {
			t.Errorf("memory-bw/Dockerfile build stage missing %q", want)
		}
	}
	if !strings.Contains(finalStage, "COPY --from=build /out/licenses/ /licenses/") {
		t.Error("memory-bw/Dockerfile final stage does not copy /out/licenses/ to /licenses/")
	}
	for _, line := range strings.Split(finalStage, "\n") {
		if strings.HasPrefix(strings.TrimSpace(line), "RUN ") {
			t.Errorf("memory-bw/Dockerfile distroless final stage must not contain RUN: %s", line)
		}
	}
}

// TestMemoryBWCompiledBinaryEmitsPerGPUValuesEndToEnd compiles the real
// memory_bw.cc wrapper against stand-in libcuda/libnvidia-ml libraries and runs
// it against synthetic nvbandwidth tables, proving all five *ByDevice metrics
// and per-device.json survive runner.Parse for 4-GPU, 2-GPU, and 1-GPU nodes.
func TestMemoryBWCompiledBinaryEmitsPerGPUValuesEndToEnd(t *testing.T) {
	cxx := compiler(t)
	lib := standInLibraries(t, cxx)

	rawPeer, err := os.ReadFile(filepath.Join("memory-bw", "testdata", "rtx-pro-6000-peer-matrix-gpu3-x8.txt"))
	if err != nil {
		t.Fatal(err)
	}
	sections := splitTestdataSections(string(rawPeer))
	peerRead4 := sections["device_to_device_memcpy_read_ce"]
	peerWrite4 := sections["device_to_device_memcpy_write_ce"]
	if peerRead4 == "" || peerWrite4 == "" {
		t.Fatalf("missing peer matrix sections in fixture: got keys %v", len(sections))
	}

	hr := hostRunner{
		dir:     "memory-bw",
		kind:    "memory-bw",
		sources: []string{"memory_bw.cc"},
		plain:   true,
		defines: []string{`NVBANDWIDTH_BIN="bin/nvbandwidth"`, `MANAGED_TRIAD_BIN="bin/managed_triad"`},
	}
	bin := buildHostRunner(t, cxx, hr)

	runCase := func(t *testing.T, buses string, gpuLimit string, fixtures map[string]string) runner.Result {
		t.Helper()
		dirs := &caseDirs{dir: t.TempDir()}
		dirs.bin = filepath.Join(dirs.dir, "bin")
		if err := os.Mkdir(dirs.bin, 0o755); err != nil {
			t.Fatal(err)
		}
		writeFile(t, filepath.Join(dirs.dir, "kmsg"), "")
		buildFakeLibcuda(t, dirs)
		fxDir := filepath.Join(dirs.dir, "fixtures")
		if err := os.Mkdir(fxDir, 0o755); err != nil {
			t.Fatal(err)
		}
		for name, body := range fixtures {
			writeFile(t, filepath.Join(fxDir, name), body)
		}
		dirs.script(t, "nvbandwidth", `tc=""
while [ "$#" -gt 0 ]; do
  if [ "$1" = "-t" ]; then shift; tc="$1"; fi
  shift
done
if [ -f "`+fxDir+`/$tc" ]; then
  cat "`+fxDir+`/$tc"
  exit 0
fi
echo "unexpected testcase: $tc" >&2
exit 1`)
		dirs.script(t, "managed_triad", "echo 'managed_triad: cudaMallocManaged failed'\nexit 3")

		cmd := exec.Command(bin)
		cmd.Dir = dirs.dir
		libPath := filepath.Join(dirs.dir, "cudalib") + ":" + lib
		cmd.Env = []string{
			"PATH=" + dirs.bin + ":/usr/bin:/bin",
			"LD_LIBRARY_PATH=" + libPath,
			"DYLD_LIBRARY_PATH=" + libPath,
			"HOME=" + dirs.dir,
			"TMPDIR=" + dirs.dir,
			"BURNIN_KMSG_PATH=" + filepath.Join(dirs.dir, "kmsg"),
			"BURNIN_DURATION_SECONDS=30",
			"BURNIN_RESOURCE_LIMITS=" + gpuLimit,
			"BURNIN_MEMORY_BW_BUFFER_MIB=1",
			"BURNIN_MEMORY_BW_SAMPLES=1",
			"FAKE_NVML_BUSES=" + buses,
		}
		out, runErr := cmd.CombinedOutput()
		code := 0
		if ee, ok := runErr.(*exec.ExitError); ok {
			code = ee.ExitCode()
		} else if runErr != nil {
			t.Fatal(runErr)
		}
		res := runner.Parse("memory-bw", string(out), code)
		if res.Verdict != runner.VerdictPass {
			t.Fatalf("verdict = %v (exit %d), want Pass\noutput:\n%s", res.Verdict, code, out)
		}
		if len(res.InvalidNames) > 0 {
			t.Fatalf("invalid metric names: %v", res.InvalidNames)
		}
		return res
	}

	t.Run("4-GPU emits all five ByDevice keys and per-device.json", func(t *testing.T) {
		// Synthetic copy-engine tables (not hardware measurements).
		fx := map[string]string{
			"host_to_device_memcpy_ce":         "memcpy CE CPU(row) -> GPU(column) bandwidth (GB/s)\n       0       1       2       3\n 0  51.10   52.20   53.30   54.40\nSUM h2d 211.00\n",
			"device_to_host_memcpy_ce":         "memcpy CE CPU(row) <- GPU(column) bandwidth (GB/s)\n       0       1       2       3\n 0  49.10   49.20   49.30   49.40\nSUM d2h 197.00\n",
			"device_local_copy":                "memcpy CE GPU(column) local bandwidth (GB/s)\n       0       1       2       3\n 0 100.10  100.20  100.30  100.40\nSUM d2d 401.00\n",
			"device_to_device_memcpy_read_ce":  peerRead4,
			"device_to_device_memcpy_write_ce": peerWrite4,
		}
		res := runCase(t, "0000:11:00.0,0000:22:00.0,0000:33:00.0,0000:44:00.0", "nvidia.com/gpu=4", fx)

		want := map[string]string{
			"hostToDeviceBandwidthGBsByDevice":   "0:51.10,1:52.20,2:53.30,3:54.40",
			"deviceToHostBandwidthGBsByDevice":   "0:49.10,1:49.20,2:49.30,3:49.40",
			"deviceToDeviceBandwidthGBsByDevice": "0:100.10,1:100.20,2:100.30,3:100.40",
			"peerReadBandwidthGBsByDevice":       "0:54.15,1:54.15,2:53.86,3:27.05",
			"peerWriteBandwidthGBsByDevice":      "0:54.08,1:53.98,2:54.08,3:26.86",
		}
		for k, w := range want {
			if got := res.Metrics[k]; got != w {
				t.Errorf("%s = %q, want %q", k, got, w)
			}
		}

		var perDev []struct {
			Index  int                `json:"index"`
			Values map[string]float64 `json:"values"`
		}
		found := false
		for _, a := range res.Artifacts {
			if a.Name != "per-device.json" {
				continue
			}
			found = true
			if err := json.Unmarshal([]byte(a.Payload), &perDev); err != nil {
				t.Fatalf("invalid per-device.json: %v\n%s", err, a.Payload)
			}
		}
		if !found {
			t.Fatal("missing per-device.json artifact on 4-GPU run")
		}
		if len(perDev) != 4 {
			t.Fatalf("len(per-device.json) = %d, want 4", len(perDev))
		}
		for _, k := range []string{
			"hostToDeviceBandwidthGBs",
			"deviceToHostBandwidthGBs",
			"deviceToDeviceBandwidthGBs",
			"peerReadBestLinkGBs",
			"peerWriteBestLinkGBs",
		} {
			for _, d := range perDev {
				if _, ok := d.Values[k]; !ok {
					t.Errorf("per-device.json GPU %d missing %q (%+v)", d.Index, k, d.Values)
				}
			}
		}
	})

	t.Run("2-GPU marks per-GPU peer keys n/a while keeping node-level peer metrics", func(t *testing.T) {
		fx := map[string]string{
			"host_to_device_memcpy_ce":         "memcpy CE CPU(row) -> GPU(column) bandwidth (GB/s)\n       0       1\n 0  51.10   52.20\nSUM h2d 103.30\n",
			"device_to_host_memcpy_ce":         "memcpy CE CPU(row) <- GPU(column) bandwidth (GB/s)\n       0       1\n 0  49.10   49.20\nSUM d2h 98.30\n",
			"device_local_copy":                "memcpy CE GPU(column) local bandwidth (GB/s)\n       0       1\n 0 100.10  100.20\nSUM d2d 200.30\n",
			"device_to_device_memcpy_read_ce":  "memcpy CE GPU(row) -> GPU(column) bandwidth (GB/s)\n       0       1\n 0    N/A   53.10\n 1  53.40     N/A\nSUM pr 106.50\n",
			"device_to_device_memcpy_write_ce": "memcpy CE GPU(row) <- GPU(column) bandwidth (GB/s)\n       0       1\n 0    N/A   52.90\n 1  53.20     N/A\nSUM pw 106.10\n",
		}
		res := runCase(t, "0000:11:00.0,0000:22:00.0", "nvidia.com/gpu=2", fx)
		if res.Metrics["peerReadBandwidthGBs"] != "53.10" || res.Metrics["peerWriteBandwidthGBs"] != "52.90" {
			t.Fatalf("node-level peer metrics wrong: read=%q write=%q", res.Metrics["peerReadBandwidthGBs"], res.Metrics["peerWriteBandwidthGBs"])
		}
		for _, k := range []string{"peerReadBandwidthGBsByDevice", "peerWriteBandwidthGBsByDevice"} {
			if _, ok := res.Metrics[k]; ok {
				t.Errorf("2-GPU run unexpectedly emitted measured %s", k)
			}
			if !res.Unmeasurable[k] {
				t.Errorf("2-GPU run did not mark %s unmeasurable: %v", k, res.Unmeasurable)
			}
		}
	})

	t.Run("1-GPU marks per-GPU peer keys n/a", func(t *testing.T) {
		fx := map[string]string{
			"host_to_device_memcpy_ce": "memcpy CE CPU(row) -> GPU(column) bandwidth (GB/s)\n       0\n 0  51.10\nSUM h2d 51.10\n",
			"device_to_host_memcpy_ce": "memcpy CE CPU(row) <- GPU(column) bandwidth (GB/s)\n       0\n 0  49.10\nSUM d2h 49.10\n",
			"device_local_copy":        "memcpy CE GPU(column) local bandwidth (GB/s)\n       0\n 0 100.10\nSUM d2d 100.10\n",
		}
		res := runCase(t, "0000:11:00.0", "nvidia.com/gpu=1", fx)
		if res.Metrics["hostToDeviceBandwidthGBsByDevice"] != "0:51.10" {
			t.Fatalf("hostToDeviceBandwidthGBsByDevice = %q, want 0:51.10", res.Metrics["hostToDeviceBandwidthGBsByDevice"])
		}
		for _, k := range []string{"peerReadBandwidthGBsByDevice", "peerWriteBandwidthGBsByDevice"} {
			if _, ok := res.Metrics[k]; ok {
				t.Errorf("1-GPU run unexpectedly emitted measured %s", k)
			}
			if !res.Unmeasurable[k] {
				t.Errorf("1-GPU run did not mark %s unmeasurable: %v", k, res.Unmeasurable)
			}
		}
	})
}

func splitTestdataSections(raw string) map[string]string {
	out := map[string]string{}
	cur := ""
	var buf strings.Builder
	flush := func() {
		if cur != "" {
			out[cur] = buf.String()
		}
		buf.Reset()
	}
	for _, line := range strings.Split(raw, "\n") {
		if strings.HasPrefix(line, "---- ") && strings.HasSuffix(line, " ----") {
			flush()
			cur = strings.TrimSpace(strings.TrimSuffix(strings.TrimPrefix(line, "---- "), " ----"))
			continue
		}
		if cur != "" {
			buf.WriteString(line)
			buf.WriteByte('\n')
		}
	}
	flush()
	return out
}
