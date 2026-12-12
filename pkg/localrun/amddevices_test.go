//go:build unix

package localrun

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// amdFixture builds a /dev, /sys/class/drm and /etc/group tree: two AMD render
// nodes, one Intel iGPU render node, and a card node that must never be passed.
func amdFixture(t *testing.T, groupFile string) {
	t.Helper()
	root := t.TempDir()
	dev := filepath.Join(root, "dev")
	sys := filepath.Join(root, "sys")
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(os.MkdirAll(filepath.Join(dev, "dri"), 0o755))
	must(os.WriteFile(filepath.Join(dev, "kfd"), nil, 0o660))
	for name, vendor := range map[string]string{"renderD128": "0x1002", "renderD129": "0x8086", "renderD130": "0x1002"} {
		must(os.WriteFile(filepath.Join(dev, "dri", name), nil, 0o660))
		d := filepath.Join(sys, name, "device")
		must(os.MkdirAll(d, 0o755))
		must(os.WriteFile(filepath.Join(d, "vendor"), []byte(vendor+"\n"), 0o644))
	}
	must(os.WriteFile(filepath.Join(dev, "dri", "card0"), nil, 0o660))
	must(os.WriteFile(filepath.Join(root, "group"), []byte(groupFile), 0o644))

	od, os_, og := devRoot, sysDRMRoot, etcGroup
	devRoot, sysDRMRoot, etcGroup = dev, sys, filepath.Join(root, "group")
	t.Cleanup(func() { devRoot, sysDRMRoot, etcGroup = od, os_, og })
}

func TestAMDAccessPassesOnlyAMDRenderNodesAndNumericGroups(t *testing.T) {
	amdFixture(t, "root:x:0:\nvideo:x:44:\nrender:x:991:matt\nother:x:7:\n")
	args := (&CLIRuntime{Binary: "docker"}).args(RunSpec{Image: "i:1", GPUAccess: GPUAMD}, "n")
	joined := strings.Join(args, " ")

	for _, want := range []string{
		"--device " + filepath.Join(devRoot, "kfd"),
		"--device " + filepath.Join(devRoot, "dri", "renderD128"),
		"--device " + filepath.Join(devRoot, "dri", "renderD130"),
		"--group-add 44", "--group-add 991",
	} {
		if !strings.Contains(joined, want) {
			t.Errorf("missing %q in %s", want, joined)
		}
	}
	for _, bad := range []string{"renderD129", "card0", "/dri ", "--group-add render", "--group-add video", "--group-add 7"} {
		if strings.Contains(joined+" ", bad) {
			t.Errorf("unexpected %q in %s", bad, joined)
		}
	}
	// The device-owner gid (the test process's own gid owns the fixture files)
	// is added too, so the recipe works where /etc/group names neither group.
	if gid := int64(os.Getgid()); gid != 0 && !strings.Contains(joined, "--group-add "+strconv.FormatInt(gid, 10)) {
		t.Errorf("owning gid %d not added: %s", gid, joined)
	}
	if strings.Contains(joined, "VISIBLE_DEVICES") {
		t.Errorf("visibility env must not be invented: %s", joined)
	}
}

func TestNVIDIAArgsAreUnchangedByTheAMDRecipe(t *testing.T) {
	amdFixture(t, "video:x:44:\n")
	args := strings.Join((&CLIRuntime{Binary: "docker", GPUFlagStyle: GPUFlagDockerNative}).args(
		RunSpec{Image: "i:1", GPUAccess: GPUNvidia}, "n"), " ")
	if !strings.Contains(args, "--gpus all") || strings.Contains(args, "kfd") || strings.Contains(args, "--group-add") {
		t.Errorf("NVIDIA path changed: %s", args)
	}
}

func TestAMDGroupsSilenceTheGapWarning(t *testing.T) {
	amdFixture(t, "")
	gid := os.Getgid()
	if gid == 0 {
		t.Skip("root-owned fixture has no group to add")
	}
	_ = os.Chmod(filepath.Join(devRoot, "kfd"), 0o660)
	if gaps := DeviceGroupGaps(RunSpec{GPUAccess: GPUAMD}); len(gaps) != 0 {
		t.Errorf("automatic groups still reported as a gap: %q", gaps)
	}
}

func TestAMDPreflightRefusesAHostWithoutAMD(t *testing.T) {
	amdFixture(t, "")
	if err := AMDPreflight(); err != nil {
		t.Fatalf("fixture host refused: %v", err)
	}
	os.Remove(filepath.Join(devRoot, "kfd"))
	if err := AMDPreflight(); err == nil || !strings.Contains(err.Error(), "kfd") {
		t.Errorf("missing /dev/kfd not refused: %v", err)
	}
}
