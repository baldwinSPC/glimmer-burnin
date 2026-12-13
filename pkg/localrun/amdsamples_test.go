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
)

// amdSuiteTest is one BurnInTest, or one inline profile test, from a suite
// this project ships or generates.
type amdSuiteTest struct {
	file, name string
	spec       api.BurnInTestSpec
}

func amdSuiteTests(t *testing.T, path string) []amdSuiteTest {
	t.Helper()
	raw, err := os.ReadFile(path) // #nosec G304 -- a fixed glob in this repository
	if err != nil {
		t.Fatal(err)
	}
	var out []amdSuiteTest
	for _, doc := range strings.Split(string(raw), "\n---") {
		var meta struct {
			Kind string `json:"kind"`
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
			out = append(out, amdSuiteTest{path, bt.Name, bt.Spec})
		case "BurnInProfile":
			var bp api.BurnInProfile
			if err := yaml.Unmarshal([]byte(doc), &bp); err != nil {
				t.Fatalf("%s: %v", path, err)
			}
			for i, e := range bp.Spec.Tests {
				if e.Inline != nil {
					out = append(out, amdSuiteTest{path, fmt.Sprintf("%s/%d-%s", bp.Name, i, e.Inline.Kind), *e.Inline})
				}
			}
		}
	}
	return out
}

func requestsAMD(r *corev1.ResourceRequirements) bool {
	if r == nil {
		return false
	}
	for _, l := range []corev1.ResourceList{r.Limits, r.Requests} {
		for name := range l {
			if strings.HasPrefix(string(name), "amd.com/") {
				return true
			}
		}
	}
	return false
}

// runsOnAMD says a test is written to run on an AMD GPU: it names an AMD
// image or requests AMD devices, or it is a GPU kind (one with a -rocm runner)
// in a suite generated for an AMD platform.
//
// A sample whose spec.resources request another vendor's devices and whose
// AMD entry carries none (p2p-link-soak, vram-pattern: "on an AMD fleet,
// amd.com/gpu instead") is documented as edited before an AMD run, so it is
// not launched here as written.
func runsOnAMD(file string, s api.BurnInTestSpec) bool {
	if requestsAMD(&s.Resources) {
		return true
	}
	if s.Runner != nil {
		for _, v := range s.Runner.ImagesByVendor {
			if v.Vendor != "amd" {
				continue
			}
			if v.Resources == nil && requestsOtherVendor(s.Resources) {
				return false
			}
			return true
		}
	}
	generatedForAMD := filepath.Base(filepath.Dir(file)) == "profiles" && strings.HasPrefix(filepath.Base(file), "mi")
	_, err := os.Stat(filepath.Join("../../runners", string(s.Kind)+"-rocm", "Dockerfile"))
	return generatedForAMD && err == nil
}

func requestsOtherVendor(r corev1.ResourceRequirements) bool {
	for _, l := range []corev1.ResourceList{r.Limits, r.Requests} {
		for name := range l {
			if strings.Contains(string(name), "/") && !strings.HasPrefix(string(name), "amd.com/") {
				return true
			}
		}
	}
	return false
}

// TestEveryAMDTestInAShippedSuiteGetsTheGPUs launches every test the shipped
// samples and generated AMD profiles would run on an AMD GPU through Translate
// and the runtime's real argument builder, on an AMD host, and requires the AMD
// grant: /dev/kfd and render nodes. AMD has no driver-injection path in either
// dispatcher, so a test that requests no amd.com/gpu gets no device: mixed-
// fleet's gemm-sweep and power-swing AMD entries once launched with none, in a
// cluster and here.
func TestEveryAMDTestInAShippedSuiteGetsTheGPUs(t *testing.T) {
	var files []string
	for _, g := range []string{"../../config/samples/*.yaml", "../../cmd/burnin/testdata/profiles/*.yaml"} {
		m, err := filepath.Glob(g)
		if err != nil || len(m) == 0 {
			t.Fatalf("%s: no files (%v)", g, err)
		}
		files = append(files, m...)
	}
	sort.Strings(files)
	checked := map[string]int{}
	for _, f := range files {
		for _, st := range amdSuiteTests(t, f) {
			if !runsOnAMD(f, st.spec) {
				continue
			}
			p := Plan{Node: "n1", Vendors: []string{"amd"}, PCIAccelerators: map[string]int{"amd": 8}}
			rs, err := Translate(p, PlannedTest{Name: st.name, Spec: st.spec})
			if err != nil {
				t.Errorf("%s %s (%s) on an AMD host: %v", f, st.name, st.spec.Kind, err)
				continue
			}
			checked[filepath.Dir(f)]++
			args := " " + strings.Join((&CLIRuntime{Binary: "docker"}).args(rs, "burnin-x"), " ") + " "
			if rs.GPUAccess != GPUAMD || !strings.Contains(args, "/kfd ") {
				t.Errorf("%s %s (%s) on an AMD host is launched with no AMD device: request amd.com/gpu\n%s", f, st.name, st.spec.Kind, args)
			}
		}
	}
	for _, dir := range []string{"../../config/samples", "../../cmd/burnin/testdata/profiles"} {
		if checked[dir] == 0 {
			t.Errorf("%s: no AMD test was checked; this guard would pass on nothing", dir)
		}
	}
}
