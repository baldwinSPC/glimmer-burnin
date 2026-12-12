// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package runners

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/baldwinSPC/glimmer-burnin/pkg/contract"
	"github.com/baldwinSPC/glimmer-burnin/pkg/runner"
)

// TestPCIeLinkSoakReportsWhatASegmentNeeds holds pcie-link-soak to what
// segmenting it (#966) rests on. The kind is on the soak allowlist only because
// both images report the window they held, under the name the planner's
// implicit elapsedS floor reads, and vary their copy pattern by the operator's
// segment seed. The window arithmetic itself is pcie_link.h's soakElapsedS,
// tested in pcie_link_test.cc; this pins the call sites, so a runner that stops
// reporting its window takes the kind off the allowlist in the same change.
func TestPCIeLinkSoakReportsWhatASegmentNeeds(t *testing.T) {
	if !contract.KindPCIeLinkSoak.CanSoak() {
		t.Fatal("pcie-link-soak must be segmentable: its runner reports elapsed_s")
	}
	for _, src := range []string{
		filepath.Join("pcie-link-soak", "pcie_link_soak.cu"),
		filepath.Join("pcie-link-soak-rocm", "pcie_link_soak_rocm.cc"),
	} {
		raw, err := os.ReadFile(src)
		if err != nil {
			t.Fatal(err)
		}
		s := string(raw)
		for _, want := range []string{
			`if (pl::soakElapsedS(loaded, conc.mode == devices::Concurrency::All, &elapsedS)) {`,
			`std::printf("elapsed_s=%.1f\n", elapsedS);`,
			`devices::parseSegmentSeed(std::getenv("BURNIN_SOAK_SEGMENT_SEED"), &cfg.segmentSeed, &seedPresent)`,
			`fillPattern(hSrc, words, pl::patternSeed(index, cfg.segmentSeed));`,
			// The AER baseline is read before the warm-up, so the link training
			// up at the start of every segment is inside the AER window.
			"  r->aerDev.observe(devR);\n  r->aerPort.observe(portR);\n  // Warm-up:",
		} {
			if !strings.Contains(s, want) {
				t.Errorf("%s no longer contains %q", src, want)
			}
		}
	}
	got := runner.Parse(string(contract.KindPCIeLinkSoak), "elapsed_s=299.8\n", 0)
	if got.Metrics["elapsedS"] != "299.8" {
		t.Errorf("elapsed_s parsed to %v, want elapsedS=299.8: the planner's floor reads elapsedS", got.Metrics)
	}
	if m, ok := contract.Lookup("elapsedS"); !ok || m.Aggregation != contract.AggSum {
		t.Errorf("elapsedS must be registered and Sum across segments, got %+v", m)
	}
}
