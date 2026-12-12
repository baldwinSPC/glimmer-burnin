package plan

import (
	"fmt"
	"strings"

	api "github.com/baldwinSPC/glimmer-burnin/api/v1alpha1"
)

// ThermalCycles is how many load/cool-down cycles a thermal cycling soak runs:
// one per segment, every segment a full window (see SoakSpec.SegmentSeconds).
// Zero for a test that is not a thermal cycling soak.
func ThermalCycles(spec api.BurnInTestSpec) int32 {
	s := spec.Soak
	if s == nil || s.ThermalCycle == nil || s.SegmentSeconds <= 0 || spec.DurationSeconds <= 0 {
		return 0
	}
	n := spec.DurationSeconds / s.SegmentSeconds
	if spec.DurationSeconds%s.SegmentSeconds != 0 {
		n++
	}
	return max(n, 1)
}

// RefuseMisplacedThermalCycle rejects a thermal cycling soak (#943) that
// cannot be carried out as written. Shared by both dispatchers; `burnin run`
// then refuses the feature itself, because a loop that may reboot the machine
// cannot be driven from that machine.
//
// The health test is the fail-closed half of the feature, so it must resolve
// to exactly one other Node-scope test that renders a verdict of its own in
// one pod: not a soak, not a node-cycle loop, not another thermal cycle. The
// power cycle reuses a node-cycle test's method, so it must name one whose
// method reboots the node; and because every cycle then reboots the node, the
// cycle count is held to the node-cycle bound.
func RefuseMisplacedThermalCycle(tests []Test) error {
	var bad []string
	byName := map[string][]Test{}
	for _, t := range tests {
		byName[t.Name] = append(byName[t.Name], t)
	}
	for _, t := range tests {
		if t.Spec.Soak == nil || t.Spec.Soak.ThermalCycle == nil {
			continue
		}
		tc := t.Spec.Soak.ThermalCycle
		if t.Spec.Scope != "" && t.Spec.Scope != api.ScopeNode {
			bad = append(bad, fmt.Sprintf("test %q: spec.soak.thermalCycle is Node scope only; a cool-down and a health check are about one node", t.Name))
		}
		if tc.IdleSeconds < 60 {
			bad = append(bad, fmt.Sprintf("test %q: spec.soak.thermalCycle.idleSeconds is %d; below 60 a part does not cool enough to cycle", t.Name, tc.IdleSeconds))
		}
		if tc.MaxEccGrowth != nil && *tc.MaxEccGrowth < 0 {
			bad = append(bad, fmt.Sprintf("test %q: spec.soak.thermalCycle.maxEccGrowth must not be negative", t.Name))
		}
		switch h := byName[tc.HealthTest]; {
		case tc.HealthTest == "":
			bad = append(bad, fmt.Sprintf("test %q: spec.soak.thermalCycle.healthTest is required — a cycle with no health check after it finds nothing", t.Name))
		case tc.HealthTest == t.Name:
			bad = append(bad, fmt.Sprintf("test %q: spec.soak.thermalCycle.healthTest names the soak itself", t.Name))
		case len(h) != 1:
			bad = append(bad, fmt.Sprintf("test %q: spec.soak.thermalCycle.healthTest %q matches %d planned executions, want exactly one", t.Name, tc.HealthTest, len(h)))
		case h[0].Spec.Scope != "" && h[0].Spec.Scope != api.ScopeNode:
			bad = append(bad, fmt.Sprintf("test %q: spec.soak.thermalCycle.healthTest %q is not Node scope", t.Name, tc.HealthTest))
		case h[0].Spec.Soak != nil || h[0].Spec.Kind == api.KindNodeCycle:
			bad = append(bad, fmt.Sprintf("test %q: spec.soak.thermalCycle.healthTest %q must be a single-pod test, not a soak or a node-cycle loop", t.Name, tc.HealthTest))
		}
		if tc.PowerCycleTest == "" {
			continue
		}
		switch pc := byName[tc.PowerCycleTest]; {
		case len(pc) != 1:
			bad = append(bad, fmt.Sprintf("test %q: spec.soak.thermalCycle.powerCycleTest %q matches %d planned executions, want exactly one", t.Name, tc.PowerCycleTest, len(pc)))
		case pc[0].Spec.Kind != api.KindNodeCycle || pc[0].Spec.Cycle == nil ||
			(pc[0].Spec.Cycle.Method != api.CycleMethodPowerCycle && pc[0].Spec.Cycle.Method != api.CycleMethodReboot):
			bad = append(bad, fmt.Sprintf("test %q: spec.soak.thermalCycle.powerCycleTest %q must be a %s test whose method is PowerCycle or Reboot", t.Name, tc.PowerCycleTest, api.KindNodeCycle))
		}
		if n := ThermalCycles(t.Spec); n > api.MaxCycles {
			bad = append(bad, fmt.Sprintf("test %q: %d thermal cycles would power-cycle the node %d times, past the %d node-cycle bound; lengthen segmentSeconds or shorten durationSeconds", t.Name, n, n, api.MaxCycles))
		}
	}
	if len(bad) == 0 {
		return nil
	}
	return fmt.Errorf("%d thermal cycling soak(s) cannot be run as written, so the run is refused before any node is touched: %s",
		len(bad), strings.Join(bad, "; "))
}
