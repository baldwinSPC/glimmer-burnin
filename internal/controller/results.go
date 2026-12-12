package controller

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	burninv1alpha1 "github.com/baldwinSPC/glimmer-burnin/api/v1alpha1"
	"github.com/baldwinSPC/glimmer-burnin/pkg/contract"
	"github.com/baldwinSPC/glimmer-burnin/pkg/runner"
)

// Per-execution detail lives in BurnInResult objects; the verdict stays in the
// run's status (issue #630).
//
// THE SPLIT, and why it is where it is. A run's status used to hold one full
// TestResult per test per node, which passes the apiserver's object limit at a
// few hundred nodes — and a status write the apiserver refuses is a run that
// cannot record its verdict. So the detail (metrics, gates, attempts) moves to
// one BurnInResult per (run, node), and the status keeps:
//
//   - status.settled: every settled execution's PHASE, one character each. It is
//     never truncated, and it is what the verdict, fail-fast, the evidence rule
//     and the counters are decided from once status.results is bounded.
//   - status.results: every execution still in flight, in full (the
//     controller's working state, and what the busy-node interlock reads), every
//     synthetic result, and settled detail while it fits resultsBudget.
//
// Invariant 10 is the reason the phase stays in the run: everything that
// justifies killing a pod, releasing a node or settling a verdict is read from
// the run's own durable status, so no decision ever depends on a write that
// spans two objects.
//
// THE ORDER. A settled execution's record is written BEFORE the status write
// that settles it (prepareRunStatus, called from the run's status writer), so
// the status never references detail that does not exist. If the status write
// is then lost, the next pass harvests the same pod again and rewrites the same
// record, which is idempotent: a record is keyed by test and node set.
//
// IN MEMORY, the controller works on a HYDRATED status: hydrate gives every
// settled execution that is only in status.settled a stand-in TestResult
// (Elided) carrying its name, nodes and phase, so every existing reader of
// status.results — resultFor, recount, the verdict rules, the summary — sees
// the whole run without being changed. Stand-ins are never written back to
// status.results.

// statusTarget is what a run's status and annotations together are held to,
// so the object stays under 256 KiB: the other half is metadata — the plan
// annotation is counted here, but managedFields, which grows with every map key
// in the status, is not, and on a 700-node run it is some 70 KiB on its own.
//
// Settled detail in status.results gets whatever this leaves once everything
// else has been counted, so a small run keeps all of it (roughly 150 executions
// fit) and a large one keeps less, down to none.
const statusTarget = 128 << 10

// resultsBudget is how many bytes of settled detail status.results may keep.
func (r *BurnInRunReconciler) resultsBudget(run *burninv1alpha1.BurnInRun) int {
	if r.ResultsBudgetBytes > 0 {
		return r.ResultsBudgetBytes
	}
	saved := run.Status.Results
	run.Status.Results = nil
	used := 0
	if b, err := json.Marshal(run.Status); err == nil {
		used += len(b)
	}
	run.Status.Results = saved
	if b, err := json.Marshal(run.Annotations); err == nil {
		used += len(b)
	}
	if used >= statusTarget {
		return 0
	}
	return statusTarget - used
}

// unsettledCode marks an execution unit with no settled result.
const unsettledCode = '.'

func phaseCode(p burninv1alpha1.RunPhase) byte {
	switch p {
	case burninv1alpha1.RunPassed:
		return 'P'
	case burninv1alpha1.RunFailed:
		return 'F'
	case burninv1alpha1.RunError:
		return 'E'
	case burninv1alpha1.RunSkipped:
		return 'S'
	case burninv1alpha1.RunCancelled:
		return 'C'
	}
	return unsettledCode
}

// codePhase is phaseCode's inverse. An unknown character is NOT a phase: it
// reads as unsettled, so a status this version cannot read re-runs the
// execution rather than inventing a verdict for it.
func codePhase(c byte) (burninv1alpha1.RunPhase, bool) {
	switch c {
	case 'P':
		return burninv1alpha1.RunPassed, true
	case 'F':
		return burninv1alpha1.RunFailed, true
	case 'E':
		return burninv1alpha1.RunError, true
	case 'S':
		return burninv1alpha1.RunSkipped, true
	case 'C':
		return burninv1alpha1.RunCancelled, true
	}
	return "", false
}

// unitIndex maps (test, node) to the result covering it, built once so the
// ledger is linear in the number of results rather than quadratic.
type unitIndex map[string]*burninv1alpha1.TestResult

func indexResults(results []burninv1alpha1.TestResult) unitIndex {
	idx := unitIndex{}
	for i := range results {
		res := &results[i]
		for _, n := range res.Nodes {
			k := res.Name + "\x00" + n
			// The FIRST result wins, which is what resultFor returns.
			if _, ok := idx[k]; !ok {
				idx[k] = res
			}
		}
	}
	return idx
}

func (idx unitIndex) find(test, node string) *burninv1alpha1.TestResult {
	return idx[test+"\x00"+node]
}

// settledLedger is the status.settled the run's in-memory results imply,
// merged with the ledger it already had.
//
// MERGED, not recomputed, and that is load-bearing: a settled execution never
// becomes unsettled, so an execution the old ledger records as settled keeps its
// phase unless an in-memory result says otherwise. A writer handed a run whose
// stand-ins were never hydrated therefore cannot erase a verdict by omission.
//
// It also returns the results it placed, which are the only ones a bounded
// status.results may leave out: an execution the ledger does not hold would
// have no durable phase anywhere.
func settledLedger(run *burninv1alpha1.BurnInRun, p *plan) ([]burninv1alpha1.SettledTest, map[*burninv1alpha1.TestResult]bool) {
	old := map[string]string{}
	for _, s := range run.Status.Settled {
		old[s.Test] = s.Phases
	}
	idx := indexResults(run.Status.Results)
	covered := map[*burninv1alpha1.TestResult]bool{}
	var out []burninv1alpha1.SettledTest
	for _, t := range p.Tests {
		units := executionUnits(p, t)
		codes := make([]byte, len(units))
		prior := old[t.Name]
		any := false
		for i, unit := range units {
			codes[i] = unsettledCode
			if i < len(prior) {
				if _, ok := codePhase(prior[i]); ok {
					codes[i] = prior[i]
				}
			}
			if res := idx.find(t.Name, unit[0]); res != nil && res.Phase.IsTerminal() && !res.IsSynthetic() {
				codes[i] = phaseCode(res.Phase)
				covered[res] = true
			}
			if codes[i] != unsettledCode {
				any = true
			}
		}
		if any {
			out = append(out, burninv1alpha1.SettledTest{Test: t.Name, Phases: string(codes)})
		}
	}
	return out, covered
}

// hydrate gives every execution recorded only in status.settled an in-memory
// stand-in, so the controller reads the whole run from status.results. It is
// idempotent and touches nothing status.results already holds.
func hydrate(run *burninv1alpha1.BurnInRun, p *plan) {
	if p == nil || len(run.Status.Settled) == 0 {
		return
	}
	idx := indexResults(run.Status.Results)
	byName := map[string]plannedTest{}
	for _, t := range p.Tests {
		byName[t.Name] = t
	}
	for _, s := range run.Status.Settled {
		t, ok := byName[s.Test]
		if !ok {
			continue
		}
		units := executionUnits(p, t)
		for i := 0; i < len(s.Phases) && i < len(units); i++ {
			phase, ok := codePhase(s.Phases[i])
			if !ok || idx.find(t.Name, units[i][0]) != nil {
				continue
			}
			run.Status.Results = append(run.Status.Results, burninv1alpha1.TestResult{
				Name:    t.Name,
				Kind:    t.Spec.Kind,
				Scope:   t.Spec.Scope,
				Phase:   phase,
				Nodes:   append([]string(nil), units[i]...),
				Message: elidedMessage,
				Elided:  true,
			})
		}
	}
}

const elidedMessage = "detail is in this run's BurnInResult record for the first node named here; " +
	"the phase is the one the run's status records"

// boundResults is what status.results persists: every in-flight, synthetic and
// node-less result, and as much settled detail as fits budget. Settled results
// the ledger does not cover are always kept, because nothing else would hold
// their phase. When something has to go, Passed goes first and Failed last, so
// the result an engineer has to act on is the last to leave the object.
//
// The order of what is kept is the order of results, so a run that fits loses
// nothing and changes nothing.
func boundResults(results []burninv1alpha1.TestResult, covered map[*burninv1alpha1.TestResult]bool, budget int) ([]burninv1alpha1.TestResult, int32) {
	keep := make([]bool, len(results))
	used := 0
	var candidates []int
	var elided int32
	for i := range results {
		res := &results[i]
		switch {
		case res.Elided:
			elided++
		case !covered[res]:
			keep[i] = true
			used += resultSize(res)
		default:
			candidates = append(candidates, i)
		}
	}
	rank := func(p burninv1alpha1.RunPhase) int {
		switch p {
		case burninv1alpha1.RunFailed:
			return 0
		case burninv1alpha1.RunError:
			return 1
		case burninv1alpha1.RunCancelled:
			return 2
		case burninv1alpha1.RunSkipped:
			return 3
		}
		return 4
	}
	sort.SliceStable(candidates, func(a, b int) bool {
		return rank(results[candidates[a]].Phase) < rank(results[candidates[b]].Phase)
	})
	full := false
	for _, i := range candidates {
		if !full {
			if size := resultSize(&results[i]); used+size <= budget {
				keep[i] = true
				used += size
				continue
			}
			// The first that does not fit closes the list, so a later small
			// Passed result cannot be kept while an earlier larger Failed one
			// was left out.
			full = true
		}
		elided++
	}
	out := make([]burninv1alpha1.TestResult, 0, len(results))
	for i := range results {
		if keep[i] {
			out = append(out, results[i])
		}
	}
	if len(out) == 0 {
		out = nil
	}
	return out, elided
}

func resultSize(res *burninv1alpha1.TestResult) int {
	b, err := json.Marshal(res)
	if err != nil {
		return 1 << 30
	}
	return len(b) + 1
}

// changedSettled are the results whose ledger character is being set or
// changed by this write: the ones whose record must be written first.
func changedSettled(old, next []burninv1alpha1.SettledTest, run *burninv1alpha1.BurnInRun, p *plan) []*burninv1alpha1.TestResult {
	prior := map[string]string{}
	for _, s := range old {
		prior[s.Test] = s.Phases
	}
	byName := map[string]plannedTest{}
	for _, t := range p.Tests {
		byName[t.Name] = t
	}
	idx := indexResults(run.Status.Results)
	var out []*burninv1alpha1.TestResult
	for _, s := range next {
		t, ok := byName[s.Test]
		if !ok {
			continue
		}
		units := executionUnits(p, t)
		was := prior[s.Test]
		for i := 0; i < len(s.Phases) && i < len(units); i++ {
			c := s.Phases[i]
			if c == unsettledCode || (i < len(was) && was[i] == c) {
				continue
			}
			if res := idx.find(t.Name, units[i][0]); res != nil {
				out = append(out, res)
			}
		}
	}
	return out
}

// prepareRunStatus readies a run for a status write: hydrates it, writes the
// BurnInResult records for every execution this write settles, refreshes the
// ledger and the bounded summary, and swaps status.results for its bounded
// form. The returned func puts the full in-memory results back, and must be
// called once the write has returned, whatever it returned.
//
// An error means a record could not be written, and the caller must not write
// the status: a status that settled an execution whose detail is nowhere is
// exactly what the ordering exists to prevent.
func (r *BurnInRunReconciler) prepareRunStatus(ctx context.Context, run *burninv1alpha1.BurnInRun) (func(), error) {
	p, pinned, err := loadPlan(run)
	if err != nil || !pinned {
		p = nil
	}
	var covered map[*burninv1alpha1.TestResult]bool
	if p != nil {
		hydrate(run, p)
		next, cov := settledLedger(run, p)
		if err := r.writeRecords(ctx, run, changedSettled(run.Status.Settled, next, run, p)); err != nil {
			return func() {}, err
		}
		run.Status.Settled = next
		covered = cov
	}
	summarize(run, r.now())
	full := run.Status.Results
	run.Status.Results, run.Status.ResultsElided = boundResults(full, covered, r.resultsBudget(run))
	return func() { run.Status.Results = full }, nil
}

// ─── Records ──────────────────────────────────────────────────────────────────

// recordName is the BurnInResult name for (run, node). The hash covers both,
// so two runs whose names and node names concatenate to the same string still
// get different records.
func recordName(run *burninv1alpha1.BurnInRun, node string) string {
	sum := sha256.Sum256([]byte(run.Name + "\x00" + node))
	prefix := run.Name
	if len(prefix) > 200 {
		prefix = prefix[:200]
	}
	prefix = strings.TrimRight(prefix, "-.")
	return prefix + "-" + hex.EncodeToString(sum[:])[:12]
}

func sameNodes(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// recordedResult finds an execution's entry in a record.
func recordedResult(rec *burninv1alpha1.BurnInResult, res *burninv1alpha1.TestResult) *burninv1alpha1.TestResult {
	if rec == nil {
		return nil
	}
	for i := range rec.Spec.Results {
		e := &rec.Spec.Results[i]
		if e.Name == res.Name && sameNodes(e.Nodes, res.Nodes) {
			return e
		}
	}
	return nil
}

// registeredReadings is one node's readings restricted to registered metric
// names, with a declared-unmeasurable metric as "n/a". Nil when there are none.
func registeredReadings(r *runner.Result) map[string]string {
	if r == nil {
		return nil
	}
	out := map[string]string{}
	for k, v := range r.Metrics {
		if _, ok := contract.Lookup(k); ok {
			out[k] = v
		}
	}
	for k := range r.Unmeasurable {
		if _, ok := contract.Lookup(k); ok {
			if _, measured := out[k]; !measured {
				out[k] = runner.Unmeasurable
			}
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// writeRecords writes each result's detail to the record of its first node,
// and each node's own readings to that node's record.
//
// Reads go to the apiserver directly: a record written a moment ago and not yet
// in an informer cache must be updated, not mistaken for absent and recreated.
func (r *BurnInRunReconciler) writeRecords(ctx context.Context, run *burninv1alpha1.BurnInRun, results []*burninv1alpha1.TestResult) error {
	if len(results) == 0 {
		return nil
	}
	type pending struct {
		results []burninv1alpha1.TestResult
		metrics []burninv1alpha1.NodeMetricSet
	}
	byNode := map[string]*pending{}
	at := func(node string) *pending {
		p, ok := byNode[node]
		if !ok {
			p = &pending{}
			byNode[node] = p
		}
		return p
	}
	for _, res := range results {
		if len(res.Nodes) == 0 || res.IsSynthetic() {
			continue
		}
		entry := *res.DeepCopy()
		entry.NodeMetrics, entry.Elided = nil, false
		at(res.Nodes[0]).results = append(at(res.Nodes[0]).results, entry)
		for _, n := range res.Nodes {
			if m := res.NodeMetrics[n]; len(m) > 0 {
				at(n).metrics = append(at(n).metrics, burninv1alpha1.NodeMetricSet{
					Test: res.Name, Nodes: append([]string(nil), res.Nodes...), Metrics: copyAxes(m),
				})
			}
		}
	}
	nodes := make([]string, 0, len(byNode))
	for n := range byNode {
		nodes = append(nodes, n)
	}
	sort.Strings(nodes)
	for _, node := range nodes {
		if err := r.upsertRecord(ctx, run, node, byNode[node].results, byNode[node].metrics); err != nil {
			return fmt.Errorf("writing the BurnInResult record for node %s before the status that settles it: %w", node, err)
		}
	}
	return nil
}

func (r *BurnInRunReconciler) upsertRecord(
	ctx context.Context,
	run *burninv1alpha1.BurnInRun,
	node string,
	results []burninv1alpha1.TestResult,
	metrics []burninv1alpha1.NodeMetricSet,
) error {
	var rec burninv1alpha1.BurnInResult
	key := types.NamespacedName{Namespace: run.Namespace, Name: recordName(run, node)}
	err := r.uncached().Get(ctx, key, &rec)
	exists := err == nil
	if err != nil && !apierrors.IsNotFound(err) {
		return err
	}
	if !exists {
		rec = burninv1alpha1.BurnInResult{}
		rec.Namespace, rec.Name = key.Namespace, key.Name
	}
	if rec.Spec.RunUID != string(run.UID) {
		// Absent, or left by an earlier run of the same name: nothing in it is
		// this run's, and its owner is not this run.
		rec.Spec = burninv1alpha1.BurnInResultSpec{}
		rec.OwnerReferences = nil
	}
	rec.Spec.RunName, rec.Spec.RunUID, rec.Spec.Node = run.Name, string(run.UID), node
	if rec.Labels == nil {
		rec.Labels = map[string]string{}
	}
	rec.Labels[labelRun()] = run.Name
	if err := controllerutil.SetControllerReference(run, &rec, r.Scheme); err != nil {
		return err
	}
	for _, e := range results {
		// A record is bounded by the same message MaxLength as status.results
		// (#639): one long message must not make the record unwritable.
		clampTestResultMessages(&e)
		if cur := recordedResult(&rec, &e); cur != nil {
			*cur = e
		} else {
			rec.Spec.Results = append(rec.Spec.Results, e)
		}
	}
	for _, m := range metrics {
		replaced := false
		for i := range rec.Spec.NodeMetrics {
			if rec.Spec.NodeMetrics[i].Test == m.Test && sameNodes(rec.Spec.NodeMetrics[i].Nodes, m.Nodes) {
				rec.Spec.NodeMetrics[i], replaced = m, true
				break
			}
		}
		if !replaced {
			rec.Spec.NodeMetrics = append(rec.Spec.NodeMetrics, m)
		}
	}
	if exists {
		return r.Update(ctx, &rec)
	}
	return r.Create(ctx, &rec)
}

// listRecords returns this run's records by node. A record carrying another
// run's UID is not this run's, whatever its name or labels say.
func listRecords(ctx context.Context, reader client.Reader, run *burninv1alpha1.BurnInRun) (map[string]*burninv1alpha1.BurnInResult, error) {
	var list burninv1alpha1.BurnInResultList
	if err := reader.List(ctx, &list, client.InNamespace(run.Namespace), client.MatchingLabels{labelRun(): run.Name}); err != nil {
		return nil, err
	}
	out := map[string]*burninv1alpha1.BurnInResult{}
	for i := range list.Items {
		rec := &list.Items[i]
		if rec.Spec.RunUID != string(run.UID) {
			continue
		}
		out[rec.Spec.Node] = rec
	}
	return out, nil
}

// missingRecordMessage replaces the message of a Passed execution whose record
// is gone.
const missingRecordMessage = "the BurnInResult record holding this execution's evidence is missing, or does not match " +
	"the phase the run's status recorded — a pass nobody can show is not a pass, so this execution is UNJUDGED; no verdict"

// verifyRecords checks, before a verdict is rendered, that every settled
// execution's detail is where its status says it is.
//
// A record that is missing or disagrees with the status is treated as UNKNOWN,
// and unknown is never a pass:
//
//   - when status.results still holds the execution in full, the record is
//     simply rewritten from it — nothing was lost;
//   - when the status holds only its phase (it was bounded out), a Passed
//     execution settles Error: its evidence cannot be shown, so the hardware it
//     names is unjudged. Every other phase stands, because none of them is a
//     claim the missing detail was needed to support.
//
// It only ever moves a verdict AWAY from Passed, and it does so in memory: the
// change reaches the apiserver through the ordinary status write that follows,
// which also rewrites the record to match.
func (r *BurnInRunReconciler) verifyRecords(ctx context.Context, run *burninv1alpha1.BurnInRun) error {
	var settled []*burninv1alpha1.TestResult
	for i := range run.Status.Results {
		res := &run.Status.Results[i]
		if res.Phase.IsTerminal() && !res.IsSynthetic() && len(res.Nodes) > 0 {
			settled = append(settled, res)
		}
	}
	if len(settled) == 0 {
		return nil
	}
	// Uncached: this read decides whether a verdict may be Passed, and a cache
	// that has not yet seen a record written a moment ago must not be the
	// reason one is called missing.
	recs, err := listRecords(ctx, r.uncached(), run)
	if err != nil {
		return fmt.Errorf("reading this run's BurnInResult records before rendering a verdict: %w", err)
	}
	var repair []*burninv1alpha1.TestResult
	for _, res := range settled {
		if e := recordedResult(recs[res.Nodes[0]], res); e != nil && e.Phase == res.Phase {
			continue
		}
		if !res.Elided {
			repair = append(repair, res)
			continue
		}
		if res.Phase == burninv1alpha1.RunPassed {
			res.Phase = burninv1alpha1.RunError
			res.Message = missingRecordMessage
		}
	}
	recount(run)
	return r.writeRecords(ctx, run, repair)
}

// withRecordedDetail is the run as a consumer should see it: every settled
// execution with its full detail, stand-ins replaced by their records. A
// stand-in whose record cannot be read stays a stand-in — its phase is the
// durable one from status, and its message says where the detail should have
// been — rather than being dropped, which would make an execution vanish from
// the envelope.
func (r *BurnInRunReconciler) withRecordedDetail(ctx context.Context, run *burninv1alpha1.BurnInRun) *burninv1alpha1.BurnInRun {
	p, pinned, err := loadPlan(run)
	if err != nil || !pinned || len(run.Status.Settled) == 0 {
		return run
	}
	out := run.DeepCopy()
	hydrate(out, p)
	stub := false
	for i := range out.Status.Results {
		if out.Status.Results[i].Elided {
			stub = true
			break
		}
	}
	if !stub {
		return run
	}
	// Uncached, like every other read of a record: caching them would hold
	// every run's records in the manager's memory for as long as the runs are
	// kept. Only a run with stand-ins reaches this read at all, so a run small
	// enough to keep its status whole never pays for it.
	recs, err := listRecords(ctx, r.uncached(), out)
	if err != nil {
		return out
	}
	for i := range out.Status.Results {
		res := &out.Status.Results[i]
		if !res.Elided {
			continue
		}
		if e := recordedResult(recs[res.Nodes[0]], res); e != nil && e.Phase == res.Phase {
			*res = *e.DeepCopy()
			continue
		}
		res.Message = unavailableMessage
	}
	return out
}

const unavailableMessage = "detail unavailable: this execution's BurnInResult record could not be read or does not " +
	"match the run's status; the phase is the one the run's status records"
