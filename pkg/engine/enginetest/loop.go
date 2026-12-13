package enginetest

import (
	"reflect"
	"strings"
	"testing"

	api "github.com/baldwinSPC/glimmer-burnin/api/v1alpha1"
)

// Execution is one runner execution as a dispatcher sees it: what the runner
// printed and how it exited. Each dispatcher feeds these through its own real
// path — a pod's harvested log, a container's stdout.
type Execution struct {
	Exit   int
	Stdout string
}

// LoopCase is a sequence of executions of one test and where pkg/engine's
// attempt loop must leave it: the verdict, the bookkeeping, and why each
// attempt ran. Both dispatchers run every case through the code they actually
// execute (completeAttempt, runTest), so neither can stop routing through
// engine.Loop without failing here.
type LoopCase struct {
	Name string
	// Spec is the test. Segmented specs carry a Soak with SegmentSeconds; the
	// bare-metal dispatcher segments only with a journal, so its runner gives
	// it one for them.
	Spec       api.BurnInTestSpec
	RetryLimit int32
	Executions []Execution

	Phase             api.RunPhase
	Triggers          []api.AttemptTrigger
	RepeatsCompleted  int32
	ErrorRetries      int32
	SegmentsCompleted int32
	Violations        int
	// MetricsHas are metric=value pairs the settled result must carry.
	MetricsHas map[string]string
	MessageHas []string
}

// Segmented reports whether the case is a segmented soak.
func (c LoopCase) Segmented() bool { return c.Spec.Soak != nil && c.Spec.Soak.SegmentSeconds > 0 }

// Settled is what a dispatcher's loop left on the test's result.
type Settled struct {
	Phase             api.RunPhase
	Message           string
	Triggers          []api.AttemptTrigger
	RepeatsCompleted  int32
	ErrorRetries      int32
	SegmentsCompleted int32
	Violations        int
	Metrics           map[string]string
}

func repeated(n int32, th ...api.Threshold) api.BurnInTestSpec {
	s := spec(api.KindCustom, th...)
	s.RepeatCount = &n
	return s
}

// soak is a half-hour soak in two 15-minute windows, gated on elapsedS, which
// sums across windows: it clears 1800 only if both were counted.
func soak(th ...api.Threshold) api.BurnInTestSpec {
	s := spec(api.KindCustom, th...)
	s.DurationSeconds = 1800
	s.Soak = &api.SoakSpec{SegmentSeconds: 900}
	return s
}

func eq(metric, value string) api.Threshold {
	return api.Threshold{Metric: metric, Comparison: api.EQ, Value: value}
}

var (
	clean   = Execution{Exit: 0, Stdout: "tflops=101\n"}
	window  = Execution{Exit: 0, Stdout: "elapsedS=900\n"}
	broke   = Execution{Exit: 3, Stdout: "something broke\n"}
	initial = api.AttemptInitial
	repeat  = api.AttemptRepeat
	retry   = api.AttemptErrorRetry
	segment = api.AttemptSegment
)

// LoopCases returns a fresh copy of the loop table.
func LoopCases() []LoopCase {
	return []LoopCase{
		{
			Name:             "every repeat must pass, and the last settles Passed",
			Spec:             repeated(3, gte("tflops", "100")),
			Executions:       []Execution{clean, clean, clean},
			Phase:            api.RunPassed,
			Triggers:         []api.AttemptTrigger{initial, repeat, repeat},
			RepeatsCompleted: 3,
		},
		{
			Name:             "a failed repeat settles Failed with the retry budget unspent",
			Spec:             repeated(3, gte("tflops", "100")),
			RetryLimit:       2,
			Executions:       []Execution{clean, {Exit: 0, Stdout: "tflops=50\n"}},
			Phase:            api.RunFailed,
			Triggers:         []api.AttemptTrigger{initial, repeat},
			RepeatsCompleted: 1,
			Violations:       1,
			MessageHas:       []string{"tflops"},
		},
		{
			Name:       "a runner's own exit 1 is never retried",
			Spec:       repeated(1),
			RetryLimit: 2,
			Executions: []Execution{{Exit: 1, Stdout: "MARKER_FAIL\n"}},
			Phase:      api.RunFailed,
			Triggers:   []api.AttemptTrigger{initial},
		},
		{
			Name:       "a skip is neither repeated nor retried",
			Spec:       repeated(3, gte("tflops", "100")),
			RetryLimit: 2,
			Executions: []Execution{{Exit: 2, Stdout: "CUSTOM_SKIP no accelerator visible\n"}},
			Phase:      api.RunSkipped,
			Triggers:   []api.AttemptTrigger{initial},
		},
		{
			Name:             "an Error is retried, consuming no repeat",
			Spec:             repeated(2, gte("tflops", "100")),
			RetryLimit:       1,
			Executions:       []Execution{clean, broke, clean},
			Phase:            api.RunPassed,
			Triggers:         []api.AttemptTrigger{initial, repeat, retry},
			RepeatsCompleted: 2,
			ErrorRetries:     1,
		},
		{
			Name:         "Errors past the budget settle Error",
			Spec:         repeated(1),
			RetryLimit:   1,
			Executions:   []Execution{broke, broke},
			Phase:        api.RunError,
			Triggers:     []api.AttemptTrigger{initial, retry},
			ErrorRetries: 1,
			MessageHas:   []string{"something broke"},
		},
		{
			Name:       "faults counted before an Error fail the test, unretried",
			Spec:       repeated(1, eq("xidEvents", "0")),
			RetryLimit: 2,
			Executions: []Execution{{Exit: 3, Stdout: "xidEvents=3\nwatchdog fired\n"}},
			Phase:      api.RunFailed,
			Triggers:   []api.AttemptTrigger{initial},
			Violations: 1,
			MessageHas: []string{"attempt 1 errored (", "no retry could retract"},
		},
		{
			Name:              "a soak's windows fold, and the gates read the aggregate once",
			Spec:              soak(gte("elapsedS", "1800")),
			Executions:        []Execution{window, window},
			Phase:             api.RunPassed,
			Triggers:          []api.AttemptTrigger{initial, segment},
			RepeatsCompleted:  1,
			SegmentsCompleted: 2,
			MetricsHas:        map[string]string{"elapsedS": "1800"},
			MessageHas:        []string{"2 segment(s) of 900s completed"},
		},
		{
			Name:              "a soak that falls short of its gate fails on the aggregate",
			Spec:              soak(gte("elapsedS", "2000")),
			Executions:        []Execution{window, window},
			Phase:             api.RunFailed,
			Triggers:          []api.AttemptTrigger{initial, segment},
			SegmentsCompleted: 2,
			Violations:        1,
			MessageHas:        []string{"2 segment(s) of 900s completed; ", "elapsedS"},
		},
		{
			Name:              "an errored window is retried at the same index",
			Spec:              soak(gte("elapsedS", "1800")),
			RetryLimit:        1,
			Executions:        []Execution{window, broke, window},
			Phase:             api.RunPassed,
			Triggers:          []api.AttemptTrigger{initial, segment, retry},
			RepeatsCompleted:  1,
			ErrorRetries:      1,
			SegmentsCompleted: 2,
			MetricsHas:        map[string]string{"elapsedS": "1800"},
		},
		{
			// Fail-closed on both paths (#1058): the devices were there and
			// measured, so a later skip means they went away under load.
			Name:              "a skip after the soak measured fails it, keeping what was measured",
			Spec:              soak(gte("elapsedS", "1800")),
			RetryLimit:        1,
			Executions:        []Execution{window, {Exit: 2, Stdout: "CUSTOM_SKIP no accelerator visible\n"}},
			Phase:             api.RunFailed,
			Triggers:          []api.AttemptTrigger{initial, segment},
			SegmentsCompleted: 1,
			MetricsHas:        map[string]string{"elapsedS": "900"},
			MessageHas:        []string{"DevicesLostDuringSoak: segment 2 of 2", "after 1 segment(s)"},
		},
		{
			Name:       "a soak that skips before measuring anything is Skipped",
			Spec:       soak(gte("elapsedS", "1800")),
			RetryLimit: 1,
			Executions: []Execution{{Exit: 2, Stdout: "CUSTOM_SKIP no accelerator visible\n"}},
			Phase:      api.RunSkipped,
			Triggers:   []api.AttemptTrigger{initial},
		},
		{
			Name:              "an Error at the end keeps what the soak measured",
			Spec:              soak(gte("elapsedS", "1800")),
			Executions:        []Execution{window, broke},
			Phase:             api.RunError,
			Triggers:          []api.AttemptTrigger{initial, segment},
			SegmentsCompleted: 1,
			MetricsHas:        map[string]string{"elapsedS": "900"},
			MessageHas:        []string{"something broke"},
		},
	}
}

// CheckLoop asserts one dispatcher's settled result against a loop case.
func CheckLoop(t testing.TB, who string, c LoopCase, got Settled) {
	t.Helper()
	if got.Phase != c.Phase {
		t.Errorf("%s: phase = %s, want %s (message %q)", who, got.Phase, c.Phase, got.Message)
	}
	if !reflect.DeepEqual(got.Triggers, c.Triggers) {
		t.Errorf("%s: triggers = %v, want %v", who, got.Triggers, c.Triggers)
	}
	if got.RepeatsCompleted != c.RepeatsCompleted || got.ErrorRetries != c.ErrorRetries ||
		got.SegmentsCompleted != c.SegmentsCompleted {
		t.Errorf("%s: repeats %d, retries %d, segments %d; want %d, %d, %d", who,
			got.RepeatsCompleted, got.ErrorRetries, got.SegmentsCompleted,
			c.RepeatsCompleted, c.ErrorRetries, c.SegmentsCompleted)
	}
	if got.Violations != c.Violations {
		t.Errorf("%s: %d violation(s), want %d (message %q)", who, got.Violations, c.Violations, got.Message)
	}
	for k, v := range c.MetricsHas {
		if got.Metrics[k] != v {
			t.Errorf("%s: metric %s = %q, want %q (metrics %v)", who, k, got.Metrics[k], v, got.Metrics)
		}
	}
	for _, want := range c.MessageHas {
		if !strings.Contains(got.Message, want) {
			t.Errorf("%s: message %q does not contain %q", who, got.Message, want)
		}
	}
}
