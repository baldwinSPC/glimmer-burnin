package plan

import (
	"strings"
	"testing"

	api "github.com/baldwinSPC/glimmer-burnin/api/v1alpha1"
)

func concurrentFixture() []Test {
	node := func(name string, kind api.TestKind) Test {
		return Test{Name: name, Required: true, Spec: api.BurnInTestSpec{Kind: kind, DurationSeconds: 30}}
	}
	return []Test{
		node("smoke", api.KindComputeSmoke),
		node("burn", api.KindGPUBurn),
		node("health", api.KindHostHealth),
		node("mem", api.KindMemoryStress),
		node("fabric", api.KindFabricSoak),
	}
}

func names(tests []Test) string {
	out := make([]string, 0, len(tests))
	for _, t := range tests {
		out = append(out, t.Name)
	}
	return strings.Join(out, ",")
}

func TestApplyConcurrentGroupsPinsTheWindowAndMakesMembersContiguous(t *testing.T) {
	in := concurrentFixture()
	out, err := ApplyConcurrentGroups(in, []api.ConcurrentGroup{{
		Name: "combined", Tests: []string{"fabric", "burn", "mem"}, DurationSeconds: 900,
	}})
	if err != nil {
		t.Fatal(err)
	}
	// The members move to the first member's place, in their own plan order;
	// everything else keeps its order.
	if got, want := names(out), "smoke,burn,mem,fabric,health"; got != want {
		t.Fatalf("order = %s, want %s", got, want)
	}
	for _, tt := range out {
		member := tt.Name == "burn" || tt.Name == "mem" || tt.Name == "fabric"
		if member && (tt.Concurrent != "combined" || tt.Spec.DurationSeconds != 900) {
			t.Errorf("%s: concurrent=%q duration=%d, want the group and its shared window", tt.Name, tt.Concurrent, tt.Spec.DurationSeconds)
		}
		if !member && (tt.Concurrent != "" || tt.Spec.DurationSeconds != 30) {
			t.Errorf("%s: a non-member was changed: %+v", tt.Name, tt)
		}
	}
	if in[1].Spec.DurationSeconds != 30 || in[1].Concurrent != "" {
		t.Error("the caller's slice was modified")
	}
}

func TestApplyConcurrentGroupsWithNoneChangesNothing(t *testing.T) {
	in := concurrentFixture()
	out, err := ApplyConcurrentGroups(in, nil)
	if err != nil || names(out) != names(in) {
		t.Fatalf("got %s, %v", names(out), err)
	}
}

func TestApplyConcurrentGroupsRefusesWhatCannotShareAWindow(t *testing.T) {
	two := int32(2)
	cases := map[string]struct {
		mutate func([]Test)
		groups []api.ConcurrentGroup
		want   string
	}{
		"unknown member": {
			groups: []api.ConcurrentGroup{{Name: "g", Tests: []string{"burn", "nope"}, DurationSeconds: 60}},
			want:   `"nope" matches 0 planned executions`,
		},
		"burst-only member": {
			groups: []api.ConcurrentGroup{{Name: "g", Tests: []string{"burn", "smoke"}, DurationSeconds: 60}},
			want:   "burst-only",
		},
		"optional member": {
			mutate: func(ts []Test) { ts[3].Required = false },
			groups: []api.ConcurrentGroup{{Name: "g", Tests: []string{"burn", "mem"}, DurationSeconds: 60}},
			want:   "optional",
		},
		"pair member": {
			mutate: func(ts []Test) { ts[4].Spec.Scope = api.ScopePair },
			groups: []api.ConcurrentGroup{{Name: "g", Tests: []string{"burn", "fabric"}, DurationSeconds: 60}},
			want:   "Pair scope",
		},
		"segmented member": {
			mutate: func(ts []Test) { ts[1].Spec.Soak = &api.SoakSpec{SegmentSeconds: 300} },
			groups: []api.ConcurrentGroup{{Name: "g", Tests: []string{"burn", "mem"}, DurationSeconds: 600}},
			want:   "segmented soak",
		},
		"repeating member": {
			mutate: func(ts []Test) { ts[3].Spec.RepeatCount = &two },
			groups: []api.ConcurrentGroup{{Name: "g", Tests: []string{"burn", "mem"}, DurationSeconds: 60}},
			want:   "repeats",
		},
		"member in two groups": {
			groups: []api.ConcurrentGroup{
				{Name: "a", Tests: []string{"burn", "mem"}, DurationSeconds: 60},
				{Name: "b", Tests: []string{"mem", "fabric"}, DurationSeconds: 60},
			},
			want: "in concurrent groups",
		},
		"one member": {
			groups: []api.ConcurrentGroup{{Name: "g", Tests: []string{"burn"}, DurationSeconds: 60}},
			want:   "at least two",
		},
		"no window": {
			groups: []api.ConcurrentGroup{{Name: "g", Tests: []string{"burn", "mem"}}},
			want:   "durationSeconds",
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			in := concurrentFixture()
			if tc.mutate != nil {
				tc.mutate(in)
			}
			_, err := ApplyConcurrentGroups(in, tc.groups)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want one containing %q", err, tc.want)
			}
		})
	}
}

func TestApplyConcurrentGroupsResolvesAVariantCellButNotItsParent(t *testing.T) {
	cells := ExpandVariants("burn", api.BurnInTestSpec{Kind: api.KindGPUBurn, DurationSeconds: 30}, true,
		[]api.TestVariant{{Name: "fp8"}, {Name: "bf16"}})
	tests := append(cells, Test{Name: "mem", Required: true, Spec: api.BurnInTestSpec{Kind: api.KindMemoryStress}})
	if _, err := ApplyConcurrentGroups(tests, []api.ConcurrentGroup{{Name: "g", Tests: []string{"burn", "mem"}, DurationSeconds: 60}}); err == nil ||
		!strings.Contains(err.Error(), "matches 2 planned executions") {
		t.Fatalf("a variant parent was accepted as one member: %v", err)
	}
	out, err := ApplyConcurrentGroups(tests, []api.ConcurrentGroup{{Name: "g", Tests: []string{"burn-bf16", "mem"}, DurationSeconds: 60}})
	if err != nil {
		t.Fatal(err)
	}
	if got := names(out); got != "burn-fp8,burn-bf16,mem" {
		t.Fatalf("order = %s", got)
	}
}

func TestRefuseConcurrentGroups(t *testing.T) {
	if err := RefuseConcurrentGroups(nil); err != nil {
		t.Fatal(err)
	}
	if err := RefuseConcurrentGroups([]api.ConcurrentGroup{{Name: "combined"}}); err == nil || !strings.Contains(err.Error(), "combined") {
		t.Fatalf("err = %v", err)
	}
}
