// Command burnin-gpudirect-rdma is the entrypoint of the runner image for the
// "gpudirect-rdma" TestKind: RDMA write bandwidth measured STRAIGHT INTO
// ACCELERATOR MEMORY across the link between TWO nodes.
//
// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.
//
// This file is original work licensed under Apache-2.0. It executes ib_write_bw
// and ib_send_lat from linux-rdma/perftest, built with CUDA and invoked with
// --use_cuda_bus_id (and --use_cuda_dmabuf where the GPU supports it), and
// gpudirect-probe, this runner's own driver-API probe. perftest is
// dual-licensed GPL-2.0-only OR BSD-2-Clause and is consumed HERE UNDER THE
// BSD-2-Clause OPTION ONLY. See README.md.
//
// # What this measures, and how it differs from ib-write-bw
//
// ib-write-bw registers a buffer in HOST memory: it measures the fabric. This
// runner registers a buffer in DEVICE memory, so the HCA DMAs to and from the
// accelerator without a bounce through host RAM. The difference between the two
// numbers is the thing worth knowing — it is the cost of the bounce, and on a
// node where GPUDirect is misconfigured rather than absent it is large.
//
// It measures EVERY GPU, each paired with a NUMA-local RDMA port (pairs.go),
// one pair after another, and reports the weakest pair.
//
// # This runner owns its own applicability decision
//
// Whether a GPU can be reached by GPUDirect RDMA, and over which path (dma-buf,
// preferred, or a peer-memory provider such as nvidia_peermem), is a fact about
// the node's GPU and drivers, and the only component that can look at those is
// the process running on the node. So the decision is made here, in
// applicability.go and probe.go, and NOT by a vendor branch in the reconciler.
//
// A GPU and an RDMA device with no working path between them is an ERROR (exit
// 3): the node can do GPUDirect RDMA and is not set up to. The test is a Skip
// only when the driver itself attests that no GPU can be a GPUDirect target, as
// on NVIDIA GB10 (DGX Spark), whose CPU and GPU share one memory pool over
// NVLink-C2C.
//
// Output contract (pkg/runner):
//
//	exit 0  GPUDIRECT_RDMA_PASS            device-to-device RDMA was measured
//	exit 1  GPUDIRECT_RDMA_FAIL: <reason>  it was measured and the link is unusable
//	exit 2  GPUDIRECT_RDMA_SKIP: <reason>  this node is not a GPUDirect candidate
//	exit 3  GPUDIRECT_RDMA_ERROR: <reason> the runner could not measure it
//
// Metrics, printed BEFORE the decision (see README.md for the full table):
//
//	bw_average=<Gb/s>   -> bandwidthGbps  (pkg/runner alias table), weakest pair
//	t_avg_usec=<usec>   -> latencyUs      (pkg/runner alias table), slowest pair
//
// bandwidthGbps is deliberately the SAME canonical name ib-write-bw reports.
// They are the same measurand on the same link, and minting a second name would
// split a link's history in two the day a fleet switched which test it gated on.
// The two are told apart by the TestKind, which the envelope carries.
package main

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"sort"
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
	defaultHealthPort   = 18520
	defaultPerftestPort = 18525
	defaultMessageBytes = 1 << 20
	defaultQPs          = 4

	defaultLatencyIterations = 5000
	defaultDurationSeconds   = 60
	latencyBudgetSeconds     = 20
	minBandwidthSeconds      = 10
)

// perftestRef is stamped by the image build (-ldflags -X).
var perftestRef = "unknown"

func main() { os.Exit(run()) }

func fin(code int, format string, args ...any) int {
	marker := map[int]string{
		exitPass: "GPUDIRECT_RDMA_PASS", exitFail: "GPUDIRECT_RDMA_FAIL",
		exitSkip: "GPUDIRECT_RDMA_SKIP", exitError: "GPUDIRECT_RDMA_ERROR",
	}[code]
	fmt.Printf("%s: %s\n", marker, sanitize(fmt.Sprintf(format, args...)))
	return code
}

func run() int {
	role := strings.TrimSpace(os.Getenv("BURNIN_ROLE"))
	peerHost := strings.TrimSpace(os.Getenv("BURNIN_PEER_HOST"))
	peerNode := strings.TrimSpace(os.Getenv("BURNIN_PEER_NODE"))
	duration := envInt("BURNIN_DURATION_SECONDS", defaultDurationSeconds)

	logf("perftest %s (CUDA, dma-buf); role=%s peer=%s (node %s) duration=%ds",
		perftestRef, role, peerHost, peerNode, duration)

	// GROUP SCOPE IS NOT A NODE-SCOPE RUN, and mistaking it for one is the worst
	// outcome this runner has. The operator sets BURNIN_RANK and BURNIN_NRANKS
	// for a Group execution and deliberately does NOT set BURNIN_ROLE, so the
	// empty-role branch below would read a collective as a single node and
	// declare a SKIP — "acceptance does not apply to this hardware" — for a test
	// that applies and was never run, letting the run settle Passed. This runner
	// cannot do Group scope, and saying so is an Error: the hardware is UNJUDGED.
	//
	// It is answered BEFORE any hardware inspection on purpose. "This runner does
	// not speak the Group rendezvous" is a fact about the IMAGE and is true
	// whatever is in the box, so letting a "no accelerator visible" skip answer
	// first would reply to a question nobody asked — and reply with the one
	// verdict that certifies. See issue #118.
	if os.Getenv("BURNIN_RANK") != "" || os.Getenv("BURNIN_NRANKS") != "" {
		return fin(exitError, "BURNIN_RANK/BURNIN_NRANKS are set, so this is a Group-scope run, and "+
			"this runner speaks only the Pair rendezvous (BURNIN_ROLE/BURNIN_PEER_HOST). It has NOT "+
			"measured this hardware and must not be read as having found the test inapplicable; "+
			"see issue #118")
	}

	if role == "" {
		return fin(exitSkip, "BURNIN_ROLE is not set, so this pod is not half of a Pair — "+
			"GPUDirect RDMA is a property of a LINK and cannot be measured from one node; "+
			"run this TestKind at scope: Pair")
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

	// ── THE APPLICABILITY GATE ────────────────────────────────────────────────
	// Checked BEFORE the rendezvous, on purpose. A node that cannot do this test
	// must not hold its peer's node hostage while it waits for a handshake it
	// will refuse anyway, and the operator settles a pair whose server skipped
	// or errored before the client existed (see internal/controller/pair.go).
	app := inspect()
	for _, e := range app.Evidence {
		logf("applicability: %s", e)
	}
	if !app.GPUPresent {
		return fin(exitSkip, "%s", noAcceleratorReason())
	}

	ports, err := discoverPorts()
	if errors.Is(err, errNoRDMA) {
		return fin(exitSkip, "this node has no RDMA device (%s is absent or empty) — "+
			"there is no fabric here to measure", sysInfiniband)
	}
	if err != nil {
		return fin(exitError, "enumerating RDMA devices: %v", err)
	}
	for _, p := range ports {
		logf("found %s", p)
	}

	// The single-device selector is gone: every GPU is measured. A setting that
	// is no longer read must not look honoured, so it is refused, not ignored.
	if v := strings.TrimSpace(os.Getenv("BURNIN_CUDA_DEVICE")); v != "" {
		return fin(exitError, "BURNIN_CUDA_DEVICE=%q is no longer read: this runner measures EVERY GPU, "+
			"each with a NUMA-local NIC (#656). Remove it from spec.runner.env", v)
	}

	// From here a GPU and an RDMA device are both present, so a missing peer
	// path is an Error unless the driver itself says the GPU cannot be a
	// GPUDirect target. See applicability.go.
	pr, probeOut, err := runProbe()
	echo("probe", probeOut)
	if err != nil {
		return fin(exitError, "asking the NVIDIA driver which GPUDirect RDMA paths each GPU supports: %v — "+
			"a GPU and an RDMA device are present, so this is unjudged, not inapplicable", err)
	}
	logf("applicability: CUDA driver API %d; %d GPU(s) visible to CUDA", pr.DriverVersion, len(pr.Devices))
	dec := decide(app, pr, pathEnvValue())
	for _, u := range dec.Unjudged {
		logf("applicability: %s cannot be a GPUDirect RDMA target by the driver's own account; not judged", u)
	}
	if dec.Exit != 0 {
		return fin(dec.Exit, "%s", dec.Reason)
	}
	loc := map[string]locality{}
	for _, t := range dec.Measure {
		loc[t.Dev.Bus] = gpuLocality(t.Dev.Bus)
		logf("applicability: %s will be measured over %s (NUMA node %d)", t.Dev, t.Path, loc[t.Dev.Bus].NUMA)
	}

	soft, raised, mlErr := memlock()
	if mlErr != nil {
		return fin(exitError, "%v", mlErr)
	}
	if raised {
		logf("raised the RLIMIT_MEMLOCK soft limit to the hard limit (%s)", humanBytes(soft))
	}
	logf("RLIMIT_MEMLOCK = %s; this runner will register at most %s of RDMA buffers",
		humanBytes(soft), humanBytes(budgetFor(soft)))

	cfg := plan{
		memlock:      soft,
		healthPort:   envInt("BURNIN_HEALTH_PORT", defaultHealthPort),
		perftestPort: envInt("BURNIN_PERFTEST_PORT", defaultPerftestPort),
		messageBytes: envInt("BURNIN_MESSAGE_BYTES", defaultMessageBytes),
		qps:          envInt("BURNIN_QPS", defaultQPs),
		latIters:     envInt("BURNIN_LATENCY_ITERATIONS", defaultLatencyIterations),
		duration:     duration,
		targets:      dec.Measure,
		locality:     loc,
		visible:      len(pr.Devices),
		unjudged:     len(dec.Unjudged),
	}
	cfg.bwSeconds = bandwidthSeconds(duration, 1)
	cfg.peerWait = time.Duration(duration+latencyBudgetSeconds) * time.Second
	if cfg.peerWait < 2*time.Minute {
		cfg.peerWait = 2 * time.Minute
	}

	if role == pairRoleServer {
		return runServer(ports, cfg)
	}
	return runClient(ports, peerHost, cfg)
}

// bandwidthSeconds splits the run's budget across rounds: each round gets a
// bandwidth window and the latency slice, and no window is shorter than
// minBandwidthSeconds. With many GPUs and a short budget that floor makes the
// run longer than requested, and the log says so.
func bandwidthSeconds(duration, rounds int) int {
	if rounds < 1 {
		rounds = 1
	}
	s := (duration - rounds*latencyBudgetSeconds) / rounds
	if s < minBandwidthSeconds {
		s = minBandwidthSeconds
	}
	return s
}

type plan struct {
	// memlock bounds how much this runner may register; see memlock.go.
	memlock      uint64
	healthPort   int
	perftestPort int
	messageBytes int
	qps          int
	latIters     int
	bwSeconds    int
	duration     int
	peerWait     time.Duration
	// targets are this end's measurable GPUs, each with its path; locality is
	// where each sits, for pairing. visible and unjudged are the probe's
	// device count and the devices the driver declared not to be targets.
	targets  []gpuTarget
	locality map[string]locality
	visible  int
	unjudged int
}

func (p plan) latPort() int { return p.perftestPort + 1 }

// pairUp chooses this end's GPU and port pairs once the peer is known (the
// route to it is one of the inputs). An error is the Fail case: RDMA hardware
// is present and no port can carry the test.
func pairUp(ports []rdmaPort, peers *peerAllowlist, peerIP net.IP, cfg plan) ([]gpuPair, error) {
	route, why, err := selectPort(ports, peers, peerIP)
	if err != nil {
		return nil, err
	}
	logf("route: %s; %s", route, why)
	pairs := pairGPUs(cfg.targets, cfg.locality,
		nicCandidates(ports, route, strings.HasPrefix(why, "selected by route")))
	if len(pairs) == 0 {
		return nil, fmt.Errorf("no ACTIVE RDMA port with a usable GID: %s", summarise(ports))
	}
	for i, p := range pairs {
		logf("pair %d: %s (%s); port %s", i, p, p.Why, p.Port)
	}
	return pairs, nil
}

// fabricPortsOfPairs is every distinct port the run exercises, for the fabric
// counter reader.
func fabricPortsOfPairs(pairs []gpuPair) []FabricPort {
	seen := map[string]bool{}
	var out []FabricPort
	for _, p := range pairs {
		k := p.Port.Device + "/" + strconv.Itoa(p.Port.Port)
		if seen[k] {
			continue
		}
		seen[k] = true
		out = append(out, FabricPort{Device: p.Port.Device, Port: p.Port.Port, Netdev: p.Port.NetDev})
	}
	return out
}

// ── server ───────────────────────────────────────────────────────────────────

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
		return fin(exitError, "%v — the link was never exercised", err)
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

	pairs, err := pairUp(ports, peers, peerIP, cfg)
	if err != nil {
		_ = ch.send(message{Kind: kindAbort, Reason: err.Error()})
		return fin(exitFail, "%v — the node has RDMA hardware but no usable link", err)
	}
	// This end's half of the link's error counters (#948).
	fw := StartFabricWatch(FabricSysfsRoot(), fabricPortsOfPairs(pairs), FabricSystemEthtool())

	// Every GPU on BOTH ends is measured: as many rounds as the larger side has
	// pairs. A peer that does not say (an older image) has one.
	peerPairs := ch.peerHello.Pairs
	if peerPairs < 1 {
		peerPairs = 1
	}
	rounds := max(len(pairs), peerPairs)
	cfg.bwSeconds = bandwidthSeconds(cfg.duration, rounds)
	logf("%d round(s): %d pair(s) here, %d on the %s endpoint; %ds of bandwidth per round",
		rounds, len(pairs), peerPairs, pairRoleClient, cfg.bwSeconds)

	budget := budgetFor(cfg.memlock)
	if peer := ch.peerHello.Memlock; peer > 0 && budgetFor(peer) < budget {
		logf("the %s endpoint reports RLIMIT_MEMLOCK = %s, smaller than this end's %s; planning for the smaller",
			pairRoleClient, humanBytes(peer), humanBytes(cfg.memlock))
		budget = budgetFor(peer)
	}
	fittedBytes, fittedQPs, notes, ok := fitToMemlock(cfg.messageBytes, cfg.qps, budget)
	if !ok {
		reason := fmt.Sprintf("RLIMIT_MEMLOCK is too small to register even a minimal RDMA test "+
			"(%s available to buffers, %s needed at the %d-byte floor) — %s",
			humanBytes(budget), humanBytes(pinnedBytes(minMessageBytes, 1)), minMessageBytes,
			memlockAdvice(cfg.memlock, pinnedBytes(minMessageBytes, 1)))
		_ = ch.send(message{Kind: kindAbort, Reason: reason})
		return fin(exitError, "%s", reason)
	}
	for _, n := range notes {
		logf("REDUCED TO FIT RLIMIT_MEMLOCK: %s", n)
	}
	cfg.messageBytes, cfg.qps = fittedBytes, fittedQPs
	logf("plan: %d-byte messages across %d queue pairs = %s registered (budget %s)",
		cfg.messageBytes, cfg.qps, humanBytes(pinnedBytes(cfg.messageBytes, cfg.qps)), humanBytes(budget))

	for r := 0; r < rounds; r++ {
		pair := pairs[r%len(pairs)]
		logf("round %d of %d: %s", r+1, rounds, pair)
		for _, ph := range []struct {
			name string
			msg  message
			args func() []string
		}{
			{phaseBandwidth, message{Kind: kindPhase, Phase: phaseBandwidth, Pair: r, Port: cfg.perftestPort,
				Bytes: cfg.messageBytes, QPs: cfg.qps, Seconds: cfg.bwSeconds},
				func() []string { return bwArgs(pair, cfg, "") }},
			{phaseLatency, message{Kind: kindPhase, Phase: phaseLatency, Pair: r, Port: cfg.latPort(), Iters: cfg.latIters},
				func() []string { return latArgs(pair, cfg, "") }},
		} {
			label := fmt.Sprintf("%s r%d", ph.name, r)
			out, waitErr, startErr := startAndAnnounce(label, ph.args(), ph.msg.Port, ch, ph.msg)
			if startErr != nil {
				_ = ch.send(message{Kind: kindAbort, Reason: startErr.Error()})
				return fin(exitError, "%s phase, round %d (%s): %v", ph.name, r, pair, startErr)
			}
			echo(label, out)
			if waitErr != nil {
				logf("%s phase, round %d: the %s-side process exited with %v", ph.name, r, pairRoleServer, waitErr)
			}
			if m, err := ch.recv(60 * time.Second); err == nil && m.Kind == kindAbort {
				return fin(exitError, "the %s endpoint aborted the %s phase of round %d (%s): %s",
					pairRoleClient, ph.name, r, pair, m.Reason)
			}
		}
	}

	_ = ch.send(message{Kind: kindEnd})
	// The server's counters ride under serverFabricErrorDelta, which the Pair
	// merge keeps beside the client's own. A reset port is no delta at all.
	if why := FabricReport(fw.Finish(), true, metric, logf); why != "" {
		return fin(exitError, "%s (the %s end, over %s)", why, pairRoleServer, describePorts(pairs))
	}
	// NOT a pass on its own: the operator treats a server that exited cleanly
	// with no client report as an Error, because no traffic crossed the link.
	return fin(exitPass, "the %s endpoint served %d round(s) from device memory over %s to %s; "+
		"the %s endpoint's measurement is the pair's verdict",
		pairRoleServer, rounds, describePorts(pairs), peerIP, pairRoleClient)
}

func describePorts(pairs []gpuPair) string {
	var b []string
	for _, p := range fabricPortsOfPairs(pairs) {
		b = append(b, p.Device+"/"+strconv.Itoa(p.Port))
	}
	return strings.Join(b, ", ")
}

func startAndAnnounce(name string, args []string, listenPort int, ch *channel, announce message) (string, error, error) {
	logf("%s phase: starting %s", name, strings.Join(args, " "))
	cmd := exec.Command(args[0], args[1:]...)
	var buf strings.Builder
	cmd.Stdout, cmd.Stderr = &buf, &buf
	if err := cmd.Start(); err != nil {
		return "", nil, fmt.Errorf("starting %s: %w", args[0], err)
	}
	if err := waitForListener(listenPort, 60*time.Second); err != nil {
		_ = cmd.Process.Kill()
		_, _ = cmd.Process.Wait()
		return buf.String(), nil, fmt.Errorf("%s did not begin listening on %d: %w (output: %s)",
			args[0], listenPort, err, oneLine(buf.String()))
	}
	logf("%s phase: listening on %d, releasing the %s endpoint", name, listenPort, pairRoleClient)
	if err := ch.send(announce); err != nil {
		_ = cmd.Process.Kill()
		_, _ = cmd.Process.Wait()
		return buf.String(), nil, fmt.Errorf("announcing the %s phase to the %s endpoint: %w", name, pairRoleClient, err)
	}
	// Wait BEFORE reading the buffer: it is filled by exec's copier goroutine.
	waitErr := cmd.Wait()
	return buf.String(), waitErr, nil
}

// waitForListener polls /proc/net/tcp for a LISTEN socket on port. The window is
// longer than ib-write-bw's because a CUDA-enabled perftest initialises a CUDA
// context before it binds, and a cold context on a busy accelerator is not fast.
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

// ── client ───────────────────────────────────────────────────────────────────

func runClient(ports []rdmaPort, peerHost string, cfg plan) int {
	peers, err := newPeerAllowlist(peerHost)
	if err != nil {
		return fin(exitError, "BURNIN_PEER_HOST: %v", err)
	}
	ch, err := dialPeer(peers, peerHost, cfg.healthPort,
		message{Memlock: cfg.memlock, Pairs: len(cfg.targets)}, cfg.peerWait, logf)
	if err != nil {
		return fin(exitError, "%v — the link was never exercised", err)
	}
	defer func() { _ = ch.Close() }()

	peerIP := ch.peerIP()
	pairs, err := pairUp(ports, peers, peerIP, cfg)
	if err != nil {
		_ = ch.send(message{Kind: kindAbort, Reason: err.Error()})
		return fin(exitFail, "%v — the node has RDMA hardware but no usable link", err)
	}
	dest := peerIP.String()
	fw := StartFabricWatch(FabricSysfsRoot(), fabricPortsOfPairs(pairs), FabricSystemEthtool())

	// One result per round, keyed by the round the server announced.
	type roundResult struct {
		pair    gpuPair
		bw      bwResult
		haveBW  bool
		lat     latResult
		haveLat bool
	}
	results := map[int]*roundResult{}
	at := func(r int) *roundResult {
		if results[r] == nil {
			results[r] = &roundResult{pair: pairs[r%len(pairs)]}
		}
		return results[r]
	}

phases:
	for {
		m, err := ch.recv(cfg.peerWait)
		if err != nil {
			return fin(exitError, "control channel to the %s endpoint failed: %v", pairRoleServer, err)
		}
		switch m.Kind {
		case kindEnd:
			break phases
		case kindAbort:
			return fin(exitError, "the %s endpoint aborted: %s", pairRoleServer, m.Reason)
		case kindPhase:
		default:
			continue
		}
		if m.Pair < 0 {
			_ = ch.send(message{Kind: kindAbort, Reason: fmt.Sprintf("round %d is not a round", m.Pair)})
			return fin(exitError, "the %s endpoint announced round %d", pairRoleServer, m.Pair)
		}
		rr := at(m.Pair)
		pair := rr.pair
		label := fmt.Sprintf("%s r%d", m.Phase, m.Pair)

		switch m.Phase {
		case phaseBandwidth:
			c := cfg
			c.perftestPort, c.messageBytes, c.qps, c.bwSeconds = m.Port, m.Bytes, m.QPs, m.Seconds
			out, err := runPerftest(bwArgs(pair, c, dest), time.Duration(m.Seconds+180)*time.Second)
			echo(label, out)
			if err != nil && !strings.Contains(out, "BW average[") {
				_ = ch.send(message{Kind: kindAbort, Reason: err.Error()})
				if looksLikeMemlockExhaustion(out) {
					return fin(exitError, "ib_write_bw --use_cuda could not allocate its RDMA resources against %s (round %d, %s): %s. %s",
						dest, m.Pair, pair, oneLine(out),
						memlockAdvice(cfg.memlock, pinnedBytes(c.messageBytes, c.qps)))
				}
				return fin(exitError, "ib_write_bw --use_cuda failed against %s (round %d, %s): %v (output: %s)",
					dest, m.Pair, pair, err, oneLine(out))
			}
			bw, err := parseBandwidth(out)
			if err != nil {
				_ = ch.send(message{Kind: kindAbort, Reason: err.Error()})
				return fin(exitError, "reading ib_write_bw output (round %d, %s): %v", m.Pair, pair, err)
			}
			rr.bw, rr.haveBW = bw, true
			_ = ch.send(message{Kind: kindDone, Phase: phaseBandwidth, Pair: m.Pair})

		case phaseLatency:
			c := cfg
			c.perftestPort, c.latIters = m.Port-1, m.Iters
			out, err := runPerftest(latArgs(pair, c, dest), 5*time.Minute)
			echo(label, out)
			if err != nil && !strings.Contains(out, "t_avg[usec]") {
				logf("ib_send_lat --use_cuda did not complete in round %d (%v); latencyUs will not be reported", m.Pair, err)
				_ = ch.send(message{Kind: kindDone, Phase: phaseLatency, Pair: m.Pair})
				continue
			}
			lat, err := parseLatency(out)
			if err != nil {
				logf("reading ib_send_lat output in round %d: %v; latencyUs will not be reported", m.Pair, err)
			} else {
				rr.lat, rr.haveLat = lat, true
			}
			_ = ch.send(message{Kind: kindDone, Phase: phaseLatency, Pair: m.Pair})
		}
	}

	// The port's error counters over every phase (#948). Rose: the profile's
	// fabricErrorDelta gate decides. Went backwards or vanished: no delta
	// exists, so the link is unjudged.
	if why := FabricReport(fw.Finish(), false, metric, logf); why != "" {
		return fin(exitError, "%s (over %s to %s)", why, describePorts(pairs), dest)
	}

	// Every pair on THIS end must have been measured. A server that ran fewer
	// rounds than this end has GPUs (an older image, which iterates nothing)
	// leaves GPUs unmeasured, and a pass over the rest would certify them.
	rounds := make([]int, 0, len(results))
	for r := range results {
		rounds = append(rounds, r)
	}
	sort.Ints(rounds)
	measured := map[int]bool{}
	for _, r := range rounds {
		if !results[r].haveBW {
			return fin(exitError, "round %d (%s) was announced but no bandwidth was measured", r, results[r].pair)
		}
		measured[r%len(pairs)] = true
	}
	if len(measured) < len(pairs) {
		var missing []string
		for i, p := range pairs {
			if !measured[i] {
				missing = append(missing, p.GPU.Dev.Bus)
			}
		}
		return fin(exitError, "the %s endpoint ran %d round(s) and this end has %d GPU(s) to measure; "+
			"%s were never measured — is the %s an older image that measures one GPU?",
			pairRoleServer, len(rounds), len(pairs), strings.Join(missing, ", "), pairRoleServer)
	}

	// ── metrics, before the decision ──────────────────────────────────────────
	// The weakest pair is the link's figure: bandwidthGbps is a floor and
	// latencyUs a ceiling, and an average over GPUs would let one bad path hide
	// behind seven good ones.
	worst := results[rounds[0]]
	allLat := true
	var maxLat float64
	var perPair []string
	paths := map[string]bool{}
	for _, r := range rounds {
		rr := results[r]
		if rr.bw.AverageGbps < worst.bw.AverageGbps {
			worst = rr
		}
		if rr.haveLat {
			maxLat = max(maxLat, rr.lat.AvgUs)
		} else {
			allLat = false
		}
		paths[rr.pair.GPU.Path] = true
		perPair = append(perPair, fmt.Sprintf("%s@%s/%d=%.2f", rr.pair.GPU.Dev.Bus, rr.pair.Port.Device,
			rr.pair.Port.Port, rr.bw.AverageGbps))
	}
	metric("bw_average", strconv.FormatFloat(worst.bw.AverageGbps, 'f', 2, 64))
	// bw_peak is not emitted: duration mode does not measure a peak and perftest
	// prints 0.00 there. Never emit a 0 you did not measure.
	if allLat {
		metric("t_avg_usec", strconv.FormatFloat(maxLat, 'f', 2, 64))
	} else {
		logf("latency was not measured in every round, so latencyUs is not reported: a ceiling over some GPUs is not one over all")
	}
	metric("device_count", strconv.Itoa(len(pairs)))
	metric("devices_visible", strconv.Itoa(cfg.visible))
	metric("devices_unjudged", strconv.Itoa(cfg.unjudged))
	metric("gpudirect_path", joinPaths(paths))
	metric("gpu_nic_bandwidths", strings.Join(perPair, ","))

	for _, r := range rounds {
		rr := results[r]
		logf("round %d: %d bytes x %d iterations device-to-device, %s, %.2f Gb/s",
			r, rr.bw.Bytes, rr.bw.Iterations, rr.pair, rr.bw.AverageGbps)
	}

	if worst.bw.AverageGbps <= 0 {
		return fin(exitFail, "a GPU and NIC pair completed the test carrying no traffic (bandwidthGbps=%.2f): %s to %s",
			worst.bw.AverageGbps, worst.pair, dest)
	}
	return fin(exitPass, "measured %d GPU and NIC pair(s) into device memory to %s; the weakest, %s, averaged %.2f Gb/s "+
		"with %d QPs at %d-byte messages; acceptance is the profile's thresholds to decide",
		len(pairs), dest, worst.pair, worst.bw.AverageGbps, cfg.qps, worst.bw.Bytes)
}

func joinPaths(paths map[string]bool) string {
	var out []string
	for _, p := range []string{pathDMABuf, pathPeermem} {
		if paths[p] {
			out = append(out, p)
		}
	}
	return strings.Join(out, "+")
}

// ── perftest invocation ──────────────────────────────────────────────────────

// cudaArgs is what makes this runner different from ib-write-bw: it tells
// perftest to register its buffer in DEVICE memory, on one GPU named by its PCI
// address, over one path.
//
// The GPU is named by bus ID (--use_cuda_bus_id), not by ordinal. perftest's
// --use_cuda=<n> is CUDA's 0-based ordinal, in CUDA's FASTEST_FIRST order
// unless CUDA_DEVICE_ORDER says otherwise, so an ordinal is the wrong GPU on a
// mixed node and a different one under a different environment. (This runner
// used to pass ordinal+1, which measured the second GPU on a multi-GPU node and
// asked for a GPU that did not exist on a one-GPU node.)
//
// --use_cuda_dmabuf must FOLLOW the device flag: perftest refuses it when no
// CUDA device has been named yet.
func cudaArgs(t gpuTarget) []string {
	a := []string{"--use_cuda_bus_id=" + t.Dev.Bus}
	if t.Path == pathDMABuf {
		a = append(a, "--use_cuda_dmabuf")
	}
	return a
}

func bwArgs(pr gpuPair, cfg plan, dest string) []string {
	p := pr.Port
	a := []string{"ib_write_bw",
		"-d", p.Device,
		"-i", strconv.Itoa(p.Port),
		"-p", strconv.Itoa(cfg.perftestPort),
		// --report_gbits is not optional: without it perftest prints MB/sec into
		// the same column and the value lands in bandwidthGbps eight times too
		// small. perftest.go asserts the header for the same reason.
		"--report_gbits",
		"-D", strconv.Itoa(cfg.bwSeconds),
		"-s", strconv.Itoa(cfg.messageBytes),
		"-q", strconv.Itoa(cfg.qps),
		"-F",
	}
	a = append(a, cudaArgs(pr.GPU)...)
	if p.GIDIndex >= 0 {
		a = append(a, "-x", strconv.Itoa(p.GIDIndex))
	}
	if dest != "" {
		a = append(a, dest)
	}
	return a
}

// latArgs runs ib_send_lat, not ib_write_lat. perftest's write-latency test
// detects each arrival by the CPU polling the last byte of the receive buffer,
// which in device memory the CPU cannot see; the v4.5 series refuses
// --use_cuda with ib_write_lat outright ("Perftest supports CUDA latency tests
// with read/send verbs only"). Send latency is the same half-round-trip
// ping-pong, completed through the CQ, with the payload landing in device
// memory.
func latArgs(pr gpuPair, cfg plan, dest string) []string {
	p := pr.Port
	a := []string{"ib_send_lat",
		"-d", p.Device,
		"-i", strconv.Itoa(p.Port),
		"-p", strconv.Itoa(cfg.latPort()),
		"-n", strconv.Itoa(cfg.latIters),
		"-s", "2",
		"-F",
	}
	a = append(a, cudaArgs(pr.GPU)...)
	if p.GIDIndex >= 0 {
		a = append(a, "-x", strconv.Itoa(p.GIDIndex))
	}
	if dest != "" {
		a = append(a, dest)
	}
	return a
}

func runPerftest(args []string, timeout time.Duration) (string, error) {
	logf("running %s", strings.Join(args, " "))
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, args[0], args[1:]...)
	var buf strings.Builder
	cmd.Stdout, cmd.Stderr = &buf, &buf
	err := cmd.Run()
	if ctx.Err() != nil {
		return buf.String(), fmt.Errorf("%s did not finish within %s", args[0], timeout)
	}
	return buf.String(), err
}

// echo copies perftest's own output into the log, prefixed so that no line of it
// can be mistaken for a key=value metric by pkg/runner's parser.
func echo(phase, out string) {
	for _, line := range strings.Split(strings.TrimRight(out, "\n"), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		fmt.Printf("| %s | %s\n", sanitize(phase), sanitize(line))
	}
}

func oneLine(s string) string {
	s = strings.Join(strings.Fields(s), " ")
	if len(s) > 400 {
		return s[:400] + "…"
	}
	return s
}
