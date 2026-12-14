package controller

import (
	"context"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	burninv1alpha1 "github.com/baldwinSPC/glimmer-burnin/api/v1alpha1"
)

// The probe's output on a healthy node, and on the same node after a cycle
// that lost an accelerator and a drive.
const (
	probeFull = "acceleratorCount=4\npciAddresses=0000:01:00.0,0000:41:00.0,0000:81:00.0,0000:c1:00.0\n" +
		"cpuCount=64\nmemoryTotalGB=1031.2\nnvmeCount=2\nnvmePciAddresses=0000:02:00.0,0000:03:00.0\n"
	probeLost = "acceleratorCount=3\npciAddresses=0000:01:00.0,0000:41:00.0,0000:c1:00.0\n" +
		"cpuCount=64\nmemoryTotalGB=1031.1\nnvmeCount=1\nnvmePciAddresses=0000:02:00.0\n"
)

func cycleNode(name string) *corev1.Node {
	n := gb10Node(name)
	n.Status.NodeInfo.BootID = "boot-0"
	n.Status.Conditions = []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionTrue}}
	n.Status.Addresses = []corev1.NodeAddress{
		{Type: corev1.NodeInternalIP, Address: "10.0.0.5"},
		{Type: corev1.NodeHostName, Address: name},
	}
	return n
}

func probeTest(name string) *burninv1alpha1.BurnInTest {
	return &burninv1alpha1.BurnInTest{
		ObjectMeta: metav1.ObjectMeta{Namespace: "burnin", Name: name},
		Spec: burninv1alpha1.BurnInTestSpec{
			Kind:  burninv1alpha1.KindFingerprintProbe,
			Scope: burninv1alpha1.ScopeNode,
			Runner: &burninv1alpha1.RunnerSpec{
				Image:     "example.invalid/fingerprint-probe:dev",
				HostPaths: []burninv1alpha1.HostPathMount{{Path: "/sys", MountPath: "/host/sys"}},
			},
		},
	}
}

func cycleTest(name string, method burninv1alpha1.CycleMethod, cycles int32) *burninv1alpha1.BurnInTest {
	bt := &burninv1alpha1.BurnInTest{
		ObjectMeta: metav1.ObjectMeta{Namespace: "burnin", Name: name},
		Spec: burninv1alpha1.BurnInTestSpec{
			Kind:   burninv1alpha1.KindNodeCycle,
			Scope:  burninv1alpha1.ScopeNode,
			Runner: &burninv1alpha1.RunnerSpec{Image: "example.invalid/node-cycle:dev"},
			Cycle:  &burninv1alpha1.CycleSpec{Method: method, Cycles: cycles},
		},
	}
	switch method {
	case burninv1alpha1.CycleMethodLinkFlap:
		bt.Spec.Cycle.Interface = "enp1s0f1"
	case burninv1alpha1.CycleMethodPowerCycle:
		bt.Spec.Cycle.ProbeTest = "fp"
		bt.Spec.Redfish = &burninv1alpha1.RedfishSpec{Endpoint: "https://{node}-bmc.example.invalid", CredentialsSecret: "bmc"}
	default:
		bt.Spec.Cycle.ProbeTest = "fp"
	}
	return bt
}

func allowCycling(h *harness, methods ...burninv1alpha1.CycleMethod) {
	h.r.AllowedCycleMethods = map[burninv1alpha1.CycleMethod]bool{}
	for _, m := range methods {
		h.r.AllowedCycleMethods[m] = true
	}
}

// cyclePod reconciles until the loop's pod for role exists.
func (h *harness) cyclePod(run, role string) *corev1.Pod {
	h.t.Helper()
	for i := 0; i < 10; i++ {
		for _, p := range h.allPods(run) {
			if p.Labels[labelCycleStep()] == role {
				return p
			}
		}
		h.reconcile(run)
	}
	h.t.Fatalf("no %s pod after 10 reconciles; result: %+v", role, h.cycleResult(run))
	return nil
}

func (h *harness) cycleResult(run string) *burninv1alpha1.TestResult {
	h.t.Helper()
	return resultFor(h.run(run), "cycle", "spark-a")
}

// rebootNode is what the node reports once it is back: a new boot ID, Ready.
func (h *harness) rebootNode(name, bootID string, ready bool) {
	h.t.Helper()
	n := h.node(name)
	n.Status.NodeInfo.BootID = bootID
	st := corev1.ConditionTrue
	if !ready {
		st = corev1.ConditionFalse
	}
	n.Status.Conditions = []corev1.NodeCondition{{Type: corev1.NodeReady, Status: st}}
	if err := h.c.Status().Update(context.Background(), n); err != nil {
		h.t.Fatal(err)
	}
}

func cycleHarness(t *testing.T, method burninv1alpha1.CycleMethod, cycles int32, extra ...burninv1alpha1.BurnInTest) *harness {
	t.Helper()
	h := newHarness(t,
		cycleNode("spark-a"),
		cycleTest("cycle", method, cycles),
		probeTest("fp"),
		bmcSecret("bmc", true, bmcData),
		profile("acceptance", nil, false, testRef("cycle"), testRef("fp")),
		newRun("run1", "acceptance", "spark-a"),
	)
	allowCycling(h, method)
	return h
}

// doOneRebootCycle takes cycle n of a Reboot loop from its action pod to the
// probe's report.
func (h *harness) doOneRebootCycle(n int, probeOut string) {
	h.t.Helper()
	act := h.cyclePod("run1", "c"+itoa(n)+"-act")
	h.startPod(act)
	h.reconcile("run1") // -> AwaitingReady
	h.reconcile("run1") // still the old boot
	if got := h.cycleResult("run1").Cycle.Stage; got != burninv1alpha1.CycleStageAwaitingReady {
		h.t.Fatalf("cycle %d: stage %s, want AwaitingReady while the boot ID is unchanged", n, got)
	}
	h.finishPod(act, 137, "", "Error") // ended by the reboot
	h.rebootNode("spark-a", "boot-"+itoa(n), true)
	h.reconcile("run1")
	h.finishPod(h.cyclePod("run1", "c"+itoa(n)+"-probe"), 0, probeOut, "")
	h.reconcile("run1")
}

func itoa(n int) string { return string(rune('0' + n)) }

func TestCycle_RefusedUnlessTheOperatorAllowsTheMethod(t *testing.T) {
	h := cycleHarness(t, burninv1alpha1.CycleMethodReboot, 2)
	allowCycling(h, burninv1alpha1.CycleMethodLinkFlap) // not Reboot
	h.reconcileUntilSettled("run1")
	run := h.run("run1")
	if run.Status.Phase != burninv1alpha1.RunError {
		t.Fatalf("phase = %s, want Error", run.Status.Phase)
	}
	if n := len(h.allPods("run1")); n != 0 {
		t.Errorf("%d pod(s) created for a refused run", n)
	}
	if c := h.cordonedNodes(); len(c) != 0 {
		t.Errorf("cordoned %v", c)
	}
}

func TestCycle_RebootLoopPassesWhenEveryCycleKeepsItsInventory(t *testing.T) {
	h := cycleHarness(t, burninv1alpha1.CycleMethodReboot, 2)
	base := h.cyclePod("run1", "base")
	hostPaths := 0
	for _, v := range base.Spec.Volumes {
		if v.HostPath != nil {
			hostPaths++
		}
	}
	if base.Spec.Containers[0].Image != "example.invalid/fingerprint-probe:dev" || hostPaths != 1 {
		t.Errorf("baseline pod is not the probe test's pod: image %s volumes %v", base.Spec.Containers[0].Image, base.Spec.Volumes)
	}
	if got := h.cordonedNodes(); len(got) != 1 {
		t.Fatalf("cordoned %v before the loop's first pod", got)
	}
	h.startPod(base)
	h.finishPod(base, 0, probeFull, "")
	h.reconcile("run1")
	if got := h.cycleResult("run1").Cycle; got == nil || got.Stage != burninv1alpha1.CycleStageAction || got.Baseline["acceleratorCount"] != "4" {
		t.Fatalf("after the baseline: %+v", got)
	}

	// The boot ID is recorded BEFORE the action pod exists.
	h.reconcile("run1")
	if got := h.cycleResult("run1").Cycle.BootID; got != "boot-0" {
		t.Fatalf("boot ID recorded = %q, want boot-0", got)
	}
	act := h.cyclePod("run1", "c1-act")
	c := act.Spec.Containers[0]
	if !act.Spec.HostPID || c.SecurityContext == nil || c.SecurityContext.Privileged == nil || !*c.SecurityContext.Privileged ||
		*c.SecurityContext.RunAsUser != 0 {
		t.Errorf("reboot pod is not a privileged host-PID pod: hostPID=%v sc=%+v", act.Spec.HostPID, c.SecurityContext)
	}
	if envOf(act, "BURNIN_CYCLE_ACTION") != "reboot" || pinnedNodeName(act) != "spark-a" && act.Spec.NodeName != "spark-a" {
		t.Errorf("reboot pod env/placement wrong: action=%q pinned to %q", envOf(act, "BURNIN_CYCLE_ACTION"), pinnedNodeName(act))
	}
	if act.Spec.HostNetwork {
		t.Errorf("reboot pod asked for the host network it does not need")
	}

	h.doOneRebootCycle(1, probeFull)
	h.doOneRebootCycle(2, probeFull)

	res := h.cycleResult("run1")
	if res.Phase != burninv1alpha1.RunPassed {
		t.Fatalf("phase %s: %s", res.Phase, res.Message)
	}
	if res.Metrics["cyclesCompleted"] != "2" || res.Metrics["cycleFailures"] != "0" || res.Metrics["cycleReadyMaxS"] == "" {
		t.Errorf("metrics = %v", res.Metrics)
	}
}

// A device present in the baseline and missing after a cycle fails the test,
// and the loop keeps counting: an intermittent enumeration failure is what
// this test exists to measure.
func TestCycle_InventoryMissingAfterACycleFails(t *testing.T) {
	h := cycleHarness(t, burninv1alpha1.CycleMethodReboot, 2)
	base := h.cyclePod("run1", "base")
	h.finishPod(base, 0, probeFull, "")
	h.reconcile("run1")
	h.doOneRebootCycle(1, probeLost)
	if res := h.cycleResult("run1"); res.Phase.IsTerminal() {
		t.Fatalf("settled after one of two cycles: %s", res.Message)
	}
	h.doOneRebootCycle(2, probeFull)
	res := h.cycleResult("run1")
	if res.Phase != burninv1alpha1.RunFailed {
		t.Fatalf("phase %s, want Failed: %s", res.Phase, res.Message)
	}
	if res.Metrics["cycleFailures"] != "1" || res.Metrics["cyclesCompleted"] != "2" {
		t.Errorf("metrics = %v", res.Metrics)
	}
	for _, want := range []string{"cycle 1", "acceleratorCount 4 -> 3", "0000:81:00.0", "nvmeCount 2 -> 1"} {
		if !strings.Contains(res.Message, want) {
			t.Errorf("message %q does not name %q", res.Message, want)
		}
	}
	// 1031.2 -> 1031.1 is kernel reservation noise, not a DIMM.
	if strings.Contains(res.Message, "memoryTotalGB") {
		t.Errorf("memory noise reported as a loss: %s", res.Message)
	}
}

// Bound 2: an action is only ever taken on a cordoned node, read at the
// moment of the action.
func TestCycle_NoActionOnAnUncordonedNode(t *testing.T) {
	h := cycleHarness(t, burninv1alpha1.CycleMethodReboot, 1)
	h.finishPod(h.cyclePod("run1", "base"), 0, probeFull, "")
	h.reconcile("run1")
	n := h.node("spark-a")
	n.Spec.Unschedulable = false
	if err := h.c.Update(context.Background(), n); err != nil {
		t.Fatal(err)
	}
	h.reconcile("run1")
	res := h.cycleResult("run1")
	if len(res.Attempts) == 0 || res.Attempts[0].Phase != burninv1alpha1.RunError ||
		!strings.Contains(res.Attempts[0].Message, "not cordoned") {
		t.Errorf("attempt message = %q", res.Attempts[0].Message)
	}
	for _, p := range h.allPods("run1") {
		if strings.HasSuffix(p.Labels[labelCycleStep()], "-act") {
			t.Errorf("an action pod %s was created on an uncordoned node", p.Name)
		}
	}
}

// Bound 1 holds mid-loop too: a manager restarted without the flag stops.
func TestCycle_OptInIsCheckedAtEveryAction(t *testing.T) {
	h := cycleHarness(t, burninv1alpha1.CycleMethodReboot, 1)
	h.finishPod(h.cyclePod("run1", "base"), 0, probeFull, "")
	h.reconcile("run1")
	h.r = h.newReconciler() // restarted, flag gone
	h.reconcile("run1")
	res := h.cycleResult("run1")
	if len(res.Attempts) == 0 || !strings.Contains(res.Attempts[0].Message, "--allow-node-cycling=reboot") {
		t.Fatalf("not refused at the action: %+v", res)
	}
}

func TestCycle_TheNodeNotComingBack(t *testing.T) {
	for name, tc := range map[string]struct {
		bootID string
		want   burninv1alpha1.RunPhase
		msg    string
	}{
		"rebooted but never Ready is the hardware": {bootID: "boot-1", want: burninv1alpha1.RunFailed, msg: "did not report Ready"},
		"never rebooted is the machinery":          {bootID: "boot-0", want: burninv1alpha1.RunError, msg: "boot ID did not change"},
	} {
		t.Run(name, func(t *testing.T) {
			h := cycleHarness(t, burninv1alpha1.CycleMethodReboot, 1)
			h.finishPod(h.cyclePod("run1", "base"), 0, probeFull, "")
			h.reconcile("run1")
			h.startPod(h.cyclePod("run1", "c1-act"))
			h.reconcile("run1")
			h.rebootNode("spark-a", tc.bootID, false)
			h.nowVal = h.nowVal.Add(31 * time.Minute)
			h.reconcile("run1")
			res := h.cycleResult("run1")
			last := res.Attempts[len(res.Attempts)-1]
			if last.Phase != tc.want || !strings.Contains(last.Message, tc.msg) {
				t.Errorf("attempt %s %q, want %s containing %q", last.Phase, last.Message, tc.want, tc.msg)
			}
		})
	}
}

// A reboot pod whose runner refused (PID 1 is not systemd) is an Error now,
// not after the ready timeout.
func TestCycle_ARefusedRebootIsAnErrorAtOnce(t *testing.T) {
	h := cycleHarness(t, burninv1alpha1.CycleMethodReboot, 1)
	h.finishPod(h.cyclePod("run1", "base"), 0, probeFull, "")
	h.reconcile("run1")
	act := h.cyclePod("run1", "c1-act")
	h.startPod(act)
	h.reconcile("run1")
	h.finishPod(act, 3, "NODE_CYCLE_ERROR: the host's PID 1 is \"init\", not systemd\n", "Error")
	h.reconcile("run1")
	res := h.cycleResult("run1")
	if res.Attempts[0].Phase != burninv1alpha1.RunError || !strings.Contains(res.Attempts[0].Message, "not systemd") {
		t.Errorf("attempt = %s %q", res.Attempts[0].Phase, res.Attempts[0].Message)
	}
}

func TestCycle_PowerCycleResetsFromOffTheNodeWithEgressPinned(t *testing.T) {
	stubBMCResolver(t)
	h := cycleHarness(t, burninv1alpha1.CycleMethodPowerCycle, 1)
	if err := h.c.Create(context.Background(), cycleNode("mgmt-1")); err != nil {
		t.Fatal(err)
	}
	h.finishPod(h.cyclePod("run1", "base"), 0, probeFull, "")
	h.reconcile("run1")
	act := h.cyclePod("run1", "c1-act")
	if act.Labels[labelOutOfBand()] != "true" || len(act.Spec.NodeSelector) != 0 {
		t.Errorf("reset pod is not off-node: labels %v selector %v", act.Labels, act.Spec.NodeSelector)
	}
	if envOf(act, "BURNIN_CYCLE_ACTION") != "power-cycle" || envOf(act, "BURNIN_CYCLE_RESET_TYPE") != "PowerCycle" ||
		envOf(act, "BURNIN_REDFISH_ENDPOINT") != "https://spark-a-bmc.example.invalid" {
		t.Errorf("reset pod env wrong")
	}
	for _, e := range act.Spec.Containers[0].Env {
		if e.Name == "BURNIN_REDFISH_PASSWORD" && (e.Value != "" || e.ValueFrom == nil || e.ValueFrom.SecretKeyRef == nil) {
			t.Errorf("the password is not a secretKeyRef: %+v", e)
		}
	}
	if sc := act.Spec.Containers[0].SecurityContext; act.Spec.HostPID || act.Spec.HostNetwork || (sc != nil && sc.Privileged != nil && *sc.Privileged) {
		t.Errorf("the reset pod holds host privileges it does not need")
	}
	var np networkingv1.NetworkPolicy
	if err := h.c.Get(context.Background(), types.NamespacedName{Namespace: "burnin", Name: act.Name}, &np); err != nil {
		t.Fatalf("no egress policy for the reset pod: %v", err)
	}
	h.finishPod(act, 0, "bmc accepted ResetType PowerCycle\n", "")
	h.reconcile("run1")
	if got := h.cycleResult("run1").Cycle.Stage; got != burninv1alpha1.CycleStageAwaitingReady {
		t.Fatalf("stage %s after the BMC accepted the reset", got)
	}
	h.rebootNode("spark-a", "boot-1", true)
	h.reconcile("run1")
	h.finishPod(h.cyclePod("run1", "c1-probe"), 0, probeFull, "")
	h.reconcile("run1")
	if res := h.cycleResult("run1"); res.Phase != burninv1alpha1.RunPassed {
		t.Errorf("phase %s: %s", res.Phase, res.Message)
	}
}

func TestCycle_APowerCycleTheBMCRefusedIsAnError(t *testing.T) {
	stubBMCResolver(t)
	h := cycleHarness(t, burninv1alpha1.CycleMethodPowerCycle, 1)
	h.finishPod(h.cyclePod("run1", "base"), 0, probeFull, "")
	h.reconcile("run1")
	act := h.cyclePod("run1", "c1-act")
	h.finishPod(act, 3, "NODE_CYCLE_ERROR: the BMC does not advertise ResetType PowerCycle\n", "Error")
	h.reconcile("run1")
	res := h.cycleResult("run1")
	if res.Attempts[0].Phase != burninv1alpha1.RunError || !strings.Contains(res.Attempts[0].Message, "does not advertise") {
		t.Errorf("attempt %s %q", res.Attempts[0].Phase, res.Attempts[0].Message)
	}
}

func TestCycle_LinkFlapRunsOnTheHostNetworkWithTheNodeAddressesProtected(t *testing.T) {
	h := cycleHarness(t, burninv1alpha1.CycleMethodLinkFlap, 5)
	var pod *corev1.Pod
	for i := 0; i < 5 && pod == nil; i++ {
		h.reconcile("run1")
		if pods := h.allPods("run1"); len(pods) > 0 {
			pod = pods[0]
		}
	}
	if pod == nil {
		t.Fatal("no link-flap pod")
	}
	if len(h.cordonedNodes()) != 1 {
		t.Errorf("not cordoned: %v", h.cordonedNodes())
	}
	c := pod.Spec.Containers[0]
	if !pod.Spec.HostNetwork || pod.Spec.HostPID {
		t.Errorf("hostNetwork=%v hostPID=%v, want the host network only", pod.Spec.HostNetwork, pod.Spec.HostPID)
	}
	if c.SecurityContext == nil || c.SecurityContext.Capabilities == nil || len(c.SecurityContext.Capabilities.Add) != 1 ||
		c.SecurityContext.Capabilities.Add[0] != "NET_ADMIN" || (c.SecurityContext.Privileged != nil && *c.SecurityContext.Privileged) {
		t.Errorf("security context %+v, want NET_ADMIN and nothing more", c.SecurityContext)
	}
	for k, v := range map[string]string{
		"BURNIN_CYCLE_ACTION": "link-flap", "BURNIN_CYCLE_INTERFACE": "enp1s0f1",
		"BURNIN_CYCLE_COUNT": "5", "BURNIN_CYCLE_PROTECTED_IPS": "10.0.0.5",
	} {
		if got := envOf(pod, k); got != v {
			t.Errorf("%s = %q, want %q", k, got, v)
		}
	}
	h.startPod(pod)
	h.finishPod(pod, 0, "linkFlapsCompleted=5\nlinkFlapFailures=0\nlinkRetrainMaxS=2.100\nlinkRetrainMeanS=1.900\nlinkErrorsDelta=0\n", "")
	h.reconcile("run1")
	res := h.cycleResult("run1")
	if res.Phase != burninv1alpha1.RunPassed || res.Metrics["linkRetrainMaxS"] != "2.100" {
		t.Errorf("phase %s metrics %v", res.Phase, res.Metrics)
	}
}

func TestCycle_LinkFlapOnAnUncordonedNodeIsRefused(t *testing.T) {
	h := cycleHarness(t, burninv1alpha1.CycleMethodLinkFlap, 5)
	// Somebody else's run holds the node's cordon decision: the run's own
	// cordon declines, and the node stays schedulable.
	n := h.node("spark-a")
	n.Annotations = map[string]string{burninv1alpha1.AnnotationCordonOwnerKey(): "someone-else"}
	if err := h.c.Update(context.Background(), n); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 4; i++ {
		h.reconcile("run1")
	}
	for _, p := range h.allPods("run1") {
		if p.Labels[labelTest()] == "cycle" {
			t.Errorf("a link-flap pod %s exists on an uncordoned node", p.Name)
		}
	}
	res := h.cycleResult("run1")
	if res == nil || len(res.Attempts) == 0 || !strings.Contains(res.Attempts[0].Message, "not cordoned") {
		t.Errorf("not refused: %+v", res)
	}
}

func TestCycle_PlanRefusesAProbeThatIsNotAFingerprintProbe(t *testing.T) {
	h := newHarness(t,
		cycleNode("spark-a"),
		cycleTest("cycle", burninv1alpha1.CycleMethodReboot, 1),
		healthTest("fp"),
		profile("acceptance", nil, false, testRef("cycle"), testRef("fp")),
		newRun("run1", "acceptance", "spark-a"),
	)
	allowCycling(h, burninv1alpha1.CycleMethodReboot)
	h.reconcileUntilSettled("run1")
	run := h.run("run1")
	if run.Status.Phase != burninv1alpha1.RunError || len(h.allPods("run1")) != 0 {
		t.Errorf("phase %s with %d pods; want a refused run", run.Status.Phase, len(h.allPods("run1")))
	}
}

func TestMissingInventory(t *testing.T) {
	base := map[string]string{"acceleratorCount": "8", "pciAddresses": "a,b,c", "memoryTotalGB": "512", "nvmeCount": "n/a", "cpuCount": "64"}
	for name, tc := range map[string]struct {
		after map[string]string
		lost  int
	}{
		"identical":                   {map[string]string{"acceleratorCount": "8", "pciAddresses": "c,b,a", "memoryTotalGB": "511.9", "nvmeCount": "n/a", "cpuCount": "64"}, 0},
		"one more is not one missing": {map[string]string{"acceleratorCount": "9", "pciAddresses": "a,b,c,d", "memoryTotalGB": "512", "cpuCount": "64"}, 0},
		"a lost device":               {map[string]string{"acceleratorCount": "7", "pciAddresses": "a,c", "memoryTotalGB": "512", "cpuCount": "64"}, 2},
		"a lost DIMM":                 {map[string]string{"acceleratorCount": "8", "pciAddresses": "a,b,c", "memoryTotalGB": "480", "cpuCount": "64"}, 1},
		"a reading gone":              {map[string]string{"pciAddresses": "a,b,c", "memoryTotalGB": "512", "cpuCount": "64"}, 1},
		"lost CPUs":                   {map[string]string{"acceleratorCount": "8", "pciAddresses": "a,b,c", "memoryTotalGB": "512", "cpuCount": "32"}, 1},
	} {
		if got := missingInventory(base, tc.after); len(got) != tc.lost {
			t.Errorf("%s: lost %v, want %d", name, got, tc.lost)
		}
	}
}

// #955: a cycle that came back with everything present but WORSE fails too.
func TestRegressionsAfterACycle(t *testing.T) {
	base := map[string]string{
		"acceleratorCount": "8", "dimmCount": "32", "pcieLinksDegraded": "0", "pcieUpstreamLinksDegraded": "0",
		"pcieDevicesAerFatal": "0", "pcieDevicesAerNonfatal": "0", "fabricLinkPortsNotActive": "0",
		"fabricLinkRateMinGbps": "400", "fabricLinkWidthMin": "4", "ethPortsDown": "1", "ethPortSpeedMinGbps": "100",
		"manifestNonConformant": "0", "biosVersionConformant": "1", "kernelReleaseConformant": "1",
	}
	same := func(over map[string]string) map[string]string {
		m := map[string]string{}
		for k, v := range base {
			m[k] = v
		}
		for k, v := range over {
			m[k] = v
		}
		return m
	}
	for name, tc := range map[string]struct {
		after map[string]string
		want  string
	}{
		"unchanged":               {same(nil), ""},
		"a narrower link":         {same(map[string]string{"pcieLinksDegraded": "1", "pcieLinkDetail": "0000:3b:00.0 gpu x8/x16"}), "pcieLinksDegraded 0 -> 1 (0000:3b:00.0 gpu x8/x16)"},
		"a narrower bridge":       {same(map[string]string{"pcieUpstreamLinksDegraded": "2"}), "pcieUpstreamLinksDegraded 0 -> 2"},
		"a DIMM dropped":          {same(map[string]string{"dimmCount": "31"}), "dimmCount 32 -> 31"},
		"an IB port down":         {same(map[string]string{"fabricLinkPortsNotActive": "1"}), "fabricLinkPortsNotActive 0 -> 1"},
		"an IB port slower":       {same(map[string]string{"fabricLinkRateMinGbps": "200"}), "fabricLinkRateMinGbps 400 -> 200"},
		"an IB port narrower":     {same(map[string]string{"fabricLinkWidthMin": "2"}), "fabricLinkWidthMin 4 -> 2"},
		"new fatal AER":           {same(map[string]string{"pcieDevicesAerFatal": "1"}), "pcieDevicesAerFatal 0 -> 1"},
		"new non-fatal AER":       {same(map[string]string{"pcieDevicesAerNonfatal": "3"}), "pcieDevicesAerNonfatal 0 -> 3"},
		"an Ethernet port down":   {same(map[string]string{"ethPortsDown": "2"}), "ethPortsDown 1 -> 2"},
		"off the manifest":        {same(map[string]string{"manifestNonConformant": "1", "manifestDetail": "biosVersion: 2.4 not in [2.3]", "biosVersionConformant": "0"}), "manifestNonConformant 0 -> 1 (biosVersion: 2.4 not in [2.3])"},
		"a component unreadable":  {same(map[string]string{"kernelReleaseConformant": "n/a"}), `kernelReleaseConformant was 1 and is now "n/a"`},
		"a link reading now n/a":  {same(map[string]string{"pcieLinksDegraded": "n/a"}), `pcieLinksDegraded was 0 and is now "n/a"`},
		"a link reading gone":     {func() map[string]string { m := same(nil); delete(m, "fabricLinkRateMinGbps"); return m }(), `fabricLinkRateMinGbps was 400 and is now ""`},
		"better is not a failure": {same(map[string]string{"ethPortsDown": "0", "fabricLinkRateMinGbps": "800", "dimmCount": "33"}), ""},
	} {
		got := strings.Join(missingInventory(base, tc.after), "; ")
		if tc.want == "" && got != "" || !strings.Contains(got, tc.want) {
			t.Errorf("%s: findings %q, want %q", name, got, tc.want)
		}
	}
	// A baseline that could not read a figure has nothing to lose, and a
	// manifest that was already off before the cycle is not a new failure.
	if got := missingInventory(map[string]string{"dimmCount": "n/a", "manifestNonConformant": "1", "biosVersionConformant": "0"},
		map[string]string{"dimmCount": "n/a", "manifestNonConformant": "1", "biosVersionConformant": "0"}); len(got) != 0 {
		t.Errorf("unreadable or already non-conformant baseline reported %v", got)
	}
	// inventoryOf keeps the comparison's readings, evidence and every
	// component's conformance, and nothing else.
	inv := inventoryOf(map[string]string{"pcieLinksDegraded": "0", "pcieLinkDetail": "x", "gpuVbiosVersionsConformant": "1",
		"manifestNonConformant": "0", "gpuVbiosVersions": "96.00.89.00.01", "kernelRelease": "6.8.0"})
	for _, k := range []string{"pcieLinksDegraded", "pcieLinkDetail", "gpuVbiosVersionsConformant", "manifestNonConformant"} {
		if _, ok := inv[k]; !ok {
			t.Errorf("inventoryOf dropped %s", k)
		}
	}
	for _, k := range []string{"gpuVbiosVersions", "kernelRelease"} {
		if _, ok := inv[k]; ok {
			t.Errorf("inventoryOf kept %s, a label the manifest, not the cycle, judges", k)
		}
	}
}

func TestParseAllowedCycleMethods(t *testing.T) {
	m, err := ParseAllowedCycleMethods(" reboot, link-flap ")
	if err != nil || !m[burninv1alpha1.CycleMethodReboot] || !m[burninv1alpha1.CycleMethodLinkFlap] || m[burninv1alpha1.CycleMethodPowerCycle] {
		t.Errorf("got %v, %v", m, err)
	}
	if m, err := ParseAllowedCycleMethods(""); err != nil || len(m) != 0 {
		t.Errorf("empty: %v, %v", m, err)
	}
	if _, err := ParseAllowedCycleMethods("reboot,unplug"); err == nil {
		t.Errorf("accepted an unknown method")
	}
}
