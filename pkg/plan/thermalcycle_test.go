package plan

import (
	"strings"
	"testing"

	api "github.com/baldwinSPC/glimmer-burnin/api/v1alpha1"
)

func thermalTests(mutate func(soak *api.BurnInTestSpec, others map[string]*Test)) []Test {
	soak := Test{Name: "soak", Spec: api.BurnInTestSpec{
		Kind: api.KindThermalSoak, DurationSeconds: 2700,
		Soak: &api.SoakSpec{SegmentSeconds: 900, ThermalCycle: &api.ThermalCycleSpec{IdleSeconds: 600, HealthTest: "health"}},
	}}
	health := Test{Name: "health", Spec: api.BurnInTestSpec{Kind: api.KindHostHealth}}
	reboot := Test{Name: "reboot", Spec: api.BurnInTestSpec{Kind: api.KindNodeCycle,
		Cycle: &api.CycleSpec{Method: api.CycleMethodReboot, Cycles: 1, ProbeTest: "fp"}}}
	flap := Test{Name: "flap", Spec: api.BurnInTestSpec{Kind: api.KindNodeCycle,
		Cycle: &api.CycleSpec{Method: api.CycleMethodLinkFlap, Cycles: 1, Interface: "eth1"}}}
	others := map[string]*Test{"health": &health, "reboot": &reboot, "flap": &flap}
	if mutate != nil {
		mutate(&soak.Spec, others)
	}
	return []Test{soak, health, reboot, flap}
}

func TestThermalCycles_OnePerSegment(t *testing.T) {
	spec := thermalTests(nil)[0].Spec
	if got := ThermalCycles(spec); got != 3 {
		t.Errorf("ThermalCycles = %d, want 3", got)
	}
	spec.DurationSeconds = 2000 // every segment is a full window
	if got := ThermalCycles(spec); got != 3 {
		t.Errorf("ThermalCycles over a remainder = %d, want 3", got)
	}
	spec.Soak.ThermalCycle = nil
	if got := ThermalCycles(spec); got != 0 {
		t.Errorf("ThermalCycles of a plain soak = %d, want 0", got)
	}
}

func TestRefuseMisplacedThermalCycle(t *testing.T) {
	if err := RefuseMisplacedThermalCycle(thermalTests(nil)); err != nil {
		t.Fatalf("a well-formed thermal cycle was refused: %v", err)
	}
	if err := RefuseMisplacedThermalCycle(thermalTests(func(s *api.BurnInTestSpec, _ map[string]*Test) {
		s.Soak.ThermalCycle.PowerCycleTest = "reboot"
	})); err != nil {
		t.Fatalf("a Reboot power cycle was refused: %v", err)
	}
	for name, tc := range map[string]struct {
		mutate func(*api.BurnInTestSpec, map[string]*Test)
		want   string
	}{
		"no health test":        {func(s *api.BurnInTestSpec, _ map[string]*Test) { s.Soak.ThermalCycle.HealthTest = "" }, "healthTest is required"},
		"an unknown health":     {func(s *api.BurnInTestSpec, _ map[string]*Test) { s.Soak.ThermalCycle.HealthTest = "nope" }, "matches 0"},
		"the soak as its check": {func(s *api.BurnInTestSpec, _ map[string]*Test) { s.Soak.ThermalCycle.HealthTest = "soak" }, "names the soak itself"},
		"a soak as the check": {func(_ *api.BurnInTestSpec, o map[string]*Test) {
			o["health"].Spec.Soak = &api.SoakSpec{SegmentSeconds: 900}
		}, "single-pod test"},
		"a pair health check": {func(_ *api.BurnInTestSpec, o map[string]*Test) { o["health"].Spec.Scope = api.ScopePair }, "not Node scope"},
		"pair scope":          {func(s *api.BurnInTestSpec, _ map[string]*Test) { s.Scope = api.ScopePair }, "Node scope only"},
		"a hair-trigger idle": {func(s *api.BurnInTestSpec, _ map[string]*Test) { s.Soak.ThermalCycle.IdleSeconds = 5 }, "idleSeconds"},
		"a link flap as the power cycle": {func(s *api.BurnInTestSpec, _ map[string]*Test) {
			s.Soak.ThermalCycle.PowerCycleTest = "flap"
		}, "PowerCycle or Reboot"},
		"not a node-cycle test": {func(s *api.BurnInTestSpec, _ map[string]*Test) {
			s.Soak.ThermalCycle.PowerCycleTest = "health"
		}, "PowerCycle or Reboot"},
		"more power cycles than the bound": {func(s *api.BurnInTestSpec, _ map[string]*Test) {
			s.Soak.ThermalCycle.PowerCycleTest = "reboot"
			s.DurationSeconds = 900 * (api.MaxCycles + 1)
		}, "node-cycle bound"},
	} {
		t.Run(name, func(t *testing.T) {
			err := RefuseMisplacedThermalCycle(thermalTests(tc.mutate))
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want one containing %q", err, tc.want)
			}
		})
	}
}
