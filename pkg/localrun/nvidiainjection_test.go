package localrun

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/yaml"

	api "github.com/baldwinSPC/glimmer-burnin/api/v1alpha1"
	"github.com/baldwinSPC/glimmer-burnin/pkg/runnerimages"
)

const runnersDir = "../../runners"

// runnerKind maps a runner directory to its kind and whether it is an NVIDIA
// image: a -rocm or -gaudi directory is another vendor's image of the kind,
// and -sm10x is a second NVIDIA image of compute-smoke (runners/pins_test.go's
// vendorVariantSuffixes).
func runnerKind(dir string) (api.TestKind, bool) {
	for suffix, nvidia := range map[string]bool{"-rocm": false, "-gaudi": false, "-sm10x": true} {
		if k, ok := strings.CutSuffix(dir, suffix); ok {
			return api.TestKind(k), nvidia
		}
	}
	return api.TestKind(dir), true
}

// The grant mirrors what an image asks a cluster's NVIDIA runtime for, so the
// set is held to the Dockerfiles: every NVIDIA image that declares
// NVIDIA_VISIBLE_DEVICES=all has its kind in nvidiaInjectedKinds, and no kind
// is in it whose NVIDIA image declares nothing.
func TestNVIDIAInjectedKindsMatchTheDockerfiles(t *testing.T) {
	entries, err := os.ReadDir(runnersDir)
	if err != nil {
		t.Fatal(err)
	}
	injects := map[api.TestKind]bool{}
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		df := filepath.Join(runnersDir, e.Name(), "Dockerfile")
		raw, err := os.ReadFile(df) // #nosec G304 -- runners/ in this repository
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
		kind, nvidia := runnerKind(e.Name())
		if !nvidia {
			continue
		}
		if strings.Contains(string(raw), "NVIDIA_VISIBLE_DEVICES=all") {
			injects[kind] = true
		} else if _, ok := injects[kind]; !ok {
			injects[kind] = false
		}
	}
	for kind, inj := range injects {
		if inj != nvidiaInjectedKinds[kind] {
			t.Errorf("%s: its NVIDIA image declares NVIDIA_VISIBLE_DEVICES=all: %v; nvidiaInjectedKinds says %v", kind, inj, nvidiaInjectedKinds[kind])
		}
	}
	for kind := range nvidiaInjectedKinds {
		if !injects[kind] {
			t.Errorf("%s is in nvidiaInjectedKinds but no NVIDIA image of it declares NVIDIA_VISIBLE_DEVICES=all", kind)
		}
	}
}

// shippedTest is one test from a shipped or generated suite.
type shippedTest struct {
	file, name string
	spec       api.BurnInTestSpec
}

func shippedTests(t *testing.T, path string) []shippedTest {
	t.Helper()
	raw, err := os.ReadFile(path) // #nosec G304 -- a fixed glob in this repository
	if err != nil {
		t.Fatal(err)
	}
	var out []shippedTest
	for _, doc := range strings.Split(string(raw), "\n---") {
		var meta struct {
			Kind     string `json:"kind"`
			Metadata struct {
				Name string `json:"name"`
			} `json:"metadata"`
		}
		if err := yaml.Unmarshal([]byte(doc), &meta); err != nil {
			t.Fatalf("%s: %v", path, err)
		}
		switch meta.Kind {
		case "BurnInTest":
			var bt api.BurnInTest
			if err := yaml.Unmarshal([]byte(doc), &bt); err != nil {
				t.Fatalf("%s: %v", path, err)
			}
			out = append(out, shippedTest{path, bt.Name, bt.Spec})
		case "BurnInProfile":
			var bp api.BurnInProfile
			if err := yaml.Unmarshal([]byte(doc), &bp); err != nil {
				t.Fatalf("%s: %v", path, err)
			}
			for i, e := range bp.Spec.Tests {
				if e.Inline != nil {
					out = append(out, shippedTest{path, fmt.Sprintf("%s/%d-%s", bp.Name, i, e.Inline.Kind), *e.Inline})
				}
			}
		}
	}
	return out
}

// amdOnly says the test can only run on an AMD node: it requests AMD devices,
// or names an image for AMD, none for NVIDIA, and its kind has no NVIDIA
// default to fall through to.
func amdOnly(s api.BurnInTestSpec) bool {
	for _, l := range []map[string]bool{resourceDomains(s.Resources.Limits), resourceDomains(s.Resources.Requests)} {
		if l["amd.com"] {
			return true
		}
	}
	if s.Runner == nil || len(s.Runner.ImagesByVendor) == 0 || s.Runner.Image != "" {
		return false
	}
	for _, v := range s.Runner.ImagesByVendor {
		if v.Vendor == "nvidia" {
			return false
		}
	}
	vendor, ok := runnerimages.VendorOf(s.Kind)
	return !ok || vendor != runnerimages.VendorNVIDIA
}

func resourceDomains(l corev1.ResourceList) map[string]bool {
	out := map[string]bool{}
	for name := range l {
		d, _, _ := strings.Cut(string(name), "/")
		out[d] = true
	}
	return out
}

// TestEveryGPUTestInAShippedSuiteGetsTheGPUs runs every GPU-kind test in the
// suites this project ships or generates through Translate and the runtime's
// own argument builder, the path `burnin run` launches with, and requires
// device access.
//
// The suites are config/samples, the generator's output (cmd/burnin's
// profile goldens, held byte-identical to `burnin profile generate`), and
// `burnin predict`'s (its predicted goldens). On a 4x RTX PRO 6000 host a
// predicted memory-bw test with no nvidia.com/gpu skipped ("libcuda.so.1 is
// not present") and every cell of variant-sweep.yaml errored ("CUDA driver
// version is insufficient"): request-free, they were launched with no GPU.
//
// A test that can run on NVIDIA is launched on an NVIDIA host and must get
// --gpus all or the CDI device. One that can only run on AMD is launched on an
// AMD host and must get the AMD grant, which on AMD comes from the request
// alone (as in a cluster).
func TestEveryGPUTestInAShippedSuiteGetsTheGPUs(t *testing.T) {
	var files []string
	for _, g := range []string{
		"../../config/samples/*.yaml",
		"../../cmd/burnin/testdata/profiles/*.yaml",
		"../../cmd/burnin/testdata/predicted/*.yaml",
	} {
		m, err := filepath.Glob(g)
		if err != nil || len(m) == 0 {
			t.Fatalf("%s: no files (%v)", g, err)
		}
		files = append(files, m...)
	}
	sort.Strings(files)
	checked := map[string]int{}
	for _, f := range files {
		for _, st := range shippedTests(t, f) {
			kind, spec := st.spec.Kind, st.spec
			if !nvidiaInjectedKinds[kind] && !rocmKind(t, kind) {
				continue
			}
			vendor := "nvidia"
			if amdOnly(spec) {
				vendor = "amd"
			}
			p := Plan{Node: "n1", Vendors: []string{vendor}}
			rs, err := Translate(p, PlannedTest{Name: st.name, Spec: spec})
			if err != nil {
				t.Errorf("%s %s (%s) on an %s host: %v", f, st.name, kind, vendor, err)
				continue
			}
			checked[filepath.Dir(f)]++
			if vendor == "amd" {
				if rs.GPUAccess != GPUAMD {
					t.Errorf("%s %s (%s) on an AMD host is launched with no AMD device: request amd.com/gpu", f, st.name, kind)
				}
				continue
			}
			for style, want := range map[GPUFlagStyle]string{
				GPUFlagDockerNative: " --gpus all ",
				GPUFlagCDI:          " --device nvidia.com/gpu=all ",
			} {
				cmd := " " + strings.Join((&CLIRuntime{Binary: "docker", GPUFlagStyle: style}).args(rs, "burnin-x"), " ") + " "
				if !strings.Contains(cmd, want) {
					t.Errorf("%s %s (%s) on an NVIDIA host is launched with no GPU (%s):\n%s", f, st.name, kind, style, cmd)
				}
			}
		}
	}
	for _, dir := range []string{"../../config/samples", "../../cmd/burnin/testdata/profiles", "../../cmd/burnin/testdata/predicted"} {
		if checked[dir] == 0 {
			t.Errorf("%s: no GPU test was checked; this guard would pass on nothing", dir)
		}
	}
}

// rocmKind says the kind has an AMD image under runners/.
func rocmKind(t *testing.T, kind api.TestKind) bool {
	t.Helper()
	_, err := os.Stat(filepath.Join(runnersDir, string(kind)+"-rocm", "Dockerfile"))
	return err == nil
}

// The grant is the cluster's and no more: not on a host with no NVIDIA GPU,
// not for a kind whose image asks the runtime for nothing, and not in place of
// a request that already decided.
func TestTheInjectedNVIDIAGrantIsNoWiderThanTheClusters(t *testing.T) {
	burn := api.BurnInTestSpec{Kind: api.KindGPUBurn, Scope: api.ScopeNode, Runner: &api.RunnerSpec{Image: "site/gpu-burn:v1"}}
	for _, vendors := range [][]string{nil, {"amd"}} {
		rs, err := Translate(Plan{Node: "n1", Vendors: vendors}, PlannedTest{Name: "burn", Spec: burn})
		if err != nil {
			t.Fatal(err)
		}
		if rs.GPUAccess != GPUNone {
			t.Errorf("request-free gpu-burn on %v got %q; an AMD image has no injection path, so it gets what it requests", vendors, rs.GPUAccess)
		}
	}
	rs, err := Translate(Plan{Node: "n1", Vendors: []string{"nvidia"}}, PlannedTest{Name: "burn", Spec: burn})
	if err != nil {
		t.Fatal(err)
	}
	if rs.GPUAccess != GPUNvidia {
		t.Errorf("request-free gpu-burn on an NVIDIA host got %q, want the NVIDIA grant its image asks a cluster for", rs.GPUAccess)
	}
	for _, kind := range []api.TestKind{api.KindTCPBaseline, api.KindMemoryStress, api.KindDiskIO} {
		rs, err := Translate(Plan{Node: "n1", Vendors: []string{"nvidia"}}, PlannedTest{Name: "x", Spec: api.BurnInTestSpec{Kind: kind, Scope: api.ScopeNode}})
		if err != nil {
			t.Fatal(err)
		}
		if rs.GPUAccess != GPUNone {
			t.Errorf("%s requested no device and opens none, and got %q", kind, rs.GPUAccess)
		}
	}
	custom := api.BurnInTestSpec{Kind: api.KindCustom, Scope: api.ScopeNode, Runner: &api.RunnerSpec{Image: "site/custom:v1"}}
	if rs, err := Translate(Plan{Node: "n1", Vendors: []string{"nvidia"}}, PlannedTest{Name: "c", Spec: custom}); err != nil || rs.GPUAccess != GPUNone {
		t.Errorf("a custom image is somebody else's and gets only what it requests: %q, %v", rs.GPUAccess, err)
	}
}
