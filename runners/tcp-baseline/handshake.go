// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package main

import (
	"bufio"
	"errors"
	"fmt"
	"net"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
)

// The accept-then-classify handshake — see #482.
//
// guardPath (in main.go) classifies a POD's own route to its peer, and that
// works for the client: it has a resolvable BURNIN_PEER_HOST from the moment
// it starts. It does not work for the server, structurally: at Pair scope the
// operator does not create the client pod — and so its DNS record does not
// exist — until the server is Ready, so the server's peer is a name with
// nothing behind it at the point it would need to classify anything.
//
// What the server CAN do is wait for its real peer to connect and read which
// of its OWN interfaces that connection actually landed on — a fact the
// kernel can only hand over once a connection exists. nccl's server already
// relies on the identical move for the identical structural reason (see
// rendezvous.go there: "learns its peer from the accepted connection").
//
// guardHello is what tells a real client apart from Kubernetes' own
// readinessProbe, which the guard port must also tolerate: a tcpSocket probe
// only opens and closes a connection, it never speaks. Anything that is not
// exactly this line is treated as a probe (or noise) and ignored, and the
// listener goes back to accepting rather than spending its one real
// classification on it.
const guardHello = "HELLO"

// guardVerdict is what a client learns from the handshake: whether to
// proceed, and — when not — the server's own reason, so a refusal here reads
// as the guard decision it is rather than as a listener that never appeared.
type guardVerdict struct {
	ok     bool
	skip   bool // meaningful only when !ok: Skip vs Error
	reason string
}

// serveGuard binds guardPort immediately, before anything else — this is what
// the server's readinessProbe now names, precisely so the operator can create
// the client pod before iperf3 has anything to say. iperf3's own port does
// not open until this returns an OK verdict.
//
// It accepts connections until a real client speaks guardHello, classifies
// the path using THAT connection's own local address (or the operator's
// TCP_BASELINE_INTERFACE override, unchanged from before #482), answers the
// client with the verdict, and returns it so the caller can start iperf3 or
// refuse. Every non-hello connection — a health probe, or a stray connect —
// is closed and ignored rather than treated as the peer; only a real hello
// can end the wait, which is what keeps a probe from being able to consume
// the classification that decides whether iperf3 starts at all.
//
// After an OK verdict the port stays open and keeps answering hellos until
// the returned stop function is called, so a retried client finds the guard
// as well as iperf3 (#237). The caller defers stop.
func serveGuard(guardPort int, within time.Duration) (guardResult, func(), error) {
	route, err := os.ReadFile("/proc/net/route")
	if err != nil {
		return guardResult{}, func() {}, fmt.Errorf("could not read /proc/net/route (%v), so the management-path guard "+
			"cannot run. This image is Linux-only and needs the host network namespace; a burn-in must never "+
			"saturate the interface the cluster is managed through, so it refuses rather than guesses", err)
	}
	mgmt := defaultRouteIface(string(route))

	// Established once, up front — see netnsKind (#285). The routing table
	// above describes whatever namespace we are in, and in a pod that is the
	// pod's.
	ns, selfNS := hostNetns()
	if selfNS != "" {
		metric("tcpNetNamespace", selfNS)
	}

	// The author's own override, unchanged in spirit from before #482: still
	// judged more harshly on a management-interface match (see
	// classifyRoute), and now also skips waiting on the connection's own
	// address to know which interface to classify — but the handshake still
	// happens, so the client always has exactly one thing to wait for
	// regardless of which way the server reached its answer.
	explicit := strings.TrimSpace(os.Getenv("TCP_BASELINE_INTERFACE"))

	return runGuardListener(guardPort, within, explicit, mgmt, ns)
}

// runGuardListener is serveGuard's socket loop, taking what serveGuard would
// otherwise read from /proc/net/route and /proc/self,1/ns/net as plain
// parameters instead. That is what keeps it testable on a laptop: this image
// is Linux-only and /proc/net/route does not exist on the machine most of
// these tests run on, the same reason classifyRoute (mgmtguard.go) takes its
// inputs rather than reading them.
//
// It returns the FIRST real client's verdict. When that verdict lets iperf3
// start, the guard port does not close with it: the listener keeps answering
// hellos for the server's lifetime (see keepServingGuard), and the returned
// stop function closes it. On any other outcome the port is already closed
// and stop is a no-op.
func runGuardListener(guardPort int, within time.Duration, explicit, mgmt string,
	ns netnsKind) (guardResult, func(), error) {
	noop := func() {}
	//nolint:gosec // the peer pod reaches this over the pod network; there is no single interface to bind
	ln, err := net.Listen("tcp", fmt.Sprintf(":%d", guardPort))
	if err != nil {
		return guardResult{}, noop, fmt.Errorf("could not bind the guard rendezvous port :%d (%v): the "+
			"accept-then-classify handshake needs it to learn which interface the peer actually reaches "+
			"this node through", guardPort, err)
	}

	result, err := awaitFirstHello(ln, guardPort, within, explicit, mgmt, ns)
	if err != nil || result.decision != routeOK {
		_ = ln.Close()
		return result, noop, err
	}

	done := make(chan struct{})
	go func() {
		defer close(done)
		keepServingGuard(ln, explicit, mgmt, ns)
	}()
	var once sync.Once
	stop := func() {
		once.Do(func() {
			_ = ln.Close()
			<-done
		})
	}
	return result, stop, nil
}

// awaitFirstHello accepts until a real client speaks guardHello or the
// deadline passes, and answers that client with the verdict.
func awaitFirstHello(ln net.Listener, guardPort int, within time.Duration, explicit, mgmt string,
	ns netnsKind) (guardResult, error) {
	deadline := time.Now().Add(within)
	for {
		remaining := time.Until(deadline)
		if remaining <= 0 {
			return guardResult{}, fmt.Errorf("no client completed the guard handshake on :%d within %s — "+
				"the guard cannot classify a path with no peer, and refuses rather than binding blind",
				guardPort, within)
		}
		if tl, ok := ln.(*net.TCPListener); ok {
			_ = tl.SetDeadline(time.Now().Add(remaining))
		}
		conn, aerr := ln.Accept()
		if aerr != nil {
			if ne, ok := aerr.(net.Error); ok && ne.Timeout() {
				continue // re-check the overall deadline above
			}
			return guardResult{}, fmt.Errorf("accepting on the guard port :%d: %w", guardPort, aerr)
		}

		local, isHello := readHello(conn)
		if !isHello {
			_ = conn.Close()
			continue // a health probe or stray connection; keep waiting for the real peer
		}

		result := classifyHandshake(local, explicit, hostIfaces(), mgmt, ns)

		// Recorded on every path, including the refusals: the guard's
		// decision is only auditable if the interfaces are in the result.
		if result.iface != "" {
			metric("tcpTestInterface", result.iface)
		}
		if result.mgmtIface != "" {
			metric("tcpMgmtInterface", result.mgmtIface)
		}

		respondGuard(conn, result)
		_ = conn.Close()
		return result, nil
	}
}

// keepServingGuard answers every later hello until the listener is closed.
//
// A client is retried on its own — a restarted client pod, or an operator
// retry against a server that is still up — and each retry starts with the
// handshake. When the guard port closed after its first client, that retry
// was refused at the guard while iperf3 sat listening behind it, and the
// client reported Error after its whole wait (#237). Closing it also made the
// server's readinessProbe, which names this port, fail for the rest of the
// run.
//
// Each later hello is classified afresh from ITS OWN connection, by the same
// rule as the first, so a retry that arrives over the management interface is
// still refused even though an earlier client was allowed. Metrics are not
// re-recorded: the run's record describes the path the first verdict judged.
func keepServingGuard(ln net.Listener, explicit, mgmt string, ns netnsKind) {
	if tl, ok := ln.(*net.TCPListener); ok {
		_ = tl.SetDeadline(time.Time{}) // the first wait's deadline no longer applies
	}
	var wg sync.WaitGroup
	defer wg.Wait()
	for {
		conn, err := ln.Accept()
		if err != nil {
			if errors.Is(err, net.ErrClosed) {
				return
			}
			if ne, ok := err.(net.Error); ok && ne.Timeout() {
				continue
			}
			logf("tcp-baseline: guard port stopped accepting: %v", err)
			return
		}
		// One connection at a time would let a silent stray connection hold
		// a real retry behind readHello's deadline.
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer func() { _ = conn.Close() }()
			local, isHello := readHello(conn)
			if !isHello {
				return
			}
			result := classifyHandshake(local, explicit, hostIfaces(), mgmt, ns)
			logf("tcp-baseline: guard answered a later client from %s: %s",
				conn.RemoteAddr(), decisionWord(result.decision))
			respondGuard(conn, result)
		}()
	}
}

// decisionWord is the wire word respondGuard uses, for logs.
func decisionWord(d routeDecision) string {
	switch d {
	case routeIsManagement:
		return "SKIP"
	case routeUnknown:
		return "ERROR"
	default:
		return "OK"
	}
}

// classifyHandshake turns an accepted connection's own local address (or the
// operator's explicit override) into a guard decision, by the same rule
// classifyRoute already applies to a client's route lookup — see
// mgmtguard.go. Factored out so the decision is testable the way every other
// rule in this guard is: synchronously, against inputs a test controls
// entirely, rather than only through a real accepted socket.
func classifyHandshake(local *net.TCPAddr, explicit string, ifaces []hostIface, mgmt string, ns netnsKind) guardResult {
	var peerIface string
	switch {
	case explicit != "":
		peerIface = explicit
	case local != nil:
		peerIface = ifaceOwning(local.IP, ifaces)
	}
	return classifyRoute(peerIface, mgmt, explicit != "", ns)
}

// readHello reads exactly one line with a short deadline and reports whether
// it was the client's hello, along with the local address the connection
// arrived on — the fact the whole handshake exists to obtain. A probe that
// connects and disconnects without sending anything, or any unrecognised
// line, comes back false: it was seen, but it was not the peer.
func readHello(conn net.Conn) (*net.TCPAddr, bool) {
	_ = conn.SetReadDeadline(time.Now().Add(10 * time.Second))
	line, err := bufio.NewReader(conn).ReadString('\n')
	if err != nil || strings.TrimSpace(line) != guardHello {
		return nil, false
	}
	local, _ := conn.LocalAddr().(*net.TCPAddr)
	return local, true
}

// respondGuard writes the verdict a dialGuard call on the other end reads.
func respondGuard(conn net.Conn, result guardResult) {
	_ = conn.SetWriteDeadline(time.Now().Add(10 * time.Second))
	switch result.decision {
	case routeIsManagement:
		fmt.Fprintf(conn, "SKIP:%s\n", result.reason)
	case routeUnknown:
		fmt.Fprintf(conn, "ERROR:%s\n", result.reason)
	default:
		fmt.Fprintln(conn, "OK")
	}
}

// dialGuard is the client side: say hello, retry across the ordering gap the
// server's own pod-creation dependency should already close (the operator
// will not create this pod until the server's guard port is bound and Ready
// — but a retry costs nothing and removes the assumption, the same way
// waitForListener does not trust iperf3's own start-up ordering below), and
// read what the server decided about ITS OWN path — the half of the guard
// this client cannot establish any other way.
func dialGuard(peers *peerAllowlist, host string, guardPort int, within time.Duration) (guardVerdict, error) {
	deadline := time.Now().Add(within)
	addr := net.JoinHostPort(host, strconv.Itoa(guardPort))

	var lastErr error
	for attempt := 1; ; attempt++ {
		v, err := tryGuardHandshake(peers, host, guardPort)
		if errors.Is(err, errPeerRefused) {
			return guardVerdict{}, err
		}
		if err == nil {
			if attempt > 1 {
				logf("tcp-baseline: guard handshake with %s succeeded after %d attempt(s)", addr, attempt)
			}
			return v, nil
		}
		lastErr = err
		if time.Now().After(deadline) {
			return guardVerdict{}, lastErr
		}
		time.Sleep(time.Second)
	}
}

func tryGuardHandshake(peers *peerAllowlist, host string, guardPort int) (guardVerdict, error) {
	conn, err := peers.dial("tcp", host, guardPort, 5*time.Second)
	if err != nil {
		return guardVerdict{}, err
	}
	defer func() { _ = conn.Close() }()

	_ = conn.SetDeadline(time.Now().Add(15 * time.Second))
	if _, err := fmt.Fprintf(conn, "%s\n", guardHello); err != nil {
		return guardVerdict{}, fmt.Errorf("sending the guard hello: %w", err)
	}
	line, err := bufio.NewReader(conn).ReadString('\n')
	if err != nil {
		return guardVerdict{}, fmt.Errorf("reading the guard verdict: %w", err)
	}
	return parseGuardLine(line)
}

// parseGuardLine reads the one line respondGuard writes. Factored out from
// tryGuardHandshake so a test can verify the wire format round-trips through
// the SAME parser the real client uses, rather than a reimplementation of it.
func parseGuardLine(line string) (guardVerdict, error) {
	line = strings.TrimSpace(line)
	switch {
	case line == "OK":
		return guardVerdict{ok: true}, nil
	case strings.HasPrefix(line, "SKIP:"):
		return guardVerdict{skip: true, reason: strings.TrimPrefix(line, "SKIP:")}, nil
	case strings.HasPrefix(line, "ERROR:"):
		return guardVerdict{reason: strings.TrimPrefix(line, "ERROR:")}, nil
	default:
		return guardVerdict{}, fmt.Errorf("unrecognised guard verdict %q", line)
	}
}
