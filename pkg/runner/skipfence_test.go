// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package runner

import (
	"reflect"
	"strings"
	"testing"
)

// A skip marker is a runner's own declaration. A line of RELAYED evidence — a
// tool's log or a kernel message inside an artifact fence — is not, and must
// not be able to turn a crashed runner's exit 2 into a Skip.
func TestSkipMarkerInsideAnArtifactIsNotADeclaration(t *testing.T) {
	cases := map[string]string{
		"closed fence": "gpu_name=X\n" +
			"-----BEGIN BURNIN ARTIFACT tool.log text/plain-----\n" +
			"DCGM_DIAG_SKIP: copied from a tool's own output\n" +
			"-----END BURNIN ARTIFACT-----\n",
		"unterminated fence": "-----BEGIN BURNIN ARTIFACT tool.log text/plain-----\n" +
			"NCCL_SKIP: the runner died before END\n",
		"malformed header": "-----BEGIN BURNIN ARTIFACT has space.log text/plain-----\n" +
			"NCCL_SKIP: inside a fence nobody can name\n" +
			"-----END BURNIN ARTIFACT-----\n",
		"nested fence": "-----BEGIN BURNIN ARTIFACT a.log text/plain-----\n" +
			"-----BEGIN BURNIN ARTIFACT b.log text/plain-----\n" +
			"FP4_GEMM_SKIP: inside the re-scanned inner fence\n" +
			"-----END BURNIN ARTIFACT-----\n",
		"crlf": "-----BEGIN BURNIN ARTIFACT tool.log text/plain-----\r\n" +
			"MEMORY_BW_SKIP: reason\r\n" +
			"-----END BURNIN ARTIFACT-----\r\n",
	}
	for name, out := range cases {
		t.Run(name, func(t *testing.T) {
			if DeclaresSkip(out) {
				t.Errorf("DeclaresSkip = true for a marker that only appears inside a fence:\n%s", out)
			}
			res := Parse("custom", out, 2)
			if res.Verdict != VerdictError || !res.UndeclaredSkip {
				t.Errorf("exit 2 with the only marker inside a fence: verdict %s, UndeclaredSkip %v; "+
					"want Error, true", res.Verdict, res.UndeclaredSkip)
			}
		})
	}
}

// The other half: a runner that returns evidence AND declares a skip outside
// the fence still skips, whichever side of the fence the marker is on.
func TestSkipMarkerBesideAnArtifactStillDeclares(t *testing.T) {
	fence := "-----BEGIN BURNIN ARTIFACT tool.log text/plain-----\nsome log\n-----END BURNIN ARTIFACT-----\n"
	for _, out := range []string{
		"NCCL_SKIP: no peer\n" + fence,
		fence + "NCCL_SKIP: no peer\n",
	} {
		if !DeclaresSkip(out) {
			t.Errorf("DeclaresSkip = false for a marker outside the fence:\n%s", out)
		}
		if res := Parse("custom", out, 2); res.Verdict != VerdictSkip || res.UndeclaredSkip {
			t.Errorf("verdict %s (UndeclaredSkip %v), want Skip:\n%s", res.Verdict, res.UndeclaredSkip, out)
		}
	}
}

// FuzzSkipMarkerInsideAFenceNeverDeclaresSkip drives the fence with arbitrary
// payload bytes around a skip marker the test placed inside it.
//
// The marker may legitimately escape by exactly one route, the same one
// FuzzArtifactFenceNeverCorruptsParsing computes: the fuzzed bytes hold a line
// that IS the END marker, which closes the fence early so the rest is ordinary
// stdout. Anything else that makes the run a Skip is the defect.
func FuzzSkipMarkerInsideAFenceNeverDeclaresSkip(f *testing.F) {
	f.Add("")
	f.Add("{\"a\": 1}")
	f.Add("NCCL_SKIP: reason")
	f.Add("-----END BURNIN ARTIFACT-----")
	f.Add("-----END BURNIN ARTIFACT-----\r\nX_SKIP")
	f.Add("-----BEGIN BURNIN ARTIFACT n.json application/json-----")
	f.Add("-----BEGIN BURNIN ARTIFACT a b c-----\nY_SKIP")
	f.Add("\x00\xff\r\n\r")
	f.Add(strings.Repeat("Z_SKIP\n", 50))

	f.Fuzz(func(t *testing.T, fuzzed string) {
		out := "-----BEGIN BURNIN ARTIFACT tool.log text/plain-----\n" +
			fuzzed + "\n" +
			"DCGM_DIAG_SKIP: relayed from the tool, not declared by the runner\n" +
			"-----END BURNIN ARTIFACT-----\n" +
			"a stack trace line\n"

		closedEarly := false
		for _, line := range strings.Split(fuzzed, "\n") {
			if strings.TrimRight(line, "\r") == artifactEnd {
				closedEarly = true
				break
			}
		}

		res := Parse("custom", out, 2)
		if DeclaresSkip(out) != (res.Verdict == VerdictSkip) {
			t.Fatalf("DeclaresSkip and Parse disagree (verdict %s) on %q", res.Verdict, fuzzed)
		}
		if !closedEarly && (res.Verdict != VerdictError || !res.UndeclaredSkip) {
			t.Fatalf("a skip marker inside a fence declared a skip: verdict %s, payload %q",
				res.Verdict, fuzzed)
		}
		if res.Verdict != VerdictSkip && res.Verdict != VerdictError {
			t.Fatalf("exit 2 became %s", res.Verdict)
		}
	})
}

// IDENTITY KEYS MAY BE RE-EMITTED PER SNAPSHOT (docs/runner-contract.md §2).
//
// A long-running runner prints its identity (gpu_name, pci_bus_id,
// driver_version, ...) once at start, and the operator's log window keeps the
// END of the log, so a long soak can lose them. The contract therefore lets a
// runner repeat them with every snapshot. That is only safe if repeating a key
// with the same value changes nothing the parser reports; this pins it.
func TestReEmittedIdentityKeysChangeNothing(t *testing.T) {
	const identity = "gpu_name=NVIDIA GB10\npci_bus_id=00000000:01:00.0\ndriver_version=580.82.09\n"
	once := identity +
		"sustained_clock_pct=97.1\n" +
		"sustained_clock_pct=96.8\n" +
		"THERMAL_SOAK_PASS: settled\n"
	everySnapshot := identity +
		"sustained_clock_pct=97.1\n" + identity +
		"sustained_clock_pct=96.8\n" + identity +
		"THERMAL_SOAK_PASS: settled\n"

	for _, code := range []int{0, 1, 3} {
		a, b := Parse("custom", once, code), Parse("custom", everySnapshot, code)
		if !reflect.DeepEqual(a, b) {
			t.Errorf("exit %d: re-emitting identity keys changed the result:\n once:  %+v\n every: %+v", code, a, b)
		}
	}
}
