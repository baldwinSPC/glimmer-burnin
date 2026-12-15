// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

// Command hpl-mxp-rocm is the AMD runner for the "hpl-mxp" TestKind: a
// mixed-precision dense solve (rocHPL-MxP) distributed over every accelerator
// of every target node, repeated for the duration budget, with the
// benchmark's own residual check as the correctness verdict and each node's
// power and temperature reported over the window.
//
// See README.md for what a pass claims and what each exit code means.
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
// stored result says which benchmark commit and which offload targets
// produced it.
var (
	builtTargets     = "unknown"
	rochplmxpVersion = "unknown"
)

// Where the node's devices and the image's tools are. BURNIN_SYSFS_ROOT (the
// name host-health and amd_ras.h use) and BURNIN_DEV_ROOT relocate /sys and
// /dev, and the BURNIN_HPL_MXP_* names stand fakes in for the benchmark and
// Open MPI, so a test can stage a node with render nodes and no hwmon, a tool
// that is absent, or a solve that never returns
// (runners/conformance_devicesim_test.go). A pod sets none of them, and the
// runner reads the node and runs what its image carries.
var (
	devDRI      = filepath.Join(envOr("BURNIN_DEV_ROOT", "/dev"), "dri")
	sysDRM      = filepath.Join(envOr("BURNIN_SYSFS_ROOT", "/sys"), "class", "drm")
	kfdTopology = filepath.Join(envOr("BURNIN_SYSFS_ROOT", "/sys"), "class", "kfd", "kfd", "topology", "nodes")
	benchmark   = envOr("BURNIN_HPL_MXP_BENCHMARK", "/opt/rochplmxp/bin/rochplmxp")
	ompiPrefix  = envOr("BURNIN_HPL_MXP_OMPI_PREFIX", "/opt/ompi")
)

const (
	workDir          = "/tmp/hpl-mxp"
	residualThresh   = "16.0"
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
	logf("[hpl-mxp] rocHPL-MxP %s, offload targets %q; rank %d of %d, duration %ds", rochplmxpVersion, builtTargets, rank, nranks, duration)

	// Which accelerators are ours. A count, not an identity — so a budget the
	// runtime does not match is exit 3, never an iteration over devices that
	// may belong to another pod (docs/dev/multi-device.md).
	nodes := renderNodes(devDRI)
	limits, limitsSet := os.LookupEnv("BURNIN_RESOURCE_LIMITS")
	claims, claimsSet := os.LookupEnv(resourceClaimsEnv)
	state, budget, detail := parseBudget(limits, limitsSet, claims, claimsSet)
	if state == budgetMalformed {
		return fin(exitError, "the pod's allocation is unusable (%s); the allocation cannot be established", detail)
	}
	// A node the operator knows carries accelerators (its fingerprint) that
	// this pod cannot see has a fault, not a test that does not apply. Asked
	// before the visible-count errors below, as device_fold.h's planIteration
	// asks it, so a node that lost its cards is a Fail and not an Error.
	if msg, err := acceleratorShortfallFromEnv(len(nodes), "amd.com/gpu"); err != nil {
		return fin(exitError, "%v", err)
	} else if msg != "" {
		return fin(exitFail, "%s", msg)
	}
	switch {
	case len(nodes) == 0:
		return fin(exitError, "no AMD accelerator render node under %s; nothing to solve on (is the amd.com/gpu device plugin allocating to this pod?)", devDRI)
	case state == budgetEstablished && budget == 0:
		return fin(exitError, "the pod was allocated no AMD GPU (amd.com/gpu limit or DRA claim) but sees %d render node(s); refusing to load devices that are not its own", len(nodes))
	case state == budgetEstablished && budget != len(nodes):
		return fin(exitError, "the pod was allocated %d AMD GPU(s) but sees %d render node(s); a count is not an identity, so which are ours cannot be established", budget, len(nodes))
	}
	metric("devices_visible", strconv.Itoa(len(nodes)))

	// A part this image has no kernels for must be refused before launch; HIP
	// has no JIT fallback, and the failure would otherwise arrive as a rocBLAS
	// error from inside the solve. Unknown (no KFD topology readable) is not a
	// mismatch.
	present := gfxTargets(kfdTopology)
	if bad := unsupported(present, builtTargets); len(bad) > 0 {
		return fin(exitError, "this image carries no code for %s (built for %q); rebuild with GPU_TARGETS including it", strings.Join(bad, " "), builtTargets)
	}
	// The image carries code for the RDNA parts in the shared list, but the
	// solve has never run on one, so such a part is not judged: exit 3,
	// before anything launches.
	if other := unjudged(present); len(other) > 0 {
		return fin(exitError, "%s: this runner judges only %s; rocHPL-MxP has never been run on this architecture by this project, "+
			"so the hardware is not judged (the image may carry code for it because every -rocm image builds the shared target list)",
			strings.Join(other, " "), judgedTargets)
	}
	vram := vramBytes(sysDRM, nodes)

	if isGroup && rank > 0 {
		return runWorker(rank, rootHost, len(nodes), vram, duration)
	}
	return runRoot(nranks, nodes, vram, duration)
}

// ── rank 0 (and Node scope, which is a group of one) ────────────────────────

func runRoot(nranks int, nodes []string, vram uint64, duration int) int {
	perNode := len(nodes)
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
				return fin(exitError, "rank %d has %d accelerator(s) and rank 0 has %d; the solve's grid needs the same count on every node", rank, h.Devices, perNode)
			}
			if h.VRAMBytes == 0 || vram == 0 {
				vram = 0
			} else if h.VRAMBytes < vram {
				vram = h.VRAMBytes
			}
		}
	}
	outcome := "error"
	defer func() {
		if r != nil {
			r.end(outcome)
		}
	}()

	g, err := chooseGrid(nranks, perNode)
	if err != nil {
		return fin(exitError, "%v", err)
	}
	nb := envInt("HPL_MXP_NB", defaultNB)
	n := envInt("HPL_MXP_N", 0)
	if n == 0 {
		if n, err = sizeN(g.P*g.Q, vram, nb); err != nil {
			return fin(exitError, "cannot size the problem: %v; set HPL_MXP_N explicitly", err)
		}
	}
	if err := os.MkdirAll(workDir, 0o755); err != nil {
		return fin(exitError, "cannot create %s: %v", workDir, err)
	}
	input := filepath.Join(workDir, "HPL-MxP.dat")
	if err := os.WriteFile(input, []byte(inputFile(n, nb, g, residualThresh)), 0o644); err != nil {
		return fin(exitError, "cannot write %s: %v", input, err)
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
	args := mpirunArgs(hostname, nranks, perNode, g, input)
	logf("[hpl-mxp] N=%d NB=%d grid %dx%d (node-local %dx%d) over %d node(s) x %d accelerator(s)",
		n, nb, g.P, g.Q, g.p, g.q, nranks, perNode)

	// The amdgpu RAS window (amd_ras.h, through ras_window.cc) brackets every
	// solve: a ue or de rise on this node's cards turns a pass into a Fail.
	// Refused before the solve, not after it, if it cannot be opened.
	ras, err := openRASWindow()
	if err != nil {
		return fin(exitError, "cannot open the amdgpu RAS window around the solve: %v", err)
	}
	w := startWatcher(sysDRM, nodes, samplePeriod)
	var t tally
	deadline := time.Now().Add(time.Duration(duration) * time.Second)
	code, why := exitPass, ""
	for {
		started := time.Now()
		exit, out := runJob(args)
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
	t.emit(residualThresh)
	// The deltas are evidence on every path; only a pass is changed by them.
	rasFailed, rasWhy, rasErr := ras.close()
	if code == exitPass {
		switch {
		case rasErr != nil:
			code, why = exitError, fmt.Sprintf("every solve passed, but the amdgpu RAS window around them could not be read: %v", rasErr)
		case rasFailed:
			code, why = exitFail, rasWhy
		}
	}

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

// mpirunArgs builds the launch. Rank 0's own node is named by its real
// hostname so PRRTE recognises it as local and starts no daemon for it; every
// other node is a label only the launch relay understands.
func mpirunArgs(hostname string, nranks, perNode int, g grid, input string) []string {
	hosts := []string{fmt.Sprintf("%s:%d", hostname, perNode)}
	for rank := 1; rank < nranks; rank++ {
		hosts = append(hosts, fmt.Sprintf("%s:%d", hostOfRank(rank), perNode))
	}
	args := []string{
		"--prefix", ompiPrefix,
		"--np", strconv.Itoa(nranks * perNode),
		"--host", strings.Join(hosts, ","),
		// Consecutive ranks per node: the node-local p x q block the
		// benchmark is told about assumes exactly this placement.
		"--map-by", "slot",
		"--bind-to", "none",
		"--wdir", workDir,
		"--mca", "pml", "ucx",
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
	return append(args, benchmark,
		"-P", strconv.Itoa(g.P), "-Q", strconv.Itoa(g.Q),
		"-p", strconv.Itoa(g.p), "-q", strconv.Itoa(g.q),
		"-it", "1", "-i", input)
}

// runJob runs one benchmark job, relaying its output to stderr behind a
// prefix and returning it for parsing.
//
// The prefix is load-bearing. A container log merges stdout and stderr, and
// the benchmark prints "||Ax-b||_oo/(...)= 0.0012 ...... PASSED" — a line
// with an '=' in it, which pkg/runner would otherwise read as a metric with a
// malformed name — and its "=====" rule lines are worse, since a prefix
// that ends in a space is trimmed off them and leaves a one-word key. A key
// with a space INSIDE it is prose, so the prefix carries one in its middle.
func runJob(args []string) (int, string) {
	var buf bytes.Buffer
	pw := &prefixWriter{prefix: "[rochplmxp] | ", stderr: os.Stderr}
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

func runWorker(rank int, rootHost string, devices int, vram uint64, duration int) int {
	ch, err := dialRoot(rootHost, controlPort, rendezvousWithin)
	if err != nil {
		return fin(exitError, "%v", err)
	}
	defer func() { _ = ch.conn.Close() }()
	if err := ch.send(message{Kind: kindHello, Rank: rank, Devices: devices, VRAMBytes: vram}); err != nil {
		return fin(exitError, "could not say hello to rank 0: %v", err)
	}

	// This node's own amdgpu RAS window, as rank 0 keeps one for its node.
	ras, err := openRASWindow()
	if err != nil {
		return fin(exitError, "rank %d: cannot open the amdgpu RAS window: %v", rank, err)
	}
	// This node's power and temperature are the worker's whole report: the
	// solve is rank 0's to judge, and every rank reporting its own tray is
	// what lets a group result say WHICH tray ran hot.
	w := startWatcher(sysDRM, renderNodes(devDRI), samplePeriod)
	// Idle bound: rank 0 is silent for the whole solve window, so this is the
	// budget plus generous room for problem setup and teardown.
	idle := time.Duration(duration)*time.Second + 30*time.Minute
	outcome, err := serveRoot(ch, idle)
	w.finish()
	rasFailed, rasWhy, rasErr := ras.close()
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
	// A ue or de rise on this node's cards is this node's fault, whatever the
	// solve concluded.
	switch {
	case rasErr != nil:
		return fin(exitError, "rank %d: the amdgpu RAS window around the solve could not be read: %v", rank, rasErr)
	case rasFailed:
		return fin(exitFail, "rank %d: %s", rank, rasWhy)
	}
	return fin(exitPass, "rank %d: node power and temperature over the window recorded; the solve's verdict is rank 0's (%s)", rank, outcome)
}
