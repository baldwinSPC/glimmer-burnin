package localrun

import (
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"

	api "github.com/baldwinSPC/glimmer-burnin/api/v1alpha1"
)

// #771: a device that fell off the bus is still listed on it, and the runner
// cannot reach it. On bare metal, where the runner is handed every device, a
// Skip ("no accelerator") or a count below the bus's is contradicted by the
// machine itself and settles as Fail — never as "nothing judged".
func TestADeviceTheBusListsAndTheRunnerCannotReachIsAFail(t *testing.T) {
	gpuSpec := testSpec()
	gpuSpec.Resources.Limits = corev1.ResourceList{"nvidia.com/gpu": resource.MustParse("1")}
	boardSpec := testSpec()
	boardSpec.Resources.Limits = corev1.ResourceList{"nvidia.com/gpu": resource.MustParse("8")}
	twoSpec := testSpec()
	twoSpec.Resources.Limits = corev1.ResourceList{"nvidia.com/gpu": resource.MustParse("2")}

	rows := []struct {
		name  string
		bus   map[string]int
		spec  api.BurnInTestSpec
		exec  Execution
		want  api.RunPhase
		named bool
	}{
		{"a skip with one device on the bus fails", map[string]int{"nvidia": 1}, gpuSpec,
			exits(2, "THERMAL_SOAK_SKIP: no accelerator is visible\n"), api.RunFailed, true},
		{"seven of eight reachable fails a run the runner passed", map[string]int{"nvidia": 8}, boardSpec,
			exits(0, "device_count=7\ndevices_visible=7\nX_PASS\n"), api.RunFailed, true},
		{"every device reachable passes", map[string]int{"nvidia": 8}, boardSpec,
			exits(0, "device_count=8\ndevices_visible=8\nX_PASS\n"), api.RunPassed, false},
		// A test handed one card of eight (isolateGPUs) is not short seven.
		{"the one device a 1-GPU limit was handed passes", map[string]int{"nvidia": 8}, gpuSpec,
			exits(0, "device_count=1\ndevices_visible=1\nX_PASS\n"), api.RunPassed, false},
		{"one of the two a 2-GPU limit was handed fails", map[string]int{"nvidia": 8}, twoSpec,
			exits(0, "device_count=1\ndevices_visible=1\nX_PASS\n"), api.RunFailed, true},
		{"a skip on a host with no such device on the bus stays a skip", map[string]int{"amd": 8}, gpuSpec,
			exits(2, "THERMAL_SOAK_SKIP: no accelerator is visible\n"), api.RunSkipped, false},
		{"a skip from a test that asked for no accelerator stays a skip", map[string]int{"nvidia": 1}, testSpec(),
			exits(2, "CUSTOM_SKIP: n/a\n"), api.RunSkipped, false},
		{"an unknown bus changes nothing", nil, gpuSpec,
			exits(2, "THERMAL_SOAK_SKIP: no accelerator is visible\n"), api.RunSkipped, false},
		// compute-smoke's FP4 image on an H100: it opened device 0, read its
		// identity, and declared the part out of the test's scope. The bus
		// listing eight is no contradiction of that.
		{"an arch-scope skip after reading a device stays a skip", map[string]int{"nvidia": 8}, gpuSpec,
			exits(2, "gpu_name=NVIDIA H100 80GB HBM3\ncompute_cap=9.0\npci_bus_id=0000:18:00.0\n"+
				"FP4_GEMM_SKIP: this part reports compute capability 9.0\n"), api.RunSkipped, false},
		{"a skip naming a device count below the board's fails", map[string]int{"nvidia": 8}, boardSpec,
			exits(2, "pci_bus_id=0000:18:00.0\ndevices_visible=7\nX_SKIP: out of scope\n"), api.RunFailed, true},
		// The same arch-scope skip from a test handed one card of eight
		// (isolateGPUs): it reached the one it was handed, so it is a skip.
		{"an arch-scope skip from the one device a 1-GPU limit was handed stays a skip", map[string]int{"nvidia": 8}, gpuSpec,
			exits(2, "pci_bus_id=0000:18:00.0\ndevices_visible=1\nFP4_GEMM_SKIP: out of scope\n"), api.RunSkipped, false},
		{"a skip reaching one of the two a 2-GPU limit was handed fails", map[string]int{"nvidia": 8}, twoSpec,
			exits(2, "pci_bus_id=0000:18:00.0\ndevices_visible=1\nX_SKIP: out of scope\n"), api.RunFailed, true},
		{"a skip that saw zero devices fails even with identity", map[string]int{"nvidia": 8}, gpuSpec,
			exits(2, "gpu_name=x\ndevices_visible=0\nX_SKIP: none\n"), api.RunFailed, true},
		{"an error stays an error", map[string]int{"nvidia": 1}, gpuSpec,
			exits(3, "X_ERROR: broke\n"), api.RunError, false},
	}
	for _, r := range rows {
		t.Run(r.name, func(t *testing.T) {
			p := onePlan(PlannedTest{Name: "t", Spec: r.spec, Required: true}, 0)
			p.PCIAccelerators = r.bus
			got := runOne(t, p, &fakeRuntime{steps: []Execution{r.exec}})
			if got.Phase != r.want {
				t.Errorf("phase = %s, want %s (%s)", got.Phase, r.want, got.Message)
			}
			if named := strings.HasPrefix(got.Message, ReasonExpectedHardwareAbsent+":"); named != r.named {
				t.Errorf("message %q: names %s = %v, want %v", got.Message, ReasonExpectedHardwareAbsent, named, r.named)
			}
		})
	}
}
