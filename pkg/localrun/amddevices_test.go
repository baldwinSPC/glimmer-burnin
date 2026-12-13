//go:build unix

package localrun

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"

	api "github.com/baldwinSPC/glimmer-burnin/api/v1alpha1"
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

// An amd.com/gpu limit below the board is handed that many GPUs, as the AMD
// device plugin hands a pod: /dev/kfd plus the first N render nodes. Before,
// every render node was passed with a budget of N, and the runner errored
// (allocated N, shows all). Through Translate and the real args builder.
func TestAnAMDLimitBelowTheBoardIsolatesThatManyRenderNodes(t *testing.T) {
	amdFixture(t, "")
	// Two more AMD nodes than the shared fixture, so 1 and 3 of 4 are both
	// below the board and renderD131 is never the first.
	for _, name := range []string{"renderD131", "renderD132"} {
		if err := os.WriteFile(filepath.Join(devRoot, "dri", name), nil, 0o660); err != nil {
			t.Fatal(err)
		}
		d := filepath.Join(sysDRMRoot, name, "device")
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(d, "vendor"), []byte("0x1002\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	node := func(n string) string { return "--device " + filepath.Join(devRoot, "dri", n) + " " }
	kfd := "--device " + filepath.Join(devRoot, "kfd") + " "
	all := []string{"renderD128", "renderD130", "renderD131", "renderD132"} // renderD129 is Intel

	rows := []struct {
		name     string
		limit    string
		res      string
		bus      int
		privil   bool
		handed   int    // render nodes passed, the first N of all
		budget   string // BURNIN_RESOURCE_LIMITS
		wantNone bool   // privileged: no --device at all
	}{
		{"one of four", "1", "amd.com/gpu", 4, false, 1, "amd.com/gpu=1", false},
		{"three of four", "3", "amd.com/gpu", 4, false, 3, "amd.com/gpu=3", false},
		{"the whole board", "4", "amd.com/gpu", 4, false, 4, "", false},
		{"more than the board", "8", "amd.com/gpu", 4, false, 4, "", false},
		{"an unknown bus", "1", "amd.com/gpu", 0, false, 4, "", false},
		// The bus lists more than the host has render nodes for: the limit
		// is still below what exists, so it is still isolated.
		{"a bus larger than the nodes", "2", "amd.com/gpu", 8, false, 2, "amd.com/gpu=2", false},
		// Privileged sees every node whatever is passed; the budget is what
		// stops a silent fold, as for NVIDIA.
		{"privileged carries the budget", "1", "amd.com/gpu", 4, true, 0, "amd.com/gpu=1", true},
	}
	for _, r := range rows {
		t.Run(r.name, func(t *testing.T) {
			ts := api.BurnInTestSpec{
				Kind:      api.KindClockProbe,
				Runner:    &api.RunnerSpec{Image: "x:1"},
				Resources: corev1.ResourceRequirements{Limits: corev1.ResourceList{corev1.ResourceName(r.res): resource.MustParse(r.limit)}},
			}
			var bus map[string]int
			if r.bus > 0 {
				bus = map[string]int{"amd": r.bus}
			}
			spec, err := Translate(Plan{Node: "n1", Vendors: []string{"amd"}, PCIAccelerators: bus}, PlannedTest{Name: "t", Spec: ts})
			if err != nil {
				t.Fatalf("Translate: %v", err)
			}
			spec.Privileged = r.privil
			args := strings.Join((&CLIRuntime{Binary: "docker"}).args(spec, "burnin-t"), " ") + " "
			if r.wantNone {
				if strings.Contains(args, "--device ") {
					t.Errorf("privileged container passed device nodes:\n%s", args)
				}
			} else {
				if !strings.Contains(args, kfd) {
					t.Errorf("/dev/kfd not passed:\n%s", args)
				}
				for i, n := range all {
					if got := strings.Contains(args, node(n)); got != (i < r.handed) {
						t.Errorf("%s passed = %v, want %v (handed %d):\n%s", n, got, i < r.handed, r.handed, args)
					}
				}
			}
			if strings.Contains(args, "renderD129") || strings.Contains(args, "--gpus") || strings.Contains(args, "VISIBLE_DEVICES") {
				t.Errorf("unexpected flag:\n%s", args)
			}
			if got := spec.Env["BURNIN_RESOURCE_LIMITS"]; got != r.budget {
				t.Errorf("BURNIN_RESOURCE_LIMITS = %q, want %q", got, r.budget)
			}
		})
	}
}
