package localrun

import (
	"context"
	"fmt"
	"sync"
	"time"

	api "github.com/baldwinSPC/glimmer-burnin/api/v1alpha1"
	"github.com/baldwinSPC/glimmer-burnin/pkg/plan"
	"github.com/baldwinSPC/glimmer-burnin/pkg/runner"
)

// ─── Mixed-load stages on one host ────────────────────────────────────────────
//
// Profile entries that share a `stage` name run CONCURRENTLY: every member's
// container is started together and the host is held under all of their loads
// for one combined window, as the operator holds a node. Each member is judged
// on its own thresholds, through the same runTest every other test goes
// through; Report.Stages folds them, per stage, with the operator's fold
// (plan.FoldStage), and a required stage that folds to Error makes the run
// Error.
//
// The rules are the operator's, from pkg/plan: members are adjacent, at least
// two, Node scope, on the node (no redfish), neither segmented nor repeated,
// and every member that honours a duration runs for the longest one. A member
// is never retried: by the time its Error is seen its partners have usually
// finished, so a retry would run it alone and a pass from that window would
// count toward a combined load the host never carried.
//
// Nothing here sizes the members against the host. Containers on one host do
// not reserve devices the way the kubelet's pods do: two members asking for
// every GPU both get every GPU, which is the combined load the stage asked for.

// StageJournal is the journal a stage needs. A stage's members are in flight
// TOGETHER, so a resume must know every container to stop, not one; and they
// settle together, so a resume never finds half a stage settled and runs the
// other half alone.
type StageJournal interface {
	Journal
	// StageMemberStarting records one member's attempt before its container
	// starts. It may be called from several goroutines at once.
	StageMemberStarting(InFlight) error
	// StageSettled records every member's verdict at once, and clears the
	// stage's in-flight attempts.
	StageSettled([]TestResult) error
}

// memberJournal is what a stage member's runTest sees as its journal: its
// attempt's start goes to the stage's in-flight set, and nothing else is
// recorded until the whole stage settles.
type memberJournal struct{ sj StageJournal }

func (m memberJournal) AttemptStarting(f InFlight) error { return m.sj.StageMemberStarting(f) }

func (m memberJournal) AttemptRecorded(r TestResult) error {
	// Unreachable while members are neither retried, repeated nor segmented;
	// refused rather than dropped if that ever changes, because an attempt a
	// resume cannot see is one it would run again under a different window.
	return fmt.Errorf("stage member %s recorded progress before its stage settled; a stage member runs one attempt", r.Name)
}

func (m memberJournal) TestSettled(r TestResult) error {
	return fmt.Errorf("stage member %s settled on its own; a stage settles as a whole", r.Name)
}

// lockedHooks serialises the hooks a stage's members call from their own
// goroutines: a caller's hooks write to one terminal and one results
// directory, and were written for one test at a time.
func lockedHooks(h Hooks) Hooks {
	var mu sync.Mutex
	out := h
	if f := h.OnAttempt; f != nil {
		out.OnAttempt = func(test string, attempt int32, res runner.Result) {
			mu.Lock()
			defer mu.Unlock()
			f(test, attempt, res)
		}
	}
	if f := h.OnCheckpoint; f != nil {
		out.OnCheckpoint = func(c Checkpoint) {
			mu.Lock()
			defer mu.Unlock()
			f(c)
		}
	}
	// OnTestStart and OnTestComplete are called by runStage itself, from one
	// goroutine.
	out.OnTestStart, out.OnTestComplete = nil, nil
	return out
}

// runStage runs one stage's members together and returns their results in plan
// order. h.OnTestStart has already fired for each; the caller fires
// OnTestComplete.
func runStage(
	ctx context.Context,
	p Plan,
	members []PlannedTest,
	rt ContainerRuntime,
	h Hooks,
	now Clock,
	runStarted time.Time,
	o Options,
	settled map[string]TestResult,
) ([]TestResult, error) {
	out := make([]TestResult, len(members))
	done := 0
	for i, t := range members {
		if r, ok := settled[t.Name]; ok {
			out[i] = r
			done++
		}
	}
	if done == len(members) {
		return out, nil
	}

	var sj StageJournal
	if o.Journal != nil {
		var ok bool
		if sj, ok = o.Journal.(StageJournal); !ok {
			return nil, fmt.Errorf("stage %q: this run's journal cannot record a stage's members in flight together, "+
				"so a resume could not stop them all; no stage runs under it", members[0].Stage)
		}
	}

	// A stage that was running when an earlier session ended. Its combined
	// window is gone with that session, and running the members again now
	// would be a second window the first one's partial results are not part
	// of — so every member that had not settled is an Error, charged as the
	// interruption it was, and the stage folds to Error with them.
	if r := o.Resume; r != nil && (done > 0 || stageInFlight(r.StageInFlight, members)) {
		cause := HostInterruptedCause + ": the session running this stage ended"
		if r.Cause != "" {
			cause = r.Cause
		}
		pp := p
		pp.RetryOnErrorLimit = 0
		for i, t := range members {
			if _, ok := settled[t.Name]; ok {
				continue
			}
			if f := inFlightFor(r.StageInFlight, t.Name); f != nil {
				mo := o
				mo.Journal, mo.Resume = nil, &Resume{Cause: cause}
				res, err := runTest(ctx, pp, t, rt, h, now, runStarted, mo, nil, f)
				if err != nil {
					return nil, err
				}
				out[i] = res
				continue
			}
			at := now()
			out[i] = TestResult{
				Name: t.Name, Kind: string(t.Spec.Kind), Scope: scopeOf(t.Spec), Phase: api.RunError,
				Nodes: NodesFor(p, t), VariantAxes: plan.CopyAxes(t.Axes), StartedAt: at, FinishedAt: at,
				RepeatsRequired: repeatCount(t.Spec),
				Message:         cause + "; this stage member had not started, and a stage is not run again in part",
			}
		}
		if sj != nil {
			if err := sj.StageSettled(copyResults(out)); err != nil {
				return nil, fmt.Errorf("journal: %w", err)
			}
		}
		return out, nil
	}

	pp := p
	pp.RetryOnErrorLimit = 0
	mo := o
	mo.Resume = nil
	if sj != nil {
		mo.Journal = memberJournal{sj: sj}
	}
	mh := lockedHooks(h)

	errs := make([]error, len(members))
	var wg sync.WaitGroup
	for i := range members {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			out[i], errs[i] = runTest(ctx, pp, members[i], rt, mh, now, runStarted, mo, nil, nil)
		}(i)
	}
	wg.Wait()
	for _, err := range errs {
		if err != nil {
			return nil, err
		}
	}
	if sj != nil {
		if err := sj.StageSettled(copyResults(out)); err != nil {
			return nil, fmt.Errorf("journal: %w", err)
		}
	}
	return out, nil
}

func stageInFlight(flights []InFlight, members []PlannedTest) bool {
	for _, t := range members {
		if inFlightFor(flights, t.Name) != nil {
			return true
		}
	}
	return false
}

func inFlightFor(flights []InFlight, name string) *InFlight {
	for i := range flights {
		if flights[i].Test == name {
			f := flights[i]
			return &f
		}
	}
	return nil
}

func copyResults(rs []TestResult) []TestResult {
	out := make([]TestResult, len(rs))
	for i, r := range rs {
		out[i] = copyResult(r)
	}
	return out
}

// foldStages folds every stage whose members all have a result.
func foldStages(tests []PlannedTest, results []TestResult, node string, now time.Time) []api.StageResult {
	byName := make(map[string]*TestResult, len(results))
	for i := range results {
		byName[results[i].Name] = &results[i]
	}
	var out []api.StageResult
	for _, st := range plan.StageSpans(tests) {
		members := tests[st.First : st.Last+1]
		folded := make([]plan.StageMember, 0, len(members))
		for _, t := range members {
			r := byName[t.Name]
			if r == nil {
				folded = nil
				break
			}
			m := plan.StageMember{Name: r.Name, Phase: r.Phase, Message: r.Message, FinishedAt: r.FinishedAt}
			if n := len(r.Attempts); n > 0 {
				m.FinalStart, m.FinalEnd = r.Attempts[n-1].StartedAt, r.Attempts[n-1].FinishedAt
			}
			folded = append(folded, m)
		}
		if folded == nil {
			continue
		}
		out = append(out, plan.FoldStage(st.Name, node, plan.StageWindow(members), folded, now))
	}
	return out
}

// requiredStageError reports whether a stage with a required member folded to
// Error. A member's own Error already counts through its result; what this
// adds is the stage whose members passed but never ran together.
func requiredStageError(tests []PlannedTest, stages []api.StageResult) bool {
	req := make(map[string]bool, len(tests))
	for _, t := range tests {
		req[t.Name] = t.Required
	}
	for _, st := range stages {
		if st.Phase != api.RunError {
			continue
		}
		for _, name := range st.Tests {
			if req[name] {
				return true
			}
		}
	}
	return false
}
