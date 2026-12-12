// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package main

import (
	"math"
	"strings"
	"testing"
)

// The fixtures are this project's OWN format — hplmxp_core.h's
// formatSolveLine, whose output cxxtest/hplmxp_core_test.cc pins — not an
// upstream's, so they are not invented output in the playbook's sense. What
// they still are not is a hardware capture: the values are illustrative and
// the first hardware session replaces them (README.md).
const (
	passingReport = `[hpl-mxp] rank 0/8 on node-a device 0: NVIDIA H100 80GB HBM3 (CC 9.0, 0000:18:00.0)
HPLMXP_SOLVE n=286720 nb=512 ranks=8 precision=fp16 seconds=41.250000 gflops=381210.123 residual=2.345678900e-03 threshold=16.0000 corrections=3 refinement=converged verdict=PASSED
`
	failingReport = `HPLMXP_SOLVE n=286720 nb=512 ranks=8 precision=fp16 seconds=44.100000 gflops=356580.000 residual=4.120000000e+05 threshold=16.0000 corrections=7 refinement=stalled verdict=FAILED
`
	nanReport = `HPLMXP_SOLVE n=286720 nb=512 ranks=8 precision=bf16 seconds=12.000000 gflops=1310000.000 residual=-nan threshold=16.0000 corrections=0 refinement=stalled verdict=FAILED
`
	errorReport = `HPLMXP_ERROR rank 3: cannot allocate 41943040000 bytes of device memory for A: out of memory — set HPL_MXP_N smaller
`
)

func TestParseSolves(t *testing.T) {
	s := parseSolves(passingReport + failingReport)
	if len(s) != 2 {
		t.Fatalf("parsed %d solves, want 2: %+v", len(s), s)
	}
	p := s[0]
	if !p.Passed || p.N != 286720 || p.NB != 512 || p.Ranks != 8 || p.Precision != "fp16" ||
		!p.HaveGflops || p.Gflops != 381210.123 || p.Residual != 2.3456789e-03 || p.Corrections != 3 ||
		p.Refinement != "converged" {
		t.Errorf("passing solve = %+v", p)
	}
	if s[1].Passed || s[1].Refinement != "stalled" {
		t.Errorf("failing solve = %+v", s[1])
	}

	n := parseSolves(nanReport)
	if len(n) != 1 || n[0].Passed || !math.IsNaN(n[0].Residual) {
		t.Errorf("a NaN residual parsed as %+v; want a FAILED solve with a NaN residual", n)
	}

	for name, out := range map[string]string{
		"error line":          errorReport,
		"no verdict word":     "HPLMXP_SOLVE n=1 nb=512 ranks=1 residual=0.1\n",
		"an unknown verdict":  "HPLMXP_SOLVE n=1 verdict=MAYBE\n",
		"prefixed elsewhere":  "x HPLMXP_SOLVE n=1 verdict=PASSED\n",
		"the tag as a prefix": "HPLMXP_SOLVEn=1 verdict=PASSED\n",
	} {
		if got := parseSolves(out); len(got) != 0 {
			t.Errorf("%s: parsed %+v from %q", name, got, out)
		}
	}
}

func TestJobOutcome(t *testing.T) {
	pass := parseSolves(passingReport)
	fail := parseSolves(failingReport)
	for _, tc := range []struct {
		name   string
		exit   int
		solves []solve
		want   int
		says   string
	}{
		{"clean pass", 0, pass, exitPass, ""},
		{"a FAILED residual is a Fail whatever mpirun said", 1, fail, exitFail, "FAILED"},
		{"a FAILED residual beside a PASSED one", 0, append(append([]solve{}, pass...), fail...), exitFail, "stalled"},
		{"a NaN residual is a Fail", 0, parseSolves(nanReport), exitFail, "-nan"},
		{"the solver died before any residual", 3, parseSolves(errorReport), exitError, "before reporting"},
		{"exit 0 with nothing to judge", 0, nil, exitError, "no residual check"},
		{"a pass followed by a crash is unjudged", 137, pass, exitError, "unjudged"},
	} {
		code, why := jobOutcome(tc.exit, tc.solves)
		if code != tc.want || !strings.Contains(why, tc.says) {
			t.Errorf("%s: jobOutcome = (%d, %q), want %d containing %q", tc.name, code, why, tc.want, tc.says)
		}
	}
}

func TestTallyFoldsInTheRegistrysDirection(t *testing.T) {
	var tl tally
	for _, s := range parseSolves(passingReport + failingReport + nanReport) {
		tl.add(s)
	}
	if tl.solves != 3 || tl.failures != 2 {
		t.Errorf("solves/failures = %d/%d, want 3/2", tl.solves, tl.failures)
	}
	if tl.minGflops != 356580 || tl.maxGflops != 1310000 {
		t.Errorf("gflops min/max = %v/%v", tl.minGflops, tl.maxGflops)
	}
	if !tl.haveResid || tl.maxResid != 4.12e5 {
		t.Errorf("the worst FINITE residual = %v (have %v); a NaN must not become it", tl.maxResid, tl.haveResid)
	}
	if tl.maxCorrections != 7 {
		t.Errorf("maxCorrections = %d, want 7", tl.maxCorrections)
	}
}

func TestSizeN(t *testing.T) {
	// 8 x 80 GB: sqrt(8 · 0.5 · 80e9 / 4) = 282842, down to a multiple of 512·8.
	n, err := sizeN(8, 80e9, 512)
	if err != nil || n != 282624 {
		t.Errorf("sizeN(8, 80e9, 512) = %d, %v; want 282624", n, err)
	}
	if n%(512*8) != 0 {
		t.Errorf("N=%d is not a whole number of panels per rank", n)
	}
	// The local FP32 matrix is then inside the budget on every rank.
	if local := float64(n) * float64(n/8) * bytesPerElement; local > memoryFraction*80e9 {
		t.Errorf("the local matrix is %.0f bytes, over %.0f", local, memoryFraction*80e9)
	}
	if _, err := sizeN(8, 0, 512); err == nil {
		t.Error("an unknown memory size was sized anyway")
	}
	if _, err := sizeN(64, 1<<20, 512); err == nil {
		t.Error("a part too small for one panel per rank was sized anyway")
	}
}

func TestMpirunArgs(t *testing.T) {
	one := strings.Join(mpirunArgs("node-a", 1, 8, 278528, 512, "fp16", 3), " ")
	for _, want := range []string{
		"--np 8", "--host node-a:8", "--map-by slot", "--mca pml ob1", "--mca btl self,sm,tcp",
		solverPath + " solve --n 278528 --nb 512 --precision fp16 --threshold 16.0 --seed 3",
	} {
		if !strings.Contains(one, want) {
			t.Errorf("Node-scope launch lacks %q:\n%s", want, one)
		}
	}
	if strings.Contains(one, agentName) {
		t.Errorf("a one-node launch names the relay agent:\n%s", one)
	}
	three := strings.Join(mpirunArgs("node-a", 3, 4, 98304, 512, "bf16", 1), " ")
	for _, want := range []string{
		"--np 12", "--host node-a:4,burnin-rank-1:4,burnin-rank-2:4",
		"--prtemca plm_ssh_agent " + agentName, "--prtemca plm_ssh_no_tree_spawn 1", "--precision bf16",
	} {
		if !strings.Contains(three, want) {
			t.Errorf("Group launch lacks %q:\n%s", want, three)
		}
	}
}
