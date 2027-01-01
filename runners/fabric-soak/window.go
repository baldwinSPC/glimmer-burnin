// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package main

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"sync"
	"sync/atomic"
	"time"
)

// One window of the rotation, at both ends — see rotation.go for why.

// perftestBin is the perftest binary every window runs. A variable so the
// loopback tests can put a fake in its place.
var perftestBin = "ib_write_bw"

// windowSetupSlack is how long past a window's own limit either end waits for
// the other before giving up on it: the refused-connection retry budget, plus
// a margin for the control round trip.
const windowSetupSlack = 15 * time.Second

// errWindowSetup marks a window that never reached the fabric because one end
// could not set it up — the control channel failed, or the server could not
// start its half. Like a refused perftest connection, it is evidence about
// this runner's machinery and never about the link, so it is counted with
// soakConnectFailures and not as a failed window.
var errWindowSetup = errors.New("window not set up")

// perftestProc is one ib_write_bw process this runner started and must reap.
type perftestProc struct {
	cmd  *exec.Cmd
	done chan struct{}
}

// startPerftest starts perftest with args, forwarding its output to stderr
// (the pod log), and kills it if it is still running after limit: a listener
// whose sender never came is a process nothing else will end.
func startPerftest(args []string, limit time.Duration) (*perftestProc, error) {
	cmd := exec.Command(perftestBin, args...)
	cmd.Stdout, cmd.Stderr = os.Stderr, os.Stderr
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	p := &perftestProc{cmd: cmd, done: make(chan struct{})}
	go func() {
		_ = cmd.Wait()
		close(p.done)
	}()
	go func() {
		select {
		case <-p.done:
		case <-time.After(limit):
			_ = cmd.Process.Kill()
		}
	}()
	return p, nil
}

// stop waits up to grace for the process to end on its own, then kills it.
func (p *perftestProc) stop(grace time.Duration) {
	select {
	case <-p.done:
	case <-time.After(grace):
		_ = p.cmd.Process.Kill()
		<-p.done
	}
}

// controlServer is the server end's half of the control channel.
type controlServer struct {
	// snapshot returns the port-counter baseline and a reading taken now.
	snapshot func() (before, after railCounters)
	// fabric, when set, returns the shared fabric reader's baseline and a
	// reading taken now, sent alongside snapshot's counters.
	fabric func() (before, after FabricReading)
	// rails is what this end offers; railErr, when set, is why it cannot
	// offer every rail it has, and the client turns it into an Error.
	rails   []railInfo
	railErr string
	// peerHost is where a reverse window's sender dials: the client's address,
	// learned from its hello.
	peerHost string

	served   sync.Once
	servedCh chan struct{}

	mu       sync.Mutex
	running  *perftestProc
	launches atomic.Int64
}

func newControlServer(snapshot func() (railCounters, railCounters), rails []railInfo, railErr, peerHost string) *controlServer {
	return &controlServer{snapshot: snapshot, rails: rails, railErr: railErr, peerHost: peerHost,
		servedCh: make(chan struct{})}
}

// railsServed records that the client has been told this end's rails.
func (cs *controlServer) railsServed() { cs.served.Do(func() { close(cs.servedCh) }) }

func (cs *controlServer) rail(key string) (railInfo, bool) {
	for _, r := range cs.rails {
		if r.Key == key {
			return r, true
		}
	}
	return railInfo{}, false
}

// window takes this end's part in one window and returns the reply.
//
// Forward: start a listener on the named rail and answer at once; the client
// then writes to it. Reverse: the client is already listening, so write to it
// from the named rail and answer with perftest's output.
func (cs *controlServer) window(w *windowSpec) message {
	reply := message{Kind: kindWindowReply}
	if w == nil {
		reply.Setup = "a window request with no window in it"
		return reply
	}
	r, ok := cs.rail(w.Rail)
	if !ok {
		reply.Setup = fmt.Sprintf("the %s node has no exercisable rail %s", pairRoleServer, w.Rail)
		return reply
	}
	limit := time.Duration(w.Seconds+windowGraceSeconds)*time.Second + windowSetupSlack
	switch w.Dir {
	case dirForward:
		cs.mu.Lock()
		defer cs.mu.Unlock()
		if cs.running != nil {
			// The previous window's listener, if its sender never came. One
			// window at a time, so it is stale by now.
			cs.running.stop(0)
		}
		p, err := startPerftest(serverArgs(r.port(), w.MessageBytes, w.QPs), limit)
		if err != nil {
			reply.Setup = fmt.Sprintf("starting the ib_write_bw listener on %s: %v", r.Key, err)
			return reply
		}
		cs.running = p
		cs.launches.Add(1)
		logf("fabric-soak: forward window: listening on %s", r.Key)
	case dirReverse:
		cs.launches.Add(1)
		logf("fabric-soak: reverse window: writing from %s to %s", r.Key, cs.peerHost)
		out, retries, err := runWindow(r.port(), cs.peerHost, w.Seconds, w.MessageBytes, w.QPs)
		reply.Output, reply.Retries = out, retries
		if err != nil {
			reply.Err = err.Error()
		}
	default:
		reply.Setup = fmt.Sprintf("unknown window direction %q", w.Dir)
	}
	return reply
}

// stopRunning reaps a listener still running at the end of the soak.
func (cs *controlServer) stopRunning() {
	cs.mu.Lock()
	defer cs.mu.Unlock()
	if cs.running != nil {
		cs.running.stop(0)
		cs.running = nil
	}
}

// windowRunner is the client end of one window.
type windowRunner struct {
	peerHost          string // where the forward sender dials: the server
	peers             *peerAllowlist
	controlPort       int // the server's control listener, on peerHost
	seconds           int
	messageBytes, qps int
}

func newWindowRunner(peers *peerAllowlist, peerHost string, healthPort, seconds, messageBytes, qps int) windowRunner {
	return windowRunner{peers: peers, peerHost: peerHost, controlPort: healthPort,
		seconds: seconds, messageBytes: messageBytes, qps: qps}
}

// run runs one window on a rail pair in one direction and returns what
// runWindow returns, read the same way whichever end sent: perftest's output,
// how many refused connections were retried, and the window's error. An error
// wrapping errWindowSetup means the window never reached the fabric.
func (w windowRunner) run(p railPair, d direction) (string, int, error) {
	spec := &windowSpec{Rail: p.Server.Key, Dir: d, Seconds: w.seconds, MessageBytes: w.messageBytes, QPs: w.qps}
	limit := time.Duration(w.seconds+windowGraceSeconds)*time.Second + windowSetupSlack
	switch d {
	case dirForward:
		m, err := ask(w.peers, w.peerHost, w.controlPort, message{Kind: kindWindow, Window: spec}, kindWindowReply, windowSetupSlack)
		if err != nil {
			return "", 0, fmt.Errorf("%w: %s: %v", errWindowSetup, pairRoleServer, err)
		}
		if m.Setup != "" {
			return "", 0, fmt.Errorf("%w: %s", errWindowSetup, m.Setup)
		}
		return runWindow(p.Client.port(), w.peerHost, w.seconds, w.messageBytes, w.qps)
	case dirReverse:
		listener, err := startPerftest(serverArgs(p.Client.port(), w.messageBytes, w.qps), limit)
		if err != nil {
			return "", 0, fmt.Errorf("%w: starting the ib_write_bw listener on %s: %v", errWindowSetup, p.Client.Key, err)
		}
		defer listener.stop(5 * time.Second)
		m, err := ask(w.peers, w.peerHost, w.controlPort, message{Kind: kindWindow, Window: spec}, kindWindowReply, limit)
		if err != nil {
			return "", 0, fmt.Errorf("%w: %s: %v", errWindowSetup, pairRoleServer, err)
		}
		if m.Setup != "" {
			return "", 0, fmt.Errorf("%w: %s", errWindowSetup, m.Setup)
		}
		if m.Err != "" {
			return m.Output, m.Retries, errors.New(m.Err)
		}
		return m.Output, m.Retries, nil
	}
	return "", 0, fmt.Errorf("%w: unknown direction %q", errWindowSetup, d)
}
