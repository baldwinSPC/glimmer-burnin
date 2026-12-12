package envtest

import (
	"context"
	"testing"

	"k8s.io/apimachinery/pkg/types"

	burninv1alpha1 "github.com/baldwinSPC/glimmer-burnin/api/v1alpha1"
)

// spec.manifestRef against the real schema: the key defaults to the name
// manifest.go and cmd/burnin read when it is empty, and a ref naming no
// ConfigMap is refused at the apiserver rather than at run start.
func TestProfileManifestRefSchema(t *testing.T) {
	ns := newNamespace(t)
	ctx := context.Background()

	p := profile(ns, "with-manifest", nil, burninv1alpha1.ProfileTest{TestRef: "fw"})
	p.Spec.ManifestRef = &burninv1alpha1.ManifestRef{Name: "expected"}
	create(t, p)
	var got burninv1alpha1.BurnInProfile
	if err := admin.Get(ctx, types.NamespacedName{Namespace: ns, Name: "with-manifest"}, &got); err != nil {
		t.Fatalf("get: %v", err)
	}
	if got.Spec.ManifestRef == nil || got.Spec.ManifestRef.Key != burninv1alpha1.ManifestKeyDefault {
		t.Errorf("manifestRef = %+v, want key defaulted to %q", got.Spec.ManifestRef, burninv1alpha1.ManifestKeyDefault)
	}

	bad := profile(ns, "empty-ref", nil, burninv1alpha1.ProfileTest{TestRef: "fw"})
	bad.Spec.ManifestRef = &burninv1alpha1.ManifestRef{Name: ""}
	if err := admin.Create(ctx, bad); err == nil {
		t.Error("a manifestRef with an empty name was accepted")
	}
}
