// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package controller

// Rack-synchronised power transients (#686).
//
// power-swing steps a node's load on a period and watches what the step does to
// the node. What it cannot see from one node is the rack: a power shelf or a
// busbar sees the SUM of every tray's step, and that sum only has an edge if the
// trays step together. This file makes them step together, with no new network
// channel: the operator stamps one wall-clock schedule into every pod of the test
// — a shared start instant, a period, a duty — and each runner derives the same
// edges from those numbers and its own disciplined clock. Alignment is then
// exactly as good as the fleet's time discipline, which is why every runner
// reports what its kernel says about that discipline beside its own step
// lateness (syncClock*ErrorMs, syncStepLag*Ms).
//
// # The facility ceiling
//
// A synchronised step is the one load shape a facility is NOT provisioned for,
// so it is opt-in and bounded. maxHighNodes is how many nodes may be in the high
// phase at the same instant, and it DEFAULTS TO 1: this operator knows nothing
// about a site's power budget, and a rack-wide step is a claim about that budget
// only the site can make. Nodes are split into cohorts of at most maxHighNodes,
// each cohort is given its own slice of the period, and a schedule whose on-phase
// (plus a guard) does not fit in a slice is REFUSED at start rather than
// compressed — staging the amplitude up is done by raising maxHighNodes run by
// run, so the first run is never the full-rack step.
//
// # Where it is configured, and why there
//
// The request is the BurnInRun annotation burnin.glimmer.ai/power-sync, a small
// JSON object. It is validated and PINNED at start, beside the plan and in the
// same write, so editing it mid-run changes nothing in flight; a run that
// started without it is never synchronised. It is an annotation rather than a
// typed field while the shape is experimental: promoting it to the API is a
// follow-up once a rack has run it.
//
// # The planned start is never in the past
//
// The first pod of a test gets start = now + leadSeconds. Every later pod of the
// same test — the rest of the wave, a retry, the next segment — reads the grid
// off a pod that already carries it, through the UNCACHED reader so a pod created
// a moment ago in this very pass is seen, and joins it at the first grid point
// still far enough ahead to be reached. The runner refuses (Error) if it comes up
// after its start anyway, which is the case a slow image pull produces; the
// retry then lands on a later point of the same grid, in phase with the rest.

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	burninv1alpha1 "github.com/baldwinSPC/glimmer-burnin/api/v1alpha1"
	"github.com/baldwinSPC/glimmer-burnin/pkg/identity"
)

const (
	envSyncStart  = "BURNIN_SYNC_START_UNIX_NS"
	envSyncPeriod = "BURNIN_SYNC_PERIOD_MS"
	envSyncDuty   = "BURNIN_SYNC_DUTY_PCT"
	envSyncOffset = "BURNIN_SYNC_PHASE_OFFSET_MS"
)

// powerSyncAnnotation is the request, written by a person.
func powerSyncAnnotation() string { return identity.Key("power-sync") }

// powerSyncPinnedAnnotation is the validated, defaulted request, written by
// this operator at start and read for the rest of the run.
func powerSyncPinnedAnnotation() string { return identity.Key("power-sync-pinned") }

// powerSyncGuard is the minimum gap between one cohort stepping down and the
// next stepping up. A device steps down when its in-flight kernel completes,
// not at the instant the schedule says, so two cohorts scheduled back to back
// would briefly be high together — which is a transient the ceiling exists to
// prevent.
const powerSyncGuard = time.Second

// powerSyncMaxWait bounds leadSeconds + one period: the longest a synchronised
// pod can sit waiting for its start. It must stay inside the time a pod is
// allowed between creation and completion beyond its duration
// (deadlineGraceSeconds + schedulingGracePeriod, see podWindow), or a pod
// waiting as instructed would be reaped as overdue. schedulingGracePeriod alone
// covers it, so a test that lowers spec.deadlineGraceSeconds, even to 0, is
// still inside.
const powerSyncMaxWait = 240 * time.Second

// defaultAlignToleranceMs is the rack fold's default tolerance: a step within
// 50 ms of the shared edge, clock error included, counts as aligned. A shelf's
// hold-up and a VRM's slew live in milliseconds to tens of milliseconds, so two
// trays further apart than this are not one edge.
const defaultAlignToleranceMs = 50

type powerSyncSpec struct {
	// PeriodMs is one on+off cycle.
	PeriodMs int64 `json:"periodMs"`
	// DutyPct is the share of the cycle the load is on, 1-99.
	DutyPct int64 `json:"dutyPct"`
	// LeadSeconds is how far ahead of the first pod's creation the shared start
	// is placed: long enough for every pod to be scheduled, pulled and started.
	LeadSeconds int64 `json:"leadSeconds"`
	// MaxHighNodes is the facility ceiling: how many nodes may be in the high
	// phase at once.
	MaxHighNodes int64 `json:"maxHighNodes"`
	// AlignToleranceMs is how far a node's step may be from the shared edge —
	// its worst host-side lag plus its clock's published error bound — and
	// still count as aligned in the rack-level fold. Evidence only: it decides
	// no verdict.
	AlignToleranceMs int64 `json:"alignToleranceMs"`
}

func defaultPowerSync() powerSyncSpec {
	return powerSyncSpec{PeriodMs: 20000, DutyPct: 50, LeadSeconds: 90, MaxHighNodes: 1, AlignToleranceMs: defaultAlignToleranceMs}
}

func (s powerSyncSpec) onMs() int64 { return s.PeriodMs * s.DutyPct / 100 }

// cohorts is how many slices the period is cut into for n nodes.
func (s powerSyncSpec) cohorts(n int) int64 {
	if n < 1 {
		return 1
	}
	return (int64(n) + s.MaxHighNodes - 1) / s.MaxHighNodes
}

// offsetMs is where in the period the node at index i of the pinned target list
// starts its on-phase. Cohorts are consecutive runs of MaxHighNodes targets,
// spread evenly across the period.
func (s powerSyncSpec) offsetMs(i, n int) int64 {
	c := s.cohorts(n)
	return (int64(i) / s.MaxHighNodes) * (s.PeriodMs / c)
}

// syncedTest says whether a planned test is one this file stamps.
func syncedTest(t plannedTest) bool {
	return t.Spec.Kind == burninv1alpha1.KindPowerSwing &&
		(t.Spec.Scope == "" || t.Spec.Scope == burninv1alpha1.ScopeNode)
}

// parsePowerSync reads the request strictly: an unknown field is a typo that
// would otherwise silently fall back to a default — for maxHighNodes, the one
// field a site most needs to have meant.
func parsePowerSync(raw string) (powerSyncSpec, error) {
	s := defaultPowerSync()
	dec := json.NewDecoder(bytes.NewReader([]byte(raw)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&s); err != nil {
		return s, fmt.Errorf("annotation %s is not a valid power-sync request (want e.g. "+
			`{"periodMs":20000,"dutyPct":25,"leadSeconds":90,"maxHighNodes":1}): %v`, powerSyncAnnotation(), err)
	}
	return s, nil
}

// validatePowerSync is every refusal, at start, before a node is touched.
func validatePowerSync(s powerSyncSpec, p *plan, nodeCap int) error {
	bad := func(format string, a ...any) error {
		return fmt.Errorf("power-sync (%s): "+format, append([]any{powerSyncAnnotation()}, a...)...)
	}
	switch {
	case s.PeriodMs <= 0 || s.PeriodMs > 3600*1000:
		return bad("periodMs=%d must be in (0, 3600000]", s.PeriodMs)
	case s.DutyPct < 1 || s.DutyPct > 99:
		return bad("dutyPct=%d must be in [1, 99]", s.DutyPct)
	case s.onMs() < 1000 || s.PeriodMs-s.onMs() < 1000:
		return bad("periodMs=%d at dutyPct=%d leaves an on- or off-phase under 1000 ms", s.PeriodMs, s.DutyPct)
	case s.LeadSeconds < 30:
		return bad("leadSeconds=%d is under 30 — too little for every pod to be scheduled and started", s.LeadSeconds)
	case s.MaxHighNodes < 1:
		return bad("maxHighNodes=%d must be at least 1", s.MaxHighNodes)
	case s.AlignToleranceMs < 1:
		return bad("alignToleranceMs=%d must be at least 1", s.AlignToleranceMs)
	}
	if wait := time.Duration(s.LeadSeconds)*time.Second + time.Duration(s.PeriodMs)*time.Millisecond; wait > powerSyncMaxWait {
		return bad("leadSeconds + periodMs is %s; a pod may wait at most %s for its start before the operator "+
			"would reap it as overdue", wait, powerSyncMaxWait)
	}

	n := len(p.Targets)
	synced := 0
	for _, t := range p.Tests {
		if !syncedTest(t) {
			continue
		}
		synced++
		if t.Spec.Runner == nil {
			continue
		}
		for _, e := range t.Spec.Runner.Env {
			if strings.HasPrefix(e.Name, "BURNIN_SYNC_") ||
				e.Name == "BURNIN_POWER_SWING_ON_SECONDS" || e.Name == "BURNIN_POWER_SWING_OFF_SECONDS" {
				return bad("test %q sets %s, but a synchronised run's phases come only from the shared schedule "+
					"this operator stamps", t.Name, e.Name)
			}
		}
	}
	if synced == 0 {
		return bad("requested, but the profile has no Node-scope %s test to synchronise", burninv1alpha1.KindPowerSwing)
	}
	if nodeCap < n {
		return bad("maxConcurrentNodes is %d but the run targets %d nodes; a synchronised step needs every target "+
			"loaded at once (the facility ceiling is maxHighNodes, not the concurrency cap)", nodeCap, n)
	}
	if c := s.cohorts(n); c > 1 {
		slot := time.Duration(s.PeriodMs/c) * time.Millisecond
		on := time.Duration(s.onMs()) * time.Millisecond
		if on+powerSyncGuard > slot {
			maxDuty := int64((slot - powerSyncGuard) * 100 / (time.Duration(s.PeriodMs) * time.Millisecond))
			return bad("%d targets under maxHighNodes=%d is %d cohorts, each with a %s slice of the %d ms period; "+
				"an on-phase of %s plus the %s guard does not fit, so cohorts would overlap and exceed the "+
				"facility ceiling. Lower dutyPct to at most %d, lengthen periodMs, or raise maxHighNodes if the "+
				"facility can take it", n, s.MaxHighNodes, c, slot, s.PeriodMs, on, powerSyncGuard, maxDuty)
		}
	}
	return nil
}

// pinPowerSync validates the run's power-sync request, if it has one, and pins
// the result beside the plan. Called from start, before the pinning write.
func pinPowerSync(run *burninv1alpha1.BurnInRun, p *plan, nodeCap int) error {
	raw, ok := run.Annotations[powerSyncAnnotation()]
	if !ok {
		return nil
	}
	s, err := parsePowerSync(raw)
	if err != nil {
		return err
	}
	if err := validatePowerSync(s, p, nodeCap); err != nil {
		return err
	}
	pinned, err := json.Marshal(s)
	if err != nil {
		return fmt.Errorf("marshal power-sync: %w", err)
	}
	run.Annotations[powerSyncPinnedAnnotation()] = string(pinned)
	return nil
}

// pinnedPowerSync is the run's pinned schedule, if it has one.
func pinnedPowerSync(run *burninv1alpha1.BurnInRun) (powerSyncSpec, bool, error) {
	raw, ok := run.Annotations[powerSyncPinnedAnnotation()]
	if !ok {
		return powerSyncSpec{}, false, nil
	}
	var s powerSyncSpec
	if err := json.Unmarshal([]byte(raw), &s); err != nil {
		return s, false, fmt.Errorf("pinned power-sync annotation does not decode: %w", err)
	}
	if s.AlignToleranceMs == 0 {
		s.AlignToleranceMs = defaultAlignToleranceMs
	}
	return s, true, nil
}

// nextSyncStart is the start instant for a pod created at now: the start of
// an existing grid if it is still far enough ahead to be reached, else that
// grid's first point that is a full lead ahead — or, with no grid yet, a new
// one a full lead ahead, on a whole second so it reads cleanly.
func nextSyncStart(s powerSyncSpec, existing *int64, now time.Time) int64 {
	lead := time.Duration(s.LeadSeconds) * time.Second
	if existing == nil {
		return now.Add(lead).Add(time.Second - 1).Truncate(time.Second).UnixNano()
	}
	start := *existing
	if start >= now.Add(lead/2).UnixNano() {
		return start
	}
	period := s.PeriodMs * int64(time.Millisecond)
	want := now.Add(lead).UnixNano()
	k := (want - start + period - 1) / period
	return start + k*period
}

// existingSyncStart finds the grid a test's pods already share, if any.
func (r *BurnInRunReconciler) existingSyncStart(ctx context.Context, run *burninv1alpha1.BurnInRun, testName string) (*int64, error) {
	var pods corev1.PodList
	if err := r.uncached().List(ctx, &pods, client.InNamespace(run.Namespace),
		client.MatchingLabels{labelRun(): run.Name, labelTest(): testName}); err != nil {
		return nil, err
	}
	var found *int64
	for i := range pods.Items {
		for _, c := range pods.Items[i].Spec.Containers {
			for _, e := range c.Env {
				if e.Name != envSyncStart {
					continue
				}
				v, err := strconv.ParseInt(e.Value, 10, 64)
				if err != nil {
					continue
				}
				// Every pod on one grid; the earliest is its origin.
				if found == nil || v < *found {
					v := v
					found = &v
				}
			}
		}
	}
	return found, nil
}

// stampPowerSync puts the shared schedule onto a pod about to be created for a
// synchronised test, and extends its deadline by the wait. A no-op for any run
// without a pinned schedule and for any test that is not synchronised.
func (r *BurnInRunReconciler) stampPowerSync(ctx context.Context, run *burninv1alpha1.BurnInRun, p *plan,
	t plannedTest, node string, pod *corev1.Pod) error {
	if !syncedTest(t) {
		return nil
	}
	s, ok, err := pinnedPowerSync(run)
	if err != nil || !ok {
		return err
	}
	index := -1
	for i, n := range p.Targets {
		if n == node {
			index = i
			break
		}
	}
	if index < 0 {
		return fmt.Errorf("power-sync: node %q is not in the pinned target list", node)
	}
	existing, err := r.existingSyncStart(ctx, run, t.Name)
	if err != nil {
		return err
	}
	start := nextSyncStart(s, existing, r.now())

	for i := range pod.Spec.Containers {
		if pod.Spec.Containers[i].Name != "runner" {
			continue
		}
		pod.Spec.Containers[i].Env = append(pod.Spec.Containers[i].Env,
			corev1.EnvVar{Name: envSyncStart, Value: strconv.FormatInt(start, 10)},
			corev1.EnvVar{Name: envSyncPeriod, Value: strconv.FormatInt(s.PeriodMs, 10)},
			corev1.EnvVar{Name: envSyncDuty, Value: strconv.FormatInt(s.DutyPct, 10)},
			corev1.EnvVar{Name: envSyncOffset, Value: strconv.FormatInt(s.offsetMs(index, len(p.Targets)), 10)},
		)
	}
	// The runner waits for its start before its duration begins, so the pod's
	// deadline grows by the longest that wait can be.
	if pod.Spec.ActiveDeadlineSeconds != nil {
		wait := s.LeadSeconds + (s.PeriodMs+999)/1000
		d := *pod.Spec.ActiveDeadlineSeconds + wait
		pod.Spec.ActiveDeadlineSeconds = &d
	}
	return nil
}

// ─── The rack-level fold ──────────────────────────────────────────────────────
//
// Each node reports how late its own steps were and what its clock claims about
// itself. Neither says whether the RACK stepped as one; that is a property of
// the set, so it is folded here, from the per-node results, once every node of
// a synchronised test has settled. It is published as a run condition and is
// EVIDENCE: it never changes a phase, for the same reason the per-node figures
// gate nothing — nobody has yet run a rack and calibrated a bound.

// conditionPowerSyncAligned is the run condition carrying the fold. Defined
// here rather than in api/v1alpha1 while the feature is annotation-driven.
const conditionPowerSyncAligned = "PowerSyncAligned"

// rackAlignment is the fold over one synchronised test's nodes.
type rackAlignment struct {
	Nodes int
	// Reported is how many nodes produced a step lag at all.
	Reported int
	// SkewMaxMs bounds how far apart any two nodes' steps can have been. A
	// step is never EARLY on its own clock (lag >= 0), so on true time the
	// latest any node stepped is max(lag + clockBound) after the edge and the
	// earliest is max(clockBound) before it; the skew is their sum. A node
	// whose clock bound is unknown contributes its lag alone — so this is then
	// a lower estimate — and is never counted aligned.
	SkewMaxMs float64
	// Aligned is how many nodes stepped within tolerance with a KNOWN clock
	// bound. Absence is not a declaration: a node with no lag, no clock bound,
	// a clock declared unsynchronised, no steps, or a non-passing result is not
	// aligned.
	Aligned int
}

func (a rackAlignment) fraction() float64 {
	if a.Nodes == 0 {
		return 0
	}
	return float64(a.Aligned) / float64(a.Nodes)
}

// resultFigures prefers the segment aggregate, which is what a segmented
// test's verdict reads, and falls back to the deciding attempt's metrics.
func resultFigures(res *burninv1alpha1.TestResult) map[string]string {
	if len(res.AggregatedMetrics) > 0 {
		return res.AggregatedMetrics
	}
	return res.Metrics
}

func metricFloat(m map[string]string, name string) (float64, bool) {
	v, ok := m[name]
	if !ok {
		return 0, false
	}
	f, err := strconv.ParseFloat(v, 64)
	if err != nil || f != f || f < 0 {
		return 0, false
	}
	return f, true
}

// foldRackAlignment folds one test's per-node results. results holds the
// settled result for each node that has one; a target with none counts
// against alignment.
func foldRackAlignment(targets []string, results map[string]*burninv1alpha1.TestResult, toleranceMs int64) rackAlignment {
	a := rackAlignment{Nodes: len(targets)}
	var latest, earliest float64
	for _, node := range targets {
		res := results[node]
		if res == nil {
			continue
		}
		m := resultFigures(res)
		lag, haveLag := metricFloat(m, "syncStepLagMaxMs")
		if !haveLag {
			continue
		}
		a.Reported++
		clk, haveClk := metricFloat(m, "syncClockMaxErrorMs")
		spread := lag
		if haveClk {
			spread += clk
			earliest = max(earliest, clk)
		}
		latest = max(latest, spread)
		steps, _ := metricFloat(m, "syncSteps")
		if haveClk && steps > 0 && res.Phase == burninv1alpha1.RunPassed && spread <= float64(toleranceMs) {
			a.Aligned++
		}
	}
	if a.Reported > 0 {
		a.SkewMaxMs = latest + earliest
	}
	return a
}

// applyPowerSyncAlignment sets the run's PowerSyncAligned condition from its
// settled results. It returns whether the condition changed, so the caller
// knows a status write is owed. A run without a pinned schedule is untouched.
func (r *BurnInRunReconciler) applyPowerSyncAlignment(run *burninv1alpha1.BurnInRun, p *plan) bool {
	s, ok, err := pinnedPowerSync(run)
	if err != nil || !ok {
		return false
	}
	status := metav1.ConditionTrue
	reason := "Aligned"
	var parts []string
	for _, t := range p.Tests {
		if !syncedTest(t) {
			continue
		}
		results := map[string]*burninv1alpha1.TestResult{}
		settled := 0
		for _, node := range p.Targets {
			if res := resultFor(run, t.Name, node); res != nil && res.Phase.IsTerminal() {
				results[node] = res
				settled++
			}
		}
		if settled < len(p.Targets) {
			if status == metav1.ConditionTrue {
				status, reason = metav1.ConditionUnknown, "Incomplete"
			}
			parts = append(parts, fmt.Sprintf("%s: %d of %d nodes settled", t.Name, settled, len(p.Targets)))
			continue
		}
		a := foldRackAlignment(p.Targets, results, s.AlignToleranceMs)
		if a.Aligned < a.Nodes {
			status, reason = metav1.ConditionFalse, "NotAligned"
		}
		parts = append(parts, fmt.Sprintf("%s: %d of %d nodes (%.0f%%) stepped within %d ms of the shared edge, "+
			"clock bound included; step skew across the cohort at most %.3f ms over %d reporting nodes",
			t.Name, a.Aligned, a.Nodes, 100*a.fraction(), s.AlignToleranceMs, a.SkewMaxMs, a.Reported))
	}
	cond := metav1.Condition{
		Type:               conditionPowerSyncAligned,
		Status:             status,
		Reason:             reason,
		ObservedGeneration: run.Generation,
		LastTransitionTime: metav1.NewTime(r.now()),
		Message:            clampConditionMessage("evidence, not a verdict — " + strings.Join(parts, "; ")),
	}
	if prev := apimeta.FindStatusCondition(run.Status.Conditions, cond.Type); prev != nil &&
		prev.Status == cond.Status && prev.Reason == cond.Reason && prev.Message == cond.Message {
		return false
	}
	apimeta.SetStatusCondition(&run.Status.Conditions, cond)
	return true
}
