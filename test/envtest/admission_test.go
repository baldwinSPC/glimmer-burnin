package envtest

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	authorizationv1 "k8s.io/api/authorization/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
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
	return installManifests(t, nil, "policies.yaml")
}

// installManifests applies shipped files from config/admission, narrowing every
// binding to the returned label. limits, when non-nil, is the data of a
// parameter ConfigMap created from the shipped defaults, and every binding's
// paramRef is pointed at it.
func installManifests(t *testing.T, limits map[string]string, files ...string) (labelKey, labelVal string) {
	t.Helper()
	var objs []*unstructured.Unstructured
	for _, f := range files {
		o, err := readManifestObjects(filepath.Join(repoRoot, "config", "admission", f))
		if err != nil {
			t.Fatal(err)
		}
		objs = append(objs, o...)
	}
	installParamInformerAnchor(t)
	labelKey, labelVal = "admission-test", fmt.Sprintf("t%d", uniq.Add(1))
	cmName := "limits-" + labelVal
	for _, o := range objs {
		if o.GetKind() == "ConfigMap" {
			// The shipped defaults, under a name and namespace of this test's own.
			o.SetName(cmName)
			o.SetNamespace("default")
			data, _, _ := unstructured.NestedStringMap(o.Object, "data")
			for k, v := range limits {
				data[k] = v
			}
			if err := unstructured.SetNestedStringMap(o.Object, data, "data"); err != nil {
				t.Fatal(err)
			}
		}
		if o.GetKind() == "ValidatingAdmissionPolicyBinding" {
			if limits != nil {
				if err := unstructured.SetNestedField(o.Object, cmName, "spec", "paramRef", "name"); err != nil {
					t.Fatal(err)
				}
				if err := unstructured.SetNestedField(o.Object, "default", "spec", "paramRef", "namespace"); err != nil {
					t.Fatal(err)
				}
			}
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
	}
	// No wait here for status.typeChecking: kube-controller-manager writes it,
	// and envtest runs none, so it never appears. A policy that did not compile
	// is caught by waitEnforced instead, which accepts only the policy's own
	// validation message and not the blanket denial a broken policy gives.
	return labelKey, labelVal
}

var paramInformerAnchorOnce sync.Once

// installParamInformerAnchor binds, for the life of the apiserver, a
// ConfigMap-param policy that matches no namespace.
//
// The apiserver starts the ConfigMap informer behind paramKind ConfigMap when
// the first such policy is bound, and stops it once a policy refresh (every
// second) finds none bound. Asking for it again does not restart it: the shared
// informer factory treats it as already started. Its cache is then frozen, so a
// ConfigMap created afterwards is never found and every later binding denies
// with "no params found", whatever it is given. The tests in this file each
// remove their policies, so without the anchor whichever test followed a
// refresh that fell between two of them could never be enforced (#1031).
func installParamInformerAnchor(t *testing.T) {
	t.Helper()
	paramInformerAnchorOnce.Do(func() {
		policy := &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "admissionregistration.k8s.io/v1",
			"kind":       "ValidatingAdmissionPolicy",
			"metadata":   map[string]any{"name": "envtest-configmap-param-anchor"},
			"spec": map[string]any{
				"failurePolicy": "Ignore",
				"paramKind":     map[string]any{"apiVersion": "v1", "kind": "ConfigMap"},
				"matchConstraints": map[string]any{"resourceRules": []any{map[string]any{
					"apiGroups": []any{"burnin.glimmer.ai"}, "apiVersions": []any{"v1alpha1"},
					"operations": []any{"CREATE"}, "resources": []any{"burnintests"},
				}}},
				"validations": []any{map[string]any{"expression": "true"}},
			},
		}}
		binding := &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "admissionregistration.k8s.io/v1",
			"kind":       "ValidatingAdmissionPolicyBinding",
			"metadata":   map[string]any{"name": "envtest-configmap-param-anchor"},
			"spec": map[string]any{
				"policyName":        "envtest-configmap-param-anchor",
				"validationActions": []any{"Deny"},
				"paramRef": map[string]any{
					"selector":                map[string]any{},
					"parameterNotFoundAction": "Allow",
				},
				"matchResources": map[string]any{"namespaceSelector": map[string]any{
					"matchLabels": map[string]any{"admission-test": "anchor-matches-nothing"},
				}},
			},
		}}
		for _, o := range []*unstructured.Unstructured{policy, binding} {
			if err := admin.Create(context.Background(), o); err != nil {
				t.Fatalf("create %s %s: %v", o.GetKind(), o.GetName(), err)
			}
		}
	})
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

// waitEnforced blocks until the apiserver denies probe with wantInMessage, a
// substring of one of the policy's own validation messages.
//
// The apiserver exposes no readiness for a policy binding, so its denial of a
// known-bad object is the condition to wait on. Any denial will not do. Until a
// refresh (every second) picks up the policy and binding, probe is admitted;
// until the param informer has seen the ConfigMap, it is denied with "no params
// found"; a policy that failed to compile denies everything. None of those is
// the policy enforcing its rules, and a test that went on to expect an
// admission would race them.
func waitEnforced(t *testing.T, probe client.Object, wantInMessage string) {
	t.Helper()
	waitDenied(t, probe, wantInMessage)
}

// waitDenied waits until probe is denied with a message containing want.
//
// Enforcement normally takes at most a second or two: one policy refresh plus
// informer delivery. The 30s bound only turns a policy that will never be
// enforced into a failure that says what the apiserver was doing instead.
func waitDenied(t *testing.T, probe client.Object, want string) {
	t.Helper()
	const timeout = 30 * time.Second
	start := time.Now()
	for {
		d, msg := denied(probe)
		if d && strings.Contains(msg, want) {
			return
		}
		if time.Since(start) > timeout {
			last := "admitted: no bound policy applied to it"
			if d {
				last = "denied with: " + msg
			}
			hint := ""
			if d && strings.Contains(msg, "no params found") && !strings.Contains(want, "no params found") {
				hint = "\nthe binding's param informer never saw its ConfigMap; see installParamInformerAnchor"
			}
			t.Fatalf("the admission policies were not enforced within %v.\nwant a denial of probe %s/%s containing %q\nlast outcome: %s%s",
				timeout, probe.GetNamespace(), probe.GetName(), want, last, hint)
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
	waitEnforced(t, unpinned(plain, "probe"), "pinned by digest")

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
	waitEnforced(t, run(unmapped, "probe", sel("team-a")), "no burnin.glimmer.ai/node-pool label")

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

func TestAdmissionLimitsCapDurationAndAllowListRegistriesHostPathsAndCapabilities(t *testing.T) {
	key, val := installManifests(t, map[string]string{
		"allowedRegistries":   "registry.invalid/ok/",
		"hostPathPrefixes":    "/dev/infiniband,/dev/kmsg",
		"maxDurationSeconds":  "3600",
		"allowedCapabilities": "",
	}, "limits-configmap.yaml", "limits.yaml")
	ns := tenantNamespace(t, key, val, nil)

	good := func(name string, mutate func(*burninv1alpha1.BurnInTest)) *burninv1alpha1.BurnInTest {
		return customTest(ns, name, func(bt *burninv1alpha1.BurnInTest) {
			bt.Spec.Runner.Image = "registry.invalid/ok/runner:v1"
			bt.Spec.DurationSeconds = 600
			if mutate != nil {
				mutate(bt)
			}
		})
	}
	waitEnforced(t, customTest(ns, "probe", nil), "allowedRegistries") // registry.invalid/never-pulled is not under /ok/

	expectAdmit(t, "within every limit", good("ok", nil))
	expectAdmit(t, "no image", good("noimg", func(bt *burninv1alpha1.BurnInTest) { bt.Spec.Runner.Image = "" }))

	// Registries.
	expectDeny(t, "registry outside the list", "allowedRegistries", good("reg", func(bt *burninv1alpha1.BurnInTest) {
		bt.Spec.Runner.Image = "evil.invalid/ok/runner:v1"
	}))
	expectDeny(t, "prepare image outside the list", "allowedRegistries", good("regprep", func(bt *burninv1alpha1.BurnInTest) {
		bt.Spec.Runner.Prepare = []burninv1alpha1.PrepareStep{{Image: "evil.invalid/x:1", CopyFrom: "/usr", MountPath: "/opt/x"}}
	}))
	expectDeny(t, "imagesByVendor outside the list", "allowedRegistries", good("regvendor", func(bt *burninv1alpha1.BurnInTest) {
		bt.Spec.Runner.ImagesByVendor = []burninv1alpha1.VendorImage{{Vendor: "amd", Image: "evil.invalid/x:1"}}
	}))

	// Host paths: equal to a prefix, or under it; never by string prefix alone.
	mount := func(path string) func(*burninv1alpha1.BurnInTest) {
		return func(bt *burninv1alpha1.BurnInTest) {
			bt.Spec.Runner.HostPaths = []burninv1alpha1.HostPathMount{{Path: path, MountPath: "/m"}}
		}
	}
	expectAdmit(t, "hostPath equal to a prefix", good("hp1", mount("/dev/kmsg")))
	expectAdmit(t, "hostPath under a prefix", good("hp2", mount("/dev/infiniband/uverbs0")))
	// /sys/class/net passes the CRD (no forbidden host directory) but is outside
	// every prefix, so the refusal is the policy's.
	expectDeny(t, "hostPath outside", "hostPathPrefixes", good("hp3", mount("/sys/class/net")))
	expectDeny(t, "sibling sharing a string prefix", "hostPathPrefixes", good("hp4", mount("/dev/kmsg-evil")))
	// The CRD refuses a ".." element before the policy is consulted.
	expectDeny(t, "traversal out of a prefix", "hostPaths[0].path", good("hp5", mount("/dev/infiniband/../../etc")))

	// Capabilities: "allowedCapabilities" is empty here, so SYSLOG is not allowed.
	// runAsUser 0, because the CRD refuses a capability for a non-root uid.
	expectDeny(t, "capability not listed", "allowedCapabilities", good("cap", func(bt *burninv1alpha1.BurnInTest) {
		bt.Spec.Runner.RunAsUser = int64p(0)
		bt.Spec.Runner.Capabilities = []burninv1alpha1.Capability{burninv1alpha1.CapabilitySYSLOG}
	}))

	// Duration: durationSeconds x repeatCount.
	expectAdmit(t, "6 x 600s", good("d1", func(bt *burninv1alpha1.BurnInTest) { bt.Spec.RepeatCount = int32p(6) }))
	expectDeny(t, "7 x 600s", "maxDurationSeconds", good("d2", func(bt *burninv1alpha1.BurnInTest) { bt.Spec.RepeatCount = int32p(7) }))
	expectDeny(t, "one long run", "maxDurationSeconds", good("d3", func(bt *burninv1alpha1.BurnInTest) { bt.Spec.DurationSeconds = 3601 }))

	// The same limits hold for a runner inlined in a profile, including what a
	// variant overrides.
	inline := func(name string, spec burninv1alpha1.BurnInTestSpec, variants ...burninv1alpha1.TestVariant) *burninv1alpha1.BurnInProfile {
		spec.Kind = burninv1alpha1.KindCustom
		return profile(ns, name, nil, burninv1alpha1.ProfileTest{Inline: &spec, Variants: variants})
	}
	okRunner := func() *burninv1alpha1.RunnerSpec {
		return &burninv1alpha1.RunnerSpec{Image: "registry.invalid/ok/r:v1"}
	}
	expectAdmit(t, "profile within limits", inline("p-ok", burninv1alpha1.BurnInTestSpec{DurationSeconds: 600, Runner: okRunner()}))
	expectDeny(t, "profile registry", "allowedRegistries", inline("p-reg",
		burninv1alpha1.BurnInTestSpec{Runner: &burninv1alpha1.RunnerSpec{Image: "evil.invalid/x:1"}}))
	expectDeny(t, "profile hostPath", "hostPathPrefixes", inline("p-hp", burninv1alpha1.BurnInTestSpec{Runner: &burninv1alpha1.RunnerSpec{
		HostPaths: []burninv1alpha1.HostPathMount{{Path: "/sys/class/net", MountPath: "/m"}}}}))
	expectDeny(t, "profile capability", "allowedCapabilities", inline("p-cap", burninv1alpha1.BurnInTestSpec{Runner: &burninv1alpha1.RunnerSpec{
		RunAsUser: int64p(0), Capabilities: []burninv1alpha1.Capability{burninv1alpha1.CapabilitySYSLOG}}}))
	expectDeny(t, "profile duration", "maxDurationSeconds", inline("p-dur", burninv1alpha1.BurnInTestSpec{DurationSeconds: 4000, Runner: okRunner()}))
	expectDeny(t, "a variant raises the duration past the cap", "maxDurationSeconds", inline("p-var",
		burninv1alpha1.BurnInTestSpec{DurationSeconds: 600, Runner: okRunner()},
		burninv1alpha1.TestVariant{Name: "long", DurationSeconds: int32p(7200)}))
	expectDeny(t, "a variant's repeatCount multiplies the base duration", "maxDurationSeconds", inline("p-rep",
		burninv1alpha1.BurnInTestSpec{DurationSeconds: 600, Runner: okRunner()},
		burninv1alpha1.TestVariant{Name: "many", RepeatCount: int32p(7)}))
}

// With the ConfigMap gone the limit policies must refuse, not wave everything
// through: an absent limit is not an unlimited one.
func TestAdmissionLimitsFailClosedWithoutTheConfigMap(t *testing.T) {
	key, val := installManifests(t, nil, "limits.yaml") // no ConfigMap at all
	ns := tenantNamespace(t, key, val, nil)
	// Here the missing-params denial IS the behaviour under test.
	waitDenied(t, customTest(ns, "probe", nil), "no params found")
	expectDeny(t, "no parameter ConfigMap", "", customTest(ns, "x", func(bt *burninv1alpha1.BurnInTest) {
		bt.Spec.Runner.Image = "ghcr.io/baldwinspc/x:v1"
	}))
}

// The shipped defaults admit what the project's own samples need.
func TestAdmissionLimitDefaultsAdmitTheProjectsOwnRunners(t *testing.T) {
	key, val := installManifests(t, map[string]string{}, "limits-configmap.yaml", "limits.yaml")
	ns := tenantNamespace(t, key, val, nil)
	waitEnforced(t, customTest(ns, "probe", nil), "allowedRegistries") // registry.invalid is not allowed by default
	expectAdmit(t, "default registry, kmsg, SYSLOG, a day", customTest(ns, "ok", func(bt *burninv1alpha1.BurnInTest) {
		bt.Spec.Runner.Image = "ghcr.io/baldwinspc/glimmer-burnin-host-health:v1"
		bt.Spec.Runner.HostPaths = []burninv1alpha1.HostPathMount{{Path: "/dev/kmsg", MountPath: "/dev/kmsg"}}
		bt.Spec.Runner.RunAsUser = int64p(0) // host-health's kmsg recipe runs as root
		bt.Spec.Runner.Capabilities = []burninv1alpha1.Capability{burninv1alpha1.CapabilitySYSLOG}
		bt.Spec.DurationSeconds = 86400
	}))
}

// Removing every test's own limit policies and installing them again, after a
// policy refresh has run in between, still leaves them enforceable: the
// ConfigMap param informer outlives the gap (installParamInformerAnchor).
func TestAdmissionLimitsEnforcedAgainAfterAllWereRemoved(t *testing.T) {
	for round := range 2 {
		if round > 0 {
			// Longer than the apiserver's 1s policy refresh, so one runs with
			// none of this test's policies bound.
			time.Sleep(2500 * time.Millisecond)
		}
		t.Run(fmt.Sprintf("round%d", round), func(t *testing.T) {
			key, val := installManifests(t, map[string]string{}, "limits-configmap.yaml", "limits.yaml")
			ns := tenantNamespace(t, key, val, nil)
			waitEnforced(t, customTest(ns, "probe", nil), "allowedRegistries")
		})
	}
}

// The aggregated roles grant what docs/tenancy.md says and no more. envtest runs
// no controller-manager, so the aggregation itself is not exercised; the roles
// are bound directly and checked with SubjectAccessReviews.
func TestAggregatedRolesGrantTenantsNoWriteAccessToEvidence(t *testing.T) {
	objs, err := readManifestObjects(filepath.Join(repoRoot, "config", "rbac", "aggregate.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	for _, o := range objs {
		if err := admin.Create(context.Background(), o); err != nil {
			t.Fatalf("create %s %s: %v", o.GetKind(), o.GetName(), err)
		}
		o := o
		t.Cleanup(func() { _ = admin.Delete(context.Background(), o) })
	}
	ns := newNamespace(t)
	for _, role := range []string{"burnin-view", "burnin-edit", "burnin-admin"} {
		create(t, &rbacv1.RoleBinding{
			ObjectMeta: metav1.ObjectMeta{Name: role, Namespace: ns},
			Subjects:   []rbacv1.Subject{{Kind: "User", APIGroup: rbacv1.GroupName, Name: "u-" + role}},
			RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: role},
		})
	}
	allowed := func(user, verb, resource string) bool {
		t.Helper()
		sar := &authorizationv1.SubjectAccessReview{Spec: authorizationv1.SubjectAccessReviewSpec{
			User: user,
			ResourceAttributes: &authorizationv1.ResourceAttributes{
				Namespace: ns, Verb: verb, Group: "burnin.glimmer.ai", Resource: resource},
		}}
		if err := admin.Create(context.Background(), sar); err != nil {
			t.Fatal(err)
		}
		return sar.Status.Allowed
	}
	// The authorizer's RBAC cache fills asynchronously: wait for one grant per
	// user before trusting any denial.
	for user, probe := range map[string][2]string{
		"u-burnin-view":  {"list", "burninruns"},
		"u-burnin-edit":  {"create", "burninruns"},
		"u-burnin-admin": {"delete", "nodefingerprints"},
	} {
		deadline := time.Now().Add(20 * time.Second)
		for !allowed(user, probe[0], probe[1]) {
			if time.Now().After(deadline) {
				t.Fatalf("%s never gained %s %s", user, probe[0], probe[1])
			}
			time.Sleep(100 * time.Millisecond)
		}
	}
	for _, c := range []struct {
		user, verb, resource string
		want                 bool
	}{
		{"u-burnin-view", "get", "nodefingerprints", true},
		{"u-burnin-view", "watch", "burninschedules", true},
		{"u-burnin-view", "create", "burninruns", false},
		{"u-burnin-edit", "update", "burnintests", true},
		{"u-burnin-edit", "delete", "burninprofiles", true},
		{"u-burnin-edit", "create", "nodefingerprints", false},
		{"u-burnin-edit", "update", "nodefingerprints", false},
		{"u-burnin-edit", "update", "burninruns/status", false},
		{"u-burnin-admin", "create", "nodefingerprints", false},
		{"u-burnin-admin", "update", "burninruns/status", false},
	} {
		if got := allowed(c.user, c.verb, c.resource); got != c.want {
			t.Errorf("%s %s %s: allowed=%v, want %v", c.user, c.verb, c.resource, got, c.want)
		}
	}
}
