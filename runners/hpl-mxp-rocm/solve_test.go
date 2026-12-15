// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// FIXTURES, AND WHERE THEY COME FROM. This runner has never executed on
// hardware, so there is no capture to assert against (the playbook's rule).
// What exists instead is the benchmark's own printf formats at the pinned
// commit, src/hplmxp_ptest.cpp and src/hplmxp_pdriver.cpp, and the lines below
// are those formats rendered with illustrative numbers — the layout is the
// documented one, the VALUES are not measurements of anything. Replace this
// with a real capture from the first hardware session (see README.md).
const passingReport = `================================================================================
T/V                N    NB     P     Q               Time                 Gflops
--------------------------------------------------------------------------------
WC0           245760  2560     2     4             312.87              3.147e+05
HPLMXP_pdgesv() start time Thu Dec 10 09:14:02 2026

HPLMXP_pdgesv() end time   Thu Dec 10 09:19:15 2026

--------------------------------------------------------------------------------
||Ax-b||_oo/(eps*(||A||_oo*||x||_oo+||b||_oo)*N)=        0.0012345 ...... PASSED
================================================================================

Finished      1 tests with the following results:
              1 tests completed and passed residual checks,
              0 tests completed and failed residual checks,
              0 tests skipped because of illegal input values.
--------------------------------------------------------------------------------

End of Tests.
================================================================================
`

// A failed residual prints the two norms after it (the resid1 >= thrsh branch).
const failingReport = `WC0            61440  2560     1     1              51.23              3.017e+03
--------------------------------------------------------------------------------
||Ax-b||_oo/(eps*(||A||_oo*||x||_oo+||b||_oo)*N)=       27.5000000 ...... FAILED
||A||_oo . . . . . . . . . . . . . . . . . . . =       15360.500000
||b||_oo . . . . . . . . . . . . . . . . . . . =           0.499999
`

// glibc prints a NaN residual as "nan" or "-nan"; NaN < threshold is false, so
// the benchmark marks it FAILED.
const nanReport = `WC0            61440  2560     1     1              51.23              3.017e+03
||Ax-b||_oo/(eps*(||A||_oo*||x||_oo+||b||_oo)*N)=             -nan ...... FAILED
`

func TestParseSolves_PassingReport(t *testing.T) {
	got := parseSolves(passingReport)
	if len(got) != 1 {
		t.Fatalf("parsed %d solves, want 1: %+v", len(got), got)
	}
	s := got[0]
	if s.N != 245760 || s.NB != 2560 || s.P != 2 || s.Q != 4 {
		t.Errorf("geometry = N%d NB%d %dx%d", s.N, s.NB, s.P, s.Q)
	}
	if !s.HaveGflops || s.Gflops != 3.147e5 {
		t.Errorf("gflops = %v (have=%v), want 314700", s.Gflops, s.HaveGflops)
	}
	if !s.Passed || s.Residual != 0.0012345 {
		t.Errorf("residual = %v passed=%v", s.Residual, s.Passed)
	}
	if code, why := jobOutcome(0, got); code != exitPass {
		t.Errorf("outcome = %d (%s), want pass", code, why)
	}
}

// THE CORRECTNESS SIGNAL: a FAILED residual is exit 1 whatever mpirun's own
// exit status was — the solve ran and produced a wrong answer.
func TestAFailedResidualIsAFailEvenAfterACleanOrDirtyExit(t *testing.T) {
	for _, report := range []string{failingReport, nanReport} {
		solves := parseSolves(report)
		if len(solves) != 1 || solves[0].Passed {
			t.Fatalf("want one FAILED solve, got %+v", solves)
		}
		for _, exit := range []int{0, 1, 139} {
			if code, why := jobOutcome(exit, solves); code != exitFail {
				t.Errorf("exit %d: outcome %d (%s), want exitFail", exit, code, why)
			}
		}
	}
}

// Everything that is not a measured residual is an Error, never a Fail and
// never a Pass.
func TestNothingButAResidualDecidesAVerdict(t *testing.T) {
	for _, tc := range []struct {
		name string
		exit int
		out  string
	}{
		{"crashed before reporting", 1, "WC0            61440  2560     1     1              51.23              3.017e+03\n"},
		{"clean exit, no residual", 0, "End of Tests.\n"},
		{"passed then crashed in finalize", 134, passingReport},
	} {
		if code, _ := jobOutcome(tc.exit, parseSolves(tc.out)); code != exitError {
			t.Errorf("%s: outcome %d, want exitError", tc.name, code)
		}
	}
}

func TestTallyKeepsTheWorstSolve(t *testing.T) {
	var tl tally
	for _, s := range []solve{
		{N: 100, P: 2, Q: 4, Gflops: 300, HaveGflops: true, Residual: 0.001, ResidualText: "0.001", Passed: true},
		{N: 100, P: 2, Q: 4, Gflops: 250, HaveGflops: true, Residual: 0.004, ResidualText: "0.004", Passed: true},
		{N: 100, P: 2, Q: 4, Gflops: 280, HaveGflops: true, Residual: 0.002, ResidualText: "0.002", Passed: true},
	} {
		tl.add(s)
	}
	if tl.minGflops != 250 || tl.maxGflops != 300 || tl.maxResid != 0.004 || tl.solves != 3 || tl.ranks != 8 {
		t.Errorf("tally = %+v", tl)
	}
	// A NaN residual counts as a failure but is not the "largest residual".
	tl.add(parseSolves(nanReport)[0])
	if tl.failures != 1 || tl.maxResid != 0.004 {
		t.Errorf("after NaN: failures=%d maxResid=%v", tl.failures, tl.maxResid)
	}
}

// The one cross-check upstream offers: its default, N=61440 at NB=2560, next
// to a part its README calls "32GB".
func TestSizeNReproducesUpstreamsDefault(t *testing.T) {
	n, err := sizeN(1, 32e9, 2560)
	if err != nil || n != 61440 {
		t.Fatalf("sizeN(1, 32e9) = %d, %v; want 61440", n, err)
	}
	// Four times the accelerators, twice the order (to the panel).
	if n4, _ := sizeN(4, 32e9, 2560); n4 != 125440 {
		t.Errorf("sizeN(4, 32e9) = %d, want 125440", n4)
	}
	// Never more than the budget: N is rounded DOWN to a panel.
	if n, _ := sizeN(1, 32<<30, 2560); n%2560 != 0 || float64(n)*float64(n)*bytesPerElement > memoryFraction*float64(32<<30) {
		t.Errorf("sizeN(1, 32GiB) = %d exceeds the budget or is not a whole panel", n)
	}
	if _, err := sizeN(8, 0, 2560); err == nil {
		t.Error("an unknown memory size must not be sized; the caller asks for HPL_MXP_N")
	}
	if _, err := sizeN(1, 1<<20, 2560); err == nil {
		t.Error("a part too small for one panel must be refused, not sized to zero")
	}
}

func TestChooseGridTilesEveryNodeIdentically(t *testing.T) {
	for _, tc := range []struct{ nodes, per int }{
		{1, 1}, {1, 8}, {2, 8}, {3, 8}, {4, 8}, {5, 4}, {9, 8}, {16, 8}, {7, 1},
	} {
		g, err := chooseGrid(tc.nodes, tc.per)
		if err != nil {
			t.Errorf("%dx%d: %v", tc.nodes, tc.per, err)
			continue
		}
		if g.P*g.Q != tc.nodes*tc.per || g.p*g.q != tc.per || g.P%g.p != 0 || g.Q%g.q != 0 || g.P > g.Q {
			t.Errorf("%d nodes x %d: grid %+v does not tile", tc.nodes, tc.per, g)
		}
	}
	// Upstream's own default local grid has no solution here (q=min(6,8)=6,
	// 8%6 != 0); the runner's must.
	if g, _ := chooseGrid(3, 8); g.P != 4 || g.Q != 6 {
		t.Errorf("3x8 = %+v, want the 4x6 grid", g)
	}
}

func TestInputFileCarriesTheGridAndThreshold(t *testing.T) {
	f := inputFile(245760, 2560, grid{P: 2, Q: 4, p: 2, q: 4}, "16.0")
	for _, want := range []string{"245760", "2560", "16.0", "6            device out"} {
		if !strings.Contains(f, want) {
			t.Errorf("input file lacks %q:\n%s", want, f)
		}
	}
	lines := strings.Split(f, "\n")
	if len(lines) < 14 || !strings.HasPrefix(lines[9], "2 ") || !strings.HasPrefix(lines[10], "4 ") {
		t.Errorf("P and Q are not on lines 10 and 11 where the benchmark reads them:\n%s", f)
	}
}

// A pod allocated its GPUs through DRA has limits that name none; its claims
// are the budget, counted as device_fold.h counts them for the AMD image.
func TestParseBudgetCountsDRAClaims(t *testing.T) {
	for _, tc := range []struct {
		limits    string
		limitsSet bool
		claims    string
		state     budgetState
		n         int
	}{
		{"cpu=4,memory=64Gi", true, "gpu.amd.com=8", budgetEstablished, 8},
		{"", false, "gpu.amd.com=4", budgetEstablished, 4},
		{"amd.com/gpu=2", true, "gpu.amd.com=2,gpu.amd.com-spx=1", budgetEstablished, 5},
		{"amd.com/gpu=8", true, "gpu.nvidia.com=4,compute-domain-default-channel.nvidia.com=1", budgetEstablished, 8},
		{"", false, "gpu.nvidia.com=4", budgetAbsent, 0},
		{"cpu=4", true, "gpu.amd.com=all", budgetAllOfNode, 0},
		{"", false, "gpu.amd.com=?", budgetMalformed, 0},
		{"", false, "gpu.amd.com", budgetMalformed, 0},
		{"", false, "vfio.amd.com=1", budgetMalformed, 0},
		{"amd.com/xgmi=1", true, "gpu.amd.com=1", budgetMalformed, 0},
	} {
		state, n, _ := parseBudget(tc.limits, tc.limitsSet, tc.claims, true)
		if state != tc.state || n != tc.n {
			t.Errorf("parseBudget(%q,%v,%q) = %v,%d; want %v,%d", tc.limits, tc.limitsSet, tc.claims, state, n, tc.state, tc.n)
		}
	}
	if state, _, detail := parseBudget("", false, "", true); state != budgetMalformed || !strings.Contains(detail, "BURNIN_RESOURCE_CLAIMS") {
		t.Errorf("claims set but empty: %v %q, want Malformed naming the variable", state, detail)
	}
}

func TestParseBudget(t *testing.T) {
	for _, tc := range []struct {
		raw   string
		set   bool
		state budgetState
		n     int
	}{
		{"", false, budgetAbsent, 0},
		{"", true, budgetMalformed, 0},
		{"amd.com/gpu=8,cpu=16,memory=64Gi", true, budgetEstablished, 8},
		{"cpu=4", true, budgetEstablished, 0},
		{"amd.com/gpu=x", true, budgetMalformed, 0},
		{"amd.com/xgmi=1", true, budgetMalformed, 0},
		{"nvidia.com/gpu=1", true, budgetEstablished, 0},
	} {
		state, n, _ := parseBudget(tc.raw, tc.set, "", false)
		if state != tc.state || n != tc.n {
			t.Errorf("parseBudget(%q,%v) = %v,%d; want %v,%d", tc.raw, tc.set, state, n, tc.state, tc.n)
		}
	}
}

func TestGfxNamesAndTheBuildTargetCheck(t *testing.T) {
	for v, want := range map[int]string{90402: "gfx942", 90010: "gfx90a", 90500: "gfx950", 110501: "gfx1151", 110000: "gfx1100"} {
		if got := gfxName(v); got != want {
			t.Errorf("gfxName(%d) = %q, want %q", v, got, want)
		}
	}
	dir := t.TempDir()
	for i, body := range []string{"cpu_cores_count 64\ngfx_target_version 0\n", "gfx_target_version 90402\n", "gfx_target_version 110501\n"} {
		d := filepath.Join(dir, string(rune('0'+i)))
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(d, "properties"), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	present := gfxTargets(dir)
	if strings.Join(present, " ") != "gfx1151 gfx942" {
		t.Fatalf("gfxTargets = %v", present)
	}
	if bad := unsupported(present, "gfx90a gfx942 gfx950"); len(bad) != 1 || bad[0] != "gfx1151" {
		t.Errorf("unsupported = %v, want [gfx1151]", bad)
	}
	if bad := unsupported(gfxTargets(filepath.Join(dir, "absent")), "gfx942"); len(bad) != 0 {
		t.Errorf("an unreadable topology is unknown, not a mismatch: %v", bad)
	}
}

// The image builds the RDNA entries of the shared target list, but only the
// Instinct parts the runner was written for are judged. gfx1250 (CDNA 5,
// Helios) is an Instinct part with a gfx12 name and is not judged either.
func TestOnlyCDNAPartsAreJudged(t *testing.T) {
	if got := unjudged([]string{"gfx1100", "gfx1151", "gfx1250", "gfx90a", "gfx942", "gfx950"}); strings.Join(got, " ") != "gfx1100 gfx1151 gfx1250" {
		t.Errorf("unjudged = %v, want [gfx1100 gfx1151 gfx1250]", got)
	}
	if got := unjudged(nil); len(got) != 0 {
		t.Errorf("an unreadable topology is unknown, not unjudged: %v", got)
	}
}

// A node known to carry accelerators the pod cannot see is a Fail, so the
// expectation is asked before "no render node" can turn it into an Error.
func TestExpectedAcceleratorsAreCheckedBeforeTheVisibleCountErrors(t *testing.T) {
	src, err := os.ReadFile("main.go")
	if err != nil {
		t.Fatal(err)
	}
	s := string(src)
	check := strings.Index(s, `acceleratorShortfallFromEnv(len(nodes), "amd.com/gpu")`)
	none := strings.Index(s, "no AMD accelerator render node")
	if check < 0 || none < 0 || check > none {
		t.Errorf("run() must ask acceleratorShortfallFromEnv before refusing an empty /dev/dri (check at %d, refusal at %d)", check, none)
	}
	if !strings.Contains(s[check:none], "fin(exitFail") {
		t.Error("a shortfall must be reported as a Fail (exit 1)")
	}
}
