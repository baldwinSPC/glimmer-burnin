// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package controller

import (
	"testing"

	burninv1alpha1 "github.com/baldwinSPC/glimmer-burnin/api/v1alpha1"
)

func TestPinPlanRecordsAnEstimate(t *testing.T) {
	capN := int32(2)
	run := &burninv1alpha1.BurnInRun{
		Spec: burninv1alpha1.BurnInRunSpec{MaxConcurrentNodes: &capN},
	}
	run.Annotations = map[string]string{nodePowerAnnotation(): "1000"}
	p := &plan{Version: 1, Targets: []string{"a", "b", "c", "d"}, Tests: []plannedTest{
		{Name: "soak", Spec: burninv1alpha1.BurnInTestSpec{DurationSeconds: 3600}},
	}}
	if err := pinPlan(run, p); err != nil {
		t.Fatal(err)
	}
	e := run.Status.Estimate
	if e == nil || e.TotalSeconds != 7200 || e.NodeHours != "4.0" || e.EnergyKWh != "4.0" ||
		len(e.Tests) != 1 || e.Tests[0].Waves != 2 {
		t.Fatalf("estimate = %+v", e)
	}
}
