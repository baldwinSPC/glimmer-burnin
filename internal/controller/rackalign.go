package controller

import (
	"context"
	"fmt"
	"strings"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/log"

	burninv1alpha1 "github.com/baldwinSPC/glimmer-burnin/api/v1alpha1"
	"github.com/baldwinSPC/glimmer-burnin/pkg/identity"
	"github.com/baldwinSPC/glimmer-burnin/pkg/rackpulse"
	"github.com/baldwinSPC/glimmer-burnin/pkg/verdict"
)

// The rack alignment of a Group-scope pulse run (#686), at the end of the run.
//
// The ranks say when their step trains began and what their devices peaked
// at; pkg/group already folded those into the rack's onset spread, window and
// summed peak. What no rank can see is the power shelf. The run's redfish-oob
// tests poll it out of band and return their timed readings as the
// power-shelf.jsonl artifact, and only at the end of the run is every one of
// them in. So this runs in finalize, beside the fleet gates, and does three
// things: read the shelf series back from the run's artifact ConfigMap, hand
// both sides to pkg/rackpulse, and write the figures onto the Group result.
//
// The figures are EVIDENCE unless the BurnInRun carries the annotation
// burnin.glimmer.ai/rack-pulse-alignment. With it, a figure outside its bar
// moves the result from Passed to Failed, and a figure that could not be
// computed — no shelf reading in the window above all — moves it to Error. A
// rack the shelf did not watch has not been shown to step together, so it is
// never a pass. Nothing here touches the facility ceiling or the rack power
// budget: those decide whether the step may run, and this only reads what it
// did.

// refuseMalformedRackAlignment refuses, at start, an alignment annotation that
// does not parse or that no test in the run could satisfy. Read late, a bad
// threshold would turn every result Error at the end of a run that drew the
// rack's power for nothing.
func refuseMalformedRackAlignment(run *burninv1alpha1.BurnInRun, tests []plannedTest) error {
	raw, ok := run.Annotations[annotationRackPulseAlignment()]
	if !ok {
		return nil
	}
	if _, err := rackpulse.ParseThresholds(raw); err != nil {
		return err
	}
	for _, t := range tests {
		if isRackPulse(t) && pulseModeOf(&t.Spec) == "pulse" {
			return nil
		}
	}
	return fmt.Errorf("the BurnInRun annotation %s sets rack alignment thresholds, but no test in this run is a "+
		"Group-scope power-swing in pulse mode (runner.env %s=pulse) for them to judge",
		annotationRackPulseAlignment(), rackPulseModeEnv)
}

// isRackPulseStep reports whether a planned test is a Group pulse run.
func isRackPulseStep(t plannedTest) bool {
	return isRackPulse(t) && pulseModeOf(&t.Spec) == "pulse"
}

// applyRackPulseAlignment correlates every Group pulse result in the run with
// the run's shelf readings, in place, before the run's phase is decided. A
// read error on the artifact ConfigMap is returned so finalize retries; a
// ConfigMap or key that is simply gone is no shelf data, which is unjudged.
func (r *BurnInRunReconciler) applyRackPulseAlignment(ctx context.Context, run *burninv1alpha1.BurnInRun, p *plan) error {
	pulse := map[string]bool{}
	for _, t := range p.Tests {
		if isRackPulseStep(t) {
			pulse[t.Name] = true
		}
	}
	if len(pulse) == 0 {
		return nil
	}
	var th rackpulse.Thresholds
	var badBar error
	if raw, ok := run.Annotations[annotationRackPulseAlignment()]; ok {
		// Refused at start when malformed; failing here means it changed
		// after. A bar that cannot be read is not "no bar", so the results it
		// was meant to judge are unjudged.
		th, badBar = rackpulse.ParseThresholds(raw)
	}

	shelf, sources, err := r.shelfSeries(ctx, run)
	if err != nil {
		return err
	}

	for i := range run.Status.Results {
		res := &run.Status.Results[i]
		if !pulse[res.Name] || res.IsSynthetic() ||
			(res.Phase != burninv1alpha1.RunPassed && res.Phase != burninv1alpha1.RunFailed) {
			continue
		}
		if _, done := res.Metrics[rackpulse.MetricAlignment]; done {
			continue // a finalize that is re-entered must not judge twice
		}
		if badBar != nil {
			if res.Phase == burninv1alpha1.RunPassed {
				res.Phase = burninv1alpha1.RunError
				res.Message = clampStatusMessage("rack alignment unjudged: " + badBar.Error())
			}
			continue
		}
		a := rackpulse.Correlate(res.Metrics, shelf, sources, th)
		if res.Metrics == nil {
			res.Metrics = map[string]string{}
		}
		for k, v := range a.Metrics {
			res.Metrics[k] = v
		}
		for _, u := range a.Unjudged {
			res.NotEvaluated = append(res.NotEvaluated, burninv1alpha1.NotEvaluated{Metric: u.Metric, Reason: u.Reason})
		}
		for _, v := range a.Violations {
			res.Violations = append(res.Violations, burninv1alpha1.Violation{
				Index: int32(v.Index), Metric: v.Metric, Cause: string(verdict.CauseMeasurement), Kind: string(verdict.KindUnsatisfied), Reason: v.Reason, //nolint:gosec // G115: Index is 0..2
			})
		}
		if !th.Configured() || res.Phase != burninv1alpha1.RunPassed {
			continue
		}
		switch a.Status {
		case rackpulse.StatusFail:
			res.Phase = burninv1alpha1.RunFailed
			res.Message = clampStatusMessage("rack alignment: " + a.Violations[0].Reason)
		case rackpulse.StatusUnjudged:
			reasons := make([]string, 0, len(a.Unjudged))
			for _, u := range a.Unjudged {
				reasons = append(reasons, u.Metric+": "+u.Reason)
			}
			res.Phase = burninv1alpha1.RunError
			res.Message = clampStatusMessage(fmt.Sprintf("rack alignment unjudged (thresholds are set in %s, and a rack "+
				"alignment that could not be computed is never a pass): %s", annotationRackPulseAlignment(), strings.Join(reasons, "; ")))
		}
	}
	return nil
}

// shelfSeries gathers every power-shelf reading the run's redfish-oob tests
// returned, and how many of them returned a series at all. A source whose
// payload is gone or does not parse is not counted: data that cannot be read
// is no data, and the alignment is then unjudged rather than built on part of
// a series.
func (r *BurnInRunReconciler) shelfSeries(ctx context.Context, run *burninv1alpha1.BurnInRun) ([]rackpulse.ShelfSample, int, error) {
	var out []rackpulse.ShelfSample
	sources := 0
	cms := map[string]*corev1.ConfigMap{}
	for _, res := range run.Status.Results {
		if res.Kind != burninv1alpha1.KindRedfishOOB ||
			(res.Phase != burninv1alpha1.RunPassed && res.Phase != burninv1alpha1.RunFailed) {
			continue
		}
		for _, ref := range res.Artifacts {
			if ref.Name != rackpulse.ShelfArtifact || ref.Dropped != "" || ref.ConfigMap == "" || ref.Key == "" {
				continue
			}
			cm, seen := cms[ref.ConfigMap]
			if !seen {
				var got corev1.ConfigMap
				err := r.Get(ctx, types.NamespacedName{Namespace: run.Namespace, Name: ref.ConfigMap}, &got)
				switch {
				case apierrors.IsNotFound(err):
					cm = nil
				case err != nil:
					return nil, 0, err
				default:
					cm = &got
				}
				cms[ref.ConfigMap] = cm
			}
			if cm == nil {
				continue
			}
			payload, ok := cm.Data[ref.Key]
			if !ok {
				continue
			}
			samples, err := rackpulse.ParseShelfSeries(payload)
			if err != nil {
				log.FromContext(ctx).Info("rack alignment: a shelf series does not parse; not counted", "result", res.Name, "err", err.Error())
				continue
			}
			sources++
			out = append(out, samples...)
		}
	}
	return out, sources, nil
}

// annotationRackPulseAlignment is the BurnInRun annotation carrying the
// rack-pulse alignment thresholds, under the configured label domain.
func annotationRackPulseAlignment() string { return identity.Key(rackpulse.AlignmentAnnotationName) }
