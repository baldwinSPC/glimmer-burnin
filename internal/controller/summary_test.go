package controller

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	burninv1alpha1 "github.com/baldwinSPC/glimmer-burnin/api/v1alpha1"
)

func TestSummarize_CompletionConditionsFollowThePhase(t *testing.T) {
	t0 := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	cases := []struct {
		phase              burninv1alpha1.RunPhase
		complete, succeded metav1.ConditionStatus
		reason             string
	}{
		{"", metav1.ConditionFalse, metav1.ConditionUnknown, "Pending"},
		{burninv1alpha1.RunPending, metav1.ConditionFalse, metav1.ConditionUnknown, "Pending"},
		{burninv1alpha1.RunRunning, metav1.ConditionFalse, metav1.ConditionUnknown, "Running"},
		{burninv1alpha1.RunPassed, metav1.ConditionTrue, metav1.ConditionTrue, "Passed"},
		{burninv1alpha1.RunFailed, metav1.ConditionTrue, metav1.ConditionFalse, "Failed"},
		{burninv1alpha1.RunError, metav1.ConditionTrue, metav1.ConditionFalse, "Error"},
		// Cancelled is finished and is not a success — and not a verdict, which
		// is why the reason is the phase and not a generic "NotSucceeded".
		{burninv1alpha1.RunCancelled, metav1.ConditionTrue, metav1.ConditionFalse, "Cancelled"},
	}
	for _, tc := range cases {
		t.Run(string(tc.phase), func(t *testing.T) {
			run := &burninv1alpha1.BurnInRun{}
			run.Generation = 3
			run.Status.Phase = tc.phase
			summarize(run, t0)
			for typ, want := range map[string]metav1.ConditionStatus{
				burninv1alpha1.ConditionComplete:  tc.complete,
				burninv1alpha1.ConditionSucceeded: tc.succeded,
			} {
				c := apimeta.FindStatusCondition(run.Status.Conditions, typ)
				if c == nil {
					t.Fatalf("no %s condition", typ)
				}
				if c.Status != want || c.Reason != tc.reason || c.ObservedGeneration != 3 {
					t.Errorf("%s = %s/%s gen %d, want %s/%s gen 3", typ, c.Status, c.Reason, c.ObservedGeneration, want, tc.reason)
				}
			}
		})
	}
}

// A condition's lastTransitionTime is the moment its STATUS changed. Rewriting
// it on every status write would make "how long has this run been complete"
// unanswerable, and would make every write a diff.
func TestSummarize_KeepsTransitionTimeUntilTheStatusChanges(t *testing.T) {
	t0 := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	run := &burninv1alpha1.BurnInRun{}
	run.Status.Phase = burninv1alpha1.RunRunning
	summarize(run, t0)
	summarize(run, t0.Add(time.Hour))
	c := apimeta.FindStatusCondition(run.Status.Conditions, burninv1alpha1.ConditionComplete)
	if !c.LastTransitionTime.Time.Equal(t0) {
		t.Errorf("Complete moved to %v while still False; want %v", c.LastTransitionTime, t0)
	}
	run.Status.Phase = burninv1alpha1.RunPassed
	summarize(run, t0.Add(2*time.Hour))
	c = apimeta.FindStatusCondition(run.Status.Conditions, burninv1alpha1.ConditionComplete)
	if !c.LastTransitionTime.Time.Equal(t0.Add(2 * time.Hour)) {
		t.Errorf("Complete transitioned at %v, want %v", c.LastTransitionTime, t0.Add(2*time.Hour))
	}
}

func TestSummarize_CountsPerNodeAndNamesFailures(t *testing.T) {
	run := &burninv1alpha1.BurnInRun{}
	run.Status.Phase = burninv1alpha1.RunRunning
	run.Status.PriorUnschedulable = map[string]bool{"a": false, "b": false, "c": true}
	run.Status.Results = []burninv1alpha1.TestResult{
		{Name: "smoke", Kind: "compute-smoke", Phase: burninv1alpha1.RunPassed, Nodes: []string{"a"}},
		{Name: "smoke", Kind: "compute-smoke", Phase: burninv1alpha1.RunFailed, Nodes: []string{"b"}},
		{Name: "soak", Kind: "thermal-soak", Phase: burninv1alpha1.RunRunning, Nodes: []string{"a"}},
		// A pair counts once on each end, and is named by both.
		{Name: "link", Kind: "nccl", Scope: burninv1alpha1.ScopePair, Phase: burninv1alpha1.RunFailed, Nodes: []string{"a", "b"}},
		{Name: "hh", Kind: "host-health", Phase: burninv1alpha1.RunError, Nodes: []string{"c"}},
		{Name: "dcgm", Kind: "dcgm-diag", Phase: burninv1alpha1.RunSkipped, Nodes: []string{"c"}},
		{Name: "x", Kind: "custom", Phase: burninv1alpha1.RunCancelled, Nodes: []string{"c"}},
		// A synthetic result names no node and must not invent one.
		{Name: burninv1alpha1.SyntheticResultResolve, Phase: burninv1alpha1.RunError},
	}
	summarize(run, time.Now())

	st := run.Status
	if st.NodeCount != 3 {
		t.Errorf("nodeCount = %d, want 3", st.NodeCount)
	}
	got := map[string]burninv1alpha1.NodeSummary{}
	for _, s := range st.NodeSummaries {
		got[s.Name] = s
	}
	want := map[string]burninv1alpha1.NodeSummary{
		"a": {Name: "a", Passed: 1, Failed: 1, Unfinished: 1},
		"b": {Name: "b", Failed: 2},
		"c": {Name: "c", Errored: 1, Skipped: 1, Cancelled: 1},
	}
	for name, w := range want {
		if got[name] != w {
			t.Errorf("node %s = %+v, want %+v", name, got[name], w)
		}
	}
	if fmt.Sprint(st.FailingTests) != fmt.Sprint([]string{"smoke/b", "link/a+b"}) {
		t.Errorf("failingTests = %v", st.FailingTests)
	}

	// Idempotent: a second pass over the same status is the same status.
	before, _ := json.Marshal(run.Status)
	summarize(run, time.Now().Add(time.Hour))
	after, _ := json.Marshal(run.Status)
	if string(before) != string(after) {
		t.Errorf("summarize is not idempotent:\n%s\n%s", before, after)
	}
}

// The issue's sizing case: 500 nodes × 20 tests. Results stay as large as they
// are (that is the part not yet moved), but the summary must not grow with the
// test count, and must stay inside its schema caps.
func TestSummarize_IsBoundedAtFleetScale(t *testing.T) {
	run := &burninv1alpha1.BurnInRun{}
	run.Status.Phase = burninv1alpha1.RunFailed
	for n := 0; n < 2000; n++ {
		node := fmt.Sprintf("gpu-node-%04d.rack-%02d.example.invalid", n, n/40)
		for i := 0; i < 20; i++ {
			phase := burninv1alpha1.RunPassed
			if n%7 == 0 && i == 3 {
				phase = burninv1alpha1.RunFailed
			}
			run.Status.Results = append(run.Status.Results, burninv1alpha1.TestResult{
				Name: fmt.Sprintf("test-%02d", i), Kind: "custom", Phase: phase, Nodes: []string{node},
			})
		}
	}
	summarize(run, time.Now())
	st := run.Status
	if len(st.NodeSummaries) > maxNodeSummaries || len(st.FailingTests) > maxFailingTests {
		t.Fatalf("caps exceeded: %d node summaries, %d failing tests", len(st.NodeSummaries), len(st.FailingTests))
	}
	if int(st.NodeSummariesTruncated)+len(st.NodeSummaries) != 2000 || st.NodeCount != 2000 {
		t.Errorf("node accounting: %d shown + %d truncated, count %d", len(st.NodeSummaries), st.NodeSummariesTruncated, st.NodeCount)
	}
	if int(st.FailingTestsTruncated)+len(st.FailingTests) != 286 {
		t.Errorf("failing accounting: %d shown + %d truncated, want 286", len(st.FailingTests), st.FailingTestsTruncated)
	}
	st.Results = nil
	b, _ := json.Marshal(st)
	if len(b) > 96<<10 {
		t.Errorf("bounded summary is %d bytes at 2000 nodes, want under 96 KiB", len(b))
	}
}

func TestFailingKey_IsClampedToTheSchema(t *testing.T) {
	nodes := make([]string, 40)
	for i := range nodes {
		nodes[i] = strings.Repeat("n", 60) + fmt.Sprint(i)
	}
	if k := failingKey(&burninv1alpha1.TestResult{Name: "nccl-all", Nodes: nodes}); len(k) > maxFailingTestLen {
		t.Errorf("key is %d bytes, schema allows %d", len(k), maxFailingTestLen)
	}
}

func TestStatusWriter_ClampsMessagesToTheSchema(t *testing.T) {
	// A multi-byte rune straddling the cut, so a byte slice would leave
	// invalid UTF-8 in a stored status and a delivered envelope.
	long := strings.Repeat("é", maxStatusMessageLen)
	run := &burninv1alpha1.BurnInRun{}
	run.Status.Results = []burninv1alpha1.TestResult{{
		Name: "smoke", Phase: burninv1alpha1.RunError, Message: long,
		Attempts: []burninv1alpha1.TestAttempt{{Message: long}, {Message: "short"}},
	}}
	sink := &burninv1alpha1.BurnInSink{}
	sink.Status.LastError = long

	w := summarizingStatusWriter{r: &BurnInRunReconciler{}}
	for _, obj := range []client.Object{run, sink} {
		restore, err := w.prepare(context.Background(), obj)
		if err != nil {
			t.Fatal(err)
		}
		restore()
	}

	res := run.Status.Results[0]
	for name, got := range map[string]string{
		"result.message":      res.Message,
		"attempts[0].message": res.Attempts[0].Message,
		"sink lastError":      sink.Status.LastError,
	} {
		if len(got) > maxStatusMessageLen {
			t.Errorf("%s is %d bytes, schema allows %d", name, len(got), maxStatusMessageLen)
		}
		if !utf8.ValidString(got) {
			t.Errorf("%s was cut inside a rune", name)
		}
		if !strings.HasSuffix(got, statusMessageTruncated) {
			t.Errorf("%s does not say it was truncated", name)
		}
		if !strings.HasPrefix(long, strings.TrimSuffix(got, statusMessageTruncated)) {
			t.Errorf("%s is not a prefix of the original", name)
		}
	}
	if res.Attempts[1].Message != "short" {
		t.Errorf("a message under the bound was changed: %q", res.Attempts[1].Message)
	}

	// Idempotent: a second write through the writer changes nothing.
	again := res.Message
	if restore, err := w.prepare(context.Background(), run); err != nil {
		t.Fatal(err)
	} else {
		restore()
	}
	if run.Status.Results[0].Message != again {
		t.Error("clamping a clamped message changed it")
	}
}

func TestClampStatusMessage_LeavesTheBoundItself(t *testing.T) {
	exact := strings.Repeat("x", maxStatusMessageLen)
	if got := clampStatusMessage(exact); got != exact {
		t.Errorf("a message exactly at the bound was cut to %d bytes", len(got))
	}
}
