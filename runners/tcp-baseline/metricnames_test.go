// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package main

import (
	"strings"
	"testing"

	"github.com/baldwinSPC/glimmer-burnin/pkg/contract"
	"github.com/baldwinSPC/glimmer-burnin/pkg/runner"
)

// Test-only imports; the image build deletes *_test.go.
func TestEmittedNamesObeyTheContract(t *testing.T) {
	out := strings.Join([]string{
		"tcpThroughputGbps=99.1", "tcpRetransmits=40", "tcpStreams=4",
		"tcpRetransmitRate=0.13", "tcpStreamImbalancePct=n/a", "tcpRttUs=115", "elapsedS=30",
	}, "\n")
	res := runner.Parse("tcp-baseline", out, 0)
	for name := range res.Metrics {
		if _, known := contract.Lookup(name); !known {
			t.Errorf("%q is not registered", name)
		}
	}
	if !res.Unmeasurable["tcpStreamImbalancePct"] {
		t.Errorf("a single-stream spread was not declared n/a: %v", res.Unmeasurable)
	}
}
