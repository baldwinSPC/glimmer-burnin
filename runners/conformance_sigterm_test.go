// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package runners

import (
	"bufio"
	"encoding/pem"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// The fixtures the SIGTERM mid-window cases of the Go runners need: a signal
// that lands only once the runner is provably inside its window, a Redfish
// BMC to sample, and the two ends of tcp-baseline's rendezvous.

// sigtermWhenFile sends SIGTERM once {dir}/rel exists, the runner's own
// evidence that its window has opened (the scratch file a disk runner writes
// through, a fake tool that has started), plus settle so the signal lands
// inside the work rather than on its first instruction. If the file never
// appears within `within` the signal is sent anyway: the run still ends, and
// the case's marker is what shows whether the window was reached.
func sigtermWhenFile(rel string, settle, within time.Duration) func(*caseDirs, *os.Process) {
	return func(c *caseDirs, p *os.Process) {
		path := filepath.Join(c.dir, rel)
		deadline := time.Now().Add(within)
		for time.Now().Before(deadline) {
			if _, err := os.Stat(path); err == nil {
				break
			}
			time.Sleep(50 * time.Millisecond)
		}
		time.Sleep(settle)
		_ = p.Signal(sigterm)
	}
}

// redfishWindowFile is written by redfishBMC once the runner is sampling.
const redfishWindowFile = "redfish-window-open"

// redfishBMC serves a DMTF mockup from runners/redfish-oob/testdata over TLS,
// as that runner's own tests do, and publishes {bmcAddr} and {bmcCA} (the
// server's certificate, the one trust root the runner is handed).
//
// Discovery reads each resource once, and the firmware inventory and event
// logs are read once before the window and once after it, so a resource
// served a THIRD time is being sampled: the window is open, and the fixture
// says so by writing redfishWindowFile.
func redfishBMC(mockup string) func(*testing.T, *caseDirs) {
	return func(t *testing.T, c *caseDirs) {
		root := filepath.Join("redfish-oob", "testdata", "dmtf", mockup)
		var mu sync.Mutex
		gets := map[string]int{}
		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if u, p, ok := r.BasicAuth(); !ok || u != "burnin" || p != "not-a-secret" {
				http.Error(w, "unauthorized", http.StatusUnauthorized)
				return
			}
			rel := strings.Trim(strings.TrimPrefix(r.URL.Path, "/redfish/v1"), "/")
			if strings.Contains(rel, "..") {
				http.NotFound(w, r)
				return
			}
			body, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(rel), "index.json")) //nolint:gosec // under testdata
			if err != nil {
				http.NotFound(w, r)
				return
			}
			mu.Lock()
			gets[r.URL.Path]++
			sampled := gets[r.URL.Path] >= 3
			mu.Unlock()
			if sampled {
				_ = os.WriteFile(filepath.Join(c.dir, redfishWindowFile), nil, 0o600)
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write(body) //nolint:gosec // G705: a fixture serving testdata JSON to the runner under test
		}))
		t.Cleanup(srv.Close)
		if c.vars == nil {
			c.vars = map[string]string{}
		}
		c.vars["bmcAddr"] = srv.Listener.Addr().String()
		c.vars["bmcCA"] = string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw}))
	}
}

// iperfStartedFile is written by tcpBaselinePeer's fake iperf3 as it starts.
const iperfStartedFile = "iperf-started"

// tcpBaselinePeer is the server end of tcp-baseline's Pair, as the client
// meets it: a guard port that answers the hello with OK (the server's path is
// safe), and an iperf3 port that accepts. Its fake iperf3 marks that the
// window has opened and then runs until it is killed, as a long measurement
// does. Publishes {guardPort} and {iperfPort}.
func tcpBaselinePeer(t *testing.T, c *caseDirs) {
	listen := func() net.Listener {
		l, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = l.Close() })
		return l
	}
	guard, iperf := listen(), listen()
	go func() {
		for {
			conn, err := guard.Accept()
			if err != nil {
				return
			}
			go func(conn net.Conn) {
				defer func() { _ = conn.Close() }()
				_ = conn.SetDeadline(time.Now().Add(10 * time.Second))
				if line, err := bufio.NewReader(conn).ReadString('\n'); err == nil && strings.TrimSpace(line) == "HELLO" {
					_, _ = fmt.Fprintln(conn, "OK")
				}
			}(conn)
		}
	}()
	go func() {
		for {
			conn, err := iperf.Accept()
			if err != nil {
				return
			}
			_ = conn.Close()
		}
	}()
	if c.vars == nil {
		c.vars = map[string]string{}
	}
	_, c.vars["guardPort"], _ = net.SplitHostPort(guard.Addr().String())
	_, c.vars["iperfPort"], _ = net.SplitHostPort(iperf.Addr().String())
	c.script(t, "iperf3", ": > "+filepath.Join(c.dir, iperfStartedFile)+"\nexec /bin/sleep 300")
}
