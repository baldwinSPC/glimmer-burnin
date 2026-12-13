// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package main

import (
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
)

// residualThresh is HPL's own threshold on the scaled residual, passed to the
// solver and echoed as hplMxpResidualThreshold so the verdict can be audited.
const residualThresh = "16.0"

// What one solve said about itself: the HPLMXP_SOLVE line hpl_mxp.cu prints
// from rank 0 (hplmxp_core.h's formatSolveLine, whose format the C++ test pins).
type solve struct {
	N, NB, Ranks int
	Precision    string
	Seconds      float64
	Gflops       float64
	HaveGflops   bool
	Residual     float64
	ResidualText string
	Corrections  int
	Refinement   string
	Passed       bool
}

const solveTag = "HPLMXP_SOLVE "

// parseSolves reads every solve out of one job's output.
//
// The VERDICT is the solver's own word, PASSED or FAILED, never a
// re-comparison of the printed number: a NaN residual prints as "nan" or
// "-nan", and the solver has already decided that such a solve FAILED. A line
// with no verdict word is not a solve.
func parseSolves(out string) []solve {
	var solves []solve
	for _, raw := range strings.Split(out, "\n") {
		line := strings.TrimSpace(strings.TrimRight(raw, "\r"))
		rest, ok := strings.CutPrefix(line, solveTag)
		if !ok {
			continue
		}
		fields := map[string]string{}
		for _, f := range strings.Fields(rest) {
			if k, v, ok := strings.Cut(f, "="); ok {
				fields[k] = v
			}
		}
		var s solve
		switch fields["verdict"] {
		case "PASSED":
			s.Passed = true
		case "FAILED":
		default:
			continue
		}
		s.N, _ = strconv.Atoi(fields["n"])
		s.NB, _ = strconv.Atoi(fields["nb"])
		s.Ranks, _ = strconv.Atoi(fields["ranks"])
		s.Precision = fields["precision"]
		s.Seconds, _ = strconv.ParseFloat(fields["seconds"], 64)
		if g, err := strconv.ParseFloat(fields["gflops"], 64); err == nil && !math.IsNaN(g) && !math.IsInf(g, 0) && g > 0 {
			s.Gflops, s.HaveGflops = g, true
		}
		s.ResidualText = fields["residual"]
		if v, err := strconv.ParseFloat(s.ResidualText, 64); err == nil {
			s.Residual = v
		} else {
			s.Residual = math.NaN()
		}
		s.Corrections, _ = strconv.Atoi(fields["corrections"])
		s.Refinement = fields["refinement"]
		solves = append(solves, s)
	}
	return solves
}

// tally is the window's account of every solve, folded the way the registry
// says each metric combines across windows: the slowest solve is the floor,
// the largest residual and the most refinement steps are the ceilings,
// failures and solves are counted.
type tally struct {
	solves         int
	failures       int
	minGflops      float64
	maxGflops      float64
	haveGflops     bool
	maxResid       float64
	haveResid      bool
	maxCorrections int
	n, ranks       int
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
	// the solver has already marked that solve FAILED, and failures carries
	// it. Publishing "NaN" as the worst residual would make a residual gate
	// fail with a message about a value rather than about the solve.
	if !math.IsNaN(s.Residual) && !math.IsInf(s.Residual, 0) {
		if !t.haveResid || s.Residual > t.maxResid {
			t.maxResid = s.Residual
		}
		t.haveResid = true
	}
	if s.Corrections > t.maxCorrections {
		t.maxCorrections = s.Corrections
	}
	if s.N > 0 {
		t.n = s.N
	}
	if s.Ranks > 0 {
		t.ranks = s.Ranks
	}
}

// emit prints the window's solve metrics. Only the root rank calls it: the
// solve is one answer about the whole collective.
func (t *tally) emit() {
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
	metric("hplMxpResidualThreshold", residualThresh)
	if t.solves > 0 {
		metric("hplMxpRefinementSteps", strconv.Itoa(t.maxCorrections))
	}
	if t.n > 0 {
		metric("hplMxpMatrixN", strconv.Itoa(t.n))
	}
	if t.ranks > 0 {
		metric("hplMxpGridRanks", strconv.Itoa(t.ranks))
	}
}

func formatFloat(f float64) string { return strconv.FormatFloat(f, 'f', -1, 64) }

// jobOutcome classifies one solve job (one mpirun) from its exit status and
// what it printed. The three answers are the runner's exit codes, and the
// rules are the AMD runner's:
//
//   - Any FAILED residual is a FAIL, whatever the exit status: the solve ran
//     to completion and produced a wrong answer, which is a measurement about
//     the collective and the one finding this kind exists to make.
//   - A clean exit with every residual PASSED is a pass.
//   - Everything else — a non-zero exit with nothing parsed (the solver's
//     HPLMXP_ERROR path: a CUDA error, an allocation that did not fit), a
//     non-zero exit after a PASSED residual, a zero exit that printed no
//     residual at all — is an ERROR. The hardware may well be at fault, but
//     the run did not establish it, and exit 1 is never retried.
func jobOutcome(exit int, solves []solve) (int, string) {
	for _, s := range solves {
		if !s.Passed {
			return exitFail, fmt.Sprintf("the residual check FAILED at N=%d over %d rank(s): scaled residual %s after %d refinement step(s) (%s)",
				s.N, s.Ranks, s.ResidualText, s.Corrections, s.Refinement)
		}
	}
	switch {
	case len(solves) == 0 && exit == 0:
		return exitError, "the solver exited 0 but reported no residual check; nothing was established"
	case len(solves) == 0:
		return exitError, fmt.Sprintf("the solver exited %d before reporting a residual check", exit)
	case exit != 0:
		return exitError, fmt.Sprintf("the solver exited %d after its residual check passed; the run is unjudged", exit)
	}
	return exitPass, ""
}

// ── problem sizing ──────────────────────────────────────────────────────────

// defaultNB is the panel width. 512 keeps the 16-bit GEMM's K deep enough to
// be tensor-core bound rather than bound by reading and writing its FP32 C,
// while the panel — factored by one GPU while the others wait — stays a small
// share of each step.
const defaultNB = 512

// memoryFraction is the share of each accelerator's memory the matrix is
// sized to fill, at bytesPerElement (FP32) per element. The rest is the
// solver's per-step buffers (a 16-bit copy of L21 the height of the matrix,
// this rank's 16-bit U12, the FP64 vectors), the CUDA context, and margin. It
// is a CONSERVATIVE GUESS, not a measured footprint; an N that does not fit is
// an allocation failure (exit 3), never a verdict, and HPL_MXP_N overrides it.
const memoryFraction = 0.5

const bytesPerElement = 4

// sizeN picks the global matrix order for `ranks` accelerators each with
// memBytes of memory, rounded DOWN to a multiple of nb·ranks so every rank
// owns the same number of column blocks.
func sizeN(ranks int, memBytes uint64, nb int) (int, error) {
	if ranks < 1 || nb < 1 {
		return 0, errors.New("sizeN: ranks and nb must be positive")
	}
	if memBytes == 0 {
		return 0, errors.New("accelerator memory size is unknown")
	}
	elems := float64(ranks) * memoryFraction * float64(memBytes) / bytesPerElement
	step := nb * ranks
	n := int(math.Sqrt(elems)) / step * step
	if n < step {
		return 0, fmt.Errorf("%d bytes per accelerator is too little for one %d-wide panel per rank", memBytes, nb)
	}
	return n, nil
}
