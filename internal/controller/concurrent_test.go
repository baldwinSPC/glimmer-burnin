package controller

import (
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"

	burninv1alpha1 "github.com/baldwinSPC/glimmer-burnin/api/v1alpha1"
)

func members(phases ...burninv1alpha1.RunPhase) []burninv1alpha1.ConcurrentMember {
	out := make([]burninv1alpha1.ConcurrentMember, len(phases))
	for i, p := range phases {
		out[i] = burninv1alpha1.ConcurrentMember{Test: string(rune('a' + i)), Phase: p}
	}
	return out
}

// The combined verdict is fail-closed: anything short of every member passing
// on the node is not a pass.
func TestConcurrentVerdictIsFailClosed(t *testing.T) {
	const (
		P = burninv1alpha1.RunPassed
		F = burninv1alpha1.RunFailed
		E = burninv1alpha1.RunError
		S = burninv1alpha1.RunSkipped
		C = burninv1alpha1.RunCancelled
		R = burninv1alpha1.RunRunning
	)
	cases := []struct {
		name    string
		members []burninv1alpha1.ConcurrentMember
		final   bool
		want    burninv1alpha1.RunPhase
		dissent string
	}{
		{"all passed", members(P, P, P), true, P, ""},
		{"one failed", members(P, F, P), true, F, "b Failed"},
		{"failed beats error", members(E, F, P), true, F, "b Failed"},
		{"an error is unjudged", members(P, E, P), true, E, "b Error"},
		{"a skip is not a pass", members(P, P, S), true, E, "c Skipped"},
		{"missing at the end is not a pass", members(P, "", P), true, E, "b never ran"},
		{"cancelled", members(P, C, P), true, C, "b Cancelled"},
		{"still running", members(P, R, ""), false, burninv1alpha1.RunRunning, ""},
		{"a failure shows while others run", members(F, R, R), false, F, "a Failed"},
		{"nothing yet", members("", "", ""), false, burninv1alpha1.RunPending, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, msg := concurrentVerdict(tc.members, tc.final)
			if got != tc.want {
				t.Fatalf("phase = %s (%s), want %s", got, msg, tc.want)
			}
			if tc.dissent != "" && !strings.Contains(msg, tc.dissent) {
				t.Errorf("message %q does not name %q", msg, tc.dissent)
			}
		})
	}
}

// Two members each asking for the whole board cannot run at once: the kubelet
// never double-books a device, so the second pod would sit Pending for the
// whole window. The summed request is checked against the node.
func TestConcurrentFitSumsRequestsAgainstAllocatable(t *testing.T) {
	gpu := corev1.ResourceName("example.com/gpu")
	member := func(name string, kind burninv1alpha1.TestKind, res corev1.ResourceRequirements) plannedTest {
		return plannedTest{Name: name, Concurrent: "g", Spec: burninv1alpha1.BurnInTestSpec{Kind: kind, Resources: res}}
	}
	limits := func(n string) corev1.ResourceRequirements {
		return corev1.ResourceRequirements{Limits: corev1.ResourceList{gpu: resource.MustParse(n)}}
	}
	node := corev1.ResourceList{gpu: resource.MustParse("8"), corev1.ResourceCPU: resource.MustParse("64")}

	fits := summedRequests([]plannedTest{
		member("burn", burninv1alpha1.KindGPUBurn, limits("4")),
		member("swing", burninv1alpha1.KindPowerSwing, limits("4")),
		member("mem", burninv1alpha1.KindMemoryStress, corev1.ResourceRequirements{}),
	})
	if why := fitsAllocatable(fits, node); why != "" {
		t.Fatalf("4+4 of 8 devices refused: %s", why)
	}

	over := summedRequests([]plannedTest{
		member("burn", burninv1alpha1.KindGPUBurn, limits("8")),
		member("swing", burninv1alpha1.KindPowerSwing, limits("8")),
	})
	if why := fitsAllocatable(over, node); !strings.Contains(why, "example.com/gpu 16 requested together, 8 allocatable") {
		t.Fatalf("8+8 of 8 devices: %q", why)
	}

	// cpu-bench's default CPU request counts, and a resource the node does
	// not advertise at all fails closed.
	cpu := summedRequests([]plannedTest{
		member("bench", burninv1alpha1.KindCPUBench, corev1.ResourceRequirements{}),
		member("nic", burninv1alpha1.KindFabricSoak, corev1.ResourceRequirements{
			Requests: corev1.ResourceList{"example.com/rdma": resource.MustParse("1")},
			Limits:   corev1.ResourceList{"example.com/rdma": resource.MustParse("1")},
		}),
	})
	why := fitsAllocatable(cpu, node)
	if !strings.Contains(why, "example.com/rdma 1 requested, the node advertises none") || strings.Contains(why, "cpu") {
		t.Fatalf("got %q", why)
	}
}

func TestConcurrentVerdictSkeletonListsEveryMemberPerTarget(t *testing.T) {
	p := &plan{Targets: []string{"n1", "n2"}, Tests: []plannedTest{
		{Name: "smoke"},
		{Name: "burn", Concurrent: "combined"},
		{Name: "mem", Concurrent: "combined"},
		{Name: "after"},
	}}
	got := concurrentVerdictSkeleton(p)
	if len(got) != 2 || got[0].Node != "n1" || got[1].Node != "n2" {
		t.Fatalf("skeleton = %+v", got)
	}
	if len(got[0].Members) != 2 || got[0].Members[0].Test != "burn" || got[0].Members[1].Test != "mem" {
		t.Fatalf("members = %+v", got[0].Members)
	}
	if concurrentVerdictSkeleton(&plan{Targets: []string{"n1"}, Tests: []plannedTest{{Name: "x"}}}) != nil {
		t.Error("a plan with no group grew a verdict")
	}
}

// status.estimate costs a concurrent group as its longest member, not the sum
// (#966): the members hold the node at the same time.
func TestStatusEstimateCountsAGroupOnce(t *testing.T) {
	two := int32(2)
	run := &burninv1alpha1.BurnInRun{Spec: burninv1alpha1.BurnInRunSpec{MaxConcurrentNodes: &two}}
	member := func(name string) plannedTest {
		return plannedTest{Name: name, Concurrent: "combined-load",
			Spec: burninv1alpha1.BurnInTestSpec{DurationSeconds: 3600}}
	}
	p := &plan{Targets: []string{"n1", "n2"}, Tests: []plannedTest{member("burn"), member("mem")}}
	e := estimateFor(run, p)
	if e == nil {
		t.Fatal("no estimate")
	}
	if e.TotalSeconds != 3600 || e.NodeHours != "2.0" {
		t.Errorf("total %ds, node-hours %s; want 3600s and 2.0 (the group counted once)", e.TotalSeconds, e.NodeHours)
	}
}
