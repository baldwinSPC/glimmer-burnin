package v1alpha1_test

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/serializer/json"

	burninv1alpha1 "github.com/baldwinSPC/glimmer-burnin/api/v1alpha1"
	"github.com/baldwinSPC/glimmer-burnin/pkg/contract"
	"github.com/baldwinSPC/glimmer-burnin/pkg/verdict"
)

// faultCounterEvidenceOnly are the registered fault counters no shipped sample
// gates, each with the reason. #950 found eight runners measuring a fault and
// nothing failing a node on it; nobody had decided to leave those ungated, it
// simply never came up. TestEveryFaultCounterIsGatedOrDeclared makes it come
// up: a new fault counter is either gated by a sample or listed here.
var faultCounterEvidenceOnly = map[string]string{
	"sdcDetections": "counts incidents of the same mismatches miscompares counts element by element; " +
		"miscompares is gated wherever this is reported",
	"eccCorrected": "corrected errors are ECC doing its job, and no fleet here has measured a ceiling; " +
		"nvidia-memory-coverage.yaml carries the LessThanOrEqual gates commented out, opt-in with a site's own figure",
	"eccCorrectedDram": "a subset of eccCorrected, itself evidence-only until a fleet measures a ceiling; it " +
		"names the memory (HBM/GDDR) rather than adding a verdict",
	"eccCorrectedSram": "a subset of eccCorrected, itself evidence-only until a fleet measures a ceiling; it " +
		"names the memory (on-die SRAM) rather than adding a verdict",
	"eccUncorrectedDram": "a subset of eccUncorrected, which is gated wherever it is reported; it names the " +
		"memory rather than adding a verdict",
	"eccUncorrectedSram": "a subset of eccUncorrected, which is gated wherever it is reported; it names the " +
		"memory rather than adding a verdict",
	"eccCorrectedLifetime": "the part's corrected-error history: gating it fails a node forever for errors " +
		"ECC repaired long ago. The window count, eccCorrected, is the one to bound (opt-in in " +
		"nvidia-memory-coverage.yaml)",
	"retentionBytesFlipped": "a coarser view of retentionBitFlips, which cpu-bench.yaml gates",
	"remappedRows": "host-health reports a lifetime total, and gating it failed a node forever for one " +
		"historical correctable remap; host-health gates remappedRowsFailure and remappedRowsPending instead. " +
		"dcgm-diag's window form is opt-in in node-acceptance.yaml because DCGM reports it N/A on GB10",
	"nicLinkDownEvents": "host-health fails the node on it in its own exit code; a sample gate would only add " +
		"a fail-closed check on hosts whose NIC probe cannot see the host netns",
	"soakConnectFailures": "a refusal at fabric-soak's control port before the fabric is touched: evidence " +
		"about the runner's restart timing, never about the link (#496)",
	"fabricCountersSaturated": "absent wherever /sys/class/infiniband is not visible in the pod (RDMA " +
		"namespace mode), so a default gate would fail nodes on pod configuration; gate it in a fabric " +
		"profile whose pods see the RDMA devices",
	"fabricFecUncorrectableBlocksDelta": "also counted in fabricErrorDelta, which fabric-soak.yaml gates; " +
		"mlx5 omits it rather than reporting n/a, so a gate of its own would fail every ConnectX node",

	// Node telemetry (#949): the sampler runs under `burnin run` only. The
	// operator does not publish node* metrics yet (docs/node-telemetry.md), so
	// a gate in a shipped sample would fail every in-cluster node closed. The
	// uncorrected ones belong under Equal 0, RequiredIfMeasurable, in a
	// `burnin run` profile; the amdgpu RAS family is added in init below.
	"nodeEdacUncorrectedErrors": nodeNotPublished + "; gate Equal 0 in a `burnin run` profile",
	"nodeMceUncorrectedErrors":  nodeNotPublished + "; gate Equal 0 in a `burnin run` profile",
	"nodeGpuEccUncorrectedErrors": nodeNotPublished + "; gate Equal 0 in a `burnin run` profile. In a " +
		"cluster the runners' own eccUncorrected is gated instead",
	"nodeFabricErrors": nodeNotPublished + "; gate Equal 0 in a `burnin run` profile. In a cluster the " +
		"fabric runners' fabricErrorDelta is gated instead",
	"nodeEdacCorrectedErrors": nodeNotPublished + "; and corrected DRAM errors are ECC doing its job, with " +
		"no measured ceiling",
	"nodeMceCorrectedErrors": nodeNotPublished + "; and corrected machine checks are the hardware recovering, " +
		"with no measured ceiling",
	"nodeGpuEccCorrectedErrors": nodeNotPublished + "; and, like eccCorrected, no fleet here has measured " +
		"a ceiling",
	"nodeCpuCoreThrottleEvents": nodeNotPublished + "; and throttling under a burn-in load says as much " +
		"about cooling as about the part, with no measured ceiling",
	"nodeCpuPackageThrottleEvents": nodeNotPublished + "; and throttling under a burn-in load says as much " +
		"about cooling as about the part, with no measured ceiling",
	"nodeUncleanStops": "reported only through the node agent's window sidecar (spec.nodeAgent), never by " +
		"`burnin run`, so a shipped-sample gate fails every node without the agent closed; gate it Equal 0 in " +
		"a profile that sets spec.nodeAgent (docs/node-agent.md)",
}

const nodeNotPublished = "node telemetry the operator does not publish yet, so a shipped-sample gate " +
	"fails every in-cluster node closed"

// The amdgpu RAS family (#953), uniformly: every block's ue and de counter is
// a fault the suite should fail a node on, and cannot from a shipped sample
// yet. Built from the registry so a new block is declared with its siblings;
// the prefix keeps the loop from declaring any other node counter.
func init() {
	for _, name := range contract.NodeTelemetryMetrics() {
		if strings.HasPrefix(name, "nodeAmdRas") && contract.IsFaultCounter(name) {
			faultCounterEvidenceOnly[name] = nodeNotPublished + "; gate Equal 0 in a `burnin run` " +
				"profile. In a cluster the -rocm runners fail on amdRas<Block>{Ue,De}Window themselves"
		}
	}
}

// sampleGate is one threshold from config/samples and where it came from.
type sampleGate struct {
	where string
	kind  burninv1alpha1.TestKind
	th    burninv1alpha1.Threshold
}

// sampleGates returns every threshold in config/samples: on BurnInTests, on
// inline profile entries, and on variants.
func sampleGates(t *testing.T) []sampleGate {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := burninv1alpha1.AddToScheme(scheme); err != nil {
		t.Fatalf("AddToScheme: %v", err)
	}
	decoder := json.NewSerializerWithOptions(
		json.DefaultMetaFactory, scheme, scheme,
		json.SerializerOptions{Yaml: true, Strict: true},
	)
	files, err := filepath.Glob(filepath.Join("..", "..", "config", "samples", "*.yaml"))
	if err != nil {
		t.Fatalf("glob samples: %v", err)
	}
	var out []sampleGate
	add := func(where string, kind burninv1alpha1.TestKind, ths []burninv1alpha1.Threshold) {
		for _, th := range ths {
			out = append(out, sampleGate{where: where, kind: kind, th: th})
		}
	}
	for _, file := range files {
		raw, err := os.ReadFile(file)
		if err != nil {
			t.Fatalf("read %s: %v", file, err)
		}
		for _, doc := range splitYAMLDocuments(string(raw)) {
			obj, _, err := decoder.Decode([]byte(doc), nil, nil)
			if err != nil {
				continue // TestSamplesDecodeStrictly owns that failure.
			}
			base := filepath.Base(file)
			switch o := obj.(type) {
			case *burninv1alpha1.BurnInTest:
				add(fmt.Sprintf("%s: BurnInTest %q", base, o.Name), o.Spec.Kind, o.Spec.Thresholds)
			case *burninv1alpha1.BurnInProfile:
				for i, pt := range o.Spec.Tests {
					var kind burninv1alpha1.TestKind
					if pt.Inline != nil {
						kind = pt.Inline.Kind
						add(fmt.Sprintf("%s: BurnInProfile %q test[%d]", base, o.Name, i), kind, pt.Inline.Thresholds)
					}
					for j, v := range pt.Variants {
						add(fmt.Sprintf("%s: BurnInProfile %q test[%d] variant[%d]", base, o.Name, i, j), kind, v.Thresholds)
					}
				}
			}
		}
	}
	if len(out) == 0 {
		t.Fatal("found no thresholds in config/samples, which cannot be right")
	}
	return out
}

// TestEveryFaultCounterIsGatedOrDeclared: every metric the registry marks as a
// fault counter is gated by some shipped sample, or is listed in
// faultCounterEvidenceOnly with the reason it is not (#950).
func TestEveryFaultCounterIsGatedOrDeclared(t *testing.T) {
	gated := map[string]string{}
	for _, g := range sampleGates(t) {
		if _, seen := gated[g.th.Metric]; !seen {
			gated[g.th.Metric] = g.where
		}
	}

	var counters []string
	for _, name := range contract.Registered() {
		if contract.IsFaultCounter(name) {
			counters = append(counters, name)
		}
	}
	sort.Strings(counters)
	if len(counters) == 0 {
		t.Fatal("the registry marks no fault counters, which cannot be right")
	}
	for _, name := range counters {
		where, isGated := gated[name]
		reason, declared := faultCounterEvidenceOnly[name]
		switch {
		case !isGated && !declared:
			t.Errorf("fault counter %q is measured and no shipped sample fails a node on it. Gate it in the "+
				"sample for the kind that reports it, or add it to faultCounterEvidenceOnly with the reason", name)
		case isGated && declared:
			t.Errorf("fault counter %q is gated (%s) AND listed as evidence-only (%q); drop the stale entry", name, where, reason)
		case declared && strings.TrimSpace(reason) == "":
			t.Errorf("fault counter %q is listed as evidence-only with no reason", name)
		}
	}
	for name := range faultCounterEvidenceOnly {
		if !contract.IsFaultCounter(name) {
			t.Errorf("faultCounterEvidenceOnly lists %q, which the registry does not mark as a fault counter", name)
		}
	}
}

// TestShippedZeroGatesTripAndPass evaluates every `Equal 0` gate in
// config/samples, the fault gates #950 added and enabled among them, against
// the four shapes a runner can report: a zero passes; a one fails; an absent
// metric fails whatever the applicability; and the runner's own n/a is not
// evaluated under RequiredIfMeasurable and fails under Required.
func TestShippedZeroGatesTripAndPass(t *testing.T) {
	checked := 0
	for _, g := range sampleGates(t) {
		th := g.th
		if th.Comparison != contract.EQ || th.Value != "0" {
			continue
		}
		checked++
		ths := []contract.Threshold{th}
		name := fmt.Sprintf("%s %s", g.where, th.Metric)

		if out := verdict.Evaluate(map[string]string{th.Metric: "0"}, nil, ths); len(out.Violations) != 0 {
			t.Errorf("%s: a healthy 0 does not pass: %v", name, out.Violations)
		}
		if out := verdict.Evaluate(map[string]string{th.Metric: "1"}, nil, ths); len(out.Violations) != 1 {
			t.Errorf("%s: a fault count of 1 does not trip the gate", name)
		}
		if out := verdict.Evaluate(map[string]string{}, nil, ths); len(out.Violations) != 1 {
			t.Errorf("%s: an unreported metric does not fail closed", name)
		}
		out := verdict.Evaluate(map[string]string{}, map[string]bool{th.Metric: true}, ths)
		if th.Applicability == contract.RequiredIfMeasurable {
			if len(out.Violations) != 0 || len(out.NotEvaluated) != 1 {
				t.Errorf("%s: a declared n/a under RequiredIfMeasurable should be not evaluated, got %+v", name, out)
			}
		} else if len(out.Violations) != 1 {
			t.Errorf("%s: a declared n/a under Required should fail, got %+v", name, out)
		}
	}
	if checked == 0 {
		t.Fatal("found no Equal 0 gate in config/samples, which cannot be right")
	}
}

// TestIssue950GatesAreShipped pins the gates #950 added, by sample and test,
// so a later edit cannot quietly drop one and leave the counter measured and
// ungated again. Opt-in gates (commented, waiting on a capability or a site
// number) are deliberately absent; docs/thresholds.md lists them.
func TestIssue950GatesAreShipped(t *testing.T) {
	want := map[string][]string{
		`node-acceptance.yaml: BurnInTest "dcgm-diagnostics"`:       {"eccDbeTotal", "pcieReplayErrors"},
		`node-acceptance.yaml: BurnInTest "host-fault-counters"`:    {"kernelFatalErrors", "pcieAerFatal"},
		`profile-soak.yaml: BurnInTest "thermal-soak-soak"`:         {"eccUncorrected"},
		`segmented-soak.yaml: BurnInTest "week-long-thermal-soak"`:  {"eccUncorrected"},
		`profile-extended.yaml: BurnInTest "thermal-soak-extended"`: {"eccUncorrected"},
		`mixed-fleet.yaml: BurnInTest "power-swing-any-vendor"`:     {"eccUncorrected"},
		`redfish-oob.yaml: BurnInTest "bmc-oob"`:                    {"cduUnhealthy", "powerShelfUnhealthy"},
		`fingerprint-probe.yaml: BurnInTest "fingerprint-probe"`: {
			"pcieGpuLinksDegraded", "pcieGpuLinksUnknown", "pcieNicLinksDegraded", "pcieNicLinksUnknown",
			"pcieNvmeLinksDegraded", "pcieNvmeLinksUnknown", "pcieOtherLinksDegraded", "pcieOtherLinksUnknown",
			"dimmsBelowRatedSpeed", "gpuVbiosMixed", "nicFirmwareMixed",
			"nvmeFirmwareMixed", "fecUncorrectableBlocksDelta", "opticAlarms",
		},
		`predicted-mi300x-8.yaml: BurnInTest "mi300x-8-gpu-burn"`: {"eccUncorrected"},
		`predicted-mi325x-8.yaml: BurnInTest "mi325x-8-gpu-burn"`: {"eccUncorrected"},
		`predicted-mi355x-8.yaml: BurnInTest "mi355x-8-gpu-burn"`: {"eccUncorrected"},
	}
	have := map[string]map[string]bool{}
	for _, g := range sampleGates(t) {
		if have[g.where] == nil {
			have[g.where] = map[string]bool{}
		}
		have[g.where][g.th.Metric] = true
	}
	for where, metrics := range want {
		if have[where] == nil {
			t.Errorf("%s: no such gated test in config/samples (renamed?)", where)
			continue
		}
		for _, m := range metrics {
			if !have[where][m] {
				t.Errorf("%s no longer gates %s; it is a fault the runner measures (#950)", where, m)
			}
		}
	}
}
