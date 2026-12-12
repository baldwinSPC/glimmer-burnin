package plan

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	api "github.com/baldwinSPC/glimmer-burnin/api/v1alpha1"
)

// HostAccessCases are shared with test/envtest, which feeds the same inputs to
// a real apiserver: the plan-time refusal and the admission-time CEL rule must
// agree on every one of them.
func TestHostPathDenyList(t *testing.T) {
	for _, c := range HostPathCases() {
		got := HostPathProblem(c.Mount) != ""
		if got != c.Refused {
			t.Errorf("%+v: refused = %v, want %v (%s)", c.Mount, got, c.Refused, HostPathProblem(c.Mount))
		}
	}
}

func TestPrepareMountDenyList(t *testing.T) {
	for _, c := range PrepareCases() {
		got := PrepareMountProblem(c.Step) != ""
		if got != c.Refused {
			t.Errorf("%+v: refused = %v, want %v", c.Step, got, c.Refused)
		}
	}
}

func TestRefuseUnsafeHostAccessNamesEveryOffender(t *testing.T) {
	err := RefuseUnsafeHostAccess([]Test{
		{Name: "ok", Spec: api.BurnInTestSpec{Runner: &api.RunnerSpec{
			HostPaths: []api.HostPathMount{{Path: "/dev/kmsg", MountPath: "/dev/kmsg"}}}}},
		{Name: "etc", Spec: api.BurnInTestSpec{Runner: &api.RunnerSpec{
			HostPaths: []api.HostPathMount{{Path: "/etc", MountPath: "/host/etc"}}}}},
		{Name: "lib", Spec: api.BurnInTestSpec{Runner: &api.RunnerSpec{
			Prepare: []api.PrepareStep{{Image: "x", CopyFrom: "/usr", MountPath: "/usr/lib/x"}}}}},
	})
	if err == nil || !strings.Contains(err.Error(), `"etc"`) || !strings.Contains(err.Error(), `"lib"`) ||
		strings.Contains(err.Error(), `"ok"`) {
		t.Fatalf("want both offenders named and the clean test not: %v", err)
	}
}

// The CEL rules in the CRD are a hand-written copy of these lists; every entry
// must appear in the generated rule text, or the two refusals disagree.
func TestTheCRDCarriesEveryDenyListEntry(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("..", "..", "config", "crd", "burnin.glimmer.ai_burnintests.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	crd := string(data)
	for _, list := range [][]string{DeniedHostPaths, ReadOnlyOnlyHostPaths, DeniedPrepareMountPaths, DeniedPrepareMountPathsExact} {
		for _, p := range list {
			if !strings.Contains(crd, "'"+p+"'") {
				t.Errorf("%q is on a Go deny-list but in no CEL rule in the BurnInTest CRD", p)
			}
		}
	}
}
