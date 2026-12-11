package envtest

import (
	"context"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	crenvtest "sigs.k8s.io/controller-runtime/pkg/envtest"

	burninv1alpha1 "github.com/baldwinSPC/glimmer-burnin/api/v1alpha1"
	burninv1beta1 "github.com/baldwinSPC/glimmer-burnin/api/v1beta1"
)

// releasedCRDs are the CRDs of the LAST RELEASE, copied verbatim from its tag
// (`git show v0.10.4:config/crd/<file>`). They are a fixture, not generated:
// the point is that they are what is installed on clusters today. When a
// release ships, replace this directory with that release's config/crd, as
// docs/api-versioning.md's release checklist says.
const releasedCRDs = "testdata/crds-v0.10.4"

// TestCRDUpgradeFromTheLastRelease is the upgrade a cluster actually performs:
// the released CRDs are installed and in use, the new CRDs are applied over
// them, and everything that existed must still be readable and writable — in
// BOTH served versions — and a run created before the upgrade must still be
// carried to a verdict by the new controller.
//
// It runs its own control plane, because the rest of this package shares one
// that already has the new CRDs.
func TestCRDUpgradeFromTheLastRelease(t *testing.T) {
	ctx := context.Background()

	upScheme := runtime.NewScheme()
	must(clientgoscheme.AddToScheme(upScheme))
	must(burninv1alpha1.AddToScheme(upScheme))
	must(burninv1beta1.AddToScheme(upScheme))
	must(apiextensionsv1.AddToScheme(upScheme))

	env := &crenvtest.Environment{
		CRDDirectoryPaths:     []string{releasedCRDs},
		ErrorIfCRDPathMissing: true,
	}
	upCfg, err := env.Start()
	if err != nil {
		t.Fatalf("start a control plane with the released CRDs: %v", err)
	}
	t.Cleanup(func() { _ = env.Stop() })
	c, err := client.New(upCfg, client.Options{Scheme: upScheme})
	if err != nil {
		t.Fatal(err)
	}

	// ── Before: the released CRDs, and objects a cluster running them has ──

	const ns = "upgrade"
	check(t, c.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}}))
	node := "upgrade-node"
	check(t, c.Create(ctx, &corev1.Node{ObjectMeta: metav1.ObjectMeta{
		Name: node, Labels: map[string]string{corev1.LabelHostname: node},
	}}))

	before := []client.Object{
		customTest(ns, "smoke", nil),
		profile(ns, "acceptance", nil, burninv1alpha1.ProfileTest{TestRef: "smoke"}),
		&burninv1alpha1.BurnInSink{
			ObjectMeta: metav1.ObjectMeta{Name: "cm", Namespace: ns},
			Spec: burninv1alpha1.BurnInSinkSpec{
				Type:      burninv1alpha1.SinkConfigMap,
				ConfigMap: &burninv1alpha1.ConfigMapSink{Name: "verdicts"},
			},
		},
		// Valid under the released CRDs, which had no CEL, and INVALID under
		// the new ones: a webhook URL with no scheme. Validation ratcheting is
		// what lets it be edited after the upgrade without being fixed first.
		&burninv1alpha1.BurnInSink{
			ObjectMeta: metav1.ObjectMeta{Name: "legacy", Namespace: ns},
			Spec: burninv1alpha1.BurnInSinkSpec{
				Type:    burninv1alpha1.SinkWebhook,
				Webhook: &burninv1alpha1.WebhookSink{URL: "verdicts.example.invalid/hook"},
			},
		},
		&burninv1alpha1.BurnInSchedule{
			ObjectMeta: metav1.ObjectMeta{Name: "nightly", Namespace: ns},
			Spec: burninv1alpha1.BurnInScheduleSpec{
				Schedule:   "0 2 * * *",
				ProfileRef: "acceptance",
				Target:     burninv1alpha1.TargetSelector{NodeNames: []string{node}},
			},
		},
		&burninv1alpha1.NodeFingerprint{
			ObjectMeta: metav1.ObjectMeta{Name: node, Namespace: ns},
			Spec:       burninv1alpha1.NodeFingerprintSpec{NodeName: node},
		},
		// Never reconciled before the upgrade: the operator was down for it.
		runFor(ns, "pending", "acceptance", []string{node}, nil),
		// Finished under the old operator.
		runFor(ns, "finished", "acceptance", []string{node}, nil),
	}
	for _, obj := range before {
		if err := c.Create(ctx, obj); err != nil {
			t.Fatalf("create %T %s under the released CRDs: %v", obj, obj.GetName(), err)
		}
	}
	finished := &burninv1alpha1.BurnInRun{}
	check(t, c.Get(ctx, types.NamespacedName{Namespace: ns, Name: "finished"}, finished))
	started := metav1.NewTime(time.Now().Add(-time.Hour).Truncate(time.Second))
	ended := metav1.NewTime(time.Now().Truncate(time.Second))
	finished.Status = burninv1alpha1.BurnInRunStatus{
		Phase:      burninv1alpha1.RunPassed,
		StartedAt:  &started,
		FinishedAt: &ended,
		Passed:     1,
		Results: []burninv1alpha1.TestResult{{
			Name: "smoke", Kind: burninv1alpha1.KindCustom, Scope: burninv1alpha1.ScopeNode,
			Nodes: []string{node}, Phase: burninv1alpha1.RunPassed,
			Metrics: map[string]string{"miscompares": "0"},
		}},
	}
	if err := c.Status().Update(ctx, finished); err != nil {
		t.Fatalf("write the old operator's status under the released CRDs: %v", err)
	}

	// ── The upgrade: apply the new CRDs over the released ones ──

	if _, err := crenvtest.InstallCRDs(upCfg, crenvtest.CRDInstallOptions{
		Paths:              []string{filepath.Join(repoRoot, "config", "crd")},
		ErrorIfPathMissing: true,
	}); err != nil {
		t.Fatalf("apply the new CRDs over the released ones: %v", err)
	}

	// v1alpha1 is still the storage version, so nothing stored has to be
	// migrated and a rollback to the released CRDs stays possible.
	var crds apiextensionsv1.CustomResourceDefinitionList
	check(t, c.List(ctx, &crds))
	for _, crd := range crds.Items {
		if crd.Spec.Group != burninv1alpha1.GroupVersion.Group {
			continue
		}
		if got := crd.Status.StoredVersions; !reflect.DeepEqual(got, []string{"v1alpha1"}) {
			t.Errorf("%s: storedVersions = %v after the upgrade, want [v1alpha1]", crd.Name, got)
		}
	}

	// ── After: every object reads the same through both versions ──

	type versions struct {
		alpha, beta client.Object
		// same compares the two reads' metadata, spec and status.
		same func() bool
	}
	pairs := map[string]versions{}
	add := func(name string, a, b client.Object, same func() bool) {
		pairs[name] = versions{a, b, same}
	}
	{
		a, b := &burninv1alpha1.BurnInTest{}, &burninv1beta1.BurnInTest{}
		add("BurnInTest/smoke", a, b, func() bool {
			return reflect.DeepEqual(a.ObjectMeta, b.ObjectMeta) && reflect.DeepEqual(a.Spec, b.Spec) && reflect.DeepEqual(a.Status, b.Status)
		})
	}
	{
		a, b := &burninv1alpha1.BurnInProfile{}, &burninv1beta1.BurnInProfile{}
		add("BurnInProfile/acceptance", a, b, func() bool {
			return reflect.DeepEqual(a.ObjectMeta, b.ObjectMeta) && reflect.DeepEqual(a.Spec, b.Spec) && reflect.DeepEqual(a.Status, b.Status)
		})
	}
	for _, name := range []string{"cm", "legacy"} {
		a, b := &burninv1alpha1.BurnInSink{}, &burninv1beta1.BurnInSink{}
		add("BurnInSink/"+name, a, b, func() bool {
			return reflect.DeepEqual(a.ObjectMeta, b.ObjectMeta) && reflect.DeepEqual(a.Spec, b.Spec) && reflect.DeepEqual(a.Status, b.Status)
		})
	}
	{
		a, b := &burninv1alpha1.BurnInSchedule{}, &burninv1beta1.BurnInSchedule{}
		add("BurnInSchedule/nightly", a, b, func() bool {
			return reflect.DeepEqual(a.ObjectMeta, b.ObjectMeta) && reflect.DeepEqual(a.Spec, b.Spec) && reflect.DeepEqual(a.Status, b.Status)
		})
	}
	{
		a, b := &burninv1alpha1.NodeFingerprint{}, &burninv1beta1.NodeFingerprint{}
		add("NodeFingerprint/"+node, a, b, func() bool {
			return reflect.DeepEqual(a.ObjectMeta, b.ObjectMeta) && reflect.DeepEqual(a.Spec, b.Spec) && reflect.DeepEqual(a.Status, b.Status)
		})
	}
	for _, name := range []string{"pending", "finished"} {
		a, b := &burninv1alpha1.BurnInRun{}, &burninv1beta1.BurnInRun{}
		add("BurnInRun/"+name, a, b, func() bool {
			return reflect.DeepEqual(a.ObjectMeta, b.ObjectMeta) && reflect.DeepEqual(a.Spec, b.Spec) && reflect.DeepEqual(a.Status, b.Status)
		})
	}

	readBoth := func(t *testing.T, label string) {
		t.Helper()
		for key, p := range pairs {
			_, name := splitKey(key)
			nn := types.NamespacedName{Namespace: ns, Name: name}
			if err := c.Get(ctx, nn, p.alpha); err != nil {
				t.Fatalf("%s: read %s as v1alpha1: %v", label, key, err)
			}
			if err := c.Get(ctx, nn, p.beta); err != nil {
				t.Fatalf("%s: read %s as v1beta1: %v", label, key, err)
			}
			// Both reads are of one stored object; a difference is a field
			// one version's schema pruned.
			if p.alpha.GetResourceVersion() == p.beta.GetResourceVersion() && !p.same() {
				t.Errorf("%s: %s reads differently as v1alpha1 and v1beta1:\n alpha: %+v\n beta:  %+v", label, key, p.alpha, p.beta)
			}
		}
	}
	readBoth(t, "after the upgrade")

	// What the old operator wrote must have survived the upgrade intact.
	got := &burninv1alpha1.BurnInRun{}
	check(t, c.Get(ctx, types.NamespacedName{Namespace: ns, Name: "finished"}, got))
	if got.Status.Phase != burninv1alpha1.RunPassed || len(got.Status.Results) != 1 ||
		got.Status.Results[0].Metrics["miscompares"] != "0" || got.Status.StartedAt == nil {
		t.Errorf("the released operator's status did not survive the upgrade: %+v", got.Status)
	}

	// ── Writes through v1beta1, read back through v1alpha1 ──

	// A metadata edit through v1beta1 to every pre-upgrade object. For the
	// finished run this crosses the immutability transition rules (it has a
	// startedAt); for the legacy sink, a URL the new schema refuses, which
	// ratcheting must let through because the URL is unchanged.
	for key, p := range pairs {
		_, name := splitKey(key)
		nn := types.NamespacedName{Namespace: ns, Name: name}
		check(t, c.Get(ctx, nn, p.beta))
		labels := p.beta.GetLabels()
		if labels == nil {
			labels = map[string]string{}
		}
		labels["upgraded"] = "v1beta1"
		p.beta.SetLabels(labels)
		if err := c.Update(ctx, p.beta); err != nil {
			t.Errorf("update %s through v1beta1 after the upgrade: %v", key, err)
		}
	}
	readBoth(t, "after v1beta1 writes")
	for key, p := range pairs {
		if p.alpha.GetLabels()["upgraded"] != "v1beta1" {
			t.Errorf("%s: a label written through v1beta1 is not visible through v1alpha1", key)
		}
	}

	// A spec edit through v1beta1, and a new object created through it.
	betaTest := &burninv1beta1.BurnInTest{}
	check(t, c.Get(ctx, types.NamespacedName{Namespace: ns, Name: "smoke"}, betaTest))
	betaTest.Spec.DurationSeconds = 7
	if err := c.Update(ctx, betaTest); err != nil {
		t.Fatalf("spec update through v1beta1: %v", err)
	}
	fresh := &burninv1beta1.BurnInTest{
		ObjectMeta: metav1.ObjectMeta{Name: "created-as-beta", Namespace: ns},
		Spec:       customTest(ns, "x", nil).Spec,
	}
	if err := c.Create(ctx, fresh); err != nil {
		t.Fatalf("create through v1beta1: %v", err)
	}
	for name, want := range map[string]int32{"smoke": 7, "created-as-beta": 5} {
		var a burninv1alpha1.BurnInTest
		check(t, c.Get(ctx, types.NamespacedName{Namespace: ns, Name: name}, &a))
		if a.Spec.DurationSeconds != want {
			t.Errorf("%s: durationSeconds through v1alpha1 = %d, want %d", name, a.Spec.DurationSeconds, want)
		}
		if a.Spec.Scope != burninv1alpha1.ScopeNode {
			t.Errorf("%s: the new CRD's defaults were not applied (scope %q)", name, a.Spec.Scope)
		}
	}

	// The released schema had no CEL; the new one must enforce it on new
	// objects through either version.
	bad := &burninv1beta1.BurnInSink{
		ObjectMeta: metav1.ObjectMeta{Name: "bad", Namespace: ns},
		Spec: burninv1beta1.BurnInSinkSpec{
			Type:    burninv1beta1.SinkWebhook,
			Webhook: &burninv1beta1.WebhookSink{URL: "no-scheme/hook"},
		},
	}
	if err := c.Create(ctx, bad); err == nil {
		t.Error("a new v1beta1 sink with an unusable webhook URL was accepted; the new CRD's validation is not in force")
	}

	// ── Reconcile: the new controller carries a pre-upgrade run to a verdict ──

	d := newDriver(t, ns)
	d.kube = c
	d.script("smoke", script{stdout: "miscompares=0\n"})
	d.reconcilerOver(c)
	run := d.run("pending", 40)
	if run.Status.Phase != burninv1alpha1.RunPassed {
		t.Fatalf("the run created before the upgrade ended %q, want Passed: %s", run.Status.Phase, summarise(run))
	}
	var records burninv1alpha1.BurnInResultList
	check(t, c.List(ctx, &records, client.InNamespace(ns)))
	if len(records.Items) == 0 {
		t.Error("the run created before the upgrade settled with no BurnInResult record")
	}

	// The verdict, read through v1beta1, is the same verdict.
	var betaRun burninv1beta1.BurnInRun
	check(t, c.Get(ctx, types.NamespacedName{Namespace: ns, Name: "pending"}, &betaRun))
	if betaRun.Status.Phase != burninv1beta1.RunPassed || !reflect.DeepEqual(betaRun.Status, run.Status) {
		t.Errorf("the verdict reads differently through v1beta1:\n alpha: %+v\n beta:  %+v", run.Status, betaRun.Status)
	}
}

func check(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

// splitKey splits "Kind/name".
func splitKey(key string) (kind, name string) {
	for i := 0; i < len(key); i++ {
		if key[i] == '/' {
			return key[:i], key[i+1:]
		}
	}
	return key, ""
}
