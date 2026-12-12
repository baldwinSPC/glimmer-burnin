package localrun

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	api "github.com/baldwinSPC/glimmer-burnin/api/v1alpha1"
	"github.com/baldwinSPC/glimmer-burnin/pkg/runner"
)

// ─── Mixed-load stages under burnin run (#966) ────────────────────────────────

// barrierRuntime holds every container until `want` of them are running at
// once, so a stage run one member after another times out instead of passing.
type barrierRuntime struct {
	want int
	exit func(spec RunSpec) Execution

	mu      sync.Mutex
	running int
	specs   []RunSpec
	all     chan struct{}
}

func newBarrier(want int, exit func(RunSpec) Execution) *barrierRuntime {
	return &barrierRuntime{want: want, exit: exit, all: make(chan struct{})}
}

func (b *barrierRuntime) Name() string { return "fake" }

func (b *barrierRuntime) Run(ctx context.Context, spec RunSpec) (Execution, error) {
	b.mu.Lock()
	b.specs = append(b.specs, spec)
	b.running++
	if b.running == b.want {
		close(b.all)
	}
	b.mu.Unlock()
	select {
	case <-b.all:
	case <-time.After(5 * time.Second):
		return Execution{}, fmt.Errorf("container %s ran alone: its stage partners never started beside it", spec.Image)
	case <-ctx.Done():
		return Execution{}, ctx.Err()
	}
	if b.exit != nil {
		return b.exit(spec), nil
	}
	return exits(0, "tflops=101\n"), nil
}

// lockedClock is a fake clock several members may read at once.
type lockedClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *lockedClock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(time.Second)
	return c.t
}

func stageMember(name string, duration int32) PlannedTest {
	spec := testSpec()
	spec.Runner = &api.RunnerSpec{Image: "example.invalid/" + name + ":test"}
	spec.DurationSeconds = duration
	return PlannedTest{Name: name, Required: true, Spec: spec, Stage: "mix"}
}

func stagePlan(tests ...PlannedTest) Plan {
	return Plan{Node: "n1", Tests: tests, RetryOnErrorLimit: 2}
}

func TestStage_MembersRunTogetherForTheLongestWindow(t *testing.T) {
	rt := newBarrier(2, nil)
	clock := &lockedClock{t: time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)}
	var mu sync.Mutex
	var attempts []string
	h := Hooks{OnAttempt: func(test string, _ int32, _ runner.Result) {
		mu.Lock()
		defer mu.Unlock()
		attempts = append(attempts, test)
	}}
	rep, err := runWithClock(context.Background(), stagePlan(stageMember("gpu", 300), stageMember("mem", 900)), rt, h, clock.now)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if rep.Phase != api.RunPassed {
		t.Fatalf("phase = %s, want Passed: %+v", rep.Phase, rep.Results)
	}
	for _, s := range rt.specs {
		if got := s.Env["BURNIN_DURATION_SECONDS"]; got != "900" {
			t.Errorf("a member ran for %s s; every member runs for the stage's longest window, 900", got)
		}
	}
	if len(rep.Stages) != 1 {
		t.Fatalf("stages = %+v, want one", rep.Stages)
	}
	st := rep.Stages[0]
	if st.Name != "mix" || st.Node != "n1" || st.Phase != api.RunPassed || st.WindowSeconds != 900 ||
		st.OverlapSeconds <= 0 || st.OverlapStartedAt == nil || len(st.Tests) != 2 {
		t.Errorf("stage = %+v, want Passed over both members with a measured overlap", st)
	}
	if len(attempts) != 2 {
		t.Errorf("OnAttempt fired %d times, want once per member", len(attempts))
	}
	if rep.Results[0].Name != "gpu" || rep.Results[1].Name != "mem" {
		t.Errorf("results are not in plan order: %s, %s", rep.Results[0].Name, rep.Results[1].Name)
	}
}

// A member is never retried: its retry would run alone, and a pass from that
// window would count toward a combined load the host never carried.
func TestStage_AMemberErrorIsNotRetriedAndErrorsTheStage(t *testing.T) {
	rt := newBarrier(2, func(s RunSpec) Execution {
		if s.Image == "example.invalid/mem:test" {
			return exits(3, "something broke\n")
		}
		return exits(0, "tflops=101\n")
	})
	clock := &lockedClock{t: time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)}
	rep, err := runWithClock(context.Background(), stagePlan(stageMember("gpu", 300), stageMember("mem", 300)), rt, Hooks{}, clock.now)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if len(rt.specs) != 2 {
		t.Errorf("%d containers ran; a stage member that errors is not retried", len(rt.specs))
	}
	if rep.Phase != api.RunError || rep.Stages[0].Phase != api.RunError ||
		!strings.Contains(rep.Stages[0].Message, `"mem"`) {
		t.Errorf("run %s, stage %+v; want both Error, naming the member", rep.Phase, rep.Stages[0])
	}
}

// The operator's refusals apply before any container starts.
func TestStage_RefusedBeforeAnythingRuns(t *testing.T) {
	soak := stageMember("soak", 3600)
	soak.Spec.Soak = &api.SoakSpec{SegmentSeconds: 900}
	rt := &fakeRuntime{}
	_, err := runWithClock(context.Background(), stagePlan(stageMember("gpu", 300), soak), rt, Hooks{}, time.Now)
	if err == nil || !strings.Contains(err.Error(), "segmented soak") {
		t.Fatalf("a segmented member must be refused, got %v", err)
	}
	if rt.calls != 0 {
		t.Errorf("%d containers ran before the refusal", rt.calls)
	}
}

// stageJournal is a memJournal that can hold a stage in flight.
type stageJournal struct {
	memJournal
	mu       sync.Mutex
	inStage  []InFlight
	settleCt int
}

func (j *stageJournal) StageMemberStarting(f InFlight) error {
	j.mu.Lock()
	defer j.mu.Unlock()
	if f.Container == "" {
		return fmt.Errorf("member %s started with no container name; a resume could not stop it", f.Test)
	}
	j.inStage = append(j.inStage, f)
	return nil
}

func (j *stageJournal) StageSettled(rs []TestResult) error {
	j.mu.Lock()
	defer j.mu.Unlock()
	j.settleCt++
	j.settled = append(j.settled, rs...)
	j.inStage = nil
	return nil
}

func TestStage_JournalRecordsEveryMemberInFlightAndSettlesThemTogether(t *testing.T) {
	j := &stageJournal{}
	var seen []string
	rec := &recordingStageJournal{stageJournal: j, onStart: func(f InFlight) { seen = append(seen, f.Test) }}
	clock := &lockedClock{t: time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)}
	rep, err := RunWithOptions(context.Background(), stagePlan(stageMember("gpu", 300), stageMember("mem", 300)),
		newBarrier(2, nil), Hooks{}, Options{Journal: rec, Clock: clock.now})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if rep.Phase != api.RunPassed {
		t.Fatalf("phase = %s", rep.Phase)
	}
	if len(seen) != 2 {
		t.Errorf("in flight together: %v, want both members", seen)
	}
	if j.settleCt != 1 || len(j.settled) != 2 || j.inStage != nil {
		t.Errorf("settled %d time(s) with %d results, in flight %v; want one settle of both and nothing in flight",
			j.settleCt, len(j.settled), j.inStage)
	}
}

type recordingStageJournal struct {
	*stageJournal
	onStart func(InFlight)
	mu      sync.Mutex
}

func (r *recordingStageJournal) StageMemberStarting(f InFlight) error {
	r.mu.Lock()
	r.onStart(f)
	r.mu.Unlock()
	return r.stageJournal.StageMemberStarting(f)
}

// A stage that was running when the session ended is not run again in part:
// its combined window went with that session. Every member it had in flight is
// Error, charged as the interruption, and nothing is started.
func TestStage_ResumeChargesAnInterruptedStageAndRunsNothing(t *testing.T) {
	j := &stageJournal{}
	rt := &fakeRuntime{}
	at := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	clock := &lockedClock{t: at}
	rep, err := RunWithOptions(context.Background(), stagePlan(stageMember("gpu", 300), stageMember("mem", 300)),
		rt, Hooks{}, Options{Journal: j, Clock: clock.now, Resume: &Resume{
			StartedAt:     at,
			StageInFlight: []InFlight{{Test: "gpu", Attempt: 1, Container: "c1", StartedAt: at}},
			Cause:         HostInterruptedCause + ": the host rebooted",
		}})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if rt.calls != 0 {
		t.Errorf("%d containers ran; an interrupted stage is not run again in part", rt.calls)
	}
	if rep.Phase != api.RunError || rep.Stages[0].Phase != api.RunError {
		t.Errorf("run %s, stage %s; want both Error", rep.Phase, rep.Stages[0].Phase)
	}
	for _, r := range rep.Results {
		if r.Phase != api.RunError || !strings.Contains(r.Message, HostInterruptedCause) {
			t.Errorf("%s: %s %q, want an Error charged as the interruption", r.Name, r.Phase, r.Message)
		}
	}
	if j.settleCt != 1 {
		t.Errorf("the interrupted stage settled %d times, want once", j.settleCt)
	}
}

// A journal that cannot hold several members in flight cannot run a stage:
// a resume would stop one container and leave its partners burning.
func TestStage_RefusedUnderAJournalThatCannotHoldIt(t *testing.T) {
	rt := &fakeRuntime{}
	_, err := RunWithOptions(context.Background(), stagePlan(stageMember("gpu", 300), stageMember("mem", 300)),
		rt, Hooks{}, Options{Journal: &memJournal{}, Clock: time.Now})
	if err == nil || !strings.Contains(err.Error(), "journal") {
		t.Fatalf("want a refusal naming the journal, got %v", err)
	}
	if rt.calls != 0 {
		t.Errorf("%d containers ran", rt.calls)
	}
}
