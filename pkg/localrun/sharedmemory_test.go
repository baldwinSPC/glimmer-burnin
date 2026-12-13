package localrun

import (
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/api/resource"

	api "github.com/baldwinSPC/glimmer-burnin/api/v1alpha1"
	"github.com/baldwinSPC/glimmer-burnin/pkg/runnerimages"
)

// shmArg is the --shm-size flag an 8 GiB /dev/shm is asked for with.
const shmArg = "--shm-size 8589934592"

func dockerArgs(t *testing.T, spec api.BurnInTestSpec) string {
	t.Helper()
	got, err := Translate(Plan{Node: "n1"}, PlannedTest{Name: "t", Spec: spec})
	if err != nil {
		t.Fatalf("Translate: %v", err)
	}
	return " " + strings.Join((&CLIRuntime{Binary: "docker"}).args(got, "c"), " ") + " "
}

// Docker, podman and nerdctl give a container a 64 MB /dev/shm, which NCCL's
// SHM transport fills during communicator setup on a four-GPU node ("failed to
// extend /dev/shm/nccl-... No space left on device"). Every kind the posture
// table marks SharedMemory is started with --shm-size, every other kind
// without it, and none with --ipc host.
func TestSharedMemoryKindsGetShmSize(t *testing.T) {
	for kind, posture := range runnerimages.Postures() {
		t.Run(string(kind), func(t *testing.T) {
			args := dockerArgs(t, api.BurnInTestSpec{Kind: kind, Runner: &api.RunnerSpec{Image: "x:1"}})
			if got := strings.Contains(args, " "+shmArg+" "); got != posture.SharedMemory {
				t.Errorf("%s present = %v, table says SharedMemory=%v: %s", shmArg, got, posture.SharedMemory, args)
			}
			if !posture.SharedMemory && strings.Contains(args, "--shm-size") {
				t.Errorf("a kind that does not use shared memory got --shm-size: %s", args)
			}
			if strings.Contains(args, "--ipc") {
				t.Errorf("--ipc set: a sized /dev/shm is all the runner needs: %s", args)
			}
		})
	}
	for _, kind := range []api.TestKind{api.KindNCCL, api.KindHPLMxP} {
		if !runnerimages.PostureFor(kind).SharedMemory {
			t.Errorf("%s runs ranks over shared memory and must be marked SharedMemory", kind)
		}
	}
}

func TestShmSizeIsConfigurable(t *testing.T) {
	size := resource.MustParse("16Gi")
	const want = " --shm-size 17179869184 "

	t.Run("an nccl test sets its own size", func(t *testing.T) {
		args := dockerArgs(t, api.BurnInTestSpec{Kind: api.KindNCCL,
			Runner: &api.RunnerSpec{Image: "x:1", SharedMemorySize: &size}})
		if !strings.Contains(args, want) || strings.Contains(args, shmArg) {
			t.Errorf("want only%s: %s", want, args)
		}
	})
	t.Run("a custom kind asks for one", func(t *testing.T) {
		args := dockerArgs(t, api.BurnInTestSpec{Kind: api.KindCustom,
			Runner: &api.RunnerSpec{Image: "x:1", SharedMemorySize: &size}})
		if !strings.Contains(args, want) {
			t.Errorf("want%s: %s", want, args)
		}
	})
	t.Run("a custom kind that does not ask gets none", func(t *testing.T) {
		args := dockerArgs(t, api.BurnInTestSpec{Kind: api.KindCustom, Runner: &api.RunnerSpec{Image: "x:1"}})
		if strings.Contains(args, "--shm-size") {
			t.Errorf("a custom kind got --shm-size it did not ask for: %s", args)
		}
	})
	t.Run("a declared /dev/shm mount is kept", func(t *testing.T) {
		args := dockerArgs(t, api.BurnInTestSpec{Kind: api.KindNCCL, Runner: &api.RunnerSpec{Image: "x:1",
			HostPaths: []api.HostPathMount{{Path: "/dev/shm", MountPath: "/dev/shm"}}}})
		if strings.Contains(args, "--shm-size") {
			t.Errorf("--shm-size beside a declared /dev/shm mount: %s", args)
		}
	})
	t.Run("podman and nerdctl get the same flag", func(t *testing.T) {
		got, err := Translate(Plan{Node: "n1"}, PlannedTest{Name: "t",
			Spec: api.BurnInTestSpec{Kind: api.KindNCCL, Runner: &api.RunnerSpec{Image: "x:1"}}})
		if err != nil {
			t.Fatal(err)
		}
		for _, bin := range []string{"podman", "nerdctl"} {
			args := " " + strings.Join((&CLIRuntime{Binary: bin, GPUFlagStyle: GPUFlagCDI}).args(got, "c"), " ") + " "
			if !strings.Contains(args, " "+shmArg+" ") {
				t.Errorf("%s: missing %s: %s", bin, shmArg, args)
			}
		}
	})
}
