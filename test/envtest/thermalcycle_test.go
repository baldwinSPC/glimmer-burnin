package envtest

import (
	"context"
	"fmt"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"

	burninv1alpha1 "github.com/baldwinSPC/glimmer-burnin/api/v1alpha1"
)

// Thermal cycling (#943) against a real apiserver: a three-cycle soak whose
// every cool-down reboots the node, driven through the operator's shipped
// service account. The power cycles are simulated — envtest has no kubelet
// and no machine — by moving the Node to a new boot ID and Ready, which is
// all the operator reads. The manager is restarted while the node is down, so
// the loop must resume from what the apiserver kept of TestResult.ThermalCycle.

const (
	thermalWindow = "elapsedS=300\ngpuTempC=81.5\nTHERMAL_SOAK_PASS\n"
	thermalHealth = "devicesVisible=4\neccUncorrectedLifetime=0\nremappedRows=0\ngpuTempC=34.0\n"
	thermalProbe  = "acceleratorCount=4\ncpuCount=64\nmemoryTotalGB=512\nnvmeCount=1\n"
)

func TestThermalCyclingSoakResumesAfterASimulatedPowerCycle(t *testing.T) {
	ns := newNamespace(t)
	node := nodeName(t, "thermal")
	n := newNode(t, node)
	n.Status.NodeInfo.BootID = "boot-0"
	n.Status.Conditions = []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionTrue}}
	if err := admin.Status().Update(context.Background(), n); err != nil {
		t.Fatal(err)
	}
	clearLifecycleTaints(t, node)
	create(t,
		customTest(ns, "soak", func(bt *burninv1alpha1.BurnInTest) {
			bt.Spec.DurationSeconds = 900
			bt.Spec.Soak = &burninv1alpha1.SoakSpec{
				SegmentSeconds: 300,
				ThermalCycle: &burninv1alpha1.ThermalCycleSpec{
					IdleSeconds: 60, HealthTest: "health", PowerCycleTest: "reboot",
				},
			}
			bt.Spec.Thresholds = []burninv1alpha1.Threshold{
				{Metric: "thermalSwingMinC", Comparison: burninv1alpha1.GTE, Value: "40"},
			}
		}),
		customTest(ns, "health", nil),
		customTest(ns, "reboot", func(bt *burninv1alpha1.BurnInTest) {
			bt.Spec.Kind = burninv1alpha1.KindNodeCycle
			bt.Spec.Runner.Command = nil
			bt.Spec.DurationSeconds = 0
			bt.Spec.Cycle = &burninv1alpha1.CycleSpec{Method: burninv1alpha1.CycleMethodReboot, Cycles: 1, ProbeTest: "fp"}
		}),
		customTest(ns, "fp", func(bt *burninv1alpha1.BurnInTest) {
			bt.Spec.Kind = burninv1alpha1.KindFingerprintProbe
			bt.Spec.Runner.Command = nil
		}),
		profile(ns, "thermal", nil,
			burninv1alpha1.ProfileTest{TestRef: "soak"},
			burninv1alpha1.ProfileTest{TestRef: "health"},
			burninv1alpha1.ProfileTest{TestRef: "reboot"},
			burninv1alpha1.ProfileTest{TestRef: "fp"},
		),
		runFor(ns, "run", "thermal", []string{node}, nil),
	)

	d := newDriver(t, ns)
	sa := asShippedServiceAccount(t)
	restart := func() {
		r := d.reconcilerOver(sa)
		r.AllowedCycleMethods = map[burninv1alpha1.CycleMethod]bool{burninv1alpha1.CycleMethodReboot: true}
	}
	restart()
	d.script("soak", script{stdout: thermalWindow}).
		script("soak#health", script{stdout: thermalHealth}).
		script("soak#act", script{}).
		script("health", script{stdout: thermalHealth}).
		script("reboot#base", script{stdout: thermalProbe}).
		script("reboot#probe", script{stdout: thermalProbe}).
		script("reboot#act", script{}).
		script("fp", script{stdout: thermalProbe})

	boots, restarts := 0, 0
	stages := map[burninv1alpha1.ThermalCycleStage]bool{}
	var run *burninv1alpha1.BurnInRun
	for step := 0; step < 200; step++ {
		if _, err := d.reconcile("run"); err != nil {
			t.Fatalf("reconcile %d: %v%s", step, err, forbiddenHint(err))
		}
		run = d.getRun("run")
		if isTerminalPhase(run.Status.Phase) {
			break
		}
		for _, res := range run.Status.Results {
			var awaiting bool
			var bootID string
			switch {
			case res.ThermalCycle != nil && !res.Phase.IsTerminal():
				stages[res.ThermalCycle.Stage] = true
				if res.ThermalCycle.Stage == burninv1alpha1.ThermalStageIdle {
					d.advanceClock(61 * time.Second)
				}
				awaiting, bootID = res.ThermalCycle.Stage == burninv1alpha1.ThermalStageAwaitingReady, res.ThermalCycle.BootID
			case res.Cycle != nil && !res.Phase.IsTerminal():
				awaiting, bootID = res.Cycle.Stage == burninv1alpha1.CycleStageAwaitingReady, res.Cycle.BootID
			}
			if !awaiting || getNode(t, node).Status.NodeInfo.BootID != bootID {
				continue
			}
			// The node is down. Restart the manager now, once per power
			// cycle of the soak, and bring the node back under a new boot.
			if res.ThermalCycle != nil {
				restart()
				restarts++
			}
			boots++
			back := getNode(t, node)
			back.Status.NodeInfo.BootID = fmt.Sprintf("boot-%d", boots)
			if err := admin.Status().Update(context.Background(), back); err != nil {
				t.Fatal(err)
			}
			clearLifecycleTaints(t, node)
		}
		d.playKubelet("run")
	}
	if run.Status.Phase != burninv1alpha1.RunPassed {
		t.Fatalf("phase = %s: %s\n%+v", run.Status.Phase, summarise(run), resultFor(run, "soak", node).ThermalCycle)
	}
	if restarts != 3 || boots != 4 {
		t.Errorf("simulated %d power cycles of the soak and %d boots in all, want 3 and 4 (one more for the standalone node-cycle test)", restarts, boots)
	}
	for _, st := range []burninv1alpha1.ThermalCycleStage{
		burninv1alpha1.ThermalStageBaseline, burninv1alpha1.ThermalStageLoad, burninv1alpha1.ThermalStageAction,
		burninv1alpha1.ThermalStageAwaitingReady, burninv1alpha1.ThermalStageIdle, burninv1alpha1.ThermalStageHealth,
	} {
		if !stages[st] {
			t.Errorf("the loop was never seen at stage %s", st)
		}
	}
	res := resultFor(run, "soak", node)
	if res == nil || res.ThermalCycle == nil {
		t.Fatalf("no thermal cycle progress survived the apiserver: %+v", res)
	}
	if res.Metrics["thermalCyclesCompleted"] != "3" || res.Metrics["thermalSwingMinC"] != "47.5" || res.SegmentsCompleted != 3 {
		t.Errorf("metrics %v, segments %d", res.Metrics, res.SegmentsCompleted)
	}
	if got := len(res.ThermalCycle.Cycles); got != 3 || res.ThermalCycle.Cycles[2].SwingC != "47.5" {
		t.Errorf("per-cycle records = %+v", res.ThermalCycle.Cycles)
	}
	if getNode(t, node).Spec.Unschedulable {
		t.Errorf("the node is still cordoned after the run")
	}
}

// clearLifecycleTaints does what the node lifecycle controller does once a
// node reports Ready, and envtest runs no such controller: it lifts the
// not-ready and unreachable taints. The apiserver's TaintNodesByCondition
// admission puts not-ready on every Node it creates, and the soak pauses a
// segment on a node that carries it, so a simulated reboot that only moved
// the boot ID would leave the node looking down for good.
func clearLifecycleTaints(t *testing.T, name string) {
	t.Helper()
	n := getNode(t, name)
	kept := n.Spec.Taints[:0]
	for _, taint := range n.Spec.Taints {
		if taint.Key != corev1.TaintNodeNotReady && taint.Key != corev1.TaintNodeUnreachable {
			kept = append(kept, taint)
		}
	}
	if len(kept) == len(n.Spec.Taints) {
		return
	}
	n.Spec.Taints = kept
	if err := admin.Update(context.Background(), n); err != nil {
		t.Fatal(err)
	}
}
