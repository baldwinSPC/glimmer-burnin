package localrun

import (
	"os"
	"strings"
	"testing"

	"sigs.k8s.io/yaml"

	api "github.com/baldwinSPC/glimmer-burnin/api/v1alpha1"
)

// hostHealthSpecs reads every host-health test out of a multi-document YAML
// file, whether it is a standalone BurnInTest or inline in a BurnInProfile.
func hostHealthSpecs(t *testing.T, path string) []api.BurnInTestSpec {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var out []api.BurnInTestSpec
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
			out = append(out, bt.Spec)
		case "BurnInProfile":
			var bp api.BurnInProfile
			if err := yaml.Unmarshal([]byte(doc), &bp); err != nil {
				t.Fatalf("%s: %v", path, err)
			}
			for _, e := range bp.Spec.Tests {
				if e.Inline != nil {
					out = append(out, *e.Inline)
				}
			}
		}
	}
	var hh []api.BurnInTestSpec
	for _, s := range out {
		if s.Kind == api.KindHostHealth {
			hh = append(hh, s)
		}
	}
	if len(hh) == 0 {
		t.Fatalf("%s holds no host-health test; this guard would pass on nothing", path)
	}
	return hh
}

// host-health requests no accelerator in the shipped node-acceptance sample or
// in what `burnin profile generate` writes (resources: {}), and in a cluster it
// reads every NVIDIA GPU anyway, through its image's NVIDIA_VISIBLE_DEVICES=all.
// On bare metal docker and podman ignore that variable, so without a grant every
// host-fault-counters step on an NVIDIA host was an Error ("NVML could not
// read"). Both files go through Translate and the runtime's own argument
// builder, the path `burnin run` launches with.
func TestHostHealthFromTheShippedProfilesGetsNVMLOnAnNVIDIAHost(t *testing.T) {
	files := []string{
		"../../config/samples/node-acceptance.yaml",
		// The generator's output, held byte-identical to generateProfiles by
		// cmd/burnin's TestGeneratedProfilesMatchGolden.
		"../../cmd/burnin/testdata/profiles/rtx-pro-6000.yaml",
	}
	for _, f := range files {
		for _, spec := range hostHealthSpecs(t, f) {
			if len(spec.Resources.Limits)+len(spec.Resources.Requests) != 0 {
				t.Fatalf("%s: host-health now requests %v; this test is about the request-free form", f, spec.Resources)
			}
			// The RTX PRO 6000 host this was found on: four NVIDIA GPUs. Its
			// AMD integrated display GPU is not an accelerator, so pkg/hostinfo
			// lists NVIDIA alone (TestAnIntegratedDisplayGPUBesideNVIDIAIsNotAnAccelerator).
			for _, vendors := range [][]string{{"nvidia"}, {"nvidia", "nvidia", "nvidia", "nvidia"}} {
				rs, err := Translate(Plan{Node: "n1", Vendors: vendors}, PlannedTest{Name: "host-fault-counters", Spec: spec})
				if err != nil {
					t.Fatalf("%s %v: %v", f, vendors, err)
				}
				for style, want := range map[GPUFlagStyle]string{
					GPUFlagDockerNative: " --gpus all ",
					GPUFlagCDI:          " --device nvidia.com/gpu=all ",
				} {
					cmd := " " + strings.Join((&CLIRuntime{GPUFlagStyle: style}).args(rs, "hh"), " ") + " "
					if !strings.Contains(cmd, want) {
						t.Errorf("%s on %v with %s: host-health is launched without NVML access:\n%s", f, vendors, style, cmd)
					}
					if strings.Contains(cmd, "/dev/kfd") {
						t.Errorf("%s on %v: host-health was handed AMD compute nodes it never opens:\n%s", f, vendors, cmd)
					}
				}
			}
		}
	}
}

// Nothing is granted that the node cannot use: host-health on a host with no
// NVIDIA GPU gets no NVIDIA device (it reads AMD parts from sysfs), and a kind
// that is not a node-wide NVML reader still gets only what it requests.
func TestTheNVMLGrantIsHostHealthsAndNVIDIAsOnly(t *testing.T) {
	// An AMD host needs an image for its vendor; the built-in default is NVIDIA's.
	hh := api.BurnInTestSpec{Kind: api.KindHostHealth, Scope: api.ScopeNode, Runner: &api.RunnerSpec{Image: "site/host-health:v1"}}
	for _, vendors := range [][]string{nil, {"amd"}} {
		rs, err := Translate(Plan{Node: "n1", Vendors: vendors}, PlannedTest{Name: "hh", Spec: hh})
		if err != nil {
			t.Fatal(err)
		}
		if rs.GPUAccess != GPUNone {
			t.Errorf("host-health on %v got %q, want no device access", vendors, rs.GPUAccess)
		}
	}
	other := api.BurnInTestSpec{Kind: api.KindTCPBaseline, Scope: api.ScopeNode}
	rs, err := Translate(Plan{Node: "n1", Vendors: []string{"nvidia"}}, PlannedTest{Name: "tcp", Spec: other})
	if err != nil {
		t.Fatal(err)
	}
	if rs.GPUAccess != GPUNone {
		t.Errorf("tcp-baseline requested no device and got %q", rs.GPUAccess)
	}
}
