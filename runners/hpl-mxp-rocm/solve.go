// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package main

import (
	"errors"
	"fmt"
	"math"
	"regexp"
	"strconv"
	"strings"
)

// What one HPL-MxP solve said about itself, read from the benchmark's own
// report. Everything here is parsed from rocHPL-MxP's printf formats in
// src/hplmxp_ptest.cpp at the pinned commit:
//
//	"W%c%c%17d %5d %5d %5d %18.2f     %18.3e\n"            (the result line)
//	"%s%16.7f%s%s\n" with "||Ax-b||_oo/(eps*(||A||_oo*||x||_oo+||b||_oo)*N)= "
//	                 and " ...... " then PASSED or FAILED  (the residual line)
//
// The result line is printed only when the measured wall time is positive;
// the residual line is printed for every solve. A solve with a residual line
// and no result line is therefore possible and is kept — its correctness is
// still evidence even though it has no throughput.
type solve struct {
	N, NB, P, Q  int
	Seconds      float64
	Gflops       float64
	HaveGflops   bool
	Residual     float64
	ResidualText string
	Passed       bool
}

var (
	resultLine   = regexp.MustCompile(`^W[RC][0-5]\s+(\d+)\s+(\d+)\s+(\d+)\s+(\d+)\s+(\S+)\s+(\S+)\s*$`)
	residualLine = regexp.MustCompile(`^\|\|Ax-b\|\|_oo/\(eps\*\(\|\|A\|\|_oo\*\|\|x\|\|_oo\+\|\|b\|\|_oo\)\*N\)=\s*(\S+)\s+\.+\s+(PASSED|FAILED)\s*$`)
)

// parseSolves reads every solve out of one benchmark report.
//
// The VERDICT is the benchmark's own word, PASSED or FAILED, never a
// re-comparison of the printed number against a threshold: the printed value
// is rounded to seven decimals, and a NaN residual prints as "nan" or "-nan"
// and compares false against everything — the benchmark already decided that
// such a solve FAILED, which is the right answer, and re-deciding it here
// could only get it wrong.
func parseSolves(out string) []solve {
	var solves []solve
	var pending *solve
	for _, raw := range strings.Split(out, "\n") {
		line := strings.TrimRight(raw, "\r")
		if m := resultLine.FindStringSubmatch(line); m != nil {
			s := solve{}
			s.N, _ = strconv.Atoi(m[1])
			s.NB, _ = strconv.Atoi(m[2])
			s.P, _ = strconv.Atoi(m[3])
			s.Q, _ = strconv.Atoi(m[4])
			s.Seconds, _ = strconv.ParseFloat(m[5], 64)
			if g, err := strconv.ParseFloat(m[6], 64); err == nil && !math.IsNaN(g) && !math.IsInf(g, 0) {
				s.Gflops, s.HaveGflops = g, true
			}
			pending = &s
			continue
		}
		if m := residualLine.FindStringSubmatch(line); m != nil {
			s := solve{}
			if pending != nil {
				s = *pending
				pending = nil
			}
			s.ResidualText = m[1]
			s.Residual, _ = strconv.ParseFloat(m[1], 64)
			s.Passed = m[2] == "PASSED"
			solves = append(solves, s)
		}
	}
	return solves
}

// tally is the window's account of every solve, folded the way the registry
// says each metric combines across windows: the slowest solve is the floor, the
// largest residual is the ceiling, failures and solves are counted.
type tally struct {
	solves     int
	failures   int
	minGflops  float64
	maxGflops  float64
	haveGflops bool
	maxResid   float64
	haveResid  bool
	n, ranks   int
}

func (t *tally) add(s solve) {
	t.solves++
	if !s.Passed {
		t.failures++
	}
	if s.HaveGflops {
		if !t.haveGflops || s.Gflops < t.minGflops {
			t.minGflops = s.Gflops
		}
		if !t.haveGflops || s.Gflops > t.maxGflops {
			t.maxGflops = s.Gflops
		}
		t.haveGflops = true
	}
	// A non-finite residual is not a number anything can be compared with;
	// the benchmark has already marked that solve FAILED, and failures carries
	// it. Publishing "NaN" as the worst residual would make a residual gate
	// fail with a message about a value rather than about the solve.
	if !math.IsNaN(s.Residual) && !math.IsInf(s.Residual, 0) && s.ResidualText != "" {
		if !t.haveResid || s.Residual > t.maxResid {
			t.maxResid = s.Residual
		}
		t.haveResid = true
	}
	if s.N > 0 {
		t.n = s.N
	}
	if s.P > 0 && s.Q > 0 {
		t.ranks = s.P * s.Q
	}
}

// emit prints the window's solve metrics. Only the root rank calls it: the
// solve is one answer about the whole collective.
func (t *tally) emit(threshold string) {
	if t.solves == 0 {
		// No solve reported a residual: nothing was measured, so nothing is
		// printed — a count of zero solves on an Error run would read as a
		// measurement of the hardware.
		return
	}
	metric("hplMxpSolves", strconv.Itoa(t.solves))
	metric("hplMxpResidualFailures", strconv.Itoa(t.failures))
	if t.haveGflops {
		metric("hplMxpGflops", formatFloat(t.minGflops))
		metric("hplMxpPeakGflops", formatFloat(t.maxGflops))
	}
	if t.haveResid {
		metric("hplMxpScaledResidual", formatFloat(t.maxResid))
	}
	if threshold != "" {
		metric("hplMxpResidualThreshold", threshold)
	}
	if t.n > 0 {
		metric("hplMxpMatrixN", strconv.Itoa(t.n))
	}
	if t.ranks > 0 {
		metric("hplMxpGridRanks", strconv.Itoa(t.ranks))
	}
}

func formatFloat(f float64) string { return strconv.FormatFloat(f, 'f', -1, 64) }

// jobOutcome classifies one benchmark job (one mpirun) from its exit status and
// what it printed. The three answers are the runner's exit codes.
//
//   - Any FAILED residual is a FAIL, whatever the exit status: the solve ran
//     to completion and produced a wrong answer, which is a measurement about
//     the collective and the one finding this kind exists to make.
//   - A clean exit with every residual PASSED is a pass.
//   - Everything else — a non-zero exit with nothing parsed, a non-zero exit
//     after a PASSED residual, a zero exit that printed no residual at all —
//     is an ERROR. The hardware may well be at fault, but the run did not
//     establish it, and exit 1 is never retried.
func jobOutcome(exit int, solves []solve) (int, string) {
	for _, s := range solves {
		if !s.Passed {
			return exitFail, fmt.Sprintf("the residual check FAILED at N=%d on a %dx%d grid: scaled residual %s",
				s.N, s.P, s.Q, s.ResidualText)
		}
	}
	switch {
	case len(solves) == 0 && exit == 0:
		return exitError, "the benchmark exited 0 but reported no residual check; nothing was established"
	case len(solves) == 0:
		return exitError, fmt.Sprintf("the benchmark exited %d before reporting a residual check", exit)
	case exit != 0:
		return exitError, fmt.Sprintf("the benchmark exited %d after its residual check passed; the run is unjudged", exit)
	}
	return exitPass, ""
}

// ── problem sizing ──────────────────────────────────────────────────────────

const defaultNB = 2560

// memoryFraction is the share of each accelerator's memory the default N is
// sized to, at bytesPerElement per matrix element. It is a CONSERVATIVE GUESS,
// not a calibration: no hardware session has measured this benchmark's real
// footprint yet. The one cross-check available is upstream's own default
// (N=61440 at NB=2560), which its README pairs with a part it describes as
// "32GB" — and this formula gives exactly that for 32e9 bytes (solve_test.go).
// An N that does not fit is an allocation failure (exit 3), never a verdict,
// and HPL_MXP_N overrides it.
const memoryFraction = 0.5

// bytesPerElement is the per-element budget the sizing assumes; with
// memoryFraction it is what makes the formula land on upstream's default.
const bytesPerElement = 4

// sizeN picks the global matrix order for a grid of `ranks` accelerators each
// with vramBytes of memory, rounded DOWN to a multiple of nb so it never
// exceeds the budget. The benchmark itself then rounds N UP to a multiple of
// nb·lcm(P,Q), so the reported N (hplMxpMatrixN) is the one to compare.
func sizeN(ranks int, vramBytes uint64, nb int) (int, error) {
	if ranks < 1 || nb < 1 {
		return 0, errors.New("sizeN: ranks and nb must be positive")
	}
	if vramBytes == 0 {
		return 0, errors.New("accelerator memory size is unknown")
	}
	elems := float64(ranks) * memoryFraction * float64(vramBytes) / bytesPerElement
	n := int(math.Sqrt(elems)) / nb * nb
	if n < nb {
		return 0, fmt.Errorf("%d bytes per accelerator is too little for even one %d-wide panel", vramBytes, nb)
	}
	return n, nil
}

// grid is the process grid: P x Q globally, p x q on each node.
type grid struct{ P, Q, p, q int }

// chooseGrid lays out nodes x perNode ranks as the most nearly square P x Q
// (P <= Q, the HPL convention), with a node-local p x q that tiles it.
//
// rocHPL-MxP requires that every node hold the same p x q block of the grid
// (P % p == 0 and Q % q == 0, p·q = ranks per node). Its own default local
// grid is q = min(Q, perNode), p = perNode/q, which has no solution for some
// perfectly ordinary shapes — three nodes of eight accelerators is P=4, Q=6,
// q=6, and 8 % 6 != 0 — and dies with "Unable to form node-local grid". So the
// runner chooses both itself and passes them explicitly.
func chooseGrid(nodes, perNode int) (grid, error) {
	if nodes < 1 || perNode < 1 {
		return grid{}, fmt.Errorf("cannot lay out %d node(s) of %d accelerator(s)", nodes, perNode)
	}
	total := nodes * perNode
	best := grid{}
	found := false
	for P := 1; P*P <= total; P++ {
		if total%P != 0 {
			continue
		}
		Q := total / P
		for p := 1; p <= perNode; p++ {
			if perNode%p != 0 {
				continue
			}
			q := perNode / p
			if P%p != 0 || Q%q != 0 {
				continue
			}
			// The loop runs P upward, so a later valid P is more nearly square.
			best = grid{P: P, Q: Q, p: p, q: q}
			found = true
			break
		}
	}
	if !found {
		return grid{}, fmt.Errorf("no P x Q grid over %d node(s) of %d accelerator(s) lets every node hold the same block", nodes, perNode)
	}
	return best, nil
}

// inputFile renders the benchmark's input file. The format is upstream's own
// (README "The input file accepted by the rochplmxp executable"); "6" sends the
// report to stdout, which mpirun forwards from rank 0, and the threshold is
// upstream's default, written explicitly so the value the runner echoes as
// hplMxpResidualThreshold is the value the benchmark used.
func inputFile(n, nb int, g grid, threshold string) string {
	return fmt.Sprintf(`HPLinpack benchmark input file
Innovative Computing Laboratory, University of Tennessee
HPL-MxP.out  output file name (if any)
6            device out (6=stdout,7=stderr,file)
1            # of problems sizes (N)
%d           Ns
1            # of NBs
%d           NBs
1            PMAP process mapping (0=Row-,1=Column-major)
%d           P
%d           Q
%s         threshold
1            # of broadcast
0            BCASTs (0=1rg,1=1rM,2=2rg,3=2rM,4=Lng,5=LnM)
`, n, nb, g.P, g.Q, threshold)
}
