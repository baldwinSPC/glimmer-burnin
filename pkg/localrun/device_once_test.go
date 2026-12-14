package localrun

import (
	"fmt"
	"os"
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

// fakeDirListing points the statDir seam at a fixed listing of one directory.
func fakeDirListing(t *testing.T, dir string, entries ...fakeEntry) {
	t.Helper()
	restore := statDir
	t.Cleanup(func() { statDir = restore })
	statDir = func(p string) ([]os.DirEntry, error) {
		if p != dir {
			return nil, os.ErrNotExist
		}
		out := make([]os.DirEntry, len(entries))
		for i, e := range entries {
			out[i] = e
		}
		return out, nil
	}
}

var infinibandListing = []fakeEntry{
	{name: "uverbs0", mode: os.ModeDevice | os.ModeCharDevice},
	{name: "uverbs1", mode: os.ModeDevice | os.ModeCharDevice},
	{name: "rdma_cm", mode: os.ModeDevice | os.ModeCharDevice},
	{name: "by-ibdev", mode: os.ModeDir},
	{name: "by-path", mode: os.ModeDir},
}

// #989: a mounted directory of devices plus --device for each child names
// every child twice. youki mounts the directory first, then mknods
// /dev/infiniband/uverbs0 into what is now the host's own directory, and fails
// the create on EEXIST. The children come only from --device; the directory's
// other entries (udev's symlink directories) are still bind-mounted.
func TestADeviceDirectoryIsNotMountedOverTheNodesTheRuntimeCreates(t *testing.T) {
	fakeDirListing(t, "/dev/infiniband", infinibandListing...)
	dirType := corev1.HostPathDirectory
	spec, err := Translate(Plan{Node: "n1"}, PlannedTest{Name: "t", Spec: api.BurnInTestSpec{
		Kind: api.KindIBWriteBW, Scope: api.ScopePair,
		Runner: &api.RunnerSpec{Image: "x:1", HostPaths: []api.HostPathMount{
			{Path: "/dev/infiniband", MountPath: "/dev/infiniband", Type: &dirType},
		}},
	}})
	if err != nil {
		t.Fatalf("Translate: %v", err)
	}
	args := strings.Join((&CLIRuntime{Binary: "docker"}).args(spec, "n"), " ")
	if strings.Contains(args, "source=/dev/infiniband,") {
		t.Errorf("the device directory is still bind-mounted over the nodes the runtime creates: %s", args)
	}
	for _, want := range []string{
		"--device /dev/infiniband/uverbs0",
		"--device /dev/infiniband/uverbs1",
		"--device /dev/infiniband/rdma_cm",
		"--mount type=bind,source=/dev/infiniband/by-ibdev,target=/dev/infiniband/by-ibdev,readonly",
		"--mount type=bind,source=/dev/infiniband/by-path,target=/dev/infiniband/by-path,readonly",
	} {
		if !strings.Contains(args, want) {
			t.Errorf("args missing %q: %s", want, args)
		}
	}
	for _, d := range []string{"uverbs0", "uverbs1", "rdma_cm"} {
		if strings.Contains(args, "source=/dev/infiniband/"+d) {
			t.Errorf("%s is bind-mounted as well as granted: %s", d, args)
		}
	}
	// The declared mount itself is unchanged, so the policy and preflight
	// checks still see what the profile asked for.
	if len(spec.Mounts) != 1 || spec.Mounts[0].Source != "/dev/infiniband" {
		t.Errorf("spec.Mounts = %+v, want the declared directory", spec.Mounts)
	}
}

// Under --privileged the runtime creates every host node, so the same split
// applies with no explicit grant.
func TestPrivilegedDeviceDirectoryIsSplitToo(t *testing.T) {
	fakeDirListing(t, "/dev/infiniband", infinibandListing...)
	fakeDeviceNodes(t, "/dev/infiniband/uverbs0", "/dev/infiniband/uverbs1", "/dev/infiniband/rdma_cm")
	args := strings.Join((&CLIRuntime{Binary: "docker"}).args(RunSpec{
		Image: "i", Privileged: true,
		Mounts: []Mount{{Source: "/dev/infiniband", Target: "/dev/infiniband", ReadOnly: true}},
	}, "n"), " ")
	if strings.Contains(args, "source=/dev/infiniband,") || strings.Contains(args, "uverbs0") {
		t.Errorf("privileged: the device directory or a node in it is mounted: %s", args)
	}
	if !strings.Contains(args, "source=/dev/infiniband/by-ibdev,target=/dev/infiniband/by-ibdev,readonly") {
		t.Errorf("privileged: the symlink directory was lost: %s", args)
	}
}

// A directory the runtime creates nothing in, a mount onto another path, and
// a grant in a subdirectory leave the declared mount as it was.
func TestOtherDirectoryMountsAreLeftAlone(t *testing.T) {
	fakeDirListing(t, "/dev/infiniband", infinibandListing...)
	cases := []RunSpec{
		{Image: "i", Mounts: []Mount{{Source: "/dev/infiniband", Target: "/dev/infiniband"}}},
		{Image: "i", Devices: []string{"/dev/infiniband/uverbs0"},
			Mounts: []Mount{{Source: "/dev/infiniband", Target: "/host/infiniband"}}},
		{Image: "i", Devices: []string{"/dev/infiniband/sub/uverbs0"},
			Mounts: []Mount{{Source: "/dev/infiniband", Target: "/dev/infiniband"}}},
		{Image: "i", Privileged: true, Mounts: []Mount{{Source: "/data", Target: "/data"}}},
	}
	for i, spec := range cases {
		got := expandDeviceDirMounts(spec, nil)
		if len(got) != 1 || got[0] != spec.Mounts[0] {
			t.Errorf("case %d: mounts = %+v, want %+v unchanged", i, got, spec.Mounts)
		}
	}
}

// A node the runtime does not create stays visible: a spec that grants only
// uverbs0 still gets uverbs1 and rdma_cm through per-entry mounts, and a block
// device (which Translate never grants) stays mounted.
func TestUngrantedNodesInADeviceDirectoryStayMounted(t *testing.T) {
	fakeDirListing(t, "/dev/infiniband", append(infinibandListing,
		fakeEntry{name: "blk0", mode: os.ModeDevice})...)
	args := strings.Join((&CLIRuntime{Binary: "docker"}).args(RunSpec{
		Image:   "i",
		Devices: []string{"/dev/infiniband/uverbs0"},
		Mounts:  []Mount{{Source: "/dev/infiniband", Target: "/dev/infiniband", ReadOnly: true}},
	}, "n"), " ")
	if strings.Contains(args, "source=/dev/infiniband/uverbs0") || !strings.Contains(args, "--device /dev/infiniband/uverbs0") {
		t.Errorf("uverbs0 should come only from --device: %s", args)
	}
	for _, d := range []string{"uverbs1", "rdma_cm", "blk0", "by-ibdev", "by-path"} {
		want := "--mount type=bind,source=/dev/infiniband/" + d + ",target=/dev/infiniband/" + d + ",readonly"
		if !strings.Contains(args, want) {
			t.Errorf("%s vanished: it was visible through the directory mount and the runtime does not create it: %s", d, args)
		}
	}
}

// A top-level symlink is never a bind source: Docker and Podman resolve the
// source on the host, so a link pointing outside the directory would expose
// whatever it names. It is dropped and logged, and the directory is still not
// mounted whole.
func TestASymlinkInADeviceDirectoryIsNeverABindSource(t *testing.T) {
	fakeDirListing(t, "/dev/infiniband", append(infinibandListing,
		fakeEntry{name: "escape", mode: os.ModeSymlink}, // -> /etc
		fakeEntry{name: "alias0", mode: os.ModeSymlink}, // -> uverbs0
	)...)
	var logged []string
	r := &CLIRuntime{Binary: "docker", Logf: func(f string, a ...any) { logged = append(logged, fmt.Sprintf(f, a...)) }}
	args := strings.Join(r.args(RunSpec{
		Image:   "i",
		Devices: []string{"/dev/infiniband/uverbs0", "/dev/infiniband/uverbs1", "/dev/infiniband/rdma_cm"},
		Mounts:  []Mount{{Source: "/dev/infiniband", Target: "/dev/infiniband"}},
	}, "n"), " ")
	for _, l := range []string{"escape", "alias0"} {
		if strings.Contains(args, "/dev/infiniband/"+l) {
			t.Errorf("symlink %s is a bind source: %s", l, args)
		}
	}
	if strings.Contains(args, "source=/dev/infiniband,") {
		t.Errorf("fell back to mounting the whole directory: %s", args)
	}
	if len(logged) != 2 || !strings.Contains(logged[0], "symlink") {
		t.Errorf("dropped symlinks were not logged: %q", logged)
	}
}
