// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package main

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"time"
)

// The control channel: a minimal TCP handshake between the two halves of a
// Pair, used ONLY to let the SERVER learn its peer's real address.
//
// # Why this exists
//
// selectPort (rdma.go) picks the local RDMA device by the route to the peer,
// and on a node with more than one usable RDMA-capable address that route is
// the only thing that tells the two ends of a link apart from two ends of
// DIFFERENT links. The CLIENT can resolve its peer from BURNIN_PEER_HOST
// directly, because the server (its peer) already exists and answers DNS by
// the time the client starts. The SERVER cannot: it starts first, and
// in-cluster its own peer's DNS name — the client's — does not resolve until
// the operator creates the client pod, which the operator will not do until
// the server reports Ready. Resolving BURNIN_PEER_HOST from the server was
// therefore not a transient race, it was a lookup against a name that could
// not exist yet, and it silently fell back to a DIFFERENT selection rule
// ("first ACTIVE port") than the one the client used successfully — on a node
// with more than one usable rail, the two ends could and did pick different
// ports (#484, #489).
//
// This is the same problem runners/ib-write-bw/rendezvous.go solves, with the
// same answer: the server learns its peer from the accepted connection
// (conn.RemoteAddr), which is the address the peer's packets actually arrive
// from rather than one resolved in advance. This is a deliberately TRIMMED
// fork of that file, not a shared copy or a port of the whole thing — see
// fabric_contract_test.go's own reasoning for the fabric trio, and #484's
// tracking issue for why fabric-soak did not already share it. fabric-soak
// needs none of ib-write-bw's phase negotiation (bandwidth then latency, over
// the SAME connection): every window here is its own independent ib_write_bw
// invocation, so this channel carries a hello at the start, a request for the
// server's rails, one request per window naming the server rail and direction
// it runs on (rotation.go), and after the client's last window a request for
// the server's port counters (#726). Each is its own short connection.
//
// # Why it is also the readiness port
//
// A Pair server should expose a readinessProbe, and perftest's own port is the
// wrong target: ib_write_bw accepts a BOUNDED number of connections, so a
// kubelet tcpSocket probe against it can consume the slot the real client
// needed — the same mistake this project's own e2e suite made once against a
// plain nc -l server. This listener is the runner's own, bound before the
// first ib_write_bw invocation, and it tolerates a probe connection that never
// sends a hello by design.

const protocolVersion = 2

// message is everything this channel ever says.
type message struct {
	Version int    `json:"version"`
	Kind    string `json:"kind"`
	// Before and After are the server's port-counter snapshots, carried only
	// by kindCounterReply. Raw snapshots rather than a computed delta, so the
	// client differences both ends with the same code (railDelta) and the same
	// rules about resets and vanished rails.
	Before railCounters `json:"before,omitempty"`
	After  railCounters `json:"after,omitempty"`
	// Fabric is the server's shared-reader (#948) baseline and a reading taken
	// now, also carried only by kindCounterReply, so the client can report
	// serverFabricErrorDelta on the result that decides the pair. Absent from
	// a server that predates it.
	Fabric *serverFabric `json:"fabric,omitempty"`

	// Rails is the server's exercisable rails, carried by kindRailsReply;
	// RailErr is why it has none it can offer, naming the rail at fault.
	Rails   []railInfo `json:"rails,omitempty"`
	RailErr string     `json:"railErr,omitempty"`

	// Window is the window the client asks the server to take part in,
	// carried by kindWindow.
	Window *windowSpec `json:"window,omitempty"`
	// Setup, on kindWindowReply, is why the server could not take its part:
	// the window never touched the fabric, so it is not a failed window.
	Setup string `json:"setup,omitempty"`
	// Output, Err and Retries are a reverse window's perftest result, run on
	// the server and returned for the client to judge with the same rules as
	// its own windows.
	Output  string `json:"output,omitempty"`
	Err     string `json:"err,omitempty"`
	Retries int    `json:"retries,omitempty"`
}

// serverFabric is the server end's shared fabric reader span: raw readings, not
// a delta, for the same reason as Before/After — the client differences them
// with the same code (DiffFabric) and the same rules about reset ports.
type serverFabric struct {
	Before FabricReading `json:"before"`
	After  FabricReading `json:"after"`
}

// windowSpec is one window of the rotation, as the server needs to know it.
type windowSpec struct {
	Rail         string    `json:"rail"` // the SERVER rail's key
	Dir          direction `json:"dir"`
	Seconds      int       `json:"seconds"`
	MessageBytes int       `json:"messageBytes"`
	QPs          int       `json:"qps"`
}

// kindHello is the client identifying itself so the server can read
// conn.RemoteAddr and know who it is talking to. There is no phase negotiation
// to acknowledge and nothing to abort — a handshake that fails is reported by
// its caller, not over the wire.
const kindHello = "hello"

// kindCounters is the client asking, after its last window, for the server's
// port counters; kindCounterReply is the answer (#726). The server is the far
// end of every window, so its counters are half of the
// evidence about the link, and the client is the side that decides the pair:
// a reading that stayed in the server's own result could never be gated.
const (
	kindCounters     = "counters"
	kindCounterReply = "counter-reply"
)

// kindRails asks the server for its rails, so the client can pair them with
// its own; kindWindow asks it to take its part in one window. Each has a reply.
const (
	kindRails       = "rails"
	kindRailsReply  = "rails-reply"
	kindWindow      = "window"
	kindWindowReply = "window-reply"
)

// channel is one end of the control connection.
type channel struct {
	conn net.Conn
	r    *bufio.Reader
}

func newChannel(c net.Conn) *channel { return &channel{conn: c, r: bufio.NewReader(c)} }

func (c *channel) Close() error { return c.conn.Close() }

// send writes one message. The deadline is short because the channel carries
// nothing large and a stalled write means the peer is gone.
func (c *channel) send(m message) error {
	m.Version = protocolVersion
	b, err := json.Marshal(m)
	if err != nil {
		return err
	}
	if err := c.conn.SetWriteDeadline(time.Now().Add(30 * time.Second)); err != nil {
		return err
	}
	_, err = c.conn.Write(append(b, '\n'))
	return err
}

// recv reads one message, waiting up to timeout.
func (c *channel) recv(timeout time.Duration) (message, error) {
	if err := c.conn.SetReadDeadline(time.Now().Add(timeout)); err != nil {
		return message{}, err
	}
	line, err := c.r.ReadBytes('\n')
	if err != nil {
		return message{}, err
	}
	var m message
	if err := json.Unmarshal(line, &m); err != nil {
		return message{}, fmt.Errorf("undecodable control message: %w", err)
	}
	return m, nil
}

// peerIP is the address the other end of this connection is at — authoritative,
// because it is the address the peer's packets actually arrive from, not one
// it claimed.
func (c *channel) peerIP() net.IP {
	if a, ok := c.conn.RemoteAddr().(*net.TCPAddr); ok {
		return a.IP
	}
	return nil
}

// awaitPeer waits on the readiness listener for a connection that identifies
// itself as this runner's client, and returns the address it connected from.
// The listener itself is left OPEN on return: the soak has not started yet,
// and the readinessProbe must keep answering for the rest of this pod's life —
// see serveControl, which the caller starts once this returns.
//
// Connections that are NOT the client are expected and are not errors. The
// operator does not create the client pod at all until this probe first
// succeeds, so every connection before the real client shows up is a
// kubelet readinessProbe (or, off-cluster, a port scan) — each is read with a
// short deadline and dropped, and the loop keeps waiting for the real peer.
func awaitPeer(ln *net.TCPListener, within time.Duration, log func(string, ...any)) (net.IP, error) {
	deadline := time.Now().Add(within)
	probes := 0
	for {
		if err := ln.SetDeadline(deadline); err != nil {
			return nil, err
		}
		conn, err := ln.Accept()
		if err != nil {
			return nil, fmt.Errorf("no client connected within %s: %w", within, err)
		}
		ch := newChannel(conn)
		m, err := ch.recv(5 * time.Second)
		if err != nil || m.Kind != kindHello {
			_ = ch.Close()
			probes++
			if probes%10 == 0 {
				log("fabric-soak: still waiting for the client; %d non-peer connections so far "+
					"(readiness probes look like this)", probes)
			}
			if time.Now().After(deadline) {
				return nil, fmt.Errorf("no client identified itself within %s", within)
			}
			continue
		}
		peerIP := ch.peerIP()
		_ = ch.Close()
		return peerIP, nil
	}
}

// serveControl keeps accepting connections to ln for the rest of the process's
// life, so the kubelet's readinessProbe keeps succeeding after the one real
// handshake awaitPeer already consumed, and answers the client's requests: its
// rails, its part in each window, and its port counters at the end. Meant to
// run in its own goroutine; it returns only once ln itself is closed, which
// happens when the process does.
//
// Each connection is handled on its own goroutine: a probe that connects and
// sends nothing must not hold up the client's request behind its read deadline.
func serveControl(ln *net.TCPListener, cs *controlServer) {
	for {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		go func() {
			ch := newChannel(conn)
			defer func() { _ = ch.Close() }()
			m, err := ch.recv(5 * time.Second)
			if err != nil {
				return
			}
			switch m.Kind {
			case kindCounters:
				before, after := cs.snapshot()
				reply := message{Kind: kindCounterReply, Before: before, After: after}
				if cs.fabric != nil {
					fb, fa := cs.fabric()
					reply.Fabric = &serverFabric{Before: fb, After: fa}
				}
				_ = ch.send(reply)
			case kindRails:
				_ = ch.send(message{Kind: kindRailsReply, Rails: cs.rails, RailErr: cs.railErr})
				cs.railsServed()
			case kindWindow:
				_ = ch.send(cs.window(m.Window))
			}
		}()
	}
}

// fetchPeerCounters asks the server for its port-counter snapshots, and its
// shared fabric reader span when it sends one (nil from an older server).
//
// A few attempts, briefly: the server outlives the client's last window by
// design (serverDeadline), so it is listening, and a peer that does not answer
// within this budget is reported by the caller as an unread server end, never
// as a zero.
func fetchPeerCounters(peers *peerAllowlist, host string, port int, timeout time.Duration) (before, after railCounters, fabric *serverFabric, err error) {
	addr := net.JoinHostPort(host, fmt.Sprint(port))
	for attempt := 0; attempt < 3; attempt++ {
		if attempt > 0 {
			time.Sleep(time.Second)
		}
		before, after, fabric, err = fetchPeerCountersOnce(peers, host, port, timeout)
		if err == nil {
			return before, after, fabric, nil
		}
	}
	return nil, nil, nil, fmt.Errorf("asking the %s endpoint at %s for its port counters: %w", pairRoleServer, addr, err)
}

func fetchPeerCountersOnce(peers *peerAllowlist, host string, port int, timeout time.Duration) (railCounters, railCounters, *serverFabric, error) {
	conn, err := peers.dial("tcp", host, port, timeout)
	if err != nil {
		return nil, nil, nil, err
	}
	ch := newChannel(conn)
	defer func() { _ = ch.Close() }()
	if err := ch.send(message{Kind: kindCounters}); err != nil {
		return nil, nil, nil, err
	}
	m, err := ch.recv(timeout)
	if err != nil {
		return nil, nil, nil, err
	}
	if m.Kind != kindCounterReply {
		return nil, nil, nil, fmt.Errorf("unexpected control message %q", m.Kind)
	}
	return m.Before, m.After, m.Fabric, nil
}

// ask sends one request on its own connection and returns the reply, retrying
// only a connection that could not be opened: a request that reached the server
// is never repeated, because a window it started is already running.
//
// The connection is dialled through the scheduled-peer allowlist (peers.go),
// like every other connection this runner opens to its peer.
func ask(peers *peerAllowlist, host string, port int, req message, wantKind string, timeout time.Duration) (message, error) {
	var lastErr error
	for attempt := 0; attempt < 3; attempt++ {
		if attempt > 0 {
			time.Sleep(time.Second)
		}
		conn, err := peers.dial("tcp", host, port, 10*time.Second)
		if err != nil {
			lastErr = err
			continue
		}
		ch := newChannel(conn)
		m, err := func() (message, error) {
			defer func() { _ = ch.Close() }()
			if err := ch.send(req); err != nil {
				return message{}, err
			}
			return ch.recv(timeout)
		}()
		if err != nil {
			return message{}, err
		}
		if m.Kind != wantKind {
			return message{}, fmt.Errorf("unexpected control message %q", m.Kind)
		}
		return m, nil
	}
	return message{}, lastErr
}

// fetchServerRails asks the server which rails it can run windows on. It is
// patient for a short while: the client asks right after its hello, while the
// server may still be choosing its port.
func fetchServerRails(peers *peerAllowlist, host string, port int, within time.Duration) ([]railInfo, error) {
	addr := net.JoinHostPort(host, fmt.Sprint(port))
	deadline := time.Now().Add(within)
	for {
		m, err := ask(peers, host, port, message{Kind: kindRails}, kindRailsReply, 10*time.Second)
		switch {
		case err == nil && m.RailErr != "":
			return nil, fmt.Errorf("the %s node cannot exercise every rail: %s", pairRoleServer, m.RailErr)
		case err == nil && len(m.Rails) == 0:
			return nil, fmt.Errorf("the %s node offered no rails", pairRoleServer)
		case err == nil:
			return m.Rails, nil
		case time.Now().After(deadline):
			return nil, fmt.Errorf("asking the %s endpoint at %s for its rails: %w", pairRoleServer, addr, err)
		}
		time.Sleep(time.Second)
	}
}

// dialPeer connects to the server's readiness listener and says hello,
// retrying until it answers.
//
// The retry is not belt-and-braces. DNS for the peer's name is populated by
// the endpoint controller and can lag the pod by a moment, and a client that
// resolved once and gave up would report a fabric fault about a name that was
// simply not published yet.
//
// A host that is not on the scheduled-peer allowlist is refused at once and
// not retried: waiting longer does not make it the peer.
func dialPeer(peers *peerAllowlist, host string, port int, within time.Duration, log func(string, ...any)) error {
	deadline := time.Now().Add(within)
	addr := net.JoinHostPort(host, fmt.Sprint(port))
	var lastErr error
	for attempt := 1; ; attempt++ {
		conn, err := peers.dial("tcp", host, port, 5*time.Second)
		if errors.Is(err, errPeerRefused) {
			return err
		}
		if err == nil {
			ch := newChannel(conn)
			sendErr := ch.send(message{Kind: kindHello})
			_ = ch.Close()
			if sendErr == nil {
				return nil
			}
			lastErr = sendErr
		} else {
			lastErr = err
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("could not reach the %s endpoint at %s within %s: %w", pairRoleServer, addr, within, lastErr)
		}
		if attempt == 1 || attempt%10 == 0 {
			log("fabric-soak: waiting for the %s endpoint at %s (attempt %d): %v", pairRoleServer, addr, attempt, lastErr)
		}
		time.Sleep(time.Second)
	}
}
