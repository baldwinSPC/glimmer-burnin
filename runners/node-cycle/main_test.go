package main

import (
	"bytes"
	"context"
	"encoding/json"
	"encoding/pem"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/baldwinSPC/glimmer-burnin/pkg/runner"
)

// The fixtures are DMTF's own mockups, shared with redfish-oob (see
// ../redfish-oob/testdata/dmtf/README.md). No test here talks to a real BMC.
const dmtfMockups = "../redfish-oob/testdata/dmtf"

const (
	testUser = "admin"
	testPass = "pw-never-logged"
)

// mockBMC serves a DMTF mockup for GETs and records POSTs.
type mockBMC struct {
	t      *testing.T
	srv    *httptest.Server
	dir    string
	mu     sync.Mutex
	posts  []string // "path body"
	mutate func(path string, doc map[string]any)
	status int // POST status; 0 means 204
	extra  func(w http.ResponseWriter, r *http.Request) bool
}

func newMockBMC(t *testing.T, mockup string) *mockBMC {
	t.Helper()
	m := &mockBMC{t: t, dir: filepath.Join(dmtfMockups, mockup)}
	m.srv = httptest.NewTLSServer(http.HandlerFunc(m.serve))
	t.Cleanup(m.srv.Close)
	return m
}

func (m *mockBMC) serve(w http.ResponseWriter, r *http.Request) {
	if u, p, ok := r.BasicAuth(); !ok || u != testUser || p != testPass {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	if m.extra != nil && m.extra(w, r) {
		return
	}
	if r.Method == http.MethodPost {
		body, _ := io.ReadAll(r.Body)
		m.mu.Lock()
		m.posts = append(m.posts, r.URL.Path+" "+string(body))
		m.mu.Unlock()
		if m.status != 0 {
			w.WriteHeader(m.status)
			return
		}
		w.WriteHeader(http.StatusNoContent)
		return
	}
	rel := strings.Trim(strings.TrimPrefix(r.URL.Path, "/redfish/v1"), "/")
	body, err := os.ReadFile(filepath.Join(m.dir, filepath.FromSlash(rel), "index.json"))
	if err != nil {
		http.NotFound(w, r)
		return
	}
	if m.mutate != nil {
		var doc map[string]any
		if err := json.Unmarshal(body, &doc); err != nil {
			m.t.Fatalf("fixture %s: %v", rel, err)
		}
		m.mutate(r.URL.Path, doc)
		body, _ = json.Marshal(doc)
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(body) //nolint:gosec // G705: a test fixture serving canned JSON to the code under test
}

func (m *mockBMC) cfg(resetType string) resetConfig {
	return resetConfig{
		endpoint:  m.srv.URL,
		username:  testUser,
		password:  testPass,
		caPEM:     string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: m.srv.Certificate().Raw})),
		resetType: resetType,
	}
}

const mockSystem = "/redfish/v1/Systems/437XR1138R2"

// The DMTF liquid-cooled-server mockup advertises ForceRestart (among
// others) and is sent exactly that, to the advertised target, once.
func TestPowerCycleSendsTheAdvertisedResetToTheAdvertisedTarget(t *testing.T) {
	m := newMockBMC(t, "public-liquid-cooled-server")
	var out bytes.Buffer
	if code := runPowerCycle(context.Background(), m.cfg("ForceRestart"), &out); code != exitPass {
		t.Fatalf("exit %d, want 0:\n%s", code, out.String())
	}
	if len(m.posts) != 1 || m.posts[0] != mockSystem+`/Actions/ComputerSystem.Reset {"ResetType":"ForceRestart"}` {
		t.Fatalf("posts = %q", m.posts)
	}
	res := runner.Parse("node-cycle", out.String(), 0)
	if res.Verdict != runner.VerdictPass || !strings.Contains(res.Message, "accepted ResetType ForceRestart for "+mockSystem) {
		t.Errorf("verdict %v message %q", res.Verdict, res.Message)
	}
}

// The same mockup does NOT list PowerCycle. The schema lets a service accept
// an unlisted value and do "an implementation-specific default reset"; this
// runner refuses instead, and sends nothing.
func TestPowerCycleRefusesAResetTypeTheBMCDidNotAdvertise(t *testing.T) {
	m := newMockBMC(t, "public-liquid-cooled-server")
	var out bytes.Buffer
	code := runPowerCycle(context.Background(), m.cfg("PowerCycle"), &out)
	if code != exitError {
		t.Fatalf("exit %d, want 3", code)
	}
	if len(m.posts) != 0 {
		t.Errorf("posted %q after refusing", m.posts)
	}
	if !strings.Contains(out.String(), "does not advertise ResetType PowerCycle") ||
		!strings.Contains(out.String(), "ForceRestart") {
		t.Errorf("refusal does not say what was listed: %s", out.String())
	}
	if !strings.HasPrefix(out.String(), "NODE_CYCLE_ERROR:") {
		t.Errorf("no error marker: %s", out.String())
	}
}

// Allowable values may come from @Redfish.ActionInfo instead of the
// annotation; both are DMTF's.
func TestPowerCycleReadsAllowableValuesFromActionInfo(t *testing.T) {
	m := newMockBMC(t, "public-liquid-cooled-server")
	info := mockSystem + "/ResetActionInfo"
	m.mutate = func(path string, doc map[string]any) {
		if path != mockSystem {
			return
		}
		reset := doc["Actions"].(map[string]any)["#ComputerSystem.Reset"].(map[string]any)
		delete(reset, "ResetType@Redfish.AllowableValues")
		reset["@Redfish.ActionInfo"] = info
	}
	m.extra = func(w http.ResponseWriter, r *http.Request) bool {
		if r.URL.Path != info {
			return false
		}
		_, _ = w.Write([]byte(`{"@odata.id":"` + info + `","Parameters":[{"Name":"ResetType","AllowableValues":["On","PowerCycle","FullPowerCycle"]}]}`))
		return true
	}
	var out bytes.Buffer
	if code := runPowerCycle(context.Background(), m.cfg("FullPowerCycle"), &out); code != exitPass {
		t.Fatalf("exit %d:\n%s", code, out.String())
	}
	if len(m.posts) != 1 || !strings.HasSuffix(m.posts[0], `{"ResetType":"FullPowerCycle"}`) {
		t.Errorf("posts = %q", m.posts)
	}
}

func TestPowerCycleRefusesWhatItCannotDoSafely(t *testing.T) {
	for name, tc := range map[string]struct {
		mutate func(path string, doc map[string]any)
		cfg    func(resetConfig) resetConfig
		status int
		want   string
	}{
		"two systems behind one BMC": {
			mutate: func(path string, doc map[string]any) {
				if path == "/redfish/v1/Systems" {
					doc["Members"] = []any{map[string]any{"@odata.id": mockSystem}, map[string]any{"@odata.id": "/redfish/v1/Systems/2"}}
				}
			},
			want: "lists 2 systems",
		},
		"no allowable values at all": {
			mutate: func(path string, doc map[string]any) {
				if path == mockSystem {
					delete(doc["Actions"].(map[string]any)["#ComputerSystem.Reset"].(map[string]any), "ResetType@Redfish.AllowableValues")
				}
			},
			want: "advertises no allowable ResetType",
		},
		"an action target on another host": {
			mutate: func(path string, doc map[string]any) {
				if path == mockSystem {
					doc["Actions"].(map[string]any)["#ComputerSystem.Reset"].(map[string]any)["target"] = "https://elsewhere.example/redfish/v1/Systems/1/Actions/ComputerSystem.Reset"
				}
			},
			want: "not on the configured BMC host",
		},
		"wrong credentials": {
			cfg:  func(c resetConfig) resetConfig { c.password = "nope"; return c },
			want: "refused the credentials",
		},
		"plain http": {
			cfg: func(c resetConfig) resetConfig {
				c.endpoint = strings.Replace(c.endpoint, "https", "http", 1)
				return c
			},
			want: "only https",
		},
		"an unlisted reset type": {
			cfg:  func(c resetConfig) resetConfig { c.resetType = "Nmi"; return c },
			want: "is not PowerCycle, FullPowerCycle or ForceRestart",
		},
		"the BMC rejects the POST": {
			status: http.StatusBadRequest,
			want:   "HTTP 400",
		},
	} {
		t.Run(name, func(t *testing.T) {
			m := newMockBMC(t, "public-liquid-cooled-server")
			m.mutate = tc.mutate
			m.status = tc.status
			cfg := m.cfg("ForceRestart")
			if tc.cfg != nil {
				cfg = tc.cfg(cfg)
			}
			var out bytes.Buffer
			if code := runPowerCycle(context.Background(), cfg, &out); code != exitError {
				t.Fatalf("exit %d, want 3:\n%s", code, out.String())
			}
			if !strings.Contains(out.String(), tc.want) {
				t.Errorf("output %q does not contain %q", out.String(), tc.want)
			}
			if tc.status == 0 && len(m.posts) != 0 {
				t.Errorf("posted %q", m.posts)
			}
			if strings.Contains(out.String(), testPass) {
				t.Errorf("the password reached stdout")
			}
		})
	}
}

// ─── reboot ──────────────────────────────────────────────────────────────────

type fakeRebooter struct {
	init   string
	err    error
	sent   []syscall.Signal
	waited bool
}

func (f *fakeRebooter) initName() (string, error) { return f.init, f.err }
func (f *fakeRebooter) signalInit(s syscall.Signal) error {
	f.sent = append(f.sent, s)
	return nil
}
func (f *fakeRebooter) wait() { f.waited = true }

func TestRebootAsksSystemdAndNothingElse(t *testing.T) {
	f := &fakeRebooter{init: "systemd"}
	var out bytes.Buffer
	runReboot(f, &out)
	if len(f.sent) != 1 || f.sent[0] != syscall.Signal(39) {
		t.Fatalf("signals = %v, want exactly SIGRTMIN+5 (39)", f.sent)
	}
	if !f.waited || !strings.Contains(out.String(), "orderly reboot") {
		t.Errorf("did not announce and wait: %q", out.String())
	}

	for _, init := range []string{"init", "runit", "sh"} {
		f := &fakeRebooter{init: init}
		out.Reset()
		if code := runReboot(f, &out); code != exitError || len(f.sent) != 0 {
			t.Errorf("PID 1 %q: exit %d, signals %v — want a refusal and no signal", init, code, f.sent)
		}
	}
	f = &fakeRebooter{err: errors.New("no such file")}
	if code := runReboot(f, &out); code != exitError || len(f.sent) != 0 {
		t.Errorf("unreadable PID 1: exit %d, signals %v", code, f.sent)
	}
}

// ─── link flap ───────────────────────────────────────────────────────────────

type fakeLinks struct {
	ifaces   map[string][]net.IP
	defaults []string
	up       map[string]bool
	// retrainPolls is how many state polls after setting up the link takes to
	// report carrier; -1 never.
	retrainPolls int
	polls        int
	errs         []uint64
	// unreadable lists which errorCounters reads (0 the first) fail.
	unreadable map[int]bool
	errReads   int
	sets       []string
}

func (f *fakeLinks) exists(i string) bool                      { _, ok := f.ifaces[i]; return ok }
func (f *fakeLinks) defaultRouteInterfaces() ([]string, error) { return f.defaults, nil }
func (f *fakeLinks) addrs(i string) ([]net.IP, error)          { return f.ifaces[i], nil }
func (f *fakeLinks) setUp(i string, up bool) error {
	f.up[i] = up
	f.polls = 0
	if up {
		f.sets = append(f.sets, "up")
	} else {
		f.sets = append(f.sets, "down")
	}
	return nil
}
func (f *fakeLinks) state(i string) (bool, error) {
	if !f.up[i] {
		return false, nil
	}
	if len(f.sets) == 0 {
		return true, nil // before any flap
	}
	f.polls++
	return f.retrainPolls >= 0 && f.polls > f.retrainPolls, nil
}
func (f *fakeLinks) errorCounters(string) (uint64, error) {
	read := f.errReads
	f.errReads++
	if f.unreadable[read] {
		return 0, errors.New("statistics/rx_crc_errors: no such file or directory")
	}
	v := f.errs[0]
	if len(f.errs) > 1 {
		f.errs = f.errs[1:]
	}
	return v, nil
}

func newFakeLinks() *fakeLinks {
	return &fakeLinks{
		ifaces: map[string][]net.IP{
			"eno1":     {net.ParseIP("10.0.0.5")},
			"enp1s0f1": {net.ParseIP("192.168.50.5")},
			"ibp1s0":   nil,
		},
		defaults: []string{"eno1"},
		up:       map[string]bool{"eno1": true, "enp1s0f1": true, "ibp1s0": true},
		errs:     []uint64{100, 107},
	}
}

func flapCfg(iface string, count int) linkFlapConfig {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	return linkFlapConfig{
		iface: iface, count: count,
		holdDown: 5 * time.Second, linkTimeout: 10 * time.Second,
		protectedIPs: []string{"10.0.0.5", "fd00::5"},
		now:          func() time.Time { return now },
		sleep:        func(_ context.Context, d time.Duration) { now = now.Add(d) },
	}
}

func TestLinkFlapRefusesTheManagementPath(t *testing.T) {
	for name, tc := range map[string]struct {
		cfg  linkFlapConfig
		mut  func(*fakeLinks)
		want string
	}{
		"default route":      {cfg: flapCfg("eno1", 3), mut: func(f *fakeLinks) { f.ifaces["eno1"] = nil }, want: "default route"},
		"node IP":            {cfg: flapCfg("enp1s0f1", 3), mut: func(f *fakeLinks) { f.ifaces["enp1s0f1"] = []net.IP{net.ParseIP("10.0.0.5")} }, want: "Kubernetes knows this node by"},
		"node IPv6":          {cfg: flapCfg("ibp1s0", 3), mut: func(f *fakeLinks) { f.ifaces["ibp1s0"] = []net.IP{net.ParseIP("fd00::5")} }, want: "Kubernetes knows this node by"},
		"loopback":           {cfg: flapCfg("lo", 3), want: "not an interface"},
		"absent":             {cfg: flapCfg("eth9", 3), want: "does not exist"},
		"no protected IPs":   {cfg: func() linkFlapConfig { c := flapCfg("ibp1s0", 3); c.protectedIPs = nil; return c }(), want: "cannot be ruled out"},
		"already down":       {cfg: flapCfg("ibp1s0", 3), mut: func(f *fakeLinks) { f.up["ibp1s0"] = false }, want: "nothing to retrain"},
		"IPv6 default route": {cfg: flapCfg("ibp1s0", 3), mut: func(f *fakeLinks) { f.defaults = append(f.defaults, "ibp1s0") }, want: "default route"},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFakeLinks()
			if tc.mut != nil {
				tc.mut(f)
			}
			var out bytes.Buffer
			if code := runLinkFlap(context.Background(), tc.cfg, f, &out); code != exitError {
				t.Fatalf("exit %d, want 3:\n%s", code, out.String())
			}
			if !strings.Contains(out.String(), tc.want) {
				t.Errorf("output %q does not contain %q", out.String(), tc.want)
			}
			if len(f.sets) != 0 {
				t.Errorf("touched the link: %v", f.sets)
			}
		})
	}
}

func TestLinkFlapMeasuresRetrainAndErrors(t *testing.T) {
	f := newFakeLinks()
	f.retrainPolls = 3 // carrier on the 4th poll, 100 ms apart
	var out bytes.Buffer
	code := runLinkFlap(context.Background(), flapCfg("enp1s0f1", 4), f, &out)
	if code != exitPass {
		t.Fatalf("exit %d:\n%s", code, out.String())
	}
	res := runner.Parse("node-cycle", out.String(), code)
	want := map[string]string{
		"linkFlapsCompleted": "4", "linkFlapFailures": "0",
		"linkRetrainMaxS": "0.300", "linkRetrainMeanS": "0.300", "linkErrorsDelta": "7",
	}
	for k, v := range want {
		if res.Metrics[k] != v {
			t.Errorf("%s = %q, want %q (all: %v)", k, res.Metrics[k], v, res.Metrics)
		}
	}
	if got := strings.Join(f.sets, ","); got != "down,up,down,up,down,up,down,up,up" {
		t.Errorf("link operations = %s, want four flaps then a final up", got)
	}
}

// A link that does not retrain within the timeout is the hardware verdict,
// and the interface is still set up on the way out.
func TestLinkFlapThatDoesNotRetrainFails(t *testing.T) {
	f := newFakeLinks()
	f.retrainPolls = -1
	var out bytes.Buffer
	code := runLinkFlap(context.Background(), flapCfg("enp1s0f1", 2), f, &out)
	if code != exitFail {
		t.Fatalf("exit %d, want 1:\n%s", code, out.String())
	}
	res := runner.Parse("node-cycle", out.String(), code)
	if res.Verdict != runner.VerdictFail || res.Metrics["linkFlapFailures"] != "2" {
		t.Errorf("verdict %v metrics %v", res.Verdict, res.Metrics)
	}
	if _, ok := res.Metrics["linkRetrainMaxS"]; ok {
		t.Errorf("reported a retrain time for links that never retrained")
	}
	if f.sets[len(f.sets)-1] != "up" {
		t.Errorf("left the link %s", f.sets[len(f.sets)-1])
	}
}

// An error counter that cannot be read, before the flaps or after them, makes
// linkErrorsDelta unknown: it is omitted, never reported as zero errors and
// never declared n/a, while the retrain measurements still stand.
func TestLinkFlapOmitsAnUnreadableErrorCounter(t *testing.T) {
	// The readable side is chosen so that treating the failed read as 0 would
	// print a plausible delta: 7 errors, or a clean 0.
	for name, tc := range map[string]struct {
		unreadable map[int]bool
		readable   uint64
	}{
		"before": {unreadable: map[int]bool{0: true}, readable: 7},
		"after":  {unreadable: map[int]bool{1: true}, readable: 0},
		"both":   {unreadable: map[int]bool{0: true, 1: true}},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFakeLinks()
			f.unreadable = tc.unreadable
			f.errs = []uint64{tc.readable}
			var out bytes.Buffer
			code := runLinkFlap(context.Background(), flapCfg("enp1s0f1", 2), f, &out)
			if code != exitPass {
				t.Fatalf("exit %d, want 0:\n%s", code, out.String())
			}
			if strings.Contains(out.String(), "linkErrorsDelta") {
				t.Errorf("printed linkErrorsDelta from an unreadable counter:\n%s", out.String())
			}
			res := runner.Parse("node-cycle", out.String(), code)
			if _, ok := res.Metrics["linkErrorsDelta"]; ok {
				t.Errorf("linkErrorsDelta = %q, want it omitted", res.Metrics["linkErrorsDelta"])
			}
			if res.Metrics["linkFlapsCompleted"] != "2" {
				t.Errorf("linkFlapsCompleted = %q, want 2 (all: %v)", res.Metrics["linkFlapsCompleted"], res.Metrics)
			}
		})
	}
}

func TestParseDefaultRoutes(t *testing.T) {
	v4 := "Iface\tDestination\tGateway \tFlags\tRefCnt\tUse\tMetric\tMask\t\tMTU\tWindow\tIRTT\n" +
		"eno1\t00000000\t0100000A\t0003\t0\t0\t100\t00000000\t0\t0\t0\n" +
		"eno1\t0000000A\t00000000\t0001\t0\t0\t100\t00FFFFFF\t0\t0\t0\n" +
		"ibp1s0\t0032A8C0\t00000000\t0001\t0\t0\t0\t00FFFFFF\t0\t0\t0\n"
	v6 := "00000000000000000000000000000000 00 00000000000000000000000000000000 00 fe800000000000000000000000000001 00000400 00000001 00000000 00000003 enp9s0\n" +
		"fd000000000000000000000000000000 40 00000000000000000000000000000000 00 00000000000000000000000000000000 00000100 00000001 00000000 00000001 ibp1s0\n" +
		"00000000000000000000000000000000 00 00000000000000000000000000000000 00 00000000000000000000000000000000 ffffffff 00000001 00000000 00200200 lo\n"
	if got := strings.Join(parseDefaultRoutes(v4, v6), ","); got != "eno1,enp9s0" {
		t.Errorf("default routes = %s, want eno1,enp9s0", got)
	}
}

func TestUnknownActionIsAnError(t *testing.T) {
	var out bytes.Buffer
	if code := run(context.Background(), "unplug", &out); code != exitError {
		t.Errorf("exit %d", code)
	}
	if res := runner.Parse("node-cycle", out.String(), exitError); res.Verdict != runner.VerdictError {
		t.Errorf("verdict %v", res.Verdict)
	}
}

// A SIGTERM mid-window (main wires it to ctx) is an Error that prints no
// measurand, and the link is set up again on the way out — including when it
// lands in the LAST flap's retrain wait, where breaking the wait without a
// retrain must not be counted as a link that failed to retrain (a Fail).
func TestLinkFlapInterruptedMidWindowIsAnErrorWithNoMeasurand(t *testing.T) {
	for name, tc := range map[string]struct{ count, cancelAt int }{
		"during the first hold-down":     {count: 2, cancelAt: 1},
		"during the last flap's retrain": {count: 1, cancelAt: 3},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFakeLinks()
			f.retrainPolls = -1 // never retrains, so the last flap is still waiting when the signal lands
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			cfg := flapCfg("enp1s0f1", tc.count)
			sleeps := 0
			inner := cfg.sleep
			cfg.sleep = func(c context.Context, d time.Duration) {
				sleeps++
				if sleeps == tc.cancelAt {
					cancel()
				}
				inner(c, d)
			}
			var out bytes.Buffer
			code := runLinkFlap(ctx, cfg, f, &out)
			if code != exitError {
				t.Fatalf("exit %d, want 3:\n%s", code, out.String())
			}
			res := runner.Parse("node-cycle", out.String(), code)
			if res.Verdict != runner.VerdictError {
				t.Errorf("verdict %v, want Error", res.Verdict)
			}
			for _, k := range []string{"linkFlapsCompleted", "linkFlapFailures", "linkRetrainMaxS",
				"linkRetrainMeanS", "linkErrorsDelta"} {
				if strings.Contains(out.String(), k+"=") {
					t.Errorf("printed %s on an interrupted window:\n%s", k, out.String())
				}
			}
			if f.sets[len(f.sets)-1] != "up" {
				t.Errorf("left the link %s", f.sets[len(f.sets)-1])
			}
		})
	}
}
