// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

// Command hpl-mxp is the NVIDIA runner for the "hpl-mxp" TestKind: an in-house
// HPL-MxP class mixed-precision dense solve (hpl_mxp.cu) distributed over every
// accelerator of every target node, repeated for the duration budget, with
// HPL's scaled-residual check as the correctness verdict and each node's power
// and temperature reported over the window.
//
// This wrapper is the AMD runner's (runners/hpl-mxp-rocm) with the vendor
// parts swapped: the same Group launcher (control.go, byte-identical), the
// same verdict rules, a different solver and a different way of asking the
// hardware what it is. See README.md for what a pass claims and what each exit
// code means.
package main

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	exitPass  = 0
	exitFail  = 1
	exitError = 3
)

// Stamped at build time (-ldflags -X) from the Dockerfile's own values, so a
// stored result says which CUTLASS and which device code produced it.
var (
	cutlassVersion = "unknown"
	builtGencode   = "unknown"
)

// solverPath and ompiPrefix are where the image installs the solver and Open
// MPI. BURNIN_HPL_MXP_SOLVER and BURNIN_HPL_MXP_OMPI_PREFIX exist so a test can
// stand a fake solver and mpirun in for them (runners/conformance_devicesim_test.go);
// a pod sets neither, and the runner runs what its image carries.
var (
	solverPath = envOr("BURNIN_HPL_MXP_SOLVER", "/opt/hpl-mxp/bin/hpl-mxp-solver")
	ompiPrefix = envOr("BURNIN_HPL_MXP_OMPI_PREFIX", "/opt/ompi")
)

const (
	workDir          = "/tmp/hpl-mxp"
	defaultDurationS = 300
	// rendezvousWithin bounds how long rank 0 waits for every worker, and a
	// worker for rank 0. The operator creates workers only once rank 0 is
	// Ready, so this covers image pulls on N nodes, not a slow peer.
	rendezvousWithin = 10 * time.Minute
	samplePeriod     = time.Second
)

func main() {
	// mpirun starts this binary, under this name, wherever it would have
	// started ssh. See control.go.
	if filepath.Base(os.Args[0]) == agentName {
		os.Exit(runAgent(os.Args[1:]))
	}
	os.Exit(run())
}

func fin(code int, format string, args ...any) int {
	marker := map[int]string{
		exitPass: "HPL_MXP_PASS", exitFail: "HPL_MXP_FAIL", exitError: "HPL_MXP_ERROR",
	}[code]
	fmt.Printf("%s: %s\n", marker, sanitize(fmt.Sprintf(format, args...)))
	return code
}

// groupEnv reads the Group contract. isGroup says whether this is a Group
// execution at all, which is a different question from whether it is a
// well-formed one.
func groupEnv() (rank, nranks int, rootHost string, isGroup bool, err error) {
	rawRank := strings.TrimSpace(os.Getenv("BURNIN_RANK"))
	rawN := strings.TrimSpace(os.Getenv("BURNIN_NRANKS"))
	rootHost = strings.TrimSpace(os.Getenv("BURNIN_ROOT_HOST"))
	if rawRank == "" && rawN == "" {
		return 0, 1, "", false, nil
	}
	isGroup = true
	var e1, e2 error
	rank, e1 = strconv.Atoi(rawRank)
	nranks, e2 = strconv.Atoi(rawN)
	switch {
	case e1 != nil || e2 != nil:
		err = fmt.Errorf("BURNIN_RANK=%q BURNIN_NRANKS=%q are not both integers", rawRank, rawN)
	case nranks < 1:
		err = fmt.Errorf("BURNIN_NRANKS=%d — a collective needs at least one rank", nranks)
	case rank < 0 || rank >= nranks:
		err = fmt.Errorf("BURNIN_RANK=%d is outside [0,%d)", rank, nranks)
	case rank > 0 && rootHost == "":
		err = fmt.Errorf("BURNIN_ROOT_HOST is empty — rank %d has no rank 0 to join", rank)
	}
	return rank, nranks, rootHost, isGroup, err
}

func run() int {
	duration := envInt("BURNIN_DURATION_SECONDS", defaultDurationS)

	// Scope is answered FIRST, before any hardware inspection: which
	// rendezvous this pod is in is a fact about its environment, true whatever
	// is in the box.
	if role := strings.TrimSpace(os.Getenv("BURNIN_ROLE")); role != "" {
		return fin(exitError, "BURNIN_ROLE=%q is Pair scope; hpl-mxp is a Node or Group kind and has no two-endpoint form", role)
	}
	rank, nranks, rootHost, isGroup, err := groupEnv()
	if err != nil {
		return fin(exitError, "%v", err)
	}
	precision := envOr("HPL_MXP_PRECISION", "fp16")
	if precision != "fp16" && precision != "bf16" {
		return fin(exitError, "HPL_MXP_PRECISION=%q is not fp16 or bf16", precision)
	}
	logf("[hpl-mxp] in-house solver, CUTLASS %s, device code %q; rank %d of %d, %s trailing update, duration %ds",
		cutlassVersion, builtGencode, rank, nranks, precision, duration)

	// Which accelerators are ours, and whether this image can run on them,
	// is asked of the solver binary: it carries the CUDA runtime and
	// device_fold.h's allocation rule, and this wrapper is CGO-free. A node
	// short of the accelerators the operator knows it carries is exit 1; a
	// budget the runtime does not match, or a part with no code in the image,
	// is exit 3 before anything launches.
	p := probe(solverPath)
	if p.failure != "" {
		return fin(exitFail, "%s", p.failure)
	}
	if p.problem != "" {
		return fin(exitError, "%s", p.problem)
	}

	if isGroup && rank > 0 {
		return runWorker(rank, rootHost, p.devices, p.minMemBytes, duration)
	}
	return runRoot(nranks, p.devices, p.minMemBytes, duration, precision)
}

// ── rank 0 (and Node scope, which is a group of one) ────────────────────────

func runRoot(nranks, perNode int, mem uint64, duration int, precision string) int {
	var r *root
	if nranks > 1 {
		// Bound before anything else, so the operator's readiness probe on it
		// is a true statement that rank 0 can be joined.
		ln, err := net.Listen("tcp", fmt.Sprintf(":%d", controlPort))
		if err != nil {
			return fin(exitError, "rank 0 could not bind its control port %d: %v", controlPort, err)
		}
		r, err = gatherWorkers(ln, nranks, rendezvousWithin)
		// The listener stays open for the whole run, accepting and dropping:
		// a readiness probe on it must keep answering, or rank 0 would turn
		// NotReady the moment its workers arrived.
		defer func() { _ = ln.Close() }()
		go drainProbes(ln)
		if err != nil {
			return fin(exitError, "%v", err)
		}
		for rank := 1; rank < nranks; rank++ {
			h := r.hellos[rank]
			if h.Devices != perNode {
				r.end("error")
				return fin(exitError, "rank %d has %d accelerator(s) and rank 0 has %d; every node must contribute the same number of ranks", rank, h.Devices, perNode)
			}
			if h.VRAMBytes == 0 || mem == 0 {
				mem = 0
			} else if h.VRAMBytes < mem {
				mem = h.VRAMBytes
			}
		}
	}
	outcome := "error"
	defer func() {
		if r != nil {
			r.end(outcome)
		}
	}()

	ranks := nranks * perNode
	nb := envInt("HPL_MXP_NB", defaultNB)
	n := envInt("HPL_MXP_N", 0)
	if n == 0 {
		var err error
		if n, err = sizeN(ranks, mem, nb); err != nil {
			return fin(exitError, "cannot size the problem: %v; set HPL_MXP_N explicitly", err)
		}
	}
	if err := os.MkdirAll(workDir, 0o755); err != nil {
		return fin(exitError, "cannot create %s: %v", workDir, err)
	}

	if r != nil {
		_ = os.Remove(agentSocket)
		aln, err := net.Listen("unix", agentSocket)
		if err != nil {
			return fin(exitError, "cannot open the launch relay at %s: %v", agentSocket, err)
		}
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		go serveAgents(ctx, aln, r)
	}

	hostname, _ := os.Hostname()
	logf("[hpl-mxp] N=%d NB=%d over %d node(s) x %d accelerator(s), %s", n, nb, nranks, perNode, precision)

	w := startWatcher(solverPath, duration, samplePeriod)
	var t tally
	deadline := time.Now().Add(time.Duration(duration) * time.Second)
	code, why := exitPass, ""
	for seed := 1; ; seed++ {
		started := time.Now()
		exit, out := runJob(mpirunArgs(hostname, nranks, perNode, n, nb, precision, seed))
		solves := parseSolves(out)
		for _, s := range solves {
			t.add(s)
		}
		code, why = jobOutcome(exit, solves)
		if code != exitPass {
			break
		}
		// Never start a solve that the last one says will not finish inside
		// the budget: the pod's deadline is derived from the same number.
		took := time.Since(started)
		if time.Now().Add(took).After(deadline) {
			break
		}
	}
	w.finish()
	t.emit()

	switch code {
	case exitPass:
		outcome = "pass"
		return fin(exitPass, "%d solve(s) at N=%d over %d rank(s) all passed the residual check; slowest %s GFLOP/s",
			t.solves, t.n, t.ranks, formatFloat(t.minGflops))
	case exitFail:
		outcome = "fail"
		return fin(exitFail, "%s", why)
	default:
		return fin(exitError, "%s", why)
	}
}

// drainProbes accepts and immediately closes every further connection on the
// control port, until the listener is closed.
func drainProbes(ln net.Listener) {
	if tl, ok := ln.(*net.TCPListener); ok {
		_ = tl.SetDeadline(time.Time{})
	}
	for {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		_ = c.Close()
	}
}

// mpirunArgs builds one solve's launch. Rank 0's own node is named by its real
// hostname so PRRTE recognises it as local and starts no daemon for it; every
// other node is a label only the launch relay understands.
//
// MPI moves host buffers only (hpl_mxp.cu), so the transport is Open MPI's own
// ob1 over shared memory within a node and TCP between nodes: no UCX, no CUDA
// awareness, nothing in the MPI build that links an NVIDIA library.
func mpirunArgs(hostname string, nranks, perNode, n, nb int, precision string, seed int) []string {
	hosts := []string{fmt.Sprintf("%s:%d", hostname, perNode)}
	for rank := 1; rank < nranks; rank++ {
		hosts = append(hosts, fmt.Sprintf("%s:%d", hostOfRank(rank), perNode))
	}
	args := []string{
		"--prefix", ompiPrefix,
		"--np", strconv.Itoa(nranks * perNode),
		"--host", strings.Join(hosts, ","),
		// Consecutive ranks per node: the solver binds node-local rank i to
		// device i, which assumes exactly this placement.
		"--map-by", "slot",
		"--bind-to", "none",
		"--wdir", workDir,
		"--mca", "pml", "ob1",
		"--mca", "btl", "self,sm,tcp",
	}
	if nranks > 1 {
		args = append(args,
			"--prtemca", "plm_ssh_agent", agentName,
			// The remote shell is this image's bash; probing it would cost one
			// extra launch per node and could only find the same answer.
			"--prtemca", "plm_ssh_assume_same_shell", "1",
			// Rank 0 launches every daemon itself. Tree spawn would have a
			// worker's daemon launch the next, and workers cannot launch.
			"--prtemca", "plm_ssh_no_tree_spawn", "1",
		)
	}
	return append(args, solverPath, "solve",
		"--n", strconv.Itoa(n), "--nb", strconv.Itoa(nb),
		"--precision", precision, "--threshold", residualThresh,
		"--seed", strconv.Itoa(seed))
}

// runJob runs one solve, relaying its output to stderr behind a prefix and
// returning it for parsing.
//
// The prefix is load-bearing. A container log merges stdout and stderr, and
// what mpirun relays is not ours to vouch for: Open MPI's own diagnostics
// include word=value lines that pkg/runner would read as metrics. A key with a
// space INSIDE it is prose, so the prefix carries one in its middle, and every
// relayed line is prose whatever it says.
func runJob(args []string) (int, string) {
	var buf bytes.Buffer
	pw := &prefixWriter{prefix: "[hpl-mxp-solver] | ", stderr: os.Stderr}
	cmd := exec.Command(filepath.Join(ompiPrefix, "bin", "mpirun"), args...)
	sink := io.MultiWriter(&buf, pw)
	cmd.Stdout = sink
	cmd.Stderr = sink
	err := cmd.Run()
	pw.flush()
	if err != nil {
		if ee, ok := err.(*exec.ExitError); ok {
			return ee.ExitCode(), buf.String()
		}
		logf("[hpl-mxp] mpirun could not start: %v", err)
		return 255, buf.String()
	}
	return 0, buf.String()
}

// prefixWriter writes each complete line to out with a prefix.
type prefixWriter struct {
	mu      sync.Mutex
	prefix  string
	stderr  io.Writer // the benchmark's prose goes to stderr, never stdout
	partial []byte
}

func (p *prefixWriter) Write(b []byte) (int, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.partial = append(p.partial, b...)
	for {
		i := bytes.IndexByte(p.partial, '\n')
		if i < 0 {
			break
		}
		fmt.Fprintf(p.stderr, "%s%s\n", p.prefix, p.partial[:i])
		p.partial = p.partial[i+1:]
	}
	return len(b), nil
}

func (p *prefixWriter) flush() {
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.partial) > 0 {
		fmt.Fprintf(p.stderr, "%s%s\n", p.prefix, p.partial)
		p.partial = nil
	}
}

// ── worker ranks ────────────────────────────────────────────────────────────

func runWorker(rank int, rootHost string, devices int, mem uint64, duration int) int {
	ch, err := dialRoot(rootHost, controlPort, rendezvousWithin)
	if err != nil {
		return fin(exitError, "%v", err)
	}
	defer func() { _ = ch.conn.Close() }()
	if err := ch.send(message{Kind: kindHello, Rank: rank, Devices: devices, VRAMBytes: mem}); err != nil {
		return fin(exitError, "could not say hello to rank 0: %v", err)
	}

	// This node's power and temperature are the worker's whole report: the
	// solve is rank 0's to judge, and every rank reporting its own tray is
	// what lets a group result say WHICH tray ran hot.
	w := startWatcher(solverPath, duration, samplePeriod)
	// Idle bound: rank 0 is silent for the whole solve window, so this is the
	// budget plus generous room for problem setup and teardown.
	idle := time.Duration(duration)*time.Second + 30*time.Minute
	outcome, err := serveRoot(ch, idle)
	w.finish()
	if err != nil {
		return fin(exitError, "rank %d: %v", rank, err)
	}
	// The worker's own measurement — its tray's power and temperature — was
	// taken whatever the solve concluded; the collective's verdict is rank 0's
	// and the group fold applies it. An "error" outcome means the solve never
	// ran to a conclusion, so this tray was not under the load it reports on.
	if outcome == "error" {
		return fin(exitError, "rank %d: rank 0 could not complete the solve, so this node's readings are not of a loaded node", rank)
	}
	return fin(exitPass, "rank %d: node power and temperature over the window recorded; the solve's verdict is rank 0's (%s)", rank, outcome)
}
