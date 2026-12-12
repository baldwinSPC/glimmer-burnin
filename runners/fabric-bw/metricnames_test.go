// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package main

import (
	"bytes"
	"io"
	"os"
	"strings"
	"testing"

	"github.com/baldwinSPC/glimmer-burnin/pkg/contract"
	"github.com/baldwinSPC/glimmer-burnin/pkg/runner"
)

// The seam between this runner and the operator: the keys it prints must land
// on registered canonical names, and its echoed tool output must never be
// mistaken for a metric. Test-only imports; the image build strips *_test.go.

const kind = "fabric-bw"

// captureStdout runs f and returns what it printed, so the test asserts the
// runner's REAL emitters rather than a hand-copied literal.
func captureStdout(t *testing.T, f func()) string {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	orig := os.Stdout
	os.Stdout = w
	f()
	os.Stdout = orig
	_ = w.Close()
	var buf bytes.Buffer
	_, _ = io.Copy(&buf, r)
	return buf.String()
}

func clientStdout(t *testing.T) string {
	return captureStdout(t, func() {
		echo(phaseBandwidth, fixture(t, "fi_rdm_bw-m.txt"))
		echo(phaseLatency, fixture(t, "fi_rdm_pingpong-m.txt"))
		emitEvidence(providerInfo{Provider: "verbs;ofi_rxm", Domain: "mlx5_0"},
			linkReading{Class: "rdma", State: "ACTIVE", RateGbps: 400, RateKnown: true, Width: 4, WidthKnown: true}, true)
		metric("fabric_bandwidth_gbps", "96.01")
		metric("fabric_latency_us", "15.60")
		fin(exitPass, "measured over provider verbs;ofi_rxm")
	})
}

func TestEmittedKeysReachTheirCanonicalNames(t *testing.T) {
	out := clientStdout(t)
	res := runner.Parse(kind, out, exitPass)
	if res.Verdict != runner.VerdictPass {
		t.Fatalf("verdict = %v", res.Verdict)
	}
	want := map[string]string{
		"fabricProvider":      "verbs;ofi_rxm",
		"linkState":           "ACTIVE",
		"linkRateGbps":        "400",
		"linkWidth":           "4",
		"fabricBandwidthGbps": "96.01",
		"fabricLatencyUs":     "15.60",
	}
	for name, v := range want {
		if got := res.Metrics[name]; got != v {
			t.Errorf("%s = %q, want %q (metrics: %v)", name, got, v, res.Metrics)
		}
	}
	// Nothing else: the echoed fabtests rows, whose argv line carries
	// "-b=18522", must not have produced a key.
	if len(res.Metrics) != len(want) {
		t.Errorf("unexpected metrics: %v", res.Metrics)
	}
	if len(res.InvalidNames) != 0 {
		t.Errorf("invalid names: %v", res.InvalidNames)
	}
	if err := contract.ValidateMetrics(res.Metrics); err != nil {
		t.Errorf("ValidateMetrics: %v", err)
	}
	if !strings.HasPrefix(res.Message, "FABRIC_BW_PASS") {
		t.Errorf("Message = %q; the decision must be the last non-metric line", res.Message)
	}
}

// Every name this runner emits is registered, and the labels are registered
// as evidence so a gate on one is reported Unsound rather than failing every
// node forever.
func TestEmittedNamesAreRegisteredWithTheRightUse(t *testing.T) {
	for name, safe := range map[string]bool{
		"fabricBandwidthGbps": true,
		"fabricLatencyUs":     true,
		"linkRateGbps":        true,
		"linkWidth":           true,
		"fabricProvider":      false,
		"linkState":           false,
	} {
		if _, ok := contract.Lookup(name); !ok {
			t.Errorf("%s is not registered", name)
			continue
		}
		if got := contract.SafeToThresholdOn(name); got != safe {
			t.Errorf("SafeToThresholdOn(%s) = %v, want %v", name, got, safe)
		}
	}
}

// A netdev has no lane count: the width is declared n/a, not omitted and not 0.
func TestNetdevWidthIsDeclaredUnmeasurable(t *testing.T) {
	out := captureStdout(t, func() {
		emitEvidence(providerInfo{Provider: "tcp"},
			linkReading{Class: "netdev", State: "up", RateGbps: 100, RateKnown: true}, true)
	})
	res := runner.Parse(kind, out, exitPass)
	if !res.Unmeasurable["linkWidth"] {
		t.Errorf("linkWidth should be n/a for a netdev; metrics %v unmeasurable %v", res.Metrics, res.Unmeasurable)
	}
}

// With no link reading at all, only the provider is reported — never a zero.
func TestNoLinkReadingEmitsOnlyTheProvider(t *testing.T) {
	out := captureStdout(t, func() { emitEvidence(providerInfo{Provider: "tcp"}, linkReading{}, false) })
	res := runner.Parse(kind, out, exitPass)
	if len(res.Metrics) != 1 || res.Metrics["fabricProvider"] != "tcp" {
		t.Errorf("metrics = %v", res.Metrics)
	}
}

func TestProviderMismatchIsAFail(t *testing.T) {
	out := captureStdout(t, func() {
		emitEvidence(providerInfo{Provider: "tcp"}, linkReading{}, false)
		fin(exitFail, "%s", expectationFailure(config{expect: "cxi"}, providerInfo{Provider: "tcp"}))
	})
	res := runner.Parse(kind, out, exitFail)
	if res.Verdict != runner.VerdictFail || res.Metrics["fabricProvider"] != "tcp" {
		t.Errorf("verdict %v metrics %v", res.Verdict, res.Metrics)
	}
}

func TestSkipIsDeclared(t *testing.T) {
	out := captureStdout(t, func() { fin(exitSkip, "not half of a Pair") })
	if res := runner.Parse(kind, out, exitSkip); res.Verdict != runner.VerdictSkip {
		t.Errorf("verdict = %v, want Skip", res.Verdict)
	}
}
