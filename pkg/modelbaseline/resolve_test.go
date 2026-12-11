package modelbaseline

import (
	"strings"
	"testing"

	"github.com/baldwinSPC/glimmer-burnin/pkg/contract"
	"github.com/baldwinSPC/glimmer-burnin/pkg/verdict"
)

// Known answers over 99 100 100 101 102: median 100, MAD 1, p05 99.2, p95
// 101.8, robust sigma 1.4826.
func TestResolveKnownAnswers(t *testing.T) {
	e, err := Build(fiveNodes(t), Options{Now: now})
	if err != nil {
		t.Fatal(err)
	}
	const key = "gemm/gemmTflops"
	for name, c := range map[string]struct {
		cmp  contract.Comparison
		rule contract.BaselineRule
		want string
	}{
		"quantile floor":   {contract.GTE, contract.BaselineRule{Quantile: "0.05"}, "99.2"},
		"quantile ceiling": {contract.LTE, contract.BaselineRule{Quantile: ".95"}, "101.8"},
		"sigma floor":      {contract.GTE, contract.BaselineRule{Sigma: "3"}, "95.5522"}, // 100 - 4.4478
		"sigma ceiling":    {contract.LTE, contract.BaselineRule{Sigma: "3"}, "104.448"}, // 104.4478, rounded UP
		"relative floor":   {contract.GTE, contract.BaselineRule{RelativeTolerance: "0.1"}, "90"},
		"relative ceiling": {contract.LTE, contract.BaselineRule{RelativeTolerance: "0.1"}, "110"},
	} {
		got, err := Resolve(e, key, c.cmp, c.rule)
		if err != nil || got.Value != c.want || got.Dist.N != 5 {
			t.Errorf("%s: %q %v, want %q", name, got.Value, err, c.want)
		}
	}
	for name, c := range map[string]struct {
		key  string
		cmp  contract.Comparison
		rule contract.BaselineRule
	}{
		"an exact comparison": {key, contract.EQ, contract.BaselineRule{Quantile: "0.5"}},
		"no form":             {key, contract.GTE, contract.BaselineRule{}},
		"two forms":           {key, contract.GTE, contract.BaselineRule{Quantile: "0.5", Sigma: "3"}},
		"quantile of one":     {key, contract.GTE, contract.BaselineRule{Quantile: "1"}},
		"negative sigma":      {key, contract.GTE, contract.BaselineRule{Sigma: "-1"}},
		"tolerance of one":    {key, contract.GTE, contract.BaselineRule{RelativeTolerance: "1"}},
		"absent metric":       {"gemm/nothingTflops", contract.GTE, contract.BaselineRule{Quantile: "0.5"}},
	} {
		if _, err := Resolve(e, c.key, c.cmp, c.rule); err == nil {
			t.Errorf("%s: resolved", name)
		}
	}
	// Four values are not an enforceable distribution.
	e4, _ := Build(fiveNodes(t)[:4], Options{Now: now})
	if _, err := Resolve(e4, key, contract.GTE, contract.BaselineRule{Quantile: "0.05"}); err == nil || !strings.Contains(err.Error(), "enforceable") {
		t.Errorf("four values: %v", err)
	}
}

func TestFormatBoundNeverTightens(t *testing.T) {
	for _, c := range []struct {
		v    float64
		up   bool
		want string
	}{
		{1.23456789, true, "1.23457"}, {1.23456789, false, "1.23456"},
		{-1.23456789, false, "-1.23457"}, {-1.23456789, true, "-1.23456"},
		{99.2, false, "99.2"}, {0, true, "0"}, {1234567, true, "1.23457e+06"},
	} {
		if got := FormatBound(c.v, c.up); got != c.want {
			t.Errorf("FormatBound(%v, up=%v) = %s, want %s", c.v, c.up, got, c.want)
		}
	}
}

func TestEntryBytesRoundTrip(t *testing.T) {
	e, _ := Build(fiveNodes(t), Options{Now: now})
	e.Revision = 1
	data, err := Marshal(e)
	if err != nil {
		t.Fatal(err)
	}
	back, err := DecodeEntry(data)
	if err != nil || back.InputDigest != e.InputDigest || back.Metrics["gemm/gemmTflops"].P05 != 99.2 {
		t.Fatalf("round trip: %+v %v", back, err)
	}
	if _, err := DecodeEntry([]byte(strings.Replace(string(data), `"schema"`, `"schemma"`, 1))); err == nil {
		t.Error("an unknown field decoded")
	}
	if len(ContentDigest(data)) != 64 {
		t.Error("digest is not SHA-256 hex")
	}
}

func TestJudgeFleetGroupsAndIndexes(t *testing.T) {
	var nodes []FleetNode
	for i, v := range []string{"100", "101", "99", "100", "102", "80"} {
		nodes = append(nodes, FleetNode{Node: string(rune('a' + i)), Group: "m",
			Metrics: map[string]string{"sustainedThroughputTflops": v, "xidEvents": "0"}})
	}
	nodes = append(nodes, FleetNode{Node: "unknown", Metrics: map[string]string{"sustainedThroughputTflops": "1"}})
	got, err := JudgeFleet([]contract.FleetGateSpec{
		{Metric: "xidEvents", Tail: "High"},
		{Metric: "sustainedThroughputTflops", Tail: "Low", MaxRobustZ: "3.5"},
	}, nodes)
	if err != nil {
		t.Fatal(err)
	}
	f := got["f"]
	if len(f) != 2 || f[0].Index != 0 || f[0].Outcome != verdict.FleetInlier || f[1].Index != 1 || f[1].Outcome != verdict.FleetOutlier {
		t.Errorf("slow node findings = %+v", f)
	}
	if u := got["unknown"]; len(u) != 2 || u[0].Outcome != verdict.FleetNotEvaluated {
		t.Errorf("a node with no model was judged: %+v", u)
	}
	if _, err := JudgeFleet([]contract.FleetGateSpec{{Metric: "m", Tail: "Sideways"}}, nodes); err == nil {
		t.Error("a malformed gate judged nodes")
	}
	if _, err := JudgeFleet([]contract.FleetGateSpec{{Metric: "m", Tail: "Low", MaxRobustZ: "x"}}, nodes); err == nil {
		t.Error("a non-numeric bound judged nodes")
	}
}

func TestGroupOfReadsEveryResult(t *testing.T) {
	g, err := GroupOf("n", "kernel=6.8", map[string]string{"gemmTflops": "1"}, map[string]string{"gpuName": "AMD Instinct MI300X", "deviceCount": "8"})
	if err != nil || g != "amd-instinct-mi300x-x8" {
		t.Errorf("group = %q %v", g, err)
	}
	if g, _ := GroupOf("n", "kernel=6.8", map[string]string{"gemmTflops": "1"}); g != "" {
		t.Errorf("no model evidence grouped as %q", g)
	}
}
