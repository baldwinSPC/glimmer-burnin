package v1beta1_test

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"sigs.k8s.io/yaml"
)

// The generated CRDs are what the apiserver converts with, and strategy None is
// only lossless if both versions declare exactly the same fields. The Go
// aliases make that true for the Go types; this checks it reached the
// manifests, which are what actually ships.
//
// The one difference allowed is the root description: it is the kind's doc
// comment, which each version's root type has its own copy of.
func TestBothVersionsServeTheSameSchema(t *testing.T) {
	crds := loadCRDs(t)
	if len(crds) != 10 {
		t.Fatalf("found %d CRDs in %s, want 10", len(crds), crdDir)
	}
	for kind, crd := range crds {
		t.Run(kind, func(t *testing.T) {
			// No conversion stanza means None. Webhook would need a serving
			// certificate, which the chart promises not to require.
			if c := crd.Spec.Conversion; c != nil && c.Strategy != apiextensionsv1.NoneConverter {
				t.Fatalf("conversion strategy is %q; the versioning policy requires None while the schemas are identical", c.Strategy)
			}
			versions := map[string]apiextensionsv1.CustomResourceDefinitionVersion{}
			for _, v := range crd.Spec.Versions {
				versions[v.Name] = v
			}
			if len(versions) != 2 {
				t.Fatalf("serves %d versions, want v1alpha1 and v1beta1", len(versions))
			}
			alpha, okA := versions["v1alpha1"]
			beta, okB := versions["v1beta1"]
			if !okA || !okB {
				t.Fatalf("versions are %v, want v1alpha1 and v1beta1", versions)
			}
			if !alpha.Served || !beta.Served {
				t.Errorf("served: v1alpha1=%v v1beta1=%v; both must be served", alpha.Served, beta.Served)
			}
			// v1alpha1 stays the storage version until the policy's flip, so a
			// cluster can still roll back to a release that knows only v1alpha1.
			if !alpha.Storage || beta.Storage {
				t.Errorf("storage: v1alpha1=%v v1beta1=%v; want v1alpha1 only", alpha.Storage, beta.Storage)
			}
			if alpha.Deprecated || beta.Deprecated {
				t.Errorf("deprecated: v1alpha1=%v v1beta1=%v; neither is deprecated yet", alpha.Deprecated, beta.Deprecated)
			}

			a := alpha.Schema.OpenAPIV3Schema.DeepCopy()
			b := beta.Schema.OpenAPIV3Schema.DeepCopy()
			a.Description, b.Description = "", ""
			if !reflect.DeepEqual(a, b) {
				var paths []string
				diffSchema(a, b, "", &paths)
				t.Errorf("v1alpha1 and v1beta1 schemas differ, so conversion with strategy None would prune data:\n  %v", paths)
			}
			if !reflect.DeepEqual(alpha.Subresources, beta.Subresources) {
				t.Errorf("subresources differ: v1alpha1=%+v v1beta1=%+v", alpha.Subresources, beta.Subresources)
			}
			if !reflect.DeepEqual(alpha.AdditionalPrinterColumns, beta.AdditionalPrinterColumns) {
				t.Errorf("printer columns differ:\n v1alpha1=%+v\n v1beta1=%+v", alpha.AdditionalPrinterColumns, beta.AdditionalPrinterColumns)
			}
		})
	}
}

// diffSchema names the paths at which two schemas differ, so a failure says
// which field to look at rather than dumping two 100 KB schemas.
func diffSchema(a, b *apiextensionsv1.JSONSchemaProps, path string, out *[]string) {
	ac, bc := *a, *b
	ac.Properties, bc.Properties = nil, nil
	ac.Items, bc.Items = nil, nil
	if !reflect.DeepEqual(ac, bc) {
		*out = append(*out, path+" (constraints)")
	}
	for k, ap := range a.Properties {
		bp, ok := b.Properties[k]
		if !ok {
			*out = append(*out, path+"."+k+" (only in v1alpha1)")
			continue
		}
		diffSchema(&ap, &bp, path+"."+k, out)
	}
	for k := range b.Properties {
		if _, ok := a.Properties[k]; !ok {
			*out = append(*out, path+"."+k+" (only in v1beta1)")
		}
	}
	if a.Items != nil && b.Items != nil && a.Items.Schema != nil && b.Items.Schema != nil {
		diffSchema(a.Items.Schema, b.Items.Schema, path+"[]", out)
	}
}

// Serving a second version doubles every CRD, and `kubectl apply` — what the
// README, `make deploy` and the e2e job all use — stores the whole object in
// a last-applied-configuration annotation, which the apiserver caps at 256 KiB
// for all of an object's annotations together. A CRD past that cap cannot be
// client-side applied at all. Fail well before it, so the next version added
// is a decision about headroom rather than a broken install.
func TestEveryCRDFitsAClientSideApply(t *testing.T) {
	const annotationCap = 256 * 1024
	const budget = annotationCap * 3 / 4
	entries, err := os.ReadDir(crdDir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if !strings.HasSuffix(e.Name(), ".yaml") {
			continue
		}
		raw, err := os.ReadFile(filepath.Join(crdDir, e.Name()))
		if err != nil {
			t.Fatal(err)
		}
		js, err := yaml.YAMLToJSON(raw)
		if err != nil {
			t.Fatalf("%s: %v", e.Name(), err)
		}
		var compact bytes.Buffer
		if err := json.Compact(&compact, js); err != nil {
			t.Fatalf("%s: %v", e.Name(), err)
		}
		if n := compact.Len(); n > budget {
			t.Errorf("%s is %d bytes as compact JSON; kubectl's client-side apply fails past %d, and this guard fails at %d",
				e.Name(), n, annotationCap, budget)
		}
	}
}
