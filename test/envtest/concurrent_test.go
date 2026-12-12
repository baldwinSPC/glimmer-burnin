package envtest

import (
	"context"
	"fmt"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"

	burninv1alpha1 "github.com/baldwinSPC/glimmer-burnin/api/v1alpha1"
)

// Combined-load soaks (#940) against a real apiserver: the CRD's CEL rules,
// the members running together on one node, the combined node verdict, the
// group counting ONCE against the facility ceiling, and admission refusing a
// set the node's (simulated) devices cannot hold at once.

const simulatedGPU = corev1.ResourceName("example.com/gpu")

// deviceNode is a node advertising a number of simulated devices, the way a
// device plugin would.
func deviceNode(t *testing.T, name string, devices int64, labels map[string]string) {
	t.Helper()
	newNode(t, name)
	node := getNode(t, name)
	for k, v := range labels {
		node.Labels[k] = v
	}
	if err := admin.Update(context.Background(), node); err != nil {
		t.Fatalf("label node %s: %v", name, err)
	}
	node = getNode(t, name)
	node.Status.Capacity = corev1.ResourceList{simulatedGPU: *resource.NewQuantity(devices, resource.DecimalSI)}
	node.Status.Allocatable = corev1.ResourceList{simulatedGPU: *resource.NewQuantity(devices, resource.DecimalSI)}
	if err := admin.Status().Update(context.Background(), node); err != nil {
		t.Fatalf("advertise devices on %s: %v", name, err)
	}
}

// member is a custom-kind test asking for n simulated devices.
func member(ns, name string, devices int64) *burninv1alpha1.BurnInTest {
	return customTest(ns, name, func(bt *burninv1alpha1.BurnInTest) {
		if devices > 0 {
			q := *resource.NewQuantity(devices, resource.DecimalSI)
			bt.Spec.Resources = corev1.ResourceRequirements{
				Requests: corev1.ResourceList{simulatedGPU: q},
				Limits:   corev1.ResourceList{simulatedGPU: q},
			}
		}
	})
}

func combinedProfile(ns, name string, tests []string, after ...string) *burninv1alpha1.BurnInProfile {
	var refs []burninv1alpha1.ProfileTest
	for _, t := range append(append([]string{}, tests...), after...) {
		refs = append(refs, burninv1alpha1.ProfileTest{TestRef: t})
	}
	p := profile(ns, name, nil, refs...)
	p.Spec.ConcurrentGroups = []burninv1alpha1.ConcurrentGroup{{Name: "combined", Tests: tests, DurationSeconds: 600}}
	return p
}

func TestConcurrentGroupCEL(t *testing.T) {
	ns := newNamespace(t)
	ctx := context.Background()
	refused := map[string][]burninv1alpha1.ConcurrentGroup{
		"one member":           {{Name: "g", Tests: []string{"a"}, DurationSeconds: 60}},
		"a member named twice": {{Name: "g", Tests: []string{"a", "a"}, DurationSeconds: 60}},
		"no window":            {{Name: "g", Tests: []string{"a", "b"}}},
		"a test in two groups": {
			{Name: "g", Tests: []string{"a", "b"}, DurationSeconds: 60},
			{Name: "h", Tests: []string{"b", "c"}, DurationSeconds: 60},
		},
		"two groups with one name": {
			{Name: "g", Tests: []string{"a", "b"}, DurationSeconds: 60},
			{Name: "g", Tests: []string{"c", "d"}, DurationSeconds: 60},
		},
	}
	i := 0
	for name, groups := range refused {
		i++
		p := profile(ns, fmt.Sprintf("refused-%d", i), nil, burninv1alpha1.ProfileTest{TestRef: "a"})
		p.Spec.ConcurrentGroups = groups
		if err := admin.Create(ctx, p); err == nil {
			t.Errorf("%s: the apiserver admitted %+v", name, groups)
		}
	}
	ok := profile(ns, "admitted", nil, burninv1alpha1.ProfileTest{TestRef: "a"})
	ok.Spec.ConcurrentGroups = []burninv1alpha1.ConcurrentGroup{
		{Name: "g", Tests: []string{"a", "b"}, DurationSeconds: 60},
		{Name: "h", Tests: []string{"c", "d", "e"}, DurationSeconds: 60},
	}
	if err := admin.Create(ctx, ok); err != nil {
		t.Fatalf("the nearest valid profile was refused: %v", err)
	}
}

// Three runners held together on each node, one of them failing on one node.
// Each keeps its own verdict; the combined node verdict is Failed where the
// failure was and Passed where every member passed; the test after the group
// never starts beside it; and the group is one unit of load to the facility
// ceiling, whose limit of one loaded node it fits.
func TestThreeRunnerCombinedSoakWithOneFailingRunner(t *testing.T) {
	ns := newNamespace(t)
	room := fmt.Sprintf("room-%d", uniq.Add(1))
	a, b := nodeName(t, "comb-a"), nodeName(t, "comb-b")
	for _, n := range []string{a, b} {
		deviceNode(t, n, 8, map[string]string{"burnin-test/room": room})
	}
	one := int32(1)
	newCeiling(t, room, burninv1alpha1.BurnInFacilityCeilingSpec{
		NodeSelector:   map[string]string{"burnin-test/room": room},
		TopologyKey:    "burnin-test/room",
		MaxLoadedNodes: &one,
	})
	create(t,
		member(ns, "compute", 4), member(ns, "swing", 4), member(ns, "memory", 0), member(ns, "after", 0),
		combinedProfile(ns, "combined", []string{"compute", "swing", "memory"}, "after"),
		runFor(ns, "run", "combined", []string{a, b}, nil),
	)
	d := newDriver(t, ns)
	d.reconcilerOver(asShippedServiceAccount(t))
	d.script("", script{stdout: "miscompares=0\n"})
	d.script("swing@"+b, script{stdout: "miscompares=2\n", exitCode: 1})

	together := map[string]bool{}
	for step := 0; step < 60; step++ {
		if _, err := d.reconcile("run"); err != nil {
			t.Fatalf("reconcile %d: %v%s", step, err, forbiddenHint(err))
		}
		byNode := map[string][]string{}
		afterLive, memberLive := false, false
		for _, pod := range d.pods("run") {
			if pod.Status.Phase == corev1.PodSucceeded || pod.Status.Phase == corev1.PodFailed {
				continue
			}
			test := pod.Labels["burnin.glimmer.ai/test"]
			byNode[pod.Labels["burnin.glimmer.ai/node"]] = append(byNode[pod.Labels["burnin.glimmer.ai/node"]], test)
			if test == "after" {
				afterLive = true
			} else {
				memberLive = true
			}
			if test != "after" && (pod.Spec.ActiveDeadlineSeconds == nil || *pod.Spec.ActiveDeadlineSeconds < 600) {
				t.Fatalf("pod %s deadline %d: the group's shared 600 s window was not pinned onto its member", pod.Name, deadlineOf(&pod))
			}
		}
		if afterLive && memberLive {
			t.Fatalf("step %d: the next test started beside a combined load still in progress: %v", step, byNode)
		}
		for n, tests := range byNode {
			if len(byNode) > 1 {
				t.Fatalf("step %d: two nodes loaded at once under a cap and a ceiling of one: %v", step, byNode)
			}
			if len(tests) == 3 {
				together[n] = true
			}
		}
		if isTerminalPhase(d.getRun("run").Status.Phase) {
			break
		}
		d.playKubelet("run")
	}
	if !together[a] || !together[b] {
		t.Fatalf("the three members did not hold load together on every node: %v", together)
	}
	run := d.run("run", 10)
	if run.Status.Phase != burninv1alpha1.RunFailed {
		t.Fatalf("phase = %q, want Failed: %s", run.Status.Phase, summarise(run))
	}
	for _, name := range []string{"compute", "swing", "memory", "after"} {
		for _, n := range []string{a, b} {
			want := burninv1alpha1.RunPassed
			if name == "swing" && n == b {
				want = burninv1alpha1.RunFailed
			}
			if res := resultFor(run, name, n); res == nil || res.Phase != want {
				t.Errorf("%s on %s = %+v, want its own %s", name, n, res, want)
			}
		}
	}
	verdicts := map[string]burninv1alpha1.ConcurrentVerdict{}
	for _, v := range run.Status.ConcurrentVerdicts {
		verdicts[v.Node] = v
	}
	if v := verdicts[a]; v.Group != "combined" || v.Phase != burninv1alpha1.RunPassed || len(v.Members) != 3 {
		t.Errorf("combined verdict on %s = %+v, want Passed over three members", a, v)
	}
	if v := verdicts[b]; v.Phase != burninv1alpha1.RunFailed || !strings.Contains(v.Message, "swing Failed") {
		t.Errorf("combined verdict on %s = %+v, want Failed naming swing", b, v)
	}
	// The node every member passed on goes back; the failed one is the
	// failure policy's to hold.
	if getNode(t, a).Spec.Unschedulable {
		t.Errorf("%s, where the combined load passed, is still cordoned after the run", a)
	}
}

// Two members each asking for all eight simulated devices cannot run at once:
// the second pod would sit Pending beside the first for the whole window. The
// run is refused at start, before anything is cordoned or created.
func TestAnInfeasibleConcurrentGroupIsRefusedAtAdmission(t *testing.T) {
	ns := newNamespace(t)
	n := nodeName(t, "comb-full")
	deviceNode(t, n, 8, nil)
	create(t,
		member(ns, "compute", 8), member(ns, "swing", 8), member(ns, "memory", 0),
		combinedProfile(ns, "combined", []string{"compute", "swing", "memory"}),
		runFor(ns, "run", "combined", []string{n}, nil),
	)
	d := newDriver(t, ns)
	d.reconcilerOver(asShippedServiceAccount(t))
	run := d.run("run", 5)
	if run.Status.Phase != burninv1alpha1.RunError {
		t.Fatalf("phase = %q, want Error: %s", run.Status.Phase, summarise(run))
	}
	res := resultFor(run, burninv1alpha1.SyntheticResultResolve, "")
	if res == nil || !strings.Contains(res.Message, "InfeasibleConcurrentGroup") ||
		!strings.Contains(res.Message, "example.com/gpu 16 requested together, 8 allocatable") {
		t.Errorf("refusal = %+v, want the summed request named", res)
	}
	if pods := d.pods("run"); len(pods) != 0 {
		t.Errorf("%d pods created for a refused run", len(pods))
	}
	if getNode(t, n).Spec.Unschedulable {
		t.Error("a refused run cordoned its node")
	}
}

func deadlineOf(pod *corev1.Pod) int64 {
	if pod.Spec.ActiveDeadlineSeconds == nil {
		return 0
	}
	return *pod.Spec.ActiveDeadlineSeconds
}
