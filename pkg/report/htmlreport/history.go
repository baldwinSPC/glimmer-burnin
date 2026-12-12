package htmlreport

import (
	"fmt"
	"strings"

	"github.com/baldwinSPC/glimmer-burnin/pkg/contract"
	"github.com/baldwinSPC/glimmer-burnin/pkg/report"
)

// Checkpoint history: the run's progress record, in sequence order.
//
// Only deliveries that exist are listed. A gap in the sequence is shown as a
// gap, because a missing checkpoint is a fact about the record and renumbering
// would hide it.

type historyRow struct {
	Seq      string
	SentAt   string
	Phase    string
	Class    string
	Word     string
	Passed   int32
	Failed   int32
	Errored  int32
	Skipped  int32
	Progress string
	Final    bool
}

func buildHistory(in report.Input) []historyRow {
	cps := in.Checkpoints()
	if len(cps) == 0 {
		return nil
	}
	rows := make([]historyRow, 0, len(cps)+1)
	for _, e := range cps {
		rows = append(rows, historyOf(e, fmt.Sprintf("%d", e.CheckpointSequence), false))
	}
	if v, final := in.Verdict(); final {
		rows = append(rows, historyOf(v, "final", true))
	}
	return rows
}

func historyOf(e *contract.Envelope, seq string, final bool) historyRow {
	r := historyRow{
		Seq: seq, SentAt: e.SentAt.UTC().Format(timeLayoutShort + ":05 UTC"),
		Phase: e.Phase, Class: classFor(e.Phase), Word: wordFor(e.Phase), Final: final,
		Passed: e.Summary.Passed, Failed: e.Summary.Failed,
		Errored: e.Summary.Errored, Skipped: e.Summary.Skipped,
	}
	if p := e.Progress; p != nil && p.PlannedExecutions > 0 {
		done := e.Summary.Passed + e.Summary.Failed + e.Summary.Errored + e.Summary.Skipped
		r.Progress = fmt.Sprintf("%d of %d", done, p.PlannedExecutions)
		if len(p.CurrentNodes) > 0 {
			r.Progress += " · running on " + strings.Join(p.CurrentNodes, ", ")
		}
	}
	return r
}
