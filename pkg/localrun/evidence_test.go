package localrun

import (
	"context"
	"strings"
	"testing"
	"time"

	api "github.com/baldwinSPC/glimmer-burnin/api/v1alpha1"
	"github.com/baldwinSPC/glimmer-burnin/pkg/runner"
)

// ─── The evidence rule (mirrors the controller's finalize, #611) ─────────────

func runEvidencePlan(t *testing.T, p Plan, rt *fakeRuntime) Report {
	t.Helper()
	clock := time.Date(2026, 8, 6, 12, 0, 0, 0, time.UTC)
	rep, err := runWithClock(context.Background(), p, rt, Hooks{}, func() time.Time {
		clock = clock.Add(time.Second)
		return clock
	})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	return rep
}

func TestConformance_EvidenceRule(t *testing.T) {
	skip := exits(2, "CUSTOM_SKIP not applicable\n")
	pass := exits(0, "tflops=101\n")

	rows := []struct {
		name     string
		required [2]bool
		steps    []Execution
		minimum  int32
		want     api.RunPhase
	}{
		{"all required skipped judged nothing", [2]bool{true, true}, []Execution{skip, skip}, 0, api.RunSkipped},
		{"one required pass beside a skip passes", [2]bool{true, true}, []Execution{pass, skip}, 0, api.RunPassed},
		{"an optional pass does not rescue a required skip", [2]bool{true, false}, []Execution{skip, pass}, 0, api.RunSkipped},
		{"an optional skip does not hurt a required pass", [2]bool{true, false}, []Execution{pass, skip}, 0, api.RunPassed},
		{"an all-optional profile judged nothing it requires", [2]bool{false, false}, []Execution{pass, pass}, 0, api.RunSkipped},
		{"minimumEvidence 2 with one pass", [2]bool{true, true}, []Execution{pass, skip}, 2, api.RunSkipped},
		{"minimumEvidence 2 with two passes", [2]bool{true, true}, []Execution{pass, pass}, 2, api.RunPassed},
	}
	for _, r := range rows {
		t.Run(r.name, func(t *testing.T) {
			p := Plan{Node: "n1", MinimumEvidence: r.minimum, Tests: []PlannedTest{
				{Name: "a", Spec: testSpec(), Required: r.required[0]},
				{Name: "b", Spec: testSpec(), Required: r.required[1]},
			}}
			rep := runEvidencePlan(t, p, &fakeRuntime{steps: r.steps})
			if rep.Phase != r.want {
				t.Fatalf("phase = %s, want %s (results %+v)", rep.Phase, r.want, rep.Results)
			}
			if got := MissingEvidence(p, rep.Results); got != (r.want == api.RunSkipped) {
				t.Errorf("MissingEvidence = %v, disagrees with the phase", got)
			}
		})
	}
}

// ─── A thresholdless test that printed nothing (mirrors attemptOutcome, #618) ─

func TestConformance_SilentPass(t *testing.T) {
	builtIn := api.BurnInTestSpec{
		Kind:   api.KindComputeSmoke,
		Runner: &api.RunnerSpec{Image: "example.invalid/runner:test"},
	}
	custom := testSpec()
	customStrict := testSpec()
	customStrict.RequireOutput = true

	rows := []struct {
		name   string
		spec   api.BurnInTestSpec
		stdout string
		want   api.RunPhase
	}{
		{"built-in, nothing printed", builtIn, "", api.RunError},
		{"built-in, a non-marker line only", builtIn, "done\n", api.RunError},
		{"built-in, a pass marker", builtIn, "FP4_GEMM_PASS\n", api.RunPassed},
		{"built-in, a metric", builtIn, "tflops=101\n", api.RunPassed},
		{"custom, nothing printed keeps exit-0-is-the-gate", custom, "", api.RunPassed},
		{"custom with requireOutput, nothing printed", customStrict, "", api.RunError},
		{"custom with requireOutput, a pass marker", customStrict, "WIDGET_PASS\n", api.RunPassed},
	}
	for _, r := range rows {
		t.Run(r.name, func(t *testing.T) {
			got := runOne(t, onePlan(PlannedTest{Name: "t", Spec: r.spec, Required: true}, 0),
				&fakeRuntime{steps: []Execution{exits(0, r.stdout)}})
			if got.Phase != r.want {
				t.Fatalf("phase = %s, want %s: %q", got.Phase, r.want, got.Message)
			}
			if r.want == api.RunError && !strings.HasPrefix(got.Message, runner.SilentPassMessage) {
				t.Errorf("message = %q, want the silent-pass explanation", got.Message)
			}
		})
	}
}
