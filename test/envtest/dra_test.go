package envtest

import (
	"context"
	"strconv"
	"strings"
	"sync"
	"testing"

	corev1 "k8s.io/api/core/v1"
	resourcev1 "k8s.io/api/resource/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	burninv1alpha1 "github.com/baldwinSPC/glimmer-burnin/api/v1alpha1"
	"github.com/baldwinSPC/glimmer-burnin/pkg/contract"
)

// DRA claims (#675) against a real apiserver: the CRD's one-of rule, the
// resource.k8s.io/v1 objects the operator reads, and the shipped RBAC that
// lets it read them.

func TestCELResourceClaimsSetExactlyOneSource(t *testing.T) {
	ns := newNamespace(t)
	claim := func(fields map[string]any) map[string]any {
		return map[string]any{
			"resources":      map[string]any{"claims": []any{map[string]any{"name": "gpus"}}},
			"resourceClaims": []any{fields},
		}
	}
	for i, tc := range []struct {
		name   string
		fields map[string]any
		ok     bool
	}{
		{"template", map[string]any{"name": "gpus", "resourceClaimTemplateName": "t"}, true},
		{"named claim", map[string]any{"name": "gpus", "resourceClaimName": "c"}, true},
		{"both", map[string]any{"name": "gpus", "resourceClaimName": "c", "resourceClaimTemplateName": "t"}, false},
		{"neither", map[string]any{"name": "gpus"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := admin.Create(context.Background(), rawTest(ns, "claims-"+strconv.Itoa(i), claim(tc.fields)))
			switch {
			case tc.ok && err != nil:
				t.Fatalf("apiserver refused a valid claim: %v", err)
			case !tc.ok && err == nil:
				t.Fatal("apiserver ACCEPTED a claim with both or neither source")
			case !tc.ok && !strings.Contains(err.Error(), "exactly one of resourceClaimName and resourceClaimTemplateName"):
				t.Errorf("refused, but not by the one-of rule: %v", err)
			}
		})
	}
}

// The whole Node-scope path through the operator's own service account: the
// run-start read of the template, the pod's claims, and the budget the runner
// is handed.
func TestGeneratedRBACIsEnoughForANodeScopeRunWithResourceClaims(t *testing.T) {
	ns := newNamespace(t)
	node := nodeName(t, "dra-node")
	newNode(t, node)

	create(t,
		&resourcev1.ResourceClaimTemplate{
			ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "tray-gpus"},
			Spec: resourcev1.ResourceClaimTemplateSpec{Spec: resourcev1.ResourceClaimSpec{
				Devices: resourcev1.DeviceClaim{Requests: []resourcev1.DeviceRequest{{
					Name: "gpus",
					Exactly: &resourcev1.ExactDeviceRequest{
						DeviceClassName: "gpu.nvidia.com",
						AllocationMode:  resourcev1.DeviceAllocationModeExactCount,
						Count:           4,
					},
				}}},
			}},
		},
		customTest(ns, "burn", func(bt *burninv1alpha1.BurnInTest) {
			bt.Spec.Resources.Claims = []corev1.ResourceClaim{{Name: "gpus"}}
			tmpl := "tray-gpus"
			bt.Spec.ResourceClaims = []corev1.PodResourceClaim{{Name: "gpus", ResourceClaimTemplateName: &tmpl}}
		}),
		profile(ns, "acceptance", nil, burninv1alpha1.ProfileTest{TestRef: "burn"}),
		runFor(ns, "run", "acceptance", []string{node}, nil),
	)

	d := newDriver(t, ns)
	d.script("", script{stdout: "ok=1\n", exitCode: 0})
	d.reconcilerOver(asShippedServiceAccount(t))

	run := d.run("run", 40)
	if run.Status.Phase != burninv1alpha1.RunPassed {
		t.Fatalf("run phase = %q, want Passed: %s", run.Status.Phase, summarise(run))
	}
	var pod *corev1.Pod
	for _, p := range d.seen {
		pod = p
	}
	if pod == nil {
		t.Fatal("no pod was seen")
	}
	if len(pod.Spec.ResourceClaims) != 1 || pod.Spec.ResourceClaims[0].ResourceClaimTemplateName == nil ||
		*pod.Spec.ResourceClaims[0].ResourceClaimTemplateName != "tray-gpus" {
		t.Errorf("pod resourceClaims = %+v, want the test's one template claim", pod.Spec.ResourceClaims)
	}
	var budget string
	for _, e := range pod.Spec.Containers[0].Env {
		if e.Name == contract.EnvResourceClaims {
			budget = e.Value
		}
	}
	if budget != "gpu.nvidia.com=4" {
		t.Errorf("%s = %q, want gpu.nvidia.com=4", contract.EnvResourceClaims, budget)
	}
}

// A claims read the apiserver fails TRANSIENTLY while a pod is being built is
// not a fact about the test. It used to become an Error attempt, spending one
// of the test's retries (or settling it) on an apiserver hiccup. Now the
// reconcile returns the error, so controller-runtime asks again with its
// rate-limited backoff, and the pod is built once the read succeeds.
func TestATransientClaimsReadAtPodBuildIsRetriedNotRecorded(t *testing.T) {
	ns := newNamespace(t)
	node := nodeName(t, "dra-retry")
	newNode(t, node)
	create(t,
		&resourcev1.ResourceClaimTemplate{
			ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "tray-gpus"},
			Spec: resourcev1.ResourceClaimTemplateSpec{Spec: resourcev1.ResourceClaimSpec{
				Devices: resourcev1.DeviceClaim{Requests: []resourcev1.DeviceRequest{{
					Name:    "gpus",
					Exactly: &resourcev1.ExactDeviceRequest{DeviceClassName: "gpu.nvidia.com", Count: 4},
				}}},
			}},
		},
		customTest(ns, "burn", func(bt *burninv1alpha1.BurnInTest) {
			bt.Spec.Resources.Claims = []corev1.ResourceClaim{{Name: "gpus"}}
			tmpl := "tray-gpus"
			bt.Spec.ResourceClaims = []corev1.PodResourceClaim{{Name: "gpus", ResourceClaimTemplateName: &tmpl}}
		}),
		profile(ns, "acceptance", nil, burninv1alpha1.ProfileTest{TestRef: "burn"}),
		runFor(ns, "run", "acceptance", []string{node}, nil),
	)

	// The run-start check reads the template once and passes; the plan is
	// pinned. Only then does the apiserver start refusing, so every refused
	// read is a pod build's.
	var (
		mu       sync.Mutex
		armed    bool
		failLeft = 3
		refused  int
	)
	impersonated := rest.CopyConfig(cfg)
	impersonated.Impersonate = rest.ImpersonationConfig{UserName: installShippedRBAC(t)}
	live, err := client.NewWithWatch(impersonated, client.Options{Scheme: scheme})
	if err != nil {
		t.Fatalf("build impersonated client: %v", err)
	}
	flaky := interceptor.NewClient(live, interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if _, ok := obj.(*resourcev1.ResourceClaimTemplate); ok {
				mu.Lock()
				fail := armed && failLeft > 0
				if fail {
					failLeft--
					refused++
				}
				mu.Unlock()
				if fail {
					return apierrors.NewServiceUnavailable("etcd leader changed")
				}
			}
			return c.Get(ctx, key, obj, opts...)
		},
	})
	d := newDriver(t, ns)
	d.script("", script{stdout: "ok=1\n", exitCode: 0})
	d.reconcilerOver(flaky)

	for i := 0; i < 10 && d.getRun("run").Status.Phase == ""; i++ {
		if _, err := d.reconcile("run"); err != nil {
			t.Fatalf("start reconcile: %v", err)
		}
	}
	if len(d.pods("run")) != 0 {
		t.Fatalf("the pod was built in the start pass; this test needs the build to be its own reconcile")
	}
	mu.Lock()
	armed = true
	mu.Unlock()

	transient := 0
	for i := 0; i < 10 && transient < 3; i++ {
		_, err := d.reconcile("run")
		if err == nil {
			continue
		}
		if !apierrors.IsServiceUnavailable(err) {
			t.Fatalf("reconcile %d returned %v, want the transient read error handed to the backoff", i, err)
		}
		transient++
		run := d.getRun("run")
		for _, res := range run.Status.Results {
			if len(res.Attempts) > 0 {
				t.Fatalf("a transient claims read was recorded as an attempt: %s", summarise(run))
			}
		}
		if n := len(d.pods("run")); n != 0 {
			t.Fatalf("%d pod(s) built while the claims read was failing", n)
		}
	}
	if transient != 3 || refused != 3 {
		t.Fatalf("transient reconcile errors = %d, refused reads = %d; want 3 of each", transient, refused)
	}

	// The apiserver recovers: the pod is built with its budget and the run
	// passes on its first and only attempt.
	run := d.run("run", 40)
	if run.Status.Phase != burninv1alpha1.RunPassed {
		t.Fatalf("run phase = %q, want Passed: %s", run.Status.Phase, summarise(run))
	}
	if len(run.Status.Results) != 1 || len(run.Status.Results[0].Attempts) != 1 || run.Status.Results[0].ErrorRetries != 0 {
		t.Errorf("want one Passed attempt and no error retries: %s", summarise(run))
	}
	for _, p := range d.seen {
		if v, _ := envOf(p, contract.EnvResourceClaims); v != "gpu.nvidia.com=4" {
			t.Errorf("%s = %q, want gpu.nvidia.com=4", contract.EnvResourceClaims, v)
		}
	}
}

// envOf is a runner container's environment variable.
func envOf(pod *corev1.Pod, name string) (string, bool) {
	for _, e := range pod.Spec.Containers[0].Env {
		if e.Name == name {
			return e.Value, true
		}
	}
	return "", false
}

func TestShippedRBACReadsClaimsAndNothingMore(t *testing.T) {
	user := installShippedRBAC(t)
	for _, c := range []struct {
		resource, verb string
		want           bool
	}{
		{"resourceclaimtemplates", "get", true},
		{"resourceclaims", "get", true},
		// A plain get is all dra.go needs: cmd/main.go keeps both types out of
		// the informer cache so the operator never holds list or watch on
		// every claim in the cluster, nor any write.
		{"resourceclaims", "list", false},
		{"resourceclaims", "watch", false},
		{"resourceclaims", "create", false},
		{"resourceclaimtemplates", "list", false},
	} {
		if got := can(t, user, "resource.k8s.io", c.resource, "", c.verb, "default"); got != c.want {
			t.Errorf("%s %s.resource.k8s.io: allowed=%v, want %v", c.verb, c.resource, got, c.want)
		}
	}
}
