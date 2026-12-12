// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package main

import (
	"bytes"
	"io"
	"os"
	"strings"
	"testing"

	"github.com/baldwinSPC/glimmer-burnin/pkg/contract"
	"github.com/baldwinSPC/glimmer-burnin/pkg/runner"
)

// The seam between this runner and the operator. These imports are test-only;
// the image build strips *_test.go, so the runner's own sources stay
// standard-library-only.

const kind = "hpl-mxp"

// captureStdout runs f with os.Stdout redirected, the way the operator sees it.
func captureStdout(t *testing.T, f func()) string {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	old := os.Stdout
	os.Stdout = w
	f()
	os.Stdout = old
	_ = w.Close()
	b, _ := io.ReadAll(r)
	return string(b)
}

// Everything rank 0 prints on a passing run reaches a REGISTERED canonical
// name, through the real parser, with no invalid names.
func TestRootStdoutReachesRegisteredNames(t *testing.T) {
	out := captureStdout(t, func() {
		metric("devices_visible", "8")
		var tl tally
		for _, s := range parseSolves(passingReport) {
			tl.add(s)
		}
		tl.emit(residualThresh)
		w := &watcher{devices: []*deviceWatch{{peakPowerW: 512.5, havePower: true, peakTempC: 81, sumTempC: 150, tempN: 2}},
			stop: make(chan struct{}), done: make(chan struct{})}
		close(w.done)
		w.finish()
		fin(exitPass, "1 solve(s) passed")
	})
	res := runner.Parse(kind, out, exitPass)
	if res.Verdict != runner.VerdictPass {
		t.Fatalf("verdict = %v, want Pass\n%s", res.Verdict, out)
	}
	if len(res.InvalidNames) != 0 {
		t.Errorf("invalid metric names: %v", res.InvalidNames)
	}
	if err := contract.ValidateMetrics(res.Metrics); err != nil {
		t.Errorf("ValidateMetrics: %v", err)
	}
	want := map[string]string{
		"hplMxpGflops":            "314700",
		"hplMxpPeakGflops":        "314700",
		"hplMxpScaledResidual":    "0.0012345",
		"hplMxpResidualThreshold": "16.0",
		"hplMxpResidualFailures":  "0",
		"hplMxpSolves":            "1",
		"hplMxpMatrixN":           "245760",
		"hplMxpGridRanks":         "8",
		"powerDrawW":              "512.5",
		"gpuTempC":                "81.0",
		"meanTempUnderLoadC":      "75.0",
	}
	for name, v := range want {
		if got, ok := res.Metrics[name]; !ok || got != v {
			t.Errorf("%s = %q (present=%v), want %q", name, got, ok, v)
		}
		if _, registered := contract.Lookup(name); !registered {
			t.Errorf("%s is emitted but not registered in pkg/contract", name)
		}
	}
	// Every solve metric is one answer about the collective; the per-node
	// ones keep the hottest tray. A group fold depends on both.
	for name := range want {
		c := contract.CombinationFor(name)
		if strings.HasPrefix(name, "hplMxp") && c != contract.CombineCollective {
			t.Errorf("%s combines %q across ranks, want Collective", name, c)
		}
		if !strings.HasPrefix(name, "hplMxp") && c != contract.CombineMax {
			t.Errorf("%s combines %q across ranks, want Max", name, c)
		}
	}
}

// A residual failure reaches the operator as a Fail through the real parser.
func TestAFailedResidualReachesTheOperatorAsAFail(t *testing.T) {
	solves := parseSolves(failingReport)
	code, why := jobOutcome(0, solves)
	out := captureStdout(t, func() {
		var tl tally
		for _, s := range solves {
			tl.add(s)
		}
		tl.emit(residualThresh)
		fin(code, "%s", why)
	})
	res := runner.Parse(kind, out, code)
	if res.Verdict != runner.VerdictFail {
		t.Fatalf("verdict = %v, want Fail", res.Verdict)
	}
	if res.Metrics["hplMxpResidualFailures"] != "1" {
		t.Errorf("hplMxpResidualFailures = %q, want 1", res.Metrics["hplMxpResidualFailures"])
	}
	if !strings.Contains(res.Message, "FAILED") {
		t.Errorf("message %q does not say the residual failed", res.Message)
	}
}

// The benchmark's own report, relayed into the merged container log, must not
// parse as metrics: its residual line has an '=' in it.
func TestRelayedBenchmarkOutputParsesAsProse(t *testing.T) {
	var buf bytes.Buffer
	pw := &prefixWriter{prefix: "[rochplmxp] | ", stderr: &buf}
	_, _ = pw.Write([]byte(passingReport + failingReport))
	pw.flush()
	res := runner.Parse(kind, buf.String(), 0)
	if len(res.Metrics) != 0 || len(res.InvalidNames) != 0 {
		t.Errorf("relayed benchmark output produced metrics %v / invalid names %v", res.Metrics, res.InvalidNames)
	}
	// And unprefixed it WOULD have — which is why the prefix exists.
	if raw := runner.Parse(kind, failingReport, 0); len(raw.InvalidNames) == 0 && len(raw.Metrics) == 0 {
		t.Error("precondition: the raw report no longer looks like key=value; this test is guarding nothing")
	}
}
