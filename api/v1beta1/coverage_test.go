package v1beta1_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"sigs.k8s.io/yaml"
)

// crdDir is the generated CRDs, the same files the e2e job applies.
const crdDir = "../../config/crd"

// loadCRDs reads every generated CRD, keyed by kind.
func loadCRDs(t *testing.T) map[string]*apiextensionsv1.CustomResourceDefinition {
	t.Helper()
	entries, err := os.ReadDir(crdDir)
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]*apiextensionsv1.CustomResourceDefinition{}
	for _, e := range entries {
		if !strings.HasSuffix(e.Name(), ".yaml") {
			continue
		}
		raw, err := os.ReadFile(filepath.Join(crdDir, e.Name()))
		if err != nil {
			t.Fatal(err)
		}
		var crd apiextensionsv1.CustomResourceDefinition
		if err := yaml.UnmarshalStrict(raw, &crd); err != nil {
			t.Fatalf("%s: %v", e.Name(), err)
		}
		out[crd.Spec.Names.Kind] = &crd
	}
	return out
}

func crdSchema(t *testing.T, kind, version string) *apiextensionsv1.JSONSchemaProps {
	t.Helper()
	crd := loadCRDs(t)[kind]
	if crd == nil {
		t.Fatalf("no generated CRD for %s in %s", kind, crdDir)
	}
	for _, v := range crd.Spec.Versions {
		if v.Name == version {
			return v.Schema.OpenAPIV3Schema
		}
	}
	t.Fatalf("CRD for %s does not serve %s", kind, version)
	return nil
}

// observe records every schema path that raw populates.
func observe(t *testing.T, s *apiextensionsv1.JSONSchemaProps, raw []byte, seen map[string]bool) {
	t.Helper()
	var v any
	if err := json.Unmarshal(raw, &v); err != nil {
		t.Fatal(err)
	}
	walkValue(s, v, "", seen)
}

func walkValue(s *apiextensionsv1.JSONSchemaProps, v any, path string, seen map[string]bool) {
	if v == nil {
		return
	}
	seen[path] = true
	switch val := v.(type) {
	case map[string]any:
		for k, child := range val {
			if p, ok := s.Properties[k]; ok {
				walkValue(&p, child, path+"."+k, seen)
			}
		}
	case []any:
		if s.Items != nil && s.Items.Schema != nil {
			for _, child := range val {
				walkValue(s.Items.Schema, child, path+"[]", seen)
			}
		}
	}
}

// schemaPaths lists every path the schema declares. metadata is the
// apiserver's own and is not this API's to cover.
func schemaPaths(s *apiextensionsv1.JSONSchemaProps, path string, out *[]string) {
	if path != "" {
		*out = append(*out, path)
	}
	if path == ".metadata" {
		return
	}
	for k, p := range s.Properties {
		schemaPaths(&p, path+"."+k, out)
	}
	if s.Items != nil && s.Items.Schema != nil {
		schemaPaths(s.Items.Schema, path+"[]", out)
	}
}

func requireCovered(t *testing.T, s *apiextensionsv1.JSONSchemaProps, seen map[string]bool) {
	t.Helper()
	var all, missed []string
	schemaPaths(s, "", &all)
	for _, p := range all {
		if !seen[p] {
			missed = append(missed, p)
		}
	}
	sort.Strings(missed)
	if len(missed) > 0 {
		t.Errorf("%d of %d schema fields were never populated by the fuzzer, so the round trip says nothing about them:\n  %s",
			len(missed), len(all), strings.Join(missed, "\n  "))
	}
}
