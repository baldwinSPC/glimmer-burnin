package controller

import (
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	burninv1alpha1 "github.com/baldwinSPC/glimmer-burnin/api/v1alpha1"
	"github.com/baldwinSPC/glimmer-burnin/pkg/runner"
)

func diskSpec(kind burninv1alpha1.TestKind, env string, mounts ...burninv1alpha1.HostPathMount) *burninv1alpha1.BurnInTestSpec {
	return &burninv1alpha1.BurnInTestSpec{
		Kind: kind,
		Runner: &burninv1alpha1.RunnerSpec{
			HostPaths: mounts,
			Env:       []corev1.EnvVar{{Name: "DISK_IO_PATH", Value: env}},
		},
	}
}

func rwMount(host, mount string) burninv1alpha1.HostPathMount {
	f := false
	return burninv1alpha1.HostPathMount{Path: host, MountPath: mount, ReadOnly: &f}
}

// Only a directory a writable mount exposes and a *_PATH variable names is
// probed, a comma-separated value is each entry, and the host path is the
// mount's source plus the remainder.
func TestHostPathProbeTargets(t *testing.T) {
	ro := burninv1alpha1.HostPathMount{Path: "/mnt/ro", MountPath: "/mnt/ro"} // readOnly defaults to true
	tests := []struct {
		name string
		spec *burninv1alpha1.BurnInTestSpec
		want []string // host paths
	}{
		{"the mount itself", diskSpec("disk-io", "/data", rwMount("/mnt/scratch", "/data")), []string{"/mnt/scratch"}},
		{"a subdirectory of the mount", diskSpec("disk-io", "/data/run1", rwMount("/mnt/scratch", "/data")), []string{"/mnt/scratch/run1"}},
		{"a list", diskSpec("disk-io", "/a, /b/x", rwMount("/h/a", "/a"), rwMount("/h/b", "/b")), []string{"/h/a", "/h/b/x"}},
		{"a read-only mount", diskSpec("disk-io", "/mnt/ro", ro), nil},
		{"a sibling with a shared prefix", diskSpec("disk-io", "/datastore", rwMount("/mnt/scratch", "/data")), nil},
		{"no variable names it", diskSpec("disk-io", "", rwMount("/mnt/scratch", "/data")), nil},
		{"a device directory nothing names", &burninv1alpha1.BurnInTestSpec{Runner: &burninv1alpha1.RunnerSpec{
			HostPaths: []burninv1alpha1.HostPathMount{rwMount("/dev/infiniband", "/dev/infiniband")}}}, nil},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var got []string
			for _, p := range hostPathProbeTargets(tc.spec) {
				got = append(got, p.host)
			}
			if strings.Join(got, ",") != strings.Join(tc.want, ",") {
				t.Errorf("targets = %v, want %v", got, tc.want)
			}
		})
	}
}

// The probe is the pod's FIRST init container, runs as the runner's uid with
// nothing else, mounts the runner's own volume read-write, and is absent when
// there is nothing it could say.
func TestWithHostPathProbe(t *testing.T) {
	spec := diskSpec("disk-io", "/data", rwMount("/mnt/scratch", "/data"))
	pod := &corev1.Pod{Spec: corev1.PodSpec{InitContainers: []corev1.Container{{Name: "prepare-0"}}}}
	withHostPathProbe(pod, "registry.example/operator:v1", spec)

	if len(pod.Spec.InitContainers) != 2 || pod.Spec.InitContainers[0].Name != hostPathProbeContainer || pod.Spec.InitContainers[1].Name != "prepare-0" {
		t.Fatalf("init containers = %+v, want the probe first", pod.Spec.InitContainers)
	}
	c := pod.Spec.InitContainers[0]
	if c.Image != "registry.example/operator:v1" || strings.Join(append(c.Command, c.Args...), " ") != "/burnin hostpath-probe /data" {
		t.Errorf("command = %v %v image %s", c.Command, c.Args, c.Image)
	}
	sc := c.SecurityContext
	if sc == nil || *sc.RunAsUser != 65532 || *sc.RunAsGroup != 65532 || !*sc.RunAsNonRoot || *sc.AllowPrivilegeEscalation ||
		!*sc.ReadOnlyRootFilesystem || len(sc.Capabilities.Drop) != 1 || sc.Capabilities.Drop[0] != "ALL" {
		t.Errorf("security context = %+v", sc)
	}
	if len(c.VolumeMounts) != 1 || c.VolumeMounts[0].MountPath != "/data" || c.VolumeMounts[0].ReadOnly ||
		c.VolumeMounts[0].Name != hostPathVolumeName(0, "/data") {
		t.Errorf("mounts = %+v", c.VolumeMounts)
	}

	root := int64(0)
	asRoot := diskSpec("disk-io", "/data", rwMount("/mnt/scratch", "/data"))
	asRoot.Runner.RunAsUser = &root
	uid := int64(1234)
	asUID := diskSpec("custom", "/data", rwMount("/mnt/scratch", "/data"))
	asUID.Runner.RunAsUser = &uid
	for _, tc := range []struct {
		name  string
		image string
		spec  *burninv1alpha1.BurnInTestSpec
		want  int64 // the probe's uid; -1: no probe
	}{
		{"no probe image", "", spec, -1},
		{"a runner that is root", "img", asRoot, -1},
		{"a custom kind whose uid is its image's own", "img", diskSpec("custom", "/data", rwMount("/mnt/scratch", "/data")), -1},
		{"an explicit runAsUser", "img", asUID, 1234},
		{"nothing to write", "img", diskSpec("disk-io", "", rwMount("/mnt/scratch", "/data")), -1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := &corev1.Pod{}
			withHostPathProbe(p, tc.image, tc.spec)
			switch {
			case tc.want < 0 && len(p.Spec.InitContainers) != 0:
				t.Errorf("added %+v, want no probe", p.Spec.InitContainers)
			case tc.want >= 0 && (len(p.Spec.InitContainers) != 1 || *p.Spec.InitContainers[0].SecurityContext.RunAsUser != tc.want):
				t.Errorf("init containers = %+v, want a probe as uid %d", p.Spec.InitContainers, tc.want)
			}
		})
	}
}

// Only the probe's own failure code is a probe failure; an init container that
// died for another reason takes the generic path.
func TestHostPathProbeFailure(t *testing.T) {
	podWith := func(code int32, msg string) *corev1.Pod {
		return &corev1.Pod{Status: corev1.PodStatus{InitContainerStatuses: []corev1.ContainerStatus{{
			Name:  hostPathProbeContainer,
			State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: code, Message: msg}},
		}}}}
	}
	if d, ok := hostPathProbeFailure(podWith(runner.HostPathProbeExit, " /data: denied\n")); !ok || d != "/data: denied" {
		t.Errorf("probe exit = %q, %v", d, ok)
	}
	for _, code := range []int32{0, 1, 2, 137} {
		if _, ok := hostPathProbeFailure(podWith(code, "x")); ok {
			t.Errorf("exit %d read as an unwritable directory", code)
		}
	}
	other := podWith(runner.HostPathProbeExit, "x")
	other.Status.InitContainerStatuses[0].Name = "prepare-0"
	if _, ok := hostPathProbeFailure(other); ok {
		t.Error("another init container's exit 3 read as the probe's")
	}
	if _, ok := hostPathProbeFailure(&corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "p"}}); ok {
		t.Error("a pod with no init status read as a probe failure")
	}
}

// The message names the uid:gid, the host directory and the variable, and gives
// the same fix `burnin run` gives.
func TestHostPathNotWritableMessage(t *testing.T) {
	spec := diskSpec("disk-io", "/a,/b", rwMount("/h/a", "/a"), rwMount("/h/b", "/b"))
	msg := hostPathNotWritableMessage(spec, "/b: open /b/.p: permission denied")
	for _, want := range []string{hostPathNotWritable, "65532:65532", "/h/b (DISK_IO_PATH)", "permission denied",
		runner.WriteFixHint("65532:65532", "/h/b"), "fsGroup", "not retried"} {
		if !strings.Contains(msg, want) {
			t.Errorf("message %q lacks %q", msg, want)
		}
	}
	if strings.Contains(msg, "/h/a") {
		t.Errorf("message names a directory the probe did not fail on: %q", msg)
	}
	// A probe that names none reports every directory it checked.
	if all := hostPathNotWritableMessage(spec, ""); !strings.Contains(all, "/h/a") || !strings.Contains(all, "/h/b") {
		t.Errorf("message %q should name both directories", all)
	}
}
