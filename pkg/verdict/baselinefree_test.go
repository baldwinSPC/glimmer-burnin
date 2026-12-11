package verdict

import (
	"testing"

	"github.com/baldwinSPC/glimmer-burnin/pkg/contract"
)

// Every default must be one the authoring linter accepts for its own kind;
// otherwise the project would ship a profile its own check calls unsound.
func TestBaselineFreeGatesAreLintClean(t *testing.T) {
	for kind := range spreadGateKinds {
		if ps := ValidateThresholdsForKind(kind, BaselineFreeGates(kind)); len(ps) != 0 {
			t.Errorf("%s: %v", kind, ps)
		}
	}
	if ps := ValidateThresholdsForKind(contract.KindHostHealth, BaselineFreeGates(contract.KindHostHealth)); len(ps) != 0 {
		t.Errorf("host-health: %v", ps)
	}
}

func TestBaselineFreeGatesCoverEverySpread(t *testing.T) {
	seen := map[string]bool{}
	for kind := range spreadGateKinds {
		for _, th := range BaselineFreeGates(kind) {
			seen[th.Metric] = true
		}
	}
	for _, s := range contract.SpreadMetrics {
		if s == "hostToDeviceBandwidthSpreadPct" {
			continue // memory-bw is vendor-shared and only ROCm prints it
		}
		if !seen[s] {
			t.Errorf("spread %s has no default gate on any kind", s)
		}
	}
}

func TestBaselineFreeGatesUnknownKinds(t *testing.T) {
	for _, k := range []contract.TestKind{contract.KindCustom, "somebody-elses"} {
		if g := BaselineFreeGates(k); g != nil {
			t.Errorf("%s: got %v, want none", k, g)
		}
	}
}

func TestBaselineFreeGatesEvaluate(t *testing.T) {
	gates := BaselineFreeGates(contract.KindThermalSoak)

	t.Run("one slow peer fails", func(t *testing.T) {
		out := Evaluate(map[string]string{"sustainedClockSpreadPct": "31.5"}, nil, gates)
		if out.Passed || len(out.Violations) != 1 || out.Violations[0].Kind != KindUnsatisfied {
			t.Fatalf("outcome = %+v", out)
		}
	})
	t.Run("tight board passes", func(t *testing.T) {
		out := Evaluate(map[string]string{"sustainedClockSpreadPct": "2.5"}, nil, gates)
		if !out.Passed || len(out.Applied) != 1 {
			t.Fatalf("outcome = %+v", out)
		}
	})
	t.Run("single device is not evaluated, not failed", func(t *testing.T) {
		out := Evaluate(nil, map[string]bool{"sustainedClockSpreadPct": true}, gates)
		if !out.Passed || len(out.NotEvaluated) != 1 {
			t.Fatalf("outcome = %+v", out)
		}
	})
	t.Run("absent spread still fails closed", func(t *testing.T) {
		out := Evaluate(map[string]string{}, nil, gates)
		if out.Passed || out.Violations[0].Kind != KindNotReported {
			t.Fatalf("outcome = %+v", out)
		}
	})

	hh := BaselineFreeGates(contract.KindHostHealth)
	if out := Evaluate(map[string]string{}, nil, hh); out.Passed {
		t.Error("host-health without xidEvents must fail closed")
	}
	if out := Evaluate(map[string]string{"xidEvents": "1"}, nil, hh); out.Passed {
		t.Error("an Xid must fail")
	}
	if out := Evaluate(map[string]string{"xidEvents": "0"}, nil, hh); !out.Passed {
		t.Errorf("clean host-health: %+v", out)
	}
}

func TestBaselineFreeGatesReturnsFreshSlice(t *testing.T) {
	a := BaselineFreeGates(contract.KindClockProbe)
	a[0].Value = "1"
	if b := BaselineFreeGates(contract.KindClockProbe); b[0].Value != PeerSpreadCeilingPct {
		t.Fatal("mutating a result leaked into the next call")
	}
}
