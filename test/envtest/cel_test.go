package envtest

import (
	"context"
	"strconv"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"

	burninv1alpha1 "github.com/baldwinSPC/glimmer-burnin/api/v1alpha1"
	burninplan "github.com/baldwinSPC/glimmer-burnin/pkg/plan"
)

// The CRDs' CEL rules, against an apiserver that evaluates them.
//
// A CEL rule that is subtly wrong does not fail loudly: it accepts everything,
// or it rejects the one object nobody tried. Every rule is exercised from both
// sides here — the object it must refuse and the nearest object it must admit —
// because a rule that refuses everything passes a refusal-only test.

// The cross-field rules that used to live only in the controller's plan-time
// refusals. A test that breaks one is now refused when it is applied, rather
// than when a run first cordons a node for it.
func TestCELCrossFieldRules(t *testing.T) {
	ns := newNamespace(t)
	runner := func(extra map[string]any) map[string]any {
		r := map[string]any{"image": "example.invalid/x:v1"}
		for k, v := range extra {
			r[k] = v
		}
		return r
	}

	refused := []struct {
		name string
		spec map[string]any
		want string
	}{{
		name: "capabilities without runAsUser",
		spec: map[string]any{"runner": runner(map[string]any{"capabilities": []any{"SYSLOG"}})},
		want: "runAsUser: 0",
	}, {
		name: "capabilities with a non-root runAsUser",
		spec: map[string]any{"runner": runner(map[string]any{
			"capabilities": []any{"SYSLOG"}, "runAsUser": int64(65532),
		})},
		want: "runAsUser: 0",
	}, {
		name: "soak with no durationSeconds",
		spec: map[string]any{"soak": map[string]any{"segmentSeconds": int64(600)}},
		want: "requires spec.durationSeconds",
	}, {
		name: "soak segment longer than the soak",
		spec: map[string]any{
			"durationSeconds": int64(900),
			"soak":            map[string]any{"segmentSeconds": int64(1800)},
		},
		want: "must not exceed spec.durationSeconds",
	}}
	for i, tc := range refused {
		t.Run("refuse/"+tc.name, func(t *testing.T) {
			err := admin.Create(context.Background(), rawTest(ns, "refuse-"+strconv.Itoa(i), tc.spec))
			if err == nil {
				t.Fatalf("apiserver ACCEPTED a test the CEL rule must refuse (%q)", tc.want)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Errorf("refused, but not by the expected rule (%q not in %q)", tc.want, err.Error())
			}
		})
	}

	// The same rules reach a profile's inline test, which is the same Go type.
	t.Run("refuse/inline profile test", func(t *testing.T) {
		u := &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "burnin.glimmer.ai/v1alpha1",
			"kind":       "BurnInProfile",
			"metadata":   map[string]any{"name": "inline-caps", "namespace": ns},
			"spec": map[string]any{"tests": []any{map[string]any{"inline": map[string]any{
				"kind":   "custom",
				"runner": runner(map[string]any{"capabilities": []any{"SYSLOG"}}),
			}}}},
		}}
		err := admin.Create(context.Background(), u)
		if err == nil || !strings.Contains(err.Error(), "runAsUser: 0") {
			t.Fatalf("an inline profile test escaped the capabilities rule: %v", err)
		}
	})

	admitted := []struct {
		name string
		spec map[string]any
	}{
		{"capabilities with runAsUser 0", map[string]any{"runner": runner(map[string]any{
			"capabilities": []any{"SYSLOG"}, "runAsUser": int64(0),
		})}},
		{"runAsUser without capabilities", map[string]any{"runner": runner(map[string]any{"runAsUser": int64(65532)})}},
		{"no runner at all", map[string]any{}},
		{"soak segment equal to the soak", map[string]any{
			"durationSeconds": int64(1800),
			"soak":            map[string]any{"segmentSeconds": int64(1800)},
		}},
		{"durationSeconds without a soak", map[string]any{"durationSeconds": int64(60)}},
	}
	for i, tc := range admitted {
		t.Run("admit/"+tc.name, func(t *testing.T) {
			if err := admin.Create(context.Background(), rawTest(ns, "admit-"+strconv.Itoa(i), tc.spec)); err != nil {
				t.Fatalf("apiserver refused a valid test: %v", err)
			}
		})
	}
}

// BurnInRun.spec is fixed once the run exists, except for the fields that are
// how an operator steers a run in flight.
func TestCELRunSpecImmutability(t *testing.T) {
	ns := newNamespace(t)
	ctx := context.Background()

	mk := func(t *testing.T, name string) {
		t.Helper()
		if err := admin.Create(ctx, rawRun(ns, name, nil)); err != nil {
			t.Fatalf("create run: %v", err)
		}
	}
	update := func(name string, mutate func(spec map[string]any)) error {
		u := &unstructured.Unstructured{}
		u.SetAPIVersion("burnin.glimmer.ai/v1alpha1")
		u.SetKind("BurnInRun")
		if err := admin.Get(ctx, types.NamespacedName{Namespace: ns, Name: name}, u); err != nil {
			return err
		}
		spec := u.Object["spec"].(map[string]any)
		mutate(spec)
		return admin.Update(ctx, u)
	}

	frozen := []struct {
		field string
		value any
	}{
		{"force", true},
		{"retryOnErrorLimit", int64(3)},
	}
	for i, tc := range frozen {
		t.Run("refuse/"+tc.field, func(t *testing.T) {
			name := "frozen-" + strconv.Itoa(i)
			mk(t, name)
			err := update(name, func(spec map[string]any) { spec[tc.field] = tc.value })
			if err == nil {
				t.Fatalf("apiserver let %s change on an existing run", tc.field)
			}
			if !strings.Contains(err.Error(), tc.field+" is immutable") {
				t.Errorf("refused, but not by the immutability rule: %v", err)
			}
			// Re-sending the same value is not a change, and the controller's
			// own metadata updates re-send the whole spec.
			if err := update(name, func(map[string]any) {}); err != nil {
				t.Errorf("an unchanged spec was refused: %v", err)
			}
		})
	}

	t.Run("cancel is one-way", func(t *testing.T) {
		mk(t, "cancel")
		if err := update("cancel", func(spec map[string]any) {
			spec["cancel"] = true
			spec["cancelPolicy"] = "Graceful"
			spec["cancelReason"] = "facility power event"
		}); err != nil {
			t.Fatalf("cancelling a run was refused: %v", err)
		}
		// Escalating a graceful cancel to an immediate one is still allowed.
		if err := update("cancel", func(spec map[string]any) { spec["cancelPolicy"] = "Immediate" }); err != nil {
			t.Errorf("escalating cancelPolicy was refused: %v", err)
		}
		err := update("cancel", func(spec map[string]any) { spec["cancel"] = false })
		if err == nil || !strings.Contains(err.Error(), "cancel is one-way") {
			t.Fatalf("apiserver let a cancelled run be un-cancelled: %v", err)
		}
	})

	t.Run("the steering fields stay mutable", func(t *testing.T) {
		mk(t, "steer")
		for _, step := range []func(map[string]any){
			func(s map[string]any) { s["suspend"] = true },
			func(s map[string]any) { s["suspend"] = false },
			func(s map[string]any) { s["deadlineSeconds"] = int64(7200) },
			func(s map[string]any) { s["ttlSecondsAfterFinished"] = int64(600) },
			// Raising or lowering the node cap mid-run is how an operator
			// speeds a run up or eases it off; the controller re-reads it.
			func(s map[string]any) { s["maxConcurrentNodes"] = int64(4) },
		} {
			if err := update("steer", step); err != nil {
				t.Errorf("a steering field was refused: %v", err)
			}
		}
	})
}

// The host-access deny-lists, fed to a real apiserver from the SAME table the
// plan-time refusal is tested against, so admission and plan cannot disagree.
func TestCELHostAccessDenyLists(t *testing.T) {
	ns := newNamespace(t)
	check := func(t *testing.T, name string, runner burninv1alpha1.RunnerSpec, refused bool) {
		t.Helper()
		bt := customTest(ns, name, func(bt *burninv1alpha1.BurnInTest) {
			runner.Image = "example.invalid/x:v1"
			bt.Spec.Runner = &runner
		})
		err := admin.Create(context.Background(), bt)
		switch {
		case refused && err == nil:
			t.Errorf("apiserver ADMITTED %+v, which the plan-time refusal refuses", runner)
		case !refused && err != nil:
			t.Errorf("apiserver refused %+v, which the plan-time refusal admits: %v", runner, err)
		}
	}
	for i, c := range burninplan.HostPathCases() {
		c := c
		t.Run("hostPath/"+c.Mount.Path, func(t *testing.T) {
			check(t, "hp-"+strconv.Itoa(i), burninv1alpha1.RunnerSpec{
				HostPaths: []burninv1alpha1.HostPathMount{c.Mount}}, c.Refused)
		})
	}
	for i, c := range burninplan.PrepareCases() {
		c := c
		t.Run("prepare/"+c.Step.MountPath, func(t *testing.T) {
			check(t, "pp-"+strconv.Itoa(i), burninv1alpha1.RunnerSpec{
				Prepare: []burninv1alpha1.PrepareStep{c.Step}}, c.Refused)
		})
	}
}
