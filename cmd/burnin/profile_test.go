package main

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"sigs.k8s.io/yaml"

	burninv1alpha1 "github.com/baldwinSPC/glimmer-burnin/api/v1alpha1"
	"github.com/baldwinSPC/glimmer-burnin/pkg/contract"
	"github.com/baldwinSPC/glimmer-burnin/pkg/verdict"
)

// Golden files hold the generator's exact output, one per platform. They are
// checked in so a change to the catalog, the baseline-free gates or the
// generator shows up as a diff in review. Regenerate with UPDATE_GOLDEN=1.
func TestGeneratedProfilesMatchGolden(t *testing.T) {
	for _, name := range platformNames() {
		t.Run(name, func(t *testing.T) {
			got, err := generateProfiles(name, "", 0)
			if err != nil {
				t.Fatal(err)
			}
			path := filepath.Join("testdata", "profiles", name+".yaml")
			if os.Getenv("UPDATE_GOLDEN") != "" {
				if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, got, 0o644); err != nil {
					t.Fatal(err)
				}
			}
			want, err := os.ReadFile(path)
			if err != nil {
				t.Fatalf("%v (run with UPDATE_GOLDEN=1)", err)
			}
			if string(want) != string(got) {
				t.Errorf("%s differs from the generator's output; regenerate with UPDATE_GOLDEN=1 and review the diff", path)
			}
		})
	}
}

func TestGeneratedProfilesAreSoundAndMarked(t *testing.T) {
	for _, name := range platformNames() {
		out, err := generateProfiles(name, "", 0)
		if err != nil {
			t.Fatal(err)
		}
		docs := strings.Split(string(out), "---\n")
		if len(docs) != 3 {
			t.Fatalf("%s: %d documents, want acceptance, extended, soak", name, len(docs))
		}
		for _, d := range docs {
			var p burninv1alpha1.BurnInProfile
			if err := yaml.UnmarshalStrict([]byte(d), &p); err != nil {
				t.Fatalf("%s: %v", name, err)
			}
			if p.Annotations[annProvenance()] != "generated" {
				t.Errorf("%s/%s: provenance annotation missing", name, p.Name)
			}
			for _, pt := range p.Spec.Tests {
				if problems := verdict.ValidateThresholdsForKind(pt.Inline.Kind, pt.Inline.Thresholds); len(problems) != 0 {
					t.Errorf("%s/%s %s: %v", name, p.Name, pt.Inline.Kind, problems)
				}
			}
		}
	}
}

func TestGenerateDeviceCountsAndResources(t *testing.T) {
	check := func(name string, wantGPUs, res string) {
		t.Helper()
		out, err := generateProfiles(name, "acceptance", 0)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(out), res+": \""+wantGPUs+"\"") || !strings.Contains(string(out), "value: \""+wantGPUs+"\"") {
			t.Errorf("%s: want %s %s and deviceCount %s in\n%s", name, res, wantGPUs, wantGPUs, out)
		}
	}
	check("hgx-h100", "8", "nvidia.com/gpu")
	check("gb200-nvl72", "4", "nvidia.com/gpu") // a compute tray, not the rack
	check("rtx-6000-ada", "1", "nvidia.com/gpu")
	check("mi300x-8", "8", "amd.com/gpu")
}

func TestGenerateRefusesWhatItCannotBack(t *testing.T) {
	for _, name := range []string{"", "helios", "nope"} {
		if _, err := generateProfiles(name, "", 0); err == nil {
			t.Errorf("%q: want an error", name)
		}
	}
	if _, err := generateProfiles("hgx-h100", "bogus", 0); err == nil {
		t.Error("bogus --profile accepted")
	}
}

// The guides are generated from the same data and committed under docs/platforms.
func TestGeneratedGuidesMatchCommitted(t *testing.T) {
	for _, name := range platformNames() {
		got, err := generateGuide(name, "", 0)
		if err != nil {
			t.Fatal(err)
		}
		path := filepath.Join("..", "..", "docs", "platforms", name+".md")
		if os.Getenv("UPDATE_GOLDEN") != "" {
			if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, got, 0o644); err != nil {
				t.Fatal(err)
			}
		}
		want, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("%v (run with UPDATE_GOLDEN=1)", err)
		}
		if string(want) != string(got) {
			t.Errorf("%s differs from the generator's output; regenerate with UPDATE_GOLDEN=1", path)
		}
	}
}

func TestExtendedProfileLeavesHostMemorySizeToTheRunner(t *testing.T) {
	out, err := generateProfiles("hgx-h100", "extended", 0)
	if err != nil {
		t.Fatal(err)
	}
	s := string(out)
	if !strings.Contains(s, "kind: memory-stress") || !strings.Contains(s, "memoryErrors") {
		t.Errorf("extended profile lacks the host-memory test:\n%s", s)
	}
	if strings.Contains(s, "BURNIN_MEMORY_MB") {
		t.Error("the generator must not size host memory from device memory")
	}
}

// TestGeneratedHostHealthCanReadTheKernelLog: every generated profile gates
// host-health's xidEvents as Required, and the runner omits the metric when it
// cannot read the kernel log. Each generated host-health test must therefore
// carry the /dev/kmsg grant, or it fails closed on a healthy node.
func TestGeneratedHostHealthCanReadTheKernelLog(t *testing.T) {
	for _, name := range platformNames() {
		out, err := generateProfiles(name, "", 0)
		if err != nil {
			t.Fatal(err)
		}
		for _, d := range strings.Split(string(out), "---\n") {
			var p burninv1alpha1.BurnInProfile
			if err := yaml.UnmarshalStrict([]byte(d), &p); err != nil {
				t.Fatalf("%s: %v", name, err)
			}
			for i, pt := range p.Spec.Tests {
				spec := pt.Inline
				if spec.Kind != "host-health" {
					continue
				}
				gatesXid := false
				for _, th := range spec.Thresholds {
					if th.Metric == "xidEvents" {
						gatesXid = true
					}
				}
				if !gatesXid {
					continue
				}
				r := spec.Runner
				ok := r != nil && r.Privileged && r.RunAsUser != nil && *r.RunAsUser == 0
				mounted := false
				if r != nil {
					for _, m := range r.HostPaths {
						if m.Path == "/dev/kmsg" && m.MountPath == "/dev/kmsg" && m.Type != nil && *m.Type == "CharDevice" {
							mounted = true
						}
					}
				}
				if !ok || !mounted {
					t.Errorf("%s/%s test %d: host-health gates xidEvents without the /dev/kmsg grant (privileged, runAsUser 0, the CharDevice mount)", name, p.Name, i)
				}
			}
		}
	}
}

// #1148: --no-host-ecc is the explicit way for a non-ECC site to drop the
// memory-stress DIMM ECC gate, which otherwise fails closed on a host with no
// EDAC driver. It drops that gate alone, and the profile says it did.
func TestNoHostECCDropsOnlyTheECCGateAndSaysSo(t *testing.T) {
	gates := func(out []byte) (metrics []string, ann string) {
		t.Helper()
		var p burninv1alpha1.BurnInProfile
		if err := yaml.UnmarshalStrict(out[strings.Index(string(out), "apiVersion"):], &p); err != nil {
			t.Fatal(err)
		}
		for _, pt := range p.Spec.Tests {
			if pt.Inline.Kind == contract.KindMemoryStress {
				for _, th := range pt.Inline.Thresholds {
					metrics = append(metrics, th.Metric)
				}
			}
		}
		return metrics, p.Annotations[annHostECC()]
	}
	def, err := generateProfiles("rtx-pro-6000", "extended", 0)
	if err != nil {
		t.Fatal(err)
	}
	opt, err := generateProfilesWith("rtx-pro-6000", "extended", 0, genOptions{noHostECC: true})
	if err != nil {
		t.Fatal(err)
	}
	withECC, defAnn := gates(def)
	without, optAnn := gates(opt)
	if !slices.Contains(withECC, verdict.HostECCMetric) || defAnn != "" {
		t.Errorf("default: gates %v, annotation %q; want %s gated and no annotation", withECC, defAnn, verdict.HostECCMetric)
	}
	if slices.Contains(without, verdict.HostECCMetric) || len(without) != len(withECC)-1 {
		t.Errorf("--no-host-ecc: gates %v; want exactly %v minus %s", without, withECC, verdict.HostECCMetric)
	}
	if !strings.Contains(optAnn, "not judged") {
		t.Errorf("--no-host-ecc: annotation %q; want it to say host ECC is not judged", optAnn)
	}
}

// Every generated profile, of every platform and kind, carries the per-class
// degraded-PCIe-link gates once fingerprint-probe can be resolved, with the
// read-only /sys mount the probe needs and no GPU request. Generated here as
// if the image were published; hack/refdocs holds the committed goldens to the
// same rule against the real image table.
func TestEveryGeneratedProfileCarriesThePCIeLinkGates(t *testing.T) {
	saved := pcieLinkProbeAvailable
	pcieLinkProbeAvailable = func() bool { return true }
	t.Cleanup(func() { pcieLinkProbeAvailable = saved })
	want := verdict.PCIeLinkGates()
	if len(want) != 6 {
		t.Fatalf("PCIeLinkGates has %d gates, want degraded and unknown for GPU, NIC and NVMe", len(want))
	}
	for _, name := range platformNames() {
		out, err := generateProfiles(name, "", 0)
		if err != nil {
			t.Fatal(err)
		}
		for _, d := range strings.Split(string(out), "---\n") {
			var p burninv1alpha1.BurnInProfile
			if err := yaml.UnmarshalStrict([]byte(d), &p); err != nil {
				t.Fatalf("%s: %v", name, err)
			}
			var probe *burninv1alpha1.BurnInTestSpec
			for _, pt := range p.Spec.Tests {
				if pt.Inline.Kind == contract.KindFingerprintProbe {
					probe = pt.Inline
				}
			}
			if probe == nil {
				t.Errorf("%s/%s: no fingerprint-probe test", name, p.Name)
				continue
			}
			for _, w := range want {
				if !slices.ContainsFunc(probe.Thresholds, func(th contract.Threshold) bool {
					return th.Metric == w.Metric && th.Comparison == w.Comparison && th.Value == w.Value &&
						th.Applicability != contract.RequiredIfMeasurable
				}) {
					t.Errorf("%s/%s: fingerprint-probe does not gate %s %s %s, Required", name, p.Name, w.Metric, w.Comparison, w.Value)
				}
			}
			if problems := verdict.ValidateThresholdsForKind(probe.Kind, probe.Thresholds); len(problems) != 0 {
				t.Errorf("%s/%s: %v", name, p.Name, problems)
			}
			r := probe.Runner
			if r == nil || len(r.HostPaths) != 1 || r.HostPaths[0].Path != "/sys" || r.HostPaths[0].MountPath != "/host/sys" ||
				r.HostPaths[0].ReadOnly == nil || !*r.HostPaths[0].ReadOnly || r.Privileged {
				t.Errorf("%s/%s: fingerprint-probe runner %+v, want only /sys read-only at /host/sys", name, p.Name, r)
			}
			if len(probe.Resources.Limits) != 0 {
				t.Errorf("%s/%s: fingerprint-probe requests %v; it uses no device", name, p.Name, probe.Resources.Limits)
			}
		}
	}
}
