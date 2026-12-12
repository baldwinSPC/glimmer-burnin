package envtest

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	burninv1alpha1 "github.com/baldwinSPC/glimmer-burnin/api/v1alpha1"
)

// The CEL rules and bounds on the v1alpha1 CRDs, each exercised against a real
// apiserver in BOTH directions.
//
// A rejection case alone is not enough for a CEL rule. A subtly wrong
// expression does not fail loudly: it either accepts everything (which the
// reject case catches) or refuses something every user writes (which only an
// accept case catches, and which would break every existing manifest on the
// next apply). So every rule here has at least one of each.

type celCase struct {
	name string
	obj  func(ns, name string) *unstructured.Unstructured
	// want is a substring of the rejection; empty means the object must be
	// ACCEPTED.
	want string
}

func runCELCases(t *testing.T, cases []celCase) {
	t.Helper()
	ns := newNamespace(t)
	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := admin.Create(context.Background(), tc.obj(ns, fmt.Sprintf("obj-%d", i)))
			switch {
			case tc.want == "" && err != nil:
				t.Fatalf("apiserver REFUSED a valid object: %v", err)
			case tc.want != "" && err == nil:
				t.Fatalf("apiserver ACCEPTED an object the schema must refuse (%q)", tc.want)
			case tc.want != "" && !strings.Contains(err.Error(), tc.want):
				t.Errorf("rejected, but not for the expected reason (%q not in %q)", tc.want, err.Error())
			}
		})
	}
}

func rawObj(kind, ns, name string, spec map[string]any) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "burnin.glimmer.ai/v1alpha1",
		"kind":       kind,
		"metadata":   map[string]any{"name": name, "namespace": ns},
		"spec":       spec,
	}}
}

func rawProfile(tests ...any) func(ns, name string) *unstructured.Unstructured {
	return func(ns, name string) *unstructured.Unstructured {
		return rawObj("BurnInProfile", ns, name, map[string]any{"tests": tests})
	}
}

func rawSink(spec map[string]any) func(ns, name string) *unstructured.Unstructured {
	return func(ns, name string) *unstructured.Unstructured { return rawObj("BurnInSink", ns, name, spec) }
}

func rawSchedule(schedule string) func(ns, name string) *unstructured.Unstructured {
	return func(ns, name string) *unstructured.Unstructured {
		return rawObj("BurnInSchedule", ns, name, map[string]any{
			"schedule":   schedule,
			"profileRef": "acceptance",
			"target":     map[string]any{"nodeNames": []any{"node-a"}},
		})
	}
}

func TestProfileTestNamesExactlyOneOfTestRefOrInline(t *testing.T) {
	inline := map[string]any{"kind": "custom"}
	runCELCases(t, []celCase{
		{name: "testRef only", obj: rawProfile(map[string]any{"testRef": "smoke"})},
		{name: "inline only", obj: rawProfile(map[string]any{"inline": inline})},
		// An explicit empty testRef is what a templating tool emits for "unset";
		// the reconciler reads it as unset too, so the rule must agree.
		{name: "empty testRef beside inline", obj: rawProfile(map[string]any{"testRef": "", "inline": inline})},
		{
			name: "both",
			obj:  rawProfile(map[string]any{"testRef": "smoke", "inline": inline}),
			want: "exactly one of testRef or inline",
		},
		{
			name: "neither",
			obj:  rawProfile(map[string]any{"required": false}),
			want: "exactly one of testRef or inline",
		},
		{
			name: "one bad entry among good ones",
			obj:  rawProfile(map[string]any{"testRef": "smoke"}, map[string]any{}),
			want: "exactly one of testRef or inline",
		},
	})
}

// spec.faultWatch takes only a testRef: no inline spec (whose schema would be a
// second copy of BurnInTestSpec in the profile CRD) and no empty name.
func TestProfileFaultWatchTakesOnlyATestRef(t *testing.T) {
	withWatch := func(fw map[string]any) func(ns, name string) *unstructured.Unstructured {
		return func(ns, name string) *unstructured.Unstructured {
			return rawObj("BurnInProfile", ns, name, map[string]any{
				"tests":      []any{map[string]any{"testRef": "smoke"}},
				"faultWatch": fw,
			})
		}
	}
	runCELCases(t, []celCase{
		{name: "testRef", obj: withWatch(map[string]any{"testRef": "watch"})},
		{name: "testRef, optional", obj: withWatch(map[string]any{"testRef": "watch", "required": false})},
		{name: "no testRef", obj: withWatch(map[string]any{"required": true}), want: "testRef"},
		{name: "empty testRef", obj: withWatch(map[string]any{"testRef": ""}), want: "testRef"},
	})
}

func TestProfileListsAreBounded(t *testing.T) {
	sinks := func(n int) []any {
		out := make([]any, n)
		for i := range out {
			out[i] = fmt.Sprintf("sink-%d", i)
		}
		return out
	}
	tests := func(n int) []any {
		out := make([]any, n)
		for i := range out {
			out[i] = map[string]any{"testRef": fmt.Sprintf("t-%d", i)}
		}
		return out
	}
	withSpec := func(spec map[string]any) func(ns, name string) *unstructured.Unstructured {
		return func(ns, name string) *unstructured.Unstructured { return rawObj("BurnInProfile", ns, name, spec) }
	}
	runCELCases(t, []celCase{
		{name: "32 sinks", obj: withSpec(map[string]any{"tests": tests(1), "sinks": sinks(32)})},
		{name: "33 sinks", obj: withSpec(map[string]any{"tests": tests(1), "sinks": sinks(33)}), want: "sinks"},
		{name: "256 tests", obj: withSpec(map[string]any{"tests": tests(256)})},
		{name: "257 tests", obj: withSpec(map[string]any{"tests": tests(257)}), want: "tests"},
	})
}

func TestSinkConfigMatchesItsType(t *testing.T) {
	hook := map[string]any{"url": "https://hooks.example.invalid/burnin"}
	cm := map[string]any{"name": "burnin-results"}
	runCELCases(t, []celCase{
		{name: "webhook", obj: rawSink(map[string]any{"type": "Webhook", "webhook": hook})},
		{name: "plain http webhook", obj: rawSink(map[string]any{"type": "Webhook",
			"webhook": map[string]any{"url": "http://10.0.0.7:8080/hook"}})},
		{name: "configmap", obj: rawSink(map[string]any{"type": "ConfigMap", "configMap": cm})},
		{name: "prometheus carries no config", obj: rawSink(map[string]any{"type": "Prometheus"})},
		{
			name: "webhook type without webhook",
			obj:  rawSink(map[string]any{"type": "Webhook"}),
			want: "type Webhook requires spec.webhook",
		},
		{
			name: "configmap type without configMap",
			obj:  rawSink(map[string]any{"type": "ConfigMap"}),
			want: "type ConfigMap requires spec.configMap",
		},
		{
			name: "configmap type with a stray webhook",
			obj:  rawSink(map[string]any{"type": "ConfigMap", "configMap": cm, "webhook": hook}),
			want: "spec.webhook is only valid for type Webhook",
		},
		{
			name: "prometheus with a configMap",
			obj:  rawSink(map[string]any{"type": "Prometheus", "configMap": cm}),
			want: "spec.configMap is only valid for type ConfigMap",
		},
		{
			name: "webhook url that is not a URL",
			obj:  rawSink(map[string]any{"type": "Webhook", "webhook": map[string]any{"url": "hooks example"}}),
			want: "absolute http or https URL",
		},
		{
			name: "webhook url with another scheme",
			obj:  rawSink(map[string]any{"type": "Webhook", "webhook": map[string]any{"url": "ftp://hooks.example.invalid/x"}}),
			want: "absolute http or https URL",
		},
		{
			name: "webhook url with no host",
			obj:  rawSink(map[string]any{"type": "Webhook", "webhook": map[string]any{"url": "https:///path"}}),
			want: "absolute http or https URL",
		},
		{
			name: "configmap name that is not a DNS subdomain",
			obj:  rawSink(map[string]any{"type": "ConfigMap", "configMap": map[string]any{"name": "Burnin_Results"}}),
			want: "configMap.name",
		},
	})
}

func TestScheduleIsShapedLikeCron(t *testing.T) {
	runCELCases(t, []celCase{
		{name: "five fields", obj: rawSchedule("0 3 * * 0")},
		{name: "steps ranges and names", obj: rawSchedule("*/15 2-4 * JAN-MAR MON-FRI")},
		{name: "question mark", obj: rawSchedule("0 0 1 * ?")},
		{name: "surrounding whitespace", obj: rawSchedule("  0 3 * * 0 ")},
		{name: "tab separated", obj: rawSchedule("0\t3\t*\t*\t0")},
		{name: "descriptor", obj: rawSchedule("@daily")},
		{name: "every", obj: rawSchedule("@every 168h")},
		{name: "every compound", obj: rawSchedule("@every 1h30m")},
		{name: "four fields", obj: rawSchedule("0 3 * *"), want: "5-field cron expression"},
		{name: "six fields", obj: rawSchedule("0 0 3 * * 0"), want: "5-field cron expression"},
		{name: "prose", obj: rawSchedule("every sunday"), want: "5-field cron expression"},
		{name: "unknown descriptor", obj: rawSchedule("@fortnightly"), want: "5-field cron expression"},
		{name: "every with nothing", obj: rawSchedule("@every"), want: "5-field cron expression"},
		// The upstream parser panics on "TZ=x" with no following space, which is
		// why the controller refuses the prefix. The apiserver now refuses it
		// before the manager ever sees it.
		{name: "TZ prefix", obj: rawSchedule("TZ=UTC 0 3 * * 0"), want: "TZ=/CRON_TZ= prefix"},
		{name: "CRON_TZ prefix", obj: rawSchedule("CRON_TZ=UTC 0 3 * * 0"), want: "TZ=/CRON_TZ= prefix"},
		{name: "bare TZ", obj: rawSchedule("TZ=x"), want: "TZ=/CRON_TZ= prefix"},
	})
}

func TestMaxConcurrentNodesIsBounded(t *testing.T) {
	run := func(cap int64) func(ns, name string) *unstructured.Unstructured {
		return func(ns, name string) *unstructured.Unstructured {
			return rawRun(ns, name, map[string]any{"maxConcurrentNodes": cap})
		}
	}
	schedule := func(cap int64) func(ns, name string) *unstructured.Unstructured {
		return func(ns, name string) *unstructured.Unstructured {
			u := rawSchedule("@daily")(ns, name)
			must(unstructured.SetNestedField(u.Object, map[string]any{"maxConcurrentNodes": cap}, "spec", "runTemplate"))
			return u
		}
	}
	runCELCases(t, []celCase{
		{name: "run at the ceiling", obj: run(5000)},
		{name: "run above the ceiling", obj: run(5001), want: "maxConcurrentNodes"},
		{name: "schedule at the ceiling", obj: schedule(5000)},
		{name: "schedule above the ceiling", obj: schedule(5001), want: "maxConcurrentNodes"},
	})
}

// TestRunSpecIsImmutableOnceStarted covers the transition rules on BurnInRun.
// Before status.startedAt exists every field may be edited — the run has pinned
// nothing yet — and after it the fields the verdict is ABOUT are frozen while
// the controls an operator needs mid-run (cancel, suspend, the cap) stay open.
func TestRunSpecIsImmutableOnceStarted(t *testing.T) {
	ns := newNamespace(t)
	ctx := context.Background()

	create(t, runFor(ns, "imm", "acceptance", []string{"node-a"}, nil))

	edit := func(mutate func(*burninv1alpha1.BurnInRun)) error {
		run := getRun(t, ns, "imm")
		mutate(run)
		return admin.Update(ctx, run)
	}

	// Not started: the profile and target may still be corrected.
	if err := edit(func(r *burninv1alpha1.BurnInRun) { r.Spec.ProfileRef = "acceptance-v2" }); err != nil {
		t.Fatalf("editing profileRef BEFORE start was refused: %v", err)
	}
	if err := edit(func(r *burninv1alpha1.BurnInRun) { r.Spec.Target.NodeNames = []string{"node-b"} }); err != nil {
		t.Fatalf("editing target BEFORE start was refused: %v", err)
	}

	started := getRun(t, ns, "imm")
	now := metav1.Now()
	started.Status.StartedAt = &now
	started.Status.Phase = burninv1alpha1.RunRunning
	if err := admin.Status().Update(ctx, started); err != nil {
		t.Fatalf("status update: %v", err)
	}

	refused := []struct {
		name   string
		mutate func(*burninv1alpha1.BurnInRun)
		want   string
	}{
		{"profileRef", func(r *burninv1alpha1.BurnInRun) { r.Spec.ProfileRef = "other" }, "immutable once the run has started"},
		{"target nodeNames", func(r *burninv1alpha1.BurnInRun) { r.Spec.Target.NodeNames = []string{"node-c"} }, "immutable once the run has started"},
		{"target selector", func(r *burninv1alpha1.BurnInRun) {
			r.Spec.Target.NodeSelector = map[string]string{"pool": "gpu"}
		}, "immutable once the run has started"},
		{"baseline", func(r *burninv1alpha1.BurnInRun) { r.Spec.Baseline = boolp(true) }, "spec.baseline and spec.force"},
		{"force", func(r *burninv1alpha1.BurnInRun) { r.Spec.Force = boolp(true) }, "spec.baseline and spec.force"},
	}
	for _, tc := range refused {
		t.Run("refuses "+tc.name, func(t *testing.T) {
			err := edit(tc.mutate)
			if err == nil {
				t.Fatalf("editing %s AFTER start was accepted", tc.name)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Errorf("refused, but not by the immutability rule: %v", err)
			}
		})
	}

	allowed := []struct {
		name   string
		mutate func(*burninv1alpha1.BurnInRun)
	}{
		{"maxConcurrentNodes", func(r *burninv1alpha1.BurnInRun) { r.Spec.MaxConcurrentNodes = int32p(2) }},
		{"suspend", func(r *burninv1alpha1.BurnInRun) { r.Spec.Suspend = boolp(true) }},
		{"deadlineSeconds", func(r *burninv1alpha1.BurnInRun) { r.Spec.DeadlineSeconds = int32p(3600) }},
		{"cancel", func(r *burninv1alpha1.BurnInRun) {
			r.Spec.Cancel = boolp(true)
			r.Spec.CancelReason = "facility power event"
		}},
		// Metadata writes are what the controller itself does mid-run (the plan
		// and terminating annotations, the finalizer), and they must never trip
		// a spec rule.
		{"annotations", func(r *burninv1alpha1.BurnInRun) {
			if r.Annotations == nil {
				r.Annotations = map[string]string{}
			}
			r.Annotations["example.invalid/note"] = "x"
		}},
	}
	for _, tc := range allowed {
		t.Run("allows "+tc.name, func(t *testing.T) {
			if err := edit(tc.mutate); err != nil {
				t.Fatalf("editing %s after start was refused: %v", tc.name, err)
			}
		})
	}
}

// TestRunCompletionConditionsAndSummary drives real runs to Passed and to
// Failed and reads back what a `kubectl wait --for=condition=Complete` and the
// printer columns would see.
func TestRunCompletionConditionsAndSummary(t *testing.T) {
	ns := newNamespace(t)
	a, b := nodeName(t, "sum-a"), nodeName(t, "sum-b")
	newNode(t, a)
	newNode(t, b)

	create(t,
		customTest(ns, "smoke", nil),
		profile(ns, "acceptance", nil, burninv1alpha1.ProfileTest{TestRef: "smoke"}),
		runFor(ns, "passes", "acceptance", []string{a, b}, nil),
	)

	d := newDriver(t, ns)
	d.reconcilerOver(admin)

	// Before the first reconcile nothing has written status, so there is
	// nothing to assert. After one pass the run is in flight and says so.
	if _, err := d.reconcile("passes"); err != nil {
		t.Fatal(err)
	}
	d.playKubelet("passes")
	if _, err := d.reconcile("passes"); err != nil {
		t.Fatal(err)
	}
	mid := getRun(t, ns, "passes")
	if !isTerminalPhase(mid.Status.Phase) {
		if c := apimeta.FindStatusCondition(mid.Status.Conditions, burninv1alpha1.ConditionComplete); c == nil || c.Status != metav1.ConditionFalse {
			t.Errorf("in-flight run: Complete = %+v, want False", c)
		}
		if c := apimeta.FindStatusCondition(mid.Status.Conditions, burninv1alpha1.ConditionSucceeded); c == nil || c.Status != metav1.ConditionUnknown {
			t.Errorf("in-flight run: Succeeded = %+v, want Unknown", c)
		}
	}

	passed := d.run("passes", 40)
	if passed.Status.Phase != burninv1alpha1.RunPassed {
		t.Fatalf("phase = %q, want Passed (%s)", passed.Status.Phase, summarise(passed))
	}
	assertCondition(t, passed, burninv1alpha1.ConditionComplete, metav1.ConditionTrue, "Passed")
	assertCondition(t, passed, burninv1alpha1.ConditionSucceeded, metav1.ConditionTrue, "Passed")
	if passed.Status.NodeCount != 2 {
		t.Errorf("nodeCount = %d, want 2", passed.Status.NodeCount)
	}
	if len(passed.Status.NodeSummaries) != 2 || passed.Status.NodeSummaries[0].Passed != 1 {
		t.Errorf("nodeSummaries = %+v, want one pass on each of two nodes", passed.Status.NodeSummaries)
	}
	if len(passed.Status.FailingTests) != 0 {
		t.Errorf("failingTests = %v on a Passed run", passed.Status.FailingTests)
	}

	// Created only now: two pending runs on the same nodes would contend at
	// admission, which is not what this test is about.
	create(t, runFor(ns, "fails", "acceptance", []string{a, b}, nil))
	d.script("smoke@"+b, script{exitCode: 1, stdout: "result=fail\n"})
	failed := d.run("fails", 40)
	if failed.Status.Phase != burninv1alpha1.RunFailed {
		t.Fatalf("phase = %q, want Failed (%s)", failed.Status.Phase, summarise(failed))
	}
	assertCondition(t, failed, burninv1alpha1.ConditionComplete, metav1.ConditionTrue, "Failed")
	assertCondition(t, failed, burninv1alpha1.ConditionSucceeded, metav1.ConditionFalse, "Failed")
	if want := []string{"smoke/" + b}; fmt.Sprint(failed.Status.FailingTests) != fmt.Sprint(want) {
		t.Errorf("failingTests = %v, want %v", failed.Status.FailingTests, want)
	}
	// The node with a failure sorts first, so a capped list never drops it.
	if s := failed.Status.NodeSummaries; len(s) == 0 || s[0].Name != b || s[0].Failed != 1 {
		t.Errorf("nodeSummaries = %+v, want %s first with one failure", s, b)
	}
}

func assertCondition(t *testing.T, run *burninv1alpha1.BurnInRun, typ string, status metav1.ConditionStatus, reason string) {
	t.Helper()
	c := apimeta.FindStatusCondition(run.Status.Conditions, typ)
	if c == nil {
		t.Errorf("no %s condition; conditions = %+v", typ, run.Status.Conditions)
		return
	}
	if c.Status != status || c.Reason != reason {
		t.Errorf("%s = %s/%s, want %s/%s (%s)", typ, c.Status, c.Reason, status, reason, c.Message)
	}
}

// TestTheBoundedSummaryFitsTheSchemaAtScale writes, through the reconciler's own
// status writer, a run whose results would overflow every bounded field, and
// checks the apiserver accepts it and the summary stays small.
//
// The caps in summary.go and the MaxItems markers on the status are two
// statements of one limit. If they ever disagree in the dangerous direction —
// the controller writing more than the schema admits — the apiserver refuses the
// WHOLE status write, which is a run that can never record its verdict. Only a
// real apiserver can show that, because the fake client enforces no schema.
func TestTheBoundedSummaryFitsTheSchemaAtScale(t *testing.T) {
	ns := newNamespace(t)
	ctx := context.Background()

	const nodes, failingNodes = 700, 40
	create(t, runFor(ns, "wide", "acceptance", []string{"node-a"}, nil))
	run := getRun(t, ns, "wide")
	run.Status.Phase = burninv1alpha1.RunRunning
	run.Status.PriorUnschedulable = map[string]bool{}
	for i := 0; i < nodes; i++ {
		n := fmt.Sprintf("gpu-node-%04d", i)
		run.Status.PriorUnschedulable[n] = false
		phase := burninv1alpha1.RunPassed
		if i%(nodes/failingNodes) == 0 && i/(nodes/failingNodes) < failingNodes {
			phase = burninv1alpha1.RunFailed
		}
		run.Status.Results = append(run.Status.Results, burninv1alpha1.TestResult{
			Name: "smoke", Kind: burninv1alpha1.KindCustom, Scope: burninv1alpha1.ScopeNode,
			Phase: phase, Nodes: []string{n},
		})
	}

	d := newDriver(t, ns)
	r := d.reconcilerOver(admin)
	if err := r.Status().Update(ctx, run); err != nil {
		t.Fatalf("the apiserver refused the controller's own summary: %v", err)
	}

	got := getRun(t, ns, "wide")
	st := got.Status
	if st.NodeCount != nodes {
		t.Errorf("nodeCount = %d, want %d", st.NodeCount, nodes)
	}
	if len(st.NodeSummaries) != 512 || st.NodeSummariesTruncated != nodes-512 {
		t.Errorf("nodeSummaries = %d (+%d truncated), want 512 (+%d)",
			len(st.NodeSummaries), st.NodeSummariesTruncated, nodes-512)
	}
	for i := 0; i < failingNodes; i++ {
		if st.NodeSummaries[i].Failed != 1 {
			t.Errorf("nodeSummaries[%d] = %+v: every node with a failure must sort ahead of the cap", i, st.NodeSummaries[i])
			break
		}
	}
	if len(st.FailingTests) != 32 || st.FailingTestsTruncated != failingNodes-32 {
		t.Errorf("failingTests = %d (+%d truncated), want 32 (+%d)",
			len(st.FailingTests), st.FailingTestsTruncated, failingNodes-32)
	}

	// The summary on its own — what remains once the detail moves out — is a
	// few tens of kilobytes at this scale, nowhere near the object limit.
	summary := st.DeepCopy()
	summary.Results = nil
	summary.PriorUnschedulable = nil
	b, err := json.Marshal(summary)
	if err != nil {
		t.Fatal(err)
	}
	if len(b) > 64<<10 {
		t.Errorf("bounded summary is %d bytes, want under 64 KiB", len(b))
	}
}

// Free-form status messages carry a MaxLength, and the controller clamps to it
// on the way out. Both halves are checked here: a message over the bound
// written straight to the apiserver is refused (the schema really has the
// bound), and the same message written through the reconciler's own status
// writer is accepted, clamped. If the clamp and the marker ever disagree, the
// second half fails — and in production that is a run that cannot record its
// verdict over a long kubelet message.
func TestLongStatusMessagesAreClampedNotRefused(t *testing.T) {
	ns := newNamespace(t)
	ctx := context.Background()
	long := strings.Repeat("é", 9000) // over the bound in characters and in bytes

	withLongMessage := func(name string) *burninv1alpha1.BurnInRun {
		create(t, runFor(ns, name, "acceptance", []string{"node-a"}, nil))
		run := getRun(t, ns, name)
		run.Status.Phase = burninv1alpha1.RunRunning
		run.Status.Results = []burninv1alpha1.TestResult{{
			Name: "smoke", Kind: burninv1alpha1.KindCustom, Scope: burninv1alpha1.ScopeNode,
			Phase: burninv1alpha1.RunError, Nodes: []string{"node-a"}, Message: long,
			Attempts: []burninv1alpha1.TestAttempt{{Attempt: 1, Trigger: burninv1alpha1.AttemptInitial, Message: long}},
		}}
		return run
	}

	if err := admin.Status().Update(ctx, withLongMessage("raw")); err == nil {
		t.Error("apiserver ACCEPTED a result message over the schema's MaxLength")
	} else if !strings.Contains(err.Error(), "Too long") {
		t.Errorf("rejected, but not for length: %v", err)
	}

	r := newDriver(t, ns).reconcilerOver(admin)
	if err := r.Status().Update(ctx, withLongMessage("clamped")); err != nil {
		t.Fatalf("the apiserver refused the controller's own clamped message: %v", err)
	}
	got := getRun(t, ns, "clamped").Status.Results[0]
	if !strings.HasSuffix(got.Message, "(truncated)") || !strings.HasSuffix(got.Attempts[0].Message, "(truncated)") {
		t.Errorf("stored messages were not marked as truncated")
	}

	sink := &burninv1alpha1.BurnInSink{}
	sink.Namespace, sink.Name = ns, "webhook"
	sink.Spec.Type = burninv1alpha1.SinkWebhook
	sink.Spec.Webhook = &burninv1alpha1.WebhookSink{URL: "https://example.invalid/hook"}
	create(t, sink)
	raw := sink.DeepCopy()
	raw.Status.LastError = long
	if err := admin.Status().Update(ctx, raw); err == nil {
		t.Error("apiserver ACCEPTED a sink lastError over the schema's MaxLength")
	}
	sink.Status.LastError = long
	if err := r.Status().Update(ctx, sink); err != nil {
		t.Fatalf("the apiserver refused the controller's own clamped lastError: %v", err)
	}
}
