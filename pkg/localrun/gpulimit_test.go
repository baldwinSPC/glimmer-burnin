package localrun

import (
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"

	api "github.com/baldwinSPC/glimmer-burnin/api/v1alpha1"
)

// The first 4-GPU bare-metal run: a clockprobe test limited to one GPU was
// launched with --gpus all and folded all four devices into one row. In a
// cluster the same test gets exactly one device. These go through Translate
// and the runtime's real argument builder, which is the whole launch path.
func TestAGPULimitBelowTheBoardIsolatesThatManyDevices(t *testing.T) {
	limited := func(res string, n string) api.BurnInTestSpec {
		return api.BurnInTestSpec{
			Kind:      api.KindClockProbe,
			Runner:    &api.RunnerSpec{Image: "x:1"},
			Resources: corev1.ResourceRequirements{Limits: corev1.ResourceList{corev1.ResourceName(res): resource.MustParse(n)}},
		}
	}
	rows := []struct {
		name    string
		spec    api.BurnInTestSpec
		bus     map[string]int
		style   GPUFlagStyle
		want    []string
		notWant []string
		budget  string // BURNIN_RESOURCE_LIMITS, "" for unset
	}{
		{"one of four, docker", limited("nvidia.com/gpu", "1"), map[string]int{"nvidia": 4}, GPUFlagDockerNative,
			[]string{"--gpus device=0 "}, []string{"--gpus all"}, "nvidia.com/gpu=1"},
		{"two of four, docker", limited("nvidia.com/gpu", "2"), map[string]int{"nvidia": 4}, GPUFlagDockerNative,
			[]string{`--gpus "device=0,1" `}, []string{"--gpus all"}, "nvidia.com/gpu=2"},
		{"two of four, CDI", limited("nvidia.com/gpu", "2"), map[string]int{"nvidia": 4}, GPUFlagCDI,
			[]string{"--device nvidia.com/gpu=0 --device nvidia.com/gpu=1 "}, []string{"gpu=all", "--device nvidia.com/gpu=2"}, "nvidia.com/gpu=2"},
		{"the whole board is the board", limited("nvidia.com/gpu", "4"), map[string]int{"nvidia": 4}, GPUFlagDockerNative,
			[]string{"--gpus all"}, []string{"device="}, ""},
		{"more than the board is the board", limited("nvidia.com/gpu", "8"), map[string]int{"nvidia": 4}, GPUFlagDockerNative,
			[]string{"--gpus all"}, []string{"device="}, ""},
		{"an unknown bus isolates nothing", limited("nvidia.com/gpu", "1"), nil, GPUFlagDockerNative,
			[]string{"--gpus all"}, []string{"device="}, ""},
		{"a MIG slice is not a device count", limited("nvidia.com/mig-1g.5gb", "1"), map[string]int{"nvidia": 4}, GPUFlagDockerNative,
			[]string{"--gpus all"}, []string{"device="}, ""},
		// AMD's devices are passed as nodes and not isolated here; the budget
		// makes the runner refuse to fold devices it was not handed.
		{"AMD below the board carries the budget", limited("amd.com/gpu", "1"), map[string]int{"amd": 8}, GPUFlagDockerNative,
			[]string{"--device /dev/kfd"}, []string{"--gpus"}, "amd.com/gpu=1"},
	}
	for _, r := range rows {
		t.Run(r.name, func(t *testing.T) {
			vendor := "nvidia"
			if _, amd := r.spec.Resources.Limits["amd.com/gpu"]; amd {
				vendor = "amd"
			}
			p := Plan{Node: "n1", Vendors: []string{vendor}, PCIAccelerators: r.bus}
			spec, err := Translate(p, PlannedTest{Name: "t", Spec: r.spec})
			if err != nil {
				t.Fatalf("Translate: %v", err)
			}
			args := strings.Join((&CLIRuntime{Binary: "docker", GPUFlagStyle: r.style}).args(spec, "burnin-t"), " ") + " "
			for _, w := range r.want {
				if !strings.Contains(args, w) {
					t.Errorf("args missing %q:\n%s", w, args)
				}
			}
			for _, w := range r.notWant {
				if strings.Contains(args, w) {
					t.Errorf("args contain %q:\n%s", w, args)
				}
			}
			got, set := spec.Env["BURNIN_RESOURCE_LIMITS"]
			if got != r.budget || set != (r.budget != "") {
				t.Errorf("BURNIN_RESOURCE_LIMITS = %q (set %v), want %q", got, set, r.budget)
			}
			if r.budget != "" && !strings.Contains(args, "-e BURNIN_RESOURCE_LIMITS="+r.budget+" ") {
				t.Errorf("the budget is not passed to the container:\n%s", args)
			}
		})
	}
}

// A profile cannot hand itself a budget: the reserved variable is dropped
// from spec.runner.env and the dispatcher's own value is the one passed.
func TestAProfileCannotOverrideTheIsolatedBudget(t *testing.T) {
	spec := api.BurnInTestSpec{
		Kind: api.KindClockProbe,
		Runner: &api.RunnerSpec{Image: "x:1", Env: []corev1.EnvVar{
			{Name: "BURNIN_RESOURCE_LIMITS", Value: "nvidia.com/gpu=4"}}},
		Resources: corev1.ResourceRequirements{Limits: corev1.ResourceList{"nvidia.com/gpu": resource.MustParse("1")}},
	}
	got, err := Translate(Plan{Node: "n1", Vendors: []string{"nvidia"}, PCIAccelerators: map[string]int{"nvidia": 4}},
		PlannedTest{Name: "t", Spec: spec})
	if err != nil {
		t.Fatal(err)
	}
	if v := got.Env["BURNIN_RESOURCE_LIMITS"]; v != "nvidia.com/gpu=1" {
		t.Errorf("BURNIN_RESOURCE_LIMITS = %q, want the limit's own nvidia.com/gpu=1", v)
	}
}
