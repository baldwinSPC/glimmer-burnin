// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package runners

import (
	"strings"
	"testing"

	"github.com/baldwinSPC/glimmer-burnin/internal/fabriccounters"
	"github.com/baldwinSPC/glimmer-burnin/pkg/contract"
	"github.com/baldwinSPC/glimmer-burnin/pkg/runner"
)

// Every name the shared fabric counter reader can emit (#948) must reach the
// operator unchanged, registered, under EVERY fabric runner's kind — the same
// lines come out of six runners, and an alias-table entry on one kind could
// otherwise rename a counter on that kind alone.

var fabricCounterRunners = []string{"fabric-bw", "fabric-soak", "gpudirect-rdma", "ib-write-bw", "nccl", "nccl-rocm"}

// fullFabricSummary is a summary with every figure present, so Metrics emits
// every name it knows.
func fullFabricSummary(serverEnd bool) []fabriccounters.FabricMetric {
	s := fabriccounters.FabricSummary{
		PortsRead: 2, ErrorCounters: 7, Errors: 3, ErrorDetail: []string{"mlx5_0/1 counters/symbol_error +3"},
		Pause: 1, Ecn: 2, CnpSent: 3, CnpHandled: 4, OutOfSequence: 5,
		HavePause: true, HaveEcn: true, HaveCnpSent: true, HaveCnpHandled: true, HaveOutOfSequence: true,
		FecCorrectedBits: 6, FecUncorrectable: 0, HaveFecCorrected: true, HaveUncorrectable: true,
		PreFecBer: 1e-8, SymbolErrorRate: 2.5e-12, HavePreFecBer: true, HaveSymbolErrorRate: true,
		Optics: fabriccounters.FabricOpticSummary{Read: 2, TempMaxC: 61.5, TempRiseC: 4, RxMinDbm: -3.2,
			BiasMaxMA: 7, HaveRise: true, HaveRx: true, HaveBias: true, Alarms: 0, Warnings: 1},
	}
	return s.Metrics(serverEnd)
}

func TestFabricCounterNamesSurviveEveryFabricRunnersParser(t *testing.T) {
	var lines []string
	want := map[string]string{}
	for _, end := range []bool{false, true} {
		for _, m := range fullFabricSummary(end) {
			lines = append(lines, m.Name+"="+m.Value)
			want[m.Name] = m.Value
		}
	}
	if len(want) < 18 {
		t.Fatalf("expected every fabric name, got %d: %v", len(want), want)
	}
	stdout := strings.Join(lines, "\n") + "\n"
	for _, dir := range fabricCounterRunners {
		kind, _ := kindForDir(dir)
		res := runner.Parse(string(kind), stdout, 0)
		if len(res.InvalidNames) != 0 {
			t.Errorf("%s: invalid names %v", dir, res.InvalidNames)
		}
		for name, v := range want {
			if got := res.Metrics[name]; got != v {
				t.Errorf("%s: %s = %q after parsing, want %q", dir, name, got, v)
			}
			if _, ok := contract.Lookup(name); !ok {
				t.Errorf("%s is emitted but not registered in pkg/contract", name)
			}
		}
	}
	for _, gate := range []string{"fabricErrorDelta", "serverFabricErrorDelta", "fabricPreFecBer",
		"fabricSymbolErrorRate", "fabricOpticAlarms", "fabricFecUncorrectableBlocksDelta"} {
		if !contract.SafeToThresholdOn(gate) {
			t.Errorf("%s is a gate the profiles write, but is not safe to threshold on", gate)
		}
	}
	for _, evidence := range []string{"fabricErrorDetail", "fabricPauseFramesDelta", "fabricEcnMarkedDelta"} {
		if contract.SafeToThresholdOn(evidence) {
			t.Errorf("%s is congestion or a label, evidence only, but is marked thresholdable", evidence)
		}
	}
}

func TestFabricSeriesArtifactIsLiftedOutBeforeTheScanner(t *testing.T) {
	v := uint64(4)
	var s fabriccounters.FabricSeries
	s.Add([]fabriccounters.FabricSeriesPoint{{Port: "mlx5_0/1", Window: 0, T: 60, Errors: &v}})
	stdout := "soakIterations=1\n" + s.Artifact() + "FABRIC_SOAK_PASS: ok\n"
	res := runner.Parse("fabric-soak", stdout, 0)
	if len(res.Artifacts) != 1 || res.Artifacts[0].Name != fabriccounters.FabricSeriesArtifact {
		t.Fatalf("artifacts = %+v", res.Artifacts)
	}
	if len(res.Metrics) != 1 || res.Metrics["soakIterations"] != "1" {
		t.Errorf("the series leaked into the metrics: %v", res.Metrics)
	}
}
