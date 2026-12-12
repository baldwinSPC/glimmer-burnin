// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package verdict

import (
	"strings"
	"testing"

	"github.com/baldwinSPC/glimmer-burnin/pkg/contract"
)

// A predicted threshold evaluates exactly like any other — it fails closed —
// and its provenance reaches every applied gate and violation it produced, so
// the verdict can say which bars were predictions (#767).
func TestPredictedProvenanceReachesTheOutcome(t *testing.T) {
	ths := []contract.Threshold{
		{Metric: "hostToDeviceBandwidthGBs", Comparison: contract.GTE, Value: "32", Provenance: contract.ProvenancePredicted},
		{Metric: "deviceToHostBandwidthGBs", Comparison: contract.GTE, Value: "32"},
		{Metric: "peerReadBandwidthGBs", Comparison: contract.GTE, Value: "225", Provenance: contract.ProvenancePredicted},
		{Metric: "peerWriteBandwidthGBs", Comparison: contract.GTE, Value: "225", Provenance: contract.ProvenancePredicted},
	}
	out := Evaluate(map[string]string{
		"hostToDeviceBandwidthGBs": "55", "deviceToHostBandwidthGBs": "54", "peerReadBandwidthGBs": "100",
		// peerWriteBandwidthGBs is absent: a predicted gate still fails closed.
	}, nil, ths)

	if out.Passed {
		t.Fatal("a predicted floor the part fell under passed")
	}
	if len(out.Applied) != 2 || out.Applied[0].Provenance != contract.ProvenancePredicted || out.Applied[1].Provenance != "" {
		t.Errorf("applied provenance not carried: %+v", out.Applied)
	}
	if len(out.Violations) != 2 {
		t.Fatalf("violations: %+v", out.Violations)
	}
	for _, v := range out.Violations {
		if v.Provenance != contract.ProvenancePredicted {
			t.Errorf("violation %s lost its provenance: %+v", v.Metric, v)
		}
	}
	if out.Violations[1].Kind != KindNotReported {
		t.Errorf("a missing metric under a predicted gate is %s, want NotReported", out.Violations[1].Kind)
	}
}

func TestLintOnPredictedProvenance(t *testing.T) {
	for name, tc := range map[string]struct {
		th   contract.Threshold
		want string
	}{
		"predicted floor is clean": {
			contract.Threshold{Metric: "hostToDeviceBandwidthGBs", Comparison: contract.GTE, Value: "32", Provenance: contract.ProvenancePredicted}, ""},
		"predicted exact count is unsound": {
			contract.Threshold{Metric: "deviceCount", Comparison: contract.EQ, Value: "8", Provenance: contract.ProvenancePredicted}, "is not a bound"},
		"unknown provenance is unsound": {
			contract.Threshold{Metric: "hostToDeviceBandwidthGBs", Comparison: contract.GTE, Value: "32", Provenance: "guessed"}, "not recognised"},
	} {
		t.Run(name, func(t *testing.T) {
			probs := ValidateThresholds([]contract.Threshold{tc.th})
			if tc.want == "" {
				if len(probs) != 0 {
					t.Fatalf("want clean, got %v", probs)
				}
				return
			}
			if len(probs) != 1 || probs[0].Severity != SeverityUnsound || !strings.Contains(probs[0].Reason, tc.want) {
				t.Fatalf("want one Unsound problem mentioning %q, got %v", tc.want, probs)
			}
		})
	}
}
