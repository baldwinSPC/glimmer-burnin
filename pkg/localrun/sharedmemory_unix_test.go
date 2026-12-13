//go:build unix

package localrun

import (
	"context"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"

	api "github.com/baldwinSPC/glimmer-burnin/api/v1alpha1"
)

// Through the whole launch path — plan, Translate, the engine, and the
// runtime's own command line as the runtime binary received it — an nccl
// test (NVIDIA, and an RCCL image on AMD) and an hpl-mxp test start with a
// sized /dev/shm, and a test that uses no shared memory does not.
func TestTheLaunchedContainerGetsShmSize(t *testing.T) {
	gpus := func(res corev1.ResourceName) corev1.ResourceRequirements {
		return corev1.ResourceRequirements{Limits: corev1.ResourceList{res: resource.MustParse("4")}}
	}
	for _, tc := range []struct {
		name   string
		vendor string
		spec   api.BurnInTestSpec
		want   bool
	}{
		{"nccl on nvidia", "nvidia", api.BurnInTestSpec{Kind: api.KindNCCL,
			Runner: &api.RunnerSpec{Image: "stub/nccl:1"}, Resources: gpus("nvidia.com/gpu")}, true},
		{"nccl with an rccl image on amd", "amd", api.BurnInTestSpec{Kind: api.KindNCCL,
			Runner:    &api.RunnerSpec{ImagesByVendor: []api.VendorImage{{Vendor: "amd", Image: "stub/nccl-rocm:1"}}},
			Resources: gpus("amd.com/gpu")}, true},
		{"hpl-mxp", "nvidia", api.BurnInTestSpec{Kind: api.KindHPLMxP,
			Runner: &api.RunnerSpec{Image: "stub/hpl-mxp:1"}, Resources: gpus("nvidia.com/gpu")}, true},
		{"memory-bw", "nvidia", api.BurnInTestSpec{Kind: api.KindMemoryBW,
			Runner: &api.RunnerSpec{Image: "stub/memory-bw:1"}, Resources: gpus("nvidia.com/gpu")}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newStubRuntime(t, 1, false)
			tc.spec.DurationSeconds = 1
			p := Plan{Node: "n1", Vendor: tc.vendor, Tests: []PlannedTest{{Name: "t", Spec: tc.spec}}}
			if _, err := Run(context.Background(), p, s.rt, Hooks{}); err != nil {
				t.Fatalf("Run: %v", err)
			}
			var run string
			for _, c := range s.calls(t) {
				if strings.HasPrefix(c, "run ") {
					run = " " + c + " "
				}
			}
			if run == "" {
				t.Fatalf("no container was started; calls: %q", s.calls(t))
			}
			if got := strings.Contains(run, " "+shmArg+" "); got != tc.want {
				t.Errorf("%s present = %v, want %v: %s", shmArg, got, tc.want, run)
			}
			if strings.Contains(run, "--ipc") {
				t.Errorf("--ipc set: %s", run)
			}
		})
	}
}
