package envtest

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	burninv1alpha1 "github.com/baldwinSPC/glimmer-burnin/api/v1alpha1"
)

// The shipped limits can be uninstalled and installed again and are enforced
// the second time.
//
// kube-apiserver before 1.38 stops its ConfigMap param informer when a policy
// refresh finds no ConfigMap-param policy bound, and cannot start it again
// (kubernetes/kubernetes#141015). Without config/admission/param-informer-
// anchor.yaml, the reinstalled bindings deny every write with "no params found"
// until the apiserver restarts. "Uninstall" here is what helm does: delete every
// object not annotated helm.sh/resource-policy: keep.
//
// This file sorts before admission_test.go, so the test runs before any other
// admission test has bound a ConfigMap-param policy of its own. The anchor is
// left bound when it ends, as it would be in a cluster: deleting it here would
// stop the informer for every later test in the package.
func TestAdmissionLimitsSurviveUninstallAndReinstall(t *testing.T) {
	ctx := context.Background()
	anchor, err := readManifestObjects(filepath.Join(repoRoot, "config", "admission", "param-informer-anchor.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	for _, o := range anchor {
		if o.GetAnnotations()["helm.sh/resource-policy"] != "keep" {
			t.Fatalf("%s %s is not kept on helm uninstall", o.GetKind(), o.GetName())
		}
		if err := admin.Create(ctx, o); err != nil {
			t.Fatalf("create %s %s: %v", o.GetKind(), o.GetName(), err)
		}
	}

	for round := range 2 {
		if round > 0 {
			// Longer than the apiserver's 1s policy refresh, so one runs with
			// none of the limit bindings present.
			time.Sleep(2500 * time.Millisecond)
		}
		t.Run(fmt.Sprintf("install%d", round), func(t *testing.T) {
			ns := installShippedLimits(t)
			waitLimitDenial(t, customTest(ns, "probe", nil), "allowedRegistries")
		})
	}
}

// installShippedLimits applies config/admission limits.yaml and
// limits-configmap.yaml as shipped, except that the ConfigMap and the bindings'
// paramRef use a name of this install's own and every binding is narrowed to a
// fresh namespace, which it returns. Everything is deleted when t ends.
func installShippedLimits(t *testing.T) string {
	t.Helper()
	ctx := context.Background()
	var objs []*unstructured.Unstructured
	for _, f := range []string{"limits-configmap.yaml", "limits.yaml"} {
		o, err := readManifestObjects(filepath.Join(repoRoot, "config", "admission", f))
		if err != nil {
			t.Fatal(err)
		}
		objs = append(objs, o...)
	}
	label := fmt.Sprintf("u%d", uniq.Add(1))
	cmName := "uninstall-limits-" + label
	for _, o := range objs {
		switch o.GetKind() {
		case "ConfigMap":
			o.SetName(cmName)
			o.SetNamespace("default")
		case "ValidatingAdmissionPolicyBinding":
			for path, v := range map[string]any{
				"spec.paramRef.name":      cmName,
				"spec.paramRef.namespace": "default",
				"spec.matchResources.namespaceSelector": map[string]any{
					"matchLabels": map[string]any{"admission-uninstall-test": label},
				},
			} {
				if err := unstructured.SetNestedField(o.Object, v, strings.Split(path, ".")...); err != nil {
					t.Fatal(err)
				}
			}
		}
		if err := admin.Create(ctx, o); err != nil {
			t.Fatalf("create %s %s: %v", o.GetKind(), o.GetName(), err)
		}
		t.Cleanup(func() { _ = admin.Delete(ctx, o) })
	}
	return tenantNamespace(t, "admission-uninstall-test", label, nil)
}

// waitLimitDenial waits until probe is denied by the limits themselves, whose
// message names want. A "no params found" denial is the frozen informer, not
// enforcement, and is reported as such on timeout.
func waitLimitDenial(t *testing.T, probe *burninv1alpha1.BurnInTest, want string) {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	last := "admitted"
	for time.Now().Before(deadline) {
		d, msg := denied(probe.DeepCopy())
		if d && strings.Contains(msg, want) {
			return
		}
		if d {
			last = msg
		}
		time.Sleep(200 * time.Millisecond)
	}
	if strings.Contains(last, "no params found") {
		t.Fatalf("the reinstalled limits deny with %q although their ConfigMap exists: "+
			"the apiserver's ConfigMap param informer was stopped while no ConfigMap-param "+
			"policy was bound (is the param-informer anchor bound?)", last)
	}
	t.Fatalf("the limits were never enforced; last outcome: %s", last)
}
