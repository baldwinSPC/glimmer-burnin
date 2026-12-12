package contract

import (
	"slices"
	"testing"
)

func TestDefaultPolicyAcceptsOnlyTheWholeDevice(t *testing.T) {
	p := DefaultAcceleratorModePolicy()
	got := p.Undeclared(map[string][]string{
		ModeDimensionMIG:              {"unsupported", "enabled"},
		ModeDimensionCC:               {"off"},
		ModeDimensionVirtualization:   {"passthrough", "vgpu"},
		ModeDimensionComputePartition: {"spx"},
		ModeDimensionMemoryPartition:  {"nps4"},
	})
	want := []string{"mig:enabled", "virtualization:vgpu", "memoryPartition:nps4"}
	if !slices.Equal(got, want) {
		t.Errorf("Undeclared = %v, want %v", got, want)
	}
	if p.Render() != "" {
		t.Errorf("the default renders as %q, want empty", p.Render())
	}
}

func TestPolicyParsesAndRendersCanonically(t *testing.T) {
	p, err := ParseAcceleratorModePolicy(" memoryPartition=nps4|nps1 , mig=any ")
	if err != nil {
		t.Fatal(err)
	}
	if got := p.Render(); got != "mig=enabled|disabled,memoryPartition=nps1|nps4" {
		t.Errorf("Render = %q", got)
	}
	again, err := ParseAcceleratorModePolicy(p.Render())
	if err != nil || again.Render() != p.Render() {
		t.Errorf("render does not round-trip: %q, %v", again.Render(), err)
	}
	for _, bad := range []string{"mig", "mig=", "mig=on", "nps=nps4", "mig=enabled,mig=disabled"} {
		if _, err := ParseAcceleratorModePolicy(bad); err == nil {
			t.Errorf("%q parsed", bad)
		}
	}
}

func TestEveryModeMetricIsARegisteredLabel(t *testing.T) {
	for _, d := range AcceleratorModeDimensions {
		m, ok := Lookup(d.Metric)
		if !ok || m.ThresholdUse != ThresholdUseEvidence {
			t.Errorf("%s: metric %s not registered as Evidence", d.Name, d.Metric)
		}
	}
}

func TestSplitObservedMode(t *testing.T) {
	if got := SplitObservedMode("disabled+ Enabled"); !slices.Equal(got, []string{"disabled", "enabled"}) {
		t.Errorf("got %v", got)
	}
	if got := SplitObservedMode(""); got != nil {
		t.Errorf("got %v", got)
	}
}
