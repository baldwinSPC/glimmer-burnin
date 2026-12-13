package verdict

import (
	"testing"

	"github.com/baldwinSPC/glimmer-burnin/pkg/contract"
	"github.com/baldwinSPC/glimmer-burnin/pkg/runner"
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

// cpuSpreads are cpu-bench's spreads across a CPU's cores and NUMA nodes, not
// across peer devices. They get no default gate on purpose: a heterogeneous
// part such as GB10 (A725 + X925) spreads widely when healthy (see
// config/samples/cpu-bench.yaml).
var cpuSpreads = map[string]bool{
	"fmaNodeSpreadPct":             true,
	"hostStreamTriadNodeSpreadPct": true,
	"fmaCoreSpreadPct":             true,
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
		if cpuSpreads[s] {
			continue
		}
		if s == "fmaThroughputSpreadPct" {
			continue // no published clockprobe image prints it yet; see spreadGateKinds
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
	healthy := map[string]string{"xidEvents": "0", "thermalMarginC": "30", "pcieLinkWidthDeficit": "0", "powerLimitRatioPct": "100"}
	if out := Evaluate(healthy, nil, hh); !out.Passed {
		t.Errorf("clean host-health: %+v", out)
	}
	// Drivers that hide the limits: declared n/a is skipped, not failed.
	hidden := map[string]bool{"thermalMarginC": true, "pcieLinkWidthDeficit": true, "powerLimitRatioPct": true}
	if out := Evaluate(map[string]string{"xidEvents": "0"}, hidden, hh); !out.Passed || len(out.NotEvaluated) != 3 {
		t.Errorf("hidden limits: %+v", out)
	}
	for _, bad := range []map[string]string{
		{"thermalMarginC": "2"}, {"pcieLinkWidthDeficit": "8"}, {"powerLimitRatioPct": "75"},
	} {
		m := map[string]string{"xidEvents": "0", "thermalMarginC": "30", "pcieLinkWidthDeficit": "0", "powerLimitRatioPct": "100"}
		for k, v := range bad {
			m[k] = v
		}
		if out := Evaluate(m, nil, hh); out.Passed {
			t.Errorf("%v must fail", bad)
		}
	}
}

func TestBaselineFreeGatesReturnsFreshSlice(t *testing.T) {
	a := BaselineFreeGates(contract.KindClockProbe)
	a[0].Value = "1"
	if b := BaselineFreeGates(contract.KindClockProbe); b[0].Value != PeerSpreadCeilingPct {
		t.Fatal("mutating a result leaked into the next call")
	}
}

func TestHostHealthDeviceLimitKeysParseToTheRegisteredNames(t *testing.T) {
	res := runner.Parse("host-health", "thermal_margin_c=12\npcie_link_width_deficit=n/a\npower_limit_ratio_pct=100\nxid_count=0\n", 0)
	for _, m := range []string{"thermalMarginC", "powerLimitRatioPct", "xidEvents"} {
		if _, ok := res.Metrics[m]; !ok {
			t.Errorf("%s missing from %v", m, res.Metrics)
		}
	}
	if !res.Unmeasurable["pcieLinkWidthDeficit"] {
		t.Errorf("pcieLinkWidthDeficit not declared unmeasurable: %+v", res)
	}
}
