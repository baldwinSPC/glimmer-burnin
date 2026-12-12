//go:build unix

package localrun

import (
	"context"
	"strings"
	"testing"
	"time"

	api "github.com/baldwinSPC/glimmer-burnin/api/v1alpha1"
)

// `burnin run` applies the operator's watchdog: a runner whose heartbeat stops
// is stopped and recorded as an Error leading with HeartbeatLost — not left to
// burn until its deadline.
func TestCLI_AHeartbeatThatStopsStopsTheContainer(t *testing.T) {
	s := newStubRuntime(t, 0, false)
	t.Setenv("STUB_HEARTBEAT", "once")
	out, err := s.rt.Run(context.Background(), RunSpec{
		Image: "stub:1", Timeout: time.Minute, HeartbeatTimeout: 300 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if !out.HeartbeatLost || out.ExitCode != -1 || out.TimedOut {
		t.Fatalf("HeartbeatLost=%v ExitCode=%d TimedOut=%v, want a heartbeat kill", out.HeartbeatLost, out.ExitCode, out.TimedOut)
	}
	if !strings.HasPrefix(out.Stderr, "HeartbeatLost:") {
		t.Errorf("Stderr = %q, want the cause first", out.Stderr)
	}
	if got := s.running(t); len(got) != 0 {
		t.Errorf("still running after the heartbeat kill: %q", got)
	}
}

func TestCLI_AnAdvancingHeartbeatRunsToTheEnd(t *testing.T) {
	s := newStubRuntime(t, 20, false) // a second of 50 ms ticks
	t.Setenv("STUB_HEARTBEAT", "tick")
	out, err := s.rt.Run(context.Background(), RunSpec{
		Image: "stub:1", Timeout: time.Minute, HeartbeatTimeout: 300 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if out.HeartbeatLost || out.ExitCode != 0 {
		t.Fatalf("HeartbeatLost=%v ExitCode=%d, want the runner's own clean exit", out.HeartbeatLost, out.ExitCode)
	}
}

func TestCLI_ARunnerWithoutAHeartbeatIsNeverJudged(t *testing.T) {
	s := newStubRuntime(t, 20, false)
	out, err := s.rt.Run(context.Background(), RunSpec{
		Image: "stub:1", Timeout: time.Minute, HeartbeatTimeout: 100 * time.Millisecond,
	})
	if err != nil || out.HeartbeatLost || out.ExitCode != 0 {
		t.Fatalf("err=%v HeartbeatLost=%v ExitCode=%d, want a clean exit", err, out.HeartbeatLost, out.ExitCode)
	}
}

// A pipe splits lines anywhere; only complete lines count.
func TestHeartbeatWatch_ReadsOnlyCompleteLines(t *testing.T) {
	clock := time.Unix(1750000000, 0)
	w := newHeartbeatWatch(time.Minute, "thermal-soak", func() time.Time { return clock })
	w.observe([]byte("snapshot_s"))
	if w.armed {
		t.Fatal("armed on half a line")
	}
	w.observe([]byte("eq=4\npeak_"))
	if !w.armed || w.value != "snapshotSeq=4" {
		t.Fatalf("armed=%v value=%q, want snapshotSeq=4", w.armed, w.value)
	}
	clock = clock.Add(59 * time.Second)
	if w.check() {
		t.Fatal("fired inside the bound")
	}
	w.observe([]byte("temp_c=70\nsnapshot_seq=4\n")) // repeated, not advanced
	clock = clock.Add(2 * time.Second)
	if !w.check() || !strings.HasPrefix(w.lost(), "HeartbeatLost:") {
		t.Fatalf("did not fire on a heartbeat repeated past the bound: %q", w.lost())
	}
}

// Conformance with the operator: a heartbeat kill is a retryable Error whose
// message leads with the cause, and the runner's last words follow it.
func TestConformance_AHeartbeatKillIsARetriedErrorLedByItsCause(t *testing.T) {
	hung := Execution{
		ExitCode: -1, HeartbeatLost: true,
		Stdout: "snapshot_seq=3\nstill going\n",
		Stderr: "HeartbeatLost: the runner's heartbeat (snapshotSeq=3) has not advanced for 16m0s",
	}
	rt := &fakeRuntime{steps: []Execution{hung, exits(0, "tflops=101\n")}}
	got := runOne(t, onePlan(PlannedTest{Name: "t", Spec: testSpec(), Required: true}, 1), rt)
	if got.Phase != api.RunPassed || len(got.Attempts) != 2 {
		t.Fatalf("phase %s after %d attempt(s), want the hang retried and the retry to pass", got.Phase, len(got.Attempts))
	}
	first := got.Attempts[0]
	if first.Phase != api.RunError || !strings.HasPrefix(first.Message, "HeartbeatLost:") ||
		!strings.Contains(first.Message, "still going") {
		t.Errorf("first attempt %s %q, want an Error led by HeartbeatLost with the runner's words after", first.Phase, first.Message)
	}
	if rt.specs[0].HeartbeatTimeout != 15*time.Minute {
		t.Errorf("RunSpec.HeartbeatTimeout = %s, want the operator's default bound", rt.specs[0].HeartbeatTimeout)
	}
}
