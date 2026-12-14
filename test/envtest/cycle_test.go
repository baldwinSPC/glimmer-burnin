package envtest

import (
	"context"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	burninv1alpha1 "github.com/baldwinSPC/glimmer-burnin/api/v1alpha1"
)

// node-cycle (#764). The bounds a profile can write are enforced by the
// schema, the loop's progress survives the status subresource, and a run
// driven through the operator's own service account cycles only what the
// operator was started to allow, and only on a node it cordoned.

func TestCycleSpecBoundsAreEnforcedByTheSchema(t *testing.T) {
	ns := newNamespace(t)
	cycle := func(over map[string]any) map[string]any {
		c := map[string]any{"method": "Reboot", "cycles": int64(3), "probeTest": "fp"}
		for k, v := range over {
			c[k] = v
		}
		return map[string]any{"kind": "node-cycle", "cycle": c}
	}
	for name, tc := range map[string]struct {
		spec map[string]any
		want string
	}{
		"past the cycle ceiling": {cycle(map[string]any{"cycles": int64(burninv1alpha1.MaxCycles + 1)}), "cycles"},
		"zero cycles":            {cycle(map[string]any{"cycles": int64(0)}), "cycles"},
		"an unknown method":      {cycle(map[string]any{"method": "Unplug"}), "method"},
		"an interface path":      {cycle(map[string]any{"method": "LinkFlap", "interface": "../eth0"}), "interface"},
		"an unlisted reset":      {cycle(map[string]any{"method": "PowerCycle", "resetType": "Nmi"}), "resetType"},
		"a hair-trigger timeout": {cycle(map[string]any{"readyTimeoutSeconds": int64(5)}), "readyTimeoutSeconds"},
	} {
		t.Run(name, func(t *testing.T) {
			err := admin.Create(context.Background(), rawTest(ns, "c-"+strings.ReplaceAll(name, " ", "-"), tc.spec))
			if err == nil {
				t.Fatalf("apiserver ACCEPTED spec.cycle the schema must refuse")
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Errorf("rejected, but not for %q: %v", tc.want, err)
			}
		})
	}
	if err := admin.Create(context.Background(), rawTest(ns, "c-ok", cycle(nil))); err != nil {
		t.Errorf("a well-formed spec.cycle was refused: %v", err)
	}
}

// The loop lives in TestResult.Cycle across reboots; a field the CRD did not
// know would be pruned on the first status write and the loop would restart
// from its baseline every pass.
func TestCycleProgressSurvivesTheApiserver(t *testing.T) {
	ns := newNamespace(t)
	create(t, runFor(ns, "cycling", "nothing", []string{"node-a"}, nil))
	got := getRun(t, ns, "cycling")
	at := metav1.NewTime(time.Unix(1750000000, 0).UTC())
	got.Status.Phase = burninv1alpha1.RunRunning
	got.Status.Results = []burninv1alpha1.TestResult{{
		Name: "cycle", Kind: burninv1alpha1.KindNodeCycle, Scope: burninv1alpha1.ScopeNode,
		Phase: burninv1alpha1.RunRunning, Nodes: []string{"node-a"},
		Cycle: &burninv1alpha1.CycleProgress{
			Attempt: 1, Stage: burninv1alpha1.CycleStageAwaitingReady, Cycle: 3,
			CyclesCompleted: 2, CycleFailures: 1, BootID: "b-2", ActionAt: &at, ReadyMaxSeconds: 241,
			Baseline: map[string]string{"acceleratorCount": "8"},
			Findings: []string{"cycle 1: acceleratorCount 8 -> 7"},
		},
	}}
	if err := admin.Status().Update(context.Background(), got); err != nil {
		t.Fatalf("the apiserver refused a cycle loop's status: %v", err)
	}
	c := getRun(t, ns, "cycling").Status.Results[0].Cycle
	if c == nil || c.Stage != burninv1alpha1.CycleStageAwaitingReady || c.BootID != "b-2" || c.ActionAt == nil ||
		c.Baseline["acceleratorCount"] != "8" || len(c.Findings) != 1 || c.CyclesCompleted != 2 {
		t.Errorf("cycle progress did not survive the round trip: %+v", c)
	}
}

func cycleRun(t *testing.T, ns, node string) {
	t.Helper()
	create(t,
		customTest(ns, "flap", func(bt *burninv1alpha1.BurnInTest) {
			bt.Spec.Kind = burninv1alpha1.KindNodeCycle
			bt.Spec.Runner.Command = nil
			bt.Spec.DurationSeconds = 0
			bt.Spec.Cycle = &burninv1alpha1.CycleSpec{Method: burninv1alpha1.CycleMethodLinkFlap, Cycles: 3, Interface: "enp1s0f1"}
		}),
		profile(ns, "acceptance", nil, burninv1alpha1.ProfileTest{TestRef: "flap"}),
		runFor(ns, "run", "acceptance", []string{node}, nil),
	)
}

func TestNodeCyclingIsRefusedUnlessTheOperatorAllowsIt(t *testing.T) {
	ns := newNamespace(t)
	node := nodeName(t, "cyc-off")
	newNode(t, node)
	cycleRun(t, ns, node)
	d := newDriver(t, ns)
	d.reconcilerOver(asShippedServiceAccount(t)) // no AllowedCycleMethods
	d.advanceClock(5 * time.Minute)              // past the resolve grace period
	run := d.run("run", 10)
	if run.Status.Phase != burninv1alpha1.RunError {
		t.Fatalf("phase = %s, want Error", run.Status.Phase)
	}
	if len(d.pods("run")) != 0 {
		t.Errorf("pods were created for a refused run")
	}
	if getNode(t, node).Spec.Unschedulable {
		t.Errorf("a refused run cordoned %s", node)
	}
}

// Through the shipped RBAC: the link-flap pod is admitted with the host
// network and NET_ADMIN, onto a node the run cordoned, and the run passes on
// the runner's report.
func TestLinkFlapRunsThroughTheShippedServiceAccount(t *testing.T) {
	ns := newNamespace(t)
	node := nodeName(t, "cyc-on")
	n := newNode(t, node)
	n.Status.Addresses = []corev1.NodeAddress{{Type: corev1.NodeInternalIP, Address: "10.1.2.3"}}
	if err := admin.Status().Update(context.Background(), n); err != nil {
		t.Fatal(err)
	}
	cycleRun(t, ns, node)
	d := newDriver(t, ns)
	r := d.reconcilerOver(asShippedServiceAccount(t))
	r.AllowedCycleMethods = map[burninv1alpha1.CycleMethod]bool{burninv1alpha1.CycleMethodLinkFlap: true}
	d.script("flap", script{stdout: "linkFlapsCompleted=3\nlinkFlapFailures=0\nlinkRetrainMaxS=1.200\n"})

	var sawCordoned bool
	for i := 0; i < 3; i++ {
		if _, err := d.reconcile("run"); err != nil {
			t.Fatalf("reconcile: %v%s", err, forbiddenHint(err))
		}
		if pods := d.pods("run"); len(pods) == 1 {
			pod := pods[0]
			sawCordoned = getNode(t, node).Spec.Unschedulable
			if !pod.Spec.HostNetwork {
				t.Errorf("link-flap pod is not on the host network")
			}
			sc := pod.Spec.Containers[0].SecurityContext
			if sc == nil || sc.Capabilities == nil || len(sc.Capabilities.Add) != 1 || sc.Capabilities.Add[0] != "NET_ADMIN" {
				t.Errorf("security context = %+v, want NET_ADMIN only", sc)
			}
			var protected string
			for _, e := range pod.Spec.Containers[0].Env {
				if e.Name == "BURNIN_CYCLE_PROTECTED_IPS" {
					protected = e.Value
				}
			}
			if protected != "10.1.2.3" {
				t.Errorf("BURNIN_CYCLE_PROTECTED_IPS = %q, want the node's InternalIP", protected)
			}
			break
		}
	}
	if !sawCordoned {
		t.Errorf("the link-flap pod existed on a node that was not cordoned")
	}
	run := d.run("run", 20)
	if run.Status.Phase != burninv1alpha1.RunPassed {
		t.Fatalf("phase = %s: %s", run.Status.Phase, summarise(run))
	}
	if got := run.Status.Results[0].Metrics["linkRetrainMaxS"]; got != "1.200" {
		t.Errorf("linkRetrainMaxS = %q", got)
	}
}

// bootNode is what a kubelet reports once its node is back: a boot ID, Ready.
func bootNode(t *testing.T, name, bootID string) {
	t.Helper()
	n := getNode(t, name)
	n.Status.NodeInfo.BootID = bootID
	n.Status.Conditions = []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionTrue}}
	if err := admin.Status().Update(context.Background(), n); err != nil {
		t.Fatalf("boot %s: %v", name, err)
	}
}

// #955: a Reboot cycle after which every device is present, but one GPU's
// PCIe link retrained narrower, FAILS. Before, the post-cycle comparison read
// only counts, slot lists and memory, and this cycle passed.
func TestARebootThatRetrainsALinkNarrowerFails(t *testing.T) {
	ns := newNamespace(t)
	node := nodeName(t, "cyc-x8")
	newNode(t, node)
	bootNode(t, node, "boot-0")
	create(t,
		&burninv1alpha1.BurnInTest{
			ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "fp"},
			Spec: burninv1alpha1.BurnInTestSpec{
				Kind:  burninv1alpha1.KindFingerprintProbe,
				Scope: burninv1alpha1.ScopeNode,
				Runner: &burninv1alpha1.RunnerSpec{
					Image:     "registry.invalid/fingerprint-probe:v1",
					HostPaths: []burninv1alpha1.HostPathMount{{Path: "/sys", MountPath: "/host/sys"}},
				},
			},
		},
		&burninv1alpha1.BurnInTest{
			ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "cycle"},
			Spec: burninv1alpha1.BurnInTestSpec{
				Kind:   burninv1alpha1.KindNodeCycle,
				Scope:  burninv1alpha1.ScopeNode,
				Runner: &burninv1alpha1.RunnerSpec{Image: "registry.invalid/node-cycle:v1"},
				Cycle:  &burninv1alpha1.CycleSpec{Method: burninv1alpha1.CycleMethodReboot, Cycles: 1, ProbeTest: "fp"},
			},
		},
		profile(ns, "acceptance", nil, burninv1alpha1.ProfileTest{TestRef: "cycle"}, burninv1alpha1.ProfileTest{TestRef: "fp"}),
		runFor(ns, "run", "acceptance", []string{node}, nil),
	)

	const healthy = "acceleratorCount=2\npciAddresses=0000:3b:00.0,0000:5e:00.0\ncpuCount=64\nmemoryTotalGB=1031.2\n" +
		"nvmeCount=1\nnvmePciAddresses=0000:02:00.0\ndimmCount=16\n" +
		"pcieLinksDegraded=0\npcieUpstreamLinksDegraded=0\npcieDevicesAerFatal=0\npcieDevicesAerNonfatal=0\n" +
		"fabricLinkPortsNotActive=0\nfabricLinkRateMinGbps=400\n"
	narrower := strings.Replace(healthy, "pcieLinksDegraded=0", "pcieLinksDegraded=1\npcieLinkDetail=0000:5e:00.0 gpu x8/x16 32.0/32.0 GT/s", 1)

	d := newDriver(t, ns)
	r := d.reconcilerOver(asShippedServiceAccount(t))
	r.AllowedCycleMethods = map[burninv1alpha1.CycleMethod]bool{burninv1alpha1.CycleMethodReboot: true}
	d.script("fp", script{stdout: healthy})
	d.script("cycle#base", script{stdout: healthy})
	d.script("cycle#probe", script{stdout: narrower})
	d.script("cycle#act", script{linger: true}) // a reboot pod is ended by its node's reboot

	cycle := func() *burninv1alpha1.CycleProgress {
		res := resultFor(d.getRun("run"), "cycle", node)
		if res == nil {
			return nil
		}
		return res.Cycle
	}
	rebooted := false
	for i := 0; i < 40 && !isTerminalPhase(d.getRun("run").Status.Phase); i++ {
		if _, err := d.reconcile("run"); err != nil {
			t.Fatalf("reconcile %d: %v%s", i, err, forbiddenHint(err))
		}
		if c := cycle(); c != nil && c.Stage == burninv1alpha1.CycleStageAwaitingReady && !rebooted {
			bootNode(t, node, "boot-1")
			rebooted = true
		}
		d.playKubelet("run")
	}
	if !rebooted {
		t.Fatalf("the loop never reached AwaitingReady: %s", summarise(d.getRun("run")))
	}
	res := resultFor(d.getRun("run"), "cycle", node)
	if res == nil || res.Phase != burninv1alpha1.RunFailed {
		t.Fatalf("cycle result = %+v, want Failed: %s", res, summarise(d.getRun("run")))
	}
	for _, want := range []string{"cycle 1", "pcieLinksDegraded 0 -> 1", "0000:5e:00.0 gpu x8/x16"} {
		if !strings.Contains(res.Message, want) {
			t.Errorf("message %q does not name %q", res.Message, want)
		}
	}
	if res.Metrics["cycleFailures"] != "1" || res.Metrics["cyclesCompleted"] != "1" {
		t.Errorf("metrics = %v", res.Metrics)
	}
	if c := res.Cycle; c == nil || c.Baseline["pcieLinksDegraded"] != "0" {
		t.Errorf("the baseline did not keep the link reading it was compared with: %+v", c)
	}
}
