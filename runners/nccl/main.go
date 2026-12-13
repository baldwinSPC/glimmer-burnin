// Command burnin-nccl is the entrypoint of the runner image for the "nccl"
// TestKind: a two-rank NCCL all-reduce across the link between TWO nodes.
//
// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.
//
// This file is original work licensed under Apache-2.0. It drives nccl_pair,
// this repository's own two-rank harness (see nccl_pair.cu for why nccl-tests is
// not used directly), which links NVIDIA NCCL — BSD-3-Clause. See README.md.
//
// # What this measures
//
// ib-write-bw measures the wire. This measures what a COLLECTIVE achieves over
// that wire: NCCL's own transport selection, its protocol and algorithm choices,
// and the copies it needs on a node with no GPUDirect RDMA. The two numbers
// answer different questions and a fleet wants both — a link can be perfect and
// the collective still slow because NCCL fell back to a socket transport.
//
// Output contract (pkg/runner):
//
//	exit 0  NCCL_PASS            the collective ran and its results were correct
//	exit 1  NCCL_FAIL: <reason>  the collective ran and returned wrong data
//	exit 2  NCCL_SKIP: <reason>  the test does not apply to this node
//	exit 3  NCCL_ERROR: <reason> the runner could not measure the collective
//
// Metrics, printed BEFORE the decision (see results.go for why exactly one value
// is emitted per name):
//
//	busbw=<GB/s>       -> busBandwidthGBs  (pkg/runner alias table)
//	algbw=<GB/s>       -> algBandwidthGBs  (pkg/runner alias table)
//	latency_us=<usec>  -> latencyUs        (generic normalisation)
//	wrong_count=<n>    -> miscompares      (pkg/runner alias table)
//
// # Why this runner ships NO default threshold, and why the obvious one is wrong
//
// A 2-rank all-reduce cannot exceed the link. On the DGX Spark pair this was
// developed against, ib_write_bw plateaus at 99.6 Gb/s because the ConnectX-7
// attaches at PCIe Gen5 x4 — the wire is 200G and the host can only feed half of
// it. 99.6 Gb/s is 12.45 GB/s, so a threshold of `busBandwidthGBs >= 20` is not
// merely strict, it is ARITHMETICALLY UNREACHABLE on this hardware and would
// condemn every node in the fleet for a property of the part. Ship the
// measurement, decide the gate from the measurement.
package main

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

const (
	exitPass  = 0
	exitFail  = 1
	exitSkip  = 2
	exitError = 3
)

const (
	pairRoleServer = "server"
	pairRoleClient = "client"
)

const (
	// defaultHealthPort is the wrapper's control/readiness listener. nccl_pair's
	// bootstrap port and NCCL's own ports are all separate from it; see
	// rendezvous.go for why the readiness port must be one nothing else uses.
	defaultHealthPort = 18530
	// defaultBootstrapPort is where rank 0 publishes the ncclUniqueId.
	defaultBootstrapPort   = 18535
	defaultWarmupIters     = 5
	defaultTimedIters      = 20
	defaultDurationSeconds = 60
	// minGPUsForNodeScope is why a Pair exists for this kind. An all-reduce
	// needs at least two ranks; at Node scope those ranks must be two GPUs in
	// one box.
	minGPUsForNodeScope = 2
)

// nvidiaGPUDir is where the NVIDIA driver publishes one directory per bound GPU.
var nvidiaGPUDir = filepath.Join(rootFromEnv("BURNIN_PROC_ROOT", "/proc"), "driver", "nvidia", "gpus")

// ncclPair is the harness binary the image installs. BURNIN_PROC_ROOT and
// BURNIN_NCCL_PAIR_BIN exist so a test can stage a node with GPUs and a
// harness that is absent or never returns (runners/conformance_devicesim_test.go);
// a pod sets neither, and the runner reads the node and runs the image's own
// harness.
var ncclPair = rootFromEnv("BURNIN_NCCL_PAIR_BIN", "/usr/local/bin/nccl_pair")

func rootFromEnv(name, def string) string {
	if v := strings.TrimSpace(os.Getenv(name)); v != "" {
		return v
	}
	return def
}

// ncclVersion is stamped by the image build (-ldflags -X). A collective's
// bandwidth is only comparable across a fleet if the library that produced it is
// the same, so it is logged with every run rather than left to the image tag.
var ncclVersion = "unknown"

func main() { os.Exit(run()) }

func fin(code int, format string, args ...any) int {
	marker := map[int]string{
		exitPass: "NCCL_PASS", exitFail: "NCCL_FAIL",
		exitSkip: "NCCL_SKIP", exitError: "NCCL_ERROR",
	}[code]
	fmt.Printf("%s: %s\n", marker, sanitize(fmt.Sprintf(format, args...)))
	return code
}

func run() int {
	role := strings.TrimSpace(os.Getenv("BURNIN_ROLE"))
	peerHost := strings.TrimSpace(os.Getenv("BURNIN_PEER_HOST"))
	peerNode := strings.TrimSpace(os.Getenv("BURNIN_PEER_NODE"))
	duration := envInt("BURNIN_DURATION_SECONDS", defaultDurationSeconds)

	// A typo'd transport expectation is an authoring error: refuse it up front
	// at every scope, before any rendezvous, rather than after a full sweep.
	if expected, err := expectedTransportFromEnv(); err != nil {
		return fin(exitError, "%v", err)
	} else if err := expectationConflict(expected, os.Getenv); err != nil {
		return fin(exitError, "%v", err)
	}

	// GROUP SCOPE IS ANSWERED FIRST, and before any hardware inspection.
	//
	// Which rendezvous this pod is in is a fact about the ENVIRONMENT the operator
	// handed it, true whatever is in the box. Letting a "no accelerator visible"
	// skip answer first would reply to a question nobody asked — and reply with
	// the one verdict that certifies (#118).
	if rank, nranks, rootHost, isGroup, err := groupRendezvous(); isGroup {
		if err != nil {
			return fin(exitError, "%v", err)
		}
		return runGroupRank(rank, nranks, rootHost, duration)
	}

	gpus := countGPUs()
	logf("NCCL %s; role=%s peer=%s (node %s) duration=%ds gpus=%d",
		ncclVersion, role, peerHost, peerNode, duration, gpus)

	if code, done := expectedAcceleratorCheck(gpus); done {
		return code
	}
	if gpus == 0 {
		return fin(exitSkip, "no NVIDIA accelerator is visible to this pod "+
			"(%s is absent or empty) — a collective needs one", nvidiaGPUDir)
	}

	// ── Node scope ────────────────────────────────────────────────────────────
	// role == "" is what a Node-scope run looks like from here — Group is
	// already ruled out above, and the operator injects no BURNIN_ROLE at Node
	// scope. But that ABSENCE is not what grants this pod permission to run a
	// collective: what does is the POSITIVE fact checked inside
	// nodeScopeDecision, gpus >= minGPUsForNodeScope. Reading an absent
	// variable as capability rather than checking a hardware fact is the exact
	// failure the groupCapableKinds guard exists to catch on the Group side
	// (#118) — this is its Node-scope mirror, and the reason the check lives in
	// its own named function rather than inline here.
	if role == "" {
		if skip, reason := nodeScopeDecision(gpus); skip {
			return fin(exitSkip, "%s", singleNodeLead(envInt("BURNIN_RUN_NODE_COUNT", 0))+reason)
		}
		return runNodeScope(gpus)
	}
	// THE MEMLOCK GATE, checked before the rendezvous on purpose: a node that
	// cannot register NCCL's buffers must not hold its peer's node hostage while
	// it waits for a handshake it will fail immediately afterwards.
	soft, raised, mlErr := memlock()
	if mlErr != nil {
		return fin(exitError, "%v", mlErr)
	}
	if raised {
		logf("raised the RLIMIT_MEMLOCK soft limit to the hard limit (%s)", humanLimit(soft))
	}
	// Never "KEY = value": a container's stdout and stderr merge into one
	// stream once Kubernetes has harvested the pod's log, and pkg/runner.Parse
	// scans that merged stream for key=value lines. This is prose, not a
	// metric — an "=" here would make it look like one on every dispatch
	// through the operator, silently, since bare-metal keeps stdout and
	// stderr separate and would never see it (#518).
	logf("RLIMIT_MEMLOCK is %s (this runner needs at least %s)", humanLimit(soft), humanLimit(requiredMemlockBytes))
	if !memlockSufficient(soft) {
		return fin(exitError, "%s", memlockAdvice(soft))
	}

	if role != pairRoleServer && role != pairRoleClient {
		return fin(exitError, "BURNIN_ROLE=%q is neither %q nor %q", role, pairRoleServer, pairRoleClient)
	}
	// ONLY THE CLIENT NEEDS IT. The server learns its peer from the accepted
	// connection (conn.RemoteAddr) — see rendezvous.go, which explains why it
	// MUST: the server starts first, and in-cluster its peer's DNS name does not
	// resolve until the operator creates the client, which the operator will not
	// do until the server is Ready. So the server has never read this value.
	//
	// Requiring it anyway made the variable a presence token, and that broke the
	// bare-metal dispatcher outright: `burnin run --role server` correctly does
	// not set a peer it knows the server cannot use, so every Pair test errored
	// before the server bound its socket (#287). The operator sets it for both
	// roles, so in-cluster hid this completely.
	//
	// tcp-baseline already had the right shape and is the model.
	if role == pairRoleClient && peerHost == "" {
		return fin(exitError, "BURNIN_ROLE=%s is the deciding side but BURNIN_PEER_HOST is empty — there is no peer to dial", role)
	}

	cfg := plan{
		memlock:       soft,
		healthPort:    envInt("BURNIN_HEALTH_PORT", defaultHealthPort),
		bootstrapPort: envInt("BURNIN_BOOTSTRAP_PORT", defaultBootstrapPort),
		warmup:        envInt("BURNIN_NCCL_WARMUP_ITERS", defaultWarmupIters),
		iters:         envInt("BURNIN_NCCL_ITERS", defaultTimedIters),
		sizes:         strings.TrimSpace(os.Getenv("BURNIN_NCCL_SIZES")),
	}
	sizes, sizesErr := harnessSizes(os.Getenv(sweepAxisEnv), cfg.sizes)
	if sizesErr != nil {
		return fin(exitError, "%v", sizesErr)
	}
	cfg.sizes = sizes
	cfg.peerWait = time.Duration(duration) * time.Second
	if cfg.peerWait < 2*time.Minute {
		cfg.peerWait = 2 * time.Minute
	}
	if err := checkPorts(cfg); err != nil {
		return fin(exitError, "%v", err)
	}

	// RDMA discovery is advisory here, not a gate: NCCL can fall back to a
	// socket transport, and a collective over sockets is a slow result rather
	// than an inapplicable test. Discovery exists to PIN the fabric NIC, because
	// left to itself NCCL may pick the wireless interface or a CNI overlay.
	ports, err := discoverPorts()
	if err != nil && !errors.Is(err, errNoRDMA) {
		logf("could not enumerate RDMA devices (%v); NCCL will choose its own transport", err)
	}
	for _, p := range ports {
		logf("found %s", p)
	}

	if role == pairRoleServer {
		return runServer(ports, cfg)
	}
	return runClient(ports, peerHost, cfg)
}

type plan struct {
	// memlock is this process's RLIMIT_MEMLOCK soft limit; see memlock.go.
	memlock       uint64
	healthPort    int
	bootstrapPort int
	warmup        int
	iters         int
	sizes         string
	peerWait      time.Duration
}

// expectedAcceleratorCheck turns "fewer accelerators than the node is known to
// carry" into a Fail, before any of the skips below can excuse it. The operator
// sets BURNIN_EXPECTED_ACCELERATORS from the node's fingerprint; without it
// (unknown) nothing here changes and a node with none is still an honest skip.
// done is true when the run is over, with its exit code.
func expectedAcceleratorCheck(gpus int) (code int, done bool) {
	msg, err := acceleratorShortfallFromEnv(gpus, "nvidia.com/gpu")
	if err != nil {
		return fin(exitError, "%v", err), true
	}
	if msg != "" {
		return fin(exitFail, "%s", msg), true
	}
	return 0, false
}

// countGPUs asks the driver, not CUDA. This runs before any CUDA context exists
// and must work in a pod whose accelerator is busy.
func countGPUs() int {
	if entries, err := os.ReadDir(nvidiaGPUDir); err == nil {
		return len(entries)
	}
	devs, _ := filepath.Glob("/dev/nvidia[0-9]*")
	return len(devs)
}

// ── Node scope: intra-node, ncclCommInitAll ──────────────────────────────────
//
// Everything below is the second path nccl_pair.cu grew (see its file header):
// one process, every device the pod was allocated, joined into N
// communicators in-process rather than N processes finding each other over
// TCP. It exists because DGX BasePOD validation runs the 8-GPU intra-node
// all-reduce BEFORE any multi-node test, and AMD's CVF gates intra-node
// all-reduce bandwidth the same way — neither is a Pair or Group measurement.
//
// nodeScopeDecision is pulled out as a PURE function, taking only the device
// count, so it is unit-tested with no GPU in nodescope_test.go — this project
// has no multi-GPU node, so this function and collective.h's C++ arithmetic
// are the only places the >=2-device path is exercised before real hardware
// (see issue #406).
func nodeScopeDecision(gpus int) (skip bool, reason string) {
	if gpus < minGPUsForNodeScope {
		return true, fmt.Sprintf(
			"this node has %d accelerator(s) and an all-reduce needs at least %d ranks; "+
				"BURNIN_ROLE is unset, so this is a Node-scope run and there is no second node to be the other rank. "+
				"Run this TestKind at scope: Pair to measure the collective across the fabric",
			gpus, minGPUsForNodeScope)
	}
	return false, ""
}

// singleNodeLead is BURNIN_RUN_NODE_COUNT's one use: when the run selected a
// single node, a skip says so. Wording only — nodeScopeDecision still decides
// from the device count alone, so an unset or odd value changes nothing but the
// message.
func singleNodeLead(runNodes int) string {
	if runNodes == 1 {
		return "only one node in scope for a collective; nothing to pair with. "
	}
	return ""
}

// ncclCollectives is every value BURNIN_VARIANT_COLLECTIVE accepts, in the
// exact spelling collective.h's ParseCollective (nccl_pair.cu) also accepts —
// the two validate independently and must agree on the vocabulary, not on the
// decision, exactly as parseArgs re-validates everything main.go already
// checked rather than trusting its own caller.
var ncclCollectives = map[string]bool{
	"allreduce": true, "allgather": true, "reducescatter": true, "alltoall": true,
}

const defaultCollective = "allreduce"

// resolveCollective reads the variant axis and validates it. An unrecognised
// value is refused rather than silently measured as allreduce: a result
// gated by thresholds written for one collective is worse than no result if
// it was actually measuring a different one, and nothing would say so.
func resolveCollective() (string, error) {
	raw := strings.TrimSpace(os.Getenv("BURNIN_VARIANT_COLLECTIVE"))
	if raw == "" {
		return defaultCollective, nil
	}
	if !ncclCollectives[raw] {
		return "", fmt.Errorf("BURNIN_VARIANT_COLLECTIVE=%q is not one of allreduce, allgather, reducescatter, "+
			"alltoall — refusing rather than measuring a different collective than the profile asked for", raw)
	}
	return raw, nil
}

// nodeScopeArgs builds the harness invocation for the intra-node path — pulled
// out for the same reason harnessArgs is, so the shape of the command line is
// checked without invoking a process (TestNodeScopeArgs).
func nodeScopeArgs(collective string, warmup, iters int, sizes string) []string {
	a := []string{ncclPair, "--local-multi-gpu", "--collective", collective,
		"--warmup", strconv.Itoa(warmup),
		"--iters", strconv.Itoa(iters),
	}
	if sizes != "" {
		a = append(a, "--sizes", sizes)
	}
	return a
}

// runNodeScope drives the intra-node collective. There is no rendezvous here
// at all — no peer to wait for, no bootstrap port to publish a handle on —
// because there is only one process and it never talks to another pod.
func runNodeScope(gpus int) int {
	collective, err := resolveCollective()
	if err != nil {
		return fin(exitError, "%s", err.Error())
	}

	// BEST-EFFORT ONLY, and never fatal here — the one place this runner's
	// memlock handling differs from the cross-node path. An intra-node
	// collective over NVLink, PCIe P2P or shared memory registers no pinned
	// buffers the way NCCL's net transport does, so a small RLIMIT_MEMLOCK does
	// not stop it. It matters ONLY if NCCL falls back to net transport within
	// one box — an unusual configuration this runner does not assume — and if
	// that happens the harness's own failure is still recognised below by the
	// same looksLikeMemlockExhaustion check runClient and runGroupRank use.
	soft, raised, mlErr := memlock()
	if mlErr != nil {
		logf("could not read RLIMIT_MEMLOCK (%v); continuing — an intra-node collective does not need it "+
			"unless NCCL falls back to net transport", mlErr)
	} else if raised {
		logf("raised the RLIMIT_MEMLOCK soft limit to the hard limit (%s)", humanLimit(soft))
	}

	sizes, err := harnessSizes(os.Getenv(sweepAxisEnv), os.Getenv("BURNIN_NCCL_SIZES"))
	if err != nil {
		return fin(exitError, "%v", err)
	}
	args := nodeScopeArgs(collective, envInt("BURNIN_NCCL_WARMUP_ITERS", defaultWarmupIters),
		envInt("BURNIN_NCCL_ITERS", defaultTimedIters), sizes)

	// NCCL_DEBUG=INFO feeds ncclTransport (see classifyTransport); the Pair and
	// Group paths request it too, via ncclEnv.
	env := []string{"NCCL_DEBUG=INFO", "NCCL_DEBUG_SUBSYS=INIT,GRAPH"}

	logf("NCCL %s; Node scope, collective=%s, gpus=%d", ncclVersion, collective, gpus)

	out, runErr := runHarness(args, env, 20*time.Minute)
	echo(out)
	if runErr != nil && !strings.Contains(out, "RESULT ") {
		if looksLikeMemlockExhaustion(out) {
			if mlErr != nil {
				// soft was never actually read (see the memlock() call above), so
				// reporting it here would print a fabricated "RLIMIT_MEMLOCK is 0 B"
				// — a limit this runner never measured, stated as fact.
				return fin(exitError, "the intra-node harness could not register its NCCL transport buffers — this "+
					"happens only if NCCL fell back to net transport within the node. RLIMIT_MEMLOCK could not be "+
					"read (%v), so its value is unknown rather than exhausted; check the container runtime's memlock "+
					"limit directly", mlErr)
			}
			return fin(exitError, "the intra-node harness could not register its NCCL transport buffers — this "+
				"happens only if NCCL fell back to net transport within the node. %s", memlockAdvice(soft))
		}
		return fin(exitError, "the intra-node harness failed: %v", runErr)
	}
	s, err := parseSweep(out)
	if err != nil {
		return fin(exitError, "reading the harness output: %v", err)
	}

	// ranks is how many devices actually joined THIS collective — main.go
	// already knows it without asking the harness, because it is the same
	// count that decided whether to run at all.
	metric("ranks", strconv.Itoa(gpus))
	transportEvidence(out)

	return reportCollective(s, gpus, fmt.Sprintf("%d devices on this node", gpus), collective)
}

// ── server (rank 0) ──────────────────────────────────────────────────────────

func runServer(ports []rdmaPort, cfg plan) int {
	//nolint:gosec // the peer pod reaches this over the pod network; there is no single interface to bind
	ln, err := net.Listen("tcp", fmt.Sprintf(":%d", cfg.healthPort))
	if err != nil {
		return fin(exitError, "binding the rendezvous/readiness port %d: %v", cfg.healthPort, err)
	}
	defer func() { _ = ln.Close() }()
	logf("listening on :%d for the %s endpoint (this is the readinessProbe port)", cfg.healthPort, pairRoleClient)

	ch, err := acceptPeer(ln, cfg.peerWait, logf)
	if err != nil {
		return fin(exitError, "%v — the collective was never run", err)
	}
	defer func() { _ = ch.Close() }()

	peerIP := ch.peerIP()
	logf("%s endpoint connected from %s", pairRoleClient, peerIP)

	// A Pair server is not told its peer (#287): the rendezvous it just
	// completed is the schedule, so the hello's source is the one address it
	// may route to.
	peers, err := newPeerAllowlist(peerIP.String())
	if err != nil {
		return fin(exitError, "the %s endpoint's address cannot be a peer: %v", pairRoleClient, err)
	}

	if peer := ch.peerHello.Memlock; peer > 0 && !memlockSufficient(peer) {
		reason := fmt.Sprintf("the %s endpoint reports %s", pairRoleClient, memlockAdvice(peer))
		_ = ch.send(message{Kind: kindAbort, Reason: reason})
		return fin(exitError, "%s", reason)
	}

	env := ncclEnv(ports, peers, peerIP)
	args := harnessArgs(0, "", cfg)
	// Every ACTIVE rail's error counters across the collective (#948): NCCL
	// may stripe over any of them.
	fw := StartFabricWatch(FabricSysfsRoot(), fabricActivePorts(ports), FabricSystemEthtool())

	logf("starting %s", strings.Join(args, " "))
	cmd := exec.Command(args[0], args[1:]...)
	cmd.Env = append(os.Environ(), env...)
	var buf strings.Builder
	cmd.Stdout, cmd.Stderr = &buf, &buf
	if err := cmd.Start(); err != nil {
		_ = ch.send(message{Kind: kindAbort, Reason: err.Error()})
		return fin(exitError, "starting the rank-0 harness: %v", err)
	}

	// Release rank 1 only once rank 0's bootstrap socket EXISTS. A rank 1 that
	// connects first would retry (nccl_pair.cu does), but the operator's own
	// readiness gate is only as good as what it gates on, and "the process
	// started" is not the same claim as "the port is bound".
	if err := waitForListener(cfg.bootstrapPort, 90*time.Second); err != nil {
		_ = cmd.Process.Kill()
		_, _ = cmd.Process.Wait()
		echo(buf.String())
		_ = ch.send(message{Kind: kindAbort, Reason: err.Error()})
		return fin(exitError, "the rank-0 harness never published its bootstrap handle: %v", err)
	}
	logf("rank 0 bootstrap handle is published on %d, releasing the %s endpoint", cfg.bootstrapPort, pairRoleClient)
	if err := ch.send(message{Kind: kindPhase, Phase: phaseCollective, Port: cfg.bootstrapPort}); err != nil {
		_ = cmd.Process.Kill()
		_, _ = cmd.Process.Wait()
		return fin(exitError, "releasing the %s endpoint: %v", pairRoleClient, err)
	}

	waitErr := cmd.Wait()
	echo(buf.String())
	if waitErr != nil {
		logf("the rank-0 harness exited with %v", waitErr)
	}
	// Under serverFabricErrorDelta, which the Pair merge keeps beside the
	// client's own.
	fabricWhy := FabricReport(fw.Finish(), true, metric, logf)
	if m, err := ch.recv(2 * time.Minute); err == nil && m.Kind == kindAbort {
		return fin(exitError, "the %s endpoint aborted: %s", pairRoleClient, m.Reason)
	}
	_ = ch.send(message{Kind: kindEnd})

	// Rank 0 judges its OWN buffers: the client cannot see a miscompare on this
	// node, so a verdict that ignored it would certify corrupt data.
	if code, msg := serverVerdict(buf.String(), waitErr, peerIP); code != exitPass {
		return fin(code, "%s", msg)
	}
	if fabricWhy != "" {
		return fin(exitError, "%s (the %s end)", fabricWhy, pairRoleServer)
	}

	// NOT a pass on its own: the operator treats a server that exited cleanly
	// with no client report as an Error, because no collective completed.
	return fin(exitPass, "rank 0 completed the collective with %s and no miscompares; "+
		"the %s endpoint's measurement is the pair's verdict", peerIP, pairRoleClient)
}

// serverVerdict decides whether rank 0's own harness run was clean. Anything
// short of a completed sweep that reported RESULT_WRONG 0 is not a pass: a
// failed harness or unparseable output is an Error (nothing was established),
// and a nonzero miscompare count is a Fail (the hardware returned wrong data).
func serverVerdict(out string, waitErr error, peerIP net.IP) (int, string) {
	s, err := parseSweep(out)
	if err != nil {
		if waitErr != nil {
			return exitError, fmt.Sprintf("the rank-0 harness failed against %s: %v", peerIP, waitErr)
		}
		return exitError, fmt.Sprintf("reading the rank-0 harness output: %v", err)
	}
	if s.WrongReported && s.Wrong > 0 {
		return exitFail, fmt.Sprintf("rank 0: the all-reduce returned %d incorrect element(s) on THIS "+
			"node across the sweep — the collective completed and the data is wrong", s.Wrong)
	}
	if waitErr != nil {
		return exitError, fmt.Sprintf("the rank-0 harness exited with %v after printing results", waitErr)
	}
	if !s.WrongReported {
		return exitError, "the rank-0 harness never reported its miscompare count, so its data was not verified"
	}
	return exitPass, ""
}

// ── client (rank 1) ──────────────────────────────────────────────────────────

func runClient(ports []rdmaPort, peerHost string, cfg plan) int {
	peers, err := newPeerAllowlist(peerHost)
	if err != nil {
		return fin(exitError, "BURNIN_PEER_HOST: %v", err)
	}
	ch, err := dialPeer(peers, peerHost, cfg.healthPort, message{Memlock: cfg.memlock}, cfg.peerWait, logf)
	if err != nil {
		return fin(exitError, "%v — the collective was never run", err)
	}
	defer func() { _ = ch.Close() }()

	peerIP := ch.peerIP()
	m, err := ch.recv(cfg.peerWait)
	if err != nil {
		return fin(exitError, "control channel to the %s endpoint failed: %v", pairRoleServer, err)
	}
	switch m.Kind {
	case kindAbort:
		return fin(exitError, "the %s endpoint aborted: %s", pairRoleServer, m.Reason)
	case kindPhase:
		if m.Port > 0 {
			cfg.bootstrapPort = m.Port
		}
	default:
		return fin(exitError, "the %s endpoint sent %q instead of a phase", pairRoleServer, m.Kind)
	}

	env := ncclEnv(ports, peers, peerIP)
	args := harnessArgs(1, peerIP.String(), cfg)

	fw := StartFabricWatch(FabricSysfsRoot(), fabricActivePorts(ports), FabricSystemEthtool())
	out, runErr := runHarness(args, env, 20*time.Minute)
	echo(out)
	if runErr != nil && !strings.Contains(out, "RESULT ") {
		_ = ch.send(message{Kind: kindAbort, Reason: runErr.Error()})
		if looksLikeMemlockExhaustion(out) {
			// cfg.memlock is THIS end's own soft limit, already confirmed
			// sufficient by main()'s pre-flight gate before runClient could
			// ever be reached — so it cannot be why THIS failed. See #478
			// and memlockRuledOut's own comment.
			return fin(exitError, "the rank-1 harness could not register its NCCL transport buffers against %s. %s",
				peerIP, memlockRuledOut(cfg.memlock))
		}
		return fin(exitError, "the rank-1 harness failed against %s: %v", peerIP, runErr)
	}
	s, err := parseSweep(out)
	if err != nil {
		_ = ch.send(message{Kind: kindAbort, Reason: err.Error()})
		return fin(exitError, "reading the harness output: %v", err)
	}
	_ = ch.send(message{Kind: kindDone, Phase: phaseCollective})

	// The client reports the pair's metrics (the server's measurement is not
	// the verdict), so the transport is read from its log. NET channels are
	// logged by both ends, so this is the pair's path.
	transportEvidence(out)
	if why := fabricVerdict(fw, s); why != "" {
		return fin(exitError, "%s", why)
	}
	return reportCollective(s, 2, peerIP.String(), defaultCollective)
}

// reportCollective turns a parsed sweep into metrics and a verdict.
//
// It is SHARED across every scope that can report a collective — Pair, Group
// and now Node — and that is the point: the paths differ in how the ranks
// find each other and in nothing else about what a collective means. Separate
// copies would be separate chances for the metric set, the miscompare rule or
// the scaling-factor cross-check to drift, and a fleet's stored bandwidth
// would then depend on which scope or which collective produced it — exactly
// the "one brain, two dispatchers" failure this project keeps guarding
// against, now with a third dispatcher and four collectives instead of one.
//
// nranks is a parameter rather than a constant because it is the ONLY thing
// AllReduce's arithmetic depends on: bus bandwidth is algorithm bandwidth
// scaled by 2*(n-1)/n, which is exactly 1 at two ranks and is not at three.
// collective is a second parameter for the same reason: the scale factor
// AllGather, ReduceScatter and AllToAll need is (n-1)/n, not 2*(n-1)/n — see
// busBandwidthFactorForCollective. Every scope but Node passes
// defaultCollective ("allreduce"), which is the only collective they measure.
func reportCollective(s sweep, nranks int, peers string, collective string) int {
	peak, okPeak := s.Peak()
	small, okSmall := s.Smallest()
	if !okPeak {
		return fin(exitError, "the harness produced no usable measurement")
	}

	// The whole sweep goes to the log as evidence; only one value per metric is
	// emitted. See results.go.
	for _, x := range s.Samples {
		logf("  %10s  %9.1f us  alg %7.2f GB/s  bus %7.2f GB/s", humanBytes(x.Bytes), x.TimeUs, x.AlgGBs, x.BusGBs)
	}
	// Re-derive the harness's own arithmetic from the other side. If these ever
	// disagree, one of the two files changed its formula or its units and the
	// fleet's stored bandwidth silently rescaled; better to say so in the log
	// than to let the number drift. It is worth MORE at Group and Node scope
	// than at Pair: the AllReduce factor is exactly 1 at two ranks, so a broken
	// factor is invisible there and shows up the moment a third rank joins.
	factor := busBandwidthFactorForCollective(collective, nranks)
	if want := peak.AlgGBs * factor; math.Abs(want-peak.BusGBs) > 0.01*math.Max(1, want) {
		logf("WARNING: the harness reported busBandwidth %.4f GB/s where alg %.4f x %.2f = %.4f — "+
			"nccl_pair.cu and results.go disagree about the %s scaling factor",
			peak.BusGBs, peak.AlgGBs, factor, want, collective)
	}

	// ── metrics, before the decision ──────────────────────────────────────────
	metric("busbw", strconv.FormatFloat(peak.BusGBs, 'f', 2, 64))
	metric("algbw", strconv.FormatFloat(peak.AlgGBs, 'f', 2, 64))
	if okSmall {
		metric("latency_us", strconv.FormatFloat(small.TimeUs, 'f', 2, 64))
	}
	if s.WrongReported {
		metric("wrong_count", strconv.FormatInt(s.Wrong, 10))
	}
	// The curve itself, one name per swept size, and its shape. See results.go.
	for _, kv := range sweepMetrics(s) {
		metric(kv[0], kv[1])
	}
	// A miscompare count that was never produced is NOT emitted as 0: the run
	// did not establish it, and "never emit a 0 you did not measure" is the rule.
	// It is not "n/a" either — that sentinel is for hardware which cannot produce
	// a measurement, and this hardware plainly can.

	if s.WrongReported && s.Wrong > 0 {
		return fin(exitFail, "the %s returned %d incorrect element(s) across the sweep — "+
			"the collective completed but the data is wrong", collective, s.Wrong)
	}
	if peak.BusGBs <= 0 {
		return fin(exitFail, "the collective completed carrying no traffic (busBandwidthGBs=%.2f)", peak.BusGBs)
	}
	return fin(exitPass, "peak bus bandwidth %.2f GB/s at %s over %d ranks (%s) with %s; "+
		"acceptance is the profile's thresholds to decide",
		peak.BusGBs, humanBytes(peak.Bytes), nranks, collective, peers)
}

// ── harness invocation ───────────────────────────────────────────────────────

func harnessArgs(rank int, peer string, cfg plan) []string {
	a := []string{ncclPair,
		"--rank", strconv.Itoa(rank),
		"--nranks", "2",
		"--port", strconv.Itoa(cfg.bootstrapPort),
		"--warmup", strconv.Itoa(cfg.warmup),
		"--iters", strconv.Itoa(cfg.iters),
	}
	if cfg.sizes != "" {
		a = append(a, "--sizes", cfg.sizes)
	}
	if peer != "" {
		a = append(a, "--peer", peer)
	}
	return a
}

// ncclEnv PINS NCCL to the fabric this test is about.
//
// Left to itself NCCL enumerates every interface it can see and picks by its own
// ranking. On a burn-in node that set includes the wireless interface, a CNI
// overlay, and docker0 — and NCCL choosing one of those produces a number that
// is real, reproducible, and about the wrong link entirely. So the device, its
// GID index and the socket interface are all named explicitly, from the SAME
// route-based discovery ib-write-bw uses, so the two tests are measuring the
// same physical path and their numbers can be compared.
//
// An operator's own env wins: these are appended to os.Environ(), which the
// operator has already populated from spec.runner.env.
func ncclEnv(ports []rdmaPort, peers *peerAllowlist, peerIP net.IP) []string {
	return append(pinEnv(ports, peers, peerIP), debugEnv()...)
}

// pinEnv is the fabric-pinning half of ncclEnv.
func pinEnv(ports []rdmaPort, peers *peerAllowlist, peerIP net.IP) []string {
	// MULTI-RAIL FIRST — see rdma.go's selectRailPorts for the full reasoning
	// (#489). A node with no multi-member local subnet gets (nil, "", nil)
	// back, not an error, and falls straight through to the single-device
	// path exactly as it always has; this changes nothing for a single-rail
	// node.
	if rails, why, err := selectRailPorts(ports); err == nil && len(rails) > 0 {
		logf("pinning NCCL to %d rails; %s", len(rails), why)
		return railEnv(rails)
	}

	port, why, err := selectPort(ports, peers, peerIP)
	if err != nil {
		logf("no RDMA port selected (%v); leaving NCCL to choose its own transport", err)
		return nil
	}
	logf("pinning NCCL to %s; %s", port, why)
	return railEnv([]rdmaPort{port})
}

// railEnv builds the NCCL environment for one or more HCAs. NCCL_IB_HCA is
// the ONLY one of these that takes a list — NCCL_SOCKET_IFNAME names a single
// interface for the bootstrap ring (which needs no multi-rail striping of its
// own; it is a small control connection, not the data path), and
// NCCL_IB_GID_INDEX is a single global value with no per-HCA syntax at all,
// which is exactly why selectRailPorts refuses to return a group whose GID
// indices disagree — by the time a group reaches here, every port in it
// either shares one GID index or none has one.
func railEnv(rails []rdmaPort) []string {
	hcas := make([]string, 0, len(rails))
	for _, p := range rails {
		// <device>:<port> is the form NCCL_IB_HCA takes; naming the port
		// matters on a dual-port HCA where only one side is cabled.
		hcas = append(hcas, fmt.Sprintf("%s:%d", p.Device, p.Port))
	}
	env := []string{
		"NCCL_IB_HCA=" + strings.Join(hcas, ","),
		// NCCL's own bootstrap ring is a TCP connection, and it must not go
		// over the wireless interface while the data goes over the fabric.
		"NCCL_SOCKET_IFNAME=" + rails[0].NetDev,
	}
	if rails[0].GIDIndex >= 0 {
		// On RoCE there is no safe default: the low GID indices are the
		// link-local IPv6 ones, and picking one produces a connection failure
		// that reads as a broken fabric.
		env = append(env, "NCCL_IB_GID_INDEX="+strconv.Itoa(rails[0].GIDIndex))
	}
	return env
}

func runHarness(args, env []string, timeout time.Duration) (string, error) {
	logf("running %s", strings.Join(args, " "))
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, args[0], args[1:]...)
	cmd.Env = append(os.Environ(), env...)
	var buf strings.Builder
	cmd.Stdout, cmd.Stderr = &buf, &buf
	err := cmd.Run()
	if ctx.Err() != nil {
		return buf.String(), fmt.Errorf("%s did not finish within %s", args[0], timeout)
	}
	return buf.String(), err
}

// waitForListener polls /proc/net/tcp for a LISTEN socket on port.
func waitForListener(port int, within time.Duration) error {
	deadline := time.Now().Add(within)
	for {
		if tcpListening(port) {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("no LISTEN socket on port %d after %s", port, within)
		}
		time.Sleep(100 * time.Millisecond)
	}
}

func tcpListening(port int) bool {
	want := fmt.Sprintf(":%04X", port)
	for _, path := range []string{"/proc/net/tcp", "/proc/net/tcp6"} {
		b, err := os.ReadFile(path)
		if err != nil {
			continue
		}
		for _, line := range strings.Split(string(b), "\n") {
			f := strings.Fields(line)
			if len(f) < 4 || f[3] != "0A" {
				continue
			}
			if strings.HasSuffix(f[1], want) {
				return true
			}
		}
	}
	return false
}

// echo copies the harness's output into the log, prefixed so that no line of it
// can be mistaken for a key=value metric by pkg/runner's parser. NCCL's own
// diagnostics travel this way too, which is the point: they are the first thing
// anyone wants when a collective is slow.
func echo(out string) {
	for _, line := range strings.Split(strings.TrimRight(out, "\n"), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		fmt.Printf("| %s\n", sanitize(line))
	}
}

// checkPorts refuses a configuration in which the readiness port and the
// bootstrap port are the same.
//
// TCP admits no way to prove a listener is up other than connecting to it, so a
// tcpSocket probe is a real connection. nccl_pair's bootstrap listener accepts
// exactly nranks-1 of them; a probe sharing that port therefore CONSUMES A
// RANK'S SLOT and strands a real one at a closed port. At Pair scope that breaks
// one link. At Group scope it stalls the entire collective, because every
// remaining rank blocks waiting for the one that never joined.
//
// Without this the failure is still loud — whichever listener binds second gets
// EADDRINUSE — but it arrives as an unexplained bind error from inside the CUDA
// harness rather than as the configuration mistake it is.
func checkPorts(cfg plan) error {
	if cfg.healthPort == cfg.bootstrapPort {
		return fmt.Errorf("BURNIN_HEALTH_PORT and BURNIN_BOOTSTRAP_PORT are both %d — the readiness "+
			"probe would be accepted as a rank and strand a real one, because the bootstrap "+
			"listener accepts exactly the number of peers it expects. Give the probe a port the "+
			"measurement does not use", cfg.healthPort)
	}
	return nil
}

// ─── Group scope ──────────────────────────────────────────────────────────────
//
// N ranks, one per node, bootstrapped by rank 0 serving the ncclUniqueId to the
// other N-1. It sits BESIDE the Pair path rather than through it, because two of
// the things Pair needs are things Group does not — and reusing the machinery
// would mean pretending otherwise.
//
// NO CONTROL CHANNEL, and that is not laziness. Pair has one for two reasons
// (rendezvous.go states them): the SERVER cannot resolve its peer's DNS name,
// because the operator does not create the client until the server is Ready, and
// perftest requires both ends to agree on parameters. Neither holds here. Every
// rank is told where rank 0 answers — including rank 0 — and every rank is handed
// the same BURNIN_NCCL_* environment from the run's PINNED plan, so the
// parameters agree by construction rather than by negotiation. A channel would be
// a second rendezvous to get wrong.
//
// WHAT IS LOST BY NOT HAVING ONE, said out loud: at Pair scope the server checks
// its peer's RLIMIT_MEMLOCK from the hello and aborts early with a message naming
// the peer. Here each rank can only check its own. A rank with an insufficient
// limit therefore errors on its own pod while the others block until the run's
// deadline — which the operator reports as a collective that did not complete,
// naming the ranks that did not report. That is a worse first line than Pair's,
// and it is honest; the alternative was inventing an N-way handshake to carry one
// integer.
//
// NOT VERIFIED ON HARDWARE. Every line below compiles and the argument
// construction is unit-tested, but no 3-rank collective has ever run through it —
// this fleet has two GPU nodes. See issue #118.

// groupRendezvous reads the Group contract. The fourth return says whether this
// is a Group execution at all, which is a different question from whether the
// contract parsed.
func groupRendezvous() (rank, nranks int, rootHost string, isGroup bool, err error) {
	rawRank := strings.TrimSpace(os.Getenv("BURNIN_RANK"))
	rawN := strings.TrimSpace(os.Getenv("BURNIN_NRANKS"))
	rootHost = strings.TrimSpace(os.Getenv("BURNIN_ROOT_HOST"))
	if rawRank == "" && rawN == "" {
		return 0, 0, "", false, nil
	}

	// Present but unusable is an ERROR and never a skip: the operator asked for a
	// collective, and a runner that cannot read the request has not measured
	// anything.
	isGroup = true
	rank, rErr := strconv.Atoi(rawRank)
	nranks, nErr := strconv.Atoi(rawN)
	switch {
	case rErr != nil || nErr != nil:
		err = fmt.Errorf("BURNIN_RANK=%q BURNIN_NRANKS=%q are not both integers — this is a Group-scope "+
			"run and the rendezvous cannot be read; the hardware is UNJUDGED", rawRank, rawN)
	case nranks < 2:
		err = fmt.Errorf("BURNIN_NRANKS=%d — an all-reduce needs at least two ranks", nranks)
	case rank < 0 || rank >= nranks:
		err = fmt.Errorf("BURNIN_RANK=%d is outside [0,%d) — the communicator has no room for it, and "+
			"NCCL would report that as a hang rather than as the argument error it is", rank, nranks)
	// Rank 0 is exempt: it SERVES the bootstrap handle, it does not fetch one,
	// and runGroupRank already tolerates an empty or unresolvable rootHost for
	// exactly this rank ("continuing, because rank 0 serves the bootstrap
	// handle rather than fetching it"). The Kubernetes operator always sends
	// rank 0 a self-referencing BURNIN_ROOT_HOST anyway, so this exemption
	// changes nothing there — it only stops refusing the bare-metal CLI's own
	// documented, intended usage, where --root is never supplied for the root
	// rank because the root does not need one (see #517).
	case rootHost == "" && rank != groupRootRankIndex:
		err = fmt.Errorf("BURNIN_ROOT_HOST is empty — rank %d has nowhere to fetch the bootstrap "+
			"handle from", rank)
	}
	return rank, nranks, rootHost, isGroup, err
}

// runGroupRank executes one rank of a collective.
//
// Both branches launch the same binary with the same parameters and differ only
// in whether they serve the bootstrap handle or fetch it — which is exactly the
// difference the operator's rendezvous already encodes, and the reason no
// launcher is needed at any rank count.
func runGroupRank(rank, nranks int, rootHost string, duration int) int {
	gpus := countGPUs()
	logf("NCCL %s; rank=%d/%d root=%s duration=%ds gpus=%d",
		ncclVersion, rank, nranks, rootHost, duration, gpus)

	if code, done := expectedAcceleratorCheck(gpus); done {
		return code
	}
	if gpus == 0 {
		// A node with no accelerator genuinely cannot take part, and that is a
		// property of the hardware rather than of the request. It is the one
		// honest skip on this path.
		return fin(exitSkip, "no NVIDIA accelerator is visible to this pod "+
			"(%s is absent or empty) — a collective needs one", nvidiaGPUDir)
	}

	// The memlock gate, before the rendezvous, for the reason it is before the
	// rendezvous at Pair scope: a rank that cannot register NCCL's buffers must
	// not hold N-1 other nodes in a collective it will fail out of a moment later.
	soft, raised, mlErr := memlock()
	if mlErr != nil {
		return fin(exitError, "%v", mlErr)
	}
	if raised {
		logf("raised the RLIMIT_MEMLOCK soft limit to the hard limit (%s)", humanLimit(soft))
	}
	// Never "KEY = value": a container's stdout and stderr merge into one
	// stream once Kubernetes has harvested the pod's log, and pkg/runner.Parse
	// scans that merged stream for key=value lines. This is prose, not a
	// metric — an "=" here would make it look like one on every dispatch
	// through the operator, silently, since bare-metal keeps stdout and
	// stderr separate and would never see it (#518).
	logf("RLIMIT_MEMLOCK is %s (this runner needs at least %s)", humanLimit(soft), humanLimit(requiredMemlockBytes))
	if !memlockSufficient(soft) {
		return fin(exitError, "%s", memlockAdvice(soft))
	}

	cfg := plan{
		memlock:       soft,
		healthPort:    envInt("BURNIN_HEALTH_PORT", defaultHealthPort),
		bootstrapPort: envInt("BURNIN_BOOTSTRAP_PORT", defaultBootstrapPort),
		warmup:        envInt("BURNIN_NCCL_WARMUP_ITERS", defaultWarmupIters),
		iters:         envInt("BURNIN_NCCL_ITERS", defaultTimedIters),
		sizes:         strings.TrimSpace(os.Getenv("BURNIN_NCCL_SIZES")),
	}
	sizes, sizesErr := harnessSizes(os.Getenv(sweepAxisEnv), cfg.sizes)
	if sizesErr != nil {
		return fin(exitError, "%v", sizesErr)
	}
	cfg.sizes = sizes

	if err := checkPorts(cfg); err != nil {
		return fin(exitError, "%v", err)
	}

	// A SAFE TARGET FOR A readinessProbe, and every rank binds one.
	//
	// The operator will not create the workers until the ROOT pod is Ready, and
	// without a probe "Ready" only means the container started — which is not the
	// same claim as "the bootstrap socket is bound". So a Group nccl test wants a
	// tcpSocket probe, and it must not point at the bootstrap port: TCP admits no
	// way to prove a listener is up other than connecting to it, serveUniqueId
	// accepts exactly nranks-1 connections, and a probe would therefore CONSUME A
	// RANK'S SLOT and strand a real worker at a closed port. That is the trap
	// documented in CLAUDE.md, and at Group scope it is worse than at Pair: the
	// stranded rank blocks the whole collective rather than one link.
	//
	// This listener re-accepts forever and reads nothing, so a probe against it
	// is free. Every rank binds it, not just the root, because the probe is part
	// of the shared pod spec and lands on all of them.
	//nolint:gosec // the peer pod reaches this over the pod network; there is no single interface to bind
	if ln, lerr := net.Listen("tcp", fmt.Sprintf(":%d", cfg.healthPort)); lerr != nil {
		// Not fatal: the collective does not need it, and a port already in use
		// is a configuration problem rather than a hardware one.
		logf("could not bind the readiness port %d (%v); a tcpSocket probe against it will fail, "+
			"and a probe against the bootstrap port would consume a rank's slot", cfg.healthPort, lerr)
	} else {
		defer func() { _ = ln.Close() }()
		logf("listening on :%d for readiness probes (NOT the bootstrap port %d)",
			cfg.healthPort, cfg.bootstrapPort)
		go func() {
			for {
				c, aerr := ln.Accept()
				if aerr != nil {
					return
				}
				_ = c.Close()
			}
		}()
	}

	// EVERY rank resolves the ROOT, including rank 0 resolving itself. That is
	// what makes one code path serve both: the address is the thing NCCL's
	// transport selection is pinned against, and at Group scope the root is the
	// only address every rank agrees on. Where the lookup or the routing finds
	// nothing, ncclEnv logs it and leaves NCCL to choose — RDMA discovery is
	// advisory here exactly as it is at Pair scope, because a collective over
	// sockets is a slow result rather than an inapplicable test.
	// RESOLUTION RETRIES, for the reason rendezvous.go already gives for the Pair
	// path: "DNS for the peer's name is populated by the endpoint controller and
	// can lag the pod by a moment, and a client that resolved once and gave up
	// would report a fabric fault about a name that was simply not published
	// yet." dialPeer retries for at least two minutes on exactly that argument.
	//
	// A single-shot lookup here was worse than at Pair scope, because the ROOT
	// races that lag from a standing start: startGroup creates the headless
	// Service and the root pod in the same reconcile, so the root can reach this
	// line before the EndpointSlice controller has observed its own IP.
	// The root is the one peer a Group rank is scheduled to reach; nothing
	// else is routed to. Empty for rank 0, which is told no root.
	peers, perr := newPeerAllowlist(rootHost)
	if perr != nil {
		return fin(exitError, "BURNIN_ROOT_HOST: %v", perr)
	}
	var rootIP net.IP
	if rootHost == "" {
		// Only rank 0 can reach this with an empty rootHost — groupRendezvous
		// already refuses it for every other rank (#517). There is nothing to
		// resolve, so this skips resolveHostWithin entirely rather than
		// spending the full resolveBudget retrying a lookup that was never
		// going to succeed: that retry loop cannot tell "empty, permanently"
		// from "a real name, not published yet" and burns its whole budget on
		// either, which left rank 0 with too little of its own deadline
		// remaining to run the collective at all.
		logf("BURNIN_ROOT_HOST is empty; continuing, because rank 0 serves the bootstrap handle " +
			"rather than fetching it and uses this only to pin an RDMA device")
	} else {
		var err error
		rootIP, err = resolveHostWithin(rootHost, resolveBudget)
		if err != nil {
			// AND IT IS NOT FATAL FOR RANK 0, which does not use this as an address.
			// Its only consumers are a log line and ncclEnv's RDMA pin, whose own
			// failure path is already advisory ("leaving NCCL to choose its own
			// transport"). Erroring the root here would lose an entire Group run —
			// the workers are never created — over a name that was published a moment
			// later, on hardware nothing had touched.
			if rank == groupRootRankIndex {
				logf("could not resolve BURNIN_ROOT_HOST=%q within %s (%v); continuing, because rank 0 "+
					"serves the bootstrap handle rather than fetching it and uses this only to pin an "+
					"RDMA device", rootHost, resolveBudget, err)
			} else {
				return fin(exitError, "could not resolve BURNIN_ROOT_HOST=%q within %s: %v — the "+
					"rendezvous Service or its per-pod DNS is missing, so rank %d cannot find rank %d",
					rootHost, resolveBudget, err, rank, groupRootRankIndex)
			}
		}
	}
	if rootIP != nil {
		logf("rank 0 answers at %s (%s)", rootIP, rootHost)
	}

	ports, derr := discoverPorts()
	if derr != nil && !errors.Is(derr, errNoRDMA) {
		logf("could not enumerate RDMA devices (%v); NCCL will choose its own transport", derr)
	}
	for _, p := range ports {
		logf("found %s", p)
	}

	peer := ""
	if rank != groupRootRankIndex {
		peer = rootIP.String()
	}
	args := groupHarnessArgs(rank, nranks, peer, cfg)
	env := ncclEnv(ports, peers, rootIP)
	fw := StartFabricWatch(FabricSysfsRoot(), fabricActivePorts(ports), FabricSystemEthtool())

	// The timeout matches the Pair path's. Every rank starts its own harness and
	// blocks inside ncclCommInitRank until the whole cohort has joined, so a
	// missing rank shows up here as this rank running out of time — which is why
	// the operator's own deadline message names the ranks that did not report.
	out, runErr := runHarness(args, env, 20*time.Minute)
	echo(out)

	if runErr != nil && !strings.Contains(out, "RESULT ") {
		if looksLikeMemlockExhaustion(out) {
			// Same reasoning as runClient's call site: cfg.memlock is this
			// rank's own soft limit, already confirmed sufficient by the
			// pre-flight gate above before runGroupRank could be reached.
			// See #478.
			return fin(exitError, "rank %d could not register its NCCL transport buffers. %s",
				rank, memlockRuledOut(cfg.memlock))
		}
		return fin(exitError, "rank %d of %d failed: %v — the collective did not complete",
			rank, nranks, runErr)
	}

	parsed, err := parseSweep(out)
	if err != nil {
		return fin(exitError, "reading the harness output: %v", err)
	}
	// Every rank reports its own node's rails; fabricErrorDelta combines by
	// Sum across the group, so rank 0 winning a shared key does not apply.
	if why := fabricVerdict(fw, parsed); why != "" {
		return fin(exitError, "rank %d of %d: %s", rank, nranks, why)
	}

	// A NON-ROOT RANK STILL JUDGES ITS OWN CORRECTNESS, and only the BANDWIDTH
	// reporting is rank 0's alone.
	//
	// An earlier version returned Pass here without looking at the sweep at all,
	// on the reasoning that rank 0 reports the measurement. That threw away the
	// one thing a worker establishes that nobody else can: nccl_pair verifies
	// that a SUM all-reduce left nranks in every element, and it verifies that on
	// ITS OWN buffers. A miscompare seen by rank 5 is data corruption on rank 5's
	// node, and rank 0's buffers being clean says nothing about it — so
	// discarding it certified a collective that demonstrably returned corrupt
	// data as a clean Pass, with every rank reporting Pass and the run settling
	// Passed. That is the exact class of false negative this project exists to
	// prevent, reached through a reporting convention.
	//
	// Exit 1 and not 3: a miscompare is a MEASUREMENT of this hardware, not a
	// failure to measure it.
	if parsed.WrongReported && parsed.Wrong > 0 {
		metric("wrong_count", strconv.FormatInt(parsed.Wrong, 10))
		return fin(exitFail, "rank %d of %d: the all-reduce returned %d incorrect element(s) on "+
			"THIS node across the sweep — the collective completed and the data is wrong",
			rank, nranks, parsed.Wrong)
	}

	// Bandwidth is reported by rank 0 alone. The operator merges a group's
	// metrics with rank 0 winning any shared key, and the parser is
	// last-occurrence-wins — so N ranks printing the same keys would record
	// whichever pod happened to be harvested last, which is a number nobody
	// chose. A rank that took part and measured nothing wrong says exactly that.
	if rank != groupRootRankIndex {
		return fin(exitPass, "rank %d of %d completed the collective with no miscompares; rank %d "+
			"reports the bandwidth", rank, nranks, groupRootRankIndex)
	}
	transportEvidence(out)
	return reportCollective(parsed, nranks, fmt.Sprintf("%d peer(s)", nranks-1), defaultCollective)
}

// groupRootRankIndex is rank 0: the rank that serves the bootstrap handle. It
// must agree with the operator's own groupRootRank, which is what decides which
// pod is created first and which DNS name the others are given.
const groupRootRankIndex = 0

// groupHarnessArgs builds the harness invocation for one rank. It is separate
// from harnessArgs — which hard-codes --nranks 2 — rather than a parameter on it,
// so that the Pair path's arguments cannot drift while this one changes.
func groupHarnessArgs(rank, nranks int, peer string, cfg plan) []string {
	a := []string{ncclPair,
		"--rank", strconv.Itoa(rank),
		"--nranks", strconv.Itoa(nranks),
		"--port", strconv.Itoa(cfg.bootstrapPort),
		"--warmup", strconv.Itoa(cfg.warmup),
		"--iters", strconv.Itoa(cfg.iters),
	}
	if cfg.sizes != "" {
		a = append(a, "--sizes", cfg.sizes)
	}
	if peer != "" {
		a = append(a, "--peer", peer)
	}
	return a
}

// resolveBudget bounds the wait for the rendezvous name to appear. It matches
// the floor the Pair path gives dialPeer for the same propagation lag.
const resolveBudget = 2 * time.Minute

// resolveHostWithin is resolveHost with the retry the Pair path already has.
func resolveHostWithin(host string, within time.Duration) (net.IP, error) {
	deadline := time.Now().Add(within)
	var lastErr error
	for attempt := 1; ; attempt++ {
		ip, err := resolveHost(host)
		if err == nil {
			return ip, nil
		}
		lastErr = err
		if time.Now().After(deadline) {
			return nil, lastErr
		}
		if attempt == 1 || attempt%10 == 0 {
			logf("waiting for %s to resolve (attempt %d): %v", host, attempt, err)
		}
		time.Sleep(time.Second)
	}
}

// resolveHost turns the operator's DNS name into the IPv4 address the harness
// needs. nccl_pair takes an address rather than a name because it parses it with
// inet_pton, which is the right call for it and the reason this lives here.
func resolveHost(host string) (net.IP, error) {
	if ip := net.ParseIP(host); ip != nil {
		if v4 := ip.To4(); v4 != nil {
			return v4, nil
		}
		return nil, fmt.Errorf("%s is not an IPv4 address", host)
	}
	addrs, err := net.LookupIP(host)
	if err != nil {
		return nil, err
	}
	for _, a := range addrs {
		if v4 := a.To4(); v4 != nil {
			return v4, nil
		}
	}
	return nil, fmt.Errorf("%s resolved to no IPv4 address", host)
}

// fabricActivePorts is every ACTIVE RDMA port on the node, for the fabric
// counter reader: NCCL stripes a communicator over the rails it is given, and
// a rail that flapped while another carried the traffic is still a node not
// to accept.
func fabricActivePorts(ports []rdmaPort) []FabricPort {
	var out []FabricPort
	for _, p := range ports {
		if p.State != "" && !strings.Contains(strings.ToUpper(p.State), "ACTIVE") {
			continue
		}
		out = append(out, FabricPort{Device: p.Device, Port: p.Port, Netdev: p.NetDev})
	}
	return out
}

// fabricVerdict emits this end's fabric counter delta (#948) and returns the
// reason the run is unjudged, if a counter went backwards or vanished. A
// miscompare outranks it: wrong data is a measurement of this hardware, and
// the caller's verdict reports it as Fail.
func fabricVerdict(fw *FabricWatch, s sweep) string {
	why := FabricReport(fw.Finish(), false, metric, logf)
	if s.WrongReported && s.Wrong > 0 {
		return ""
	}
	return why
}
