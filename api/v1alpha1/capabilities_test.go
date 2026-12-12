// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package v1alpha1_test

import (
	"os"
	"path/filepath"
	"slices"
	"testing"

	"k8s.io/apimachinery/pkg/util/yaml"

	burninv1alpha1 "github.com/baldwinSPC/glimmer-burnin/api/v1alpha1"
)

// SupportedCapabilities is what `burnin run` enforces; the CRD's enum is what
// the apiserver enforces. #302 decided they are both exactly [SYSLOG], and the
// two must not drift: a value admitted by one dispatcher and refused by the
// other is a profile whose grant depends on where it runs. Every CRD that
// embeds a RunnerSpec is checked, so an inline profile test cannot carry a
// wider enum than a BurnInTest.
func TestSupportedCapabilitiesMatchTheCRDEnum(t *testing.T) {
	want := make([]string, 0, len(burninv1alpha1.SupportedCapabilities))
	for _, c := range burninv1alpha1.SupportedCapabilities {
		want = append(want, string(c))
	}
	if !slices.Equal(want, []string{"SYSLOG"}) {
		t.Errorf("SupportedCapabilities = %v; #302 decided SYSLOG and nothing else — widening it "+
			"is a design decision for its own issue, not an edit here", want)
	}

	for _, crd := range []string{"burnin.glimmer.ai_burnintests.yaml", "burnin.glimmer.ai_burninprofiles.yaml"} {
		t.Run(crd, func(t *testing.T) {
			f, err := os.Open(filepath.Join("..", "..", "config", "crd", crd))
			if err != nil {
				t.Fatal(err)
			}
			defer f.Close()
			var doc map[string]any
			if err := yaml.NewYAMLOrJSONDecoder(f, 4096).Decode(&doc); err != nil {
				t.Fatal(err)
			}
			var found int
			walk(doc, func(node map[string]any) {
				props, _ := node["properties"].(map[string]any)
				caps, _ := props["capabilities"].(map[string]any)
				items, _ := caps["items"].(map[string]any)
				enum, ok := items["enum"].([]any)
				if !ok {
					return
				}
				found++
				got := make([]string, 0, len(enum))
				for _, v := range enum {
					s, _ := v.(string)
					got = append(got, s)
				}
				if !slices.Equal(got, want) {
					t.Errorf("CRD capabilities enum = %v, SupportedCapabilities = %v", got, want)
				}
				if caps["maxItems"] != int64(1) && caps["maxItems"] != float64(1) {
					t.Errorf("capabilities maxItems = %v, want 1", caps["maxItems"])
				}
			})
			if found == 0 {
				t.Fatal("no runner capabilities enum in the CRD — the schema no longer refuses an " +
					"unsupported capability at apply time")
			}
		})
	}
}

func walk(v any, visit func(map[string]any)) {
	switch n := v.(type) {
	case map[string]any:
		visit(n)
		for _, c := range n {
			walk(c, visit)
		}
	case []any:
		for _, c := range n {
			walk(c, visit)
		}
	}
}
