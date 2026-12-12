package controller

import (
	"context"
	"errors"
	"net"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	burninv1alpha1 "github.com/baldwinSPC/glimmer-burnin/api/v1alpha1"
)

// stubBMCResolver answers every BMC hostname with one documentation address,
// so no test reaches a real resolver.
func stubBMCResolver(t *testing.T) {
	t.Helper()
	prev := lookupIPAddr
	lookupIPAddr = func(_ context.Context, host string) ([]net.IPAddr, error) {
		if strings.HasSuffix(host, ".example.invalid") {
			return []net.IPAddr{{IP: net.ParseIP("192.0.2.10")}}, nil
		}
		return nil, errors.New("no such host")
	}
	t.Cleanup(func() { lookupIPAddr = prev })
}

func reconcileUntilPods(h *harness, run string, n int) []*corev1.Pod {
	h.t.Helper()
	var pods []*corev1.Pod
	for i := 0; i < 10 && len(pods) < n; i++ {
		h.reconcile(run)
		pods = h.allPods(run)
	}
	return pods
}

func oobPod(pods []*corev1.Pod) *corev1.Pod {
	for _, p := range pods {
		if p.Labels[labelOutOfBand()] == "true" {
			return p
		}
	}
	return nil
}

func TestRun_RedfishPodRunsOffTheTargetAndHoldsNothing(t *testing.T) {
	stubBMCResolver(t)
	h := newHarness(t,
		gb10Node("spark-a"), gb10Node("spark-b"), gb10Node("mgmt-1"),
		bmcSecret("bmc", true, bmcData),
		redfishTest("oob", "bmc"),
		profile("acceptance", nil, false, testRef("oob")),
		// Cap 1 over two targets: out-of-band pods take no slot, so both run.
		newRun("run1", "acceptance", "spark-a", "spark-b"),
	)
	pods := reconcileUntilPods(h, "run1", 2)
	if len(pods) != 2 {
		t.Fatalf("pods = %d, want one per target at once — an out-of-band read is not load", len(pods))
	}
	for _, pod := range pods {
		if pod.Labels[labelOutOfBand()] != "true" {
			t.Errorf("%s: not labelled out-of-band", pod.Name)
		}
		if len(pod.Spec.NodeSelector) != 0 {
			t.Errorf("%s: nodeSelector %v pins it to its target", pod.Name, pod.Spec.NodeSelector)
		}
		if tolerates(pod, corev1.TaintNodeUnschedulable, corev1.TaintEffectNoSchedule) {
			t.Errorf("%s: tolerates cordoned nodes", pod.Name)
		}
		req := pod.Spec.Affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution.NodeSelectorTerms[0].MatchExpressions[0]
		if req.Key != corev1.LabelHostname || req.Operator != corev1.NodeSelectorOpNotIn ||
			strings.Join(req.Values, ",") != "spark-a,spark-b" {
			t.Errorf("%s: affinity %+v, want hostname NotIn every target", pod.Name, req)
		}
	}
	if c := h.cordonedNodes(); len(c) != 0 {
		t.Errorf("cordoned %v for an out-of-band read", c)
	}
}

func TestRun_RedfishEgressIsPinnedToTheBMC(t *testing.T) {
	stubBMCResolver(t)
	bt := redfishTest("oob", "bmc")
	bt.Spec.Redfish.Endpoint = "https://{node}-bmc.example.invalid:8443"
	h := newHarness(t,
		gb10Node("spark-a"),
		bmcSecret("bmc", true, bmcData),
		bt,
		profile("acceptance", nil, false, testRef("oob")),
		newRun("run1", "acceptance", "spark-a"),
	)
	pods := reconcileUntilPods(h, "run1", 1)
	if len(pods) != 1 {
		t.Fatalf("pods = %d", len(pods))
	}
	var np networkingv1.NetworkPolicy
	if err := h.c.Get(context.Background(), types.NamespacedName{Namespace: "burnin", Name: pods[0].Name}, &np); err != nil {
		t.Fatalf("no egress policy for the pod: %v", err)
	}
	for k, v := range np.Spec.PodSelector.MatchLabels {
		if pods[0].Labels[k] != v {
			t.Errorf("policy selects %s=%s, which the pod does not carry", k, v)
		}
	}
	if len(np.Spec.PolicyTypes) != 1 || np.Spec.PolicyTypes[0] != networkingv1.PolicyTypeEgress {
		t.Errorf("policyTypes = %v, want Egress only", np.Spec.PolicyTypes)
	}
	bmc := np.Spec.Egress[0]
	if len(bmc.To) != 1 || bmc.To[0].IPBlock == nil || bmc.To[0].IPBlock.CIDR != "192.0.2.10/32" {
		t.Errorf("BMC rule to = %+v, want the resolved address only", bmc.To)
	}
	if len(bmc.Ports) != 1 || bmc.Ports[0].Port.IntValue() != 8443 {
		t.Errorf("BMC rule ports = %+v, want 8443", bmc.Ports)
	}
	dns := np.Spec.Egress[1]
	if len(dns.To) != 0 || len(dns.Ports) != 2 || dns.Ports[0].Port.IntValue() != 53 {
		t.Errorf("DNS rule = %+v, want port 53 udp+tcp", dns)
	}
	if len(np.Spec.Egress) != 2 {
		t.Errorf("egress rules = %d, want exactly the BMC and DNS", len(np.Spec.Egress))
	}
}

// A BMC name the operator cannot resolve cannot be pinned, so no pod runs
// without its policy: the attempt is a machinery Error.
func TestRun_RedfishUnresolvableBMCIsAnErrorNotAnUnpinnedPod(t *testing.T) {
	stubBMCResolver(t)
	bt := redfishTest("oob", "bmc")
	bt.Spec.Redfish.Endpoint = "https://bmc.nowhere.test"
	h := newHarness(t,
		gb10Node("spark-a"),
		bmcSecret("bmc", true, bmcData),
		bt,
		profile("acceptance", nil, false, testRef("oob")),
		newRun("run1", "acceptance", "spark-a"),
	)
	h.reconcileUntilSettled("run1")
	run := h.run("run1")
	if run.Status.Phase != burninv1alpha1.RunError {
		t.Fatalf("phase = %q, want Error", run.Status.Phase)
	}
	if !strings.Contains(run.Status.Results[0].Message, "did not resolve") {
		t.Errorf("message = %q", run.Status.Results[0].Message)
	}
	if n := len(h.allPods("run1")); n != 0 {
		t.Errorf("%d pod(s) launched with no egress policy", n)
	}
}

// A cluster whose API serves no NetworkPolicy still runs the test; the
// runner's dialer is then the only limit.
func TestRun_RedfishWithoutNetworkPolicyAPIStillRuns(t *testing.T) {
	stubBMCResolver(t)
	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := burninv1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	h := newHarness(t)
	h.scheme = scheme
	h.c = fake.NewClientBuilder().WithScheme(scheme).
		WithObjects(gb10Node("spark-a"), bmcSecret("bmc", true, bmcData), redfishTest("oob", "bmc"),
			profile("acceptance", nil, false, testRef("oob")), newRun("run1", "acceptance", "spark-a")).
		WithIndex(&corev1.Pod{}, drainPodNodeField, podNodeNameIndex).
		WithStatusSubresource(&burninv1alpha1.BurnInRun{}, &burninv1alpha1.BurnInSink{}).
		Build()
	h.r = h.newReconciler()
	if pods := reconcileUntilPods(h, "run1", 1); len(pods) != 1 {
		t.Fatalf("pods = %d, want the test to run without a NetworkPolicy API", len(pods))
	}
}

func anchorLoadTest(name string, seconds int32) *burninv1alpha1.BurnInTest {
	bt := smokeTest(name)
	bt.Spec.Kind = burninv1alpha1.KindThermalSoak
	bt.Spec.DurationSeconds = seconds
	bt.Spec.Runner = &burninv1alpha1.RunnerSpec{Image: "example.invalid/soak:dev"}
	return bt
}

// concurrentWith: the companion starts once its anchor's pod has started, on
// the anchor's window, whichever order the profile lists them in.
func TestRun_RedfishCompanionWatchesItsAnchorsWindow(t *testing.T) {
	for name, order := range map[string][]string{
		"companion after anchor":  {"soak", "oob"},
		"companion before anchor": {"oob", "soak"},
	} {
		t.Run(name, func(t *testing.T) {
			stubBMCResolver(t)
			oob := redfishTest("oob", "bmc")
			oob.Spec.Redfish.ConcurrentWith = "soak"
			h := newHarness(t,
				gb10Node("spark-a"),
				bmcSecret("bmc", true, bmcData),
				anchorLoadTest("soak", 900),
				oob,
				profile("acceptance", nil, false, testRef(order[0]), testRef(order[1])),
				newRun("run1", "acceptance", "spark-a"),
			)
			pods := reconcileUntilPods(h, "run1", 1)
			if len(pods) != 1 || oobPod(pods) != nil {
				t.Fatalf("before the anchor starts: pods = %d (oob %v), want only the anchor", len(pods), oobPod(pods) != nil)
			}
			anchor := pods[0]
			h.startPod(anchor)
			pods = reconcileUntilPods(h, "run1", 2)
			companion := oobPod(pods)
			if companion == nil {
				t.Fatal("the companion did not start alongside its started anchor")
			}
			if got := envOf(companion, "BURNIN_DURATION_SECONDS"); got != "900" {
				t.Errorf("companion window = %s s, want the anchor's 900", got)
			}
			if got := envOf(anchor, "BURNIN_DURATION_SECONDS"); got != "900" {
				t.Errorf("anchor window = %s s", got)
			}

			h.startPod(companion)
			h.finishPod(anchor, 0, "max_temp_c=70\n", "Completed")
			h.finishPod(companion, 0, "redfishSamples=30\nREDFISH_OOB_OK\n", "Completed")
			h.nowVal = h.nowVal.Add(20 * time.Minute)
			h.reconcileUntilSettled("run1")
			run := h.run("run1")
			if run.Status.Phase != burninv1alpha1.RunPassed {
				t.Fatalf("phase = %q, want Passed: %+v", run.Status.Phase, run.Status.Results)
			}
			if n := len(h.allPods("run1")); n != 2 {
				t.Errorf("pods = %d, want the companion to have run once, not again on its own", n)
			}
		})
	}
}

func TestRun_RedfishPlanRefusals(t *testing.T) {
	for name, mutate := range map[string]func(*burninv1alpha1.BurnInTest){
		"unknown anchor": func(bt *burninv1alpha1.BurnInTest) { bt.Spec.Redfish.ConcurrentWith = "nope" },
		"itself":         func(bt *burninv1alpha1.BurnInTest) { bt.Spec.Redfish.ConcurrentWith = "oob" },
		"hostNetwork":    func(bt *burninv1alpha1.BurnInTest) { bt.Spec.HostNetwork = true },
	} {
		t.Run(name, func(t *testing.T) {
			bt := redfishTest("oob", "bmc")
			mutate(bt)
			h := newHarness(t,
				gb10Node("spark-a"),
				bmcSecret("bmc", true, bmcData),
				bt,
				profile("acceptance", nil, false, testRef("oob")),
				newRun("run1", "acceptance", "spark-a"),
			)
			h.reconcileUntilSettled("run1")
			if got := h.run("run1").Status.Phase; got != burninv1alpha1.RunError {
				t.Fatalf("phase = %q, want Error", got)
			}
			if n := len(h.allPods("run1")); n != 0 {
				t.Errorf("%d pod(s) created", n)
			}
		})
	}
}

func TestRefuseUnenforceableOutOfBandAnchors(t *testing.T) {
	rf := func(anchor string) *burninv1alpha1.RedfishSpec {
		return &burninv1alpha1.RedfishSpec{Endpoint: "https://bmc.example.invalid", CredentialsSecret: "bmc", ConcurrentWith: anchor}
	}
	two := int32(2)
	for name, anchor := range map[string]burninv1alpha1.BurnInTestSpec{
		"pair anchor":      {Kind: burninv1alpha1.KindNCCL, Scope: burninv1alpha1.ScopePair},
		"segmented anchor": {Kind: burninv1alpha1.KindThermalSoak, Soak: &burninv1alpha1.SoakSpec{SegmentSeconds: 60}},
		"repeated anchor":  {Kind: burninv1alpha1.KindThermalSoak, RepeatCount: &two},
		"oob anchor":       {Kind: burninv1alpha1.KindRedfishOOB, Redfish: rf("")},
	} {
		tests := []plannedTest{
			{Name: "a", Spec: anchor},
			{Name: "oob", Spec: burninv1alpha1.BurnInTestSpec{Kind: burninv1alpha1.KindRedfishOOB, Redfish: rf("a")}},
		}
		if err := refuseUnenforceableOutOfBand(tests); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	ok := []plannedTest{
		{Name: "a", Spec: burninv1alpha1.BurnInTestSpec{Kind: burninv1alpha1.KindThermalSoak, DurationSeconds: 1200}},
		{Name: "oob", Spec: burninv1alpha1.BurnInTestSpec{Kind: burninv1alpha1.KindRedfishOOB, DurationSeconds: 60, Redfish: rf("a")}},
	}
	if err := refuseUnenforceableOutOfBand(ok); err != nil {
		t.Fatal(err)
	}
	if ok[1].Spec.DurationSeconds != 1200 {
		t.Errorf("companion window = %d, want the anchor's pinned onto it", ok[1].Spec.DurationSeconds)
	}
}
