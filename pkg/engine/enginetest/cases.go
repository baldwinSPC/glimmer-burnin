// Package enginetest is the conformance table for pkg/engine's rules.
//
// Cases is the outcome table: pkg/engine runs every case under both
// dispatchers' wordings, and each dispatcher's own tests run the same cases
// through the function it actually calls (internal/controller's
// attemptOutcome, pkg/localrun's outcome). A dispatcher that stopped routing
// through pkg/engine, or mapped its soak segmentation onto gatesAtEnd
// differently, fails there.
//
// LoopCases is the attempt-loop table: sequences of executions that each
// dispatcher feeds through its real loop (completeAttempt and the operator's
// podLauncher, runTest's containerLauncher), checking the verdict, the
// bookkeeping and every attempt's trigger.
//
// Fake is a scripted Launcher, Ledger and Recorder with no I/O, for testing
// engine.Driver's own sequence in both of the shapes the real launchers take.
package enginetest

import (
	"reflect"
	"strings"
	"testing"

	api "github.com/baldwinSPC/glimmer-burnin/api/v1alpha1"
	"github.com/baldwinSPC/glimmer-burnin/pkg/engine"
	"github.com/baldwinSPC/glimmer-burnin/pkg/runner"
)

// Case is one runner execution and the outcome both dispatchers must reach.
// Phase and the evidence counts never depend on a dispatcher; the message only
// partly does, so MessageHas lists what every wording must contain.
type Case struct {
	Name   string
	Spec   api.BurnInTestSpec
	Result runner.Result
	// Segmented marks one window of a segmented soak: Spec carries a Soak with
	// SegmentSeconds, and gates are deferred to the aggregate.
	Segmented bool

	Phase        api.RunPhase
	Violations   int
	NotEvaluated int
	Applied      int
	Unmeasurable []string
	MessageHas   []string
}

func gte(metric, value string) api.Threshold {
	return api.Threshold{Metric: metric, Comparison: api.GTE, Value: value}
}

func spec(kind api.TestKind, th ...api.Threshold) api.BurnInTestSpec {
	return api.BurnInTestSpec{Kind: kind, Thresholds: th}
}

func segmented(th ...api.Threshold) api.BurnInTestSpec {
	s := spec(api.KindCustom, th...)
	s.Soak = &api.SoakSpec{SegmentSeconds: 900}
	return s
}

// Cases returns a fresh copy of the table, so a test may not mutate another's.
func Cases() []Case {
	return []Case{
		{
			Name:   "exit 0 with no thresholds passes",
			Spec:   spec(api.KindCustom),
			Result: runner.Parse("custom", "tflops=101\n", 0),
			Phase:  api.RunPassed,
		},
		{
			Name:    "exit 0 clearing a gate passes and records the gate applied",
			Spec:    spec(api.KindCustom, gte("tflops", "100")),
			Result:  runner.Parse("custom", "tflops=101\n", 0),
			Phase:   api.RunPassed,
			Applied: 1,
		},
		{
			Name:       "a gate missed fails, keeping the runner's own words",
			Spec:       spec(api.KindCustom, gte("tflops", "100"), gte("memBandwidthGBs", "1")),
			Result:     runner.Parse("custom", "tflops=50\nmemBandwidthGBs=2\nthermal throttling detected\n", 0),
			Phase:      api.RunFailed,
			Violations: 1,
			Applied:    1,
			MessageHas: []string{"tflops", "thermal throttling detected"},
		},
		{
			Name:       "some metrics but a gated one missing still fails closed",
			Spec:       spec(api.KindCustom, gte("eccErrors", "0")),
			Result:     runner.Parse("custom", "tflops=101\n", 0),
			Phase:      api.RunFailed,
			Violations: 1,
		},
		{
			Name:       "exit 0 printing nothing with gates owed is Error, never Failed",
			Spec:       spec(api.KindCustom, gte("tflops", "100")),
			Result:     runner.Result{Verdict: runner.VerdictPass, Message: "CUDA driver version is insufficient"},
			Phase:      api.RunError,
			MessageHas: []string{"[runner said: CUDA driver version is insufficient]"},
		},
		{
			Name:       "a silent exit 0 of a built-in kind with no gates is Error",
			Spec:       spec(api.KindComputeSmoke),
			Result:     runner.Result{Verdict: runner.VerdictPass},
			Phase:      api.RunError,
			MessageHas: []string{runner.SilentPassMessage},
		},
		{
			Name:   "a silent exit 0 of a custom kind with no gates passes",
			Spec:   spec(api.KindCustom),
			Result: runner.Result{Verdict: runner.VerdictPass},
			Phase:  api.RunPassed,
		},
		{
			Name:   "exit 1 fails with no violation to point at",
			Spec:   spec(api.KindCustom, gte("tflops", "100")),
			Result: runner.Parse("custom", "MARKER_FAIL\n", 1),
			Phase:  api.RunFailed,
		},
		{
			Name:   "a declared skip is not subject to the empty-harvest rule",
			Spec:   spec(api.KindCustom, gte("tflops", "100")),
			Result: runner.Parse("custom", "CUSTOM_SKIP no accelerator visible\n", 2),
			Phase:  api.RunSkipped,
		},
		{
			Name:       "an undeclared skip is a crash, not a skip",
			Spec:       spec(api.KindCustom),
			Result:     runner.Parse("custom", "panic: nil map\n/src/main.go:132 +0x1d\n", 2),
			Phase:      api.RunError,
			MessageHas: []string{"UNJUDGED", "[runner said: /src/main.go:132 +0x1d]"},
		},
		{
			Name:   "any other exit is Error",
			Spec:   spec(api.KindCustom),
			Result: runner.Parse("custom", "something broke\n", 3),
			Phase:  api.RunError,
		},
		{
			Name: "unmeasurable declarations survive a pass and relax a RequiredIfMeasurable gate",
			Spec: spec(api.KindCustom, api.Threshold{
				Metric: "eccErrors", Comparison: api.EQ, Value: "0",
				Applicability: api.RequiredIfMeasurable,
			}),
			Result:       runner.Parse("custom", "tflops=101\neccErrors=n/a\n", 0),
			Phase:        api.RunPassed,
			NotEvaluated: 1,
			Unmeasurable: []string{"eccErrors"},
			MessageHas:   []string{"eccErrors"},
		},
		{
			Name:      "a soak window defers its gates to the aggregate",
			Spec:      segmented(gte("tflops", "100")),
			Result:    runner.Parse("custom", "tflops=50\n", 0),
			Segmented: true,
			Phase:     api.RunPassed,
		},
		{
			Name:       "a soak window that printed nothing is still an empty harvest",
			Spec:       segmented(gte("tflops", "100")),
			Result:     runner.Result{Verdict: runner.VerdictPass},
			Segmented:  true,
			Phase:      api.RunError,
			MessageHas: []string{"threshold"},
		},
		{
			Name: "contract-rejected names are counted exactly",
			Spec: spec(api.KindCustom),
			Result: runner.Result{
				Verdict: runner.VerdictPass, Metrics: map[string]string{"tflops": "101"},
				InvalidNames: []string{"a_1", "a_2", "a_3", "a_4", "a_5", "a_6", "a_7", "a_8", "a_9", "a_10"},
			},
			Phase:      api.RunPassed,
			MessageHas: []string{"runner emitted 10 metric name(s) the contract rejects: a_1, a_2", "more]"},
		},
	}
}

// Check asserts one dispatcher's outcome against a case.
func Check(t testing.TB, who string, c Case, phase api.RunPhase, msg string, ev engine.Evidence) {
	t.Helper()
	if phase != c.Phase {
		t.Errorf("%s: phase = %s, want %s (message %q)", who, phase, c.Phase, msg)
	}
	if len(ev.Violations) != c.Violations || len(ev.NotEvaluated) != c.NotEvaluated || len(ev.Applied) != c.Applied {
		t.Errorf("%s: evidence = %d violation(s), %d not-evaluated, %d applied; want %d, %d, %d",
			who, len(ev.Violations), len(ev.NotEvaluated), len(ev.Applied), c.Violations, c.NotEvaluated, c.Applied)
	}
	if len(ev.Unmeasurable) != 0 || len(c.Unmeasurable) != 0 {
		if !reflect.DeepEqual(ev.Unmeasurable, c.Unmeasurable) {
			t.Errorf("%s: unmeasurable = %v, want %v", who, ev.Unmeasurable, c.Unmeasurable)
		}
	}
	for _, want := range c.MessageHas {
		if !strings.Contains(msg, want) {
			t.Errorf("%s: message %q does not contain %q", who, msg, want)
		}
	}
}
