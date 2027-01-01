// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

// Command fabric-soak runs the RDMA link for hours instead of for a minute.
//
// ib-write-bw answers "does this link work right now": about a minute of
// traffic, an average, a verdict. It passes on a link with a marginal optic, a
// cable seated badly, or a transceiver that fails once it is warm — and those
// are the failures that hurt most in production, because they present as a slow
// training job or an occasional NCCL timeout rather than as a link that is
// down.
//
// This runner iterates the same measurement over a long window and reports what
// a single run cannot: the WORST window, the spread across windows, how many
// iterations failed, and whether the port's error counters moved WHILE it ran.
// A soak that averaged fine and spent ninety seconds at a third of line rate has
// found something; an average hides it completely.
//
// Contract:
//
//	exit 0                                  the link was soaked
//	exit 1                                  measured and wrong: iterations failed
//	exit 2  FABRIC_SOAK_SKIP: <reason>      no RDMA device here, or a Node-scope run (no Pair)
//	exit 3  FABRIC_SOAK_ERROR: <reason>     machinery, or Group scope; the link is UNJUDGED
//
// It speaks the ordinary Pair rendezvous and adds no environment of its own
// beyond its tuning knobs — one image is the server on one node and the client
// on the other.
package main

import (
	"errors"
	"fmt"
	"io"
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

	pairRoleServer = "server"
	pairRoleClient = "client"

	// defaultWindowSeconds is one iteration's traffic. Long enough that a
	// transceiver has to actually carry data, short enough that the soak has
	// many windows to compare — the spread across windows is the signal, and
	// four windows cannot show a spread.
	defaultWindowSeconds = 20

	// emitEverySeconds is how often cumulative counters are re-printed.
	//
	// Periodic re-emission is what makes a killed run useful. The parser is
	// last-occurrence-wins, so each emission supersedes the previous one and a
	// run cut short at its deadline still leaves everything measured up to that
	// point. Without it a seven-hour soak that is evicted at hour six reports
	// nothing at all.
	emitEverySeconds = 60

	// startSkewBudgetSeconds is how long the operator may take to get the
	// client pod actually running after the server reports Ready.
	//
	// The Pair rendezvous does not create the client until the server is
	// Ready (correctly — see runClient's contract), which means the server's
	// clock always starts first. With identical durations, the server's
	// deadline therefore always fires before the client's, by however many
	// seconds that startup took — usually a couple, per #459's own
	// measurement, but scheduling and image-pull delay under contention can
	// take longer, and this has to cover the case it does not, not the case
	// it usually is.
	startSkewBudgetSeconds = 60

	// The transfer perftest is asked for, before the memlock budget trims it.
	// Matched to ib-write-bw's own defaults so a soak's windows are comparable
	// with the one-shot measurement of the same link.
	defaultMessageBytes = 1 << 20
	defaultQPs          = 1

	// defaultHealthPort is the runner's own control/readiness listener — see
	// rendezvous.go. Matches ib-write-bw's own defaultHealthPort so the two
	// fabric runners keep the same convention on a fleet that runs both.
	defaultHealthPort = 18510
)

func main() { os.Exit(run()) }

func fin(code int, format string, args ...any) int {
	msg := fmt.Sprintf(format, args...)
	switch code {
	case exitSkip:
		fmt.Printf("FABRIC_SOAK_SKIP: %s\n", sanitize(msg))
	case exitError:
		fmt.Printf("FABRIC_SOAK_ERROR: %s\n", sanitize(msg))
	case exitFail:
		fmt.Printf("FABRIC_SOAK_FAIL: %s\n", sanitize(msg))
	}
	logf("%s", msg)
	return code
}

func run() int {
	role := strings.TrimSpace(os.Getenv("BURNIN_ROLE"))
	peerHost := strings.TrimSpace(os.Getenv("BURNIN_PEER_HOST"))
	peerNode := strings.TrimSpace(os.Getenv("BURNIN_PEER_NODE"))

	if os.Getenv("BURNIN_RANK") != "" || os.Getenv("BURNIN_NRANKS") != "" {
		// An Error, never a Skip (docs/runner-contract.md §5, issue #118): "this
		// image cannot do Group scope" is a fact about the image, not the
		// hardware, and a Skip would settle the run around a collective nobody
		// ran. Either Group variable is enough, as in fabric-bw: keying on
		// BURNIN_RANK alone let a Group-shaped environment without it fall
		// through to the no-role Skip below.
		return fin(exitError, "BURNIN_RANK/BURNIN_NRANKS are set, so this is a Group execution; this runner "+
			"speaks only the Pair rendezvous. Group-scope fabric soak is not wired up yet")
	}
	if role == "" {
		return fin(exitSkip, "BURNIN_ROLE is not set, so this pod is not half of a Pair — "+
			"a link soak with one end measures nothing")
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

	duration := envInt("BURNIN_DURATION_SECONDS", 3600)
	windowSeconds := envInt("FABRIC_SOAK_WINDOW_SECONDS", defaultWindowSeconds)
	if windowSeconds >= duration {
		return fin(exitError, "FABRIC_SOAK_WINDOW_SECONDS=%d is not shorter than the %ds soak — "+
			"a soak of one window is an ib-write-bw run with a longer name, and reports no spread",
			windowSeconds, duration)
	}

	ports, err := discoverPorts()
	// errNoRDMA is positive evidence — sysfs has no RDMA class at all, or no
	// device under it has a port — so it is the documented Skip, exactly as in
	// ib-write-bw. Any other enumeration failure is machinery.
	if errors.Is(err, errNoRDMA) || (err == nil && len(ports) == 0) {
		return fin(exitSkip, "this node has no RDMA device (%s is absent or empty), so there is no fabric to soak",
			sysInfiniband)
	}
	if err != nil {
		return fin(exitError, "enumerating RDMA devices: %v", err)
	}

	// THE MEMLOCK LIMIT, CHECKED UP FRONT.
	//
	// Every RDMA buffer is pinned memory, so ibv_create_cq fails with ENOMEM
	// when RLIMIT_MEMLOCK is too small — and perftest reports that as
	// "Couldn't create CQ", which names neither the limit nor the resource and
	// is indistinguishable from a broken HCA. That cost this project a long
	// bisect once, which is why memlock.go exists.
	//
	// It matters MORE here than in ib-write-bw. A one-minute run fails once and
	// loudly; a four-hour soak would fail every window for four hours and report
	// a link that carried no traffic, with the real cause named nowhere. So the
	// limit is read before the first window and a hopeless one is an Error
	// naming RLIMIT_MEMLOCK, not a fabric verdict.
	soft, raised, mlErr := memlock()
	if mlErr != nil {
		return fin(exitError, "%v", mlErr)
	}
	if raised {
		logf("fabric-soak: raised the RLIMIT_MEMLOCK soft limit to the hard limit (%s)", humanBytes(soft))
	}
	logf("fabric-soak: RLIMIT_MEMLOCK = %s", humanBytes(soft))

	healthPort := envInt("BURNIN_HEALTH_PORT", defaultHealthPort)
	// deadline bounds BOTH the rendezvous handshake below and the server's
	// whole soak — see serverDeadline. Computed once, from one start time, and
	// threaded through rather than each stage calling time.Now() again: the
	// handshake consuming part of the pod-start-skew grace this budget already
	// carries is correct (a slow rendezvous IS a slow start), but recomputing
	// "duration + grace from now" AFTER the handshake would silently extend
	// the server's total lifetime by however long the handshake took.
	deadline := serverDeadline(time.Now(), duration, windowSeconds)

	// The port that can REACH THE PEER, not simply the first one enumerated.
	//
	// On a node with one HCA the two are the same. On a node with several they
	// are not, and picking ports[0] on each end independently would have the
	// two ends soaking different fabrics — or one end talking to a device with
	// no route to the other at all, which perftest reports as a connection
	// failure that reads as a dead link.
	var peerIP net.IP
	var peers *peerAllowlist
	var probeListener *net.TCPListener
	switch role {
	case pairRoleServer:
		// The SERVER cannot resolve peerHost — see rendezvous.go's package
		// comment for why that is not a race but a name that cannot exist yet.
		// It learns its peer from the accepted connection instead.
		//nolint:gosec // the peer pod reaches this over the pod network; there is no single interface to bind
		ln, err := net.Listen("tcp", fmt.Sprintf(":%d", healthPort))
		if err != nil {
			return fin(exitError, "binding the rendezvous/readiness port %d: %v", healthPort, err)
		}
		probeListener = ln.(*net.TCPListener)
		// From this moment a tcpSocket readinessProbe on healthPort succeeds,
		// and it means what it says: this end is listening and will accept
		// its peer.
		logf("fabric-soak: listening on :%d for the %s endpoint (this is the readinessProbe port)",
			healthPort, pairRoleClient)
		peerIP, err = awaitPeer(probeListener, time.Until(deadline), logf)
		if err != nil {
			_ = probeListener.Close()
			return fin(exitError, "%v — the link was never exercised", err)
		}
		logf("fabric-soak: %s endpoint connected from %s", pairRoleClient, peerIP)
		// A Pair server is not told its peer (#287): the rendezvous it just
		// completed is the schedule, so the hello's source is the one address
		// it may route to.
		if peers, err = newPeerAllowlist(peerIP.String()); err != nil {
			_ = probeListener.Close()
			return fin(exitError, "the %s endpoint's address cannot be a peer: %v", pairRoleClient, err)
		}
	case pairRoleClient:
		var err error
		if peers, err = newPeerAllowlist(peerHost); err != nil {
			return fin(exitError, "BURNIN_PEER_HOST: %v", err)
		}
		// A peer that does not resolve is not fatal here for PORT SELECTION:
		// selectPort falls back to its own preference order, and the reason is
		// logged either way. It IS fatal below for the handshake itself — the
		// server is waiting on this connection to learn who its peer is, and a
		// client that cannot reach it at all means the link was never
		// exercised from either end.
		if addrs, rerr := net.LookupIP(peerHost); rerr == nil && len(addrs) > 0 {
			peerIP = addrs[0]
		} else {
			logf("fabric-soak: could not resolve %s (%v); selecting a port without a route hint",
				peerHost, rerr)
		}
		if err := dialPeer(peers, peerHost, healthPort, time.Until(deadline), logf); err != nil {
			return fin(exitError, "%v", err)
		}
	}

	port, why, perr := selectPort(ports, peers, peerIP)
	if perr != nil {
		return fin(exitError, "choosing an RDMA port: %v", perr)
	}
	logf("fabric-soak: route to the peer: %s (%s)", port, why)

	// EVERY ACTIVE rail, not only the routed one (#726): the soak rotates its
	// windows across all of them, in both directions — see rotation.go.
	for i := range ports {
		if ports[i].active() && railKey(ports[i]) != railKey(port) {
			resolveGID(&ports[i], nil)
		}
	}
	rails, railErr := exercisableRails(ports, port, subnetOf)

	// Size the transfer to the memlock budget rather than letting perftest
	// discover the limit the hard way, one window at a time.
	messageBytes, qps, notes, fits := fitToMemlock(defaultMessageBytes, defaultQPs, budgetFor(soft))
	for _, n := range notes {
		logf("fabric-soak: %s", n)
	}
	if !fits {
		return fin(exitError, "RLIMIT_MEMLOCK is %s and no message size this runner will accept fits "+
			"inside it. %s", humanBytes(soft), memlockAdvice(soft, minMessageBytes))
	}

	logf("fabric-soak: %s, peer %s (node %s), %ds in %ds windows, %s x %d QP",
		role, peerHost, peerNode, duration, windowSeconds, humanBytes(uint64(messageBytes)), qps)

	// The kernel-log watch spans this endpoint's whole soak and is published on
	// every exit, so a driver or link fault during THIS test's window is
	// attributed to it and nothing earlier is. Both ends watch their own node.
	defer watchKernelLog(metric)()

	if role == pairRoleServer {
		// The server is the far end of every window, so its own port counters
		// are half of the evidence about the link. The baseline is taken
		// before the listener starts answering, so the client's end-of-soak
		// request always has one to difference against.
		sysfs := sysfsRoot()
		before := readRailCounters(sysfs, ports)
		// The shared reader's wider set (#948) over the same span, reported by
		// this end itself as serverFabricErrorDelta.
		fw := StartFabricWatch(sysfs, fabricActivePorts(ports), FabricSystemEthtool())
		railReason := ""
		if railErr != nil {
			railReason = railErr.Error()
		}
		cs := newControlServer(func() (railCounters, railCounters) {
			return before, readRailCounters(sysfs, ports)
		}, rails, railReason, peerIP.String())
		// The same span through the shared reader, so the client can report
		// serverFabricErrorDelta itself: off-cluster `burnin run` judges the
		// client's result alone, with no pair merge to carry this end's own.
		cs.fabric = func() (FabricReading, FabricReading) {
			return fw.before, ReadFabric(fw.sysfs, fw.ports, fw.et, time.Now())
		}
		// The one real handshake is done; keep the listener answering the
		// kubelet's readinessProbe and the client's requests — its rails, each
		// window, these counters — for the rest of this pod's life.
		go serveControl(probeListener, cs)
		if railErr != nil {
			// Said to the client too, which decides and names the rail in its
			// Error; waiting until it has asked is what gets it there.
			select {
			case <-cs.servedCh:
			case <-time.After(time.Until(deadline)):
			}
			return fin(exitError, "a rail on this node cannot be exercised: %v", railErr)
		}
		result := runServer(deadline, cs, ports, before, fw)
		debugNeverExit(result)
		return result
	}

	if railErr != nil {
		return fin(exitError, "a rail on this node cannot be exercised, and the soak runs every rail: %v", railErr)
	}
	serverRails, err := fetchServerRails(peers, peerHost, healthPort, 60*time.Second)
	if err != nil {
		return fin(exitError, "%v — the link was never exercised", err)
	}
	pairs, err := pairRails(rails, serverRails)
	if err != nil {
		return fin(exitError, "pairing the two nodes' rails: %v", err)
	}
	rot := newRotation(pairs)
	for _, p := range pairs {
		logf("fabric-soak: rail pair %s (%s)", p, p.why)
	}
	if err := checkCoverage(duration, windowSeconds, rot); err != nil {
		return fin(exitError, "%v", err)
	}
	logf("fabric-soak: rotating %d windows of %ds across %d rail pair(s) in both directions",
		duration/windowSeconds, windowSeconds, len(pairs))
	wr := newWindowRunner(peers, peerHost, healthPort, windowSeconds, messageBytes, qps)
	return runClient(rot, wr, ports, peerHost, peerNode, healthPort, duration, soft)
}

// debugNeverExit is a TEST-ONLY knob, never meant to reach a real fleet's
// acceptance run — see #498. It exists so the condemned-while-live path
// (#490's harvestPair branch) can be reproduced on demand: ordinarily the
// server's deadline outlives the client's by design (serverDeadline's grace
// budget), which gives a condemned-while-live server a real but narrow and
// INTERMITTENT window to be caught in — measured on hardware taking two
// attempts to hit once. Setting FABRIC_SOAK_DEBUG_NEVER_EXIT makes the
// server block forever instead of returning once runServer's own loop is
// done, turning that narrow window into a certainty: the pod stays Running
// long after the client finishes, on every run, not just some of them.
//
// It changes nothing about a normal run. runServer already ran its complete,
// honest loop by the time this is called — soakServerRestarts is already
// what it would have been — this only withholds the exit. And it never
// hides itself: the marker rides into the stored metrics before blocking, so
// a run that somehow carried this env var into a real fleet would say so in
// its own envelope rather than just mysteriously never completing.
func debugNeverExit(result int) {
	if os.Getenv("FABRIC_SOAK_DEBUG_NEVER_EXIT") == "" {
		return
	}
	metric("debugNeverExit", "true")
	logf("fabric-soak: FABRIC_SOAK_DEBUG_NEVER_EXIT is set — the server already finished its loop "+
		"(would have exited %d) but is now blocking forever instead of returning. Debug/test only; "+
		"never set this on a real fleet.", result)
	blockForever()
}

// blockForever is debugNeverExit's block. A variable only so its test can run
// debugNeverExit to completion on the test goroutine: a real block there would
// leave a goroutine behind that had written to os.Stdout with no ordering
// against the next test's captureStdout swapping it, which the race detector
// reports against that unrelated test (#983).
var blockForever = func() { select {} }

// serverDeadline is when the server stops restarting ib_write_bw, computed
// from its own start time rather than the client's — the server never learns
// when the client actually started (#459).
//
// It runs past duration by however long the client's own last window can
// still legitimately be running: the server and client each compute
// start+duration independently, the client always starts later (the operator
// waits for the server to be Ready before creating it), so with no grace the
// server's earlier deadline can fire while the client is mid-window — and
// that window then fails to connect because the server ran out of time
// first, not because the link is bad. The grace has to cover both the
// pod-start skew that put the client behind to begin with
// (startSkewBudgetSeconds) and the client's own worst-case last window (one
// full window plus its hang tolerance, windowGraceSeconds).
func serverDeadline(start time.Time, durationSeconds, windowSeconds int) time.Time {
	grace := startSkewBudgetSeconds + windowSeconds + windowGraceSeconds
	return start.Add(time.Duration(durationSeconds+grace) * time.Second)
}

// runServer holds the far end open for the whole soak, plus a grace period —
// see serverDeadline. deadline is computed by the caller, from ONE start time
// that also bounds the rendezvous handshake preceding this call — see run()'s
// own comment on why it is not recomputed here.
//
// The server never decides — the client is the deciding side at Pair scope, as
// everywhere in this project. It takes its part in each window when the client
// asks over the control channel (controlServer.window): a listener for a
// forward window, the sender for a reverse one.
func runServer(deadline time.Time, cs *controlServer, ports []rdmaPort, before railCounters, fw *FabricWatch) int {
	time.Sleep(time.Until(deadline))
	cs.stopRunning()
	launches := cs.launches.Load()

	metric("soakServerRestarts", strconv.FormatInt(launches, 10))
	// Logged here as evidence over the server's whole life. The METRIC is
	// serverLinkErrorEvents on the client's result, from the snapshot the
	// client fetched after its last window (serveControl): the client decides
	// the pair, so that is where a threshold on it is evaluated.
	logServerCounters(before, readRailCounters(sysfsRoot(), ports))
	if why := FabricReport(fw.Finish(), true, metric, logf); why != "" {
		return fin(exitError, "%s (the %s end)", why, pairRoleServer)
	}
	// "launch(es)", never "window(s)": this counts how many times THIS END
	// started perftest, not how many windows completed — the server has no
	// view of that and never decides the verdict (see above). Printed as a
	// completed-work count, this line once read as a productive soak on a run
	// where every window failed (#480).
	logf("fabric-soak: server finished after %d perftest launch(es)", launches)
	fmt.Println("\nThis is the SERVER end. The client's result is the link's verdict.")
	return exitPass
}

// runClient iterates the measurement and decides.
func runClient(rot *rotation, wr windowRunner, ports []rdmaPort, peerHost, peerNode string, healthPort, duration int, memlockSoft uint64) int {
	deadline := time.Now().Add(time.Duration(duration) * time.Second)

	// The counter baseline is taken HERE, immediately before the first window,
	// not at process start: everything between is setup, and a delta that
	// included it would attribute the setup's errors to the soak.
	sysfs := sysfsRoot()
	before, unreadBefore := readRailCountersWithReasons(sysfs, ports)
	logRailUnread("baseline", unreadBefore)
	// The shared reader (#948): the run's delta, and a reading after every
	// window for the series.
	fports := fabricActivePorts(ports)
	fw := StartFabricWatch(sysfs, fports, FabricSystemEthtool())

	var s soak
	s.fabric = newFabricWindowLog(sysfs, fports, FabricSystemEthtool())
	s.begin(time.Now())
	if msg := soakWindows(&s, rot, wr, deadline, memlockSoft); msg != "" {
		return fin(exitError, "%s", msg)
	}

	// No window completed: nothing was measured, so no measurand is printed —
	// not iteration counts of zero, not a counter delta over a soak that never
	// carried traffic, not an n/a for counters nobody differenced. The connect
	// figures are evidence of why, not measurements of the link.
	if _, ok := s.stats(); !ok {
		metric("soakConnectRetries", strconv.Itoa(s.connectRetries))
		metric("soakConnectFailures", strconv.Itoa(s.connectFailures))
		fw.Finish()
		return fin(exitError, "no window completed against %s (node %s) in %ds — the link was not soaked",
			peerHost, peerNode, duration)
	}

	after, unreadAfter := readRailCountersWithReasons(sysfs, ports)
	logRailUnread("final", unreadAfter)
	rails, clean, read := railDelta(before, after)

	// The server end's counters, over the same soak, from the server itself.
	// Unreachable is an unread end (n/a), never a zero and never a fault in the
	// link: the control port is this runner's own machinery.
	server := counterReport{}
	var serverFab *serverFabric
	if sb, sa, sf, ferr := fetchPeerCounters(wr.peers, peerHost, healthPort, 10*time.Second); ferr != nil {
		logf("fabric-soak: %v; serverLinkErrorEvents is n/a", ferr)
	} else {
		serverFab = sf
		server.rails, server.clean, server.read = railDelta(sb, sa)
		server.readCount = counterCoverage(sb, sa)
		server.complete = server.readCount == len(countersOfInterest)
	}

	// Any counter of interest unread on any ACTIVE rail at EITHER end makes the
	// sum a partial one.
	usable := usableCounters(unreadBefore, unreadAfter)
	emit(&s, rot, &counterReport{
		rails: rails, clean: clean, read: read,
		complete:  usable == len(countersOfInterest),
		readCount: usable,
	}, false)
	emitServerCounters(server)
	serverFabricWhy := reportServerFabric(serverFab, metric, logf)
	fabricWhy := FabricReport(fw.Finish(), false, metric, logf)
	writeArtifact(os.Stdout, s.fabric.artifact())
	// The per-window series, once, at the end: evidence for burnin compare
	// --drift, never part of the verdict (pkg/runner lifts the fence out before
	// the metric scanner sees it).
	writeArtifact(os.Stdout, s.telemetry(wr.seconds, telemetryBudgetBytes))

	st, ok := s.stats()
	if !ok {
		return fin(exitError, "no window completed against %s (node %s) in %ds — the link was not soaked",
			peerHost, peerNode, duration)
	}
	if f := s.failures(); f > 0 {
		return fin(exitFail, "%d of %d windows failed against %s (node %s); the link carried traffic "+
			"and stopped carrying it", f, s.iterations(), peerHost, peerNode)
	}
	if missing := rot.unexercised(&s); len(missing) > 0 {
		// The soak covers every rail in both directions or it says it did not.
		// A slot no window ever ran on was never measured, and a pass over the
		// slots that were would certify a rail nobody tested.
		return fin(exitError, "no window ran on %s against %s (node %s): the soak could not set them up, "+
			"so those rails and directions are unjudged", strings.Join(missing, "; "), peerHost, peerNode)
	}
	if read && !clean {
		// A counter that went backwards means a port was reset or vanished
		// during the soak. linkErrorEvents is n/a, which a threshold fails
		// closed on, but a profile without one would pass a node whose link
		// bounced mid-run, so the run itself says it could not be judged.
		return fin(exitError, "a port error counter went backwards or disappeared during the soak against %s "+
			"(node %s), so the port was reset mid-run and the error delta over the window does not exist; "+
			"the link is unjudged", peerHost, peerNode)
	}
	if server.read && !server.clean {
		// The same, at the far end: a reset at either end of a link is a
		// reset of the link.
		return fin(exitError, "a port error counter went backwards or disappeared on the %s end (node %s) "+
			"during the soak, so its port was reset mid-run and the error delta over the window does not exist; "+
			"the link is unjudged", pairRoleServer, peerNode)
	}
	if serverFabricWhy != "" {
		return fin(exitError, "%s (the %s end, node %s)", serverFabricWhy, pairRoleServer, peerNode)
	}
	if fabricWhy != "" {
		return fin(exitError, "%s (against %s, node %s)", fabricWhy, peerHost, peerNode)
	}

	logf("fabric-soak: %d windows, min %.2f / mean %.2f / max %.2f Gb/s, sd %.2f",
		st.count, st.min, st.mean, st.max, st.stddev)
	if s.connectFailures > 0 || s.connectRetries > 0 {
		// Said out loud on the PASSING path too. Every window that ran measured
		// the link and the verdict is honest, but a soak that spent attempts
		// racing its own server's restart is describing something real, and a
		// fix that closed the race silently would leave the next person to hit
		// it with exactly the evidence this one had: none.
		logf("fabric-soak: control connection was refused %d time(s) and %d window(s) never opened one; "+
			"this is the server's per-window restart, not the fabric — see soakConnectRetries/soakConnectFailures",
			s.connectRetries, s.connectFailures)
	}
	return exitPass
}

// soakWindows runs windows until deadline, each on the rotation's next slot,
// and accumulates them into s. It returns a non-empty message only for the one
// fault that ends the soak early as an Error: memlock exhaustion, which every
// later window would repeat.
func soakWindows(s *soak, rot *rotation, wr windowRunner, deadline time.Time, memlockSoft uint64) string {
	lastEmit := time.Now()
	var hb heartbeat
	for n := 0; time.Now().Before(deadline); n++ {
		// Beaten from the loop itself, once per window, so it stops when a
		// window wedges — see heartbeat in zz_runnerlib.go.
		hb.beat()
		sl := rot.at(n)
		pair, dir := rot.pairs[rot.slots[sl].pair], rot.slots[sl].dir
		out, retries, err := wr.run(pair, dir)
		s.recordConnectRetries(retries)
		switch {
		case errors.Is(err, errWindowSetup):
			// The window never reached the fabric: one end could not set it up.
			// Counted with the refusals below, not as a failed window, and
			// named at the end if its slot never ran at all.
			s.recordConnectFailure()
			logf("fabric-soak: window on %s was not set up: %v", rot.name(sl), err)
			time.Sleep(time.Second)
		case err != nil && looksLikeMemlockExhaustion(out):
			// Named rather than counted. Every window would fail the same
			// way, and "the link is dead" is the wrong sentence for a
			// limit this process could see from the start.
			s.recordAt(sl, 0, false)
			return fmt.Sprintf("window %d (%s) failed at ibv_create_cq, which is RLIMIT_MEMLOCK "+
				"exhaustion on the sending node and not a fabric fault: %s", s.iterations(), rot.name(sl),
				memlockAdvice(memlockSoft, uint64(wr.messageBytes)))
		case err != nil && connectRefused(out):
			// Same reasoning as memlock, one layer out: the sender never
			// reached the listener's control port, so no traffic was attempted
			// and there is nothing here to say about the fabric. Counted in
			// its own bucket rather than as a failed window (see
			// soak.recordConnectFailure).
			s.recordConnectFailure()
			logf("fabric-soak: window on %s never opened its control connection after %d attempts — "+
				"counted as a control-connection refusal, not as a link failure",
				rot.name(sl), windowConnectAttempts)
		case err != nil:
			s.recordAt(sl, 0, false)
			logf("fabric-soak: window %d on %s failed: %v", s.iterations(), rot.name(sl), err)
		default:
			if bw, perr := parseBandwidth(out); perr != nil {
				// perftest completed and this runner could not read it. That is
				// a statement about the parser, not the fabric, so it counts as
				// a failed WINDOW rather than a Fail — the decision below only
				// fails on failures, and an unreadable window is one.
				s.recordAt(sl, 0, false)
				logf("fabric-soak: window %d on %s unreadable: %v", s.iterations(), rot.name(sl), perr)
			} else {
				s.recordAt(sl, bw.AverageGbps, true)
			}
		}

		s.fabric.window()

		if time.Since(lastEmit) >= emitEverySeconds*time.Second {
			emit(s, rot, nil, true)
			lastEmit = time.Now()
		}
	}
	return ""
}

// sysfsRoot is where port counters are read from; FABRIC_SOAK_SYSFS exists so a
// test can point it at a fixture tree.
func sysfsRoot() string {
	if v := strings.TrimSpace(os.Getenv("FABRIC_SOAK_SYSFS")); v != "" {
		return v
	}
	return "/sys"
}

// reportServerFabric reports, on the CLIENT's result, the server end's shared
// fabric reader delta as serverFabricErrorDelta — the only name it prints, so
// the server's congestion evidence never overwrites this end's own. It returns
// FabricReport's reason when a server counter went backwards or vanished.
//
// The server also prints serverFabricErrorDelta on its own result. In a
// cluster the pair merge keeps this one (the client wins a shared key); under
// `burnin run` the client's result is the only one judged, so without this a
// profile gating serverFabricErrorDelta failed every bare-metal pair as "not
// reported". Nil (a server that predates the field, or one never reached) is
// an unread end: nothing is printed, never a zero.
func reportServerFabric(f *serverFabric, emit func(name, value string), logf func(format string, args ...any)) string {
	if f == nil {
		logf("fabric-soak: the %s end sent no fabric counter reading, so serverFabricErrorDelta is not reported", pairRoleServer)
		return ""
	}
	only := func(name, value string) {
		if name == "serverFabricErrorDelta" {
			emit(name, value)
		}
	}
	prefixed := func(format string, args ...any) {
		logf("fabric-soak: %s end: "+format, append([]any{pairRoleServer}, args...)...)
	}
	return FabricReport(DiffFabric(f.Before, f.After), true, only, prefixed)
}

// emitServerCounters reports, on the CLIENT's result, the server end's
// port-counter delta from its baseline to the client's last window. n/a, never
// zero, when the server could not be asked, read nothing, or a counter went
// backwards.
func emitServerCounters(c counterReport) {
	if !c.read || !c.clean {
		metric("serverLinkErrorEvents", "n/a")
		return
	}
	if !c.complete {
		// The server omits a counter it could not read or found pegged at its
		// ceiling (readPortCountersWithReasons), so a sum over what it sent
		// would be narrower than the metric claims. Withheld, as on this end.
		metric("serverLinkErrorEvents", "n/a")
		logf("fabric-soak: only %d of %d server port counters were usable on every rail, so serverLinkErrorEvents is not reported",
			c.readCount, len(countersOfInterest))
		return
	}
	metric("serverLinkErrorEvents", strconv.FormatInt(c.rails.total(), 10))
	metric("serverFabricRailsRead", strconv.Itoa(len(c.rails)))
	for _, rail := range sortedRails(c.rails) {
		for name, v := range c.rails[rail] {
			logf("fabric-soak: server %s %s delta %d", rail, name, v)
		}
	}
}

// logServerCounters is the server's own log of its delta over its whole life:
// evidence in its pod log, not a metric (see runServer).
func logServerCounters(before, after railCounters) {
	rails, clean, read := railDelta(before, after)
	switch {
	case !read:
		logf("fabric-soak: server read no port counters")
	case !clean:
		logf("fabric-soak: a server port counter went backwards or disappeared — the port was reset mid-soak")
	default:
		logf("fabric-soak: server port error counters moved %d over its life", rails.total())
		for _, rail := range sortedRails(rails) {
			for name, v := range rails[rail] {
				logf("fabric-soak: server %s %s delta %d", rail, name, v)
			}
		}
	}
}

func sortedRails(r railCounters) []string {
	out := make([]string, 0, len(r))
	for k := range r {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// counterReport is the port-counter delta, and whether it is trustworthy.
type counterReport struct {
	// rails is the delta of every rail that was ACTIVE and readable at the
	// baseline, not only the rail carrying the soak.
	rails railCounters
	// clean is false when a counter went BACKWARDS, which means the port was
	// reset mid-soak.
	clean bool
	// read is false when no counter could be read at all — no sysfs mount.
	read bool
	// complete is false when any counter of interest was unreadable or pegged
	// at either end. The sum would then cover fewer counters than its name
	// claims, so it is withheld rather than reported.
	complete bool
	// readCount is how many counters of interest were usable at both ends.
	readCount int
}

// emit prints the cumulative figures.
//
// Called periodically during the soak and once at the end. Every emission is
// complete rather than incremental, because the parser is last-occurrence-wins:
// a partial log then still yields a coherent set rather than a mixture of two
// windows.
func emit(s *soak, rot *rotation, c *counterReport, partial bool) {
	metric("soakIterations", strconv.Itoa(s.iterations()))
	metric("soakFailedIterations", strconv.Itoa(s.failures()))
	metric("soakConnectRetries", strconv.Itoa(s.connectRetries))
	metric("soakConnectFailures", strconv.Itoa(s.connectFailures))

	if st, ok := s.stats(); ok {
		metric("minBandwidthGbps", trim(st.min))
		metric("meanBandwidthGbps", trim(st.mean))
		metric("peakBandwidthGbps", trim(st.max))
		metric("bandwidthStdDevGbps", trim(st.stddev))
		metric("p1BandwidthGbps", trim(st.p1))
	}
	emitRotation(s, rot)

	if c == nil {
		// A periodic emission takes no counter reading: differencing against a
		// mid-run snapshot would report a delta for a window that has not
		// finished, and the final emission replaces this anyway.
		return
	}
	metric("linkErrorCountersRead", strconv.Itoa(c.readCount))
	switch {
	case !c.read:
		// Nothing was read, so nothing is declared. NOT a zero: an unread
		// counter reported as zero is a fabric certified by a file nobody
		// opened. `n/a` says the runner looked and found nothing to read.
		metric("linkErrorEvents", "n/a")
	case !c.complete:
		// Some counters were read and some were not. A partial sum is a
		// narrower claim than linkErrorEvents makes, and a zero from it would
		// certify a link on the counters that happened to exist. The reasons
		// were logged when the counters were read.
		metric("linkErrorEvents", "n/a")
		logf("fabric-soak: only %d of %d port counters were usable, so linkErrorEvents is not reported",
			c.readCount, len(countersOfInterest))
	case !c.clean:
		// A counter went backwards: the port was reset during the soak, so no
		// delta over the window exists to report.
		metric("linkErrorEvents", "n/a")
		logf("fabric-soak: a port counter decreased — the port was reset mid-soak, so the " +
			"error delta over this window cannot be computed")
	default:
		metric("linkErrorEvents", strconv.FormatInt(c.rails.total(), 10))
		metric("fabricRailsRead", strconv.Itoa(len(c.rails)))
		for _, rail := range sortedRails(c.rails) {
			// Evidence, so the single number above can be explained and a
			// repair can be sent to the right port. Counter names are the
			// kernel's own, echoed rather than renamed.
			for name, v := range c.rails[rail] {
				logf("fabric-soak: %s %s delta %d", rail, name, v)
			}
		}
	}
	_ = partial
	writeDevlog(os.Stdout, s.devlogArtifact(c)) // #755: after the final figures, once
}

func trim(v float64) string { return strconv.FormatFloat(v, 'f', 2, 64) }

// runWindow is one iteration of traffic.
// windowConnectAttempts and windowConnectBackoff bound the retry that closes
// the restart race described on soak.connectRetries.
//
// BOUNDED IS THE WHOLE POINT. The gap this covers is one exec of ib_write_bw —
// milliseconds — so a handful of short attempts closes it, while a server that
// is genuinely gone still exhausts them and still fails the window. An unbounded
// retry would turn "the peer never came back" into a window that waits forever,
// which is the failure this runner exists to catch, laundered into patience.
// The whole budget is ~1.25s against a window measured in tens of seconds, and
// it is only ever spent on an attempt that was refused immediately.
const (
	windowConnectAttempts = 6
	windowConnectBackoff  = 250 * time.Millisecond
)

// runWindow runs one window, retrying only a REFUSED CONTROL CONNECTION.
//
// It returns how many attempts were retried so the caller can meter them: a
// soak quietly retrying half its windows is a fact about the fleet, and a fix
// that hid it would be the same mistake as the message it replaces. Any other
// failure is returned on the first attempt, untouched — a window that opened
// its connection and then failed is evidence about the link, and retrying it
// would launder a fabric fault into a pass.
func runWindow(p rdmaPort, peerHost string, seconds, messageBytes, qps int) (string, int, error) {
	var (
		out string
		err error
	)
	for attempt := 0; attempt < windowConnectAttempts; attempt++ {
		if attempt > 0 {
			time.Sleep(windowConnectBackoff)
		}
		out, err = runWindowOnce(p, peerHost, seconds, messageBytes, qps)
		if err == nil || !connectRefused(out) {
			return out, attempt, err
		}
	}
	return out, windowConnectAttempts - 1, err
}

// connectRefused reports whether ib_write_bw never reached the server's control
// port, read from its own output.
//
// Both spellings are matched because perftest prints them together and either
// alone has been observed leading: "Couldn't connect to <host>:<port>" names the
// peer, and "Unable to init the socket connection" is the generic follow-on.
func connectRefused(out string) bool {
	return strings.Contains(out, "Couldn't connect to") ||
		strings.Contains(out, "Unable to init the socket connection")
}

func runWindowOnce(p rdmaPort, peerHost string, seconds, messageBytes, qps int) (string, error) {
	cmd := exec.Command(perftestBin, clientArgs(p, peerHost, seconds, messageBytes, qps)...)
	var sb strings.Builder
	// stderr is CAPTURED AS WELL AS FORWARDED. perftest reports a refused
	// control connection on stderr, and this runner has to read it to tell that
	// case apart from a fabric fault; forwarding keeps it in the pod log, where
	// it is what a human reads when a window fails for some reason nothing here
	// anticipated.
	cmd.Stdout = &sb
	cmd.Stderr = io.MultiWriter(os.Stderr, &sb)

	if err := cmd.Start(); err != nil {
		return "", err
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()

	select {
	case err := <-done:
		return sb.String(), err
	case <-time.After(time.Duration(seconds+windowGraceSeconds) * time.Second):
		_ = cmd.Process.Kill()
		return sb.String(), fmt.Errorf("window did not finish within %ds", seconds+windowGraceSeconds)
	}
}

// windowGraceSeconds is how long a window may overrun before it is killed and
// counted as failed. A window that hangs is exactly the flap this runner exists
// to catch, so it must be bounded rather than allowed to consume the soak.
const windowGraceSeconds = 30

func serverArgs(p rdmaPort, messageBytes, qps int) []string {
	a := []string{"-d", p.Device, "-i", strconv.Itoa(p.Port), "--report_gbits", "-F",
		"-s", strconv.Itoa(messageBytes), "-q", strconv.Itoa(qps)}
	if p.GIDIndex >= 0 {
		a = append(a, "-x", strconv.Itoa(p.GIDIndex))
	}
	return a
}

func clientArgs(p rdmaPort, peerHost string, seconds, messageBytes, qps int) []string {
	a := []string{
		"-d", p.Device,
		"-i", strconv.Itoa(p.Port),
		"--report_gbits",
		"-D", strconv.Itoa(seconds),
		"-s", strconv.Itoa(messageBytes),
		"-q", strconv.Itoa(qps),
		"-F",
	}
	if p.GIDIndex >= 0 {
		a = append(a, "-x", strconv.Itoa(p.GIDIndex))
	}
	return append(a, peerHost)
}

// watchKernelLog opens the shared kernel-log watch at the tail of
// BURNIN_KMSG_PATH (default /dev/kmsg) and returns the function that drains it
// and publishes the window's counters through set. When the log cannot be read
// the counters are absent and xid_source says why, which fails a gate on them
// closed.
func watchKernelLog(set func(key, value string)) func() {
	path := envOr("BURNIN_KMSG_PATH", "/dev/kmsg")
	w, openErr := kmwStart(path, kmwOptionsFromEnv())
	return func() {
		var drainErr error
		if w != nil {
			drainErr = w.Drain()
			defer w.Close()
		}
		kmwEmit(set, path, w, openErr, drainErr)
	}
}
