package localrun

import (
	"os"
	"strings"
	"testing"
	"time"

	"sigs.k8s.io/yaml"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"

	api "github.com/baldwinSPC/glimmer-burnin/api/v1alpha1"
	"github.com/baldwinSPC/glimmer-burnin/pkg/plan"
	"github.com/baldwinSPC/glimmer-burnin/pkg/runnerimages"
)

// These assert the mirroring of podForTest. A test that gets /dev/kmsg
// read-only in a cluster must get /dev/kmsg read-only here, or the two
// dispatchers are measuring different things.

func ptrBool(b bool) *bool { return &b }

func hostPathType(t corev1.HostPathType) *corev1.HostPathType { return &t }

func TestAMountDefaultsToReadOnly(t *testing.T) {
	// readOnly is a pointer in the API precisely so "unset" is distinguishable
	// from "false", and a privilege grant's default has to fall towards the
	// harmless form.
	spec := api.BurnInTestSpec{
		Kind:   api.KindCustom,
		Runner: &api.RunnerSpec{Image: "x:1", HostPaths: []api.HostPathMount{{Path: "/dev/kmsg", MountPath: "/dev/kmsg"}}},
	}
	got, err := Translate(Plan{Node: "n1"}, PlannedTest{Name: "t", Spec: spec})
	if err != nil {
		t.Fatalf("Translate: %v", err)
	}
	if len(got.Mounts) != 1 || !got.Mounts[0].ReadOnly {
		t.Fatalf("mount = %+v, want read-only by default", got.Mounts)
	}

	// Explicit false is honoured, because that is a decision someone made.
	spec.Runner.HostPaths[0].ReadOnly = ptrBool(false)
	got, _ = Translate(Plan{Node: "n1"}, PlannedTest{Name: "t", Spec: spec})
	if got.Mounts[0].ReadOnly {
		t.Error("an explicit readOnly:false was overridden")
	}
}

func TestACharDeviceIsGrantedNotJustMounted(t *testing.T) {
	// Bind-mounting a device node is not enough: without the device cgroup
	// grant the container sees it and cannot open it, which reads as broken
	// hardware rather than a missing permission.
	spec := api.BurnInTestSpec{
		Kind: api.KindCustom,
		Runner: &api.RunnerSpec{Image: "x:1", HostPaths: []api.HostPathMount{
			{Path: "/dev/kmsg", MountPath: "/dev/kmsg", Type: hostPathType(corev1.HostPathCharDev)},
			{Path: "/var/log", MountPath: "/var/log", Type: hostPathType(corev1.HostPathDirectory)},
		}},
	}
	got, err := Translate(Plan{Node: "n1"}, PlannedTest{Name: "t", Spec: spec})
	if err != nil {
		t.Fatalf("Translate: %v", err)
	}
	if len(got.Devices) != 1 || got.Devices[0] != "/dev/kmsg" {
		t.Errorf("devices = %v, want only the character device", got.Devices)
	}
	if len(got.Mounts) != 2 {
		t.Errorf("both paths should still be mounted, got %d", len(got.Mounts))
	}
}

func TestAnRDMAMountRaisesMemlock(t *testing.T) {
	// There is no PodSpec field for RLIMIT_MEMLOCK at all, which is why the
	// fabric runners need a node-level containerd change in-cluster. Here it is
	// one flag — and the trigger is the declared mount rather than a list of
	// kinds, so a third-party fabric runner gets it too.
	spec := api.BurnInTestSpec{
		Kind:   api.KindCustom,
		Runner: &api.RunnerSpec{Image: "x:1", HostPaths: []api.HostPathMount{{Path: "/dev/infiniband", MountPath: "/dev/infiniband"}}},
	}
	got, _ := Translate(Plan{Node: "n1"}, PlannedTest{Name: "t", Spec: spec})
	if !got.UnlimitedMemlock {
		t.Error("a test declaring /dev/infiniband did not get memlock raised")
	}

	// A test that does not touch the verbs devices does not get the privilege.
	spec.Runner.HostPaths[0].Path = "/var/log"
	spec.Runner.HostPaths[0].MountPath = "/var/log"
	got, _ = Translate(Plan{Node: "n1"}, PlannedTest{Name: "t", Spec: spec})
	if got.UnlimitedMemlock {
		t.Error("memlock was raised for a test with no RDMA mount")
	}
}

func TestAcceleratorAccessComesFromTheResourceRequest(t *testing.T) {
	// The same thing a profile already writes to request a device in-cluster,
	// so one profile means the same thing on both paths.
	rows := []struct {
		resource corev1.ResourceName
		want     GPUAccess
	}{
		{"nvidia.com/gpu", GPUNvidia},
		{"amd.com/gpu", GPUAMD},
	}
	for _, r := range rows {
		spec := api.BurnInTestSpec{
			Kind:   api.KindCustom,
			Runner: &api.RunnerSpec{Image: "x:1"},
			Resources: corev1.ResourceRequirements{
				Limits: corev1.ResourceList{r.resource: resource.MustParse("1")},
			},
		}
		got, _ := Translate(Plan{Node: "n1"}, PlannedTest{Name: "t", Spec: spec})
		if got.GPUAccess != r.want {
			t.Errorf("%s: GPUAccess = %q, want %q", r.resource, got.GPUAccess, r.want)
		}
	}

	// A CPU-only test gets no device access at all — nothing is granted that
	// was not asked for.
	spec := api.BurnInTestSpec{Kind: api.KindCustom, Runner: &api.RunnerSpec{Image: "x:1"}}
	got, _ := Translate(Plan{Node: "n1"}, PlannedTest{Name: "t", Spec: spec})
	if got.GPUAccess != GPUNone {
		t.Errorf("a test requesting no device got %q", got.GPUAccess)
	}
}

func TestAProfileCannotOverrideTheContractsOwnVariables(t *testing.T) {
	// BURNIN_ROLE decides which end of a link a runner is. A profile able to
	// set it could make both ends the client, and the rendezvous would hang in
	// a way that reads as a fabric fault.
	spec := api.BurnInTestSpec{
		Kind:            api.KindCustom,
		DurationSeconds: 60,
		Runner: &api.RunnerSpec{Image: "x:1", Env: []corev1.EnvVar{
			{Name: "BURNIN_DURATION_SECONDS", Value: "1"},
			{Name: "BURNIN_ROLE", Value: "client"},
			{Name: "MY_OWN_KNOB", Value: "fine"},
		}},
	}
	got, _ := Translate(Plan{Node: "n1"}, PlannedTest{Name: "t", Spec: spec})

	if got.Env["BURNIN_DURATION_SECONDS"] != "60" {
		t.Errorf("a profile overrode the contract's duration: %q", got.Env["BURNIN_DURATION_SECONDS"])
	}
	if _, set := got.Env["BURNIN_ROLE"]; set {
		t.Error("a profile set BURNIN_ROLE")
	}
	if got.Env["MY_OWN_KNOB"] != "fine" {
		t.Error("a runner's own variable was dropped")
	}
}

func TestTheDeadlineMatchesTheOperatorsGrace(t *testing.T) {
	// A runner that would have been killed in-cluster is killed here on the
	// same schedule.
	spec := api.BurnInTestSpec{Kind: api.KindCustom, DurationSeconds: 300, Runner: &api.RunnerSpec{Image: "x:1"}}
	got, _ := Translate(Plan{Node: "n1"}, PlannedTest{Name: "t", Spec: spec})

	if want := (300 + time.Duration(plan.DefaultDeadlineGraceSeconds)) * time.Second; got.Timeout != want {
		t.Errorf("Timeout = %s, want %s (duration + the operator's grace)", got.Timeout, want)
	}

	// A test that declares no duration gets the operator's default.
	spec.DurationSeconds = 0
	got, _ = Translate(Plan{Node: "n1"}, PlannedTest{Name: "t", Spec: spec})
	if got.Env["BURNIN_DURATION_SECONDS"] != "600" {
		t.Errorf("default duration = %q, want 600", got.Env["BURNIN_DURATION_SECONDS"])
	}
}

// spec.deadlineGraceSeconds widens the container's timeout as it widens the
// operator's pod deadline, from the same pkg/plan helper.
func TestTheDeadlineHonoursAPerTestGrace(t *testing.T) {
	grace := int32(400)
	spec := api.BurnInTestSpec{
		Kind: api.KindCustom, DurationSeconds: 300, DeadlineGraceSeconds: &grace,
		Runner: &api.RunnerSpec{Image: "x:1"},
	}
	got, err := Translate(Plan{Node: "n1"}, PlannedTest{Name: "t", Spec: spec})
	if err != nil {
		t.Fatalf("Translate: %v", err)
	}
	if want := 700 * time.Second; got.Timeout != want {
		t.Errorf("Timeout = %s, want %s (duration + the test's own grace)", got.Timeout, want)
	}
}

// YAML no apiserver saw is refused here by the CRD's own bounds, before it
// burns, rather than sizing a deadline from it.
func TestAnOutOfRangeGraceIsRefused(t *testing.T) {
	for _, v := range []int32{-1, plan.MaxDeadlineGraceSeconds + 1} {
		grace := v
		spec := api.BurnInTestSpec{
			Kind: api.KindCustom, DurationSeconds: 300, DeadlineGraceSeconds: &grace,
			Runner: &api.RunnerSpec{Image: "x:1"},
		}
		_, err := Translate(Plan{Node: "n1"}, PlannedTest{Name: "t", Spec: spec})
		if err == nil || !strings.Contains(err.Error(), "deadlineGraceSeconds") {
			t.Errorf("deadlineGraceSeconds %d: err = %v, want a refusal", v, err)
		}
	}
}

// A segmented soak runs here as ONE execution of the whole duration, and that is
// a decision rather than an oversight.
//
// spec.soak exists so a cluster's own housekeeping — an eviction, a drain, a
// kubelet restart — costs one window instead of the week. None of that exists on
// a bare box, so segmenting here would buy nothing and add a restart the runtime
// never needed. The verdict stays comparable because the aggregation rules make
// N windows and one long window the same measurement: elapsedS sums, a floor
// keeps the worst reading, a ceiling the highest, and a lifetime total the last.
//
// It is asserted rather than assumed because the operator's own podForTest now
// sizes its pod from the SEGMENT, and a reader comparing the two dispatchers
// would otherwise have to guess whether this one had simply been forgotten.
func TestASegmentedSoakRunsAsOneLocalExecution(t *testing.T) {
	spec := api.BurnInTestSpec{
		Kind:            api.KindCustom,
		DurationSeconds: 3600,
		Soak:            &api.SoakSpec{SegmentSeconds: 900},
		Runner:          &api.RunnerSpec{Image: "x:1"},
	}
	got, err := Translate(Plan{Node: "n1"}, PlannedTest{Name: "t", Spec: spec})
	if err != nil {
		t.Fatalf("Translate: %v", err)
	}
	if got.Env["BURNIN_DURATION_SECONDS"] != "3600" {
		t.Errorf("BURNIN_DURATION_SECONDS = %q, want the whole soak — there is no cluster "+
			"here to survive", got.Env["BURNIN_DURATION_SECONDS"])
	}
	if want := (3600 + time.Duration(plan.DefaultDeadlineGraceSeconds)) * time.Second; got.Timeout != want {
		t.Errorf("Timeout = %s, want %s", got.Timeout, want)
	}
}

func TestImageResolutionFollowsTheOperatorsOrder(t *testing.T) {
	// Explicit image beats the default table, and a kind with neither is a
	// configuration error naming the field to set.
	spec := api.BurnInTestSpec{Kind: api.KindHostHealth, Runner: &api.RunnerSpec{Image: "mine:1"}}
	got, err := Translate(Plan{Node: "n1"}, PlannedTest{Name: "t", Spec: spec})
	if err != nil || got.Image != "mine:1" {
		t.Errorf("explicit image = %q (err %v), want mine:1", got.Image, err)
	}

	spec.Runner = nil
	got, err = Translate(Plan{Node: "n1"}, PlannedTest{Name: "t", Spec: spec})
	if err != nil || !strings.Contains(got.Image, "host-health") {
		t.Errorf("default image = %q (err %v), want the table's entry", got.Image, err)
	}

	_, err = Translate(Plan{Node: "n1"}, PlannedTest{Name: "t", Spec: api.BurnInTestSpec{Kind: api.TestKind("nope")}})
	if err == nil || !strings.Contains(err.Error(), "spec.runner.image") {
		t.Errorf("an unresolvable kind should say what to set, got %v", err)
	}
}

func TestTheCommandLineIsDeterministicAndCorrectPerRuntime(t *testing.T) {
	spec := RunSpec{
		Image:            "img:1",
		Env:              map[string]string{"B": "2", "A": "1"},
		Mounts:           []Mount{{Source: "/dev/kmsg", Target: "/dev/kmsg", ReadOnly: true}},
		Devices:          []string{"/dev/kmsg"},
		HostNetwork:      true,
		UnlimitedMemlock: true,
		GPUAccess:        GPUNvidia,
	}

	docker := (&CLIRuntime{Binary: "docker", GPUFlagStyle: GPUFlagDockerNative}).args(spec, "burnin-test")
	joined := strings.Join(docker, " ")
	for _, want := range []string{
		"run --name burnin-test", "--network host", "--ulimit memlock=-1:-1",
		"--gpus all", "--device /dev/kmsg",
		"-e A=1 -e B=2", // sorted, so the command is stable and readable
	} {
		if !strings.Contains(joined, want) {
			t.Errorf("docker args missing %q\ngot: %s", want, joined)
		}
	}
	// The grant creates the node, so the mount of it onto itself is not passed
	// as well: youki fails the create on the second node (#986).
	if strings.Contains(joined, "target=/dev/kmsg") {
		t.Errorf("/dev/kmsg is both granted and mounted\ngot: %s", joined)
	}

	// podman and nerdctl want the CDI form for accelerators.
	cdi := strings.Join((&CLIRuntime{Binary: "podman", GPUFlagStyle: GPUFlagCDI}).args(spec, "burnin-test"), " ")
	if !strings.Contains(cdi, "--device nvidia.com/gpu=all") {
		t.Errorf("CDI runtime did not use the CDI device form: %s", cdi)
	}
	if strings.Contains(cdi, "--gpus") {
		t.Error("CDI runtime used docker's --gpus flag")
	}

	// The image is last before the runner's own arguments, or the runtime would
	// read a flag as the image name.
	if docker[len(docker)-1] != "img:1" {
		t.Errorf("image is not the final argument: %v", docker[len(docker)-3:])
	}
}

// #535: the group list both dispatchers read becomes --group-add, one flag per
// gid, so a profile that opens /dev/kfd in-cluster opens it here too.
func TestSupplementalGroupsBecomeGroupAdd(t *testing.T) {
	spec := api.BurnInTestSpec{
		Kind:   api.KindClockProbe,
		Runner: &api.RunnerSpec{Image: "x:1", SupplementalGroups: []int64{992, 44}},
	}
	got, err := Translate(Plan{Node: "n1"}, PlannedTest{Name: "t", Spec: spec})
	if err != nil {
		t.Fatalf("Translate: %v", err)
	}
	args := strings.Join((&CLIRuntime{Binary: "podman"}).args(got, "burnin-test"), " ")
	if !strings.Contains(args, "--group-add 992 --group-add 44") {
		t.Errorf("supplementalGroups did not become --group-add: %s", args)
	}
}

// #567: the uid and the capabilities reach the container runtime, so the kmsg
// recipe (privileged + runAsUser: 0 + a CharDevice mount) means the same thing
// on bare metal as in-cluster. Unset stays unset: no --user, no --cap-add.
func TestRunAsUserAndCapabilitiesReachTheRuntime(t *testing.T) {
	uid := int64(0)
	spec := api.BurnInTestSpec{
		Kind: api.KindHostHealth,
		Runner: &api.RunnerSpec{Image: "x:1", RunAsUser: &uid,
			Capabilities: []api.Capability{api.CapabilitySYSLOG}},
	}
	got, err := Translate(Plan{Node: "n1"}, PlannedTest{Name: "t", Spec: spec})
	if err != nil {
		t.Fatalf("Translate: %v", err)
	}
	args := strings.Join((&CLIRuntime{Binary: "podman"}).args(got, "burnin-test"), " ")
	if !strings.Contains(args, "--user 0") || !strings.Contains(args, "--cap-add SYSLOG") {
		t.Errorf("runAsUser/capabilities did not reach the runtime: %s", args)
	}

	if strings.Contains(args, "--user 65532") {
		t.Errorf("the non-root default overrode an explicit runAsUser: %s", args)
	}

	// Unset: no root and no capability. A built-in kind gets the image's own
	// non-root uid stated explicitly, the bare-metal form of runAsNonRoot.
	spec.Runner.RunAsUser, spec.Runner.Capabilities = nil, nil
	got, _ = Translate(Plan{Node: "n1"}, PlannedTest{Name: "t", Spec: spec})
	args = strings.Join((&CLIRuntime{Binary: "podman"}).args(got, "burnin-test"), " ")
	if strings.Contains(args, "--user 0") || strings.Contains(args, "--cap-add") {
		t.Errorf("a test asking for no privilege got some: %s", args)
	}
	if !strings.Contains(args, "--user 65532:65532") {
		t.Errorf("a built-in kind did not get the non-root uid:gid: %s", args)
	}
}

// The operator's default pod hardening, on bare metal: the same per-kind table,
// as container-runtime flags.
func TestBurninRunConfinesLikeTheOperator(t *testing.T) {
	argsFor := func(t *testing.T, spec api.BurnInTestSpec) string {
		t.Helper()
		got, err := Translate(Plan{Node: "n1"}, PlannedTest{Name: "t", Spec: spec})
		if err != nil {
			t.Fatalf("Translate: %v", err)
		}
		return strings.Join((&CLIRuntime{Binary: "docker"}).args(got, "burnin-test"), " ")
	}
	for kind, posture := range runnerimages.Postures() {
		t.Run(string(kind), func(t *testing.T) {
			args := argsFor(t, api.BurnInTestSpec{Kind: kind, Runner: &api.RunnerSpec{Image: "x:1"}})
			for _, want := range []string{"--security-opt no-new-privileges", "--cap-drop ALL"} {
				if !strings.Contains(args, want) {
					t.Errorf("missing %q: %s", want, args)
				}
			}
			if got := strings.Contains(args, "--read-only"); got != posture.ReadOnlyRoot {
				t.Errorf("--read-only present = %v, table says %v: %s", got, posture.ReadOnlyRoot, args)
			}
			if got := strings.Contains(args, "--tmpfs /tmp"); got != posture.ReadOnlyRoot {
				t.Errorf("--tmpfs /tmp present = %v, want %v: %s", got, posture.ReadOnlyRoot, args)
			}
			if got := strings.Contains(args, "--user 65532:65532"); got != posture.NonRoot {
				t.Errorf("non-root --user present = %v, table says %v: %s", got, posture.NonRoot, args)
			}
			if strings.Contains(args, "unconfined") {
				t.Errorf("seccomp or apparmor disabled: %s", args)
			}
		})
	}

	t.Run("custom kind: no image assumption", func(t *testing.T) {
		args := argsFor(t, api.BurnInTestSpec{Kind: api.KindCustom, Runner: &api.RunnerSpec{Image: "busybox"}})
		if strings.Contains(args, "--user") || strings.Contains(args, "--read-only") {
			t.Errorf("a custom runner got an image assumption: %s", args)
		}
		if !strings.Contains(args, "--cap-drop ALL") || !strings.Contains(args, "no-new-privileges") {
			t.Errorf("a custom runner lost the image-independent confinement: %s", args)
		}
	})

	t.Run("privileged keeps escalation, as the apiserver requires", func(t *testing.T) {
		args := argsFor(t, api.BurnInTestSpec{Kind: api.KindHostHealth,
			Runner: &api.RunnerSpec{Image: "x:1", Privileged: true}})
		if strings.Contains(args, "no-new-privileges") {
			t.Errorf("privileged with no-new-privileges: %s", args)
		}
	})

	t.Run("cap-drop ALL precedes cap-add", func(t *testing.T) {
		uid := int64(0)
		args := argsFor(t, api.BurnInTestSpec{Kind: api.KindHostHealth, Runner: &api.RunnerSpec{
			Image: "x:1", RunAsUser: &uid, Capabilities: []api.Capability{api.CapabilitySYSLOG}}})
		if d, a := strings.Index(args, "--cap-drop ALL"), strings.Index(args, "--cap-add SYSLOG"); d < 0 || a < d {
			t.Errorf("want --cap-drop ALL then --cap-add SYSLOG: %s", args)
		}
	})

	t.Run("a declared /tmp mount replaces the tmpfs", func(t *testing.T) {
		args := argsFor(t, api.BurnInTestSpec{Kind: api.KindDiskIO, Runner: &api.RunnerSpec{
			Image: "x:1", HostPaths: []api.HostPathMount{{Path: "/var/lib/burnin", MountPath: "/tmp"}}}})
		if strings.Contains(args, "--tmpfs") {
			t.Errorf("tmpfs added over a declared /tmp mount: %s", args)
		}
	})
}

// Every character device inside a mounted DIRECTORY is granted, not just a
// hostPath declared CharDevice — issue #289.
//
// `/dev/infiniband` is a directory of devices, and this project's own
// pair-network-acceptance.yaml declares it as `type: Directory` because uverbs
// numbering is per-node and not symmetric across a cable. Bind-mounting it left
// uverbs0-3 visible and unopenable ("Operation not permitted"), so perftest
// reported "Couldn't get context for the device" and no fabric test could run on
// bare metal — while the identical BurnInTest worked in-cluster.
func TestCharDevicesInsideAMountedDirectoryAreGranted(t *testing.T) {
	dir := t.TempDir()
	restore := statDir
	t.Cleanup(func() { statDir = restore })
	statDir = func(p string) ([]os.DirEntry, error) {
		if p != "/dev/infiniband" {
			return nil, os.ErrNotExist
		}
		return []os.DirEntry{
			fakeEntry{name: "uverbs0", mode: os.ModeCharDevice},
			fakeEntry{name: "uverbs1", mode: os.ModeCharDevice},
			fakeEntry{name: "rdma_cm", mode: os.ModeCharDevice},
			fakeEntry{name: "by-ibdev", mode: os.ModeDir}, // a directory of symlinks
			fakeEntry{name: "notes.txt", mode: 0},         // an ordinary file
		}, nil
	}
	_ = dir

	dirType := corev1.HostPathDirectory
	spec, err := Translate(Plan{Node: "n1"}, PlannedTest{Spec: api.BurnInTestSpec{
		Kind:  api.KindIBWriteBW,
		Scope: api.ScopePair,
		Runner: &api.RunnerSpec{
			Image: "example.invalid/ib:v1",
			HostPaths: []api.HostPathMount{
				{Path: "/dev/infiniband", MountPath: "/dev/infiniband", Type: &dirType},
			},
		},
	}})
	if err != nil {
		t.Fatalf("Translate: %v", err)
	}

	got := map[string]bool{}
	for _, d := range spec.Devices {
		got[d] = true
	}
	for _, want := range []string{"/dev/infiniband/uverbs0", "/dev/infiniband/uverbs1", "/dev/infiniband/rdma_cm"} {
		if !got[want] {
			t.Errorf("%s was not granted: a bind mount makes a character device visible and leaves it "+
				"unopenable, so the runner reports a fabric fault for a permission problem (devices=%v)",
				want, spec.Devices)
		}
	}
	// A directory and an ordinary file are not devices and must not be granted.
	for _, unwanted := range []string{"/dev/infiniband/by-ibdev", "/dev/infiniband/notes.txt"} {
		if got[unwanted] {
			t.Errorf("%s was granted as a device", unwanted)
		}
	}
	// The bind mount itself is still there — the grant is in addition to it.
	if len(spec.Mounts) == 0 {
		t.Error("the directory is no longer bind-mounted")
	}
}

// fakeEntry is a minimal os.DirEntry for the seam above.
type fakeEntry struct {
	name string
	mode os.FileMode
}

func (f fakeEntry) Name() string               { return f.name }
func (f fakeEntry) IsDir() bool                { return f.mode.IsDir() }
func (f fakeEntry) Type() os.FileMode          { return f.mode }
func (f fakeEntry) Info() (os.FileInfo, error) { return fakeInfo{f}, nil }

type fakeInfo struct{ e fakeEntry }

func (i fakeInfo) Name() string       { return i.e.name }
func (i fakeInfo) Size() int64        { return 0 }
func (i fakeInfo) Mode() os.FileMode  { return i.e.mode }
func (i fakeInfo) ModTime() time.Time { return time.Time{} }
func (i fakeInfo) IsDir() bool        { return i.e.mode.IsDir() }
func (i fakeInfo) Sys() any           { return nil }

func TestVendorResourcesReachTheRuntime(t *testing.T) {
	raw, err := os.ReadFile("../../config/samples/mixed-fleet.yaml")
	if err != nil {
		t.Fatal(err)
	}
	var test api.BurnInTest
	if err := yaml.UnmarshalStrict(raw, &test); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		vendor, flag, value string
		style               GPUFlagStyle
	}{
		{"amd", "--device", "/dev/kfd", GPUFlagDockerNative},
		{"nvidia", "--gpus", "all", GPUFlagDockerNative},
		{"nvidia", "--device", "nvidia.com/gpu=all", GPUFlagCDI},
	} {
		spec, err := Translate(Plan{Vendors: []string{tc.vendor}}, PlannedTest{Spec: test.Spec})
		if err != nil {
			t.Fatal(err)
		}
		args := (&CLIRuntime{GPUFlagStyle: tc.style}).args(spec, "test")
		command := strings.Join(args, " ")
		// AMD's render nodes are the host's own (amdRenderNodes), so only
		// /dev/kfd is certain here; what matters is that neither vendor's
		// devices leak into the other's container.
		crossed := strings.Contains(command, "kfd")
		if tc.vendor == "amd" {
			crossed = strings.Contains(command, "--gpus") || strings.Contains(command, "nvidia.com/")
		}
		if !strings.Contains(command, tc.flag+" "+tc.value+" ") || crossed {
			t.Errorf("unexpected device arguments for %s: %v", tc.vendor, args)
		}
		defaultImage, err := runnerimages.Resolve(test.Spec.Kind, nil, tc.vendor)
		if err != nil || spec.Image != defaultImage {
			t.Errorf("image = %q, want %q: %v", spec.Image, defaultImage, err)
		}
	}
	test.Spec.Resources = corev1.ResourceRequirements{Requests: corev1.ResourceList{"amd.com/gpu": resource.MustParse("1")}, Limits: corev1.ResourceList{"nvidia.com/gpu": resource.MustParse("1")}}
	test.Spec.Runner = &api.RunnerSpec{Image: "site/both:v1"}
	if _, err := Translate(Plan{Vendors: []string{"nvidia", "amd"}}, PlannedTest{Spec: test.Spec}); err == nil {
		t.Fatal("bare-metal runtime chose one of two requested vendors")
	}
}

// --user comes from the per-kind table, never a blanket default, and a kind
// that needs root keeps it: an explicit runAsUser outranks the table on EVERY
// kind, including the three whose documented recipes run as root (dcgm-diag,
// host-health's kmsg recipe, the RDMA runners). One case per kind.
func TestUserFlagFollowsThePostureTablePerKind(t *testing.T) {
	kinds := runnerimages.Postures()
	kinds[api.KindCustom] = runnerimages.Posture{} // and the kind with no row
	for kind, posture := range kinds {
		t.Run(string(kind), func(t *testing.T) {
			args := func(runner *api.RunnerSpec) string {
				got, err := Translate(Plan{Node: "n1"}, PlannedTest{Name: "t", Spec: api.BurnInTestSpec{Kind: kind, Runner: runner}})
				if err != nil {
					t.Fatalf("Translate: %v", err)
				}
				return strings.Join((&CLIRuntime{Binary: "docker"}).args(got, "c"), " ")
			}

			def := args(&api.RunnerSpec{Image: "x:1"})
			if got := strings.Contains(def, "--user 65532:65532"); got != posture.NonRoot {
				t.Errorf("unset runAsUser: non-root --user present = %v, table says NonRoot=%v: %s", got, posture.NonRoot, def)
			}
			if !posture.NonRoot && strings.Contains(def, "--user") {
				t.Errorf("a kind the table does not mark NonRoot got a --user: %s", def)
			}

			root := int64(0)
			r := args(&api.RunnerSpec{Image: "x:1", RunAsUser: &root,
				Capabilities: []api.Capability{api.CapabilitySYSLOG}})
			if !strings.Contains(r, "--user 0 ") || strings.Contains(r, "65532") {
				t.Errorf("runAsUser: 0 must reach the runtime as root, untouched by the table: %s", r)
			}
			if !strings.Contains(r, "--cap-add SYSLOG") {
				t.Errorf("the named capability was lost: %s", r)
			}

			p := args(&api.RunnerSpec{Image: "x:1", Privileged: true, RunAsUser: &root})
			if !strings.Contains(p, "--privileged") || !strings.Contains(p, "--user 0 ") || strings.Contains(p, "no-new-privileges") {
				t.Errorf("the privileged-root recipe changed: %s", p)
			}
		})
	}
}
