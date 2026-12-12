// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

// Command tcp-baseline measures plain TCP throughput between two nodes.
//
// It exists to answer the question that always follows an RDMA failure: is the
// FABRIC broken, or is this node's networking broken in general? The RDMA
// runners need /dev/infiniband, memlock headroom and a working verbs stack, and
// if any of that is misconfigured they report a fabric fault that is really a
// configuration fault. A plain TCP test between the same two nodes separates
// those cases in seconds.
//
// It is deliberately vendor-free and accelerator-free: no CUDA, no ROCm, no
// verbs. It builds and runs on any node in any fleet, including one with no
// accelerator at all, which makes it the natural first test in a profile and
// the natural sanity check when something else fails.
//
// Contract:
//
//	exit 0                                  the path was measured
//	exit 1                                  a threshold-free failure: iperf3 itself reported one
//	exit 2  TCP_BASELINE_SKIP: <reason>     the test does not apply to this node
//	exit 3  TCP_BASELINE_ERROR: <reason>    machinery, including the guard failing closed
//
// Rendezvous is the ordinary Pair contract — BURNIN_ROLE, BURNIN_PEER_HOST — so
// one image is the server on one node and the client on the other, and it never
// learns anything about Kubernetes.
package main

import (
	"encoding/json"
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

	roleServer = "server"
	roleClient = "client"

	// defaultPort is iperf3's own default.
	defaultPort = 5201

	// defaultGuardPort is the accept-then-classify rendezvous — see #482. It is
	// bound BEFORE anything else, unconditionally, which is what the server's
	// readinessProbe now names: iperf3's own port does not open until the
	// guard has a verdict, and the operator will not create the client pod
	// until the server is Ready, so the probe cannot point at 5201 without
	// deadlocking the pair against itself.
	defaultGuardPort = 5202
)

// iperfVersion is stamped by the Dockerfile from IPERF_REF, so a result can be
// traced to the tool that produced it without inspecting the image.
var iperfVersion = "unknown"

func main() { os.Exit(run()) }

// fin prints the declared marker for a non-pass outcome and returns the code.
//
// The marker is required, not decorative: an exit 2 WITHOUT a recognised
// *_SKIP marker is an Error by contract, precisely so that a runner which
// crashes into a 2 cannot be mistaken for one that declared itself
// inapplicable.
func fin(code int, format string, args ...any) int {
	msg := fmt.Sprintf(format, args...)
	switch code {
	case exitSkip:
		fmt.Printf("TCP_BASELINE_SKIP: %s\n", sanitize(msg))
	case exitError:
		fmt.Printf("TCP_BASELINE_ERROR: %s\n", sanitize(msg))
	case exitFail:
		fmt.Printf("TCP_BASELINE_FAIL: %s\n", sanitize(msg))
	}
	logf("%s", msg)
	return code
}

func run() int {
	role := strings.TrimSpace(os.Getenv("BURNIN_ROLE"))
	peerHost := strings.TrimSpace(os.Getenv("BURNIN_PEER_HOST"))
	peerNode := strings.TrimSpace(os.Getenv("BURNIN_PEER_NODE"))
	duration := envInt("BURNIN_DURATION_SECONDS", 30)
	port := envInt("TCP_BASELINE_PORT", defaultPort)

	// Group scope sets BURNIN_RANK and deliberately does NOT set BURNIN_ROLE.
	// Skipping rather than erroring: a profile may legitimately run this kind
	// at Pair scope elsewhere, and this pod simply is not that.
	if os.Getenv("BURNIN_RANK") != "" && role == "" {
		return fin(exitSkip, "BURNIN_RANK is set, so this is a Group execution; this runner speaks only "+
			"the Pair rendezvous (BURNIN_ROLE/BURNIN_PEER_HOST)")
	}
	if role == "" {
		return fin(exitSkip, "BURNIN_ROLE is not set, so this pod is not half of a Pair — a link test with "+
			"one end measures nothing")
	}
	if role != roleServer && role != roleClient {
		return fin(exitError, "BURNIN_ROLE=%q is neither %q nor %q", role, roleServer, roleClient)
	}
	if role == roleClient && peerHost == "" {
		return fin(exitError, "BURNIN_ROLE=client but BURNIN_PEER_HOST is empty — there is no peer to dial")
	}

	if _, err := exec.LookPath("iperf3"); err != nil {
		return fin(exitError, "iperf3 is not on PATH in this image: %v", err)
	}
	logf("tcp-baseline: iperf3 %s", iperfVersion)

	guardPort := envInt("TCP_BASELINE_GUARD_PORT", defaultGuardPort)

	if role == roleServer {
		// The server cannot classify its own path up front — see #482: at
		// Pair scope it starts before the client exists, so peerHost is a DNS
		// name that cannot resolve yet, and there is structurally nothing to
		// compare against the management interface. runServer resolves this
		// itself, from the client's own accept-then-classify handshake,
		// before iperf3 ever binds.
		return runServer(port, guardPort, duration, peerNode)
	}

	// The client CAN classify its own path immediately — it has a resolvable
	// peer from the moment it starts — so it still runs the ordinary
	// route-lookup guard for ITS OWN interface, unchanged. That protects the
	// client's management path; it says nothing about the server's, which is
	// what the handshake inside runClient establishes next.
	// Every dial this client makes — the route lookup, the guard handshake,
	// the listener wait — is held to the one peer the rendezvous scheduled.
	peers, err := newPeerAllowlist(peerHost)
	if err != nil {
		return fin(exitError, "BURNIN_PEER_HOST: %v", err)
	}
	if code, ok := guardPath(peers, peerHost); !ok {
		return code
	}
	return runClient(peers, peerHost, peerNode, port, guardPort, duration)
}

// guardPath runs the management-path guard for THIS pod's own route to the
// peer, and turns its decision into a contract outcome. Returns ok=false with
// the exit code when the run must not proceed.
//
// Client-only since #482: a server has no resolvable peer at the point it
// would need to run this, so its half of the guard is the accept-then-classify
// handshake in runServer instead.
func guardPath(peers *peerAllowlist, peerHost string) (int, bool) {
	route, err := os.ReadFile("/proc/net/route")
	if err != nil {
		return fin(exitError, "could not read /proc/net/route (%v), so the management-path guard cannot "+
			"run. This image is Linux-only and needs the host network namespace; a burn-in must never "+
			"saturate the interface the cluster is managed through, so it refuses rather than guesses", err), false
	}
	mgmt := defaultRouteIface(string(route))

	// An explicitly named interface is the author's own choice and is judged
	// more harshly than one the routing table picked — see classifyRoute.
	explicit := strings.TrimSpace(os.Getenv("TCP_BASELINE_INTERFACE"))
	testIface := explicit
	if testIface == "" && peerHost != "" {
		testIface, _ = ifaceForAddr(peers, peerHost, hostIfaces())
	}

	// Which network namespace this is, established positively where it can be.
	// The routing table above describes whatever namespace we are in, and in a
	// pod that is the pod's — see netnsKind (#285).
	selfNS, _ := os.Readlink("/proc/self/ns/net")
	pid1NS, _ := os.Readlink("/proc/1/ns/net")
	ns := netnsFromLinks(selfNS, pid1NS)
	if selfNS != "" {
		metric("tcpNetNamespace", selfNS)
	}

	result := classifyRoute(testIface, mgmt, explicit != "", ns)

	// Recorded on every path, including the refusals: the guard's decision is
	// only auditable if the interfaces are in the result.
	if result.iface != "" {
		metric("tcpTestInterface", result.iface)
	}
	if result.mgmtIface != "" {
		metric("tcpMgmtInterface", result.mgmtIface)
	}

	switch result.decision {
	case routeIsManagement:
		return fin(exitSkip, "%s", result.reason), false
	case routeUnknown:
		return fin(exitError, "%s", result.reason), false
	}
	return 0, true
}

// runServer runs the accept-then-classify handshake on guardPort, then either
// refuses (never starting iperf3 — no load crosses any interface) or starts
// iperf3 in server mode and waits.
//
// The server never decides the PAIR's verdict. It is torn down when the pair
// settles, which the operator does on the CLIENT's terminating — so once past
// the guard this deliberately runs until killed rather than exiting on its own
// after one connection. An iperf3 server that exits after the first test would
// leave a retrying client dialling a socket nobody is listening on.
func runServer(port, guardPort, duration int, peerNode string) int {
	logf("tcp-baseline: server guard on :%d, peer node %s", guardPort, peerNode)

	verdict, err := serveGuard(guardPort, time.Duration(connectWaitSeconds)*time.Second)
	if err != nil {
		return fin(exitError, "%v", err)
	}
	switch verdict.decision {
	case routeIsManagement:
		return fin(exitSkip, "%s", verdict.reason)
	case routeUnknown:
		return fin(exitError, "%s", verdict.reason)
	}

	logf("tcp-baseline: server on :%d, peer node %s", port, peerNode)

	// --one-off is NOT used, for the reason in the doc comment above.
	cmd := exec.Command("iperf3", "--server", "--port", strconv.Itoa(port))
	cmd.Stdout = os.Stderr // iperf3's server chatter is not our metrics stream
	cmd.Stderr = os.Stderr

	if err := cmd.Start(); err != nil {
		return fin(exitError, "starting the iperf3 server: %v", err)
	}

	// Outlive the client's window by a margin. If the client is still running
	// when this returns, the operator's own deadline is what ends the pair.
	timer := time.AfterFunc(time.Duration(duration+serverGraceSeconds)*time.Second, func() {
		_ = cmd.Process.Kill()
	})
	defer timer.Stop()

	err = cmd.Wait()
	// A killed server is the expected end of a healthy pair, not a failure.
	if err != nil && !strings.Contains(err.Error(), "signal:") {
		return fin(exitError, "the iperf3 server exited badly: %v", err)
	}
	logf("tcp-baseline: server finished")
	return exitPass
}

// serverGraceSeconds is how long the server outlives the client's declared
// window before killing itself, so a client that started late still finds a
// listener.
const serverGraceSeconds = 60

func runClient(peers *peerAllowlist, peerHost, peerNode string, port, guardPort, duration int) int {
	logf("tcp-baseline: client → %s:%d (node %s) for %ds", peerHost, port, peerNode, duration)

	// The handshake, before anything iperf3-shaped: the server cannot classify
	// its own path until a real peer exists to classify it FROM (#482), and
	// this is that peer's arrival. dialGuard retries across the same ordering
	// gap waitForListener already tolerates below.
	v, err := dialGuard(peers, peerHost, guardPort, time.Duration(connectWaitSeconds)*time.Second)
	if err != nil {
		return fin(exitError, "could not complete the management-path handshake with %s:%d (node %s): %v",
			peerHost, guardPort, peerNode, err)
	}
	if !v.ok {
		// The SERVER's own path was the problem, established the only way it
		// could be: from the connection this client just made. Relay its
		// verdict rather than let this client discover a vanished listener a
		// moment later and misreport a guard refusal as a fabric fault.
		if v.skip {
			return fin(exitSkip, "server (node %s) declared its path unsafe: %s", peerNode, v.reason)
		}
		return fin(exitError, "server (node %s) declared its path unsafe: %s", peerNode, v.reason)
	}

	// Wait for the server's listener before measuring anything.
	//
	// THIS is the retry, and it has to be here rather than in iperf3's own
	// flags: --connect-timeout bounds ONE attempt, and a connection to a port
	// nothing is listening on is refused immediately with an RST, so the
	// timeout never elapses and iperf3 exits at once. Without this loop a
	// client that starts before its server dies instantly with "unable to
	// connect" — the exact failure mode this design exists to avoid, and one
	// that reads to an operator like a fabric fault.
	//
	// Start ordering is not guaranteed on either dispatcher: in a cluster the
	// operator gates on the server pod being Ready, which without a
	// readinessProbe only means the container started, and on bare metal the
	// ordering is whatever a human or a script did.
	if err := waitForListener(peers, peerHost, port, time.Duration(connectWaitSeconds)*time.Second); err != nil {
		return fin(exitError, "no listener on %s:%d after %ds (node %s): %v — the server end never came up, "+
			"which is a statement about this run and not about the link",
			peerHost, port, connectWaitSeconds, peerNode, err)
	}

	streams, why := chooseStreams(peers, peerHost)
	logf("tcp-baseline: %d parallel stream(s) (%s)", streams, why)

	out, err := runIperf(peerHost, port, duration, streams)
	if len(out) > 0 {
		// Echoed to stderr so a failure is diagnosable from pod logs without
		// re-running anything, and never to stdout, where it would be parsed
		// as metrics.
		logf("---- iperf3 json ----\n%s\n---- end ----", oneLine(out))
	}
	if err != nil {
		return fin(exitError, "iperf3 did not complete against %s (node %s): %v — "+
			"a connection error here is a statement about this run, not about the link", peerHost, peerNode, err)
	}

	res, perr := parseIperf(out)
	if perr != nil {
		return fin(exitError, "could not read iperf3's output: %v", perr)
	}
	if res.Error != "" {
		// iperf3 reports its own errors in the JSON. Machinery, not hardware:
		// "unable to connect" is not evidence about a cable.
		return fin(exitError, "iperf3 reported: %s", res.Error)
	}

	// The metrics, whatever the verdict. A number is worth recording even when
	// the run is about to fail, because the number is what explains it.
	metric("tcpThroughputGbps", trim(res.ThroughputGbps))
	metric("tcpRetransmits", strconv.Itoa(res.Retransmits))
	metric("tcpStreams", strconv.Itoa(streams))
	// The rate is the figure a gate belongs on at 100G and above, where a
	// healthy path still retransmits a little. Omitted, never zero, when
	// iperf3 reported no byte count to divide by.
	if rate, ok := res.retransmitRate(); ok {
		metric("tcpRetransmitRate", trim(rate))
	}
	// One stream has no spread; n/a says the runner looked and there was
	// nothing to compare, which is not the same as perfectly even.
	if pct, ok := res.streamImbalancePct(); ok {
		metric("tcpStreamImbalancePct", trim(pct))
	} else {
		metric("tcpStreamImbalancePct", "n/a")
	}
	if res.HasRTT {
		metric("tcpRttUs", trim(res.MeanRttUs))
	}
	metric("elapsedS", trim(res.Seconds))

	if res.ThroughputGbps <= 0 {
		return fin(exitFail, "iperf3 completed but measured no throughput to %s (node %s)", peerHost, peerNode)
	}

	logf("tcp-baseline: %.3f Gbps, %d retransmits", res.ThroughputGbps, res.Retransmits)
	return exitPass
}

func runIperf(peerHost string, port, duration, streams int) (string, error) {
	args := []string{
		"--client", peerHost,
		"--port", strconv.Itoa(port),
		"--time", strconv.Itoa(duration),
		"--parallel", strconv.Itoa(streams),
		"--json",
		// Bounds the connection attempt itself. The RETRY that lets a client
		// survive starting first is waitForListener, above — see the note
		// there for why a flag cannot do that job.
		"--connect-timeout", strconv.Itoa(connectTimeoutMs),
	}
	cmd := exec.Command("iperf3", args...)
	var sb strings.Builder
	cmd.Stdout = &sb
	cmd.Stderr = os.Stderr

	// Bounded well beyond the declared window; the operator's deadline is the
	// real backstop.
	done := make(chan error, 1)
	if err := cmd.Start(); err != nil {
		return "", err
	}
	go func() { done <- cmd.Wait() }()

	select {
	case err := <-done:
		return sb.String(), err
	case <-time.After(time.Duration(duration+serverGraceSeconds) * time.Second):
		_ = cmd.Process.Kill()
		return sb.String(), fmt.Errorf("iperf3 did not finish within %ds", duration+serverGraceSeconds)
	}
}

// connectTimeoutMs bounds one connection attempt.
const connectTimeoutMs = 30000

// connectWaitSeconds is how long a client waits for its server's listener.
//
// Generous on purpose. The cost of waiting too long is a slower run; the cost
// of waiting too briefly is a healthy link recorded as unreachable, and this
// runner exists precisely to stop people misreading connection failures as
// fabric faults.
const connectWaitSeconds = 120

// waitForListener polls until the peer accepts a TCP connection.
//
// A dial and an immediate close: it proves a listener is bound without sending
// anything iperf3 would have to interpret. The polling interval is short
// because the wait is usually near-zero — the server is normally already up,
// and this loop is here for the case where it is not. A host that is not the
// scheduled peer is refused at once rather than polled.
func waitForListener(peers *peerAllowlist, host string, port int, within time.Duration) error {
	deadline := time.Now().Add(within)
	addr := net.JoinHostPort(host, strconv.Itoa(port))

	var last error
	for attempt := 1; ; attempt++ {
		conn, err := peers.dial("tcp", host, port, 5*time.Second)
		if errors.Is(err, errPeerRefused) {
			return err
		}
		if err == nil {
			_ = conn.Close()
			if attempt > 1 {
				logf("tcp-baseline: listener on %s appeared after %d attempt(s)", addr, attempt)
			}
			return nil
		}
		last = err
		if time.Now().After(deadline) {
			return last
		}
		time.Sleep(time.Second)
	}
}

// iperfResult is the part of iperf3's JSON this runner reads.
type iperfResult struct {
	ThroughputGbps float64
	Retransmits    int
	MeanRttUs      float64
	HasRTT         bool
	Seconds        float64
	Error          string

	// Bytes is what the sender put on the wire, the denominator of the
	// retransmit rate. Zero means iperf3 did not say.
	Bytes float64
	// StreamGbps is each stream's own sender rate, in iperf3's order.
	StreamGbps []float64
}

// retransmitRate is retransmitted segments per gigabyte sent. A rate rather
// than a count because a count grows with the length of the test and the
// speed of the link: a healthy 400G path moves tens of gigabytes a second and
// is entitled to a handful of retransmits that a 10G path would never see.
func (r iperfResult) retransmitRate() (float64, bool) {
	if r.Bytes <= 0 {
		return 0, false
	}
	return float64(r.Retransmits) / (r.Bytes / 1e9), true
}

// streamImbalancePct is (fastest - slowest) / fastest x 100 across the
// parallel streams. A path that RSS or a bonded hash steers unevenly shows up
// here while the sum still looks healthy. Not defined for fewer than two
// streams.
func (r iperfResult) streamImbalancePct() (float64, bool) {
	if len(r.StreamGbps) < 2 {
		return 0, false
	}
	lo, hi := r.StreamGbps[0], r.StreamGbps[0]
	for _, v := range r.StreamGbps {
		lo, hi = math.Min(lo, v), math.Max(hi, v)
	}
	if hi <= 0 {
		return 0, false
	}
	return (hi - lo) / hi * 100, true
}

const (
	// maxStreams is iperf3's own ceiling on --parallel.
	maxStreams = 128
	// autoStreamsCeiling bounds the sizing so a 800G link does not open a
	// hundred sockets on a host that cannot schedule them.
	autoStreamsCeiling = 16
	// unknownSpeedStreams is used when the link speed cannot be read: more
	// than one, because a single stream is the false-fail this exists to
	// avoid, and few enough to be harmless on a slow link.
	unknownSpeedStreams = 4
	// mbpsPerStream is how much of the link one stream is expected to fill.
	mbpsPerStream = 25000
)

// streamsForLink sizes the stream count to the link: one per 25G, between 1
// and autoStreamsCeiling. speedMbps <= 0 is an unreadable speed (sysfs reports
// -1 for a link that is down or a virtual device).
func streamsForLink(speedMbps int) int {
	if speedMbps <= 0 {
		return unknownSpeedStreams
	}
	n := (speedMbps + mbpsPerStream - 1) / mbpsPerStream
	if n < 1 {
		n = 1
	}
	if n > autoStreamsCeiling {
		n = autoStreamsCeiling
	}
	return n
}

// linkSpeedMbps reads /sys/class/net/<iface>/speed under root; 0 when unreadable.
func linkSpeedMbps(root, iface string) int {
	if iface == "" {
		return 0
	}
	raw, err := os.ReadFile(filepath.Join(root, "sys", "class", "net", iface, "speed"))
	if err != nil {
		return 0
	}
	v, err := strconv.Atoi(strings.TrimSpace(string(raw)))
	if err != nil || v <= 0 {
		return 0
	}
	return v
}

// chooseStreams returns the stream count and the reason, for the log.
// TCP_BASELINE_STREAMS wins when set to a valid count.
func chooseStreams(peers *peerAllowlist, peerHost string) (int, string) {
	if n := envInt("TCP_BASELINE_STREAMS", 0); n > 0 {
		if n > maxStreams {
			n = maxStreams
		}
		return n, "TCP_BASELINE_STREAMS"
	}
	iface := strings.TrimSpace(os.Getenv("TCP_BASELINE_INTERFACE"))
	if iface == "" {
		iface, _ = ifaceForAddr(peers, peerHost, hostIfaces())
	}
	speed := linkSpeedMbps("/", iface)
	if speed == 0 {
		return unknownSpeedStreams, fmt.Sprintf("link speed of %q unreadable", iface)
	}
	return streamsForLink(speed), fmt.Sprintf("%s runs at %d Mb/s", iface, speed)
}

// parseIperf reads iperf3's --json output.
//
// The SENDER's summary is the measurement, because retransmits and RTT are
// properties the sending stack observes and the receiver cannot report. Falling
// back to the receiver for throughput alone would produce a result whose three
// numbers came from two different ends.
func parseIperf(raw string) (iperfResult, error) {
	var doc struct {
		Error string `json:"error"`
		End   struct {
			SumSent struct {
				Bits    float64 `json:"bits_per_second"`
				Bytes   float64 `json:"bytes"`
				Retrans *int    `json:"retransmits"`
				Seconds float64 `json:"seconds"`
			} `json:"sum_sent"`
			Streams []struct {
				Sender struct {
					Bits    *float64 `json:"bits_per_second"`
					MeanRtt *float64 `json:"mean_rtt"`
				} `json:"sender"`
			} `json:"streams"`
		} `json:"end"`
	}
	if err := json.Unmarshal([]byte(strings.TrimSpace(raw)), &doc); err != nil {
		return iperfResult{}, fmt.Errorf("not iperf3 JSON: %w", err)
	}
	if doc.Error != "" {
		return iperfResult{Error: doc.Error}, nil
	}

	res := iperfResult{
		ThroughputGbps: doc.End.SumSent.Bits / 1e9,
		Seconds:        doc.End.SumSent.Seconds,
		Bytes:          doc.End.SumSent.Bytes,
	}
	if doc.End.SumSent.Retrans != nil {
		res.Retransmits = *doc.End.SumSent.Retrans
	}
	// mean_rtt is absent on platforms without TCP_INFO. Omitted rather than
	// reported as zero: a zero RTT is a measurement nobody took, and a gate on
	// it would certify a path this runner never timed.
	var rttSum float64
	var rttN int
	for _, s := range doc.End.Streams {
		if s.Sender.Bits != nil {
			res.StreamGbps = append(res.StreamGbps, *s.Sender.Bits/1e9)
		}
		if s.Sender.MeanRtt != nil {
			// iperf3 reports mean_rtt in microseconds already.
			rttSum += *s.Sender.MeanRtt
			rttN++
		}
	}
	if rttN > 0 {
		res.MeanRttUs = rttSum / float64(rttN)
		res.HasRTT = true
	}
	return res, nil
}

func trim(v float64) string { return strconv.FormatFloat(v, 'f', -1, 64) }

func oneLine(s string) string {
	return strings.TrimSpace(strings.ReplaceAll(s, "\n", " "))
}
