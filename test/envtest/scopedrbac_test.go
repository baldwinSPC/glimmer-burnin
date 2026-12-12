package envtest

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	utilyaml "k8s.io/apimachinery/pkg/util/yaml"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"

	burninv1alpha1 "github.com/baldwinSPC/glimmer-burnin/api/v1alpha1"
)

const scopedServiceAccount = "burnin-scoped"

func chartRules(t *testing.T, file string) []rbacv1.PolicyRule {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(repoRoot, "deploy", "charts", "glimmer-burnin", "rbac", file))
	if err != nil {
		t.Fatal(err)
	}
	var rules []rbacv1.PolicyRule
	if err := utilyaml.NewYAMLOrJSONDecoder(bytes.NewReader(data), 4096).Decode(&rules); err != nil {
		t.Fatalf("%s: %v", file, err)
	}
	return rules
}

// TestNamespacedRBACVariantIsEnoughForARun drives a Node- and a Pair-scope run
// through a service account holding ONLY what the chart's rbac.watchNamespaces
// variant grants: the small ClusterRole plus a Role in the run's namespace.
//
// The chart test proves the split loses no verb on paper; this proves the
// split's SCOPES are right — a namespaced resource the reconciler reads
// across namespaces, or a cluster-wide read left out of the ClusterRole, fails
// here as a Forbidden inside Reconcile.
func TestNamespacedRBACVariantIsEnoughForARun(t *testing.T) {
	installShippedRBAC(t) // creates the operator namespace
	ctx := context.Background()
	ns := newNamespace(t)
	elsewhere := newNamespace(t)

	sa := &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: scopedServiceAccount, Namespace: shippedNamespace}}
	subject := []rbacv1.Subject{{Kind: "ServiceAccount", Name: scopedServiceAccount, Namespace: shippedNamespace}}
	name := "burnin-scoped-" + ns
	objs := []client.Object{
		sa,
		&rbacv1.ClusterRole{ObjectMeta: metav1.ObjectMeta{Name: name}, Rules: chartRules(t, "cluster-rules.yaml")},
		&rbacv1.ClusterRoleBinding{
			ObjectMeta: metav1.ObjectMeta{Name: name},
			RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: name},
			Subjects:   subject,
		},
		&rbacv1.Role{ObjectMeta: metav1.ObjectMeta{Name: "burnin-scoped", Namespace: ns}, Rules: chartRules(t, "namespaced-rules.yaml")},
		&rbacv1.RoleBinding{
			ObjectMeta: metav1.ObjectMeta{Name: "burnin-scoped", Namespace: ns},
			RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "Role", Name: "burnin-scoped"},
			Subjects:   subject,
		},
	}
	for _, o := range objs {
		if err := admin.Create(ctx, o); err != nil && !strings.Contains(err.Error(), "already exists") {
			t.Fatalf("create %T: %v", o, err)
		}
	}
	t.Cleanup(func() {
		for _, o := range objs[1:3] {
			_ = admin.Delete(context.Background(), o)
		}
	})

	impersonated := rest.CopyConfig(cfg)
	impersonated.Impersonate = rest.ImpersonationConfig{
		UserName: "system:serviceaccount:" + shippedNamespace + ":" + scopedServiceAccount,
	}
	c, err := client.New(impersonated, client.Options{Scheme: scheme})
	if err != nil {
		t.Fatal(err)
	}

	server, peer := nodeName(t, "scoped-a"), nodeName(t, "scoped-b")
	newNode(t, server)
	newNode(t, peer)
	create(t,
		customTest(ns, "smoke", nil),
		customTest(ns, "fabric", func(bt *burninv1alpha1.BurnInTest) { bt.Spec.Scope = burninv1alpha1.ScopePair }),
		profile(ns, "node-suite", nil, burninv1alpha1.ProfileTest{TestRef: "smoke"}),
		profile(ns, "pair-suite", nil, burninv1alpha1.ProfileTest{TestRef: "fabric"}),
		runFor(ns, "node-run", "node-suite", []string{server}, nil),
	)

	d := newDriver(t, ns)
	d.script("", script{stdout: "x=1\n", exitCode: 0})
	d.reconcilerOver(c)
	if run := d.run("node-run", 40); run.Status.Phase != burninv1alpha1.RunPassed {
		t.Fatalf("node run under the namespaced variant: phase %q: %s", run.Status.Phase, summarise(run))
	}

	create(t, runFor(ns, "pair-run", "pair-suite", []string{server, peer}, func(r *burninv1alpha1.BurnInRun) {
		r.Spec.MaxConcurrentNodes = int32p(2)
	}))
	if run := d.run("pair-run", 60); run.Status.Phase != burninv1alpha1.RunPassed {
		t.Fatalf("pair run under the namespaced variant: phase %q: %s", run.Status.Phase, summarise(run))
	}

	// Pre-flight occupancy sees a tenant in a namespace the variant does not
	// watch: pod list stays cluster-wide for exactly this. A tenant it could
	// not see would have a burn-in run beside it.
	occupied := nodeName(t, "scoped-occupied")
	newNode(t, occupied)
	tenantPod(t, elsewhere, "tenant", occupied)
	create(t, runFor(ns, "occupied-run", "node-suite", []string{occupied}, nil))
	run := d.run("occupied-run", 20)
	if run.Status.Phase != burninv1alpha1.RunError {
		t.Fatalf("a run onto a node with a tenant in an unwatched namespace: phase %q, want Error: %s",
			run.Status.Phase, summarise(run))
	}
	if !strings.Contains(summarise(run), "NodeOccupied") {
		t.Errorf("the run was not refused for the tenant in %s: %s", elsewhere, summarise(run))
	}
	if pods := d.pods("occupied-run"); len(pods) != 0 {
		t.Error("a runner pod was created beside a tenant the scoped variant should have seen")
	}

	// And the point of the variant: outside the list, pods can be listed and
	// watched (to see occupancy) and nothing else; nothing else namespaced is
	// reachable; and eviction is not granted anywhere by default.
	user := impersonated.Impersonate.UserName
	for _, v := range []string{"list", "watch"} {
		if !can(t, user, "", "pods", "", v, elsewhere) {
			t.Errorf("the namespaced variant cannot %s pods in %s; pre-flight would miss tenants there", v, elsewhere)
		}
	}
	for _, c := range []struct{ group, resource, sub, verb string }{
		{"", "pods", "", "get"},
		{"", "pods", "", "create"},
		{"", "pods", "", "delete"},
		{"", "pods", "", "update"},
		{"", "pods", "", "patch"},
		{"", "pods", "log", "get"},
		{"", "pods", "eviction", "create"},
		{"", "configmaps", "", "list"},
		{"", "services", "", "create"},
		{"burnin.glimmer.ai", "burnintests", "", "list"},
	} {
		if can(t, user, c.group, c.resource, c.sub, c.verb, elsewhere) {
			t.Errorf("the namespaced variant can %s in %s, a namespace it does not watch",
				describePath(c.group, c.resource, c.sub, c.verb), elsewhere)
		}
	}
	if can(t, user, "", "pods", "eviction", "create", ns) {
		t.Error("the namespaced variant grants pods/eviction by default; it is opt-in through drain.allowEviction")
	}
}
