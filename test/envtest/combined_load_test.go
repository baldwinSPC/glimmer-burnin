package envtest

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"

	burninv1alpha1 "github.com/baldwinSPC/glimmer-burnin/api/v1alpha1"
	"github.com/baldwinSPC/glimmer-burnin/internal/controller"
	"github.com/baldwinSPC/glimmer-burnin/internal/simdevice"
)

// The combined-load sample (config/samples/combined-load.yaml) against a real
// apiserver, on simulated 8-GPU nodes: a compute, a power, a fabric and a
// memory runner held under load together as one mixed-load stage.

var combinedMembers = []string{"combined-compute", "combined-power", "combined-fabric", "combined-memory"}

// simulatedBoard is a node publishing what an h100-sxm's device plugin would,
// with the board's nvidia.com/gpu count set to gpus, fingerprinted so the run
// resolves the vendor's images.
func simulatedBoard(t *testing.T, ns, name string, gpus int64, labels map[string]string) simdevice.Part {
	t.Helper()
	p, ok := simdevice.PartNamed("h100-sxm")
	if !ok {
		t.Fatal("no simulated h100-sxm")
	}
	node := newNode(t, name)
	for k, v := range p.Labels() {
		node.Labels[k] = v
	}
	for k, v := range labels {
		node.Labels[k] = v
	}
	if err := admin.Update(context.Background(), node); err != nil {
		t.Fatalf("label node: %v", err)
	}
	board := *resource.NewQuantity(gpus, resource.DecimalSI)
	node.Status.Capacity = corev1.ResourceList{corev1.ResourceName(p.Resource()): board}
	node.Status.Allocatable = corev1.ResourceList{corev1.ResourceName(p.Resource()): board}
	if err := admin.Status().Update(context.Background(), node); err != nil {
		t.Fatalf("advertise %s: %v", p.Resource(), err)
	}
	fpr := &controller.NodeFingerprintReconciler{Client: admin, Scheme: scheme, APIReader: admin, Namespace: ns}
	if _, err := fpr.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Name: name}}); err != nil {
		t.Fatalf("fingerprint %s: %v", name, err)
	}
	return p
}

// applyCombinedSample creates the sample's tests and profile in ns. Its
// BurnInRun is left out: each test aims its own run at its own nodes.
func applyCombinedSample(t *testing.T, ns string) {
	t.Helper()
	applyManifest(t, filepath.Join(repoRoot, "config", "samples", "combined-load.yaml"), func(u *unstructured.Unstructured) bool {
		u.SetNamespace(ns)
		return u.GetKind() != "BurnInRun"
	})
}

// The sample on two simulated nodes, with the compute runner throttling on one.
// All four members hold load together on each node; each keeps its own verdict;
// the stage folds to Passed where every member passed and to Failed, naming the
// compute runner, where it did not; the four count as ONE loaded node against a
// facility ceiling of one; and one start-jitter draw starts them together.
func TestCombinedLoadSampleOnSimulatedBoards(t *testing.T) {
	ns := newNamespace(t)
	room := fmt.Sprintf("room-%d", uniq.Add(1))
	a, b := nodeName(t, "combined-a"), nodeName(t, "combined-b")
	var part simdevice.Part
	for _, n := range []string{a, b} {
		part = simulatedBoard(t, ns, n, 8, map[string]string{"burnin-test/room": room})
	}
	one := int32(1)
	newCeiling(t, room, burninv1alpha1.BurnInFacilityCeilingSpec{
		NodeSelector:   map[string]string{"burnin-test/room": room},
		TopologyKey:    "burnin-test/room",
		MaxLoadedNodes: &one,
	})
	applyCombinedSample(t, ns)
	create(t, runFor(ns, "run", "combined-load", []string{a, b}, func(r *burninv1alpha1.BurnInRun) {
		r.Spec.MaxConcurrentNodes = int32p(2) // the ceiling, not the cap, holds it to one node
		r.Spec.RetryOnErrorLimit = int32p(2)  // spent on no member: a member is never retried alone
		r.Annotations = map[string]string{"burnin.glimmer.ai/load-shaping": `{"startJitterSeconds":60}`}
	}))

	// What the runners print. The simulated node models the whole board; each
	// pod is allocated its own share of it, which is what it reports.
	share := func(stdout string, gpus int) string {
		return strings.NewReplacer("device_count=8", fmt.Sprintf("device_count=%d", gpus),
			"devices_visible=8", fmt.Sprintf("devices_visible=%d", gpus)).Replace(stdout)
	}
	stdout := func(kind string, gpus int, faults ...simdevice.Fault) (string, int32) {
		sim, err := simdevice.Build(t.TempDir(), part, faults...)
		if err != nil {
			t.Fatal(err)
		}
		out, code, err := sim.Stdout(kind)
		if err != nil {
			t.Fatal(err)
		}
		return share(out, gpus), int32(code)
	}
	d := newDriver(t, ns)
	d.reconcilerOver(admin).FingerprintNamespace = ns
	compute, _ := stdout("thermal-soak", 4)
	throttled, throttledCode := stdout("thermal-soak", 4, simdevice.Throttle)
	power, _ := stdout("power-swing", 2)
	d.script("combined-compute", script{stdout: compute})
	d.script("combined-compute@"+b, script{stdout: throttled, exitCode: throttledCode})
	d.script("combined-power", script{stdout: power})
	d.script("combined-fabric", script{stdout: "miscompares=0\nbus_bandwidth_gbs=180.0\nNCCL_PASS: all-reduce over 2 GPUs\n"})
	d.script("combined-memory", script{stdout: "memory_errors=0\nmiscompares=0\nSTRESSAPPTEST_PASS\n"})

	together := map[string]bool{}
	firstSeen := map[string]time.Time{}
	for step := 0; step < 80; step++ {
		if _, err := d.reconcile("run"); err != nil {
			t.Fatalf("reconcile %d: %v%s", step, err, forbiddenHint(err))
		}
		byNode := map[string][]string{}
		for _, pod := range d.pods("run") {
			if _, seen := firstSeen[pod.Name]; !seen {
				firstSeen[pod.Name] = d.now
			}
			if pod.Status.Phase == corev1.PodSucceeded || pod.Status.Phase == corev1.PodFailed {
				continue
			}
			n := pod.Labels["burnin.glimmer.ai/node"]
			byNode[n] = append(byNode[n], pod.Labels["burnin.glimmer.ai/test"])
			if pod.Spec.ActiveDeadlineSeconds == nil || *pod.Spec.ActiveDeadlineSeconds < 3600 {
				t.Fatalf("pod %s: the stage's 3600 s window was not pinned onto its member", pod.Name)
			}
		}
		if len(byNode) > 1 {
			t.Fatalf("step %d: two nodes loaded at once under a ceiling of one loaded node: %v", step, byNode)
		}
		for n, tests := range byNode {
			if len(tests) != len(combinedMembers) {
				t.Fatalf("step %d: on %s only %v are live — a stage's members start, and run, together", step, n, tests)
			}
			together[n] = true
		}
		if isTerminalPhase(d.getRun("run").Status.Phase) {
			break
		}
		d.playKubelet("run")
		d.advanceClock(10 * time.Second)
	}
	if !together[a] || !together[b] {
		t.Fatalf("the four members did not hold load together on every node: %v", together)
	}
	run := d.run("run", 10)

	// Each member's first pod on a node appeared in the same pass.
	for _, n := range []string{a, b} {
		var at []time.Time
		for name, when := range firstSeen {
			if pod := d.seen[name]; pod != nil && pod.Labels["burnin.glimmer.ai/node"] == n {
				at = append(at, when)
			}
		}
		for _, w := range at {
			if !w.Equal(at[0]) {
				t.Errorf("on %s the members' first pods appeared at different instants: %v", n, at)
				break
			}
		}
	}

	if run.Status.Phase != burninv1alpha1.RunFailed {
		t.Fatalf("phase = %q, want Failed: %s", run.Status.Phase, summarise(run))
	}
	for _, name := range combinedMembers {
		for _, n := range []string{a, b} {
			want := burninv1alpha1.RunPassed
			if name == "combined-compute" && n == b {
				want = burninv1alpha1.RunFailed
			}
			res := resultFor(run, name, n)
			if res == nil || res.Phase != want || res.ErrorRetries != 0 {
				t.Errorf("%s on %s = %+v, want its own %s", name, n, res, want)
			}
		}
	}
	stages := map[string]burninv1alpha1.StageResult{}
	for _, st := range run.Status.Stages {
		stages[st.Node] = st
	}
	if st := stages[a]; st.Name != "combined" || st.Phase != burninv1alpha1.RunPassed || len(st.Tests) != 4 || st.OverlapSeconds <= 0 {
		t.Errorf("stage on %s = %+v, want Passed over four members with a positive overlap", a, st)
	}
	if st := stages[b]; st.Phase != burninv1alpha1.RunFailed || !strings.Contains(st.Message, `"combined-compute" is Failed`) {
		t.Errorf("stage on %s = %+v, want Failed naming the compute runner", b, st)
	}
	if getNode(t, a).Spec.Unschedulable {
		t.Errorf("%s, where the combined load passed, is still cordoned after the run", a)
	}
}

// The same sample on a board with four GPUs: its members ask for eight
// together, so they could never all run at once. The run is refused at
// admission, before anything is cordoned or created.
func TestCombinedLoadSampleRefusedOnABoardTooSmall(t *testing.T) {
	ns := newNamespace(t)
	n := nodeName(t, "combined-small")
	simulatedBoard(t, ns, n, 4, nil)
	applyCombinedSample(t, ns)
	create(t, runFor(ns, "run", "combined-load", []string{n}, nil))

	d := newDriver(t, ns)
	d.reconcilerOver(asShippedServiceAccount(t)).FingerprintNamespace = ns
	run := d.run("run", 5)
	if run.Status.Phase != burninv1alpha1.RunError {
		t.Fatalf("phase = %q, want Error: %s", run.Status.Phase, summarise(run))
	}
	res := resultFor(run, burninv1alpha1.SyntheticResultResolve, "")
	if res == nil || !strings.Contains(res.Message, "InfeasibleStage") ||
		!strings.Contains(res.Message, "nvidia.com/gpu 8 requested together, 4 allocatable") {
		t.Errorf("refusal = %+v, want the summed request named", res)
	}
	if pods := d.pods("run"); len(pods) != 0 {
		t.Errorf("%d pods created for a refused run", len(pods))
	}
	if getNode(t, n).Spec.Unschedulable {
		t.Error("a refused run cordoned its node")
	}
}
