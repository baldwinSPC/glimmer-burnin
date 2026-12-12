package controller

import (
	"testing"

	burninv1alpha1 "github.com/baldwinSPC/glimmer-burnin/api/v1alpha1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// FuzzLoadPlan feeds arbitrary annotation text through decompressPlan and
// loadPlan. The annotation is read back from the apiserver on every reconcile,
// so a malformed or hostile one must produce an error, never a panic, and never
// an expansion past maxDecompressedPlanBytes.
//
// Run it with: go test ./internal/controller -run '^$' -fuzz '^FuzzLoadPlan$' -fuzztime 60s
func FuzzLoadPlan(f *testing.F) {
	packed, err := compressPlan([]byte(`{"version":1,"tests":[]}`))
	if err != nil {
		f.Fatal(err)
	}
	f.Add(packed)
	f.Add(`{"version":1}`)
	f.Add(`{"version":2}`)
	f.Add("")
	f.Add("H4sIAAAAAAAA")
	f.Add("not base64 !!")
	f.Add("  \n{")

	f.Fuzz(func(t *testing.T, annotation string) {
		if out, err := decompressPlan(annotation); err == nil && len(out) > maxDecompressedPlanBytes {
			t.Fatalf("decompressPlan expanded to %d bytes, over the %d cap", len(out), maxDecompressedPlanBytes)
		}
		run := &burninv1alpha1.BurnInRun{ObjectMeta: metav1.ObjectMeta{
			Annotations: map[string]string{planAnnotation(): annotation},
		}}
		p, present, err := loadPlan(run)
		if !present {
			t.Fatalf("loadPlan reported the annotation absent")
		}
		if err == nil && (p == nil || p.Version != 1) {
			t.Fatalf("loadPlan accepted a plan it should have refused: %+v", p)
		}
	})
}
