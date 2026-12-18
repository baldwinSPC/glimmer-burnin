// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package runners

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/baldwinSPC/glimmer-burnin/pkg/contract"
	"github.com/baldwinSPC/glimmer-burnin/pkg/runner"
)

// Every key p2p-link-soak prints reaches a registered canonical name (#941).
//
// It lives here for the reason memorybw_metricnames_test.go does: a Go file
// beside a .cc/.cu breaks `go build`. The keys are read from the engine's own
// fprintf format strings rather than from captured stdout — no hardware has run
// this runner yet, and a fixture of imagined output would assert nothing — so
// a key added to p2p_soak.h without a registry entry fails here.
func TestP2PLinkSoakKeysReachRegisteredNames(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join(commonDir, "p2p_soak.h"))
	if err != nil {
		t.Fatal(err)
	}
	keyRe := regexp.MustCompile(`"([a-z][a-z0-9_]*)=%`)
	keys := map[string]bool{}
	for _, m := range keyRe.FindAllStringSubmatch(string(raw), -1) {
		keys[m[1]] = true
	}
	// The two counters are printed through a table, not a literal format.
	keys["p2p_link_errors"] = true
	keys["p2p_link_uncorrected_errors"] = true
	if len(keys) < 10 {
		t.Fatalf("found only %d keys in p2p_soak.h; the pattern this guard reads has moved", len(keys))
	}

	var out strings.Builder
	for k := range keys {
		out.WriteString(k + "=1\n")
	}
	res := runner.Parse(string(contract.KindP2PLinkSoak), out.String(), 0)
	for name := range res.Metrics {
		if _, ok := contract.Lookup(name); !ok {
			t.Errorf("p2p-link-soak prints a key that canonicalises to %q, which is not registered", name)
		}
	}
	if _, ok := res.Metrics["p2pLinkMinBandwidthGBs"]; !ok {
		t.Errorf("the bandwidth floor did not reach p2pLinkMinBandwidthGBs (the gbs suffix needs its alias): %v", res.Metrics)
	}
	for _, want := range []string{"xidEvents", "xidFatalEvents", "sxidFatalEvents", "p2pMiscompares", "p2pLinkErrors"} {
		if _, ok := res.Metrics[want]; !ok {
			t.Errorf("%s is missing from the parsed keys: %v", want, res.Metrics)
		}
	}
}
