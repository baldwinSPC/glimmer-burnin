// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package controller

// Load shaping: a ramp, start jitter and the facility ceiling (#761).
//
// Every free slot used to be filled in one pass, and every pod put full load on
// its node the instant its runner started. Equal pods started together then
// step a whole rack from idle to full at once, and equal SEGMENTS started
// together keep dropping and re-applying that load in step for the rest of a
// soak. Nothing bounded the load across runs either: maxConcurrentNodes is a
// per-run cap, so two runs each inside their own could take a rack past its
// feed. Three things answer that, and all three sit in front of the single
// place a pod is created:
//
//   - a RAMP: a runner of a soak kind brings its devices up to full load in
//     steps over rampSeconds instead of all at once. The runner does the
//     ramping (it is the only thing that controls the load); the operator
//     stamps the request onto the kinds whose runner reads it, and refuses a
//     run with none.
//   - START JITTER: an execution's FIRST pod is created a deterministic
//     pseudo-random delay, up to startJitterSeconds, after the moment it
//     became eligible. A soak's later segments and repeats follow on from
//     their own node's previous pod, so offsetting the first start offsets
//     the whole chain: segment boundaries across the rack stop lining up.
//     The delay is a hash of (run, test, node), never random state, so a
//     controller restart computes the same instant and nothing is persisted.
//   - the FACILITY CEILING: a cluster-scoped BurnInFacilityCeiling bounds how
//     many nodes, or how many watts, of one power domain may be under
//     burn-in load at once, across every run. A launch that would exceed it
//     waits. See facilityceiling.go.
//
// The ramp and the jitter are requested with the BurnInRun annotation
// burnin.glimmer.ai/load-shaping (strict JSON), validated at start and pinned
// beside the plan in the same write, exactly like power-sync's: editing it
// mid-run changes nothing in flight. The ceiling is not per run, so it is an
// object, and it is read live at every launch.
//
// A rack-synchronised power-swing test (powersync.go) is deliberately exempt
// from both the ramp and the jitter: its pods share one wall-clock schedule and
// exist to step together, and its own maxHighNodes cohorts are what bound it.
// It is NOT exempt from the facility ceiling.

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"hash/fnv"
	"strconv"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"

	burninv1alpha1 "github.com/baldwinSPC/glimmer-burnin/api/v1alpha1"
	"github.com/baldwinSPC/glimmer-burnin/pkg/identity"
)

const (
	envLoadRampSeconds = "BURNIN_LOAD_RAMP_SECONDS"
	envLoadRampSteps   = "BURNIN_LOAD_RAMP_STEPS"
)

// loadShapingAnnotation is the request, written by a person.
func loadShapingAnnotation() string { return identity.Key("load-shaping") }

// loadShapingPinnedAnnotation is the validated, defaulted request, written
// by this operator at start and read for the rest of the run.
func loadShapingPinnedAnnotation() string { return identity.Key("load-shaping-pinned") }

const (
	defaultRampSteps = 4
	maxRampSteps     = 20
	maxRampSeconds   = 3600
	// maxStartJitterSeconds bounds the jitter. It is dead time on every
	// execution's first start, so it must stay small against any real soak.
	maxStartJitterSeconds = 1800
)

type loadShapingSpec struct {
	// RampSeconds is how long a soak runner takes to bring its devices from
	// idle to full load. 0 is no ramp.
	RampSeconds int64 `json:"rampSeconds,omitempty"`
	// RampSteps is how many equal steps the ramp takes. Defaults to 4 when
	// RampSeconds is set.
	RampSteps int64 `json:"rampSteps,omitempty"`
	// StartJitterSeconds bounds the delay before an execution's first pod.
	// 0 is no jitter.
	StartJitterSeconds int64 `json:"startJitterSeconds,omitempty"`
}

// rampableTest says whether a planned test's runner honours a load ramp: the
// CUDA soak engine shared by thermal-soak and gpu-burn. power-swing shares the
// engine but IS a sequence of load steps, so ramping it would blunt the edges it
// exists to measure.
func rampableTest(t plannedTest) bool {
	if t.Spec.Scope != "" && t.Spec.Scope != burninv1alpha1.ScopeNode {
		return false
	}
	return t.Spec.Kind == burninv1alpha1.KindThermalSoak || t.Spec.Kind == burninv1alpha1.KindGPUBurn
}

// parseLoadShaping reads the request strictly: a typo'd field would otherwise
// fall back to "no ramp", which is the instant full load the request was made
// to avoid.
func parseLoadShaping(raw string) (loadShapingSpec, error) {
	var s loadShapingSpec
	dec := json.NewDecoder(bytes.NewReader([]byte(raw)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&s); err != nil {
		return s, fmt.Errorf("annotation %s is not a valid load-shaping request (want e.g. "+
			`{"rampSeconds":120,"rampSteps":4,"startJitterSeconds":60}): %v`, loadShapingAnnotation(), err)
	}
	if s.RampSeconds > 0 && s.RampSteps == 0 {
		s.RampSteps = defaultRampSteps
	}
	return s, nil
}

// validateLoadShaping is every refusal that needs no cluster read, at start,
// before a node is touched.
func validateLoadShaping(s loadShapingSpec, p *plan) error {
	bad := func(format string, a ...any) error {
		return fmt.Errorf("load-shaping (%s): "+format, append([]any{loadShapingAnnotation()}, a...)...)
	}
	switch {
	case s.RampSeconds < 0 || s.RampSeconds > maxRampSeconds:
		return bad("rampSeconds=%d must be in [0, %d]", s.RampSeconds, maxRampSeconds)
	case s.RampSeconds == 0 && s.RampSteps != 0:
		return bad("rampSteps=%d without rampSeconds ramps nothing", s.RampSteps)
	case s.RampSeconds > 0 && (s.RampSteps < 1 || s.RampSteps > maxRampSteps):
		return bad("rampSteps=%d must be in [1, %d]", s.RampSteps, maxRampSteps)
	case s.StartJitterSeconds < 0 || s.StartJitterSeconds > maxStartJitterSeconds:
		return bad("startJitterSeconds=%d must be in [0, %d]", s.StartJitterSeconds, maxStartJitterSeconds)
	case s.RampSeconds == 0 && s.StartJitterSeconds == 0:
		return bad("requests neither a ramp nor a jitter")
	}
	if s.RampSeconds == 0 {
		return nil
	}
	rampable := 0
	for _, t := range p.Tests {
		if !rampableTest(t) {
			continue
		}
		rampable++
		// The ramp happens INSIDE the pod's window, during what the runner then
		// treats as warm-up, so a window that is mostly ramp measures nothing.
		if window := int64(executionDurationSeconds(&t.Spec)); 2*s.RampSeconds > window {
			return bad("rampSeconds=%d is more than half of test %q's %d s pod window; the runner measures "+
				"only at full load, after the ramp", s.RampSeconds, t.Name, window)
		}
		if t.Spec.Runner == nil {
			continue
		}
		for _, e := range t.Spec.Runner.Env {
			if strings.HasPrefix(e.Name, "BURNIN_LOAD_RAMP_") {
				return bad("test %q sets %s itself; a run's ramp comes only from this annotation", t.Name, e.Name)
			}
		}
	}
	if rampable == 0 {
		return bad("rampSeconds is set, but the profile has no Node-scope %s or %s test, and no other runner "+
			"ramps its load", burninv1alpha1.KindThermalSoak, burninv1alpha1.KindGPUBurn)
	}
	return nil
}

// pinLoadShaping validates the run's load-shaping request, if it has one, and
// pins the result beside the plan. Called from start, before the pinning write.
//
// Both soak engines, NVIDIA and ROCm, ramp the same way from the same
// load_ramp.h, so nothing here depends on which image a node resolves to — the
// reconciler has no vendor branch (vendor_test.go).
func pinLoadShaping(run *burninv1alpha1.BurnInRun, p *plan) error {
	raw, ok := run.Annotations[loadShapingAnnotation()]
	if !ok {
		return nil
	}
	s, err := parseLoadShaping(raw)
	if err != nil {
		return err
	}
	if err := validateLoadShaping(s, p); err != nil {
		return err
	}
	pinned, err := json.Marshal(s)
	if err != nil {
		return fmt.Errorf("marshal load-shaping: %w", err)
	}
	run.Annotations[loadShapingPinnedAnnotation()] = string(pinned)
	return nil
}

// pinnedLoadShaping is the run's pinned request, if it has one.
func pinnedLoadShaping(run *burninv1alpha1.BurnInRun) (loadShapingSpec, bool, error) {
	raw, ok := run.Annotations[loadShapingPinnedAnnotation()]
	if !ok {
		return loadShapingSpec{}, false, nil
	}
	var s loadShapingSpec
	if err := json.Unmarshal([]byte(raw), &s); err != nil {
		return s, false, fmt.Errorf("pinned load-shaping annotation does not decode: %w", err)
	}
	return s, true, nil
}

// startJitter is the execution's delay, in [0, bound): a hash of the run's
// identity, the test and the execution's first node, so it is the same on every
// reconcile and across a controller restart, and different across nodes.
func startJitter(run *burninv1alpha1.BurnInRun, testName, node string, bound time.Duration) time.Duration {
	if bound <= 0 {
		return 0
	}
	id := string(run.UID)
	if id == "" {
		id = run.Namespace + "/" + run.Name
	}
	h := fnv.New64a()
	_, _ = h.Write([]byte(id + "\x00" + testName + "\x00" + node))
	return time.Duration(h.Sum64()%uint64(bound/time.Millisecond)) * time.Millisecond
}

// eligibleSince is when a test's first pods could first have been created: the
// run's start, or the end of the latest other test, since tests run one after
// another and the next one becomes eligible on every node at once. same names
// the tests that start WITH this one — itself, or every member of its
// mixed-load stage — whose own ends must not move its start.
func eligibleSince(run *burninv1alpha1.BurnInRun, same map[string]bool) time.Time {
	var at time.Time
	if run.Status.StartedAt != nil {
		at = run.Status.StartedAt.Time
	}
	for i := range run.Status.Results {
		res := &run.Status.Results[i]
		if !same[res.Name] && res.FinishedAt != nil && res.FinishedAt.After(at) {
			at = res.FinishedAt.Time
		}
	}
	return at
}

// launchGate is what gateLaunch decided about one launch.
type launchGate struct {
	// wait > 0 means do not launch now; ask again after it.
	wait time.Duration
	// dirty means the run's status changed (its FacilityCeiling condition).
	dirty bool
}

func (g launchGate) effect() advanceEffect { return advanceEffect{dirty: g.dirty, wake: g.wait} }

// gateLaunch is the load-shaping check in front of every pod creation, after
// the run's own concurrency cap and before anything is cordoned. nodes is the
// execution's whole unit (one node, a pair, every rank). pod is the Node-scope
// pod about to be created, which gets the ramp request; nil at Pair and Group
// scope, where no runner ramps.
func (r *BurnInRunReconciler) gateLaunch(ctx context.Context, run *burninv1alpha1.BurnInRun, t plannedTest,
	nodes []string, attempt int32, pod *corev1.Pod) (launchGate, error) {
	var g launchGate
	s, shaped, err := pinnedLoadShaping(run)
	if err != nil {
		return g, err
	}
	if shaped && s.StartJitterSeconds > 0 && attempt == 1 && len(nodes) > 0 {
		// A mixed-load stage starts together: ONE draw keyed on the stage, from
		// one eligibility instant, so every member's first pod on a node is due
		// at the same moment. A draw per member would start the stage's loads
		// up to startJitterSeconds apart, and the first would run that long
		// alone. The run's ramp is the stage's shared warm-up. The stage is
		// exempt or jittered as a whole (stageJitterExempt).
		key, same, exempt := t.Name, map[string]bool{t.Name: true}, syncedTest(t)
		if t.Stage != "" {
			key = "stage/" + t.Stage
			if p := pinnedPlanFor(ctx, run); p != nil {
				same = stageMembers(p, t.Stage)
				exempt = stageJitterExempt(run, p, t.Stage)
			}
		}
		due := eligibleSince(run, same).Add(startJitter(run, key, nodes[0], time.Duration(s.StartJitterSeconds)*time.Second))
		if wait := due.Sub(r.now()); wait > 0 && !exempt {
			g.wait = wait
			return g, nil
		}
	}

	admitted, why, err := r.facilityAdmits(ctx, run, nodes)
	if err != nil {
		return g, err
	}
	g.dirty = setFacilityCeilingCondition(run, admitted, why, r.now())
	if !admitted {
		g.wait = waitingPollInterval
		return g, nil
	}

	if shaped && s.RampSeconds > 0 && pod != nil && rampableTest(t) {
		for i := range pod.Spec.Containers {
			if pod.Spec.Containers[i].Name != "runner" {
				continue
			}
			pod.Spec.Containers[i].Env = append(pod.Spec.Containers[i].Env,
				corev1.EnvVar{Name: envLoadRampSeconds, Value: strconv.FormatInt(s.RampSeconds, 10)},
				corev1.EnvVar{Name: envLoadRampSteps, Value: strconv.FormatInt(s.RampSteps, 10)},
			)
		}
	}
	return g, nil
}

// minWake folds one more requested wake into a running minimum, where 0 means
// none was requested.
func minWake(cur, next time.Duration) time.Duration {
	if next > 0 && (cur == 0 || next < cur) {
		return next
	}
	return cur
}
