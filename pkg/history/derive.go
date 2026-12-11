package history

import (
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/baldwinSPC/glimmer-burnin/pkg/contract"
	"github.com/baldwinSPC/glimmer-burnin/pkg/report"
)

// Outcomes a node can have in one run. Only Passed is a certificate; the others
// are kept apart because Error and Cancelled mean the hardware was NOT judged,
// and counting them as failures (or, worse, as passes) misstates the fleet.
const (
	OutcomePassed   = "Passed"
	OutcomeFailed   = "Failed"
	OutcomeError    = "Error"
	OutcomeUnjudged = "Unjudged"
)

// Point is one numeric metric reading for one node.
//
// A Pair or Group test measures several nodes at once and reports one set of
// metrics, so the reading is attributed to every node it covered. Query it by
// node knowing that.
type Point struct {
	Time   time.Time `json:"time"`
	Node   string    `json:"node"`
	Model  string    `json:"model,omitempty"`
	Run    string    `json:"run"`
	RunUID string    `json:"runUid"`
	Test   string    `json:"test"`
	Metric string    `json:"metric"`
	Value  float64   `json:"value"`
	Unit   string    `json:"unit,omitempty"`
}

// NodeRun is one node's outcome in one finished run.
type NodeRun struct {
	Time   time.Time `json:"time"`
	Node   string    `json:"node"`
	Model  string    `json:"model,omitempty"`
	Run    string    `json:"run"`
	RunUID string    `json:"runUid"`
	// Phase is the RUN's phase; Outcome is this node's.
	Phase   string `json:"phase"`
	Outcome string `json:"outcome"`
	// Baseline marks a run that gated nothing. Its Passed certifies nothing and
	// is never counted in a pass rate.
	Baseline bool `json:"baseline,omitempty"`
	// Seconds is the run's execution window, absent when no result recorded one.
	Seconds float64 `json:"seconds,omitempty"`
	// FailedMetrics are the metrics this node's tests violated.
	FailedMetrics []string `json:"failedMetrics,omitempty"`
}

// Derive turns stored envelopes into points and per-node outcomes.
//
// Only the TERMINAL RunPhaseChanged delivery of each run is read. It is the
// verdict of record and carries every result; checkpoints are cumulative
// partial folds and TestCompleted deliveries repeat results the verdict
// already holds, so reading them too would plot a soak's progress as though it
// were separate runs. A run whose terminal delivery was never ingested
// contributes nothing: absence, not a guess from a checkpoint.
func Derive(envs []*contract.Envelope) ([]Point, []NodeRun) {
	final := map[string]*contract.Envelope{}
	for _, e := range envs {
		if e.Reason != contract.ReasonPhaseChanged || !report.IsTerminalPhase(e.Phase) {
			continue
		}
		if cur, ok := final[e.Run.UID]; !ok || e.SentAt.After(cur.SentAt) {
			final[e.Run.UID] = e
		}
	}
	uids := make([]string, 0, len(final))
	for u := range final {
		uids = append(uids, u)
	}
	sort.Strings(uids)

	var points []Point
	var runs []NodeRun
	for _, uid := range uids {
		p, r := deriveOne(final[uid])
		points = append(points, p...)
		runs = append(runs, r...)
	}
	sort.SliceStable(points, func(i, j int) bool { return points[i].Time.Before(points[j].Time) })
	sort.SliceStable(runs, func(i, j int) bool { return runs[i].Time.Before(runs[j].Time) })
	return points, runs
}

// ModelOf is the fallback when no fingerprint-probe result names the model. It
// reads a node's fingerprint entry: the `model=` token,
// else the `accelerator=` token. Fingerprint values are free-form text, so this
// is a convention, not a schema; absent both, the model is "" and reported as
// unknown rather than guessed from the node's name.
func ModelOf(fp map[string]string, node string) string {
	v := fp[node]
	var accel string
	for _, tok := range strings.Fields(v) {
		if m, ok := strings.CutPrefix(tok, "model="); ok && m != "" {
			return m
		}
		if a, ok := strings.CutPrefix(tok, "accelerator="); ok && accel == "" {
			accel = a
		}
	}
	return accel
}

// probedModels reads each node's model from the fingerprint-probe runner's
// acceleratorModels metric: a comma-separated list, one entry per device in slot
// order, "unknown" for a device the hardware catalog does not hold. Distinct
// known entries are joined with "+"; a node whose every entry is unknown has no
// probed model, and the caller falls back to the fingerprint tokens.
func probedModels(e *contract.Envelope) map[string]string {
	out := map[string]string{}
	for _, r := range e.Results {
		raw, ok := r.Metrics["acceleratorModels"]
		if !ok {
			continue
		}
		var models []string
		seen := map[string]bool{}
		for _, m := range strings.Split(raw, ",") {
			if m = strings.TrimSpace(m); m != "" && m != "unknown" && !seen[m] {
				seen[m] = true
				models = append(models, m)
			}
		}
		if len(models) == 0 {
			continue
		}
		sort.Strings(models)
		for _, n := range r.Nodes {
			out[n] = strings.Join(models, "+")
		}
	}
	return out
}

func deriveOne(e *contract.Envelope) ([]Point, []NodeRun) {
	probed := probedModels(e)
	modelOf := func(n string) string {
		if m := probed[n]; m != "" {
			return m
		}
		return ModelOf(e.Fingerprint, n)
	}
	type nodeAcc struct {
		failed, errored, passed bool
		metrics                 map[string]bool
		started, finished       time.Time
	}
	nodes := map[string]*nodeAcc{}
	get := func(n string) *nodeAcc {
		a := nodes[n]
		if a == nil {
			a = &nodeAcc{metrics: map[string]bool{}}
			nodes[n] = a
		}
		return a
	}
	if e.Progress != nil {
		for _, n := range e.Progress.Nodes {
			get(n)
		}
	}

	var points []Point
	var runStart, runEnd time.Time
	for _, r := range e.Results {
		if r.IsSynthetic() {
			continue
		}
		at := e.SentAt
		if r.FinishedAt != nil {
			at = *r.FinishedAt
			if runEnd.IsZero() || at.After(runEnd) {
				runEnd = at
			}
		}
		if r.StartedAt != nil && (runStart.IsZero() || r.StartedAt.Before(runStart)) {
			runStart = *r.StartedAt
		}
		for _, n := range r.Nodes {
			a := get(n)
			switch r.Phase {
			case "Failed":
				a.failed = true
				for _, v := range r.Violations {
					if v.Cause == "Measurement" || v.Cause == "" {
						a.metrics[v.Metric] = true
					}
				}
			case "Error":
				a.errored = true
			case "Passed":
				a.passed = true
			}
			model := modelOf(n)
			for name, raw := range r.Metrics {
				v, err := strconv.ParseFloat(raw, 64)
				if err != nil {
					continue // a label-valued metric has no place on a time axis
				}
				points = append(points, Point{
					Time: at.UTC(), Node: n, Model: model, Run: e.Run.Name, RunUID: e.Run.UID,
					Test: r.Name, Metric: name, Value: v, Unit: string(contract.UnitOf(name)),
				})
			}
		}
	}

	var secs float64
	if !runStart.IsZero() && runEnd.After(runStart) {
		secs = runEnd.Sub(runStart).Seconds()
	}
	when := e.SentAt
	if !runEnd.IsZero() {
		when = runEnd
	}

	var runs []NodeRun
	for n, a := range nodes {
		out := OutcomeUnjudged
		switch {
		case a.failed:
			out = OutcomeFailed
		case a.errored:
			out = OutcomeError
		case e.Phase == "Error" || e.Phase == "Cancelled":
			// The run ended without judging this node, whatever it did first.
			out = OutcomeUnjudged
		case a.passed:
			out = OutcomePassed
		}
		nr := NodeRun{
			Time: when.UTC(), Node: n, Model: modelOf(n), Run: e.Run.Name, RunUID: e.Run.UID,
			Phase: e.Phase, Outcome: out, Baseline: e.Baseline, Seconds: secs,
		}
		for m := range a.metrics {
			nr.FailedMetrics = append(nr.FailedMetrics, m)
		}
		sort.Strings(nr.FailedMetrics)
		runs = append(runs, nr)
	}
	return points, runs
}
