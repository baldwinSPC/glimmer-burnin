package controller

import (
	"testing"

	burninv1alpha1 "github.com/baldwinSPC/glimmer-burnin/api/v1alpha1"
	burninplan "github.com/baldwinSPC/glimmer-burnin/pkg/plan"
)

// `burnin run` segments a journalled soak with pkg/plan's arithmetic and refuses
// one with pkg/plan's rules. A soak cut into different windows on the two paths
// folds different evidence, and a soak one path refuses and the other runs is
// two answers to one profile, so the two copies are held to each other here.
func TestSoakArithmeticAgreesWithTheCLIs(t *testing.T) {
	one := int32(1)
	three := int32(3)
	cases := []burninv1alpha1.BurnInTestSpec{
		{Kind: burninv1alpha1.KindThermalSoak, DurationSeconds: 3600},
		{Kind: burninv1alpha1.KindThermalSoak, DurationSeconds: 3600, Soak: &burninv1alpha1.SoakSpec{SegmentSeconds: 900}},
		{Kind: burninv1alpha1.KindThermalSoak, DurationSeconds: 3601, Soak: &burninv1alpha1.SoakSpec{SegmentSeconds: 900}},
		{Kind: burninv1alpha1.KindThermalSoak, DurationSeconds: 300, Soak: &burninv1alpha1.SoakSpec{SegmentSeconds: 300}},
		{Kind: burninv1alpha1.KindThermalSoak, Soak: &burninv1alpha1.SoakSpec{SegmentSeconds: 300}},
		{Kind: burninv1alpha1.KindThermalSoak, DurationSeconds: 3600, Soak: &burninv1alpha1.SoakSpec{SegmentSeconds: 299}},
		{Kind: burninv1alpha1.KindThermalSoak, DurationSeconds: 600, Soak: &burninv1alpha1.SoakSpec{SegmentSeconds: 900}},
		{Kind: burninv1alpha1.KindThermalSoak, DurationSeconds: 3600, RepeatCount: &three, Soak: &burninv1alpha1.SoakSpec{SegmentSeconds: 900}},
		{Kind: burninv1alpha1.KindThermalSoak, DurationSeconds: 3600, RepeatCount: &one, Soak: &burninv1alpha1.SoakSpec{SegmentSeconds: 900}},
		{Kind: burninv1alpha1.KindComputeSmoke, DurationSeconds: 3600, Soak: &burninv1alpha1.SoakSpec{SegmentSeconds: 900}},
	}
	for i := range cases {
		spec := cases[i]
		if got, want := burninplan.SegmentSeconds(&spec), segmentSeconds(&spec); got != want {
			t.Errorf("case %d: plan.SegmentSeconds = %d, operator %d", i, got, want)
		}
		if got, want := burninplan.SegmentsRequired(&spec), segmentsRequired(&spec); got != want {
			t.Errorf("case %d: plan.SegmentsRequired = %d, operator %d", i, got, want)
		}
		cliErr := burninplan.ValidateSoak("t", &spec)
		opErr := validateSoak(plannedTest{Name: "t", Spec: spec})
		if (cliErr == nil) != (opErr == nil) {
			t.Errorf("case %d: plan.ValidateSoak = %v, operator %v", i, cliErr, opErr)
		}
	}
	if burninplan.MinSegmentSeconds != minSegmentSeconds {
		t.Errorf("plan.MinSegmentSeconds = %d, operator %d", burninplan.MinSegmentSeconds, minSegmentSeconds)
	}
}
