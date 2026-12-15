package controller

import (
	"context"
	"errors"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	resourcev1 "k8s.io/api/resource/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	burninv1alpha1 "github.com/baldwinSPC/glimmer-burnin/api/v1alpha1"
	"github.com/baldwinSPC/glimmer-burnin/pkg/contract"
)

// The DeviceClass names below are NVIDIA's DRA driver's
// (kubernetes-sigs/dra-driver-nvidia-gpu, deployments/helm templates).

func gpuTemplate(name string, mode resourcev1.DeviceAllocationMode, count int64) *resourcev1.ResourceClaimTemplate {
	return &resourcev1.ResourceClaimTemplate{
		ObjectMeta: metav1.ObjectMeta{Namespace: "burnin", Name: name},
		Spec: resourcev1.ResourceClaimTemplateSpec{Spec: resourcev1.ResourceClaimSpec{
			Devices: resourcev1.DeviceClaim{Requests: []resourcev1.DeviceRequest{{
				Name: "gpus",
				Exactly: &resourcev1.ExactDeviceRequest{
					DeviceClassName: "gpu.nvidia.com", AllocationMode: mode, Count: count,
				},
			}}},
		}},
	}
}

// channelTemplate is the shape a ComputeDomain's controller generates for
// spec.channel.resourceClaimTemplate.name: one channel device.
func channelTemplate(name string) *resourcev1.ResourceClaimTemplate {
	return &resourcev1.ResourceClaimTemplate{
		ObjectMeta: metav1.ObjectMeta{Namespace: "burnin", Name: name},
		Spec: resourcev1.ResourceClaimTemplateSpec{Spec: resourcev1.ResourceClaimSpec{
			Devices: resourcev1.DeviceClaim{Requests: []resourcev1.DeviceRequest{{
				Name:    "channel",
				Exactly: &resourcev1.ExactDeviceRequest{DeviceClassName: "compute-domain-default-channel.nvidia.com"},
			}}},
		}},
	}
}

func draTest(name string, scope burninv1alpha1.TestScope, claims ...corev1.PodResourceClaim) *burninv1alpha1.BurnInTest {
	var used []corev1.ResourceClaim
	for _, c := range claims {
		used = append(used, corev1.ResourceClaim{Name: c.Name})
	}
	return &burninv1alpha1.BurnInTest{
		ObjectMeta: metav1.ObjectMeta{Namespace: "burnin", Name: name},
		Spec: burninv1alpha1.BurnInTestSpec{
			Kind:           burninv1alpha1.KindGPUBurn,
			Scope:          scope,
			Runner:         &burninv1alpha1.RunnerSpec{Image: "example.invalid/gpu-burn:dev"},
			Resources:      corev1.ResourceRequirements{Claims: used},
			ResourceClaims: claims,
		},
	}
}

// draPtr is a pointer to v (k8s.io/utils/ptr is not a direct dependency).
func draPtr[T any](v T) *T { return &v }

func fromTemplate(name, template string) corev1.PodResourceClaim {
	return corev1.PodResourceClaim{Name: name, ResourceClaimTemplateName: draPtr(template)}
}

func claimEnvOf(pod *corev1.Pod, name string) (string, bool) {
	for _, e := range pod.Spec.Containers[0].Env {
		if e.Name == name {
			return e.Value, true
		}
	}
	return "", false
}

func TestRun_ResourceClaimsReachThePodWithTheirBudget(t *testing.T) {
	h := newHarness(t,
		gb10Node("tray-a"),
		gpuTemplate("four-gpus", resourcev1.DeviceAllocationModeExactCount, 4),
		channelTemplate("cd-channel"),
		draTest("burn", burninv1alpha1.ScopeNode, fromTemplate("gpus", "four-gpus"), fromTemplate("imex", "cd-channel")),
		profile("acceptance", nil, false, testRef("burn")),
		newRun("run1", "acceptance", "tray-a"),
	)
	var pods []*corev1.Pod
	for i := 0; i < 10 && len(pods) == 0; i++ {
		h.reconcile("run1")
		pods = h.allPods("run1")
	}
	if len(pods) != 1 {
		t.Fatalf("pods = %d, want 1 (phase %q)", len(pods), h.run("run1").Status.Phase)
	}
	pod := pods[0]
	if got := len(pod.Spec.ResourceClaims); got != 2 || *pod.Spec.ResourceClaims[0].ResourceClaimTemplateName != "four-gpus" {
		t.Fatalf("pod resourceClaims = %+v, want the test's two, verbatim", pod.Spec.ResourceClaims)
	}
	if got := pod.Spec.Containers[0].Resources.Claims; len(got) != 2 {
		t.Errorf("container claims = %+v, want both named", got)
	}
	got, ok := claimEnvOf(pod, contract.EnvResourceClaims)
	if want := "compute-domain-default-channel.nvidia.com=1,gpu.nvidia.com=4"; !ok || got != want {
		t.Errorf("%s = %q (set %v), want %q", contract.EnvResourceClaims, got, ok, want)
	}

	// Running: the claims' allocations are recorded, the IMEX channel among
	// them, and recording twice adds nothing.
	if err := h.c.Create(context.Background(), &resourcev1.ResourceClaim{
		ObjectMeta: metav1.ObjectMeta{Namespace: "burnin", Name: pod.Name + "-imex-x"},
		Status: resourcev1.ResourceClaimStatus{Allocation: &resourcev1.AllocationResult{
			Devices: resourcev1.DeviceAllocationResult{Results: []resourcev1.DeviceRequestAllocationResult{{
				Request: "channel", Driver: "compute-domain.nvidia.com", Pool: "tray-a", Device: "channel-0",
			}}},
		}},
	}); err != nil {
		t.Fatal(err)
	}
	pod.Spec.NodeName = "tray-a"
	if err := h.c.Update(context.Background(), pod); err != nil {
		t.Fatal(err)
	}
	pod.Status.ResourceClaimStatuses = []corev1.PodResourceClaimStatus{{Name: "imex", ResourceClaimName: draPtr(pod.Name + "-imex-x")}}
	h.startPod(pod)
	h.reconcile("run1")
	h.reconcile("run1")
	run := h.run("run1")
	if len(run.Status.Results) != 1 {
		t.Fatalf("results = %d, want 1", len(run.Status.Results))
	}
	want := []burninv1alpha1.ClaimAllocation{{
		Node: "tray-a", Claim: "imex", Request: "channel", Driver: "compute-domain.nvidia.com", Pool: "tray-a", Device: "channel-0",
	}}
	if got := run.Status.Results[0].ClaimAllocations; len(got) != 1 || got[0] != want[0] {
		t.Errorf("claimAllocations = %+v, want %+v", got, want)
	}
}

func TestRun_ATestWithoutClaimsNeverReadsTheDRAAPI(t *testing.T) {
	reads := 0
	h := newHarnessWithInterceptor(t, func(client.Client) interceptor.Funcs {
		return interceptor.Funcs{Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			switch obj.(type) {
			case *resourcev1.ResourceClaim, *resourcev1.ResourceClaimTemplate:
				reads++
			}
			return c.Get(ctx, key, obj, opts...)
		}}
	},
		gb10Node("spark-a"),
		draTest("burn", burninv1alpha1.ScopeNode),
		profile("acceptance", nil, false, testRef("burn")),
		newRun("run1", "acceptance", "spark-a"),
	)
	for i := 0; i < 10 && len(h.allPods("run1")) == 0; i++ {
		h.reconcile("run1")
	}
	pods := h.allPods("run1")
	if len(pods) != 1 {
		t.Fatalf("pods = %d, want 1: a test without claims must run on a cluster with no DRA API (phase %q)",
			len(pods), h.run("run1").Status.Phase)
	}
	if reads != 0 {
		t.Errorf("%d DRA read(s) for a test that lists no claims", reads)
	}
	if pods[0].Spec.ResourceClaims != nil {
		t.Errorf("pod resourceClaims = %+v, want nil", pods[0].Spec.ResourceClaims)
	}
	if _, ok := claimEnvOf(pods[0], contract.EnvResourceClaims); ok {
		t.Errorf("%s set on a pod with no claims", contract.EnvResourceClaims)
	}
}

func TestRun_ClaimsAreRefusedAtStartWhenTheyCannotBeHonoured(t *testing.T) {
	adminAccess := gpuTemplate("admin", resourcev1.DeviceAllocationModeExactCount, 1)
	adminAccess.Spec.Spec.Devices.Requests[0].Exactly.AdminAccess = draPtr(true)
	named := draTest("burn", burninv1alpha1.ScopeNode, corev1.PodResourceClaim{Name: "gpus", ResourceClaimName: draPtr("shared")})
	for _, tc := range []struct {
		name   string
		noDRA  bool
		objs   []client.Object
		nodes  []string
		want   string
		absent bool
	}{
		{name: "no DRA API on the cluster", noDRA: true,
			objs: []client.Object{draTest("burn", burninv1alpha1.ScopeNode, fromTemplate("gpus", "four-gpus"))},
			want: "does not serve resource.k8s.io/v1"},
		{name: "missing template",
			objs: []client.Object{draTest("burn", burninv1alpha1.ScopeNode, fromTemplate("gpus", "absent"))},
			want: `ResourceClaimTemplate "absent"`},
		{name: "adminAccess",
			objs: []client.Object{adminAccess, draTest("burn", burninv1alpha1.ScopeNode, fromTemplate("gpus", "admin"))},
			want: "adminAccess"},
		{name: "a named claim across two targets",
			objs:  []client.Object{named, gb10Node("spark-b")},
			nodes: []string{"spark-a", "spark-b"},
			want:  "allocated on one node"},
		{name: "a claim no container uses",
			objs: []client.Object{func() *burninv1alpha1.BurnInTest {
				bt := draTest("burn", burninv1alpha1.ScopeNode, fromTemplate("gpus", "four-gpus"))
				bt.Spec.Resources.Claims = nil
				return bt
			}(), gpuTemplate("four-gpus", resourcev1.DeviceAllocationModeExactCount, 4)},
			want: "visible to no container"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			nodes := tc.nodes
			if nodes == nil {
				nodes = []string{"spark-a"}
			}
			objs := append([]client.Object{gb10Node("spark-a"),
				profile("acceptance", nil, false, testRef("burn")),
				newRun("run1", "acceptance", nodes...)}, tc.objs...)
			var h *harness
			if tc.noDRA {
				// The apiserver serves no resource.k8s.io/v1: every DRA read is
				// a no-kind-match, as a RESTMapper without the group answers.
				h = newHarnessWithInterceptor(t, func(client.Client) interceptor.Funcs {
					return interceptor.Funcs{Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
						switch obj.(type) {
						case *resourcev1.ResourceClaim, *resourcev1.ResourceClaimTemplate:
							return &meta.NoKindMatchError{GroupKind: resourcev1.SchemeGroupVersion.WithKind("ResourceClaimTemplate").GroupKind(), SearchedVersions: []string{"v1"}}
						}
						return c.Get(ctx, key, obj, opts...)
					}}
				}, objs...)
			} else {
				h = newHarness(t, objs...)
			}
			h.reconcileUntilSettled("run1")
			run := h.run("run1")
			if run.Status.Phase != burninv1alpha1.RunError {
				t.Fatalf("phase = %q, want Error", run.Status.Phase)
			}
			var msgs []string
			for _, r := range run.Status.Results {
				msgs = append(msgs, r.Message)
			}
			for _, c := range run.Status.Conditions {
				msgs = append(msgs, c.Message)
			}
			if all := strings.Join(msgs, " | "); !strings.Contains(all, tc.want) {
				t.Errorf("messages = %q, want one containing %q", all, tc.want)
			}
			if len(h.allPods("run1")) != 0 {
				t.Error("a pod was created for a refused claim")
			}
			h.assertNoStrandedCordons()
		})
	}
}

func TestClaimBudget(t *testing.T) {
	firstAvailable := func(name string, subs ...resourcev1.DeviceSubRequest) *resourcev1.ResourceClaimTemplate {
		return &resourcev1.ResourceClaimTemplate{
			ObjectMeta: metav1.ObjectMeta{Namespace: "burnin", Name: name},
			Spec: resourcev1.ResourceClaimTemplateSpec{Spec: resourcev1.ResourceClaimSpec{
				Devices: resourcev1.DeviceClaim{Requests: []resourcev1.DeviceRequest{{Name: "r", FirstAvailable: subs}}},
			}},
		}
	}
	shared := gpuTemplate("shared", resourcev1.DeviceAllocationModeExactCount, 1)
	shared.Spec.Spec.Devices.Requests[0].Exactly.Capacity = &resourcev1.CapacityRequirements{}
	h := newHarness(t,
		gpuTemplate("four", resourcev1.DeviceAllocationModeExactCount, 4),
		gpuTemplate("default-count", "", 0),
		gpuTemplate("all", resourcev1.DeviceAllocationModeAll, 0),
		channelTemplate("channel"),
		shared,
		firstAvailable("same", resourcev1.DeviceSubRequest{Name: "a", DeviceClassName: "gpu.nvidia.com", Count: 2},
			resourcev1.DeviceSubRequest{Name: "b", DeviceClassName: "gpu.nvidia.com", Count: 2}),
		firstAvailable("differ", resourcev1.DeviceSubRequest{Name: "a", DeviceClassName: "gpu.nvidia.com", Count: 8},
			resourcev1.DeviceSubRequest{Name: "b", DeviceClassName: "mig.nvidia.com", Count: 2}),
		&resourcev1.ResourceClaim{
			ObjectMeta: metav1.ObjectMeta{Namespace: "burnin", Name: "named"},
			Spec: resourcev1.ResourceClaimSpec{Devices: resourcev1.DeviceClaim{Requests: []resourcev1.DeviceRequest{{
				Name: "gpus", Exactly: &resourcev1.ExactDeviceRequest{DeviceClassName: "gpu.nvidia.com", Count: 2},
			}}}},
		},
	)
	for _, tc := range []struct {
		name   string
		claims []corev1.PodResourceClaim
		want   string
	}{
		{"exact count", []corev1.PodResourceClaim{fromTemplate("g", "four")}, "gpu.nvidia.com=4"},
		{"ExactCount defaults to one", []corev1.PodResourceClaim{fromTemplate("g", "default-count")}, "gpu.nvidia.com=1"},
		{"All", []corev1.PodResourceClaim{fromTemplate("g", "all")}, "gpu.nvidia.com=all"},
		{"two claims of one class add", []corev1.PodResourceClaim{fromTemplate("a", "four"), fromTemplate("b", "default-count")}, "gpu.nvidia.com=5"},
		{"All absorbs a count", []corev1.PodResourceClaim{fromTemplate("a", "four"), fromTemplate("b", "all")}, "gpu.nvidia.com=all"},
		{"sorted by class", []corev1.PodResourceClaim{fromTemplate("g", "four"), fromTemplate("c", "channel")},
			"compute-domain-default-channel.nvidia.com=1,gpu.nvidia.com=4"},
		{"a shared-capacity request is unknown", []corev1.PodResourceClaim{fromTemplate("g", "shared")}, "gpu.nvidia.com=?"},
		{"alternatives that agree", []corev1.PodResourceClaim{fromTemplate("g", "same")}, "gpu.nvidia.com=2"},
		{"alternatives that differ", []corev1.PodResourceClaim{fromTemplate("g", "differ")}, "gpu.nvidia.com=?,mig.nvidia.com=?"},
		{"unknown absorbs a count", []corev1.PodResourceClaim{fromTemplate("a", "four"), fromTemplate("b", "shared")}, "gpu.nvidia.com=?"},
		{"a named claim", []corev1.PodResourceClaim{{Name: "g", ResourceClaimName: draPtr("named")}}, "gpu.nvidia.com=2"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := h.r.claimBudget(context.Background(), "burnin", tc.claims)
			if err != nil || got != tc.want {
				t.Errorf("claimBudget = %q, %v; want %q", got, err, tc.want)
			}
		})
	}
}

func TestNoteClaimAllocations_Deduplicates(t *testing.T) {
	h := newHarness(t, &resourcev1.ResourceClaim{
		ObjectMeta: metav1.ObjectMeta{Namespace: "burnin", Name: "gen-1"},
		Status: resourcev1.ResourceClaimStatus{Allocation: &resourcev1.AllocationResult{
			Devices: resourcev1.DeviceAllocationResult{Results: []resourcev1.DeviceRequestAllocationResult{
				{Request: "gpus", Driver: "gpu.nvidia.com", Pool: "tray-a", Device: "gpu-1"},
				{Request: "gpus", Driver: "gpu.nvidia.com", Pool: "tray-a", Device: "gpu-0"},
			}},
		}},
	})
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Namespace: "burnin", Name: "p"},
		Spec:       corev1.PodSpec{NodeName: "tray-a", ResourceClaims: []corev1.PodResourceClaim{fromTemplate("gpus", "t")}},
		Status: corev1.PodStatus{ResourceClaimStatuses: []corev1.PodResourceClaimStatus{
			{Name: "gpus", ResourceClaimName: draPtr("gen-1")},
			{Name: "gone", ResourceClaimName: draPtr("deleted-already")},
		}},
	}
	res := &burninv1alpha1.TestResult{}
	if !h.r.noteClaimAllocations(context.Background(), res, pod, nil) {
		t.Fatal("first note changed nothing")
	}
	if h.r.noteClaimAllocations(context.Background(), res, pod) {
		t.Error("a second note of the same allocation reported a change")
	}
	if len(res.ClaimAllocations) != 2 || res.ClaimAllocations[0].Device != "gpu-0" {
		t.Errorf("claimAllocations = %+v, want gpu-0 then gpu-1", res.ClaimAllocations)
	}
}

// A claims read failed transiently while building a pod is handed to
// controller-runtime's backoff, never recorded as an Error attempt. Node scope
// is covered against a real apiserver (test/envtest/dra_test.go); this covers
// the Pair and Group builders, both ends and every rank.
func TestRun_ATransientClaimsReadAtPodBuildIsRetried(t *testing.T) {
	for _, scope := range []burninv1alpha1.TestScope{burninv1alpha1.ScopePair, burninv1alpha1.ScopeGroup} {
		t.Run(string(scope), func(t *testing.T) {
			armed, refused := false, 0
			run := newRun("run1", "acceptance", "tray-a", "tray-b")
			run.Spec.MaxConcurrentNodes = i32(2)
			h := newHarnessWithInterceptor(t, func(client.Client) interceptor.Funcs {
				return interceptor.Funcs{Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					if _, ok := obj.(*resourcev1.ResourceClaimTemplate); ok && armed {
						refused++
						return apierrors.NewTooManyRequests("slow down", 1)
					}
					return c.Get(ctx, key, obj, opts...)
				}}
			},
				gb10Node("tray-a"), gb10Node("tray-b"),
				gpuTemplate("four-gpus", resourcev1.DeviceAllocationModeExactCount, 4),
				draTest("burn", scope, fromTemplate("gpus", "four-gpus")),
				profile("acceptance", nil, false, testRef("burn")),
				run,
			)
			reconcile := func() error {
				_, err := h.r.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "burnin", Name: "run1"}})
				return err
			}
			if err := reconcile(); err != nil { // start: the run-start read passes
				t.Fatalf("start: %v", err)
			}
			// throttle fails every claims read until three reconciles have
			// handed the error back, and checks nothing was built or recorded.
			throttle := func(stage string, pods int) {
				t.Helper()
				armed, refused = true, 0
				defer func() { armed = false }()
				throttled := 0
				for i := 0; i < 20 && throttled < 3; i++ {
					err := reconcile()
					switch {
					case apierrors.IsTooManyRequests(err):
						throttled++
					case err != nil:
						t.Fatalf("%s, reconcile %d: %v, want only the throttled read handed back for backoff", stage, i, err)
					}
					for _, p := range h.allPods("run1") {
						h.readyPod(p)
					}
				}
				if throttled < 3 || refused == 0 {
					t.Fatalf("%s: throttled reconciles = %d, refused reads = %d; want the build to keep handing the read back (phase %q: %+v)",
						stage, throttled, refused, h.run("run1").Status.Phase, h.run("run1").Status.Results)
				}
				if n := len(h.allPods("run1")); n != pods {
					t.Fatalf("%s: %d pod(s), want %d: nothing is built while its claims read fails", stage, n, pods)
				}
				for _, res := range h.run("run1").Status.Results {
					for _, a := range res.Attempts {
						if a.Phase == burninv1alpha1.RunError {
							t.Fatalf("%s: a transient claims read was recorded as an Error attempt: %+v", stage, res)
						}
					}
					if res.Phase == burninv1alpha1.RunError {
						t.Fatalf("%s: a transient claims read settled the result as Error: %+v", stage, res)
					}
				}
			}
			throttle("the first pod (server or root)", 0)
			for i := 0; i < 10 && len(h.allPods("run1")) < 1; i++ {
				h.reconcile("run1")
			}
			for _, p := range h.allPods("run1") {
				h.readyPod(p) // the server, or the root, must be up before its peer is built
			}
			throttle("the second pod (client or rank 1)", 1)
			for i := 0; i < 10 && len(h.allPods("run1")) < 2; i++ {
				h.reconcile("run1")
			}
			pods := h.allPods("run1")
			if len(pods) != 2 {
				t.Fatalf("pods = %d after the apiserver recovered, want 2", len(pods))
			}
			for _, p := range pods {
				if v, _ := claimEnvOf(p, contract.EnvResourceClaims); v != "gpu.nvidia.com=4" {
					t.Errorf("%s: %s = %q, want gpu.nvidia.com=4", p.Name, contract.EnvResourceClaims, v)
				}
			}
		})
	}
}

func TestTransientClaimRead(t *testing.T) {
	gr := resourcev1.Resource("resourceclaimtemplates")
	c := corev1.PodResourceClaim{Name: "gpus"}
	for _, tc := range []struct {
		name string
		err  error
		want bool
	}{
		{"nil", nil, false},
		{"throttled", wrapClaimReadError(c, "ResourceClaimTemplate", "t", apierrors.NewTooManyRequests("slow", 1)), true},
		{"server timeout", wrapClaimReadError(c, "ResourceClaimTemplate", "t", apierrors.NewServerTimeout(gr, "get", 1)), true},
		{"unavailable", wrapClaimReadError(c, "ResourceClaimTemplate", "t", apierrors.NewServiceUnavailable("etcd")), true},
		{"internal", wrapClaimReadError(c, "ResourceClaimTemplate", "t", apierrors.NewInternalError(errors.New("boom"))), true},
		{"not found", wrapClaimReadError(c, "ResourceClaimTemplate", "t", apierrors.NewNotFound(gr, "t")), false},
		{"adminAccess", errors.New(`resource claim "gpus" request "gpus" asks for adminAccess`), false},
	} {
		if got := transientClaimRead(tc.err); got != tc.want {
			t.Errorf("%s: transientClaimRead = %v, want %v", tc.name, got, tc.want)
		}
	}
}
