package envtest

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	burninv1alpha1 "github.com/baldwinSPC/glimmer-burnin/api/v1alpha1"
)

const (
	digestImage = "registry.invalid/runner@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	poolLabel   = "burnin.glimmer.ai/node-pool"
)

// installAdmissionPolicies applies the SHIPPED config/admission manifests, with
// each binding narrowed to namespaces carrying the returned label.
//
// The apiserver is shared with every other test in this package, whose fixtures
// use un-pinned images and no node-pool label. Binding the policies cluster-wide
// would deny them; narrowing the binding changes where the policies apply and
// leaves every expression exactly as shipped.
func installAdmissionPolicies(t *testing.T) (labelKey, labelVal string) {
	t.Helper()
	objs, err := readManifestObjects(filepath.Join(repoRoot, "config", "admission", "policies.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	labelKey, labelVal = "admission-test", strings.ReplaceAll(strings.ToLower(t.Name()), "/", "-")
	var policies []string
	for _, o := range objs {
		if o.GetKind() == "ValidatingAdmissionPolicyBinding" {
			if err := unstructured.SetNestedField(o.Object, map[string]any{
				"matchLabels": map[string]any{labelKey: labelVal},
			}, "spec", "matchResources", "namespaceSelector"); err != nil {
				t.Fatal(err)
			}
		}
		if err := admin.Create(context.Background(), o); err != nil {
			t.Fatalf("create %s %s: %v", o.GetKind(), o.GetName(), err)
		}
		o := o
		t.Cleanup(func() { _ = admin.Delete(context.Background(), o) })
		if o.GetKind() == "ValidatingAdmissionPolicy" {
			policies = append(policies, o.GetName())
		}
	}
	// A policy that did not compile is not a policy that denies nothing: with
	// failurePolicy Fail it denies everything. Either way, say so here.
	deadline := time.Now().Add(30 * time.Second)
	for _, name := range policies {
		for {
			p := &unstructured.Unstructured{}
			p.SetAPIVersion("admissionregistration.k8s.io/v1")
			p.SetKind("ValidatingAdmissionPolicy")
			if err := admin.Get(context.Background(), types.NamespacedName{Name: name}, p); err != nil {
				t.Fatal(err)
			}
			checks, _, _ := unstructured.NestedSlice(p.Object, "status", "typeChecking", "expressionWarnings")
			if len(checks) > 0 {
				t.Fatalf("policy %s has CEL type-checking warnings: %v", name, checks)
			}
			if _, found, _ := unstructured.NestedMap(p.Object, "status", "typeChecking"); found || time.Now().After(deadline) {
				break
			}
			time.Sleep(200 * time.Millisecond)
		}
	}
	return labelKey, labelVal
}

func tenantNamespace(t *testing.T, labelKey, labelVal string, extra map[string]string) string {
	t.Helper()
	name := newNamespace(t)
	var ns corev1.Namespace
	if err := admin.Get(context.Background(), types.NamespacedName{Name: name}, &ns); err != nil {
		t.Fatal(err)
	}
	ns.Labels = map[string]string{labelKey: labelVal}
	for k, v := range extra {
		ns.Labels[k] = v
	}
	if err := admin.Update(context.Background(), &ns); err != nil {
		t.Fatal(err)
	}
	return name
}

// denied reports whether a dry-run create is refused by admission, and why.
func denied(obj client.Object) (bool, string) {
	err := admin.Create(context.Background(), obj, client.DryRunAll)
	if err == nil {
		return false, ""
	}
	return true, err.Error()
}

// waitEnforced blocks until the policy controller has compiled the policies,
// which it does asynchronously after they are created.
func waitEnforced(t *testing.T, probe client.Object) {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for {
		if d, _ := denied(probe); d {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("the admission policies never began denying; they were not enforced")
		}
		time.Sleep(200 * time.Millisecond)
	}
}

func expectAdmit(t *testing.T, what string, obj client.Object) {
	t.Helper()
	if d, msg := denied(obj); d {
		t.Errorf("%s: want admitted, got denied: %s", what, msg)
	}
}

func expectDeny(t *testing.T, what, wantInMessage string, obj client.Object) {
	t.Helper()
	d, msg := denied(obj)
	if !d {
		t.Errorf("%s: want denied, got admitted", what)
		return
	}
	if !strings.Contains(msg, wantInMessage) {
		t.Errorf("%s: denied for the wrong reason.\nwant substring %q\ngot %s", what, wantInMessage, msg)
	}
}

func TestAdmissionPoliciesEnforceRunnerImagesAndPrivilege(t *testing.T) {
	key, val := installAdmissionPolicies(t)
	plain := tenantNamespace(t, key, val, nil)
	priv := tenantNamespace(t, key, val, map[string]string{"burnin.glimmer.ai/privileged-runners": "allowed"})

	unpinned := func(ns, name string) *burninv1alpha1.BurnInTest {
		return customTest(ns, name, nil) // registry.invalid/never-pulled:v1
	}
	waitEnforced(t, unpinned(plain, "probe"))

	pinned := func(ns, name string, mutate func(*burninv1alpha1.BurnInTest)) *burninv1alpha1.BurnInTest {
		return customTest(ns, name, func(bt *burninv1alpha1.BurnInTest) {
			bt.Spec.Runner.Image = digestImage
			if mutate != nil {
				mutate(bt)
			}
		})
	}

	expectAdmit(t, "digest-pinned image", pinned(plain, "ok", nil))
	expectAdmit(t, "no image at all (the operator's built-in default)",
		customTest(plain, "noimg", func(bt *burninv1alpha1.BurnInTest) { bt.Spec.Runner.Image = "" }))
	expectDeny(t, "tag-only image", "pinned by digest", unpinned(plain, "tag"))
	expectDeny(t, "short digest", "pinned by digest", customTest(plain, "short", func(bt *burninv1alpha1.BurnInTest) {
		bt.Spec.Runner.Image = "registry.invalid/runner@sha256:abc"
	}))
	expectDeny(t, "tag plus digest-looking suffix elsewhere", "pinned by digest", customTest(plain, "tagonly", func(bt *burninv1alpha1.BurnInTest) {
		bt.Spec.Runner.Image = "registry.invalid/runner:sha256-0123"
	}))
	expectDeny(t, "unpinned prepare image", "pinned by digest", pinned(plain, "prep", func(bt *burninv1alpha1.BurnInTest) {
		bt.Spec.Runner.Prepare = []burninv1alpha1.PrepareStep{{Image: "registry.invalid/dcgm:4.5", CopyFrom: "/usr", MountPath: "/opt/x"}}
	}))
	expectAdmit(t, "pinned prepare image", pinned(plain, "prepok", func(bt *burninv1alpha1.BurnInTest) {
		bt.Spec.Runner.Prepare = []burninv1alpha1.PrepareStep{{Image: digestImage, CopyFrom: "/usr", MountPath: "/opt/x"}}
	}))
	expectDeny(t, "unpinned imagesByVendor image", "pinned by digest", pinned(plain, "vendor", func(bt *burninv1alpha1.BurnInTest) {
		bt.Spec.Runner.ImagesByVendor = []burninv1alpha1.VendorImage{{Vendor: "nvidia", Image: "registry.invalid/x:v1"}}
	}))

	priviledged := func(bt *burninv1alpha1.BurnInTest) { bt.Spec.Runner.Privileged = true }
	expectDeny(t, "privileged in an ordinary namespace", "privileged-runners=allowed", pinned(plain, "priv", priviledged))
	expectAdmit(t, "privileged in the allow-listed namespace", pinned(priv, "priv", priviledged))
	expectDeny(t, "the allow-list does not waive digest pinning", "pinned by digest",
		customTest(priv, "privtag", priviledged))

	// The same rules apply to a runner INLINED in a profile.
	inline := func(ns, name string, r *burninv1alpha1.RunnerSpec) *burninv1alpha1.BurnInProfile {
		return profile(ns, name, nil,
			burninv1alpha1.ProfileTest{TestRef: "by-ref"},
			burninv1alpha1.ProfileTest{Inline: &burninv1alpha1.BurnInTestSpec{Kind: burninv1alpha1.KindCustom, DurationSeconds: 5, Runner: r}})
	}
	expectAdmit(t, "profile: pinned inline runner", inline(plain, "p-ok", &burninv1alpha1.RunnerSpec{Image: digestImage}))
	expectAdmit(t, "profile: refs only", profile(plain, "p-ref", nil, burninv1alpha1.ProfileTest{TestRef: "x"}))
	expectDeny(t, "profile: unpinned inline runner", "pinned by digest", inline(plain, "p-tag", &burninv1alpha1.RunnerSpec{Image: "registry.invalid/x:v1"}))
	expectDeny(t, "profile: privileged inline runner", "privileged-runners=allowed",
		inline(plain, "p-priv", &burninv1alpha1.RunnerSpec{Image: digestImage, Privileged: true}))
	expectAdmit(t, "profile: privileged inline runner, allow-listed", inline(priv, "p-priv", &burninv1alpha1.RunnerSpec{Image: digestImage, Privileged: true}))

	// Outside the bound namespaces the policies do nothing: that is what keeps
	// the rest of this suite honest about running against the shipped files.
	expectAdmit(t, "an unbound namespace", unpinned(newNamespace(t), "free"))
}

func TestAdmissionPoliciesMapNamespacesToNodePools(t *testing.T) {
	key, val := installAdmissionPolicies(t)
	team := tenantNamespace(t, key, val, map[string]string{poolLabel: "team-a"})
	unmapped := tenantNamespace(t, key, val, nil)
	admins := tenantNamespace(t, key, val, map[string]string{"burnin.glimmer.ai/admin": "true"})

	run := func(ns, name string, tgt burninv1alpha1.TargetSelector) *burninv1alpha1.BurnInRun {
		return runFor(ns, name, "p", nil, func(r *burninv1alpha1.BurnInRun) { r.Spec.Target = tgt })
	}
	sel := func(pool string) burninv1alpha1.TargetSelector {
		return burninv1alpha1.TargetSelector{NodeSelector: map[string]string{poolLabel: pool}}
	}
	waitEnforced(t, run(unmapped, "probe", sel("team-a")))

	expectAdmit(t, "own pool", run(team, "own", sel("team-a")))
	expectAdmit(t, "own pool plus a narrowing label", run(team, "narrow", burninv1alpha1.TargetSelector{
		NodeSelector: map[string]string{poolLabel: "team-a", "glimmer.ai/interconnect": "roce-200g"}}))
	expectDeny(t, "someone else's pool", "must include", run(team, "other", sel("team-b")))
	expectDeny(t, "no selector", "must include", run(team, "none", burninv1alpha1.TargetSelector{}))
	expectDeny(t, "a selector without the pool label", "must include", run(team, "nolabel",
		burninv1alpha1.TargetSelector{NodeSelector: map[string]string{"glimmer.ai/interconnect": "roce-200g"}}))
	expectDeny(t, "node names bypass labels", "nodeNames", run(team, "names", burninv1alpha1.TargetSelector{
		NodeNames: []string{"some-node"}, NodeSelector: map[string]string{poolLabel: "team-a"}}))
	expectDeny(t, "a namespace with no pool", "no burnin.glimmer.ai/node-pool label", run(unmapped, "unmapped", sel("team-a")))

	expectAdmit(t, "admin namespace may name nodes", run(admins, "admin", burninv1alpha1.TargetSelector{NodeNames: []string{"some-node"}}))

	// BurnInSchedule carries the same target and is held to the same rule.
	sched := func(ns, name, pool string) *burninv1alpha1.BurnInSchedule {
		s := &burninv1alpha1.BurnInSchedule{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns}}
		s.Spec.Schedule = "0 3 * * 0"
		s.Spec.ProfileRef = "p"
		s.Spec.Target = sel(pool)
		return s
	}
	expectAdmit(t, "schedule: own pool", sched(team, "s-ok", "team-a"))
	expectDeny(t, "schedule: someone else's pool", "must include", sched(team, "s-bad", "team-b"))
}
