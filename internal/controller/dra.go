package controller

import (
	"context"
	"fmt"
	"sort"
	"strconv"
	"strings"

	corev1 "k8s.io/api/core/v1"
	resourcev1 "k8s.io/api/resource/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"

	burninv1alpha1 "github.com/baldwinSPC/glimmer-burnin/api/v1alpha1"
	"github.com/baldwinSPC/glimmer-burnin/pkg/contract"
)

// Dynamic Resource Allocation (#675). A test may list DRA claims
// (spec.resourceClaims); they reach its pods verbatim. Four things follow,
// and each is here:
//
//   - FAIL CLOSED ONLY FOR A TEST THAT ASKS. A test that lists no claim never
//     reads resource.k8s.io, so the operator keeps working on a cluster that
//     does not serve it. A test that lists one is refused at run start when
//     the API is not served, when a claim or template it names does not exist,
//     or when a request asks for adminAccess (a device shared with whatever
//     else holds it is not this pod's to load).
//
//   - THE BUDGET. A pod allocated GPUs through DRA has no nvidia.com/gpu limit,
//     so BURNIN_RESOURCE_LIMITS alone told every multi-device runner the pod
//     was allocated NO accelerator, and each exited 3 with the "GPU leak"
//     error. The operator now reads each claim's requests when it builds the
//     pod — from the template the pod's claim will be generated from, which is
//     what the allocation is made against — and passes the count per
//     DeviceClass as BURNIN_RESOURCE_CLAIMS. Like the limits, it interprets
//     no class: which class is an accelerator is vendor knowledge, and lives
//     in the runner image (device_fold.h). A count is ExactCount's count,
//     "all" for allocationMode All, or "?" where none can be established.
//
//   - THE RECORD. Which devices the driver actually allocated — including the
//     IMEX channel of a ComputeDomain claim — is read from each claim's
//     status.allocation while the pod runs and kept on the TestResult as
//     ClaimAllocations. A claim generated from a template is deleted once its
//     pod has terminated, so it is read when the pod is first seen running.
//
//   - REFERENCE, NOT CREATE. A ComputeDomain (resource.nvidia.com/v1beta1,
//     NVIDIA's DRA driver) is referenced by naming the ResourceClaimTemplate
//     its spec.channel.resourceClaimTemplate.name creates. The operator does
//     not create ComputeDomains: see docs/hardware/gb300.md for the decision
//     that remains.
//
// Field names are resource.k8s.io/v1's, GA in Kubernetes 1.34:
// https://kubernetes.io/blog/2025/09/01/kubernetes-v1-34-dra-updates/
// https://kubernetes.io/docs/reference/kubernetes-api/workload-resources/resource-claim-v1/

// +kubebuilder:rbac:groups=resource.k8s.io,resources=resourceclaims;resourceclaimtemplates,verbs=get

// claimBudgetUnknown is the count for a request whose device count the
// operator cannot establish before allocation. A runner counting that class
// treats it as malformed and exits 3, which is the fail-closed answer.
const claimBudgetUnknown = "?"

// podResourceClaims copies a test's claims for a pod; nil when there are none,
// so a pod built for a test without claims is byte-identical to before.
func podResourceClaims(in []corev1.PodResourceClaim) []corev1.PodResourceClaim {
	if len(in) == 0 {
		return nil
	}
	out := make([]corev1.PodResourceClaim, len(in))
	for i := range in {
		in[i].DeepCopyInto(&out[i])
	}
	return out
}

// draUnavailable reports whether err says the cluster does not serve the DRA
// API at all (no resource.k8s.io/v1 kind, or the group missing from
// discovery), as distinct from a named object that does not exist.
func draUnavailable(err error) bool {
	if err == nil {
		return false
	}
	if meta.IsNoMatchError(err) || runtime.IsNotRegisteredError(err) {
		return true
	}
	if apierrors.IsNotFound(err) {
		if st, ok := err.(apierrors.APIStatus); ok {
			if d := st.Status().Details; d != nil && d.Name == "" {
				return true // the resource itself is not served
			}
		}
	}
	return false
}

// claimRequests reads the device requests one pod claim will be allocated
// against: the template's for a template reference, the claim's own spec for
// a named claim.
func (r *BurnInRunReconciler) claimRequests(ctx context.Context, namespace string, c corev1.PodResourceClaim) ([]resourcev1.DeviceRequest, error) {
	switch {
	case c.ResourceClaimTemplateName != nil:
		var tmpl resourcev1.ResourceClaimTemplate
		if err := r.Get(ctx, types.NamespacedName{Namespace: namespace, Name: *c.ResourceClaimTemplateName}, &tmpl); err != nil {
			return nil, wrapClaimReadError(c, "ResourceClaimTemplate", *c.ResourceClaimTemplateName, err)
		}
		return tmpl.Spec.Spec.Devices.Requests, nil
	case c.ResourceClaimName != nil:
		var claim resourcev1.ResourceClaim
		if err := r.Get(ctx, types.NamespacedName{Namespace: namespace, Name: *c.ResourceClaimName}, &claim); err != nil {
			return nil, wrapClaimReadError(c, "ResourceClaim", *c.ResourceClaimName, err)
		}
		return claim.Spec.Devices.Requests, nil
	}
	return nil, fmt.Errorf("resource claim %q sets neither resourceClaimName nor resourceClaimTemplateName", c.Name)
}

func wrapClaimReadError(c corev1.PodResourceClaim, kind, name string, err error) error {
	if draUnavailable(err) {
		return fmt.Errorf("resource claim %q needs %s %q, but this cluster does not serve resource.k8s.io/v1 "+
			"(Dynamic Resource Allocation, GA in Kubernetes 1.34); only a test that lists claims is refused for that: %w",
			c.Name, kind, name, err)
	}
	return fmt.Errorf("resource claim %q: %s %q: %w", c.Name, kind, name, err)
}

// claimBudget renders BURNIN_RESOURCE_CLAIMS for a pod's claims: the device
// count per DeviceClass across every request of every claim, sorted by class.
// An adminAccess request is an error, not a count.
func (r *BurnInRunReconciler) claimBudget(ctx context.Context, namespace string, claims []corev1.PodResourceClaim) (string, error) {
	if len(claims) == 0 {
		return "", nil
	}
	counts := map[string]string{}
	add := func(class, qty string) {
		prev, seen := counts[class]
		switch {
		case !seen:
			counts[class] = qty
		case prev == claimBudgetUnknown || qty == claimBudgetUnknown:
			counts[class] = claimBudgetUnknown
		case prev == "all" || qty == "all":
			counts[class] = "all"
		default:
			a, _ := strconv.ParseInt(prev, 10, 64)
			b, _ := strconv.ParseInt(qty, 10, 64)
			counts[class] = strconv.FormatInt(a+b, 10)
		}
	}
	for _, c := range claims {
		reqs, err := r.claimRequests(ctx, namespace, c)
		if err != nil {
			return "", err
		}
		for _, req := range reqs {
			if err := budgetRequest(c.Name, req, add); err != nil {
				return "", err
			}
		}
	}
	classes := make([]string, 0, len(counts))
	for class := range counts {
		classes = append(classes, class)
	}
	sort.Strings(classes)
	parts := make([]string, 0, len(classes))
	for _, class := range classes {
		parts = append(parts, class+"="+counts[class])
	}
	return strings.Join(parts, ","), nil
}

// budgetRequest adds one DeviceRequest's devices to the budget.
func budgetRequest(claim string, req resourcev1.DeviceRequest, add func(class, qty string)) error {
	if ex := req.Exactly; ex != nil {
		if ex.AdminAccess != nil && *ex.AdminAccess {
			return fmt.Errorf("resource claim %q request %q asks for adminAccess, which hands the pod devices "+
				"that may already be in use by another; a burn-in must own the devices it loads, so it is refused", claim, req.Name)
		}
		add(ex.DeviceClassName, requestCount(ex.AllocationMode, ex.Count, ex.Capacity != nil))
		return nil
	}
	if len(req.FirstAvailable) == 0 {
		return nil
	}
	// A prioritized list: which alternative is allocated is decided by the
	// scheduler. When every alternative names the same class and count, the
	// budget is known anyway; otherwise every class it names is unknown.
	first := req.FirstAvailable[0]
	qty := requestCount(first.AllocationMode, first.Count, first.Capacity != nil)
	same := true
	for _, sub := range req.FirstAvailable[1:] {
		if sub.DeviceClassName != first.DeviceClassName || requestCount(sub.AllocationMode, sub.Count, sub.Capacity != nil) != qty {
			same = false
		}
	}
	if same {
		add(first.DeviceClassName, qty)
		return nil
	}
	for _, sub := range req.FirstAvailable {
		add(sub.DeviceClassName, claimBudgetUnknown)
	}
	return nil
}

// requestCount is one request's count. ExactCount (the default) with no
// count is one device, which is the API's own default. A request for a share
// of a device's capacity may land on a device another claim also holds, so
// its count is unknown.
func requestCount(mode resourcev1.DeviceAllocationMode, count int64, sharesCapacity bool) string {
	if sharesCapacity {
		return claimBudgetUnknown
	}
	switch mode {
	case resourcev1.DeviceAllocationModeAll:
		return "all"
	case "", resourcev1.DeviceAllocationModeExactCount:
		if count <= 0 {
			count = 1
		}
		return strconv.FormatInt(count, 10)
	}
	return claimBudgetUnknown
}

// withClaimBudget sets BURNIN_RESOURCE_CLAIMS on a freshly built pod that has
// claims. Read when the pod is built, not pinned with the plan, because a
// template's claim is generated from the template as it is when the pod is
// created: that is what the devices are allocated against. A read that fails
// for good (the template is gone, the API is not served, an adminAccess
// request) fails the build, which the caller records as a machinery Error. A
// read the apiserver failed transiently (throttling, a timeout, a dropped
// connection) is not a fact about the test: the caller checks
// transientClaimRead, builds nothing, and returns the error so
// controller-runtime asks again with its rate-limited backoff.
func (r *BurnInRunReconciler) withClaimBudget(ctx context.Context, pod *corev1.Pod) error {
	if pod == nil || len(pod.Spec.ResourceClaims) == 0 || len(pod.Spec.Containers) == 0 {
		return nil
	}
	budget, err := r.claimBudget(ctx, pod.Namespace, pod.Spec.ResourceClaims)
	if err != nil {
		return err
	}
	c := &pod.Spec.Containers[0]
	c.Env = append(c.Env, corev1.EnvVar{Name: contract.EnvResourceClaims, Value: budget})
	return nil
}

// transientClaimRead reports whether withClaimBudget failed on a read worth
// asking again. The classification is the one run start uses for the same
// reads (isConfigError): NotFound, a cluster without the DRA API and an
// adminAccess request are permanent; everything else the apiserver or the
// transport says is retried.
func transientClaimRead(err error) bool {
	return err != nil && !isConfigError(err)
}

// refuseUnusableResourceClaims is the run-start check: every claim of every
// test resolves, on a cluster that serves the API, with no adminAccess
// request, and a named claim serves at most one target. It runs where the
// profile is resolved, so a missing template waits out the same grace period
// a missing profile does. A test without claims costs no read.
func (r *BurnInRunReconciler) refuseUnusableResourceClaims(ctx context.Context, namespace string, tests []plannedTest, targets []string) error {
	for _, t := range tests {
		if len(t.Spec.ResourceClaims) == 0 {
			continue
		}
		for _, c := range t.Spec.ResourceClaims {
			if c.ResourceClaimName != nil && len(targets) > 1 {
				return fmt.Errorf("test %q: resource claim %q names the ResourceClaim %q, which is allocated on one node, "+
					"but the run has %d targets; use resourceClaimTemplateName so each pod gets its own claim",
					t.Name, c.Name, *c.ResourceClaimName, len(targets))
			}
		}
		if _, err := r.claimBudget(ctx, namespace, t.Spec.ResourceClaims); err != nil {
			return fmt.Errorf("test %q: %w", t.Name, err)
		}
	}
	return nil
}

// noteClaimAllocations records the devices each pod's claims were allocated,
// once per (node, claim, request, device). It reads only for a pod that has
// claim statuses, so a test without claims costs nothing; a claim that cannot
// be read is skipped (evidence, never a verdict) and tried again next pass.
func (r *BurnInRunReconciler) noteClaimAllocations(ctx context.Context, res *burninv1alpha1.TestResult, pods ...*corev1.Pod) bool {
	if res == nil {
		return false
	}
	changed := false
	for _, pod := range pods {
		if pod == nil || len(pod.Spec.ResourceClaims) == 0 {
			continue
		}
		for _, st := range pod.Status.ResourceClaimStatuses {
			if st.ResourceClaimName == nil || *st.ResourceClaimName == "" {
				continue
			}
			var claim resourcev1.ResourceClaim
			if err := r.Get(ctx, types.NamespacedName{Namespace: pod.Namespace, Name: *st.ResourceClaimName}, &claim); err != nil {
				continue
			}
			if claim.Status.Allocation == nil {
				continue
			}
			for _, d := range claim.Status.Allocation.Devices.Results {
				a := burninv1alpha1.ClaimAllocation{
					Node: pod.Spec.NodeName, Claim: st.Name, Request: d.Request,
					Driver: d.Driver, Pool: d.Pool, Device: d.Device,
				}
				if addClaimAllocation(res, a) {
					changed = true
				}
			}
		}
	}
	return changed
}

// maxClaimAllocations matches the CRD's MaxItems on the field.
const maxClaimAllocations = 256

func addClaimAllocation(res *burninv1alpha1.TestResult, a burninv1alpha1.ClaimAllocation) bool {
	for _, have := range res.ClaimAllocations {
		if have == a {
			return false
		}
	}
	if len(res.ClaimAllocations) >= maxClaimAllocations {
		return false
	}
	res.ClaimAllocations = append(res.ClaimAllocations, a)
	sort.Slice(res.ClaimAllocations, func(i, j int) bool {
		x, y := res.ClaimAllocations[i], res.ClaimAllocations[j]
		if x.Node != y.Node {
			return x.Node < y.Node
		}
		if x.Claim != y.Claim {
			return x.Claim < y.Claim
		}
		if x.Request != y.Request {
			return x.Request < y.Request
		}
		return x.Driver+"/"+x.Pool+"/"+x.Device < y.Driver+"/"+y.Pool+"/"+y.Device
	})
	return true
}
