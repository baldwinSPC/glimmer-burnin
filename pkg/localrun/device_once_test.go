package localrun

import (
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"

	api "github.com/baldwinSPC/glimmer-burnin/api/v1alpha1"
)

func fakeDeviceNodes(t *testing.T, paths ...string) {
	t.Helper()
	restore := isDeviceNode
	t.Cleanup(func() { isDeviceNode = restore })
	isDeviceNode = func(p string) bool {
		for _, d := range paths {
			if p == d {
				return true
			}
		}
		return false
	}
}

// #986: Glimmer's host-health shape (privileged, root, a read-only /dev/kmsg
// host path, an NVIDIA GPU) names /dev/kmsg once. --privileged already creates
// it as a device node, and youki fails the create on the second one.
func TestPrivilegedHostHealthNamesKmsgOnce(t *testing.T) {
	fakeDeviceNodes(t, "/dev/kmsg")
	readOnly, root := true, int64(0)
	spec := api.BurnInTestSpec{
		Kind: api.KindHostHealth,
		Runner: &api.RunnerSpec{Image: "x:1", Privileged: true, RunAsUser: &root,
			HostPaths: []api.HostPathMount{{Path: "/dev/kmsg", MountPath: "/dev/kmsg", ReadOnly: &readOnly}}},
		Resources: corev1.ResourceRequirements{Limits: corev1.ResourceList{
			"nvidia.com/gpu": resource.MustParse("4"),
		}},
	}
	got, err := Translate(Plan{Node: "n1"}, PlannedTest{Name: "t", Spec: spec})
	if err != nil {
		t.Fatalf("Translate: %v", err)
	}
	args := strings.Join((&CLIRuntime{Binary: "nerdctl", GPUFlagStyle: GPUFlagCDI}).args(got, "burnin-test"), " ")
	if strings.Count(args, "/dev/kmsg") != 0 {
		t.Errorf("/dev/kmsg is named although --privileged creates it: %s", args)
	}
	for _, want := range []string{"--privileged", "--user 0", "--device nvidia.com/gpu=all"} {
		if !strings.Contains(args, want) {
			t.Errorf("args %q missing %q", args, want)
		}
	}
}

// Under --privileged an explicit host device grant names a node the runtime
// already creates; a mount of anything that is not a device node onto itself,
// and a mount onto another path, stay.
func TestPrivilegedDropsOnlyWhatTheRuntimeCreates(t *testing.T) {
	fakeDeviceNodes(t, "/dev/kmsg", "/dev/infiniband/uverbs0")
	got := strings.Join((&CLIRuntime{Binary: "nerdctl"}).args(RunSpec{
		Image: "i", Privileged: true,
		Devices: []string{"/dev/infiniband/uverbs0"},
		Mounts: []Mount{
			{Source: "/data", Target: "/data"},
			{Source: "/dev/kmsg", Target: "/host/kmsg", ReadOnly: true},
		},
	}, "n"), " ")
	if strings.Contains(got, "--device /dev/infiniband/uverbs0") {
		t.Errorf("explicit device grant kept under --privileged: %s", got)
	}
	for _, want := range []string{
		"--mount type=bind,source=/data,target=/data",
		"--mount type=bind,source=/dev/kmsg,target=/host/kmsg,readonly",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("args %q missing %q", got, want)
		}
	}
}

// Unprivileged, a path granted with --device is created by the runtime, so a
// mount of it onto itself is dropped and the grant stays. A device mounted
// without a grant is left as it was.
func TestGrantedDeviceIsNotAlsoMounted(t *testing.T) {
	fakeDeviceNodes(t, "/dev/kmsg", "/dev/null")
	got := strings.Join((&CLIRuntime{Binary: "nerdctl"}).args(RunSpec{
		Image:   "i",
		Devices: []string{"/dev/kmsg"},
		Mounts: []Mount{
			{Source: "/dev/kmsg", Target: "/dev/kmsg", ReadOnly: true},
			{Source: "/dev/null", Target: "/dev/null"},
		},
	}, "n"), " ")
	if strings.Count(got, "/dev/kmsg") != 1 || !strings.Contains(got, "--device /dev/kmsg") {
		t.Errorf("/dev/kmsg should appear once, as --device: %s", got)
	}
	if !strings.Contains(got, "--mount type=bind,source=/dev/null,target=/dev/null") {
		t.Errorf("an ungranted device mount was dropped: %s", got)
	}
}
