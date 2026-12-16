package localrun

import (
	"os"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"

	api "github.com/baldwinSPC/glimmer-burnin/api/v1alpha1"
)

// "/dev/nvidia*" stops at the '/', so an IMEX channel used to be refused for
// every test and a cross-tray NVLink collective had no bare-metal path. It is
// now allowed, for the kind that uses one only.
func TestIMEXChannelsAreGrantedOnlyToKindsThatUseThem(t *testing.T) {
	p := &Policy{}
	img := "r.example/x@" + digest
	for _, d := range []string{
		"/dev/nvidia-caps-imex-channels/channel0",
		"/dev/nvidia-caps-imex-channels/channel2047",
	} {
		if err := p.Check(RunSpec{Image: img, Kind: string(api.KindNCCL), Devices: []string{d}}); err != nil {
			t.Errorf("nccl: %s refused: %v", d, err)
		}
		for _, kind := range []string{"", string(api.KindComputeSmoke), string(api.KindP2PLinkSoak), string(api.KindHostHealth)} {
			err := p.Check(RunSpec{Image: img, Kind: kind, Devices: []string{d}})
			if err == nil {
				t.Errorf("kind %q: %s was granted", kind, d)
			} else if !strings.Contains(err.Error(), "IMEX channel") || !strings.Contains(err.Error(), "nccl") {
				t.Errorf("kind %q: the refusal does not say why: %v", kind, err)
			}
		}
	}
	// Not a channel: the directory itself as a device, a nested path, and a
	// look-alike prefix. The '*' still never crosses a '/'.
	for _, d := range []string{
		"/dev/nvidia-caps-imex-channels",
		"/dev/nvidia-caps-imex-channels/a/b",
		"/dev/nvidia-caps-imex-channelsx/channel0",
		"/dev/nvidia-caps-imex-channels/../mem",
	} {
		if err := p.Check(RunSpec{Image: img, Kind: string(api.KindNCCL), Devices: []string{d}}); err == nil {
			t.Errorf("device %q was accepted", d)
		}
	}
	// A mount of the channel directory is refused for any other kind too.
	m := Mount{Source: imexChannelDir, Target: imexChannelDir, ReadOnly: true}
	if err := p.Check(RunSpec{Image: img, Kind: string(api.KindNCCL), Mounts: []Mount{m}}); err != nil {
		t.Errorf("nccl: the channel directory mount was refused: %v", err)
	}
	if err := p.Check(RunSpec{Image: img, Kind: string(api.KindGPUBurn), Mounts: []Mount{m}}); err == nil {
		t.Error("gpu-burn: the channel directory mount was accepted")
	}
}

var imexListing = []fakeEntry{
	{name: "channel0", mode: os.ModeDevice | os.ModeCharDevice},
	{name: "channel1", mode: os.ModeDevice | os.ModeCharDevice},
	{name: "escape", mode: os.ModeSymlink}, // -> /etc, say
	{name: "alias0", mode: os.ModeSymlink}, // -> channel0
}

// The channel directory follows #989's per-entry rules end to end: each
// character device in it is granted with --device and comes only from the
// runtime, the directory is not bind-mounted over those nodes, and a symlink in
// it is neither granted nor a bind source.
func TestIMEXChannelDirectoryFollowsThePerEntryRules(t *testing.T) {
	fakeDirListing(t, imexChannelDir, imexListing...)
	dirType := corev1.HostPathDirectory
	spec, err := Translate(Plan{Node: "n1"}, PlannedTest{Name: "t", Spec: api.BurnInTestSpec{
		Kind: api.KindNCCL, Scope: api.ScopeNode,
		Runner: &api.RunnerSpec{Image: "r.example/nccl@" + digest, HostPaths: []api.HostPathMount{
			{Path: imexChannelDir, MountPath: imexChannelDir, Type: &dirType},
		}},
	}})
	if err != nil {
		t.Fatalf("Translate: %v", err)
	}
	if err := (&Policy{}).Check(spec); err != nil {
		t.Fatalf("policy refused the nccl channel grant: %v", err)
	}
	granted := map[string]bool{}
	for _, d := range spec.Devices {
		granted[d] = true
	}
	for _, want := range []string{imexChannelDir + "/channel0", imexChannelDir + "/channel1"} {
		if !granted[want] {
			t.Errorf("%s was not granted: devices=%v", want, spec.Devices)
		}
	}
	for _, link := range []string{"escape", "alias0"} {
		if granted[imexChannelDir+"/"+link] {
			t.Errorf("symlink %s was granted as a device", link)
		}
	}

	args := strings.Join((&CLIRuntime{Binary: "docker"}).args(spec, "n"), " ")
	if strings.Contains(args, "source="+imexChannelDir+",") {
		t.Errorf("the channel directory is bind-mounted over the nodes the runtime creates: %s", args)
	}
	for _, c := range []string{"channel0", "channel1"} {
		if !strings.Contains(args, "--device "+imexChannelDir+"/"+c) {
			t.Errorf("args missing --device for %s: %s", c, args)
		}
		if strings.Contains(args, "source="+imexChannelDir+"/"+c) {
			t.Errorf("%s is bind-mounted as well as granted: %s", c, args)
		}
	}
	for _, link := range []string{"escape", "alias0"} {
		if strings.Contains(args, imexChannelDir+"/"+link) {
			t.Errorf("symlink %s reached the runtime: %s", link, args)
		}
	}
}

// The same directory on a test of another kind translates, and the policy
// then refuses it before any container starts.
func TestIMEXChannelDirectoryOnAnotherKindIsRefused(t *testing.T) {
	fakeDirListing(t, imexChannelDir, imexListing...)
	dirType := corev1.HostPathDirectory
	spec, err := Translate(Plan{Node: "n1"}, PlannedTest{Name: "t", Spec: api.BurnInTestSpec{
		Kind: api.KindP2PLinkSoak, Scope: api.ScopeNode,
		Runner: &api.RunnerSpec{Image: "r.example/p2p@" + digest, HostPaths: []api.HostPathMount{
			{Path: imexChannelDir, MountPath: imexChannelDir, Type: &dirType},
		}},
	}})
	if err != nil {
		t.Fatalf("Translate: %v", err)
	}
	if err := (&Policy{}).Check(spec); err == nil || !strings.Contains(err.Error(), "IMEX channel") {
		t.Fatalf("want an IMEX refusal for p2p-link-soak, got %v", err)
	}
}
