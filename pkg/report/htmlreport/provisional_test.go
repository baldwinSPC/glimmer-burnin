// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package htmlreport

import (
	"strings"
	"testing"

	"github.com/baldwinSPC/glimmer-burnin/pkg/contract"
)

// A pass against predicted bars says so in the banner, and names which gates
// were predicted (#767). The phase is still Passed; the words are not.
func TestAProvisionalPassIsLabelledInTheBanner(t *testing.T) {
	e := envelope("Passed",
		contract.TestResult{Name: "memory-bw", Kind: "memory-bw", Phase: "Passed", Nodes: []string{"n1"},
			Applied: []contract.AppliedGate{
				{Metric: "hostToDeviceBandwidthGBs", Comparison: "GreaterThanOrEqual", Value: "32", Provenance: "predicted"},
				{Metric: "deviceToHostBandwidthGBs", Comparison: "GreaterThanOrEqual", Value: "53"},
			}})
	// Deliberately NOT setting e.ProvisionalThresholds: the per-gate
	// provenance alone must be enough for the report to say it.
	m := md(t, in(e))
	banner := strings.SplitN(m, "\n\n", 3)[1]
	if !strings.Contains(banner, "PASS (provisional thresholds)") {
		t.Fatalf("banner does not say the pass is provisional:\n%s", banner)
	}
	if !strings.Contains(m, "memory-bw/hostToDeviceBandwidthGBs") || strings.Contains(m, "memory-bw/deviceToHostBandwidthGBs") {
		t.Errorf("the warning must name exactly the predicted gates:\n%s", m)
	}

	h := string(mustHTML(t, e))
	if !strings.Contains(h, "PASS (provisional thresholds)") {
		t.Error("the HTML banner does not say the pass is provisional")
	}
}

func TestAMeasuredPassIsNotProvisional(t *testing.T) {
	e := envelope("Passed",
		contract.TestResult{Name: "memory-bw", Kind: "memory-bw", Phase: "Passed", Nodes: []string{"n1"},
			Applied: []contract.AppliedGate{{Metric: "hostToDeviceBandwidthGBs", Comparison: "GreaterThanOrEqual", Value: "53"}}})
	if m := md(t, in(e)); strings.Contains(m, "provisional") || strings.Contains(m, "PROVISIONAL") {
		t.Errorf("a pass against measured gates is labelled provisional:\n%s", m)
	}
}

func mustHTML(t *testing.T, e *contract.Envelope) []byte {
	t.Helper()
	outs, err := New().Render(in(e))
	if err != nil {
		t.Fatal(err)
	}
	return outs[0].Data
}
