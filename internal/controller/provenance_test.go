// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package controller

import (
	"testing"

	"github.com/baldwinSPC/glimmer-burnin/pkg/contract"
	"github.com/baldwinSPC/glimmer-burnin/pkg/verdict"
)

// The crossing from the evaluator into the stored verdict keeps each gate's
// provenance, or a pass against predicted bars is recorded in the cluster as a
// pass against measured ones (#767).
func TestStatusKeepsPredictedProvenance(t *testing.T) {
	out := verdict.Evaluate(
		map[string]string{"hostToDeviceBandwidthGBs": "55", "peerReadBandwidthGBs": "100"}, nil,
		[]contract.Threshold{
			{Metric: "hostToDeviceBandwidthGBs", Comparison: contract.GTE, Value: "32", Provenance: contract.ProvenancePredicted},
			{Metric: "peerReadBandwidthGBs", Comparison: contract.GTE, Value: "225", Provenance: contract.ProvenancePredicted},
		})
	if a := appliedFor(out); len(a) != 1 || a[0].Provenance != "predicted" {
		t.Errorf("applied: %+v", a)
	}
	if v := violationsFor(out); len(v) != 1 || v[0].Provenance != "predicted" {
		t.Errorf("violations: %+v", v)
	}
}
