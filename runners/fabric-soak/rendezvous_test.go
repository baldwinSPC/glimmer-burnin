// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package main

import (
	"net"
	"strconv"
	"strings"
	"testing"
	"time"
)

func discardLog(string, ...any) {}

// TestAwaitPeer_LearnsThePeerFromTheAcceptedConnection is the regression test
// for #484/#489: the server must learn its peer's address from the accepted
// connection, never from resolving BURNIN_PEER_HOST, because that name cannot
// resolve before the client pod exists.
func TestAwaitPeer_LearnsThePeerFromTheAcceptedConnection(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer ln.Close()
	tln := ln.(*net.TCPListener)
	port := tln.Addr().(*net.TCPAddr).Port

	type result struct {
		ip  net.IP
		err error
	}
	got := make(chan result, 1)
	go func() {
		ip, err := awaitPeer(tln, 5*time.Second, discardLog)
		got <- result{ip, err}
	}()

	if err := dialPeer(mustPeers(t, "127.0.0.1"), "127.0.0.1", port, 5*time.Second, discardLog); err != nil {
		t.Fatalf("dialPeer: %v", err)
	}

	select {
	case r := <-got:
		if r.err != nil {
			t.Fatalf("awaitPeer: %v", r.err)
		}
		if r.ip == nil || !r.ip.IsLoopback() {
			t.Errorf("peerIP = %v, want a loopback address (the dialer's own)", r.ip)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("awaitPeer never returned")
	}
}

// TestAwaitPeer_DropsConnectionsWithNoHelloAndKeepsWaiting asserts the
// probe-tolerance the readinessProbe depends on: a connection that never
// sends a hello (a bare TCP connect-then-close, exactly what a kubelet
// tcpSocket probe does) must not be mistaken for the real client, and must
// not stop awaitPeer from waiting for one that actually is.
func TestAwaitPeer_DropsConnectionsWithNoHelloAndKeepsWaiting(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer ln.Close()
	tln := ln.(*net.TCPListener)
	port := tln.Addr().(*net.TCPAddr).Port

	type result struct {
		ip  net.IP
		err error
	}
	got := make(chan result, 1)
	go func() {
		ip, err := awaitPeer(tln, 5*time.Second, discardLog)
		got <- result{ip, err}
	}()

	// A bare probe: connect, send nothing, close — three times, the way a
	// kubelet's tcpSocket probe would across several periods.
	for i := 0; i < 3; i++ {
		c, err := net.Dial("tcp", "127.0.0.1:"+strconv.Itoa(port))
		if err != nil {
			t.Fatalf("probe dial %d: %v", i, err)
		}
		_ = c.Close()
	}

	select {
	case r := <-got:
		t.Fatalf("awaitPeer returned after bare probes alone (ip=%v err=%v) — it must keep waiting", r.ip, r.err)
	case <-time.After(200 * time.Millisecond):
		// Still waiting, as it should be.
	}

	if err := dialPeer(mustPeers(t, "127.0.0.1"), "127.0.0.1", port, 5*time.Second, discardLog); err != nil {
		t.Fatalf("dialPeer: %v", err)
	}

	select {
	case r := <-got:
		if r.err != nil {
			t.Fatalf("awaitPeer: %v", r.err)
		}
		if r.ip == nil || !r.ip.IsLoopback() {
			t.Errorf("peerIP = %v, want a loopback address", r.ip)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("awaitPeer never returned after the real hello")
	}
}

// TestAwaitPeer_TimesOutIfNoRealPeerEverConnects — if the client never shows
// up at all, this must fail closed as an Error, not hang the pod forever or
// silently proceed with no peer.
func TestAwaitPeer_TimesOutIfNoRealPeerEverConnects(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer ln.Close()
	tln := ln.(*net.TCPListener)

	start := time.Now()
	_, err = awaitPeer(tln, 200*time.Millisecond, discardLog)
	elapsed := time.Since(start)

	if err == nil {
		t.Fatal("awaitPeer returned no error when no client ever connected")
	}
	if !strings.Contains(err.Error(), "no client") {
		t.Errorf("error = %v, want it to name the missing client", err)
	}
	if elapsed > 2*time.Second {
		t.Errorf("awaitPeer took %s to time out against a 200ms budget", elapsed)
	}
}

// TestDialPeer_RetriesUntilTheListenerAnswers mirrors the real skew this
// exists for: the endpoint controller populating DNS can lag the pod by a
// moment. Here the analogous lag is the listener not existing yet when the
// first dial is attempted — dialPeer must retry rather than give up on the
// first refused connection.
func TestDialPeer_RetriesUntilTheListenerAnswers(t *testing.T) {
	// Reserve a port, then close it immediately so nothing is listening —
	// dialPeer's first attempt(s) must see a refused connection.
	probe, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("reserving a port: %v", err)
	}
	port := probe.Addr().(*net.TCPAddr).Port
	_ = probe.Close()

	go func() {
		time.Sleep(300 * time.Millisecond)
		ln, err := net.Listen("tcp", "127.0.0.1:"+strconv.Itoa(port))
		if err != nil {
			return // the test below will time out and report the real failure
		}
		defer ln.Close()
		tln := ln.(*net.TCPListener)
		_, _ = awaitPeer(tln, 5*time.Second, discardLog)
	}()

	if err := dialPeer(mustPeers(t, "127.0.0.1"), "127.0.0.1", port, 5*time.Second, discardLog); err != nil {
		t.Fatalf("dialPeer gave up instead of retrying: %v", err)
	}
}

// TestTolerateProbes_KeepsAcceptingAfterTheHandshake asserts the second half
// of the readinessProbe story: once the one real handshake is done,
// subsequent connections (the kubelet's probe, on its own period, for the
// rest of the pod's life) must keep succeeding rather than finding a listener
// that stopped accepting.
func TestTolerateProbes_KeepsAcceptingAfterTheHandshake(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	tln := ln.(*net.TCPListener)
	port := tln.Addr().(*net.TCPAddr).Port
	defer tln.Close()

	done := make(chan struct{})
	go func() {
		_, _ = awaitPeer(tln, 5*time.Second, discardLog)
		close(done)
	}()
	if err := dialPeer(mustPeers(t, "127.0.0.1"), "127.0.0.1", port, 5*time.Second, discardLog); err != nil {
		t.Fatalf("dialPeer: %v", err)
	}
	<-done

	go serveControl(tln, newControlServer(func() (railCounters, railCounters) { return nil, nil }, nil, "", ""))

	for i := 0; i < 3; i++ {
		c, err := net.DialTimeout("tcp", "127.0.0.1:"+strconv.Itoa(port), time.Second)
		if err != nil {
			t.Fatalf("probe connection %d after handshake: %v", i, err)
		}
		_ = c.Close()
	}
}

// TestServerCountersReachTheClient is #726's exchange: the server's baseline and
// a fresh reading cross the control channel, and the client differences them
// with the same rules as its own — even while a probe holds a connection open
// without ever sending anything.
func TestServerCountersReachTheClient(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	tln := ln.(*net.TCPListener)
	defer tln.Close()
	port := tln.Addr().(*net.TCPAddr).Port

	base := railCounters{"mlx5_0/1": {"symbol_error": 10}, "mlx5_1/1": {"link_downed": 2}}
	now := railCounters{"mlx5_0/1": {"symbol_error": 13}, "mlx5_1/1": {"link_downed": 2}}
	go serveControl(tln, newControlServer(func() (railCounters, railCounters) { return base, now }, nil, "", ""))

	// A silent probe, left open for the whole request.
	probe, err := net.DialTimeout("tcp", "127.0.0.1:"+strconv.Itoa(port), time.Second)
	if err != nil {
		t.Fatalf("probe: %v", err)
	}
	defer probe.Close()

	start := time.Now()
	before, after, _, err := fetchPeerCounters(mustPeers(t, "127.0.0.1"), "127.0.0.1", port, 2*time.Second)
	if err != nil {
		t.Fatalf("fetchPeerCounters: %v", err)
	}
	if time.Since(start) > 2*time.Second {
		t.Errorf("the request waited behind a silent probe (%s)", time.Since(start))
	}
	rails, clean, read := railDelta(before, after)
	if !read || !clean {
		t.Fatalf("read=%v clean=%v, want both true", read, clean)
	}
	if got := rails.total(); got != 3 {
		t.Errorf("server delta = %d, want 3", got)
	}
	if len(rails) != 2 {
		t.Errorf("server rails = %d, want 2 (a quiet rail still counts as read)", len(rails))
	}
}

// fabricReadingOf is one exercised port whose counters/symbol_error reads v.
func fabricReadingOf(v uint64) FabricReading {
	return FabricReading{Ports: map[string]*FabricPortReading{"mlx5_0/1": {
		Key: "mlx5_0/1", Counters: map[string]uint64{"counters/symbol_error": v},
		Sources: map[string]bool{fabricSrcCounters: true}}}}
}

// TestServerFabricErrorDeltaIsOnTheClientsResult: the server's shared-reader
// span crosses the control channel with its counters, and the client prints
// serverFabricErrorDelta itself. Off-cluster `burnin run` judges the client's
// result alone, so a delta printed only by the server was never gated and the
// sample's threshold on it failed every bare-metal pair as "not reported".
func TestServerFabricErrorDeltaIsOnTheClientsResult(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	tln := ln.(*net.TCPListener)
	defer tln.Close()
	port := tln.Addr().(*net.TCPAddr).Port

	cs := newControlServer(func() (railCounters, railCounters) { return nil, nil }, nil, "", "")
	cs.fabric = func() (FabricReading, FabricReading) { return fabricReadingOf(10), fabricReadingOf(13) }
	go serveControl(tln, cs)

	_, _, sf, err := fetchPeerCounters(mustPeers(t, "127.0.0.1"), "127.0.0.1", port, 2*time.Second)
	if err != nil {
		t.Fatalf("fetchPeerCounters: %v", err)
	}
	got := map[string]string{}
	emit := func(name, value string) { got[name] = value }
	if why := reportServerFabric(sf, emit, func(string, ...any) {}); why != "" {
		t.Fatalf("unexpected unjudged server end: %s", why)
	}
	if got["serverFabricErrorDelta"] != "3" {
		t.Errorf("serverFabricErrorDelta = %q, want 3 (got %v)", got["serverFabricErrorDelta"], got)
	}
	if len(got) != 1 {
		t.Errorf("printed %v; only serverFabricErrorDelta may come from the server end, or its "+
			"congestion figures would overwrite this end's own", got)
	}
}

// TestServerFabricNotSentIsNotAZero: a server that sends no fabric reading (one
// that predates the field) leaves serverFabricErrorDelta absent, never 0; one
// whose counter went backwards makes the client's run unjudged.
func TestServerFabricNotSentIsNotAZero(t *testing.T) {
	got := map[string]string{}
	emit := func(name, value string) { got[name] = value }
	if why := reportServerFabric(nil, emit, func(string, ...any) {}); why != "" {
		t.Fatalf("nil reading reported as unjudged: %s", why)
	}
	if len(got) != 0 {
		t.Errorf("printed %v for a server that sent no reading", got)
	}
	reset := &serverFabric{Before: fabricReadingOf(5), After: fabricReadingOf(0)}
	if why := reportServerFabric(reset, emit, func(string, ...any) {}); why == "" {
		t.Error("a server counter that went backwards was not reported as unjudged")
	}
}

func TestAServerThatResetMidSoakIsNotClean(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	tln := ln.(*net.TCPListener)
	defer tln.Close()
	port := tln.Addr().(*net.TCPAddr).Port

	go serveControl(tln, newControlServer(func() (railCounters, railCounters) {
		return railCounters{"mlx5_0/1": {"link_downed": 5}}, railCounters{"mlx5_0/1": {"link_downed": 0}}
	}, nil, "", ""))
	before, after, _, err := fetchPeerCounters(mustPeers(t, "127.0.0.1"), "127.0.0.1", port, 2*time.Second)
	if err != nil {
		t.Fatalf("fetchPeerCounters: %v", err)
	}
	if _, clean, read := railDelta(before, after); !read || clean {
		t.Errorf("read=%v clean=%v, want a read, unclean server end", read, clean)
	}
}

func TestAnUnreachableServerIsAnErrorNotEmptyCounters(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	_ = ln.Close()

	if _, _, _, err := fetchPeerCounters(mustPeers(t, "127.0.0.1"), "127.0.0.1", port, 500*time.Millisecond); err == nil {
		t.Fatal("no error from a closed port; the caller would report the server end as read")
	}
}
