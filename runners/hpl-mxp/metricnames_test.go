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

// What `hpl-mxp-solver watch` prints for an eight-GPU node: the folded keys,
// then device_fold.h's printFold bookkeeping.
const watchOutput = `gpu_temp_c=81.0
mean_temp_under_load_c=75.0
power_draw_w=690.5
device_count=8
devices_visible=8
device_window_s=1800
device_concurrency=all
worst_device_index=3
worst_device_pci_bus_id=0000:3A:00.0
device_homogeneous=true
`

// Everything rank 0 prints on a passing run reaches a REGISTERED canonical
// name, through the real parser, with no invalid names.
func TestRootStdoutReachesRegisteredNames(t *testing.T) {
	out := captureStdout(t, func() {
		var tl tally
		for _, s := range parseSolves(passingReport) {
			tl.add(s)
		}
		tl.emit()
		forwardMetrics(watchOutput)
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
		"hplMxpGflops":            "381210.123",
		"hplMxpPeakGflops":        "381210.123",
		"hplMxpScaledResidual":    "0.0023456789",
		"hplMxpResidualThreshold": "16.0",
		"hplMxpResidualFailures":  "0",
		"hplMxpRefinementSteps":   "3",
		"hplMxpSolves":            "1",
		"hplMxpMatrixN":           "286720",
		"hplMxpGridRanks":         "8",
		"powerDrawW":              "690.5",
		"gpuTempC":                "81.0",
		"meanTempUnderLoadC":      "75.0",
		"deviceCount":             "8",
		"devicesVisible":          "8",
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
	for _, name := range []string{"powerDrawW", "gpuTempC", "meanTempUnderLoadC"} {
		if c := contract.CombinationFor(name); c != contract.CombineMax {
			t.Errorf("%s combines %q across ranks, want Max", name, c)
		}
	}
	for name := range want {
		if strings.HasPrefix(name, "hplMxp") && contract.CombinationFor(name) != contract.CombineCollective {
			t.Errorf("%s combines %q across ranks, want Collective", name, contract.CombinationFor(name))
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
		tl.emit()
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

// A solver that died before judging anything is an Error with no solve
// metric pretending otherwise.
func TestASolverErrorReachesTheOperatorAsAnError(t *testing.T) {
	code, why := jobOutcome(3, parseSolves(errorReport))
	out := captureStdout(t, func() { fin(code, "%s", why) })
	res := runner.Parse(kind, out, code)
	if res.Verdict != runner.VerdictError {
		t.Fatalf("verdict = %v, want Error", res.Verdict)
	}
}

// Whatever mpirun relays — the solver's report, its errors, Open MPI's own
// diagnostics, some of which are word=value — must reach the merged container
// log as prose, never as a metric.
const openMPIDiagnostic = "btl_tcp_if_include=eth0\n"

func TestRelayedSolverOutputParsesAsProse(t *testing.T) {
	var buf bytes.Buffer
	pw := &prefixWriter{prefix: "[hpl-mxp-solver] | ", stderr: &buf}
	_, _ = pw.Write([]byte(passingReport + failingReport + errorReport + openMPIDiagnostic))
	pw.flush()
	res := runner.Parse(kind, buf.String(), 0)
	if len(res.Metrics) != 0 || len(res.InvalidNames) != 0 {
		t.Errorf("relayed solver output produced metrics %v / invalid names %v", res.Metrics, res.InvalidNames)
	}
	// And unprefixed it WOULD have — which is why the prefix exists.
	if raw := runner.Parse(kind, openMPIDiagnostic, 0); len(raw.InvalidNames) == 0 && len(raw.Metrics) == 0 {
		t.Error("precondition: a bare word=value line no longer parses as a metric; this test is guarding nothing")
	}
}
