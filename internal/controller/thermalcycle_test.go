package controller

import (
	"strconv"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	burninv1alpha1 "github.com/baldwinSPC/glimmer-burnin/api/v1alpha1"
)

// Thermal cycling (#943). The soak's own rules are soak_test.go's; these are
// the loop around them: a baseline health check, a cool-down after every load
// window, a post-cycle health check that fails closed, and the deferred pass.

const thermalIdle = 600

// healthOut is the health test's report: what it saw, its lifetime ECC
// counters and an idle temperature.
func healthOut(devices, ecc, tempC string) string {
	return "devicesVisible=" + devices + "\neccUncorrectedLifetime=" + ecc + "\nremappedRows=0\ngpuTempC=" + tempC + "\n"
}

func thermalSoakTest(cycles int32, powerCycleTest string) *burninv1alpha1.BurnInTest {
	bt := soakTest("soak", cycles*900, 900)
	bt.Spec.Soak.ThermalCycle = &burninv1alpha1.ThermalCycleSpec{
		IdleSeconds: thermalIdle, HealthTest: "health", PowerCycleTest: powerCycleTest,
	}
	return bt
}

func thermalHealthTest() *burninv1alpha1.BurnInTest {
	return &burninv1alpha1.BurnInTest{
		ObjectMeta: metav1.ObjectMeta{Namespace: "burnin", Name: "health"},
		Spec: burninv1alpha1.BurnInTestSpec{
			Kind:   burninv1alpha1.KindHostHealth,
			Scope:  burninv1alpha1.ScopeNode,
			Runner: &burninv1alpha1.RunnerSpec{Image: "example.invalid/host-health:dev"},
		},
	}
}

func thermalHarness(t *testing.T, cycles int32, extra ...burninv1alpha1.ProfileTest) *harness {
	t.Helper()
	return newHarness(t,
		cycleNode("spark-a"),
		thermalSoakTest(cycles, ""),
		thermalHealthTest(),
		profile("acceptance", nil, false, append([]burninv1alpha1.ProfileTest{testRef("soak"), testRef("health")}, extra...)...),
		newRun("run1", "acceptance", "spark-a"),
	)
}

func (h *harness) thermalResult() *burninv1alpha1.TestResult {
	h.t.Helper()
	return resultFor(h.run("run1"), "soak", "spark-a")
}

// loadPod is the soak segment's pod for one attempt: the pod of that attempt
// that is not one of the loop's health or power-cycle pods.
func (h *harness) loadPod(attempt string) *corev1.Pod {
	h.t.Helper()
	for i := 0; i < 6; i++ {
		for _, p := range h.allPods("run1") {
			if p.Labels[labelAttempt()] == attempt && p.Labels[labelCycleStep()] == "" {
				return p
			}
		}
		h.reconcile("run1")
	}
	h.t.Fatalf("no load pod for attempt %s; result %+v", attempt, h.thermalResult())
	return nil
}

func (h *harness) healthCheck(role, out string) {
	h.t.Helper()
	pod := h.cyclePod("run1", role)
	h.startPod(pod)
	h.finishPod(pod, 0, out, "Completed")
	h.reconcile("run1")
}

func (h *harness) loadWindow(attempt, peak string) {
	h.t.Helper()
	pod := h.loadPod(attempt)
	h.startPod(pod)
	h.reconcile("run1")
	h.finishPod(pod, 0, thermalSegmentStdout("900", peak, "83.2", "0"), "Completed")
	h.reconcile("run1")
}

// coolDown asserts nothing is launched before idleSeconds, then lets it pass.
func (h *harness) coolDown(cycle string) {
	h.t.Helper()
	if st := h.thermalResult().ThermalCycle.Stage; st != burninv1alpha1.ThermalStageIdle {
		h.t.Fatalf("cycle %s: stage %s after the load window, want Idle", cycle, st)
	}
	pods := len(h.allPods("run1"))
	h.nowVal = h.nowVal.Add((thermalIdle - 1) * time.Second)
	h.reconcile("run1")
	if n := len(h.allPods("run1")); n != pods {
		h.t.Fatalf("cycle %s: a pod was launched during the cool-down", cycle)
	}
	if !h.node("spark-a").Spec.Unschedulable {
		h.t.Fatalf("cycle %s: the node was released during the cool-down", cycle)
	}
	h.nowVal = h.nowVal.Add(2 * time.Second)
	h.reconcile("run1")
}

func TestThermalCycle_ThreeCyclesPassAndRecordEachSwing(t *testing.T) {
	h := thermalHarness(t, 3)
	h.healthCheck("tc0-health", healthOut("1", "2", "35"))
	if got := h.thermalResult().ThermalCycle; got.Stage != burninv1alpha1.ThermalStageLoad || got.Baseline["eccUncorrectedLifetime"] != "2" {
		t.Fatalf("after the baseline: %+v", got)
	}
	attempt := 1
	for c, peak := range []string{"80.0", "82.0", "71.0"} {
		cycle := itoa(c + 1)
		h.loadWindow(itoa(attempt), peak)
		attempt++
		h.coolDown(cycle)
		h.healthCheck("tc"+cycle+"-health", healthOut("1", "2", "36"))
	}
	res := h.thermalResult()
	if res.Phase != burninv1alpha1.RunPassed {
		t.Fatalf("phase %s: %s", res.Phase, res.Message)
	}
	if res.Metrics["thermalCyclesCompleted"] != "3" || res.Metrics["thermalSwingMinC"] != "35.0" || res.Metrics["thermalEccGrowth"] != "0" {
		t.Errorf("thermal metrics = %v", res.Metrics)
	}
	if res.SegmentsCompleted != 3 || res.Metrics["elapsedS"] != "2700" {
		t.Errorf("the soak's own aggregate is missing: segments %d, metrics %v", res.SegmentsCompleted, res.Metrics)
	}
	recs := res.ThermalCycle.Cycles
	if len(recs) != 3 || recs[0].PeakC != "80.0" || recs[0].IdleC != "36" || recs[0].SwingC != "44.0" {
		t.Errorf("per-cycle records = %+v", recs)
	}
}

// The last window's pass waits for its cool-down and health check: a part that
// loses a device on the final contraction must not have passed already.
func TestThermalCycle_TheLastWindowDoesNotPassBeforeItsHealthCheck(t *testing.T) {
	h := thermalHarness(t, 1)
	h.healthCheck("tc0-health", healthOut("1", "0", "35"))
	h.loadWindow("1", "80")
	if res := h.thermalResult(); res.Phase.IsTerminal() {
		t.Fatalf("the soak settled %s before its last cool-down: %s", res.Phase, res.Message)
	}
	h.coolDown("1")
	h.healthCheck("tc1-health", healthOut("0", "0", "35"))
	res := h.thermalResult()
	if res.Phase != burninv1alpha1.RunFailed || !strings.Contains(res.Message, "devicesVisible 1 -> 0") {
		t.Fatalf("phase %s, message %q; want Failed naming the lost device", res.Phase, res.Message)
	}
}

func TestThermalCycle_FailsClosed(t *testing.T) {
	for name, tc := range map[string]struct {
		after, want string
		exit        int
	}{
		"a device missing after a cycle": {healthOut("0", "0", "35"), "a device present at baseline is missing", 0},
		"ECC growth past the gate":       {healthOut("1", "3", "35"), "grew by 3", 0},
		"an ECC counter no longer read":  {"devicesVisible=1\nremappedRows=0\n", "eccUncorrectedLifetime was 0 at baseline", 0},
		"a failing health check":         {healthOut("1", "0", "35"), "post-cycle health check (health) failed", 1},
	} {
		t.Run(name, func(t *testing.T) {
			h := thermalHarness(t, 3)
			h.healthCheck("tc0-health", healthOut("1", "0", "35"))
			h.loadWindow("1", "80")
			h.coolDown("1")
			pod := h.cyclePod("run1", "tc1-health")
			h.startPod(pod)
			h.finishPod(pod, tc.exit, tc.after, "Completed")
			h.reconcile("run1")
			res := h.thermalResult()
			if res.Phase != burninv1alpha1.RunFailed || !strings.Contains(res.Message, tc.want) {
				t.Fatalf("phase %s, message %q; want Failed containing %q", res.Phase, res.Message, tc.want)
			}
			if res.SegmentsCompleted != 1 {
				t.Errorf("segments completed = %d, want 1: the soak must stop at the failed cycle", res.SegmentsCompleted)
			}
		})
	}
}

func TestThermalCycle_ECCGrowthWithinTheGatePasses(t *testing.T) {
	soak := thermalSoakTest(1, "")
	two := int32(2)
	soak.Spec.Soak.ThermalCycle.MaxEccGrowth = &two
	h := newHarness(t,
		cycleNode("spark-a"),
		soak,
		thermalHealthTest(),
		profile("acceptance", nil, false, testRef("soak"), testRef("health")),
		newRun("run1", "acceptance", "spark-a"),
	)
	h.healthCheck("tc0-health", healthOut("1", "0", "35"))
	h.loadWindow("1", "80")
	h.coolDown("1")
	h.healthCheck("tc1-health", healthOut("1", "2", "35"))
	if res := h.thermalResult(); res.Phase != burninv1alpha1.RunPassed || res.Metrics["thermalEccGrowth"] != "2" {
		t.Fatalf("phase %s (%s), metrics %v", res.Phase, res.Message, res.Metrics)
	}
}

// With powerCycleTest every cool-down reboots the node under cycle.go's gates,
// and the loop resumes from status across a manager restart taken while the
// node is down.
func TestThermalCycle_PowerCyclesEachCoolDownAndResumesAcrossARestart(t *testing.T) {
	h := newHarness(t,
		cycleNode("spark-a"),
		thermalSoakTest(2, "cycle"),
		thermalHealthTest(),
		cycleTest("cycle", burninv1alpha1.CycleMethodReboot, 1),
		probeTest("fp"),
		profile("acceptance", nil, false, testRef("soak"), testRef("health"), testRef("cycle"), testRef("fp")),
		newRun("run1", "acceptance", "spark-a"),
	)
	allowCycling(h, burninv1alpha1.CycleMethodReboot)
	h.healthCheck("tc0-health", healthOut("1", "0", "35"))
	attempt := 1
	for c := 1; c <= 2; c++ {
		cycle := itoa(c)
		h.loadWindow(itoa(attempt), "80")
		attempt++
		if st := h.thermalResult().ThermalCycle.Stage; st != burninv1alpha1.ThermalStageAction {
			t.Fatalf("cycle %d: stage %s after the window, want Action", c, st)
		}
		h.reconcile("run1") // the boot ID is persisted before the pod exists
		if got := h.thermalResult().ThermalCycle.BootID; got != "boot-"+itoa(c-1) {
			t.Fatalf("cycle %d: recorded boot ID %q (%+v, %s)", c, got, h.thermalResult().ThermalCycle, h.thermalResult().Message)
		}
		act := h.cyclePod("run1", "tc"+cycle+"-act")
		if !act.Spec.HostPID || envOf(act, "BURNIN_CYCLE_ACTION") != "reboot" {
			t.Fatalf("cycle %d: the action pod is not the node-cycle test's reboot pod", c)
		}
		h.startPod(act)
		h.reconcile("run1") // -> AwaitingReady
		h.finishPod(act, 137, "", "Error")
		h.r = h.newReconciler() // the manager restarts while the node is down
		allowCycling(h, burninv1alpha1.CycleMethodReboot)
		h.reconcile("run1")
		if st := h.thermalResult().ThermalCycle.Stage; st != burninv1alpha1.ThermalStageAwaitingReady {
			t.Fatalf("cycle %d: stage %s with the old boot ID, want AwaitingReady", c, st)
		}
		h.rebootNode("spark-a", "boot-"+cycle, true)
		h.reconcile("run1")
		h.coolDown(cycle)
		h.healthCheck("tc"+cycle+"-health", healthOut("1", "0", "36"))
	}
	res := h.thermalResult()
	if res.Phase != burninv1alpha1.RunPassed || res.Metrics["thermalCyclesCompleted"] != "2" {
		t.Fatalf("phase %s (%s), metrics %v", res.Phase, res.Message, res.Metrics)
	}
}

func TestThermalCycle_PowerCycleIsRefusedUnlessTheOperatorAllowsIt(t *testing.T) {
	h := newHarness(t,
		cycleNode("spark-a"),
		thermalSoakTest(2, "cycle"),
		thermalHealthTest(),
		cycleTest("cycle", burninv1alpha1.CycleMethodReboot, 1),
		probeTest("fp"),
		profile("acceptance", nil, false, testRef("soak"), testRef("health"), testRef("cycle"), testRef("fp")),
		newRun("run1", "acceptance", "spark-a"),
	)
	h.reconcileUntilSettled("run1")
	if run := h.run("run1"); run.Status.Phase != burninv1alpha1.RunError {
		t.Fatalf("phase = %s, want Error", run.Status.Phase)
	}
	if n := len(h.allPods("run1")); n != 0 {
		t.Errorf("%d pod(s) created for a refused run", n)
	}
}

// A gate on the loop's own metric is applied once, after the last cool-down,
// when the metric exists — not at the last window, where it would be absent
// and fail closed on a soak that cycled properly.
func TestThermalCycle_AGateOnTheSwingIsJudgedAfterTheLastHealthCheck(t *testing.T) {
	for _, tc := range []struct {
		floor string
		want  burninv1alpha1.RunPhase
	}{{"40", burninv1alpha1.RunPassed}, {"50", burninv1alpha1.RunFailed}} {
		t.Run(tc.floor, func(t *testing.T) {
			soak := thermalSoakTest(1, "")
			soak.Spec.Thresholds = []burninv1alpha1.Threshold{{Metric: "thermalSwingMinC", Comparison: burninv1alpha1.GTE, Value: tc.floor}}
			h := newHarness(t,
				cycleNode("spark-a"),
				soak,
				thermalHealthTest(),
				profile("acceptance", nil, false, testRef("soak"), testRef("health")),
				newRun("run1", "acceptance", "spark-a"),
			)
			h.healthCheck("tc0-health", healthOut("1", "0", "35"))
			h.loadWindow("1", "80")
			if res := h.thermalResult(); res.Phase.IsTerminal() {
				t.Fatalf("settled %s at the last window, before the swing existed: %s", res.Phase, res.Message)
			}
			h.coolDown("1")
			h.healthCheck("tc1-health", healthOut("1", "0", "36"))
			if res := h.thermalResult(); res.Phase != tc.want {
				t.Fatalf("phase %s (%s), want %s", res.Phase, res.Message, tc.want)
			}
		})
	}
}

// spec.resumeFrom carries a thermal cycling soak's completed windows exactly as
// it does a plain soak's. The loop's first pod is its baseline, not a load
// window, so the import has to happen there; the new run then takes its own
// baseline and loads only the window still owed.
func TestThermalCycle_ResumeFromContinuesAtTheFirstWindowOwed(t *testing.T) {
	h := newHarness(t)
	prior := priorRun(h.nowVal, burninv1alpha1.RunError, burninv1alpha1.RunError)
	prior.Status.Results[0].ThermalCycle = &burninv1alpha1.ThermalCycleProgress{
		Stage: burninv1alpha1.ThermalStageHealth, Cycle: 2, CyclesCompleted: 1, SwingMinC: "40.0",
		Cycles: []burninv1alpha1.ThermalCycleRecord{{Cycle: 1, PeakC: "80.0", IdleC: "40", SwingC: "40.0"}, {Cycle: 2, PeakC: "81.0"}},
	}
	h = newHarness(t,
		cycleNode("spark-a"),
		thermalSoakTest(3, ""),
		thermalHealthTest(),
		profile("acceptance", nil, false, testRef("soak"), testRef("health")),
		prior,
		resumingRun(),
	)
	h.healthCheck("tc0-health", healthOut("1", "2", "35"))
	got := h.thermalResult()
	if got.ThermalCycle.Stage != burninv1alpha1.ThermalStageLoad || got.ThermalCycle.Cycle != 3 || got.SegmentsCompleted != 2 {
		t.Fatalf("after the baseline: segments %d, progress %+v — want the two windows carried and cycle 3 next",
			got.SegmentsCompleted, got.ThermalCycle)
	}
	if got.Continuity == nil || got.Continuity.ResumedFrom != "run0" {
		t.Fatalf("continuity = %+v, want ResumedFrom run0", got.Continuity)
	}
	h.loadWindow("1", "79.0")
	h.coolDown("3")
	h.healthCheck("tc3-health", healthOut("1", "2", "37"))

	res := h.thermalResult()
	if res.Phase != burninv1alpha1.RunPassed {
		t.Fatalf("phase %s: %s", res.Phase, res.Message)
	}
	if res.SegmentsCompleted != 3 || len(res.Attempts) != 1 {
		t.Errorf("segmentsCompleted = %d over %d attempt(s), want 3 over 1 — two were carried", res.SegmentsCompleted, len(res.Attempts))
	}
	if res.Metrics["thermalCyclesCompleted"] != "2" || len(res.ThermalCycle.Cycles) != 3 {
		t.Errorf("cycles completed %q over %d record(s), want the carried one plus this run's", res.Metrics["thermalCyclesCompleted"], len(res.ThermalCycle.Cycles))
	}
}

// The cross-segment reference (#763) rides on a thermal cycling soak (#943):
// the cool-downs and health pods in between must not break the seed rotation,
// the digest carry or the fold, so the gates config/samples/thermal-cycle.yaml
// sets (referenceDrift Equal 0, referenceChecked >= cycles-2) hold through the
// loop exactly as they do on a plain segmented soak, and still fail a part
// whose answer moved. The load pods here answer as the runner does
// (runners/common/device_fold.h): they echo the seed they were handed, print
// the digest those operands give, and print reference_checked /
// reference_drift only when a digest was carried to them.
func TestThermalCycle_CarriesTheReferenceSeedAndFoldsItsDrift(t *testing.T) {
	const cycles = 4
	for name, tc := range map[string]struct {
		driftCycle  int // the cycle whose device 1 computes a different answer; 0 for none
		want        burninv1alpha1.RunPhase
		drift       string
		driftByDev  string
		worstDevice string
	}{
		"steady":                     {0, burninv1alpha1.RunPassed, "0", "0:0,1:0", ""},
		"device 1 drifts in cycle 3": {3, burninv1alpha1.RunFailed, "1", "0:0,1:1", "1"},
		"device 1 drifts in cycle 4": {4, burninv1alpha1.RunFailed, "1", "0:0,1:1", "1"},
	} {
		t.Run(name, func(t *testing.T) {
			soak := thermalSoakTest(cycles, "")
			soak.Spec.Thresholds = []burninv1alpha1.Threshold{
				{Metric: "referenceDrift", Comparison: burninv1alpha1.EQ, Value: "0"},
				{Metric: "referenceChecked", Comparison: burninv1alpha1.GTE, Value: itoa(cycles - seedVariants)},
				{Metric: "thermalCyclesCompleted", Comparison: burninv1alpha1.GTE, Value: itoa(cycles)},
			}
			h := newHarness(t,
				cycleNode("spark-a"),
				soak,
				thermalHealthTest(),
				profile("acceptance", nil, false, testRef("soak"), testRef("health")),
				newRun("run1", "acceptance", "spark-a"),
			)
			uid := string(h.run("run1").UID)
			seedFor := func(i int) string { return strconv.FormatUint(uint64(segmentSeed(uid, int32(i))), 10) }
			// The same operands give the same answer: one digest per seed.
			digestFor := map[string]string{seedFor(0): "1001", seedFor(1): "2002"}
			if len(digestFor) != seedVariants {
				t.Fatal("the run's two seeds collide")
			}

			h.healthCheck("tc0-health", healthOut("1", "0", "35"))
			for c := 1; c <= cycles; c++ {
				pod := h.loadPod(itoa(c))
				seed := envOf(pod, segmentSeedEnv)
				if want := seedFor(c - 1); seed != want {
					t.Fatalf("cycle %d: load pod seed %q, want %q (segment %d's)", c, seed, want, c-1)
				}
				carried := envOf(pod, referenceDigestEnv)
				if c <= seedVariants {
					if carried != "" {
						t.Fatalf("cycle %d: carried digest %q before any segment ran its seed", c, carried)
					}
				} else if carried != digestFor[seed] {
					t.Fatalf("cycle %d: carried digest %q, want %q from cycle %d — the cool-down lost the carry", c, carried, digestFor[seed], c-seedVariants)
				}
				dev0, dev1 := digestFor[seed], digestFor[seed]
				if c == tc.driftCycle {
					dev1 = "9009"
				}
				node := dev0 // the node digest moves when any device's does
				if dev1 != dev0 {
					node = "7007"
				}
				out := thermalSegmentStdout("900", "80.0", "83.2", "0") +
					"reference_seed=" + seed + "\nreference_digest=" + node + "\n" +
					"reference_device_digests=0:" + dev0 + ",1:" + dev1 + "\n"
				if carried != "" {
					drift := "0"
					if carried != node {
						drift = "1"
					}
					out += "reference_checked=1\nreference_drift=" + drift + "\n"
				}
				h.startPod(pod)
				h.reconcile("run1")
				h.finishPod(pod, 0, out, "Completed")
				h.reconcile("run1")
				h.coolDown(itoa(c))
				h.healthCheck("tc"+itoa(c)+"-health", healthOut("1", "0", "36"))
			}

			res := h.thermalResult()
			if res.Phase != tc.want {
				t.Fatalf("phase %s, want %s: %s (metrics %v)", res.Phase, tc.want, res.Message, res.Metrics)
			}
			for k, want := range map[string]string{
				"referenceChecked":          itoa(cycles - seedVariants),
				"referenceDrift":            tc.drift,
				"thermalCyclesCompleted":    itoa(cycles),
				referenceDriftDevicesMetric: tc.driftByDev,
				referenceDriftWorstMetric:   tc.worstDevice,
			} {
				if got := res.Metrics[k]; got != want {
					t.Errorf("%s = %q, want %q (metrics %v)", k, got, want, res.Metrics)
				}
			}
		})
	}
}
