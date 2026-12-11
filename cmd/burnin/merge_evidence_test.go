package main

import (
	"testing"

	api "github.com/baldwinSPC/glimmer-burnin/api/v1alpha1"
	"github.com/baldwinSPC/glimmer-burnin/pkg/localrun"
)

// The merged verdict applies the operator's evidence rule (#611): required
// tests decide, optional ones never do, and a collective with fewer than
// minimumEvidence required passes judged nothing.

func skippedRes(name string) localrun.TestResult {
	return localrun.TestResult{
		Name: name, Kind: "nccl", Scope: api.ScopeGroup, Phase: api.RunSkipped,
		Attempts: []localrun.Attempt{{Attempt: 1, Phase: api.RunSkipped, ExitCode: 2}},
	}
}

func failedRes(name string) localrun.TestResult {
	return localrun.TestResult{
		Name: name, Kind: "nccl", Scope: api.ScopeGroup, Phase: api.RunFailed,
		Attempts: []localrun.Attempt{{Attempt: 1, Phase: api.RunFailed, ExitCode: 1}},
	}
}

func TestMergeEvidenceRule(t *testing.T) {
	bw := map[string]string{"busBandwidthGBs": "97.2"}
	rows := []struct {
		name     string
		results  []localrun.TestResult
		required map[string]bool // nil: a record written before Required existed
		minimum  int32
		phase    api.RunPhase
		exit     int
	}{
		{"all required skipped", []localrun.TestResult{skippedRes("a"), skippedRes("b")},
			map[string]bool{"a": true, "b": true}, 0, api.RunSkipped, exitNothingJudged},
		{"one required pass beside a skip", []localrun.TestResult{passed("a", bw), skippedRes("b")},
			map[string]bool{"a": true, "b": true}, 0, api.RunPassed, exitPass},
		{"an optional pass does not rescue a required skip", []localrun.TestResult{skippedRes("a"), passed("b", bw)},
			map[string]bool{"a": true, "b": false}, 0, api.RunSkipped, exitNothingJudged},
		{"an optional failure does not fail the run", []localrun.TestResult{passed("a", bw), failedRes("b")},
			map[string]bool{"a": true, "b": false}, 0, api.RunPassed, exitPass},
		{"a required failure still decides", []localrun.TestResult{skippedRes("a"), failedRes("b")},
			map[string]bool{"a": true, "b": true}, 0, api.RunFailed, exitFail},
		{"minimumEvidence 2 with one pass", []localrun.TestResult{passed("a", bw), skippedRes("b")},
			map[string]bool{"a": true, "b": true}, 2, api.RunSkipped, exitNothingJudged},
		{"minimumEvidence 2 with two passes", []localrun.TestResult{passed("a", bw), passed("b", bw)},
			map[string]bool{"a": true, "b": true}, 2, api.RunPassed, exitPass},
		{"a legacy record treats every test as required", []localrun.TestResult{passed("a", bw), skippedRes("b")},
			nil, 0, api.RunPassed, exitPass},
	}
	for _, r := range rows {
		t.Run(r.name, func(t *testing.T) {
			records := []rankRecord{
				rankRec(0, 2, "spark-a", r.results...),
				rankRec(1, 2, "spark-b", r.results...),
			}
			for i := range records {
				records[i].Required = r.required
				records[i].MinimumEvidence = r.minimum
			}
			rep, _, err := mergeRanks(records, 2)
			if err != nil {
				t.Fatalf("mergeRanks: %v", err)
			}
			if rep.Phase != r.phase {
				t.Errorf("phase = %s, want %s (results %+v)", rep.Phase, r.phase, rep.Results)
			}
			if got := codeFor(rep, requiredPlan(records)); got != r.exit {
				t.Errorf("exit = %d, want %d — the exit code and the merged phase must read the same rule", got, r.exit)
			}
		})
	}
}

// The floor is the highest any rank recorded: ranks that disagree ran different
// profiles, and the stricter bar is the one that cannot certify by accident.
func TestRequiredPlanTakesTheHighestMinimumEvidence(t *testing.T) {
	records := []rankRecord{rankRec(0, 2, "a", passed("x", nil)), rankRec(1, 2, "b", passed("x", nil))}
	records[0].MinimumEvidence = 1
	records[1].MinimumEvidence = 3
	if got := requiredPlan(records).MinimumEvidence; got != 3 {
		t.Errorf("MinimumEvidence = %d, want 3", got)
	}
}
