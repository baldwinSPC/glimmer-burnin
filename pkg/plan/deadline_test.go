// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package plan

import (
	"os"
	"strings"
	"testing"

	"sigs.k8s.io/yaml"

	api "github.com/baldwinSPC/glimmer-burnin/api/v1alpha1"
)

func grace(v int32) *int32 { return &v }

// Unset is exactly the grace every test had before the field existed.
func TestDeadlineGraceDefaultsToTheFixedGrace(t *testing.T) {
	if got := DeadlineGraceSeconds(&api.BurnInTestSpec{}); got != 120 {
		t.Errorf("unset deadlineGraceSeconds = %d, want 120", got)
	}
	if got := DeadlineGraceSeconds(nil); got != DefaultDeadlineGraceSeconds {
		t.Errorf("nil spec = %d, want the default", got)
	}
}

func TestDeadlineGraceOverride(t *testing.T) {
	for _, v := range []int32{0, 60, 300, MaxDeadlineGraceSeconds} {
		if got := DeadlineGraceSeconds(&api.BurnInTestSpec{DeadlineGraceSeconds: grace(v)}); got != v {
			t.Errorf("deadlineGraceSeconds %d resolved to %d", v, got)
		}
	}
}

// Neither dispatcher may assume admission ran, so a value the CRD would refuse
// never sizes a deadline: negative falls back to the default, and too large is
// held at the ceiling.
func TestDeadlineGraceOutOfRangeIsClamped(t *testing.T) {
	if got := DeadlineGraceSeconds(&api.BurnInTestSpec{DeadlineGraceSeconds: grace(-5)}); got != DefaultDeadlineGraceSeconds {
		t.Errorf("negative grace resolved to %d, want the default", got)
	}
	if got := DeadlineGraceSeconds(&api.BurnInTestSpec{DeadlineGraceSeconds: grace(1 << 30)}); got != MaxDeadlineGraceSeconds {
		t.Errorf("huge grace resolved to %d, want the ceiling", got)
	}
}

func TestValidateDeadlineGrace(t *testing.T) {
	for _, v := range []int32{0, 120, MaxDeadlineGraceSeconds} {
		if err := ValidateDeadlineGrace("t", &api.BurnInTestSpec{DeadlineGraceSeconds: grace(v)}); err != nil {
			t.Errorf("deadlineGraceSeconds %d refused: %v", v, err)
		}
	}
	if err := ValidateDeadlineGrace("t", &api.BurnInTestSpec{}); err != nil {
		t.Errorf("unset refused: %v", err)
	}
	for _, v := range []int32{-1, MaxDeadlineGraceSeconds + 1} {
		err := ValidateDeadlineGrace("t", &api.BurnInTestSpec{DeadlineGraceSeconds: grace(v)})
		if err == nil || !strings.Contains(err.Error(), "deadlineGraceSeconds") {
			t.Errorf("deadlineGraceSeconds %d: err = %v, want a refusal naming the field", v, err)
		}
	}
}

// The Go bounds and the CRD's are one rule stated twice; this holds them
// together so admission and `burnin run` refuse the same values.
func TestDeadlineGraceBoundsMatchTheCRD(t *testing.T) {
	for _, file := range []string{
		"../../config/crd/burnin.glimmer.ai_burnintests.yaml",
		"../../config/crd/burnin.glimmer.ai_burninprofiles.yaml",
	} {
		raw, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		var crd struct {
			Spec struct {
				Versions []struct {
					Name   string         `json:"name"`
					Schema map[string]any `json:"schema"`
				} `json:"versions"`
			} `json:"spec"`
		}
		if err := yaml.Unmarshal(raw, &crd); err != nil {
			t.Fatal(err)
		}
		for _, v := range crd.Spec.Versions {
			found := 0
			walkProps(v.Schema, func(name string, prop map[string]any) {
				if name != "deadlineGraceSeconds" {
					return
				}
				found++
				if prop["minimum"] != float64(0) || prop["maximum"] != float64(MaxDeadlineGraceSeconds) {
					t.Errorf("%s %s: deadlineGraceSeconds bounds = [%v, %v], want [0, %d]",
						file, v.Name, prop["minimum"], prop["maximum"], MaxDeadlineGraceSeconds)
				}
			})
			if found == 0 {
				t.Errorf("%s %s: no deadlineGraceSeconds in the schema — run make manifests", file, v.Name)
			}
		}
	}
}

func walkProps(node any, visit func(string, map[string]any)) {
	switch n := node.(type) {
	case map[string]any:
		if props, ok := n["properties"].(map[string]any); ok {
			for name, p := range props {
				if pm, ok := p.(map[string]any); ok {
					visit(name, pm)
				}
			}
		}
		for _, child := range n {
			walkProps(child, visit)
		}
	case []any:
		for _, child := range n {
			walkProps(child, visit)
		}
	}
}
