//go:build unix

package localrun

import (
	"context"
	"errors"
	"os"
	"strings"
	"syscall"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"

	api "github.com/baldwinSPC/glimmer-burnin/api/v1alpha1"
)

// inspectingRuntime is fakeRuntime plus the image config and uid-mapping
// answers a real runtime gives.
type inspectingRuntime struct {
	*fakeRuntime
	user      string
	userErr   error
	remaps    bool
	inspected []string
}

func (r *inspectingRuntime) ImageUser(_ context.Context, image string) (string, error) {
	r.inspected = append(r.inspected, image)
	return r.user, r.userErr
}

func (r *inspectingRuntime) RemapsUIDs(context.Context) (bool, error) { return r.remaps, nil }

// scratchTest is a disk test writing under DISK_IO_PATH, mounted writable
// from dir, as config/samples/disk-io.yaml declares it.
func scratchTest(kind api.TestKind, dir string, readOnly bool, groups ...int64) PlannedTest {
	ro := readOnly
	directory := corev1.HostPathDirectory
	return PlannedTest{Name: "disk", Required: true, Spec: api.BurnInTestSpec{
		Kind: kind,
		Runner: &api.RunnerSpec{
			Image:              "example.invalid/disk-io:test",
			HostPaths:          []api.HostPathMount{{Path: dir, MountPath: "/mnt/scratch", ReadOnly: &ro, Type: &directory}},
			Env:                []corev1.EnvVar{{Name: "DISK_IO_PATH", Value: "/mnt/scratch"}},
			SupplementalGroups: groups,
		},
	}}
}

func scratchDir(t *testing.T, mode os.FileMode) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.Chmod(dir, mode); err != nil {
		t.Fatal(err)
	}
	return dir
}

// runScratch runs one test through Run's launch path and returns its
// result, the warnings it raised and how many containers started.
func runScratch(t *testing.T, pt PlannedTest, rt ContainerRuntime, fake *fakeRuntime) (TestResult, []string, int) {
	t.Helper()
	var warnings []string
	clock := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	rep, err := runWithClock(context.Background(), onePlan(pt, 0), rt,
		Hooks{OnWarning: func(_, m string) { warnings = append(warnings, m) }},
		func() time.Time { clock = clock.Add(time.Second); return clock })
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if len(rep.Results) != 1 {
		t.Fatalf("got %d results, want 1", len(rep.Results))
	}
	return rep.Results[0], warnings, fake.calls
}

func ran() *fakeRuntime { return &fakeRuntime{steps: []Execution{exits(0, "bytes=1\n")}} }

// #1134: a root-owned 0755 scratch directory is refused before the container
// starts, naming the uid and the fix.
func TestUnwritableScratchDirectoryIsRefusedBeforeLaunch(t *testing.T) {
	for _, tc := range []struct {
		name      string
		kind      api.TestKind
		user      string
		wantOwner string
		wantFrom  string
	}{
		// disk-io's posture runs it as 65532:65532 with --user; that flag,
		// not the image, is who the container is.
		{"disk-io under its non-root posture", api.KindDiskIO, "", "65532:65532", "--user"},
		{"disk-soak under its non-root posture", api.KindDiskSoak, "", "65532:65532", "--user"},
		// A kind with no posture runs as its image's USER, read from the
		// image config.
		{"a custom kind as its image's USER", api.KindCustom, "1234:2345", "1234:2345", "image's USER"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := scratchDir(t, 0o755)
			fake := ran()
			rt := &inspectingRuntime{fakeRuntime: fake, user: tc.user}
			res, warnings, calls := runScratch(t, scratchTest(tc.kind, dir, false), rt, fake)
			if calls != 0 {
				t.Errorf("%d container(s) started against a directory the runner cannot write", calls)
			}
			if res.Phase != api.RunError {
				t.Errorf("phase = %s, want Error", res.Phase)
			}
			for _, want := range []string{dir, "DISK_IO_PATH", tc.wantOwner, tc.wantFrom,
				"sudo chown " + tc.wantOwner + " " + dir, "supplementalGroups", "no container is started"} {
				if !strings.Contains(res.Message, want) {
					t.Errorf("message does not mention %q:\n%s", want, res.Message)
				}
			}
			if len(warnings) != 0 {
				t.Errorf("warnings beside a refusal: %q", warnings)
			}
			if tc.kind == api.KindCustom && len(rt.inspected) != 1 {
				t.Errorf("image config inspected %d times, want once", len(rt.inspected))
			}
		})
	}
}

func TestWritableOrUncheckableScratchDirectoryRuns(t *testing.T) {
	gidOf := func(t *testing.T, dir string) int64 {
		fi, err := os.Stat(dir)
		if err != nil {
			t.Fatal(err)
		}
		return int64(fi.Sys().(*syscall.Stat_t).Gid)
	}
	for _, tc := range []struct {
		name string
		// build returns the test and the runtime to run it on.
		build       func(t *testing.T, fake *fakeRuntime) (PlannedTest, ContainerRuntime)
		wantWarning string // "" means none
	}{
		{"world-writable", func(t *testing.T, f *fakeRuntime) (PlannedTest, ContainerRuntime) {
			return scratchTest(api.KindDiskIO, scratchDir(t, 0o777), false), &inspectingRuntime{fakeRuntime: f}
		}, ""},
		{"group-writable, group in supplementalGroups", func(t *testing.T, f *fakeRuntime) (PlannedTest, ContainerRuntime) {
			dir := scratchDir(t, 0o770)
			g := gidOf(t, dir)
			if g == 0 {
				t.Skip("the temp directory's group is root's; supplementalGroups refuses gid 0")
			}
			return scratchTest(api.KindDiskIO, dir, false, g), &inspectingRuntime{fakeRuntime: f}
		}, ""},
		{"image USER root", func(t *testing.T, f *fakeRuntime) (PlannedTest, ContainerRuntime) {
			return scratchTest(api.KindCustom, scratchDir(t, 0o755), false), &inspectingRuntime{fakeRuntime: f, user: ""}
		}, ""},
		{"read-only mount is not a scratch directory", func(t *testing.T, f *fakeRuntime) (PlannedTest, ContainerRuntime) {
			return scratchTest(api.KindDiskIO, scratchDir(t, 0o755), true), &inspectingRuntime{fakeRuntime: f}
		}, ""},
		{"image USER is a name", func(t *testing.T, f *fakeRuntime) (PlannedTest, ContainerRuntime) {
			return scratchTest(api.KindCustom, scratchDir(t, 0o755), false), &inspectingRuntime{fakeRuntime: f, user: "nonroot"}
		}, "a name"},
		{"image config unreadable", func(t *testing.T, f *fakeRuntime) (PlannedTest, ContainerRuntime) {
			return scratchTest(api.KindCustom, scratchDir(t, 0o755), false),
				&inspectingRuntime{fakeRuntime: f, userErr: errors.New("no such image")}
		}, "no such image"},
		{"runtime remaps uids", func(t *testing.T, f *fakeRuntime) (PlannedTest, ContainerRuntime) {
			return scratchTest(api.KindDiskIO, scratchDir(t, 0o755), false), &inspectingRuntime{fakeRuntime: f, remaps: true}
		}, "remaps"},
		{"runtime cannot be asked", func(t *testing.T, f *fakeRuntime) (PlannedTest, ContainerRuntime) {
			return scratchTest(api.KindDiskIO, scratchDir(t, 0o755), false), f
		}, "cannot say which uid"},
		{"group-writable, primary gid unknown", func(t *testing.T, f *fakeRuntime) (PlannedTest, ContainerRuntime) {
			return scratchTest(api.KindCustom, scratchDir(t, 0o775), false), &inspectingRuntime{fakeRuntime: f, user: "1234"}
		}, "primary gid is not known"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fake := ran()
			pt, rt := tc.build(t, fake)
			res, warnings, calls := runScratch(t, pt, rt, fake)
			if calls != 1 {
				t.Errorf("%d containers started, want 1 (message %q)", calls, res.Message)
			}
			switch {
			case tc.wantWarning == "" && len(warnings) != 0:
				t.Errorf("unexpected warnings: %q", warnings)
			case tc.wantWarning != "" && (len(warnings) != 1 || !strings.Contains(warnings[0], tc.wantWarning)):
				t.Errorf("warnings = %q, want one mentioning %q", warnings, tc.wantWarning)
			}
		})
	}
}

func TestWritablePathsFollowTheMountAndTheVariable(t *testing.T) {
	spec := RunSpec{
		Env: map[string]string{
			"DISK_IO_PATH": "/mnt/scratch/sub, /mnt/nvme1", "OTHER": "/mnt/scratch", "X_PATH": "/mnt/scratchy",
			"RO_PATH": "/mnt/ro",
		},
		Mounts: []Mount{
			{Source: "/var/tmp/burnin", Target: "/mnt/scratch"},
			{Source: "/srv/nvme1", Target: "/mnt/nvme1"},
			{Source: "/srv/ro", Target: "/mnt/ro", ReadOnly: true},
			{Source: "/dev/infiniband", Target: "/dev/infiniband"},
		},
	}
	got := writablePaths(spec)
	want := []writablePath{{"/srv/nvme1", "DISK_IO_PATH"}, {"/var/tmp/burnin/sub", "DISK_IO_PATH"}}
	if len(got) != len(want) || got[0] != want[0] || got[1] != want[1] {
		t.Errorf("writablePaths = %+v, want %+v", got, want)
	}
}

// The CLI runtime reads USER from the image config and the uid mapping from
// the runtime's own info, through the commands docker, podman and nerdctl
// share.
func TestCLIRuntimeReadsTheImageUserAndUIDMapping(t *testing.T) {
	bin := t.TempDir() + "/docker"
	script := `#!/bin/sh
case "$1 $2 $3 $4" in
"image inspect --format {{.Config.User}}") echo "65532:65532" ;;
"info --format {{.SecurityOptions}} ") echo "[name=seccomp,profile=builtin name=` + "$STUB_SECOPT" + `]" ;;
*) echo "unexpected: $*" >&2; exit 1 ;;
esac
`
	if err := os.WriteFile(bin, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	r := &CLIRuntime{Binary: bin}
	if u, err := r.ImageUser(context.Background(), "example.invalid/disk-io:test"); err != nil || u != "65532:65532" {
		t.Errorf("ImageUser = %q, %v; want 65532:65532", u, err)
	}
	for secopt, want := range map[string]bool{"cgroupns": false, "rootless": true, "userns": true} {
		t.Setenv("STUB_SECOPT", secopt)
		if got, err := r.RemapsUIDs(context.Background()); err != nil || got != want {
			t.Errorf("RemapsUIDs with %s = %v, %v; want %v", secopt, got, err, want)
		}
	}
}
