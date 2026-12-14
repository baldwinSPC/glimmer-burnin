package envtest

import (
	"context"
	"strconv"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	resourcev1 "k8s.io/api/resource/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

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
