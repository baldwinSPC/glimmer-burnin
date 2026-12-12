package controller

import (
	"context"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	burninv1alpha1 "github.com/baldwinSPC/glimmer-burnin/api/v1alpha1"
	"github.com/baldwinSPC/glimmer-burnin/pkg/rackpulse"
)

// The rack alignment of a Group pulse run (#686): the ranks' onsets, window and
// peaks, lined up at the end of the run against the power shelf's out-of-band
// readings. Evidence unless a threshold is set; never a pass without the shelf.

func alignStdout(root bool, onsetMs, peakW string) string {
	s := pulseStdout(root, "3000", "0.2", "0", "POWER_SWING_PASS")
	return strings.Replace(s, "POWER_SWING_PASS\n",
		"pulse_onset_lag_ms="+onsetMs+"\npulse_window_start_unix_ms=1750000000000\n"+
			"pulse_window_end_unix_ms=1750000060000\npulse_power_peak_w="+peakW+"\nPOWER_SWING_PASS\n", 1)
}

func alignedRun(t *testing.T, thresholds string) *harness {
	t.Helper()
	nodes := []string{"tray-a", "tray-b"}
	run := budgeted(groupRun("run1", "rack", nodes...), "2800")
	if thresholds != "" {
		run.Annotations[rackpulse.AlignmentAnnotation()] = thresholds
	}
	h := newHarness(t,
		wattsNode(nodes[0], "1400"), wattsNode(nodes[1], "1400"),
		rackPulseTest("rack-step", "pulse"),
		profile("rack", nil, false, testRef("rack-step")),
		run,
	)
	h.startGroup("run1", len(nodes))
	h.finishPod(h.rankPod("run1", 0), 0, alignStdout(true, "0.300", "4000"), "Completed")
	h.finishPod(h.rankPod("run1", 1), 0, alignStdout(false, "1.550", "4500"), "Completed")
	h.reconcileUntilSettled("run1")
	return h
}

// Without a threshold and without any out-of-band reading, the figures the
// ranks could give are reported, the alignment is unjudged, and the run's
// verdict is untouched: evidence decides nothing.
func TestRackAlign_NoShelfNoThresholdIsUnjudgedEvidence(t *testing.T) {
	h := alignedRun(t, "")
	run := h.run("run1")
	res := run.Status.Results[0]
	if res.Phase != burninv1alpha1.RunPassed || run.Status.Phase != burninv1alpha1.RunPassed {
		t.Fatalf("phase = %q / run %q, want Passed: evidence must not change a verdict: %s", res.Phase, run.Status.Phase, res.Message)
	}
	for k, v := range map[string]string{
		"pulseOnsetSpreadMs": "1.25", "pulsePowerPeakW": "8500", rackpulse.MetricAlignment: "unjudged",
	} {
		if res.Metrics[k] != v {
			t.Errorf("%s = %q, want %q (%v)", k, res.Metrics[k], v, res.Metrics)
		}
	}
	if _, ok := res.Metrics[rackpulse.MetricShelfPeak]; ok {
		t.Errorf("a shelf peak was reported with no shelf reading")
	}
	found := false
	for _, ne := range res.NotEvaluated {
		found = found || (ne.Metric == rackpulse.MetricShelfPeak && strings.Contains(ne.Reason, "no redfish-oob test"))
	}
	if !found {
		t.Errorf("no NotEvaluated entry says the shelf was not watched: %+v", res.NotEvaluated)
	}
}

// THE FAIL-CLOSED RULE at the operator: a threshold is set and nothing out of
// band watched the step, so the result is an Error and the run cannot pass.
func TestRackAlign_ThresholdWithoutShelfIsAnErrorNeverAPass(t *testing.T) {
	h := alignedRun(t, `{"maxOnsetSpreadMs":5}`)
	run := h.run("run1")
	res := run.Status.Results[0]
	if res.Phase != burninv1alpha1.RunError {
		t.Fatalf("result phase = %q, want Error: %s", res.Phase, res.Message)
	}
	if run.Status.Phase == burninv1alpha1.RunPassed {
		t.Errorf("run Passed with its rack alignment unjudged")
	}
	if !strings.Contains(res.Message, "never a pass") {
		t.Errorf("message does not say why: %q", res.Message)
	}
	h.assertNoStrandedCordons()
}

func TestRackAlign_MalformedThresholdIsRefusedAtStart(t *testing.T) {
	for _, c := range []struct {
		name, thresholds, kindMode, want string
	}{
		{"does not parse", `{"maxOnsetSpreadMS":5}`, "pulse", "unknown field"},
		{"nothing to judge", `{"maxOnsetSpreadMs":5}`, "soak", "no test in this run"},
	} {
		t.Run(c.name, func(t *testing.T) {
			nodes := []string{"tray-a", "tray-b"}
			run := budgeted(groupRun("run1", "rack", nodes...), "2800")
			run.Annotations[rackpulse.AlignmentAnnotation()] = c.thresholds
			h := newHarness(t,
				wattsNode(nodes[0], "1400"), wattsNode(nodes[1], "1400"),
				rackPulseTest("rack-step", c.kindMode),
				profile("rack", nil, false, testRef("rack-step")),
				run,
			)
			h.reconcileUntilSettled("run1")
			got := h.run("run1")
			if got.Status.Phase != burninv1alpha1.RunError {
				t.Fatalf("phase = %q, want Error", got.Status.Phase)
			}
			if len(got.Status.Results) == 0 || !strings.Contains(got.Status.Results[0].Message, c.want) {
				t.Errorf("refusal does not say %q: %+v", c.want, got.Status.Results)
			}
			if pods := h.pods("run1"); len(pods) != 0 {
				t.Errorf("%d pod(s) created for a refused run", len(pods))
			}
		})
	}
}

// The out-of-band path itself: a redfish-oob result's shelf series, read back
// from the run's artifact ConfigMap, lined up with the Group window.
func TestRackAlign_ShelfSeriesIsReadBackAndJudged(t *testing.T) {
	series := rackpulse.FormatShelfSeries([]rackpulse.ShelfSample{
		{UnixMs: 1749999990000, Shelf: "/redfish/v1/PowerEquipment/PowerShelves/1", Watts: 99999}, // before the window
		{UnixMs: 1750000010000, Shelf: "/redfish/v1/PowerEquipment/PowerShelves/1", Watts: 7000},
		{UnixMs: 1750000040000, Shelf: "/redfish/v1/PowerEquipment/PowerShelves/1", Watts: 9350},
	})
	for _, c := range []struct {
		name       string
		thresholds string
		phase      burninv1alpha1.RunPhase
		status     string
	}{
		{"evidence", "", burninv1alpha1.RunPassed, "evidence-only"},
		{"within the bars", `{"maxOnsetSpreadMs":5,"minShelfToNodePeakPct":80}`, burninv1alpha1.RunPassed, "pass"},
		{"shelf saw too little", `{"minShelfToNodePeakPct":150}`, burninv1alpha1.RunFailed, "fail"},
	} {
		t.Run(c.name, func(t *testing.T) {
			run := &burninv1alpha1.BurnInRun{ObjectMeta: metav1.ObjectMeta{Namespace: "burnin", Name: "run1", Annotations: map[string]string{}}}
			if c.thresholds != "" {
				run.Annotations[rackpulse.AlignmentAnnotation()] = c.thresholds
			}
			run.Status.Results = []burninv1alpha1.TestResult{
				{Name: "rack-step", Kind: burninv1alpha1.KindPowerSwing, Nodes: []string{"tray-a", "tray-b"}, Phase: burninv1alpha1.RunPassed,
					Metrics: map[string]string{"pulseOnsetSpreadMs": "1.25", "pulseWindowStartUnixMs": "1750000000000",
						"pulseWindowEndUnixMs": "1750000060000", "pulsePowerPeakW": "8500"}},
				{Name: "shelf", Kind: burninv1alpha1.KindRedfishOOB, Nodes: []string{"tray-a"}, Phase: burninv1alpha1.RunPassed,
					Artifacts: []burninv1alpha1.ArtifactRef{{Name: rackpulse.ShelfArtifact, ConfigMap: "run1-artifacts", Key: "shelf.tray-a.power-shelf.jsonl"}}},
			}
			cm := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: "burnin", Name: "run1-artifacts"},
				Data: map[string]string{"shelf.tray-a.power-shelf.jsonl": series}}
			h := newHarness(t, cm)
			p := &plan{Tests: []plannedTest{{Name: "rack-step", Spec: rackPulseTest("rack-step", "pulse").Spec}}}

			if err := h.r.applyRackPulseAlignment(context.Background(), run, p); err != nil {
				t.Fatal(err)
			}
			res := run.Status.Results[0]
			if res.Phase != c.phase || res.Metrics[rackpulse.MetricAlignment] != c.status {
				t.Fatalf("phase %q / alignment %q, want %q / %q: %s", res.Phase, res.Metrics[rackpulse.MetricAlignment], c.phase, c.status, res.Message)
			}
			if res.Metrics[rackpulse.MetricShelfPeak] != "9350" || res.Metrics[rackpulse.MetricShelfPct] != "110" ||
				res.Metrics[rackpulse.MetricShelfSamples] != "2" {
				t.Errorf("shelf figures = %v, want the in-window peak 9350 W, 110%% of 8500 W, from 2 readings", res.Metrics)
			}
			if c.phase == burninv1alpha1.RunFailed && (len(res.Violations) != 1 || res.Violations[0].Metric != rackpulse.MetricShelfPct) {
				t.Errorf("violations = %+v, want the shelf minimum", res.Violations)
			}

			// Re-entering finalize must not judge twice.
			before := len(res.Violations) + len(res.NotEvaluated)
			if err := h.r.applyRackPulseAlignment(context.Background(), run, p); err != nil {
				t.Fatal(err)
			}
			if after := len(run.Status.Results[0].Violations) + len(run.Status.Results[0].NotEvaluated); after != before {
				t.Errorf("a second pass added findings (%d -> %d)", before, after)
			}
		})
	}
}

// A shelf artifact whose payload is gone (evicted, deleted) is no shelf data.
func TestRackAlign_AnEvictedShelfSeriesIsNoData(t *testing.T) {
	run := &burninv1alpha1.BurnInRun{ObjectMeta: metav1.ObjectMeta{Namespace: "burnin", Name: "run1",
		Annotations: map[string]string{rackpulse.AlignmentAnnotation(): `{"maxShelfToNodePeakPct":200}`}}}
	run.Status.Results = []burninv1alpha1.TestResult{
		{Name: "rack-step", Kind: burninv1alpha1.KindPowerSwing, Nodes: []string{"a", "b"}, Phase: burninv1alpha1.RunPassed,
			Metrics: map[string]string{"pulseOnsetSpreadMs": "1", "pulseWindowStartUnixMs": "1", "pulseWindowEndUnixMs": "100", "pulsePowerPeakW": "10"}},
		{Name: "shelf", Kind: burninv1alpha1.KindRedfishOOB, Nodes: []string{"a"}, Phase: burninv1alpha1.RunPassed,
			Artifacts: []burninv1alpha1.ArtifactRef{{Name: rackpulse.ShelfArtifact, ConfigMap: "run1-artifacts", Key: "gone"}}},
	}
	h := newHarness(t)
	p := &plan{Tests: []plannedTest{{Name: "rack-step", Spec: rackPulseTest("rack-step", "pulse").Spec}}}
	if err := h.r.applyRackPulseAlignment(context.Background(), run, p); err != nil {
		t.Fatal(err)
	}
	if res := run.Status.Results[0]; res.Phase != burninv1alpha1.RunError || res.Metrics[rackpulse.MetricAlignment] != "unjudged" {
		t.Errorf("phase %q / alignment %q, want Error / unjudged", res.Phase, res.Metrics[rackpulse.MetricAlignment])
	}
}
