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

// rocmRunnerDirs lists every runner directory built for AMD.
func rocmRunnerDirs(t *testing.T) []string {
	t.Helper()
	var out []string
	for _, d := range runnerDirs(t) {
		if strings.HasSuffix(d, "-rocm") {
			out = append(out, d)
		}
	}
	if len(out) == 0 {
		t.Fatal("found no -rocm runner directory")
	}
	return out
}

// TestEveryROCmRunnerReadsRASPerBlock holds #953: every -rocm runner reads the
// amdgpu RAS counters per block before and after its test, through the one
// shared reader (amd_ras.h, which needs amd_health.h beside it), copies both
// into its image, and lets a rising ue or de turn a pass into a Fail.
//
// The reader is one file in runners/common, but a runner that simply stopped
// COPYing it would build without it. This names the property instead.
func TestEveryROCmRunnerReadsRASPerBlock(t *testing.T) {
	copyLine := regexp.MustCompile(`(?m)^COPY [^\n]*\bamd_ras\.h\b[^\n]*$`)
	for _, dir := range rocmRunnerDirs(t) {
		for _, h := range []string{"amd_ras.h", "amd_health.h"} {
			if err := statRunnerFile(t, dir, h); err != nil {
				t.Errorf("%s must carry %s (the shared per-block RAS reader): %v", dir, h, err)
			}
		}
		docker, err := os.ReadFile(filepath.Join(dir, "Dockerfile"))
		if err != nil {
			t.Fatalf("%s/Dockerfile: %v", dir, err)
		}
		line := copyLine.Find(docker)
		if line == nil || !strings.Contains(string(line), "amd_health.h") {
			t.Errorf("%s/Dockerfile must COPY amd_ras.h and amd_health.h into the build", dir)
		}

		var src strings.Builder
		matches, _ := filepath.Glob(filepath.Join(dir, "*.cc"))
		for _, extra := range []string{"soak_core_rocm.h"} {
			if p, ok := runnerFile(t, dir, extra); ok {
				matches = append(matches, p)
			}
		}
		for _, m := range matches {
			if strings.HasSuffix(m, "_test.cc") {
				continue
			}
			b, err := os.ReadFile(m)
			if err != nil {
				t.Fatal(err)
			}
			src.Write(b)
		}
		s := src.String()
		if !strings.Contains(s, `#include "amd_ras.h"`) {
			t.Errorf("%s includes amd_ras.h nowhere", dir)
			continue
		}
		soak := strings.Contains(s, "amdras::ReadCard(d->card.device)")
		window := strings.Contains(s, "amdras::process().Open()") &&
			strings.Contains(s, "amdras::process().Close(stdout, &why)")
		switch {
		case soak:
			if !strings.Contains(s, "if (m.rasFail) return soak::fail(kKeys, m.rasReason);") {
				t.Errorf("%s reads RAS per block but never fails on a ue/de rise (m.rasFail)", dir)
			}
		case !window:
			t.Errorf("%s neither opens an amdras window around its run and judges it on the pass path, "+
				"nor reads per-block RAS through the soak engine", dir)
		}
	}
}

// TestAMDRASKeysAreRegisteredSums holds amd_ras.h's printed keys to the
// registry: every block the kernel names parses, for every -rocm kind, to the
// registered amdRas<Block><Counter>Window, and it Sums, because it is a window
// delta (#752: Last over a delta shows a segmented soak only its final window).
func TestAMDRASKeysAreRegisteredSums(t *testing.T) {
	for _, dir := range rocmRunnerDirs(t) {
		kind, _ := kindForDir(dir)
		for _, b := range contract.AMDRASBlocks {
			for _, c := range []string{"ue", "ce", "de"} {
				raw := "amd_ras_" + b + "_" + c + "_window"
				got := canonicalFor(t, dir, raw)
				want := contract.AMDRASMetric(b, c)
				if got != want {
					t.Errorf("%s: %s parses to %q, registry name is %q", dir, raw, got, want)
					continue
				}
				m, ok := contract.Lookup(got)
				if !ok || m.Aggregation != contract.AggSum || m.ThresholdUse != contract.ThresholdUseAcceptance {
					t.Errorf("%s: %s must be registered, Sum, Acceptance; got %+v (registered %v)", dir, got, m, ok)
				}
			}
		}
		// The retired-page growth amd_ras.h prints beside the blocks is
		// host-health's amdBadPagesWindow: one name, one meaning, a Sum.
		if got := canonicalFor(t, dir, "amd_bad_pages_window"); got != "amdBadPagesWindow" {
			t.Errorf("%s: amd_bad_pages_window parses to %q, want amdBadPagesWindow", dir, got)
		} else if m, ok := contract.Lookup(got); !ok || m.Aggregation != contract.AggSum ||
			m.ThresholdUse != contract.ThresholdUseAcceptance {
			t.Errorf("%s: amdBadPagesWindow must be registered, Sum, Acceptance; got %+v (registered %v)", dir, m, ok)
		}
		parsed := runner.Parse(string(kind), "amd_ras_worst_card=0000:c1:00.0\n", 0)
		if parsed.Metrics["amdRasWorstCard"] != "0000:c1:00.0" {
			t.Errorf("%s: amd_ras_worst_card did not parse to amdRasWorstCard: %v", dir, parsed.Metrics)
		}
		if contract.SafeToThresholdOn("amdRasWorstCard") {
			t.Error("amdRasWorstCard is a label and must be registered as Evidence")
		}
	}
}

// kmsgWatchingROCmMemoryRunners are the -rocm memory runners that watch the
// kernel log over their own window (#953): HIP surfaces an uncorrectable error
// only when a call happens to return hipErrorECCNotCorrectable, so the driver's
// own fatal lines are read too.
var kmsgWatchingROCmMemoryRunners = []string{"vram-pattern-rocm", "memory-bw-rocm"}

// TestROCmMemoryRunnersWatchTheKernelLog holds those runners to carrying the
// soak family's kmsg/ headers, copying them into the image, attributing amdgpu
// lines to the devices under test and failing on a fatal one there.
func TestROCmMemoryRunnersWatchTheKernelLog(t *testing.T) {
	copyLine := regexp.MustCompile(`(?m)^COPY [^\n]*\bkmsg/kmsg_watch\.h\b[^\n]*\bkmsg/kernsig_table\.h\b[^\n]*/src/kmsg/\s*$`)
	for _, dir := range kmsgWatchingROCmMemoryRunners {
		for _, h := range []string{"kmsg_watch.h", "kernsig_table.h"} {
			if err := statRunnerFile(t, dir, "kmsg/"+h); err != nil {
				t.Errorf("%s must carry kmsg/%s: %v", dir, h, err)
			}
		}
		docker, err := os.ReadFile(filepath.Join(dir, "Dockerfile"))
		if err != nil {
			t.Fatalf("%s/Dockerfile: %v", dir, err)
		}
		if !copyLine.Match(docker) {
			t.Errorf("%s/Dockerfile must COPY kmsg/kmsg_watch.h and kmsg/kernsig_table.h into /src/kmsg/", dir)
		}
		matches, _ := filepath.Glob(filepath.Join(dir, "*.cc"))
		var src strings.Builder
		for _, m := range matches {
			if strings.HasSuffix(m, "_test.cc") {
				continue
			}
			b, err := os.ReadFile(m)
			if err != nil {
				t.Fatal(err)
			}
			src.Write(b)
		}
		s := src.String()
		for _, want := range []string{
			`#include "kmsg/kmsg_watch.h"`,
			"ObserveAmdgpu(",
			"FatalOn(",
			`"xid_source=%s\n"`,
			`"xid_fatal_count=%ld\n"`,
			"codes.push_back(kExitFail)",
		} {
			if !strings.Contains(s, want) {
				t.Errorf("%s: source lacks %q (the kernel-log watch and its verdict)", dir, want)
			}
		}
	}
}

// power-swing-rocm's pulse mode judged pulse_ecc_uncorrected from the legacy
// whole-card reader (amdhealth::ReadRas), which sums ue only, so a deferred (de)
// error during the pulse train passed — while its README, and every other
// -rocm path, count ue + de. The test above is satisfied by the image's soak
// core and never looks at the pulse path.
func TestROCmPulseModeCountsDeferredRASErrors(t *testing.T) {
	raw, err := os.ReadFile("power-swing-rocm/pulse_train_rocm.h")
	if err != nil {
		t.Fatal(err)
	}
	code := blockComment.ReplaceAllString(lineComment.ReplaceAllString(string(raw), ""), "")
	if strings.Contains(code, "amdhealth::ReadRas(") {
		t.Error("pulse_train_rocm.h reads RAS with amdhealth::ReadRas, which counts ue only; read per block with amdras::ReadCard")
	}
	if !strings.Contains(code, "amdras::ReadCard(") || !strings.Contains(code, "kv.second.ue + kv.second.de") {
		t.Error("pulse_train_rocm.h must count ue + de per block (amdras::ReadCard / amdras::Diff) into pulse_ecc_uncorrected")
	}
}
