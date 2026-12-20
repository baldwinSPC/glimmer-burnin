package envtest

import (
	"context"
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	burninv1alpha1 "github.com/baldwinSPC/glimmer-burnin/api/v1alpha1"
)

// The heartbeat bound is a CEL rule, which the fake client never evaluates: a
// bound shorter than a runner's own heartbeat interval would condemn healthy
// executions, so the apiserver must refuse one, and must still accept 0 (off).
func TestApiserverBoundsTheHeartbeatTimeout(t *testing.T) {
	ns := newNamespace(t)
	ctx := context.Background()

	err := admin.Create(ctx, rawTest(ns, "too-short", map[string]any{"heartbeatTimeoutSeconds": int64(30)}))
	if err == nil {
		t.Fatal("apiserver accepted heartbeatTimeoutSeconds: 30, which would fire on a healthy CUDA soak")
	}
	if !strings.Contains(err.Error(), "heartbeatTimeoutSeconds") {
		t.Errorf("rejected, but not for the heartbeat bound: %v", err)
	}
	for name, v := range map[string]int64{"off": 0, "two-minutes": 120} {
		if err := admin.Create(ctx, rawTest(ns, name, map[string]any{"heartbeatTimeoutSeconds": v})); err != nil {
			t.Errorf("apiserver refused heartbeatTimeoutSeconds: %d: %v", v, err)
		}
	}
	err = admin.Create(ctx, rawTest(ns, "budget", map[string]any{
		"durationSeconds": int64(3600),
		"soak":            map[string]any{"segmentSeconds": int64(900), "maxInterruptions": int64(-1)},
	}))
	if err == nil || !strings.Contains(err.Error(), "maxInterruptions") {
		t.Errorf("apiserver did not refuse a negative interruption budget: %v", err)
	}
}

// The continuity block is status the controller writes once per attempt; a
// schema that pruned it would silently erase the record of every gap.
func TestSoakContinuitySurvivesTheApiserver(t *testing.T) {
	ns := newNamespace(t)
	ctx := context.Background()

	create(t, runFor(ns, "continuity", "nothing", []string{"node-a"}, nil))
	got := getRun(t, ns, "continuity")
	ended := metav1.Now()
	got.Status.Phase = burninv1alpha1.RunRunning
	got.Status.Results = []burninv1alpha1.TestResult{{
		Name:              "soak",
		Kind:              burninv1alpha1.KindThermalSoak,
		Scope:             burninv1alpha1.ScopeNode,
		Phase:             burninv1alpha1.RunRunning,
		Nodes:             []string{"node-a"},
		SegmentsRequired:  4,
		SegmentsCompleted: 2,
		Continuity: &burninv1alpha1.SoakContinuity{
			Interruptions:     1,
			LastInterruption:  "HeartbeatLost: the runner's heartbeat (snapshotSeq=9) has not advanced",
			LoadSeconds:       2700,
			MaxLoadGapSeconds: 1800,
			LoadDutyPct:       "60.0",
			LastLoadEndedAt:   &ended,
		},
	}}
	if err := admin.Status().Update(ctx, got); err != nil {
		t.Fatalf("the apiserver refused a soak's continuity: %v", err)
	}
	c := getRun(t, ns, "continuity").Status.Results[0].Continuity
	if c == nil || c.Interruptions != 1 || c.MaxLoadGapSeconds != 1800 || c.LoadDutyPct != "60.0" ||
		c.LastLoadEndedAt == nil || !strings.HasPrefix(c.LastInterruption, "HeartbeatLost:") {
		t.Errorf("continuity did not survive the round trip: %+v", c)
	}
}

// spec.deadlineGraceSeconds sizes every pod deadline of the test, so the
// apiserver refuses a negative grace and one above the hour ceiling, and
// accepts the bounds themselves.
func TestApiserverBoundsTheDeadlineGrace(t *testing.T) {
	ns := newNamespace(t)
	ctx := context.Background()

	for name, v := range map[string]int64{"negative": -1, "over-an-hour": 3601} {
		err := admin.Create(ctx, rawTest(ns, name, map[string]any{"deadlineGraceSeconds": v}))
		if err == nil {
			t.Errorf("apiserver accepted deadlineGraceSeconds: %d", v)
			continue
		}
		if !strings.Contains(err.Error(), "deadlineGraceSeconds") {
			t.Errorf("deadlineGraceSeconds %d rejected, but not for the grace bound: %v", v, err)
		}
	}
	for name, v := range map[string]int64{"zero": 0, "ceiling": 3600} {
		if err := admin.Create(ctx, rawTest(ns, name, map[string]any{"deadlineGraceSeconds": v})); err != nil {
			t.Errorf("apiserver refused deadlineGraceSeconds: %d: %v", v, err)
		}
	}
}
