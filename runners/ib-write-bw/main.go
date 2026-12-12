// Command burnin-ib-write-bw is the entrypoint of the runner image for the
// "ib-write-bw" TestKind: it measures RDMA write bandwidth and latency across
// the link between TWO nodes.
//
// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.
//
// This file is original work licensed under Apache-2.0. It executes ib_write_bw
// and ib_write_lat from linux-rdma/perftest, which is dual-licensed
// GPL-2.0-only OR BSD-2-Clause and is built into this image and consumed HERE
// UNDER THE BSD-2-Clause OPTION ONLY. See README.md for the full text this
// project relies on and for what that choice obliges.
//
// # Scope
//
// This is a Pair-scope runner and only a Pair-scope runner. A point-to-point
// bandwidth figure is a property of a LINK, and there is no such thing as the
// RDMA write bandwidth of a single node: run at Node scope it exits 2, because
// "there is no second endpoint" is a statement about the test's applicability,
// not a hardware failure.
//
// Output contract (pkg/runner):
//
//	exit 0  IB_WRITE_BW_PASS            the link was measured; thresholds decide acceptance
//	exit 1  IB_WRITE_BW_FAIL: <reason>  the link was measured and is not usable
//	exit 2  IB_WRITE_BW_SKIP: <reason>  the test does not apply to this node
//	exit 3  IB_WRITE_BW_ERROR: <reason> the runner could not measure the link
//
// Metrics are key=value lines on stdout and are ALWAYS printed BEFORE the
// pass/fail decision, so a verdict is never reported without the numbers it was
// reached from.
//
//	bw_average=<Gb/s>   -> bandwidthGbps  (pkg/runner alias table)
//	latency_us=<usec>   -> latencyUs      (generic snake_case normalisation)
//
// # Why the runner itself almost never returns 1
//
// The acceptance number belongs in the BurnInTest's thresholds, not in this
// binary: a 200G fabric and a 100G fabric are both healthy, and a runner that
// hard-coded a floor would condemn one of them. So a completed measurement exits
// 0 and lets pkg/verdict decide. Exit 1 is reserved for the two states that are
// hardware facts on their own terms — no ACTIVE port on any RDMA device, and a
// link that completed the test while carrying no traffic at all.
package main

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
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

// Defaults, all overridable by environment so a fabric with different framing
// can be measured without a new image.
const (
	// defaultHealthPort is the runner's own control/readiness listener. It is
	// NOT perftest's port; see rendezvous.go for why probing perftest's port
	// would break the test.
	defaultHealthPort = 18510
	// defaultPerftestPort is perftest's out-of-band port for the bandwidth
	// phase; the latency phase uses the next one up.
	defaultPerftestPort = 18515
	// defaultMessageBytes is 1 MiB: large enough that the measurement is a
	// bandwidth figure rather than a message-rate one.
	defaultMessageBytes = 1 << 20
	// defaultQPs is 4. One queue pair does not always saturate a modern HCA;
	// four does, and on the DGX Spark pair this was developed against 4 and 8
	// QPs produce the same number, which is how the plateau was confirmed to be
	// a real ceiling rather than a queue-depth artefact.
	defaultQPs = 4
	// defaultLatencyIterations is the ib_write_lat iteration count. Latency is
	// measured in iteration mode, not duration mode, so the figure is over a
	// fixed sample rather than over however many fitted in the clock.
	defaultLatencyIterations = 5000
	defaultDurationSeconds   = 60
	// latencyBudgetSeconds is carved out of the run's duration for the latency
	// phase and the two rendezvous handshakes, so the whole runner finishes
	// inside the pod's activeDeadlineSeconds instead of being killed at the end
	// and reported as an Error.
	latencyBudgetSeconds = 20
	minBandwidthSeconds  = 10
)

// perftestRef is stamped by the image build (-ldflags -X) with the perftest
// release the image was built from. A fabric number is only comparable across a
// fleet if the tool that produced it is the same, so the version is logged with
// every run rather than left to the image tag.
var perftestRef = "unknown"

func main() { os.Exit(run()) }

func fin(code int, format string, args ...any) int {
	marker := map[int]string{
		exitPass: "IB_WRITE_BW_PASS", exitFail: "IB_WRITE_BW_FAIL",
		exitSkip: "IB_WRITE_BW_SKIP", exitError: "IB_WRITE_BW_ERROR",
	}[code]
	fmt.Printf("%s: %s\n", marker, sanitize(fmt.Sprintf(format, args...)))
	return code
}

func run() int {
	role := strings.TrimSpace(os.Getenv("BURNIN_ROLE"))
	peerHost := strings.TrimSpace(os.Getenv("BURNIN_PEER_HOST"))
	peerNode := strings.TrimSpace(os.Getenv("BURNIN_PEER_NODE"))
	duration := envInt("BURNIN_DURATION_SECONDS", defaultDurationSeconds)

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

	// Node scope: BURNIN_ROLE is only injected for a Pair. A link test with one
	// endpoint is not a failing test, it is an inapplicable one.
	if role == "" {
		return fin(exitSkip, "BURNIN_ROLE is not set, so this pod is not half of a Pair — "+
			"RDMA write bandwidth is a property of a LINK and cannot be measured from one node; "+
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

	ports, err := discoverPorts()
	if errors.Is(err, errNoRDMA) {
		return fin(exitSkip, "this node has no RDMA device (%s is absent or empty) — "+
			"there is no fabric here to measure", sysInfiniband)
	}
	if err != nil {
		return fin(exitError, "enumerating RDMA devices: %v", err)
	}
	logf("perftest %s; role=%s peer=%s (node %s) duration=%ds", perftestRef, role, peerHost, peerNode, duration)
	for _, p := range ports {
		logf("found %s", p)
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

	measurand, mErr := measurandFrom(os.Getenv("BURNIN_VARIANT_MEASURAND"))
	if mErr != nil {
		// Exit 3, not a verdict. An unrecognised measurand means this pod was
		// asked for a measurement it does not know how to take, and reporting
		// anything about the link on that basis would be inventing evidence.
		// Fail-closed on an unknown axis value is the same rule as fail-closed
		// on an unknown phase: a runner may only declare what it established.
		return fin(exitError, "%v", mErr)
	}
	logf("measurand=%s (from BURNIN_VARIANT_MEASURAND; unset means both)", measurand)

	sweep, sErr := sweepFromEnv()
	if sErr != nil {
		// Exit 3 for the same reason as an unknown measurand: the cell is
		// labelled with sizes this execution cannot measure under that label.
		return fin(exitError, "%v", sErr)
	}
	if len(sweep) > 0 {
		logf("message-size sweep %v bytes (from %s)", sweep, sweepAxisEnv)
	}

	cfg := plan{
		memlock:      soft,
		measurand:    measurand,
		healthPort:   envInt("BURNIN_HEALTH_PORT", defaultHealthPort),
		perftestPort: envInt("BURNIN_PERFTEST_PORT", defaultPerftestPort),
		messageBytes: envInt("BURNIN_MESSAGE_BYTES", defaultMessageBytes),
		qps:          envInt("BURNIN_QPS", defaultQPs),
		latIters:     envInt("BURNIN_LATENCY_ITERATIONS", defaultLatencyIterations),
		sweep:        sweep,
	}
	if len(sweep) > 0 {
		// The memlock plan is sized for the LARGEST point; see fitSweep.
		cfg.messageBytes = int(sweep[len(sweep)-1])
	}
	// The bandwidth window is the run's duration less the slice carved out for
	// latency — unless latency is not being measured at all, in which case there
	// is nothing to carve out and the whole window is bandwidth. A latency-only
	// execution does not use bwSeconds.
	cfg.bwSeconds = duration
	if measurand.measuresLatency() {
		cfg.bwSeconds = duration - latencyBudgetSeconds
	}
	if cfg.bwSeconds < minBandwidthSeconds {
		cfg.bwSeconds = minBandwidthSeconds
	}
	// The whole rendezvous must fit inside the pod's own deadline, so the wait
	// for a peer is bounded by the run's duration rather than by a constant.
	cfg.peerWait = time.Duration(duration+latencyBudgetSeconds) * time.Second
	if cfg.peerWait < 2*time.Minute {
		cfg.peerWait = 2 * time.Minute
	}

	if role == pairRoleServer {
		return runServer(ports, cfg)
	}
	return runClient(ports, peerHost, cfg)
}

// plan is everything both ends must agree on. The server owns it and sends it
// over the control channel; the client never invents a value, which is what
// makes a parameter mismatch — perftest's most confusing failure mode —
// unreachable.
// measurand is which property of the link this execution measures.
//
// It comes from the `measurand` variant axis, which the operator injects as
// BURNIN_VARIANT_MEASURAND. Expressing latency as a VARIANT of this kind rather
// than as a new TestKind keeps one image, one rendezvous and one alias table:
// bandwidth and latency are two properties of the same link measured by two
// binaries that already ship in this image, not two different tests.
type measurand string

const (
	// measurandBoth is the historical behaviour and what an execution with no
	// variant axis gets: measure bandwidth, then latency, and report both.
	measurandBoth measurand = "both"
	// measurandBandwidth skips the latency phase.
	measurandBandwidth measurand = "bandwidth"
	// measurandLatency skips the bandwidth phase.
	//
	// Latency is the property that matters for small-message collectives: the
	// all-reduce at the end of every training step is latency-bound long before
	// it is bandwidth-bound. Asking for it on its own means it can carry its own
	// thresholds, instead of being a number that happens to come along with a
	// bandwidth test.
	measurandLatency measurand = "latency"
)

func (m measurand) measuresBandwidth() bool {
	return m == measurandBoth || m == measurandBandwidth
}

func (m measurand) measuresLatency() bool {
	return m == measurandBoth || m == measurandLatency
}

// measurandFrom reads the axis value, and REFUSES one it does not recognise.
//
// Defaulting an unknown value to "both" would silently give an author the
// measurement they did not ask for, with thresholds written for the one they
// did — so a latency gate would be applied to a bandwidth run, fail every link
// forever, and read as a fabric verdict. Empty is the only value that means
// "both", because empty is what an execution with no variants has.
func measurandFrom(v string) (measurand, error) {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "":
		return measurandBoth, nil
	case string(measurandBoth):
		return measurandBoth, nil
	case string(measurandBandwidth):
		return measurandBandwidth, nil
	case string(measurandLatency):
		return measurandLatency, nil
	default:
		return "", fmt.Errorf(
			"BURNIN_VARIANT_MEASURAND=%q is not a measurand this runner knows "+
				"(bandwidth, latency, or both) — refusing rather than guessing, because "+
				"measuring the wrong property would be gated by thresholds written for "+
				"the other one", v)
	}
}

type plan struct {
	// measurand is which property of the link this execution measures. The
	// SERVER owns it and sends the phase list, so both ends run the same phases
	// without the client having to be told the axis separately.
	measurand measurand

	// memlock is this process's RLIMIT_MEMLOCK soft limit, in bytes. It bounds
	// how much the test may register, and it is the single most common reason a
	// fabric test that passes on the host fails in a pod.
	memlock      uint64
	healthPort   int
	perftestPort int
	messageBytes int
	qps          int
	latIters     int
	bwSeconds    int
	peerWait     time.Duration
	// latBytes is ib_write_lat's message size; zero means the historical 2.
	latBytes int
	// sweep is the messageBytes axis, ascending, or nil for the historical
	// single-size run. When set, every size gets its own bandwidth and latency
	// phase and its own per-size metrics.
	sweep []int64
}

// sweepFromEnv reads the messageBytes axis, refusing it alongside
// BURNIN_MESSAGE_BYTES: two sources for the message size is a cell whose label
// and measurement could disagree, and the label is what a report groups by.
func sweepFromEnv() ([]int64, error) {
	sweep, err := parseSweepSizes(os.Getenv(sweepAxisEnv))
	if err != nil {
		return nil, err
	}
	if len(sweep) > 0 && strings.TrimSpace(os.Getenv("BURNIN_MESSAGE_BYTES")) != "" {
		return nil, fmt.Errorf("both %s and BURNIN_MESSAGE_BYTES are set; the sweep axis decides the message "+
			"sizes, so drop BURNIN_MESSAGE_BYTES from this cell", sweepAxisEnv)
	}
	return sweep, nil
}

// minSweepPointSeconds is the shortest bandwidth window a sweep point gets.
const minSweepPointSeconds = 5

// sweepPointSeconds divides the bandwidth window across the sweep's points.
func sweepPointSeconds(bwSeconds, points int) int {
	if points <= 0 {
		return bwSeconds
	}
	s := bwSeconds / points
	if s < minSweepPointSeconds {
		s = minSweepPointSeconds
	}
	return s
}

// fitSweep is fitToMemlock for a sweep, with one difference that matters:
// it may give up QUEUE PAIRS but never MESSAGE SIZE. A single-size run that
// shrinks its message to fit still measures the link; a sweep point that
// shrinks is labelled 8 MiB and measured at 1 MiB, and the per-size metric
// would carry a number for a size nobody ran. So the largest point must fit at
// some queue-pair count, and every point then runs at that count.
func fitSweep(largest, qps int, budget uint64) (int, []string, bool) {
	for q := qps; q >= 1; q /= 2 {
		if budget == memlockUnlimited || pinnedBytes(largest, q) <= budget {
			if q != qps {
				return q, []string{fmt.Sprintf("queue pairs %d -> %d", qps, q)}, true
			}
			return q, nil, true
		}
	}
	return 0, nil, false
}

func (p plan) latPort() int { return p.perftestPort + 1 }

// ── server ───────────────────────────────────────────────────────────────────

func runServer(ports []rdmaPort, cfg plan) int {
	//nolint:gosec // the peer pod reaches this over the pod network; there is no single interface to bind
	ln, err := net.Listen("tcp", fmt.Sprintf(":%d", cfg.healthPort))
	if err != nil {
		return fin(exitError, "binding the rendezvous/readiness port %d: %v", cfg.healthPort, err)
	}
	defer func() { _ = ln.Close() }()
	// From this moment a tcpSocket readinessProbe on healthPort succeeds, and it
	// means what it says: this end is listening and will accept its peer.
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

	port, why, err := selectPort(ports, peers, peerIP)
	if err != nil {
		_ = ch.send(message{Kind: kindAbort, Reason: err.Error()})
		// Hardware present, no link up. That is a fact about the fabric.
		return fin(exitFail, "%v — the node has RDMA hardware but no usable link", err)
	}
	logf("using %s; %s", port, why)
	// This end's half of the link's error counters (#948), from before the
	// first phase to after the last: see zz_fabriccounters.go.
	fw := StartFabricWatch(FabricSysfsRoot(), fabricPortsOf(port), FabricSystemEthtool())

	// Size the registration to fit the SMALLER of the two ends' limits. The two
	// pods can be given different limits, and a plan that fits only the side
	// that chose it fails on the other with an error naming neither.
	budget := budgetFor(cfg.memlock)
	if peer := ch.peerHello.Memlock; peer > 0 && budgetFor(peer) < budget {
		logf("the %s endpoint reports RLIMIT_MEMLOCK = %s, smaller than this end's %s; planning for the smaller",
			pairRoleClient, humanBytes(peer), humanBytes(cfg.memlock))
		budget = budgetFor(peer)
	}
	fittedBytes, fittedQPs, notes, ok := fitToMemlock(cfg.messageBytes, cfg.qps, budget)
	if len(cfg.sweep) > 0 {
		fittedBytes = cfg.messageBytes
		fittedQPs, notes, ok = fitSweep(cfg.messageBytes, cfg.qps, budget)
		if !ok {
			reason := fmt.Sprintf("RLIMIT_MEMLOCK is too small to register the largest swept size, %d bytes, even "+
				"at one queue pair (%s available to buffers) — a sweep does not shrink its sizes, because each "+
				"point is reported under its own size; %s", cfg.messageBytes, humanBytes(budget),
				memlockAdvice(cfg.memlock, pinnedBytes(cfg.messageBytes, 1)))
			_ = ch.send(message{Kind: kindAbort, Reason: reason})
			return fin(exitError, "%s", reason)
		}
	}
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

	// The SERVER owns the phase list, and the client runs whatever phases it is
	// sent. That is why the measurand needs no separate wire field: both ends
	// stay in step because only one of them decides.
	type phaseSpec struct {
		name string
		msg  message
		args func() []string
	}
	var phases []phaseSpec
	if len(cfg.sweep) == 0 {
		if cfg.measurand.measuresBandwidth() {
			phases = append(phases, phaseSpec{phaseBandwidth,
				message{Kind: kindPhase, Phase: phaseBandwidth, Port: cfg.perftestPort,
					Bytes: cfg.messageBytes, QPs: cfg.qps, Seconds: cfg.bwSeconds, Reduced: notes},
				func() []string { return bwArgs(port, cfg, "") }})
		}
		if cfg.measurand.measuresLatency() {
			phases = append(phases, phaseSpec{phaseLatency,
				message{Kind: kindPhase, Phase: phaseLatency, Port: cfg.latPort(), Iters: cfg.latIters},
				func() []string { return latArgs(port, cfg, "") }})
		}
	} else {
		// One phase per size per measurand. The bandwidth window is shared
		// across the points; the latency phases are iteration-bounded and run
		// inside the budget carved out for latency.
		pointSeconds := sweepPointSeconds(cfg.bwSeconds, len(cfg.sweep))
		for _, size := range cfg.sweep {
			c := cfg
			c.messageBytes, c.bwSeconds, c.latBytes = int(size), pointSeconds, int(size)
			if cfg.measurand.measuresBandwidth() {
				phases = append(phases, phaseSpec{phaseBandwidth,
					message{Kind: kindPhase, Phase: phaseBandwidth, Port: c.perftestPort,
						Bytes: c.messageBytes, QPs: c.qps, Seconds: c.bwSeconds, Reduced: notes},
					func() []string { return bwArgs(port, c, "") }})
			}
			if cfg.measurand.measuresLatency() {
				phases = append(phases, phaseSpec{phaseLatency,
					message{Kind: kindPhase, Phase: phaseLatency, Port: c.latPort(), Iters: c.latIters,
						Bytes: c.latBytes},
					func() []string { return latArgs(port, c, "") }})
			}
		}
	}

	for _, ph := range phases {
		listenPort := ph.msg.Port
		out, waitErr, startErr := startAndAnnounce(ph.name, ph.args(), listenPort, ch, ph.msg)
		if startErr != nil {
			_ = ch.send(message{Kind: kindAbort, Reason: startErr.Error()})
			return fin(exitError, "%s phase: %v", ph.name, startErr)
		}
		echo(ph.name, out)
		if waitErr != nil {
			// The client is the deciding side; a server-side non-zero exit is
			// still worth reporting, but it is machinery, not a verdict.
			logf("%s phase: the %s-side process exited with %v", ph.name, pairRoleServer, waitErr)
		}
		// Best effort: the client says how it went. Its verdict is the pair's,
		// so nothing here depends on the answer arriving.
		if m, err := ch.recv(60 * time.Second); err == nil && m.Kind == kindAbort {
			return fin(exitError, "the %s endpoint aborted the %s phase: %s", pairRoleClient, ph.name, m.Reason)
		}
	}

	_ = ch.send(message{Kind: kindEnd})
	// The server's counters ride under serverFabricErrorDelta, which the Pair
	// merge keeps beside the client's own. A reset port is no delta at all.
	if why := FabricReport(fw.Finish(), true, metric, logf); why != "" {
		return fin(exitError, "%s (the %s end, over %s)", why, pairRoleServer, port.Device)
	}
	// NOTE: this exit 0 is NOT a pass on its own. The operator treats a server
	// that exited cleanly with no client report as an Error, because no traffic
	// crossed the link. See internal/controller/pair.go.
	return fin(exitPass, "the %s endpoint served both phases over %s to %s; "+
		"the %s endpoint's measurement is the pair's verdict",
		pairRoleServer, port.Device, peerIP, pairRoleClient)
}

// startAndAnnounce launches a perftest server, waits for it to be LISTENING,
// and only then tells the client to connect.
//
// The wait is the point. perftest binds its out-of-band socket a moment after
// exec, and a client told to connect before that dies with a connection error
// that is indistinguishable, in a report, from a broken fabric. /proc/net/tcp is
// the cheapest true answer to "is it listening?" and needs no extra tool in the
// image.
func startAndAnnounce(name string, args []string, listenPort int, ch *channel, announce message) (string, error, error) {
	logf("%s phase: starting %s", name, strings.Join(args, " "))
	cmd := exec.Command(args[0], args[1:]...)
	var buf strings.Builder
	cmd.Stdout, cmd.Stderr = &buf, &buf
	if err := cmd.Start(); err != nil {
		return "", nil, fmt.Errorf("starting %s: %w", args[0], err)
	}

	if err := waitForListener(listenPort, 30*time.Second); err != nil {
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
	// cmd.Wait() must complete BEFORE the output is read: the buffer is filled by
	// exec's copier goroutine, and reading it first would capture a header and
	// no result table.
	waitErr := cmd.Wait()
	return buf.String(), waitErr, nil
}

// waitForListener polls /proc/net/tcp for a socket in LISTEN state on port.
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

// tcpListening reads /proc/net/tcp{,6} and reports whether anything is
// listening on port. The local address column is "<hex ip>:<hex port>" and
// state 0A is TCP_LISTEN.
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
	ch, err := dialPeer(peers, peerHost, cfg.healthPort, message{Memlock: cfg.memlock}, cfg.peerWait, logf)
	if err != nil {
		// The peer is machinery, not fabric: a server that never came up says
		// nothing about the link. Error, not Fail — see pair.go's precedence.
		return fin(exitError, "%v — the link was never exercised", err)
	}
	defer func() { _ = ch.Close() }()

	peerIP := ch.peerIP()
	port, why, err := selectPort(ports, peers, peerIP)
	if err != nil {
		_ = ch.send(message{Kind: kindAbort, Reason: err.Error()})
		return fin(exitFail, "%v — the node has RDMA hardware but no usable link", err)
	}
	logf("using %s; %s", port, why)
	dest := peerIP.String()
	fw := StartFabricWatch(FabricSysfsRoot(), fabricPortsOf(port), FabricSystemEthtool())

	var bw bwResult
	var lat latResult
	var haveLat bool
	// The sweep's points, in the order measured. Empty on a single-size run.
	var bwPoints []bwResult
	var latPoints []latResult
	var ran plan
	var reduced []string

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
			// nothing
		default:
			continue
		}

		switch m.Phase {
		case phaseBandwidth:
			c := cfg
			c.perftestPort, c.messageBytes, c.qps, c.bwSeconds = m.Port, m.Bytes, m.QPs, m.Seconds
			ran, reduced = c, m.Reduced
			out, err := runPerftest(bwArgs(port, c, dest), time.Duration(m.Seconds+120)*time.Second)
			echo(phaseBandwidth, out)
			if err != nil && !strings.Contains(out, "BW average[") {
				_ = ch.send(message{Kind: kindAbort, Reason: err.Error()})
				if looksLikeMemlockExhaustion(out) {
					return fin(exitError, "ib_write_bw could not allocate its RDMA resources against %s over %s: %s. %s",
						dest, port.Device, oneLine(out),
						memlockAdvice(cfg.memlock, pinnedBytes(c.messageBytes, c.qps)))
				}
				return fin(exitError, "ib_write_bw failed against %s over %s: %v (output: %s)",
					dest, port.Device, err, oneLine(out))
			}
			bw, err = parseBandwidth(out)
			if err != nil {
				_ = ch.send(message{Kind: kindAbort, Reason: err.Error()})
				return fin(exitError, "reading ib_write_bw output: %v", err)
			}
			bwPoints = append(bwPoints, bw)
			_ = ch.send(message{Kind: kindDone, Phase: phaseBandwidth})

		case phaseLatency:
			c := cfg
			c.perftestPort, c.latIters, c.latBytes = m.Port-1, m.Iters, m.Bytes
			out, err := runPerftest(latArgs(port, c, dest), 5*time.Minute)
			echo(phaseLatency, out)
			if err != nil && !strings.Contains(out, "t_avg[usec]") {
				// Latency is secondary evidence; losing it must not throw away a
				// good bandwidth measurement, so this is logged, not fatal.
				logf("ib_write_lat did not complete (%v); latencyUs will not be reported", err)
				_ = ch.send(message{Kind: kindDone, Phase: phaseLatency})
				continue
			}
			parsed, err := parseLatency(out)
			if err != nil {
				logf("reading ib_write_lat output: %v; latencyUs will not be reported", err)
			} else {
				lat, haveLat = parsed, true
				latPoints = append(latPoints, parsed)
			}
			_ = ch.send(message{Kind: kindDone, Phase: phaseLatency})
		}
	}

	// The port's error counters over every phase (#948). Rose: the profile's
	// fabricErrorDelta gate decides. Went backwards or vanished: no delta
	// exists, so the link is unjudged.
	if why := FabricReport(fw.Finish(), false, metric, logf); why != "" {
		return fin(exitError, "%s (over %s to %s)", why, port.Device, dest)
	}

	// ── a sweep's summary figures ─────────────────────────────────────────────
	//
	// On a sweep the historical names still mean ONE figure each, chosen the
	// way nccl chooses them: bandwidth (and its message rate) from the best
	// point, latency from the SMALLEST size, where latency is the measurand.
	// Every point also gets its own per-size metric below.
	//
	// latSummary is whether the latency NAMES are emitted; haveLat stays
	// whether any latency was measured at all, which is what the verdict needs.
	// They differ only on a sweep whose smallest size lost its latency phase:
	// the other points still measured the link, but latencyUs must not quietly
	// become a different size's number.
	latSummary := haveLat
	if len(cfg.sweep) > 0 {
		if cfg.measurand.measuresBandwidth() {
			best, ok := bestBandwidth(bwPoints)
			if !ok {
				return fin(exitError, "the sweep produced no bandwidth reading over %s to %s", port.Device, dest)
			}
			bw = best
		}
		haveLat = len(latPoints) > 0
		lat, latSummary = smallestLatency(latPoints, cfg.sweep[0])
		if haveLat && !latSummary {
			logf("the smallest swept size produced no latency reading; latencyUs is omitted and only the " +
				"per-size latencies are reported")
			lat = latPoints[0]
		}
	}

	// ── metrics, before the decision ──────────────────────────────────────────
	//
	// A latency-only execution emits NO bandwidth metrics. Emitting bw_average=0
	// from a phase that never ran would be a fabricated measurement, and a
	// bandwidth threshold would then fail the link on a number nobody took —
	// exactly the "never emit a 0 you did not measure" rule. Omitting it means
	// such a threshold fails closed instead, which is the honest outcome: the
	// gate was written for a measurand this execution did not measure.
	if cfg.measurand.measuresBandwidth() {
		metric("bw_average", strconv.FormatFloat(bw.AverageGbps, 'f', 2, 64))
		for _, kv := range planMetrics(ran.messageBytes, ran.qps, ran.bwSeconds, reduced) {
			metric(kv[0], kv[1])
		}
	}
	// bw_peak is deliberately NOT emitted. perftest measures a peak only in
	// ITERATION mode; in duration mode (-D), which is the mode a burn-in runs
	// in, it prints 0.00 and warns that the peak was not measured. Emitting that
	// zero would put a number nobody measured into peakBandwidthGbps, and
	// "never emit a 0 you did not measure" is the rule. Nor is it "n/a": the
	// sentinel declares that the HARDWARE cannot produce the measurement, and
	// this is a property of the mode this runner chose. A threshold on
	// peakBandwidthGbps therefore fails closed, which is correct — see README.
	if cfg.measurand.measuresBandwidth() && bw.MsgRateMpps > 0 {
		// Message rate is a SEPARATE finding from bandwidth, not a restatement
		// of it. A link can carry its rated bytes while delivering far fewer
		// messages per second than its class — a small-message regression that
		// bandwidth alone cannot see, and that a collective feels immediately,
		// because a collective is many small messages rather than one large one.
		metric("msg_rate_mpps", strconv.FormatFloat(bw.MsgRateMpps, 'f', 3, 64))
	}
	if latSummary {
		metric("latency_us", strconv.FormatFloat(lat.AvgUs, 'f', 2, 64))
		metric("latency_min_us", strconv.FormatFloat(lat.MinUs, 'f', 2, 64))
		metric("latency_max_us", strconv.FormatFloat(lat.MaxUs, 'f', 2, 64))
		// THE TAIL IS THE FINDING, and it was being parsed and thrown away.
		//
		// A mean says a link is fine on average, which is the one thing nobody
		// needs to know about a fabric. A collective runs at the speed of its
		// slowest participant on every iteration, so a link with a healthy mean
		// and a p99 an order of magnitude worse degrades every collective on the
		// fleet while passing a bandwidth gate outright. That is precisely the
		// "every performance test passes and the node is still broken" shape this
		// project exists for.
		//
		// Emitted ONLY behind P99Measured. The percentile columns are recent in
		// perftest and their absence is not an error, so an older build's output
		// yields no key rather than a fabricated one — and a threshold on it then
		// fails closed, which is the honest outcome.
		if lat.P99Measured {
			metric("latency_p99_us", strconv.FormatFloat(lat.P99Us, 'f', 2, 64))
		}
	}
	// The curve, one metric per point, then its shape. See msgsweep.go.
	if len(cfg.sweep) > 0 {
		for _, kv := range sweepMetrics(cfg.sweep, bwPoints, latPoints) {
			metric(kv[0], kv[1])
		}
	}

	if cfg.measurand.measuresBandwidth() {
		logf("%d bytes x %d iterations over %s to %s", bw.Bytes, bw.Iterations, port.Device, dest)
	}
	if latSummary {
		logf("latency min/typical/avg/max = %.2f/%.2f/%.2f/%.2f us over %d iterations",
			lat.MinUs, lat.TypicalUs, lat.AvgUs, lat.MaxUs, lat.Iterations)
	}

	// THE VERDICT IS ABOUT WHAT THIS EXECUTION MEASURED, and nothing else.
	//
	// A latency-only run must never be failed on bandwidth: it did not run the
	// bandwidth phase, so bw.AverageGbps is a zero value rather than a
	// measurement, and failing on it would permanently indict a link over a
	// phase that was deliberately not executed. Fail is the one phase the
	// operator never retries.
	if cfg.measurand.measuresBandwidth() && bw.AverageGbps <= 0 {
		return fin(exitFail, "the link completed the test carrying no traffic (bandwidthGbps=%.2f) over %s to %s",
			bw.AverageGbps, port.Device, dest)
	}
	if !cfg.measurand.measuresBandwidth() {
		// Latency-only. The latency phase is deliberately non-fatal above — it
		// is secondary evidence when it rides alongside bandwidth — but when it
		// is the WHOLE measurement, losing it means nothing was measured at all,
		// and that is an Error rather than a pass.
		if !haveLat {
			return fin(exitError, "the latency phase produced no reading over %s to %s, "+
				"and this execution measured nothing else — the link is unjudged",
				port.Device, dest)
		}
		return fin(exitPass, "measured %.2f us average round trip over %s to %s over %d iterations; "+
			"acceptance is the profile's thresholds to decide",
			lat.AvgUs, port.Device, dest, lat.Iterations)
	}
	return fin(exitPass, "measured %.2f Gb/s average over %s to %s with %d QPs at %d-byte messages; "+
		"acceptance is the profile's thresholds to decide%s",
		bw.AverageGbps, port.Device, dest, ran.qps, bw.Bytes, reducedSuffix(reduced))
}

// planMetrics is the plan the client actually ran, as key=value metrics.
//
// A reduced plan measures a healthy number, so the number alone cannot tell a
// node with a sane RLIMIT_MEMLOCK from one with a ceiling that will fail a real
// RDMA workload. These keys are what lets a result say which plan produced it.
// memlock_reduced is 1 only when fitToMemlock actually shrank the request.
func planMetrics(messageBytes, qps, seconds int, notes []string) [][2]string {
	reduced := "0"
	if len(notes) > 0 {
		reduced = "1"
	}
	return [][2]string{
		{"message_bytes", strconv.Itoa(messageBytes)},
		{"queue_pairs", strconv.Itoa(qps)},
		{"bandwidth_window_s", strconv.Itoa(seconds)},
		{"memlock_reduced", reduced},
	}
}

// reducedSuffix is appended to the decision line, which is the Message the
// operator records, so a reduced run says so where a human reads the result.
func reducedSuffix(notes []string) string {
	if len(notes) == 0 {
		return ""
	}
	return "; REDUCED TO FIT RLIMIT_MEMLOCK (" + strings.Join(notes, ", ") +
		"): the plan was shrunk because the container's memlock limit is small, " +
		"which will also make real RDMA workloads fail on this node"
}

// ── perftest invocation ──────────────────────────────────────────────────────

// bwArgs builds an ib_write_bw command line. dest empty = server side.
//
// --report_gbits is not optional and is not a preference: without it perftest
// prints MB/sec into the same column, and the value lands in a metric named
// bandwidthGbps eight times too small. perftest.go asserts the header for the
// same reason, so the flag going missing is caught even if this function is
// edited.
func bwArgs(p rdmaPort, cfg plan, dest string) []string {
	a := []string{"ib_write_bw",
		"-d", p.Device,
		"-i", strconv.Itoa(p.Port),
		"-p", strconv.Itoa(cfg.perftestPort),
		"--report_gbits",
		"-D", strconv.Itoa(cfg.bwSeconds),
		"-s", strconv.Itoa(cfg.messageBytes),
		"-q", strconv.Itoa(cfg.qps),
		// -F: do not abort because cpufreq governors are not pinned. A burn-in
		// node is a production node; refusing to measure it is worse than a
		// slightly noisier number.
		"-F",
	}
	if p.GIDIndex >= 0 {
		a = append(a, "-x", strconv.Itoa(p.GIDIndex))
	}
	if dest != "" {
		a = append(a, dest)
	}
	return a
}

func latArgs(p rdmaPort, cfg plan, dest string) []string {
	a := []string{"ib_write_lat",
		"-d", p.Device,
		"-i", strconv.Itoa(p.Port),
		"-p", strconv.Itoa(cfg.latPort()),
		"-n", strconv.Itoa(cfg.latIters),
		"-s", strconv.Itoa(latBytesOrDefault(cfg.latBytes)),
		"-F",
	}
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

// latBytesOrDefault is ib_write_lat's message size: the plan's, or the
// historical 2 bytes when no sweep set one.
func latBytesOrDefault(n int) int {
	if n <= 0 {
		return 2
	}
	return n
}

// ── message-size sweep ───────────────────────────────────────────────────────

// bestBandwidth is the sweep point with the highest average bandwidth: what
// bandwidthGbps reports on a sweep, the same choice nccl makes for
// busBandwidthGBs.
func bestBandwidth(points []bwResult) (bwResult, bool) {
	var best bwResult
	found := false
	for _, p := range points {
		if !found || p.AverageGbps > best.AverageGbps {
			best, found = p, true
		}
	}
	return best, found
}

// smallestLatency is the latency point at the sweep's smallest size, if that
// phase produced one.
func smallestLatency(points []latResult, smallest int64) (latResult, bool) {
	for _, p := range points {
		if p.Bytes == smallest {
			return p, true
		}
	}
	return latResult{}, false
}

// sweepMetrics renders a sweep's per-size metrics and its shape, as ordered
// key/value pairs. A point is named by the size PERFTEST REPORTED, and only if
// that is a size the sweep asked for: a mismatch would put one size's number
// under another size's name, so such a point is logged and dropped, and a gate
// on its name fails closed.
func sweepMetrics(sweep []int64, bwPoints []bwResult, latPoints []latResult) [][2]string {
	asked := map[int64]bool{}
	for _, b := range sweep {
		asked[b] = true
	}
	var out [][2]string
	var shape []sweepPoint
	for _, p := range bwPoints {
		tok, ok := sizeToken(p.Bytes)
		if !ok || !asked[p.Bytes] {
			logf("ib_write_bw reported %d-byte messages, which this sweep did not ask for; that point is not reported", p.Bytes)
			continue
		}
		out = append(out, [2]string{"bandwidthAt" + tok + "Gbps", strconv.FormatFloat(p.AverageGbps, 'f', 2, 64)})
		shape = append(shape, sweepPoint{p.Bytes, p.AverageGbps})
	}
	for _, p := range latPoints {
		tok, ok := sizeToken(p.Bytes)
		if !ok || !asked[p.Bytes] {
			logf("ib_write_lat reported %d-byte messages, which this sweep did not ask for; that point is not reported", p.Bytes)
			continue
		}
		out = append(out, [2]string{"latencyAt" + tok + "Us", strconv.FormatFloat(p.AvgUs, 'f', 2, 64)})
	}
	if plateau, knee, ok := sweepShape(shape); ok {
		out = append(out,
			[2]string{"bandwidthPlateauGbps", strconv.FormatFloat(plateau, 'f', 2, 64)},
			[2]string{"bandwidthKneeBytes", strconv.FormatInt(knee, 10)})
	}
	return out
}

// fabricPortsOf is the one port this run exercises, for the fabric counter
// reader.
func fabricPortsOf(p rdmaPort) []FabricPort {
	return []FabricPort{{Device: p.Device, Port: p.Port, Netdev: p.NetDev}}
}
