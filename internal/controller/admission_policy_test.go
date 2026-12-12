package controller

import (
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	burninv1alpha1 "github.com/baldwinSPC/glimmer-burnin/api/v1alpha1"
)

// Tests for the operator-owned BurnInPolicy: which namespace may burn in which
// node, the ceilings on what its runs may ask for, and the facility ceilings
// across all runs. Every refusal here is checked for the same shape as a busy
// refusal — terminal Error, no pod, no plan, no finalizer — because a policy
// refusal that left anything behind would be a policy that cost the fleet a node.

func pooledNode(name, pool string) *corev1.Node {
	n := gb10Node(name)
	n.Labels["burnin.example/pool"] = pool
	return n
}

func policy(ns []burninv1alpha1.NamespacePolicy, facility *burninv1alpha1.FacilityPolicy) *burninv1alpha1.BurnInPolicy {
	return &burninv1alpha1.BurnInPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: burninv1alpha1.BurnInPolicyName},
		Spec:       burninv1alpha1.BurnInPolicySpec{Namespaces: ns, Facility: facility},
	}
}

func poolEntry(namespace, pool string) burninv1alpha1.NamespacePolicy {
	return burninv1alpha1.NamespacePolicy{
		Namespace:    namespace,
		NodeSelector: metav1.LabelSelector{MatchLabels: map[string]string{"burnin.example/pool": pool}},
	}
}

func i32(v int32) *int32 { return &v }
func i64(v int64) *int64 { return &v }

// assertRefused checks the whole shape of an admission refusal for a reason.
func (h *harness) assertRefused(name, reason string, mustContain ...string) *metav1.Condition {
	h.t.Helper()
	run := h.run(name)
	if run.Status.Phase != burninv1alpha1.RunError {
		h.t.Errorf("%s phase = %q, want Error", name, run.Status.Phase)
	}
	if pods := h.allPods(name); len(pods) != 0 {
		h.t.Errorf("%s created %d pod(s) despite being refused", name, len(pods))
	}
	if _, pinned, _ := loadPlan(run); pinned {
		h.t.Errorf("%s pinned a plan although it was refused", name)
	}
	for _, f := range run.Finalizers {
		if f == burninv1alpha1.FinalizerCordonCleanup {
			h.t.Errorf("%s holds the cordon finalizer although it never cordoned anything", name)
		}
	}
	cond := h.admissionCondition(name)
	if cond == nil {
		h.t.Fatalf("%s has no Admitted condition", name)
	}
	if cond.Status != metav1.ConditionFalse || cond.Reason != reason {
		h.t.Errorf("%s Admitted = %s/%s, want False/%s (%q)", name, cond.Status, cond.Reason, reason, cond.Message)
	}
	for _, s := range mustContain {
		if !strings.Contains(cond.Message, s) {
			h.t.Errorf("%s refusal does not mention %q: %q", name, s, cond.Message)
		}
	}
	return cond
}

// With no policy object the operator behaves as it always has; that is covered
// by every other test in this package, which creates none. Once one exists, a
// namespace it does not list may not burn in anything.
func TestPolicy_AnUnlistedNamespaceIsRefused(t *testing.T) {
	h := newHarness(t,
		pooledNode("spark-a", "team-a"),
		smokeTest("fp4"),
		profile("acceptance", nil, false, testRef("fp4")),
		newRun("run1", "acceptance", "spark-a"),
		policy([]burninv1alpha1.NamespacePolicy{poolEntry("team-a", "team-a")}, nil),
	)
	h.reconcile("run1")
	h.assertRefused("run1", burninv1alpha1.ReasonNotPermitted, `"burnin"`, "spark-a")
	if h.node("spark-a").Spec.Unschedulable {
		t.Error("a refused run cordoned its target")
	}
}

// The refusal names the namespace and exactly the nodes it may not target, not
// the ones it may.
func TestPolicy_ATargetOutsideTheNamespaceAllowlistIsRefusedByName(t *testing.T) {
	h := newHarness(t,
		pooledNode("spark-a", "burnin"),
		pooledNode("spark-b", "someone-else"),
		smokeTest("fp4"),
		profile("acceptance", nil, false, testRef("fp4")),
		withNodeCap(newRun("run1", "acceptance", "spark-a", "spark-b"), 2),
		policy([]burninv1alpha1.NamespacePolicy{poolEntry("burnin", "burnin")}, nil),
	)
	h.reconcile("run1")
	cond := h.assertRefused("run1", burninv1alpha1.ReasonNotPermitted, `namespace "burnin"`, "spark-b")
	if strings.Contains(cond.Message, "spark-a") {
		t.Errorf("refusal names spark-a, which the namespace IS permitted: %q", cond.Message)
	}
	for _, n := range []string{"spark-a", "spark-b"} {
		if h.node(n).Spec.Unschedulable {
			t.Errorf("%s was cordoned by a refused run", n)
		}
	}
}

// A nodeName that does not exist cannot be shown to match the selector.
func TestPolicy_ANodeThatDoesNotExistIsNotPermitted(t *testing.T) {
	h := newHarness(t,
		smokeTest("fp4"),
		profile("acceptance", nil, false, testRef("fp4")),
		newRun("run1", "acceptance", "ghost"),
		policy([]burninv1alpha1.NamespacePolicy{{Namespace: "burnin"}}, nil),
	)
	h.reconcile("run1")
	h.assertRefused("run1", burninv1alpha1.ReasonNotPermitted, "ghost")
}

// A permitted run is admitted, and held for its whole life to the concurrency it
// was admitted with: raising the spec afterwards must not widen it, or the
// namespace ceiling and the facility count are both one edit from meaningless.
func TestPolicy_APermittedRunIsHeldToItsAdmittedConcurrency(t *testing.T) {
	entry := poolEntry("burnin", "burnin")
	entry.MaxConcurrentNodes = i32(2)
	h := newHarness(t,
		pooledNode("spark-a", "burnin"), pooledNode("spark-b", "burnin"), pooledNode("spark-c", "burnin"),
		smokeTest("fp4"),
		profile("acceptance", nil, false, testRef("fp4")),
		newRun("run1", "acceptance", "spark-a", "spark-b", "spark-c"),
		policy([]burninv1alpha1.NamespacePolicy{entry}, nil),
	)
	h.reconcile("run1")
	run := h.run("run1")
	if isTerminal(run.Status.Phase) {
		t.Fatalf("a permitted run was refused: %+v", h.admissionCondition("run1"))
	}
	c := run.Status.AdmittedCeilings
	if c == nil || c.MaxConcurrentNodes == nil || *c.MaxConcurrentNodes != 1 {
		t.Fatalf("admittedCeilings = %+v, want maxConcurrentNodes 1 (what the run was admitted asking for)", c)
	}

	run.Spec.MaxConcurrentNodes = i32(3)
	if got := maxConcurrentNodes(run); got != 1 {
		t.Errorf("after raising spec.maxConcurrentNodes to 3, the run may drive %d nodes; want 1", got)
	}
	run.Spec.MaxConcurrentNodes = nil
	run.Status.AdmittedCeilings.MaxConcurrentNodes = i32(2)
	run.Spec.MaxConcurrentNodes = i32(1)
	if got := maxConcurrentNodes(run); got != 1 {
		t.Errorf("lowering the spec below the admitted ceiling must still take effect; got %d", got)
	}
}

func TestPolicy_ConcurrencyOverTheNamespaceCeilingIsRefused(t *testing.T) {
	entry := poolEntry("burnin", "burnin")
	entry.MaxConcurrentNodes = i32(1)
	h := newHarness(t,
		pooledNode("spark-a", "burnin"), pooledNode("spark-b", "burnin"),
		smokeTest("fp4"),
		profile("acceptance", nil, false, testRef("fp4")),
		withNodeCap(newRun("run1", "acceptance", "spark-a", "spark-b"), 2),
		policy([]burninv1alpha1.NamespacePolicy{entry}, nil),
	)
	h.reconcile("run1")
	h.assertRefused("run1", burninv1alpha1.ReasonNotPermitted, "maxConcurrentNodes is 2", "ceiling of 1")
}

// spec.force overrides another run's claim on a node, so it is the policy's to
// grant. Refused whether or not anything is busy.
func TestPolicy_ForceIsRefusedUnlessTheNamespaceIsAllowedIt(t *testing.T) {
	h := newHarness(t,
		pooledNode("spark-a", "burnin"),
		smokeTest("fp4"),
		profile("acceptance", nil, false, testRef("fp4")),
		withForce(newRun("run1", "acceptance", "spark-a")),
		policy([]burninv1alpha1.NamespacePolicy{poolEntry("burnin", "burnin")}, nil),
	)
	h.reconcile("run1")
	h.assertRefused("run1", burninv1alpha1.ReasonNotPermitted, "spec.force")

	entry := poolEntry("burnin", "burnin")
	entry.AllowForce = true
	h2 := newHarness(t,
		pooledNode("spark-a", "burnin"),
		smokeTest("fp4"),
		profile("acceptance", nil, false, testRef("fp4")),
		withForce(newRun("run1", "acceptance", "spark-a")),
		policy([]burninv1alpha1.NamespacePolicy{entry}, nil),
	)
	h2.reconcile("run1")
	if isTerminal(h2.run("run1").Status.Phase) {
		t.Errorf("force was refused in a namespace allowed it: %+v", h2.admissionCondition("run1"))
	}
}

// A run with no deadline is given the namespace's; one asking for longer is
// refused.
//
// A run with no spec.deadlineSeconds still gets a default derived from its plan
// (pinEffectiveDeadline), and the ceiling bounds that default rather than
// replacing it. The test is two hours long so the derived default exceeds the
// one-hour ceiling and the ceiling is the bound in force.
func TestPolicy_MaxRunSecondsBoundsTheRunDeadline(t *testing.T) {
	entry := poolEntry("burnin", "burnin")
	entry.MaxRunSeconds = i32(3600)
	long := smokeTest("fp4")
	long.Spec.DurationSeconds = 7200

	h := newHarness(t,
		pooledNode("spark-a", "burnin"),
		long,
		profile("acceptance", nil, false, testRef("fp4")),
		newRun("run1", "acceptance", "spark-a"),
		withDeadline(newRun("run2", "acceptance", "spark-a"), 7200),
		policy([]burninv1alpha1.NamespacePolicy{entry}, nil),
	)
	h.reconcile("run1")
	run := h.run("run1")
	if got := runDeadline(run); got != time.Hour {
		t.Errorf("a run with no deadline under maxRunSeconds 3600 has deadline %v, want 1h", got)
	}
	run.Spec.DeadlineSeconds = i32(7200)
	if got := runDeadline(run); got != time.Hour {
		t.Errorf("raising spec.deadlineSeconds after admission widened the deadline to %v", got)
	}

	h.reconcile("run2")
	h.assertRefused("run2", burninv1alpha1.ReasonNotPermitted, "deadlineSeconds is 7200")
}

// The facility ceiling counts runs in EVERY namespace, and the refusal never
// names a run in another namespace.
func TestPolicy_MaxCordonedNodesCountsEveryNamespace(t *testing.T) {
	other := liveRun("tenant-b", "secret-run", "uid-secret")
	other.Spec.Target.NodeNames = []string{"spark-x"}
	h := newHarness(t,
		pooledNode("spark-x", "tenant-b"),
		pooledNode("spark-a", "burnin"), pooledNode("spark-b", "burnin"),
		smokeTest("fp4"),
		profile("acceptance", nil, false, testRef("fp4")),
		other,
		withNodeCap(newRun("run1", "acceptance", "spark-a", "spark-b"), 2),
		policy([]burninv1alpha1.NamespacePolicy{poolEntry("burnin", "burnin"), poolEntry("tenant-b", "tenant-b")},
			&burninv1alpha1.FacilityPolicy{MaxCordonedNodes: i32(2)}),
	)
	h.reconcile("run1")
	cond := h.assertRefused("run1", burninv1alpha1.ReasonFacilityCeiling, "3 node(s)", "ceiling of 2")
	if strings.Contains(cond.Message, "secret-run") || strings.Contains(cond.Message, "tenant-b") {
		t.Errorf("facility refusal names another tenant's run: %q", cond.Message)
	}
}

func TestPolicy_TheFacilityPowerBudgetIsEnforcedAcrossRuns(t *testing.T) {
	other := liveRun("tenant-b", "secret-run", "uid-secret")
	other.Spec.Target.NodeNames = []string{"spark-x"}
	facility := &burninv1alpha1.FacilityPolicy{
		MaxPowerWatts:  i64(1500),
		NodePowerWatts: i64(500),
		NodePower: []burninv1alpha1.NodePowerRule{{
			NodeSelector: metav1.LabelSelector{MatchLabels: map[string]string{"burnin.example/pool": "tenant-b"}},
			Watts:        1000,
		}},
	}
	h := newHarness(t,
		pooledNode("spark-x", "tenant-b"),
		pooledNode("spark-a", "burnin"), pooledNode("spark-b", "burnin"),
		smokeTest("fp4"),
		profile("acceptance", nil, false, testRef("fp4")),
		other,
		newRun("run1", "acceptance", "spark-a"),
		withNodeCap(newRun("run2", "acceptance", "spark-a", "spark-b"), 2),
		policy([]burninv1alpha1.NamespacePolicy{poolEntry("burnin", "burnin"), poolEntry("tenant-b", "tenant-b")},
			facility),
	)
	// 1000W already admitted + 500W for one node = 1500W: fits exactly.
	h.reconcile("run1")
	if isTerminal(h.run("run1").Status.Phase) {
		t.Fatalf("run1 fits the budget exactly and was refused: %+v", h.admissionCondition("run1"))
	}
	// run2 is behind run1 in admission order and overlaps it, so it is busy;
	// the facility check is exercised directly against it instead.
	msg, err := h.r.checkFacility(t.Context(), facility2policy(facility), h.run("run2"), []string{"spark-a", "spark-b"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(msg, "2500W") || !strings.Contains(msg, "1500W") {
		t.Errorf("a run taking the room to 2500W against a 1500W budget was not refused: %q", msg)
	}
}

func facility2policy(f *burninv1alpha1.FacilityPolicy) *burninv1alpha1.BurnInPolicy {
	return policy(nil, f)
}

// Under a power budget, a node whose draw no rule gives cannot be counted, and
// a budget over an unknown is no budget.
func TestPolicy_ANodeOfUnknownDrawIsRefusedUnderAPowerBudget(t *testing.T) {
	h := newHarness(t,
		pooledNode("spark-a", "burnin"),
		smokeTest("fp4"),
		profile("acceptance", nil, false, testRef("fp4")),
		newRun("run1", "acceptance", "spark-a"),
		policy([]burninv1alpha1.NamespacePolicy{poolEntry("burnin", "burnin")},
			&burninv1alpha1.FacilityPolicy{
				MaxPowerWatts: i64(10000),
				NodePower: []burninv1alpha1.NodePowerRule{{
					NodeSelector: metav1.LabelSelector{MatchLabels: map[string]string{"burnin.example/pool": "elsewhere"}},
					Watts:        1000,
				}},
			}),
	)
	h.reconcile("run1")
	h.assertRefused("run1", burninv1alpha1.ReasonFacilityCeiling, "spark-a")
}

// A busy refusal names a run in the SAME namespace (that is the tenant's own
// business) but not one in another namespace; the operator log keeps that.
func TestAdmission_ABusyRefusalDoesNotNameAnotherNamespacesRun(t *testing.T) {
	h := newHarness(t,
		gb10Node("spark-85a9"),
		smokeTest("fp4"),
		profile("acceptance", nil, false, testRef("fp4")),
		liveRun("tenant-b", "secret-run", "uid-secret"),
		newRun("run2", "acceptance", "spark-85a9"),
	)
	h.reconcile("run2")
	cond := h.assertRefused("run2", burninv1alpha1.ReasonTargetsBusy, "another namespace", "spark-85a9")
	run := h.run("run2")
	for _, text := range append([]string{cond.Message}, resultMessages(run)...) {
		if strings.Contains(text, "secret-run") || strings.Contains(text, "tenant-b") {
			t.Errorf("refusal names another tenant's run: %q", text)
		}
	}
}

func resultMessages(run *burninv1alpha1.BurnInRun) []string {
	var out []string
	for _, r := range run.Status.Results {
		out = append(out, r.Message)
	}
	return out
}
