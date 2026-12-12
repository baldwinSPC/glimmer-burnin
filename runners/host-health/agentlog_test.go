package main

import (
	"bytes"
	"encoding/json"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/baldwinSPC/glimmer-burnin/pkg/nodeagent"
)

func TestAgentProtocolMatchesTheAgent(t *testing.T) {
	if agentKmsgSchema != nodeagent.KmsgSchema {
		t.Errorf("agentKmsgSchema = %q, pkg/nodeagent says %q", agentKmsgSchema, nodeagent.KmsgSchema)
	}
	if defaultNodeAgentSocket != nodeagent.DefaultSocket {
		t.Errorf("defaultNodeAgentSocket = %q, pkg/nodeagent says %q", defaultNodeAgentSocket, nodeagent.DefaultSocket)
	}
}

// serveAgent serves h on a unix socket and returns its path. Socket paths are
// short (104 bytes on darwin), so it is not under t.TempDir.
func serveAgent(t *testing.T, h http.Handler) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "hh")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	sock := filepath.Join(dir, "a.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: h, ReadHeaderTimeout: 5 * time.Second}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })
	return sock
}

// realAgent runs pkg/nodeagent's own handler over a kernel log file.
func realAgent(t *testing.T, kmsg string) string {
	t.Helper()
	a := nodeagent.New(nodeagent.Config{StateDir: t.TempDir(), KmsgPath: kmsg})
	return serveAgent(t, a.Handler())
}

// agentFixture is the e2e fixture with the kernel log read through the real
// agent. The direct kmsg path stays readable, so a test can tell which source
// was used.
func agentFixture(t *testing.T) (*e2eFixture, string) {
	t.Helper()
	f := newE2EFixture(t, healthyGPU(), "0")
	agentLog := filepath.Join(t.TempDir(), "agent-kmsg")
	mustWrite(t, agentLog, "6,1,1,-;systemd[1]: Started something\n")
	f.cfg.agentSocket = realAgent(t, agentLog)
	return f, agentLog
}

func TestRunReadsTheKernelLogThroughTheAgent(t *testing.T) {
	f, agentLog := agentFixture(t)
	// The fault reaches only the agent's log. Counted, it proves the agent
	// was the source; the direct log stays clean.
	f.cfg.sleep = func(time.Duration) {
		appendTo(t, agentLog, "4,2,2,-;NVRM: Xid (PCI:0000:01:00): 79, pid=1, GPU has fallen off the bus.\n")
	}
	var buf bytes.Buffer
	code := run(f.cfg, &buf)
	out := buf.String()
	if code != exitFail {
		t.Fatalf("exit = %d, want %d\n%s", code, exitFail, out)
	}
	for _, want := range []string{"xid_source=agent", keyXidCount + "=1", "xid_preexisting=0"} {
		if !strings.Contains(out, want+"\n") {
			t.Errorf("output missing %q:\n%s", want, out)
		}
	}
}

func TestRunThroughACleanAgentPasses(t *testing.T) {
	f, _ := agentFixture(t)
	// A fault in the direct log only: with the agent present it is not read.
	appendTo(t, f.kmsgPath, "4,2,2,-;NVRM: Xid (PCI:0000:01:00): 79, pid=1, GPU has fallen off the bus.\n")
	var buf bytes.Buffer
	if code := run(f.cfg, &buf); code != exitPass {
		t.Fatalf("exit = %d, want 0\n%s", code, buf.String())
	}
	if !strings.Contains(buf.String(), "xid_source=agent\n") || !strings.Contains(buf.String(), keyXidCount+"=0\n") {
		t.Errorf("want xid_source=agent and xid_count=0:\n%s", buf.String())
	}
}

func TestRunWithNoAgentSocketReadsDirectly(t *testing.T) {
	f := newE2EFixture(t, healthyGPU(), "0")
	f.cfg.agentSocket = filepath.Join(t.TempDir(), "agent.sock") // nothing there
	var buf bytes.Buffer
	if code := run(f.cfg, &buf); code != exitPass {
		t.Fatalf("exit = %d, want 0\n%s", code, buf.String())
	}
	if !strings.Contains(buf.String(), "xid_source=kmsg\n") {
		t.Errorf("with no socket the direct source must be read:\n%s", buf.String())
	}
}

// fakeAgent answers each GET /v1/kmsg with the next of answers, the last one
// repeating.
func fakeAgent(t *testing.T, answers ...func(w http.ResponseWriter)) string {
	t.Helper()
	var mu sync.Mutex
	i := 0
	return serveAgent(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/kmsg" {
			http.NotFound(w, r)
			return
		}
		mu.Lock()
		a := answers[min(i, len(answers)-1)]
		i++
		mu.Unlock()
		a(w)
	}))
}

func kmsgAnswer(oldest, newest uint64, overrun bool, records ...string) func(http.ResponseWriter) {
	return func(w http.ResponseWriter) {
		res := map[string]any{"schema": agentKmsgSchema, "source": "/dev/kmsg", "overrun": overrun, "records": records}
		if records == nil {
			res["records"] = []string{}
		}
		if newest > 0 {
			res["oldest"], res["newest"] = oldest, newest
		}
		_ = json.NewEncoder(w).Encode(res)
	}
}

func rawAnswer(code int, body string) func(http.ResponseWriter) {
	return func(w http.ResponseWriter) {
		w.WriteHeader(code)
		_, _ = w.Write([]byte(body))
	}
}

// An agent that is there but cannot be used leaves the node unjudged, even
// with a readable direct kernel log and every other probe clean.
func TestAnAgentThatAnswersBadlyIsErrorNotAFallback(t *testing.T) {
	base := kmsgAnswer(1, 2, false, "6,1,1,-;a", "6,2,2,-;b")
	staleSocket := func(t *testing.T) string {
		// A socket file left by an agent that is no longer listening.
		dir, err := os.MkdirTemp("", "hh")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.RemoveAll(dir) })
		sock := filepath.Join(dir, "a.sock")
		ln, err := net.Listen("unix", sock)
		if err != nil {
			t.Fatal(err)
		}
		ln.(*net.UnixListener).SetUnlinkOnClose(false)
		_ = ln.Close()
		return sock
	}
	cases := []struct {
		name   string
		socket func(t *testing.T) string
		want   string
	}{
		{"not listening", staleSocket, "asking the node agent"},
		{"an error status", func(t *testing.T) string {
			return fakeAgent(t, rawAnswer(http.StatusServiceUnavailable, "opening /dev/kmsg: permission denied"))
		}, "503"},
		{"another schema", func(t *testing.T) string {
			return fakeAgent(t, rawAnswer(http.StatusOK, `{"schema":"something/v9","records":[]}`))
		}, "something/v9"},
		{"not JSON", func(t *testing.T) string { return fakeAgent(t, rawAnswer(http.StatusOK, "<html>")) }, "does not parse"},
		{"no record list", func(t *testing.T) string {
			return fakeAgent(t, rawAnswer(http.StatusOK, `{"schema":"`+agentKmsgSchema+`"}`))
		}, "no record list"},
		{"an overrun", func(t *testing.T) string { return fakeAgent(t, kmsgAnswer(1, 2, true, "6,1,1,-;a", "6,2,2,-;b")) }, "overwrote"},
		{"a gap between the reads", func(t *testing.T) string {
			return fakeAgent(t, base, kmsgAnswer(10, 11, false, "6,10,10,-;c", "6,11,11,-;d"))
		}, "records 3 to 9"},
		{"a log that went backwards", func(t *testing.T) string { return fakeAgent(t, base, kmsgAnswer(0, 0, false)) }, "went backwards"},
		{"a record already seen", func(t *testing.T) string {
			return fakeAgent(t, base, kmsgAnswer(1, 3, false, "6,2,2,-;b", "6,3,3,-;c"))
		}, "out of order"},
		{"an unparseable record", func(t *testing.T) string {
			return fakeAgent(t, kmsgAnswer(1, 1, false, "NVRM: Xid without a header"))
		}, "does not parse"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newE2EFixture(t, healthyGPU(), "0")
			f.cfg.agentSocket = tc.socket(t)
			var buf bytes.Buffer
			code := run(f.cfg, &buf)
			out := buf.String()
			if code != exitError {
				t.Fatalf("exit = %d, want %d (Error)\n%s", code, exitError, out)
			}
			if !strings.Contains(out, "xid_source=agent\n") {
				t.Errorf("the agent must stay the named source, never a fallback:\n%s", out)
			}
			if strings.Contains(out, "\n"+keyXidCount+"=") {
				t.Errorf("xid_count must be omitted when the agent's answer was not used:\n%s", out)
			}
			last := out[strings.LastIndex(strings.TrimRight(out, "\n"), "\n")+1:]
			if !strings.HasPrefix(last, "HOST_HEALTH_ERROR: ") || !strings.Contains(last, "node agent") || !strings.Contains(out, tc.want) {
				t.Errorf("the verdict must say the node agent's answer was unusable (%q):\n%s", tc.want, out)
			}
		})
	}
}

// A measured fault still wins over an unusable agent, as it does over every
// other unjudged reason.
func TestAFaultStillFailsBesideAnUnusableAgent(t *testing.T) {
	gpu := healthyGPU()
	gpu[fECCUncAgg] = "3"
	f := newE2EFixture(t, gpu, "0")
	f.cfg.agentSocket = fakeAgent(t, rawAnswer(http.StatusServiceUnavailable, "no"))
	var buf bytes.Buffer
	if code := run(f.cfg, &buf); code != exitFail {
		t.Fatalf("exit = %d, want %d\n%s", code, exitFail, buf.String())
	}
}

func TestAgentSocketPresent(t *testing.T) {
	dir := t.TempDir()
	if agentSocketPresent("") || agentSocketPresent(filepath.Join(dir, "absent")) {
		t.Error("an empty or absent path is no agent")
	}
	p := filepath.Join(dir, "file")
	mustWrite(t, p, "")
	if !agentSocketPresent(p) {
		t.Error("anything at the path is the agent's mount, usable or not")
	}
}
