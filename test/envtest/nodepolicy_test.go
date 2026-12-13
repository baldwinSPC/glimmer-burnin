package envtest

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	policyv1 "k8s.io/api/policy/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	burninv1alpha1 "github.com/baldwinSPC/glimmer-burnin/api/v1alpha1"
	"github.com/baldwinSPC/glimmer-burnin/internal/controller"
)

// The node policy — pre-flight (#632), drain (#633) and the failure hold
// (#634) — against a real apiserver. Each of them is about cluster state the
// fake client cannot model: a NotReady node, the Eviction API refusing on a
// PodDisruptionBudget, and a node that must stay out of the scheduler after the
// run that held it is gone.

// markReady sets a node's Ready condition to True, as a kubelet would.
func markReady(t *testing.T, name string) {
	t.Helper()
	node := getNode(t, name)
	node.Status.Conditions = []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionTrue}}
	if err := admin.Status().Update(context.Background(), node); err != nil {
		t.Fatalf("mark %s Ready: %v", name, err)
	}
}

// TestAPreflightRefusalLeavesNothingCordoned: a run whose pre-flight fails is
// refused before it holds anything — no finalizer, no cordon, no annotation,
// no pod — and says which check failed on which node.
func TestAPreflightRefusalLeavesNothingCordoned(t *testing.T) {
	ns := newNamespace(t)
	ready, notReady := nodeName(t, "pf-ready"), nodeName(t, "pf-notready")
	missing := nodeName(t, "pf-typo")
	newNode(t, ready)
	markReady(t, ready)
	newNode(t, notReady) // no Ready condition at all

	create(t,
		customTest(ns, "smoke", nil),
		profile(ns, "acceptance", nil, burninv1alpha1.ProfileTest{TestRef: "smoke"}),
		runFor(ns, "run", "acceptance", []string{ready, notReady, missing}, func(r *burninv1alpha1.BurnInRun) {
			r.Spec.Preflight = &burninv1alpha1.PreflightSpec{}
		}),
	)

	d := newDriver(t, ns)
	d.reconcilerOver(asShippedServiceAccount(t))
	run := d.run("run", 10)

	if run.Status.Phase != burninv1alpha1.RunError {
		t.Fatalf("phase = %q, want Error: %s", run.Status.Phase, summarise(run))
	}
	c := meta.FindStatusCondition(run.Status.Conditions, burninv1alpha1.ConditionRunAdmitted)
	if c == nil || c.Status != metav1.ConditionFalse || c.Reason != burninv1alpha1.ReasonPreflightFailed {
		t.Fatalf("Admitted condition = %+v, want False/%s", c, burninv1alpha1.ReasonPreflightFailed)
	}
	for check, want := range map[burninv1alpha1.PreflightCheck]string{
		burninv1alpha1.PreflightNodeReady:  notReady + ": NodeReady",
		burninv1alpha1.PreflightNodeExists: missing + ": NodeExists",
	} {
		pc := meta.FindStatusCondition(run.Status.Conditions, burninv1alpha1.PreflightConditionType(string(check)))
		if pc == nil || pc.Status != metav1.ConditionFalse || !strings.Contains(pc.Message, want) {
			t.Errorf("%s condition = %+v, want False naming %q", check, pc, want)
		} else if strings.Contains(pc.Message, ready+":") {
			t.Errorf("%s condition names the healthy node %s: %s", check, ready, pc.Message)
		}
	}
	for _, f := range run.Finalizers {
		if f == burninv1alpha1.FinalizerCordonCleanup {
			t.Error("a refused run carries the cordon finalizer — it was allowed to hold something")
		}
	}
	if pods := d.pods("run"); len(pods) != 0 {
		t.Errorf("a refused run created %d pod(s)", len(pods))
	}
	assertFullyReleased(t, run, ready, notReady)
}

// TestAPreflightThatPassesRunsTheBurnIn is the other half: the same checks on
// a healthy node do not get in the way.
func TestAPreflightThatPassesRunsTheBurnIn(t *testing.T) {
	ns := newNamespace(t)
	node := nodeName(t, "pf-ok")
	newNode(t, node)
	markReady(t, node)

	create(t,
		customTest(ns, "smoke", nil),
		profile(ns, "acceptance", nil, burninv1alpha1.ProfileTest{TestRef: "smoke"}),
		runFor(ns, "run", "acceptance", []string{node}, func(r *burninv1alpha1.BurnInRun) {
			r.Spec.Preflight = &burninv1alpha1.PreflightSpec{}
		}),
	)
	d := newDriver(t, ns)
	d.script("", script{stdout: "miscompares=0\n"})
	d.reconcilerOver(asShippedServiceAccount(t))
	run := d.run("run", 40)
	if run.Status.Phase != burninv1alpha1.RunPassed {
		t.Fatalf("phase = %q, want Passed: %s", run.Status.Phase, summarise(run))
	}
	for _, check := range append(burninv1alpha1.AllPreflightChecks, burninv1alpha1.PreflightOccupancyCheck) {
		pc := meta.FindStatusCondition(run.Status.Conditions, burninv1alpha1.PreflightConditionType(string(check)))
		if pc == nil || pc.Status != metav1.ConditionTrue || pc.Reason != burninv1alpha1.ReasonPreflightCheckPassed {
			t.Errorf("%s condition = %+v, want True/%s", check, pc, burninv1alpha1.ReasonPreflightCheckPassed)
		}
	}
	assertFullyReleased(t, run, node)
}

var evictionGrantOnce sync.Once

// evictionServiceAccount holds what the chart's drain.allowEviction adds: a
// ClusterRole made of rbac/eviction-rules.yaml. It is a SEPARATE account from
// the shipped one so the shipped account keeps exactly the generated role, and
// the suite's "eviction is not granted by default" check cannot be satisfied
// or broken by test order.
const evictionServiceAccount = "burnin-eviction-grant"

func grantEviction(t *testing.T) string {
	t.Helper()
	installShippedRBAC(t) // creates the operator namespace
	user := "system:serviceaccount:" + shippedNamespace + ":" + evictionServiceAccount
	evictionGrantOnce.Do(func() {
		name := "burnin-manager-eviction"
		for _, o := range []client.Object{
			&corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: evictionServiceAccount, Namespace: shippedNamespace}},
			&rbacv1.ClusterRole{ObjectMeta: metav1.ObjectMeta{Name: name}, Rules: chartRules(t, "eviction-rules.yaml")},
			&rbacv1.ClusterRoleBinding{
				ObjectMeta: metav1.ObjectMeta{Name: name},
				RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: name},
				Subjects:   []rbacv1.Subject{{Kind: "ServiceAccount", Name: evictionServiceAccount, Namespace: shippedNamespace}},
			},
		} {
			if err := admin.Create(context.Background(), o); err != nil && !apierrors.IsAlreadyExists(err) {
				t.Fatalf("create %T: %v", o, err)
			}
		}
	})
	// RBAC is eventually consistent in the authorizer's cache.
	deadline := time.Now().Add(10 * time.Second)
	for !can(t, user, "", "pods", "eviction", "create", "default") {
		if time.Now().After(deadline) {
			t.Fatal("the eviction grant never took effect")
		}
		time.Sleep(100 * time.Millisecond)
	}
	return user
}

// evictAsShippedServiceAccount wires the eviction the manager wires, through
// an account holding only the drain.allowEviction grant (the reconciler's
// own client stays the shipped account), and tells the reconciler it holds
// that grant (--allow-eviction).
func evictAsShippedServiceAccount(t *testing.T, d *driver) {
	t.Helper()
	impersonated := rest.CopyConfig(cfg)
	impersonated.Impersonate = rest.ImpersonationConfig{UserName: grantEviction(t)}
	cs, err := kubernetes.NewForConfig(impersonated)
	if err != nil {
		t.Fatalf("clientset: %v", err)
	}
	d.r.Evict = controller.EvictWithoutRetry(cs.CoreV1().RESTClient())
	d.r.AllowEviction = true
}

// tenantPod is a workload already on `node` holding a device.
func tenantPod(t *testing.T, ns, name, node string) {
	t.Helper()
	dev := corev1.ResourceList{"example.com/accelerator": resource.MustParse("1")}
	create(t, &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns, Labels: map[string]string{"app": "tenant"}},
		Spec: corev1.PodSpec{
			NodeName: node,
			Containers: []corev1.Container{{
				Name: "work", Image: "registry.invalid/tenant:v1",
				Resources: corev1.ResourceRequirements{Limits: dev, Requests: dev},
			}},
		},
	})
	// Running and Ready, as its kubelet would report: the Eviction API lets a
	// Pending pod go whatever its budget says, so a budget only protects a pod
	// that is actually serving.
	pod, _ := getPod(t, ns, name)
	pod.Status.Phase = corev1.PodRunning
	pod.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}
	if err := admin.Status().Update(context.Background(), pod); err != nil {
		t.Fatalf("start tenant %s: %v", name, err)
	}
}

// burninTaints are the taints on a node that this suite's policy wrote, leaving
// out the not-ready taint the apiserver puts on every kubelet-less node.
func burninTaints(node *corev1.Node) []corev1.Taint {
	var out []corev1.Taint
	for _, t := range node.Spec.Taints {
		if strings.HasPrefix(t.Key, "burnin.") {
			out = append(out, t)
		}
	}
	return out
}

func getPod(t *testing.T, ns, name string) (*corev1.Pod, bool) {
	t.Helper()
	var pod corev1.Pod
	err := admin.Get(context.Background(), types.NamespacedName{Namespace: ns, Name: name}, &pod)
	if apierrors.IsNotFound(err) {
		return nil, false
	}
	if err != nil {
		t.Fatalf("get pod %s: %v", name, err)
	}
	return &pod, true
}

// TestADrainHonoursAPodDisruptionBudgetThatBlocks: under drain mode Evict a
// tenant protected by a PodDisruptionBudget that allows no disruption is NOT
// removed — the Eviction API refuses and the run respects it. The node stays
// cordoned and unloaded while the run waits, and at the drain timeout the
// attempt is an Error and the node is given back. No runner pod is ever
// created beside the tenant.
func TestADrainHonoursAPodDisruptionBudgetThatBlocks(t *testing.T) {
	ns := newNamespace(t)
	node := nodeName(t, "drain-pdb")
	newNode(t, node)
	tenantPod(t, ns, "tenant", node)
	minAvailable := intstr.FromInt32(1)
	create(t, &policyv1.PodDisruptionBudget{
		ObjectMeta: metav1.ObjectMeta{Name: "tenant", Namespace: ns},
		Spec: policyv1.PodDisruptionBudgetSpec{
			MinAvailable: &minAvailable,
			Selector:     &metav1.LabelSelector{MatchLabels: map[string]string{"app": "tenant"}},
		},
	})

	create(t,
		customTest(ns, "smoke", nil),
		profile(ns, "acceptance", nil, burninv1alpha1.ProfileTest{TestRef: "smoke"}),
		runFor(ns, "run", "acceptance", []string{node}, func(r *burninv1alpha1.BurnInRun) {
			r.Spec.Target.Drain = &burninv1alpha1.DrainSpec{
				Mode:           burninv1alpha1.DrainEvict,
				TimeoutSeconds: int32p(60),
			}
		}),
	)

	d := newDriver(t, ns)
	d.script("", script{stdout: "miscompares=0\n"})
	d.reconcilerOver(asShippedServiceAccount(t))
	evictAsShippedServiceAccount(t, d)

	for i := 0; i < 6; i++ {
		if _, err := d.reconcile("run"); err != nil {
			t.Fatalf("reconcile %d: %v%s", i, err, forbiddenHint(err))
		}
		d.advanceClock(5 * time.Second)
	}
	pod, ok := getPod(t, ns, "tenant")
	if !ok || pod.DeletionTimestamp != nil {
		t.Fatal("the tenant was removed although its PodDisruptionBudget allows no disruption")
	}
	if pods := d.pods("run"); len(pods) != 0 {
		t.Fatalf("a runner pod was created beside a tenant the drain could not move")
	}
	if n := getNode(t, node); !n.Spec.Unschedulable {
		t.Error("the node is not cordoned while the run drains it — the scheduler can refill it")
	}
	if run := getRun(t, ns, "run"); run.Status.DrainStartedAt[node].Time.IsZero() {
		t.Error("status.drainStartedAt does not record the drain, so its timeout would restart on every restart")
	}

	d.advanceClock(time.Minute)
	run := d.run("run", 10)
	if run.Status.Phase != burninv1alpha1.RunError {
		t.Fatalf("phase = %q, want Error: %s", run.Status.Phase, summarise(run))
	}
	res := resultFor(run, "smoke", node)
	if res == nil || !strings.Contains(res.Message, "DrainTimedOut") {
		t.Fatalf("result does not say the drain timed out: %s", summarise(run))
	}
	if _, ok := getPod(t, ns, "tenant"); !ok {
		t.Error("the tenant is gone")
	}
	assertFullyReleased(t, run, node)
}

// TestADrainEvictsWhatNoBudgetProtects: with no budget in the way the tenant is
// evicted (through the Eviction API: it is marked for graceful deletion, which
// a kubelet then completes), and only once it is gone does the runner pod
// exist.
func TestADrainEvictsWhatNoBudgetProtects(t *testing.T) {
	ns := newNamespace(t)
	node := nodeName(t, "drain-ok")
	newNode(t, node)
	tenantPod(t, ns, "tenant", node)

	create(t,
		customTest(ns, "smoke", nil),
		profile(ns, "acceptance", nil, burninv1alpha1.ProfileTest{TestRef: "smoke"}),
		runFor(ns, "run", "acceptance", []string{node}, func(r *burninv1alpha1.BurnInRun) {
			r.Spec.Target.Drain = &burninv1alpha1.DrainSpec{Mode: burninv1alpha1.DrainEvict}
		}),
	)
	d := newDriver(t, ns)
	d.script("", script{stdout: "miscompares=0\n"})
	d.reconcilerOver(asShippedServiceAccount(t))
	evictAsShippedServiceAccount(t, d)

	for i := 0; i < 3; i++ {
		if _, err := d.reconcile("run"); err != nil {
			t.Fatalf("reconcile %d: %v%s", i, err, forbiddenHint(err))
		}
	}
	pod, ok := getPod(t, ns, "tenant")
	if ok && pod.DeletionTimestamp == nil {
		t.Fatal("the tenant was not evicted")
	}
	if ok {
		if pods := d.pods("run"); len(pods) != 0 {
			t.Fatal("the runner pod exists while the evicted tenant is still terminating")
		}
		// Play the kubelet: the container exits and the pod goes.
		if err := admin.Delete(context.Background(), pod, client.GracePeriodSeconds(0)); err != nil && !apierrors.IsNotFound(err) {
			t.Fatalf("finish tenant: %v", err)
		}
	}

	run := d.run("run", 40)
	if run.Status.Phase != burninv1alpha1.RunPassed {
		t.Fatalf("phase = %q, want Passed: %s", run.Status.Phase, summarise(run))
	}
	if len(run.Status.DrainStartedAt) != 0 {
		t.Errorf("status.drainStartedAt = %v after the drain completed, want empty", run.Status.DrainStartedAt)
	}
	assertFullyReleased(t, run, node)
}

// TestAnEvictDrainIsRefusedWithoutTheEvictionGrant: installed without
// drain.allowEviction, the operator holds no pods/eviction permission, so a run
// asking for an Evict drain is refused at start — Admitted=False, reason
// EvictionNotGranted — before it cordons anything or touches the tenant.
func TestAnEvictDrainIsRefusedWithoutTheEvictionGrant(t *testing.T) {
	ns := newNamespace(t)
	node := nodeName(t, "drain-nogrant")
	newNode(t, node)
	tenantPod(t, ns, "tenant", node)

	create(t,
		customTest(ns, "smoke", nil),
		profile(ns, "acceptance", nil, burninv1alpha1.ProfileTest{TestRef: "smoke"}),
		runFor(ns, "run", "acceptance", []string{node}, func(r *burninv1alpha1.BurnInRun) {
			r.Spec.Target.Drain = &burninv1alpha1.DrainSpec{Mode: burninv1alpha1.DrainEvict}
		}),
	)
	d := newDriver(t, ns)
	d.script("", script{stdout: "miscompares=0\n"})
	d.reconcilerOver(asShippedServiceAccount(t)) // AllowEviction unset, as by default

	run := d.run("run", 10)
	if run.Status.Phase != burninv1alpha1.RunError {
		t.Fatalf("phase = %q, want Error: %s", run.Status.Phase, summarise(run))
	}
	c := meta.FindStatusCondition(run.Status.Conditions, burninv1alpha1.ConditionRunAdmitted)
	if c == nil || c.Status != metav1.ConditionFalse || c.Reason != burninv1alpha1.ReasonEvictionNotGranted {
		t.Fatalf("Admitted = %+v, want False/%s", c, burninv1alpha1.ReasonEvictionNotGranted)
	}
	if !strings.Contains(c.Message, "drain.allowEviction") {
		t.Errorf("the condition does not say how to grant eviction: %q", c.Message)
	}
	if pod, ok := getPod(t, ns, "tenant"); !ok || pod.DeletionTimestamp != nil {
		t.Error("the tenant was touched although the run was refused")
	}
	if n := getNode(t, node); n.Spec.Unschedulable {
		t.Error("the node was cordoned by a run that was refused at start")
	}
	if pods := d.pods("run"); len(pods) != 0 {
		t.Error("a runner pod was created for a refused run")
	}
}

// TestAFailedNodeStaysHeldUntilReleased: under spec.onFailure the node a run
// FAILED stays out of service after the run has finished — cordoned, tainted
// and labelled per policy, with no cordon stamp for the reaper to act on — the
// node that passed goes back, and the documented release (the annotation
// `burnin release` sets) restores exactly what the run found.
func TestAFailedNodeStaysHeldUntilReleased(t *testing.T) {
	for _, tc := range []struct {
		name   string
		policy *burninv1alpha1.FailurePolicy
	}{
		{"KeepCordoned", &burninv1alpha1.FailurePolicy{Label: "burnin.example/verdict"}},
		{"Taint", &burninv1alpha1.FailurePolicy{
			Action: burninv1alpha1.FailureTaint,
			Taint:  &burninv1alpha1.FailureTaintSpec{Key: "burnin.example/failed", Effect: corev1.TaintEffectNoExecute},
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ns := newNamespace(t)
			bad, good := nodeName(t, "hold-bad"), nodeName(t, "hold-good")
			newNode(t, bad)
			newNode(t, good)

			create(t,
				customTest(ns, "gate", func(bt *burninv1alpha1.BurnInTest) {
					bt.Spec.Thresholds = []burninv1alpha1.Threshold{
						{Metric: "miscompares", Comparison: burninv1alpha1.EQ, Value: "0"},
					}
				}),
				profile(ns, "acceptance", nil, burninv1alpha1.ProfileTest{TestRef: "gate"}),
				runFor(ns, "run", "acceptance", []string{bad, good}, func(r *burninv1alpha1.BurnInRun) {
					r.Spec.OnFailure = tc.policy
				}),
			)
			d := newDriver(t, ns)
			d.script("gate@"+bad, script{stdout: "miscompares=3\n"})
			d.script("", script{stdout: "miscompares=0\n"})
			d.reconcilerOver(asShippedServiceAccount(t))
			run := d.run("run", 60)
			if run.Status.Phase != burninv1alpha1.RunFailed {
				t.Fatalf("phase = %q, want Failed: %s", run.Status.Phase, summarise(run))
			}

			// The passing node is returned exactly as on any other verdict.
			assertNoOperatorAnnotations(t, good)
			if n := getNode(t, good); n.Spec.Unschedulable || len(burninTaints(n)) != 0 {
				t.Errorf("the node that PASSED is held: unschedulable=%t taints=%v", n.Spec.Unschedulable, burninTaints(n))
			}

			held := getNode(t, bad)
			if _, ok := held.Annotations[burninv1alpha1.AnnotationFailureHoldKey()]; !ok {
				t.Fatalf("the failed node carries no failure hold: %v", held.Annotations)
			}
			if _, ok := held.Annotations[burninv1alpha1.AnnotationCordonOwnerKey()]; ok {
				t.Error("the held node still carries the cordon stamp, which the reaper would undo once the run is gone")
			}
			switch tc.policy.EffectiveAction() {
			case burninv1alpha1.FailureKeepCordoned:
				if !held.Spec.Unschedulable {
					t.Error("KeepCordoned: the failed node was returned to the scheduler")
				}
				if held.Labels["burnin.example/verdict"] != "Failed" {
					t.Errorf("label not written: %v", held.Labels)
				}
			case burninv1alpha1.FailureTaint:
				if held.Spec.Unschedulable {
					t.Error("Taint: the node should be schedulable and tainted, not cordoned")
				}
				if tt := burninTaints(held); len(tt) != 1 || tt[0].Key != "burnin.example/failed" ||
					tt[0].Effect != corev1.TaintEffectNoExecute {
					t.Errorf("taints = %v, want burnin.example/failed:NoExecute", tt)
				}
			}

			// The run going away must not release it: that is what the hold is
			// for, and the reaper must leave it alone.
			if err := admin.Delete(context.Background(), run); err != nil {
				t.Fatalf("delete run: %v", err)
			}
			fpNS := newNamespace(t)
			nfp := &controller.NodeFingerprintReconciler{Client: admin, Scheme: scheme, APIReader: admin, Namespace: fpNS}
			reconcileNode := func() {
				t.Helper()
				if _, err := nfp.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Name: bad}}); err != nil {
					t.Fatalf("node reconcile: %v", err)
				}
			}
			reconcileNode()
			if _, ok := getNode(t, bad).Annotations[burninv1alpha1.AnnotationFailureHoldKey()]; !ok {
				t.Fatal("the hold did not survive the run's deletion and a node-side pass")
			}

			// The documented operator action.
			stampNode(t, bad, map[string]string{burninv1alpha1.AnnotationReleaseHoldKey(): "now"}, getNode(t, bad).Spec.Unschedulable)
			reconcileNode()
			released := getNode(t, bad)
			if released.Spec.Unschedulable || len(burninTaints(released)) != 0 {
				t.Errorf("after release: unschedulable=%t taints=%v, want schedulable and untainted",
					released.Spec.Unschedulable, burninTaints(released))
			}
			for _, k := range []string{burninv1alpha1.AnnotationFailureHoldKey(), burninv1alpha1.AnnotationReleaseHoldKey()} {
				if _, ok := released.Annotations[k]; ok {
					t.Errorf("after release the node still carries %s", k)
				}
			}
			if _, ok := released.Labels["burnin.example/verdict"]; ok {
				t.Error("after release the node still carries the hold's label")
			}
		})
	}
}

// TestByDefaultAnOccupiedNodeIsRefused: with spec.target.drain omitted the mode
// is Refuse, so a node with a device-holding tenant on it refuses the run at
// pre-flight — before anything is cordoned — and the tenant is untouched.
func TestByDefaultAnOccupiedNodeIsRefused(t *testing.T) {
	ns := newNamespace(t)
	node := nodeName(t, "occupied")
	newNode(t, node)
	tenantPod(t, ns, "tenant", node)

	create(t,
		customTest(ns, "smoke", nil),
		profile(ns, "acceptance", nil, burninv1alpha1.ProfileTest{TestRef: "smoke"}),
		runFor(ns, "run", "acceptance", []string{node}, nil),
	)
	d := newDriver(t, ns)
	d.reconcilerOver(asShippedServiceAccount(t))
	run := d.run("run", 10)

	if run.Status.Phase != burninv1alpha1.RunError {
		t.Fatalf("phase = %q, want Error: %s", run.Status.Phase, summarise(run))
	}
	c := meta.FindStatusCondition(run.Status.Conditions, burninv1alpha1.ConditionRunAdmitted)
	if c == nil || c.Reason != burninv1alpha1.ReasonPreflightFailed {
		t.Fatalf("Admitted condition = %+v, want PreflightFailed", c)
	}
	pc := meta.FindStatusCondition(run.Status.Conditions, burninv1alpha1.PreflightConditionType(burninv1alpha1.PreflightOccupancyCheck))
	if pc == nil || pc.Status != metav1.ConditionFalse || !strings.Contains(pc.Message, node+": NodeOccupied") {
		t.Fatalf("PreflightNodeOccupied condition = %+v, want False naming %s: NodeOccupied", pc, node)
	}
	if pods := d.pods("run"); len(pods) != 0 {
		t.Errorf("a runner pod was created beside the tenant")
	}
	if pod, ok := getPod(t, ns, "tenant"); !ok || pod.DeletionTimestamp != nil {
		t.Error("Refuse touched the tenant")
	}
	assertFullyReleased(t, run, node)
}

// TestAReleasedHoldIsNotPlacedAgainByALaterPassOfTheRun: a human's release of
// a failure hold must stick while the run that placed it is still Failed.
//
// releaseCordons is level-based: a failed node of a Failed run that carries
// neither a stamp nor a hold is "still owed its hold", and it places one. A
// release leaves the node in exactly that state, so any later pass of the run
// that reaches releaseCordons put the hold straight back, after the release
// request had been consumed. Two such passes happen in practice:
//
//   - one working from the informer's copy of the run as terminate's status
//     write left it (Failed, finalizer still on), before the finalizer's
//     removal reaches the cache. This is the e2e failure on main: the
//     operator logged "released a failure hold" and then, from the run
//     reconciler, "held a failed node out of service" in the same second;
//   - one retrying after the finalizer's removal itself failed.
//
// The stale run is not invented: it is the object terminate's own status
// write returned, served back by Get the way a lagging cache would.
func TestAReleasedHoldIsNotPlacedAgainByALaterPassOfTheRun(t *testing.T) {
	ns := newNamespace(t)
	node := nodeName(t, "hold-stays-released")
	newNode(t, node)
	create(t,
		customTest(ns, "gate", func(bt *burninv1alpha1.BurnInTest) {
			bt.Spec.Thresholds = []burninv1alpha1.Threshold{
				{Metric: "miscompares", Comparison: burninv1alpha1.EQ, Value: "0"},
			}
		}),
		profile(ns, "acceptance", nil, burninv1alpha1.ProfileTest{TestRef: "gate"}),
		runFor(ns, "run", "acceptance", []string{node}, nil), // onFailure defaults to KeepCordoned
	)

	impersonated := rest.CopyConfig(cfg)
	impersonated.Impersonate = rest.ImpersonationConfig{UserName: installShippedRBAC(t)}
	live, err := client.NewWithWatch(impersonated, client.Options{Scheme: scheme})
	if err != nil {
		t.Fatalf("build impersonated client: %v", err)
	}
	var (
		stale      *burninv1alpha1.BurnInRun
		serveStale bool
	)
	cached := interceptor.NewClient(live, interceptor.Funcs{
		SubResourceUpdate: func(ctx context.Context, c client.Client, sub string, obj client.Object,
			opts ...client.SubResourceUpdateOption) error {
			if err := c.Status().Update(ctx, obj, opts...); err != nil {
				return err
			}
			if run, ok := obj.(*burninv1alpha1.BurnInRun); ok && stale == nil &&
				run.Status.Phase == burninv1alpha1.RunFailed &&
				controllerutil.ContainsFinalizer(run, burninv1alpha1.FinalizerCordonCleanup) {
				stale = run.DeepCopy()
			}
			return nil
		},
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object,
			opts ...client.GetOption) error {
			if run, ok := obj.(*burninv1alpha1.BurnInRun); ok && serveStale &&
				key == (types.NamespacedName{Namespace: ns, Name: "run"}) {
				stale.DeepCopyInto(run)
				return nil
			}
			return c.Get(ctx, key, obj, opts...)
		},
	})

	d := newDriver(t, ns)
	d.script("", script{stdout: "miscompares=3\n"})
	d.reconcilerOver(cached)
	d.r.APIReader = live // uncached reads stay uncached, as the manager wires them
	run := d.run("run", 60)
	if run.Status.Phase != burninv1alpha1.RunFailed {
		t.Fatalf("phase = %q, want Failed: %s", run.Status.Phase, summarise(run))
	}
	if stale == nil {
		t.Fatal("terminate never wrote a Failed status while still holding its finalizer; the test no longer models the race")
	}
	if _, ok := getNode(t, node).Annotations[burninv1alpha1.AnnotationFailureHoldKey()]; !ok {
		t.Fatal("the failed node carries no failure hold")
	}

	fpNS := newNamespace(t)
	nfp := &controller.NodeFingerprintReconciler{Client: admin, Scheme: scheme, APIReader: admin, Namespace: fpNS}
	stampNode(t, node, map[string]string{burninv1alpha1.AnnotationReleaseHoldKey(): "now"}, getNode(t, node).Spec.Unschedulable)
	if _, err := nfp.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Name: node}}); err != nil {
		t.Fatalf("node reconcile: %v", err)
	}
	assertReleased := func(when string) {
		t.Helper()
		n := getNode(t, node)
		if raw, ok := n.Annotations[burninv1alpha1.AnnotationFailureHoldKey()]; ok {
			t.Fatalf("%s: the node is held again (%s) and its release request is gone — "+
				"the human's release was silently undone", when, raw)
		}
		if n.Spec.Unschedulable {
			t.Fatalf("%s: the released node is cordoned again", when)
		}
	}
	assertReleased("after the release")

	// 1. A pass from a stale view of the run. Its own finalizer write is
	// rejected as stale; what matters is what it did to the node first.
	serveStale = true
	if _, err := d.reconcile("run"); err != nil && !apierrors.IsConflict(err) {
		t.Fatalf("stale-view reconcile: %v", err)
	}
	serveStale = false
	assertReleased("after a pass from a stale view of the run")

	// 2. A retried cleanup: the finalizer really is still on, as when its
	// removal failed after the release had already happened.
	current := getRun(t, ns, "run")
	controllerutil.AddFinalizer(current, burninv1alpha1.FinalizerCordonCleanup)
	if err := admin.Update(context.Background(), current); err != nil {
		t.Fatalf("restore finalizer: %v", err)
	}
	if _, err := d.reconcile("run"); err != nil {
		t.Fatalf("retried cleanup: %v%s", err, forbiddenHint(err))
	}
	assertReleased("after a retried cleanup")
	if controllerutil.ContainsFinalizer(getRun(t, ns, "run"), burninv1alpha1.FinalizerCordonCleanup) {
		t.Error("the retried cleanup did not converge: the finalizer is still on")
	}
}

// failedRunHoldsNode creates a run that fails on node and drives it to Failed.
func failedRunHoldsNode(t *testing.T, d *driver, ns, name, node string) *burninv1alpha1.BurnInRun {
	t.Helper()
	create(t, runFor(ns, name, "acceptance", []string{node}, nil))
	run := d.run(name, 60)
	if run.Status.Phase != burninv1alpha1.RunFailed {
		t.Fatalf("run %s phase = %q, want Failed: %s", name, run.Status.Phase, summarise(run))
	}
	return run
}

// releaseHoldOf asks for the failure hold on node to be cleared and runs the
// node reconciler, as a human's `burnin release` does.
func releaseHoldOf(t *testing.T, nfp *controller.NodeFingerprintReconciler, node string) {
	t.Helper()
	stampNode(t, node, map[string]string{burninv1alpha1.AnnotationReleaseHoldKey(): "now"}, getNode(t, node).Spec.Unschedulable)
	if _, err := nfp.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Name: node}}); err != nil {
		t.Fatalf("node reconcile: %v", err)
	}
	if raw, ok := getNode(t, node).Annotations[burninv1alpha1.AnnotationFailureHoldKey()]; ok {
		t.Fatalf("the hold was not released: %s", raw)
	}
}

func holdProfile(ns string) []client.Object {
	return []client.Object{
		customTest(ns, "gate", func(bt *burninv1alpha1.BurnInTest) {
			bt.Spec.Thresholds = []burninv1alpha1.Threshold{
				{Metric: "miscompares", Comparison: burninv1alpha1.EQ, Value: "0"},
			}
		}),
		profile(ns, "acceptance", nil, burninv1alpha1.ProfileTest{TestRef: "gate"}),
	}
}

// TestAReleaseRecordForOneRunDoesNotKeepAnotherRunsHoldOff: the release record
// names the run whose hold was released and nothing else. A different run that
// fails on the same node is held as usual.
func TestAReleaseRecordForOneRunDoesNotKeepAnotherRunsHoldOff(t *testing.T) {
	ns := newNamespace(t)
	node := nodeName(t, "other-run-held")
	newNode(t, node)
	create(t, holdProfile(ns)...)
	stampNode(t, node, map[string]string{burninv1alpha1.AnnotationHoldReleasedKey(): "other-ns/first/uid-of-the-first-run"}, false)

	d := newDriver(t, ns)
	d.script("", script{stdout: "miscompares=3\n"})
	d.reconcilerOver(admin)
	failedRunHoldsNode(t, d, ns, "second", node)

	if _, ok := getNode(t, node).Annotations[burninv1alpha1.AnnotationFailureHoldKey()]; !ok {
		t.Fatal("a second, different run failed on the node and it was not held: " +
			"another run's release record kept this run's hold off")
	}
}

// TestTwoReleasesOnOneNodeKeepBothRunsFromHoldingItAgain: run A's hold is
// released, then run B fails on the same node and its hold is released too. A
// later pass of A must still not hold the node. A record that kept only the
// last release (B) lost A's, and the stale pass of A held the node again.
func TestTwoReleasesOnOneNodeKeepBothRunsFromHoldingItAgain(t *testing.T) {
	ns := newNamespace(t)
	node := nodeName(t, "two-releases")
	newNode(t, node)
	create(t, holdProfile(ns)...)

	d := newDriver(t, ns)
	d.script("", script{stdout: "miscompares=3\n"})
	d.reconcilerOver(admin)
	fpNS := newNamespace(t)
	nfp := &controller.NodeFingerprintReconciler{Client: admin, Scheme: scheme, APIReader: admin, Namespace: fpNS}

	a := failedRunHoldsNode(t, d, ns, "a", node)
	releaseHoldOf(t, nfp, node)
	b := failedRunHoldsNode(t, d, ns, "b", node)
	releaseHoldOf(t, nfp, node)

	record := getNode(t, node).Annotations[burninv1alpha1.AnnotationHoldReleasedKey()]
	for _, run := range []*burninv1alpha1.BurnInRun{a, b} {
		if want := ns + "/" + run.Name + "/" + string(run.UID); !strings.Contains(record, want) {
			t.Fatalf("release record %q does not name %s", record, want)
		}
	}

	// A stale pass of A: its finalizer is on again, as when the removal failed.
	current := getRun(t, ns, "a")
	controllerutil.AddFinalizer(current, burninv1alpha1.FinalizerCordonCleanup)
	if err := admin.Update(context.Background(), current); err != nil {
		t.Fatalf("restore finalizer: %v", err)
	}
	if _, err := d.reconcile("a"); err != nil {
		t.Fatalf("retried cleanup of a: %v%s", err, forbiddenHint(err))
	}
	if raw, ok := getNode(t, node).Annotations[burninv1alpha1.AnnotationFailureHoldKey()]; ok {
		t.Fatalf("a later pass of run a held the node again (%s): the second release overwrote a's record", raw)
	}

	// An entry for a run that is gone is pruned by the node reconciler; the
	// entries of runs that exist are kept.
	stampNode(t, node, map[string]string{
		burninv1alpha1.AnnotationHoldReleasedKey(): "gone/run/uid-0," + record,
	}, false)
	if _, err := nfp.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Name: node}}); err != nil {
		t.Fatalf("node reconcile: %v", err)
	}
	if got := getNode(t, node).Annotations[burninv1alpha1.AnnotationHoldReleasedKey()]; got != record {
		t.Fatalf("release record after pruning = %q, want %q", got, record)
	}
}
