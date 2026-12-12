// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package main

import (
	"testing"

	"github.com/baldwinSPC/glimmer-burnin/pkg/contract"
)

// The runner cannot import pkg/contract (the image builds from `COPY *.go`), so
// it keeps its own table of deprecated ib* names. This holds it to the
// contract's: every neutral name it reports is registered, and every old name
// is the deprecated alias the contract resolves to that neutral name.
func TestDeprecatedIBNamesMatchTheContract(t *testing.T) {
	seen := map[string]bool{}
	for neutral, old := range deprecatedIBNames {
		if m, ok := contract.Lookup(neutral); !ok || m.Name != neutral {
			t.Errorf("%s is not a registered canonical metric", neutral)
		}
		if c, ok := contract.DeprecatedMetricReplacement(old); !ok || c != neutral {
			t.Errorf("contract: %s replaced by %q, %v; the runner reports it as %s", old, c, ok, neutral)
		}
		seen[old] = true
	}
	for old, c := range contract.MetricAliases() {
		if _, deprecated := contract.DeprecatedMetricReplacement(old); deprecated && !seen[old] {
			t.Errorf("contract deprecates %s (now %s) but this runner does not report it", old, c)
		}
	}
}
