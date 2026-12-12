// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"time"
)

// THE GROUP LAUNCHER: how one MPI job spans N pods with no sshd anywhere.
//
// HPL-MxP is an MPI program, and an MPI job needs a launcher able to start a
// daemon on every node. On Kubernetes the usual answer is an sshd and a key on
// every accelerator node, which this project refuses (CLAUDE.md, the Group
// bullet). The operator's Group contract gives each pod its rank, the rank
// count and rank 0's DNS name, and nothing else — and that is enough:
//
//  1. Every worker rank DIALS rank 0's control port and says hello with its
//     rank and its accelerator count. Workers never listen; nothing in this
//     runner accepts a connection except rank 0.
//  2. Rank 0 starts mpirun with OpenMPI's (PRRTE's) remote-launch agent set to
//     this same binary under the name burnin-mpi-agent. Where mpirun would run
//     `ssh <host> <daemon command>`, it runs `burnin-mpi-agent <host> <daemon
//     command>` instead; the agent hands the command to rank 0's runner over a
//     local socket, and the runner forwards it down the connection worker
//     <host> opened.
//  3. The worker runs it — after checking it is a launch of THIS image's own
//     prted, by absolute path — and reports the exit status back up the same
//     route. The daemon then connects back to mpirun exactly as it would after
//     ssh, and the job proceeds as any multi-node OpenMPI job does.
//
// The trust this implies is stated rather than hidden: a worker runs what
// rank 0 sends it, which is what every MPI launcher means — rank 0's mpirun
// decides which program each daemon starts. What the design adds is that a
// worker only takes instructions over a connection IT opened to the address
// the operator gave it, and only to start one fixed daemon binary.
//
// The ports are the runner's own and are not configurable, so a readiness
// probe on controlPort is the gate the operator waits on before creating the
// workers (rank 0 binds it before anything else happens; probe connections are
// read with a short deadline and dropped, as in runners/nccl).

const (
	protocolVersion = 1
	controlPort     = 29620
	agentName       = "burnin-mpi-agent"
	// prtedPath is the ONLY program a worker will start on rank 0's behalf.
	prtedPath = "/opt/ompi/bin/prted"
	// workerHostPrefix labels a worker rank in mpirun's host list. The label is
	// never resolved — the agent maps it back to a rank — so no rank list ever
	// has to be constructed from DNS (the contract deliberately has none).
	workerHostPrefix = "burnin-rank-"
	// maxLaunchBytes bounds what a worker will accept as one daemon command.
	maxLaunchBytes = 64 << 10
)

// agentSocket is where rank 0's runner listens for burnin-mpi-agent; a
// variable only so a test can put it in its own temporary directory.
var agentSocket = "/tmp/burnin-hpl-mxp-agent.sock"

const (
	kindHello    = "hello"
	kindLaunch   = "launch"
	kindLaunched = "launched"
	kindEnd      = "end"
	kindAbort    = "abort"
	kindAgent    = "agent"
)

// message is one line of the control channel: a flat struct, so an older peer
// still decodes (unknown fields ignored, absent ones zero).
type message struct {
	Version   int      `json:"version"`
	Kind      string   `json:"kind"`
	Rank      int      `json:"rank,omitempty"`
	Devices   int      `json:"devices,omitempty"`
	VRAMBytes uint64   `json:"vramBytes,omitempty"`
	Host      string   `json:"host,omitempty"`
	Argv      []string `json:"argv,omitempty"`
	Exit      int      `json:"exit,omitempty"`
	Outcome   string   `json:"outcome,omitempty"`
	Reason    string   `json:"reason,omitempty"`
}

type channel struct {
	conn net.Conn
	r    *bufio.Reader
	mu   sync.Mutex // serialises a request and its reply
}

func newChannel(c net.Conn) *channel { return &channel{conn: c, r: bufio.NewReader(c)} }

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

// ── rank 0 ──────────────────────────────────────────────────────────────────

// root holds the workers' connections for the life of the run.
type root struct {
	nranks  int
	workers map[int]*channel
	hellos  map[int]message
}

// gatherWorkers accepts until every rank 1..nranks-1 has said hello.
//
// A connection that does not open with a valid hello is a readiness probe, a
// scanner or a duplicate, and is dropped without ending the wait. A worker
// that speaks a different protocol version is refused loudly, because a
// version skew would otherwise surface later as a launch that "failed".
func gatherWorkers(ln net.Listener, nranks int, within time.Duration) (*root, error) {
	r := &root{nranks: nranks, workers: map[int]*channel{}, hellos: map[int]message{}}
	deadline := time.Now().Add(within)
	tl, _ := ln.(*net.TCPListener)
	for len(r.workers) < nranks-1 {
		if tl != nil {
			if err := tl.SetDeadline(deadline); err != nil {
				return nil, err
			}
		}
		conn, err := ln.Accept()
		if err != nil {
			return nil, fmt.Errorf("%d of %d worker ranks connected within %s (missing %v): %w",
				len(r.workers), nranks-1, within, r.missing(), err)
		}
		ch := newChannel(conn)
		m, err := ch.recv(5 * time.Second)
		if err != nil || m.Kind != kindHello {
			_ = conn.Close()
			continue
		}
		if m.Version != protocolVersion {
			_ = ch.send(message{Kind: kindAbort, Reason: fmt.Sprintf("rank 0 speaks control protocol %d, you speak %d", protocolVersion, m.Version)})
			_ = conn.Close()
			return nil, fmt.Errorf("rank %d speaks control protocol %d, rank 0 speaks %d", m.Rank, m.Version, protocolVersion)
		}
		if m.Rank < 1 || m.Rank >= nranks || r.workers[m.Rank] != nil {
			_ = ch.send(message{Kind: kindAbort, Reason: fmt.Sprintf("rank %d is not a free worker slot of %d", m.Rank, nranks)})
			_ = conn.Close()
			continue
		}
		r.workers[m.Rank] = ch
		r.hellos[m.Rank] = m
	}
	return r, nil
}

func (r *root) missing() []int {
	var out []int
	for i := 1; i < r.nranks; i++ {
		if r.workers[i] == nil {
			out = append(out, i)
		}
	}
	return out
}

// launch forwards one daemon command to the worker that owns host.
func (r *root) launch(host string, argv []string) (int, error) {
	rank, err := rankOfHost(host)
	if err != nil {
		return 0, err
	}
	ch := r.workers[rank]
	if ch == nil {
		return 0, fmt.Errorf("mpirun asked to launch on %q, rank %d, which never connected", host, rank)
	}
	ch.mu.Lock()
	defer ch.mu.Unlock()
	if err := ch.send(message{Kind: kindLaunch, Argv: argv}); err != nil {
		return 0, fmt.Errorf("rank %d: %w", rank, err)
	}
	reply, err := ch.recv(3 * time.Minute)
	if err != nil {
		return 0, fmt.Errorf("rank %d did not report its daemon launch: %w", rank, err)
	}
	if reply.Kind != kindLaunched {
		return 0, fmt.Errorf("rank %d refused the launch: %s", rank, reply.Reason)
	}
	return reply.Exit, nil
}

// end tells every worker the run is over and what it concluded.
func (r *root) end(outcome string) {
	for rank, ch := range r.workers {
		ch.mu.Lock()
		if err := ch.send(message{Kind: kindEnd, Outcome: outcome}); err != nil {
			logf("could not tell rank %d the run ended: %v", rank, err)
		}
		ch.mu.Unlock()
		_ = ch.conn.Close()
	}
}

func hostOfRank(rank int) string { return workerHostPrefix + strconv.Itoa(rank) }

func rankOfHost(host string) (int, error) {
	s, ok := strings.CutPrefix(host, workerHostPrefix)
	if !ok {
		return 0, fmt.Errorf("mpirun asked to launch on %q, which is not a worker label", host)
	}
	n, err := strconv.Atoi(s)
	if err != nil || n < 1 {
		return 0, fmt.Errorf("mpirun asked to launch on %q, which names no worker rank", host)
	}
	return n, nil
}

// serveAgents relays every burnin-mpi-agent invocation to its worker until ctx
// ends. Each agent connection carries exactly one request.
func serveAgents(ctx context.Context, ln net.Listener, r *root) {
	go func() { <-ctx.Done(); _ = ln.Close() }()
	for {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		go func(c net.Conn) {
			defer func() { _ = c.Close() }()
			ch := newChannel(c)
			m, err := ch.recv(30 * time.Second)
			if err != nil || m.Kind != kindAgent {
				return
			}
			code, err := r.launch(m.Host, m.Argv)
			if err != nil {
				logf("launch on %s failed: %v", m.Host, err)
				_ = ch.send(message{Kind: kindAbort, Reason: err.Error()})
				return
			}
			_ = ch.send(message{Kind: kindLaunched, Exit: code})
		}(conn)
	}
}

// runAgent is the process mpirun starts instead of ssh: argv is
// <host> <command words...>, exactly what an ssh agent receives.
func runAgent(args []string) int {
	if len(args) < 2 {
		fmt.Fprintf(os.Stderr, "%s: usage: %s <host> <command...>\n", agentName, agentName)
		return 255
	}
	conn, err := net.DialTimeout("unix", agentSocket, 10*time.Second)
	if err != nil {
		fmt.Fprintf(os.Stderr, "%s: rank 0's relay is not listening: %v\n", agentName, err)
		return 255
	}
	defer func() { _ = conn.Close() }()
	ch := newChannel(conn)
	if err := ch.send(message{Kind: kindAgent, Host: args[0], Argv: args[1:]}); err != nil {
		fmt.Fprintf(os.Stderr, "%s: %v\n", agentName, err)
		return 255
	}
	reply, err := ch.recv(4 * time.Minute)
	if err != nil {
		fmt.Fprintf(os.Stderr, "%s: no answer from rank 0's relay: %v\n", agentName, err)
		return 255
	}
	if reply.Kind != kindLaunched {
		fmt.Fprintf(os.Stderr, "%s: %s\n", agentName, reply.Reason)
		return 255
	}
	return reply.Exit
}

// ── worker ranks ────────────────────────────────────────────────────────────

// validateLaunch decides whether a worker will run what it was sent, and
// returns the shell text to run.
//
// PRRTE builds the remote command for a shell to re-parse — environment
// assignments joined with ';', then the daemon's absolute path and its
// arguments with MCA values quoted — which is why it is run by bash and not
// exec'd word by word. What is checked is what can be checked without
// reimplementing a shell: the daemon is this image's own prted, by absolute
// path, and there is no command substitution anywhere in the text.
func validateLaunch(argv []string) (string, error) {
	if len(argv) == 0 {
		return "", errors.New("empty launch command")
	}
	text := strings.Join(argv, " ")
	if len(text) > maxLaunchBytes {
		return "", fmt.Errorf("launch command is %d bytes, over the %d-byte bound", len(text), maxLaunchBytes)
	}
	if !strings.Contains(text, prtedPath+" ") {
		return "", fmt.Errorf("launch command does not start %s, the only daemon this runner will start", prtedPath)
	}
	for _, bad := range []string{"`", "$(", "\n", "\r", "\x00"} {
		if strings.Contains(text, bad) {
			return "", fmt.Errorf("launch command contains %q", bad)
		}
	}
	return text, nil
}

// launcher runs a validated daemon command; a variable so tests need no bash.
var launcher = func(text string) int {
	cmd := exec.Command("/bin/bash", "-c", text)
	cmd.Stdout = os.Stderr
	cmd.Stderr = os.Stderr
	if err := cmd.Run(); err != nil {
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			return ee.ExitCode()
		}
		logf("could not start the daemon: %v", err)
		return 255
	}
	return 0
}

// dialRoot connects to rank 0, retrying while DNS and the listener catch up:
// the root's name is published by the endpoint controller and can lag the pod.
func dialRoot(host string, port int, within time.Duration) (*channel, error) {
	deadline := time.Now().Add(within)
	addr := net.JoinHostPort(host, strconv.Itoa(port))
	var last error
	for attempt := 1; ; attempt++ {
		conn, err := net.DialTimeout("tcp", addr, 5*time.Second)
		if err == nil {
			return newChannel(conn), nil
		}
		last = err
		if time.Now().After(deadline) {
			return nil, fmt.Errorf("could not reach rank 0 at %s within %s: %w", addr, within, last)
		}
		if attempt == 1 || attempt%10 == 0 {
			logf("waiting for rank 0 at %s (attempt %d): %v", addr, attempt, err)
		}
		time.Sleep(time.Second)
	}
}

// serveRoot is a worker's whole life after hello: run the launches rank 0
// sends until it says the run is over. It returns the outcome rank 0
// reported, or an error if rank 0 was lost first.
func serveRoot(ch *channel, idle time.Duration) (string, error) {
	for {
		m, err := ch.recv(idle)
		if err != nil {
			return "", fmt.Errorf("lost rank 0 before it ended the run: %w", err)
		}
		switch m.Kind {
		case kindLaunch:
			text, verr := validateLaunch(m.Argv)
			if verr != nil {
				logf("refusing a launch from rank 0: %v", verr)
				if err := ch.send(message{Kind: kindAbort, Reason: verr.Error()}); err != nil {
					return "", err
				}
				continue
			}
			code := launcher(text)
			if err := ch.send(message{Kind: kindLaunched, Exit: code}); err != nil {
				return "", err
			}
		case kindEnd:
			return m.Outcome, nil
		case kindAbort:
			return "", fmt.Errorf("rank 0 aborted the run: %s", m.Reason)
		}
	}
}
