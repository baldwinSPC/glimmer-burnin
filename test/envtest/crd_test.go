package envtest

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"

	burninv1alpha1 "github.com/baldwinSPC/glimmer-burnin/api/v1alpha1"
)

// TestApiserverAppliesTheCRDDefaults checks the defaults the RECONCILER is
// written against.
//
// Every one of these has a matching re-application in Go (plan.go's "resolved
// knobs", pods.go's hostPathReadOnly) because the controller must not assume
// apiserver defaulting has happened. That belt-and-braces arrangement only
// works if both halves agree: a marker deleted from the Go type but left in the
// manifest, or the reverse, produces an object whose meaning depends on which
// path created it. The fake client applies no defaults at all, so this is the
// first place the manifest's half is exercised.
func TestApiserverAppliesTheCRDDefaults(t *testing.T) {
	ns := newNamespace(t)
	ctx := context.Background()

	test := customTest(ns, "defaults", func(bt *burninv1alpha1.BurnInTest) {
		// Deliberately unset: Scope, RepeatCount, the readOnly of a mount, and
		// a soak's abortEarly.
		bt.Spec.Runner.HostPaths = []burninv1alpha1.HostPathMount{
			{Path: "/dev/kmsg", MountPath: "/dev/kmsg"},
		}
		bt.Spec.Thresholds = []burninv1alpha1.Threshold{
			{Metric: "eccErrors", Comparison: burninv1alpha1.EQ, Value: "0"},
		}
		bt.Spec.DurationSeconds = 3600
		bt.Spec.Soak = &burninv1alpha1.SoakSpec{SegmentSeconds: 900}
	})
	create(t, test)

	var got burninv1alpha1.BurnInTest
	if err := admin.Get(ctx, types.NamespacedName{Namespace: ns, Name: "defaults"}, &got); err != nil {
		t.Fatalf("get: %v", err)
	}
	if got.Spec.Scope != burninv1alpha1.ScopeNode {
		t.Errorf("scope defaulted to %q, want Node", got.Spec.Scope)
	}
	if got.Spec.RepeatCount == nil || *got.Spec.RepeatCount != 1 {
		t.Errorf("repeatCount defaulted to %v, want 1", got.Spec.RepeatCount)
	}
	// The one default whose direction is a security property: an unset
	// privilege grant has to fall towards the harmless form.
	if ro := got.Spec.Runner.HostPaths[0].ReadOnly; ro == nil || !*ro {
		t.Errorf("hostPaths[0].readOnly defaulted to %v, want true — an unspecified host mount must not be writable", ro)
	}
	if got.Spec.Thresholds[0].Applicability != burninv1alpha1.Required {
		t.Errorf("threshold applicability defaulted to %q, want Required",
			got.Spec.Thresholds[0].Applicability)
	}
	// Ending a soak early is a decision an author makes, never a default: a nil
	// that fell through as "true" would cut soaks short across the fleet on the
	// first window that looked bad.
	if ae := got.Spec.Soak.AbortEarly; ae == nil || *ae {
		t.Errorf("soak.abortEarly defaulted to %v, want false", ae)
	}

	prof := profile(ns, "defaults", nil, burninv1alpha1.ProfileTest{TestRef: "defaults"})
	create(t, prof)
	var gotProfile burninv1alpha1.BurnInProfile
	if err := admin.Get(ctx, types.NamespacedName{Namespace: ns, Name: "defaults"}, &gotProfile); err != nil {
		t.Fatalf("get profile: %v", err)
	}
	if req := gotProfile.Spec.Tests[0].Required; req == nil || !*req {
		t.Errorf("profile test required defaulted to %v, want true", req)
	}

	run := runFor(ns, "defaults", "defaults", []string{"node-a"}, nil)
	create(t, run)
	var gotRun burninv1alpha1.BurnInRun
	if err := admin.Get(ctx, types.NamespacedName{Namespace: ns, Name: "defaults"}, &gotRun); err != nil {
		t.Fatalf("get run: %v", err)
	}
	// The facility interlock. A nil that fell through as "no cap" would turn it
	// off exactly where nobody would look.
	if got := gotRun.Spec.MaxConcurrentNodes; got == nil || *got != 1 {
		t.Errorf("maxConcurrentNodes defaulted to %v, want 1", got)
	}
	if got := gotRun.Spec.RetryOnErrorLimit; got == nil || *got != 0 {
		t.Errorf("retryOnErrorLimit defaulted to %v, want 0", got)
	}
	if got := gotRun.Spec.Suspend; got == nil || *got {
		t.Errorf("suspend defaulted to %v, want false", got)
	}
	if got := gotRun.Spec.Cancel; got == nil || *got {
		t.Errorf("cancel defaulted to %v, want false", got)
	}
	if gotRun.Spec.CancelPolicy != burninv1alpha1.CancelGraceful {
		t.Errorf("cancelPolicy defaulted to %q, want Graceful", gotRun.Spec.CancelPolicy)
	}
}

// TestApiserverRejectsWhatTheSchemaForbids is the half of validation the fake
// client cannot have: it accepts anything that compiles.
//
// Each case below is a rule the operator relies on downstream. A schema that
// stopped enforcing one would not fail any unit test — the run would simply
// execute a spec nobody wrote.
func TestApiserverRejectsWhatTheSchemaForbids(t *testing.T) {
	ns := newNamespace(t)

	cases := []struct {
		name string
		obj  func() *unstructured.Unstructured
		want string
	}{{
		name: "unknown scope",
		// Scope selects a whole execution strategy. An unenumerated value would
		// fall through settleWithoutPod's default arm and be recorded as an
		// unexecutable scope — an Error against hardware nobody tested.
		obj:  func() *unstructured.Unstructured { return rawTest(ns, "bad-scope", map[string]any{"scope": "Cluster"}) },
		want: "scope",
	}, {
		name: "missing kind",
		obj: func() *unstructured.Unstructured {
			u := rawTest(ns, "no-kind", nil)
			unstructured.RemoveNestedField(u.Object, "spec", "kind")
			return u
		},
		want: "kind",
	}, {
		name: "relative host path",
		// A relative host path names nothing in particular on a node. plan.go
		// refuses it too, but only after the run has started.
		obj: func() *unstructured.Unstructured {
			return rawTest(ns, "rel-hostpath", map[string]any{
				"runner": map[string]any{
					"image":     "example.invalid/x:v1",
					"hostPaths": []any{map[string]any{"path": "dev/kmsg", "mountPath": "/dev/kmsg"}},
				},
			})
		},
		want: "path",
	}, {
		name: "an imagesByVendor key that is not a vendor",
		// The keys are validated by a CEL rule, which is worth exercising
		// against a real apiserver rather than trusting: a subtly wrong CEL
		// expression does not fail loudly, it accepts everything. A typo'd
		// vendor that reached the cluster would resolve to no image on every
		// node of that vendor — and the operator would only say so at plan
		// time, per node, long after the profile was written.
		obj: func() *unstructured.Unstructured {
			return rawTest(ns, "bad-vendor-key", map[string]any{
				"runner": map[string]any{
					"imagesByVendor": []any{map[string]any{"vendor": "nvidai", "image": "example.invalid/x:v1"}},
				},
			})
		},
		want: "vendor",
	}, {
		name: "hostPath type the kubelet would CREATE",
		// The enum admits only assert-only types. An operator sent to MEASURE a
		// fleet must never be able to mutate it.
		obj: func() *unstructured.Unstructured {
			return rawTest(ns, "creating-hostpath", map[string]any{
				"runner": map[string]any{
					"image": "example.invalid/x:v1",
					"hostPaths": []any{map[string]any{
						"path": "/var/log/burnin", "mountPath": "/var/log/burnin", "type": "DirectoryOrCreate",
					}},
				},
			})
		},
		want: "type",
	}, {
		name: "duplicate mountPath",
		// listMapKey=mountPath. Two mounts at one container path is an invalid
		// pod spec, and the apiserver would refuse every attempt while the run
		// held a cordon.
		obj: func() *unstructured.Unstructured {
			return rawTest(ns, "dup-mount", map[string]any{
				"runner": map[string]any{
					"image": "example.invalid/x:v1",
					"hostPaths": []any{
						map[string]any{"path": "/dev/kmsg", "mountPath": "/host"},
						map[string]any{"path": "/dev/infiniband", "mountPath": "/host"},
					},
				},
			})
		},
		want: "Duplicate value",
	}, {
		name: "runner capability SYS_ADMIN",
		// #302: SYSLOG is the only capability a runner may add, decided rather
		// than pending. Any other value is a grant nobody reviewed, refused at
		// apply time rather than reaching a pod's securityContext.
		obj: func() *unstructured.Unstructured {
			return rawTest(ns, "cap-sys-admin", map[string]any{
				"runner": map[string]any{
					"image": "example.invalid/x:v1", "runAsUser": int64(0),
					"capabilities": []any{"SYS_ADMIN"},
				},
			})
		},
		want: "capabilities",
	}, {
		name: "runner capability NET_ADMIN",
		// #302: SYSLOG is the only capability a runner may add, decided rather
		// than pending. Any other value is a grant nobody reviewed, refused at
		// apply time rather than reaching a pod's securityContext.
		obj: func() *unstructured.Unstructured {
			return rawTest(ns, "cap-net-admin", map[string]any{
				"runner": map[string]any{
					"image": "example.invalid/x:v1", "runAsUser": int64(0),
					"capabilities": []any{"NET_ADMIN"},
				},
			})
		},
		want: "capabilities",
	}, {
		name: "runner capability ALL",
		// #302: SYSLOG is the only capability a runner may add, decided rather
		// than pending. Any other value is a grant nobody reviewed, refused at
		// apply time rather than reaching a pod's securityContext.
		obj: func() *unstructured.Unstructured {
			return rawTest(ns, "cap-all", map[string]any{
				"runner": map[string]any{
					"image": "example.invalid/x:v1", "runAsUser": int64(0),
					"capabilities": []any{"ALL"},
				},
			})
		},
		want: "capabilities",
	}, {
		name: "runner capability CAP_SYSLOG",
		// #302: SYSLOG is the only capability a runner may add, decided rather
		// than pending. Any other value is a grant nobody reviewed, refused at
		// apply time rather than reaching a pod's securityContext.
		obj: func() *unstructured.Unstructured {
			return rawTest(ns, "cap-cap-syslog", map[string]any{
				"runner": map[string]any{
					"image": "example.invalid/x:v1", "runAsUser": int64(0),
					"capabilities": []any{"CAP_SYSLOG"},
				},
			})
		},
		want: "capabilities",
	}, {
		name: "runner capabilities SYSLOG plus another",
		obj: func() *unstructured.Unstructured {
			return rawTest(ns, "cap-two", map[string]any{
				"runner": map[string]any{
					"image": "example.invalid/x:v1", "runAsUser": int64(0),
					"capabilities": []any{"SYSLOG", "SYS_ADMIN"},
				},
			})
		},
		want: "capabilities",
	}, {
		name: "runner capability on an inline profile test",
		// The enum lives on the type, so an inline test must be held to it too.
		obj: func() *unstructured.Unstructured {
			return &unstructured.Unstructured{Object: map[string]any{
				"apiVersion": "burnin.glimmer.ai/v1alpha1",
				"kind":       "BurnInProfile",
				"metadata":   map[string]any{"name": "inline-cap", "namespace": ns},
				"spec": map[string]any{"tests": []any{map[string]any{
					"testRef": "hh",
					"inline": map[string]any{
						"kind": "host-health",
						"runner": map[string]any{
							"image": "example.invalid/x:v1", "runAsUser": int64(0),
							"capabilities": []any{"SYS_ADMIN"},
						},
					},
				}}},
			}}
		},
		want: "capabilities",
	}, {
		name: "unknown comparison",
		// verdict.Evaluate switches on this. An unknown comparison would reach
		// its default arm and decide a node's fate there.
		obj: func() *unstructured.Unstructured {
			return rawTest(ns, "bad-cmp", map[string]any{
				"thresholds": []any{map[string]any{
					"metric": "eccErrors", "comparison": "Approximately", "value": "0",
				}},
			})
		},
		want: "comparison",
	}, {
		name: "negative durationSeconds",
		obj: func() *unstructured.Unstructured {
			return rawTest(ns, "neg-duration", map[string]any{"durationSeconds": int64(-1)})
		},
		want: "durationSeconds",
	}, {
		name: "soak segment below the five-minute floor",
		// A one-minute segment on a seven-day soak is 10,080 pod creations, and
		// most of the wall clock goes to scheduling round-trips rather than to
		// burning hardware in. plan.go refuses it too, but only after the run
		// has started and the author has gone home.
		obj: func() *unstructured.Unstructured {
			return rawTest(ns, "short-segment", map[string]any{
				"durationSeconds": int64(3600),
				"soak":            map[string]any{"segmentSeconds": int64(60)},
			})
		},
		want: "segmentSeconds",
	}, {
		name: "soak with no segmentSeconds at all",
		obj: func() *unstructured.Unstructured {
			return rawTest(ns, "no-segment", map[string]any{
				"durationSeconds": int64(3600),
				"soak":            map[string]any{},
			})
		},
		want: "segmentSeconds",
	}, {
		name: "unknown pair schedule pattern",
		// SchedulePairs refuses it too, but only at run start. A pattern the
		// schema admitted and the operator cannot plan is a profile that looks
		// valid until somebody runs it.
		obj: func() *unstructured.Unstructured {
			return rawTest(ns, "bad-pattern", map[string]any{
				"scope": "Pair", "pairSchedule": map[string]any{"pattern": "Star"},
			})
		},
		want: "pattern",
	}, {
		name: "a rail that is not a DNS label",
		// Rails become result names and ConfigMap keys.
		obj: func() *unstructured.Unstructured {
			return rawTest(ns, "bad-rail", map[string]any{
				"scope": "Pair", "pairSchedule": map[string]any{"pattern": "RailByRail", "rails": []any{"Rail_A"}},
			})
		},
		want: "rails",
	}, {
		name: "pair schedule with no pattern",
		obj: func() *unstructured.Unstructured {
			return rawTest(ns, "no-pattern", map[string]any{
				"scope": "Pair", "pairSchedule": map[string]any{"left": map[string]any{"rack": "1"}},
			})
		},
		want: "pattern",
	}, {
		name: "maxConcurrentNodes below the interlock floor",
		obj: func() *unstructured.Unstructured {
			return rawRun(ns, "zero-cap", map[string]any{"maxConcurrentNodes": int64(0)})
		},
		want: "maxConcurrentNodes",
	}, {
		name: "profile with no tests",
		obj: func() *unstructured.Unstructured {
			u := &unstructured.Unstructured{Object: map[string]any{
				"apiVersion": "burnin.glimmer.ai/v1alpha1",
				"kind":       "BurnInProfile",
				"metadata":   map[string]any{"name": "empty", "namespace": ns},
				"spec":       map[string]any{"tests": []any{}},
			}}
			return u
		},
		want: "tests",
	}, {
		name: "profile asking for zero evidence",
		obj: func() *unstructured.Unstructured {
			return &unstructured.Unstructured{Object: map[string]any{
				"apiVersion": "burnin.glimmer.ai/v1alpha1",
				"kind":       "BurnInProfile",
				"metadata":   map[string]any{"name": "no-evidence", "namespace": ns},
				"spec": map[string]any{
					"tests":           []any{map[string]any{"testRef": "smoke"}},
					"minimumEvidence": int64(0),
				},
			}}
		},
		want: "minimumEvidence",
	}, {
		name: "schedule that keeps no failed runs",
		// The operator deletes a schedule's runs under its OWN identity, so a
		// limit of 0 would let the schedule's author erase every failure.
		obj: func() *unstructured.Unstructured {
			return &unstructured.Unstructured{Object: map[string]any{
				"apiVersion": "burnin.glimmer.ai/v1alpha1",
				"kind":       "BurnInSchedule",
				"metadata":   map[string]any{"name": "no-failures", "namespace": ns},
				"spec": map[string]any{
					"schedule":               "0 3 * * 0",
					"profileRef":             "whatever",
					"target":                 map[string]any{"nodeNames": []any{"node-a"}},
					"failedRunsHistoryLimit": int64(0),
				},
			}}
		},
		want: "failedRunsHistoryLimit",
	}}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := admin.Create(context.Background(), tc.obj())
			if err == nil {
				t.Fatalf("apiserver ACCEPTED an object the schema must refuse; "+
					"the CRD in config/crd no longer enforces %q", tc.want)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Errorf("rejected, but not for the expected reason (%q not in %q)", tc.want, err.Error())
			}
		})
	}
}

// TestApiserverAdmitsTheSyslogCapability is the other half of the #302
// rejection cases: SYSLOG, the one capability a runner may add, is admitted
// and survives the round trip rather than being pruned — a schema that
// refused everything, or silently dropped the field, would pass the
// rejection cases just as well.
func TestApiserverAdmitsTheSyslogCapability(t *testing.T) {
	ns := newNamespace(t)
	zero := int64(0)
	create(t, customTest(ns, "syslog", func(bt *burninv1alpha1.BurnInTest) {
		bt.Spec.Runner.RunAsUser = &zero
		bt.Spec.Runner.Capabilities = []burninv1alpha1.Capability{burninv1alpha1.CapabilitySYSLOG}
	}))
	var got burninv1alpha1.BurnInTest
	if err := admin.Get(context.Background(), types.NamespacedName{Namespace: ns, Name: "syslog"}, &got); err != nil {
		t.Fatalf("get: %v", err)
	}
	if c := got.Spec.Runner.Capabilities; len(c) != 1 || c[0] != burninv1alpha1.CapabilitySYSLOG {
		t.Errorf("capabilities after the round trip = %v, want [SYSLOG]", c)
	}
}

// TestStatusIsARealSubresource asserts the separation every write in the
// controller depends on.
//
// terminate() writes metadata and status in two calls and restores its
// in-memory status around the metadata write, precisely because the apiserver
// treats them as different resources. With a fake client that dance is
// unnecessary and untested; here it is load-bearing.
func TestStatusIsARealSubresource(t *testing.T) {
	ns := newNamespace(t)
	ctx := context.Background()

	run := runFor(ns, "subresource", "nothing", []string{"node-a"}, nil)
	run.Status.Phase = burninv1alpha1.RunPassed
	run.Status.Passed = 99
	create(t, run)

	got := getRun(t, ns, "subresource")
	// The apiserver DISCARDS what the create body claimed about status. A
	// controller that trusted a status written through the main resource would
	// be reading its own fiction.
	if got.Status.Passed != 0 || got.Status.Phase != "" {
		t.Errorf("status survived a create on the main resource (phase=%q passed=%d) — status is not a subresource",
			got.Status.Phase, got.Status.Passed)
	}

	// Writing status through the subresource, with phase left unset, is where
	// the CRD default lands. markRunning relies on nothing here, but the run's
	// printcolumn does: a run with no phase at all reads as a run nobody started.
	if err := admin.Status().Update(ctx, got); err != nil {
		t.Fatalf("status update: %v", err)
	}
	if defaulted := getRun(t, ns, "subresource"); defaulted.Status.Phase != burninv1alpha1.RunPending {
		t.Errorf("status.phase = %q after the first status write, want the defaulted Pending",
			defaulted.Status.Phase)
	}

	got = getRun(t, ns, "subresource")
	got.Status.Phase = burninv1alpha1.RunRunning
	got.Spec.CancelReason = "written through the status subresource"
	if err := admin.Status().Update(ctx, got); err != nil {
		t.Fatalf("status update: %v", err)
	}
	after := getRun(t, ns, "subresource")
	if after.Status.Phase != burninv1alpha1.RunRunning {
		t.Errorf("status.phase = %q after a status update, want Running", after.Status.Phase)
	}
	if after.Spec.CancelReason != "" {
		t.Errorf("a spec field rode along on a status update (%q) — the subresource is not isolating spec",
			after.Spec.CancelReason)
	}
}

// TestSegmentedSoakStatusSurvivesTheApiserver writes a segmented soak's
// bookkeeping through the status subresource and reads it back.
//
// The risk this covers is specific and the fake client cannot see it: AttemptTrigger
// carries a +kubebuilder:validation:Enum, and it is on a STATUS field. A value
// the manifest's enum does not list is not a cosmetic problem — the apiserver
// refuses the whole status write, which wedges the run that discovered it and
// loses the verdict rather than one word of it. Adding "Segment" to the Go
// constants without regenerating the CRD would look perfectly fine in every unit
// test in this repository.
//
// AggregatedMetrics is asserted for the other half: it is the field the verdict
// is read from, so a map the schema silently pruned would leave a soak deciding
// against nothing at all.
func TestSegmentedSoakStatusSurvivesTheApiserver(t *testing.T) {
	ns := newNamespace(t)
	ctx := context.Background()

	run := runFor(ns, "segmented", "nothing", []string{"node-a"}, nil)
	create(t, run)

	got := getRun(t, ns, "segmented")
	got.Status.Phase = burninv1alpha1.RunRunning
	got.Status.Results = []burninv1alpha1.TestResult{{
		Name:              "soak",
		Kind:              burninv1alpha1.KindThermalSoak,
		Scope:             burninv1alpha1.ScopeNode,
		Phase:             burninv1alpha1.RunRunning,
		Nodes:             []string{"node-a"},
		SegmentsRequired:  288,
		SegmentsCompleted: 3,
		TruncatedAttempts: 1,
		AggregatedMetrics: map[string]string{"elapsedS": "2700", "xidEvents": "0"},
		Attempts: []burninv1alpha1.TestAttempt{
			{Attempt: 1, Trigger: burninv1alpha1.AttemptInitial, Phase: burninv1alpha1.RunPassed},
			{Attempt: 2, Trigger: burninv1alpha1.AttemptSegment, Phase: burninv1alpha1.RunPassed},
		},
	}}
	if err := admin.Status().Update(ctx, got); err != nil {
		t.Fatalf("the apiserver refused a segmented soak's status: %v", err)
	}

	after := getRun(t, ns, "segmented")
	if len(after.Status.Results) != 1 {
		t.Fatalf("results = %+v", after.Status.Results)
	}
	res := after.Status.Results[0]
	if res.SegmentsRequired != 288 || res.SegmentsCompleted != 3 || res.TruncatedAttempts != 1 {
		t.Errorf("segment bookkeeping did not survive the round trip: %+v", res)
	}
	if got := res.AggregatedMetrics["elapsedS"]; got != "2700" {
		t.Errorf("aggregatedMetrics did not survive the round trip (%q) — the verdict is read from it",
			got)
	}
	if len(res.Attempts) != 2 || res.Attempts[1].Trigger != burninv1alpha1.AttemptSegment {
		t.Errorf("attempts = %+v, want the Segment trigger preserved", res.Attempts)
	}
}

// TestPairMatrixStatusSurvivesTheApiserver: status.pairMatrix is attribution
// written by the controller, and a field the generated schema did not know
// about would be PRUNED by the apiserver without an error — the fold would be
// computed every pass and never be readable by anyone.
func TestPairMatrixStatusSurvivesTheApiserver(t *testing.T) {
	ns := newNamespace(t)
	ctx := context.Background()

	create(t, runFor(ns, "matrix", "nothing", []string{"node-a", "node-b", "node-c"}, nil))
	got := getRun(t, ns, "matrix")
	got.Status.Phase = burninv1alpha1.RunRunning
	got.Status.PairMatrix = []burninv1alpha1.PairMatrixSummary{{
		Test: "ib", Rail: "r0", Pattern: burninv1alpha1.PairRailByRail, Pairs: 3, Waves: 3, Settled: 3,
		SuspectNodes: []string{"node-c"}, Metric: "bandwidthGbps",
		WorstLink: "node-a<->node-c", WorstValue: "41.2", BestValue: "99.6", SpreadPercent: "58.6",
		Links:    []burninv1alpha1.PairMatrixLink{{Server: "node-a", Client: "node-c", Phase: burninv1alpha1.RunFailed, Value: "41.2"}},
		Artifact: &burninv1alpha1.ArtifactRef{Name: "pair-matrix-r0.json", ConfigMap: "matrix-artifacts", Key: "ib.matrix.pair-matrix-r0.json"},
		Nodes: []burninv1alpha1.PairMatrixNode{
			{Node: "node-a", FailedWith: []string{"node-c"}, PassedWith: []string{"node-b"}},
			{Node: "node-c", FailedWith: []string{"node-a", "node-b"}, Suspect: true},
		},
	}}
	if err := admin.Status().Update(ctx, got); err != nil {
		t.Fatalf("the apiserver refused a pair matrix status: %v", err)
	}
	after := getRun(t, ns, "matrix")
	if len(after.Status.PairMatrix) != 1 {
		t.Fatalf("pairMatrix did not survive the round trip: %+v", after.Status.PairMatrix)
	}
	m := after.Status.PairMatrix[0]
	if m.Pattern != burninv1alpha1.PairRailByRail || m.Rail != "r0" || m.WorstValue != "41.2" ||
		len(m.Links) != 1 || m.Artifact == nil || m.Artifact.Key == "" || m.Settled != 3 || len(m.SuspectNodes) != 1 ||
		len(m.Nodes) != 2 || !m.Nodes[1].Suspect || len(m.Nodes[1].FailedWith) != 2 {
		t.Errorf("pairMatrix was altered by the round trip: %+v", m)
	}
}

// TestShippedSamplesAreAcceptedByARealApiserver applies config/samples against
// the generated CRDs.
//
// api/v1alpha1/samples_test.go already decodes them strictly against the Go
// types, which catches a misspelled field. It cannot catch the other half: a
// sample that the GENERATED SCHEMA rejects, or one whose fields the apiserver
// silently prunes because the CRD does not know about them. Samples are the
// first thing a new user applies, so this is the closest thing the repo has to
// a smoke test of its own documentation.
func TestShippedSamplesAreAcceptedByARealApiserver(t *testing.T) {
	ns := newNamespace(t)
	files, err := filepath.Glob(filepath.Join(repoRoot, "config", "samples", "*.yaml"))
	if err != nil {
		t.Fatalf("glob: %v", err)
	}
	if len(files) == 0 {
		t.Fatal("no samples found — config/samples is the documented starting point and must not be empty")
	}
	for _, file := range files {
		t.Run(filepath.Base(file), func(t *testing.T) {
			applied := applyManifest(t, file, func(u *unstructured.Unstructured) bool {
				u.SetNamespace(ns)
				return true
			})
			if len(applied) == 0 {
				t.Fatal("sample file produced no objects")
			}
		})
	}
}

// TestShippedDeploymentManifestIsAcceptedByARealApiserver applies
// config/manager, which is the manifest a release ships for deploying the
// operator at all.
//
// It once shipped as nothing: an unanchored `manager` line in .gitignore
// swallowed config/manager/ for the whole of v0.2.0. A test that creates these
// objects would not have caught that by itself — but the kind e2e that APPLIES
// this directory would have, and this is its cheap in-process counterpart:
// after the file is restored, it stays syntactically deployable.
func TestShippedDeploymentManifestIsAcceptedByARealApiserver(t *testing.T) {
	// installShippedRBAC applies config/rbac and config/manager for the whole
	// package. Creating and then deleting these objects per test is not an
	// option: envtest runs no namespace controller, so a deleted namespace
	// stays Terminating forever and every later create into it is refused.
	installShippedRBAC(t)

	objs, err := readManifestObjects(filepath.Join(repoRoot, "config", "manager", "manager.yaml"))
	if err != nil {
		t.Fatalf("read manager manifest: %v", err)
	}
	var kinds []string
	for _, obj := range objs {
		kinds = append(kinds, obj.GetKind())
	}
	for _, want := range []string{"Namespace", "ServiceAccount", "ClusterRoleBinding", "Deployment"} {
		if !contains(kinds, want) {
			t.Errorf("config/manager/manager.yaml has no %s — the operator cannot be deployed from it (kinds: %v)",
				want, kinds)
		}
	}
}

func contains(hay []string, needle string) bool {
	for _, s := range hay {
		if s == needle {
			return true
		}
	}
	return false
}

// ─── raw object helpers ───────────────────────────────────────────────────────

// rawTest builds a minimally valid BurnInTest as unstructured data, with spec
// overrides merged in. Unstructured is required for the rejection cases: a
// typed object cannot express "scope: Cluster" at all, so a typed test would be
// asserting the Go compiler rather than the CRD.
func rawTest(ns, name string, specOverrides map[string]any) *unstructured.Unstructured {
	spec := map[string]any{"kind": "custom"}
	for k, v := range specOverrides {
		spec[k] = v
	}
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "burnin.glimmer.ai/v1alpha1",
		"kind":       "BurnInTest",
		"metadata":   map[string]any{"name": name, "namespace": ns},
		"spec":       spec,
	}}
}

func rawRun(ns, name string, specOverrides map[string]any) *unstructured.Unstructured {
	spec := map[string]any{
		"profileRef": "whatever",
		"target":     map[string]any{"nodeNames": []any{"node-a"}},
	}
	for k, v := range specOverrides {
		spec[k] = v
	}
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "burnin.glimmer.ai/v1alpha1",
		"kind":       "BurnInRun",
		"metadata":   map[string]any{"name": name, "namespace": ns},
		"spec":       spec,
	}}
}

// The BurnInPolicy's two CEL rules, against a real apiserver: a subtly wrong CEL
// expression does not fail loudly, it accepts everything. The policy is a
// cluster-scoped singleton, so a VALID one is never created here — it would
// govern every other test's runs — and anything wrongly accepted is deleted.
func TestApiserverRejectsAnUnusableBurnInPolicy(t *testing.T) {
	cases := []struct {
		name string
		obj  map[string]any
		want string
	}{{
		name: "a policy the operator would never read",
		obj: map[string]any{
			"metadata": map[string]any{"name": "team-a"},
			"spec":     map[string]any{},
		},
		want: "named default",
	}, {
		name: "a power budget with no node draw",
		obj: map[string]any{
			"metadata": map[string]any{"name": burninv1alpha1.BurnInPolicyName},
			"spec":     map[string]any{"facility": map[string]any{"maxPowerWatts": int64(1000)}},
		},
		want: "maxPowerWatts needs",
	}}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			u := &unstructured.Unstructured{Object: tc.obj}
			u.SetAPIVersion("burnin.glimmer.ai/v1alpha1")
			u.SetKind("BurnInPolicy")
			err := admin.Create(context.Background(), u)
			if err == nil {
				_ = admin.Delete(context.Background(), u)
				t.Fatalf("apiserver ACCEPTED a BurnInPolicy the schema must refuse (%q)", tc.want)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Errorf("rejected, but not for the expected reason (%q not in %q)", tc.want, err.Error())
			}
		})
	}
}
