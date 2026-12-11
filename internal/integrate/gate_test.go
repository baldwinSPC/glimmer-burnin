// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package integrate

import (
	"strings"
	"testing"
	"time"

	"github.com/baldwinSPC/glimmer-burnin/pkg/contract"
)

// probeEnv is a terminal run on one node whose fingerprint-probe result carries
// serial digests.
func probeEnv(id, node, phase string, at time.Time, metrics map[string]string) *contract.Envelope {
	pr := contract.TestResult{Name: "fingerprint", Kind: "FingerprintProbe", Scope: "Node", Phase: phase,
		Nodes: []string{node}, Metrics: metrics,
		Applied: []contract.AppliedGate{{Metric: "m", Comparison: ">=", Value: "1"}}}
	e := env(phase, pr)
	e.DeliveryID, e.SentAt = id, at
	e.Run.UID = "uid-" + id
	return e
}

func scanOf(es ...*contract.Envelope) func(func(*contract.Envelope) error) error {
	return func(fn func(*contract.Envelope) error) error {
		for _, e := range es {
			if err := fn(e); err != nil {
				return err
			}
		}
		return nil
	}
}

func TestSerialDigestMatchesTheProbe(t *testing.T) {
	// sha256("SN123"), first 16 hex.
	if got := SerialDigest("  SN123\n"); got != "eaa51384b8e9f0c1" {
		t.Fatalf("digest %q", got)
	}
	if SerialDigest("SN123") != SerialDigest(" SN123 ") {
		t.Error("whitespace changes the digest")
	}
	for _, p := range []string{"", "  ", "To Be Filled By O.E.M.", "Default string", "0"} {
		if SerialDigest(p) != "" {
			t.Errorf("placeholder %q digested", p)
		}
	}
}

func TestGateAnswersFromTheNodesLatestVerdict(t *testing.T) {
	t0 := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)
	gpu := SerialDigest("GPU-A") + "," + SerialDigest("GPU-B")
	cases := []struct {
		name   string
		envs   []*contract.Envelope
		serial string
		want   GateAnswer
		node   string
	}{
		{"pass", []*contract.Envelope{probeEnv("a", "n1", "Passed", t0, map[string]string{"gpuSerialDigests": gpu})}, "GPU-B", GatePass, "n1"},
		{"system serial", []*contract.Envelope{probeEnv("a", "n1", "Passed", t0, map[string]string{"systemSerialDigest": SerialDigest("SYS1")})}, "SYS1", GatePass, "n1"},
		{"fail", []*contract.Envelope{func() *contract.Envelope {
			e := probeEnv("a", "n1", "Failed", t0, map[string]string{"gpuSerialDigests": gpu})
			e.Results[0].Violations = []contract.Violation{{Cause: "Measurement"}}
			return e
		}()}, "GPU-A", GateFail, "n1"},
		{"never seen", []*contract.Envelope{probeEnv("a", "n1", "Passed", t0, map[string]string{"gpuSerialDigests": gpu})}, "GPU-Z", GateUnknown, ""},
		{"inconclusive is unknown", []*contract.Envelope{probeEnv("a", "n1", "Error", t0, map[string]string{"gpuSerialDigests": gpu})}, "GPU-A", GateUnknown, "n1"},
		{"baseline is unknown", []*contract.Envelope{func() *contract.Envelope {
			e := probeEnv("a", "n1", "Passed", t0, map[string]string{"gpuSerialDigests": gpu})
			e.Baseline = true
			return e
		}()}, "GPU-A", GateUnknown, "n1"},
		{"in two nodes", []*contract.Envelope{
			probeEnv("a", "n1", "Passed", t0, map[string]string{"gpuSerialDigests": gpu}),
			probeEnv("b", "n2", "Passed", t0, map[string]string{"gpuSerialDigests": gpu})}, "GPU-A", GateUnknown, ""},
		{"moved card follows its last sighting", []*contract.Envelope{
			probeEnv("a", "n1", "Passed", t0, map[string]string{"gpuSerialDigests": gpu}),
			probeEnv("b", "n1", "Passed", t0.Add(time.Hour), map[string]string{"gpuSerialDigests": SerialDigest("GPU-C")}),
			probeEnv("c", "n2", "Failed", t0.Add(2*time.Hour), map[string]string{"gpuSerialDigests": gpu})}, "GPU-A", GateFail, "n2"},
		{"empty history", nil, "GPU-A", GateUnknown, ""},
	}
	for _, c := range cases {
		got, err := Gate(scanOf(c.envs...), c.serial)
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		if got.Answer != c.want || got.Node != c.node {
			t.Errorf("%s: got %+v", c.name, got)
		}
	}
	if _, err := Gate(scanOf(), "Default string"); err == nil {
		t.Error("a placeholder serial was accepted")
	}
}

func TestNameMap(t *testing.T) {
	m, err := ParseNameMap(strings.NewReader("# c\n\ngpu-01 gpu-01.dc1\n"))
	if err != nil || m["gpu-01"] != "gpu-01.dc1" {
		t.Fatalf("%v %v", m, err)
	}
	for _, bad := range []string{"a", "a b c", "a x\na y", "a x\nb x"} {
		if _, err := ParseNameMap(strings.NewReader(bad)); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
	out, err := m.Apply(map[string]NodeVerdict{"gpu-01": {Node: "gpu-01"}, "gpu-02": {Node: "gpu-02"}})
	if err != nil || out["gpu-01.dc1"].Node != "gpu-01.dc1" || out["gpu-02"].Node != "gpu-02" {
		t.Fatalf("%v %v", out, err)
	}
	if _, err := m.Apply(map[string]NodeVerdict{"gpu-01": {}, "gpu-01.dc1": {}}); err == nil {
		t.Error("two nodes to one object accepted")
	}
}
