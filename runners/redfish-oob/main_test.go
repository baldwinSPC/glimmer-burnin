package main

import (
	"bytes"
	"context"
	"encoding/json"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// The fixtures are DMTF's own Redfish mockups (BSD-3-Clause, see
// testdata/dmtf/README.md), served unmodified by a TLS test server, with this
// project's own rack fixtures (testdata/rack/README.md) served in front of them
// where a file exists there. No test here reaches anything but that server.

const (
	testUser = "burnin"
	testPass = "not-a-real-password"
)

// mockBMC serves one DMTF mockup directory. Each request path
// /redfish/v1/<p> maps to testdata/dmtf/<mockup>/<p>/index.json; the query is
// ignored, as the DMTF mockup server ignores it.
type mockBMC struct {
	t      *testing.T
	srv    *httptest.Server
	dir    string
	over   string // testdata/rack/<mockup>: our fixtures, checked first
	mu     sync.Mutex
	gets   map[string]int
	mutate func(path string, nth int, doc map[string]any) // nth is 1-based per path
	raw    func(w http.ResponseWriter, r *http.Request) bool
}

func newMockBMC(t *testing.T, mockup string) *mockBMC {
	t.Helper()
	m := &mockBMC{t: t, dir: filepath.Join("testdata", "dmtf", mockup), over: filepath.Join("testdata", "rack", mockup), gets: map[string]int{}}
	m.srv = httptest.NewTLSServer(http.HandlerFunc(m.serve))
	t.Cleanup(m.srv.Close)
	return m
}

func (m *mockBMC) serve(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		m.t.Errorf("runner sent %s %s; it must only ever GET", r.Method, r.URL.Path)
		http.Error(w, "read-only", http.StatusMethodNotAllowed)
		return
	}
	if u, p, ok := r.BasicAuth(); !ok || u != testUser || p != testPass {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	if m.raw != nil && m.raw(w, r) {
		return
	}
	rel := strings.Trim(strings.TrimPrefix(r.URL.Path, "/redfish/v1"), "/")
	body, err := os.ReadFile(filepath.Join(m.over, filepath.FromSlash(rel), "index.json"))
	if err != nil {
		body, err = os.ReadFile(filepath.Join(m.dir, filepath.FromSlash(rel), "index.json"))
	}
	if err != nil {
		http.NotFound(w, r)
		return
	}
	m.mu.Lock()
	m.gets[r.URL.Path]++
	nth := m.gets[r.URL.Path]
	m.mu.Unlock()
	if m.mutate != nil {
		var doc map[string]any
		if err := json.Unmarshal(body, &doc); err != nil {
			m.t.Fatalf("fixture %s: %v", rel, err)
		}
		m.mutate(r.URL.Path, nth, doc)
		body, _ = json.Marshal(doc)
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(body) //nolint:gosec // G705: a test fixture serving canned JSON to the code under test
}

func (m *mockBMC) caPEM() string {
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: m.srv.Certificate().Raw}))
}

// cfg is a configuration trusting the mock's certificate, with a fake clock:
// each sleep advances it, so a "300 s" window runs instantly.
func (m *mockBMC) cfg(duration, poll time.Duration) config {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	var mu sync.Mutex
	return config{
		endpoint: m.srv.URL,
		username: testUser,
		password: testPass,
		caPEM:    m.caPEM(),
		duration: duration,
		poll:     poll,
		now: func() time.Time {
			mu.Lock()
			defer mu.Unlock()
			return now
		},
		sleep: func(_ context.Context, d time.Duration) {
			mu.Lock()
			defer mu.Unlock()
			now = now.Add(d)
		},
	}
}

type result struct {
	code    int
	out     string
	metrics map[string]string
}

func runCfg(t *testing.T, cfg config) result {
	t.Helper()
	var buf bytes.Buffer
	code := run(context.Background(), cfg, &buf)
	r := result{code: code, out: buf.String(), metrics: map[string]string{}}
	for _, line := range strings.Split(buf.String(), "\n") {
		if k, v, ok := strings.Cut(line, "="); ok && !strings.Contains(k, " ") {
			r.metrics[k] = v
		}
	}
	return r
}

func expect(t *testing.T, r result, want map[string]string) {
	t.Helper()
	for k, v := range want {
		got, ok := r.metrics[k]
		switch {
		case !ok:
			t.Errorf("%s: missing, want %q\n%s", k, v, r.out)
		case got != v:
			t.Errorf("%s = %q, want %q", k, got, v)
		}
	}
}

func TestLiquidCooledServerMockup(t *testing.T) {
	m := newMockBMC(t, "public-liquid-cooled-server")
	r := runCfg(t, m.cfg(0, 30*time.Second))
	if r.code != exitPass {
		t.Fatalf("exit %d\n%s", r.code, r.out)
	}
	expect(t, r, map[string]string{
		"redfishVersion":        "1.15.0",
		"redfishSamples":        "1",
		"redfishSampleFailures": "0",
		// Bay1 present and Health=Warning; Bay2 Absent (an empty bay, not a fault).
		"psuCount":     "1",
		"psuUnhealthy": "1",
		// The Failover group's State is UnavailableOffline with Bay2 absent.
		"psuRedundancyDegraded": "1",
		// One delivering supply: nothing to balance against.
		"psuImbalancePct": "n/a",
		"fanUnhealthy":    "0",
		"inletTempMaxC":   "24.8",
		"sensorsCritical": "0",
		// The cold-plate connectors report temperatures but no flow.
		"coolantFlowMinLpm": "n/a",
		// No leak detection, CDU or power shelf on this service.
		"leakDetectorCount":      "n/a",
		"leakDetectorsTriggered": "n/a",
		"cduUnhealthy":           "n/a",
		"powerShelfUnhealthy":    "n/a",
		// Members lists BMC, SS and BIOS.
		"redfishFirmwareComponents":        "3",
		"redfishFirmwareInventoryUnstable": "0",
		// Entries present before the window opened are not new.
		"selCriticalNew":      "0",
		"selWarningNew":       "0",
		"redfishOffHostLinks": "0",
	})
	if !strings.Contains(r.metrics["redfishFirmwareInventory"], "BMC=1.45.455b66-rev4") {
		t.Errorf("redfishFirmwareInventory = %q, want the BMC's version in it", r.metrics["redfishFirmwareInventory"])
	}
	if got := r.metrics["redfishOemVendors"]; got != "Chipwise,Contoso" {
		t.Errorf("redfishOemVendors = %q, want the OEM vendors (not OEM action names) as evidence", got)
	}
	if dt := r.metrics["coolantDeltaTMaxC"]; dt == "" || dt == "n/a" {
		t.Errorf("coolantDeltaTMaxC = %q, want the cold plates' delta-T", dt)
	}
	if !strings.HasPrefix(lastLine(r.out), "REDFISH_OOB_OK:") {
		t.Errorf("last line = %q, want the OK marker", lastLine(r.out))
	}
}

func TestCoolingUnitMockup(t *testing.T) {
	m := newMockBMC(t, "public-cooling-unit")
	r := runCfg(t, m.cfg(0, 30*time.Second))
	if r.code != exitPass {
		t.Fatalf("exit %d\n%s", r.code, r.out)
	}
	expect(t, r, map[string]string{
		// The CDU reports Health=Warning (a failed pump).
		"cduUnhealthy": "1",
		// Moisture and Overflow, each named both by Chassis/CDU/LeakDetectors and
		// by the LeakDetection group excerpt, counted once.
		"leakDetectorCount":        "2",
		"leakDetectorsTriggered":   "0",
		"leakDetectorFaults":       "0",
		"coolantFlowMinLpm":        "42",
		"coolantSupplyTempMaxC":    "30",
		"coolantDeltaTMaxC":        "18",
		"psuCount":                 "n/a",
		"redfishFirmwareInventory": "n/a",
		"selCriticalNew":           "0",
	})
}

func TestPowerShelfMockup(t *testing.T) {
	m := newMockBMC(t, "public-power-shelf")
	r := runCfg(t, m.cfg(0, 30*time.Second))
	if r.code != exitPass {
		t.Fatalf("exit %d\n%s", r.code, r.out)
	}
	expect(t, r, map[string]string{
		"powerShelfUnhealthy": "0",
		// Bay1 Enabled/OK; Bays 2-6 Absent.
		"psuCount":     "1",
		"psuUnhealthy": "0",
		// The NPlusM group reports State=Disabled: one supply carries no redundancy.
		"psuRedundancyDegraded": "1",
		"leakDetectorCount":     "n/a",
		"cduUnhealthy":          "n/a",
	})
}

func TestImbalanceIsSpreadOverMean(t *testing.T) {
	var s sample
	s.balance([]float64{900, 1100})
	if !s.imbalanceSeen || s.imbalancePct != 20 {
		t.Fatalf("imbalance = %v (%v), want 20%%", s.imbalancePct, s.imbalanceSeen)
	}
	s.balance([]float64{1000, 1000})
	if s.imbalancePct != 20 {
		t.Fatalf("a balanced subsystem lowered the worst imbalance to %v", s.imbalancePct)
	}
	var one sample
	one.balance([]float64{1000})
	if one.imbalanceSeen {
		t.Fatal("one supply has nothing to be imbalanced against")
	}
}

// A leak that appears in ONE sample mid-window is what the window is for.
func TestLeakDuringWindowIsReported(t *testing.T) {
	m := newMockBMC(t, "public-cooling-unit")
	m.mutate = func(path string, nth int, doc map[string]any) {
		if path == "/redfish/v1/Chassis/CDU/LeakDetectors/Moisture" && nth == 2 {
			doc["DetectorState"] = "Critical"
		}
	}
	r := runCfg(t, m.cfg(90*time.Second, 30*time.Second))
	if r.code != exitPass {
		t.Fatalf("exit %d\n%s", r.code, r.out)
	}
	expect(t, r, map[string]string{
		"redfishSamples":         "4",
		"leakDetectorsTriggered": "1",
	})
}

func TestFlowFloorIsTheWorstSample(t *testing.T) {
	m := newMockBMC(t, "public-cooling-unit")
	m.mutate = func(path string, nth int, doc map[string]any) {
		if path == "/redfish/v1/ThermalEquipment/CDUs/1/SecondaryCoolantConnectors/1" && nth == 3 {
			doc["FlowLitersPerMinute"] = map[string]any{"Reading": 7.5}
		}
	}
	r := runCfg(t, m.cfg(60*time.Second, 30*time.Second))
	expect(t, r, map[string]string{"coolantFlowMinLpm": "7.5"})
}

func TestNewCriticalLogEntryIsCounted(t *testing.T) {
	m := newMockBMC(t, "public-cooling-unit")
	m.mutate = func(path string, nth int, doc map[string]any) {
		if path == "/redfish/v1/Managers/CDU/LogServices/Log/Entries" && nth >= 2 {
			doc["Members"] = []any{map[string]any{
				"@odata.id": "/redfish/v1/Managers/CDU/LogServices/Log/Entries/9",
				"Id":        "9",
				"Severity":  "Critical",
				"Message":   "Leak detected",
			}}
		}
	}
	r := runCfg(t, m.cfg(0, 30*time.Second))
	expect(t, r, map[string]string{"selCriticalNew": "1", "selWarningNew": "0"})
}

// Certificate verification is on by default: without the CA bundle the mock's
// self-signed certificate is refused and nothing is measured.
func TestCertificateVerificationIsOnByDefault(t *testing.T) {
	m := newMockBMC(t, "public-liquid-cooled-server")
	cfg := m.cfg(0, 30*time.Second)
	cfg.caPEM = ""
	r := runCfg(t, cfg)
	if r.code != exitError {
		t.Fatalf("exit %d, want %d: an unverified BMC must not be read\n%s", r.code, exitError, r.out)
	}
	if len(r.metrics) != 0 {
		t.Errorf("printed metrics from an unverified endpoint: %v", r.metrics)
	}
}

func TestCABundleMustHoldACertificate(t *testing.T) {
	m := newMockBMC(t, "public-liquid-cooled-server")
	cfg := m.cfg(0, 30*time.Second)
	cfg.caPEM = "not a certificate"
	if r := runCfg(t, cfg); r.code != exitError {
		t.Fatalf("exit %d, want %d", r.code, exitError)
	}
}

func TestRefusedCredentialsAreAnError(t *testing.T) {
	m := newMockBMC(t, "public-liquid-cooled-server")
	cfg := m.cfg(0, 30*time.Second)
	cfg.password = "wrong"
	r := runCfg(t, cfg)
	if r.code != exitError || !strings.Contains(r.out, "refused the credentials") {
		t.Fatalf("exit %d, want %d with the reason\n%s", r.code, exitError, r.out)
	}
}

func TestEndpointMustBeHTTPS(t *testing.T) {
	for _, ep := range []string{
		"http://bmc.example",
		"bmc.example",
		"https://user@bmc.example",
		"https://bmc.example/redfish/v1",
		"https://bmc.example?x=1",
		"",
	} {
		cfg := config{endpoint: ep, username: testUser, password: testPass}
		if r := runCfg(t, cfg); r.code != exitError {
			t.Errorf("endpoint %q: exit %d, want %d", ep, r.code, exitError)
		}
	}
}

// A link naming another host is refused before any connection is attempted,
// and counted.
func TestOffHostLinkIsRefusedAndCounted(t *testing.T) {
	m := newMockBMC(t, "public-cooling-unit")
	m.mutate = func(path string, _ int, doc map[string]any) {
		if path == "/redfish/v1/ThermalEquipment/CDUs/1/SecondaryCoolantConnectors" {
			doc["Members"] = []any{map[string]any{"@odata.id": "https://elsewhere.invalid/redfish/v1/x"}}
		}
	}
	r := runCfg(t, m.cfg(0, 30*time.Second))
	if r.code != exitPass {
		t.Fatalf("exit %d\n%s", r.code, r.out)
	}
	expect(t, r, map[string]string{"redfishOffHostLinks": "1", "redfishSampleFailures": "1"})
}

func TestRedirectOffHostIsRefused(t *testing.T) {
	m := newMockBMC(t, "public-cooling-unit")
	m.raw = func(w http.ResponseWriter, r *http.Request) bool {
		if r.URL.Path == "/redfish/v1/ThermalEquipment" {
			// Same server, different host string: still not the configured host.
			//nolint:gosec // G710: the redirect IS the fixture: the runner must refuse to follow it off its host
			http.Redirect(w, r, strings.Replace(m.srv.URL, "127.0.0.1", "localhost", 1)+r.URL.Path, http.StatusFound)
			return true
		}
		return false
	}
	r := runCfg(t, m.cfg(0, 30*time.Second))
	if r.code != exitError || !strings.Contains(r.out, "not on the configured BMC host") {
		t.Fatalf("exit %d, want %d naming the refusal\n%s", r.code, exitError, r.out)
	}
}

func TestDialerRefusesAnyOtherAddress(t *testing.T) {
	base, err := parseEndpoint("https://127.0.0.1:1")
	if err != nil {
		t.Fatal(err)
	}
	c, err := newRedfishClient(base, testUser, testPass, "")
	if err != nil {
		t.Fatal(err)
	}
	_, err = c.http.Get("https://127.0.0.2:1/redfish/v1")
	if err == nil || !strings.Contains(err.Error(), errOffHost.Error()) {
		t.Fatalf("err = %v, want the dialer to refuse an address other than the endpoint", err)
	}
	// And the environment's proxy is never consulted.
	t.Setenv("HTTPS_PROXY", "http://127.0.0.1:9")
	if p := c.http.Transport.(*http.Transport).Proxy; p != nil {
		t.Fatal("transport has a proxy function; a proxy is a second host")
	}
}

// An incomplete discovery would make whole classes read n/a, which a
// RequiredIfMeasurable gate skips: it must be an Error instead.
func TestIncompleteDiscoveryIsAnError(t *testing.T) {
	m := newMockBMC(t, "public-cooling-unit")
	m.raw = func(w http.ResponseWriter, r *http.Request) bool {
		if r.URL.Path == "/redfish/v1/ThermalEquipment/CDUs" {
			http.Error(w, "busy", http.StatusServiceUnavailable)
			return true
		}
		return false
	}
	r := runCfg(t, m.cfg(0, 30*time.Second))
	if r.code != exitError {
		t.Fatalf("exit %d, want %d\n%s", r.code, exitError, r.out)
	}
}

// A resource that fails in some samples leaves the others' readings standing
// and is counted; one that fails in every sample is omitted, never n/a.
func TestFailedReadsAreOmittedNotNA(t *testing.T) {
	m := newMockBMC(t, "public-cooling-unit")
	discovered := false
	m.raw = func(w http.ResponseWriter, r *http.Request) bool {
		if r.URL.Path == "/redfish/v1/ThermalEquipment/CDUs/1" {
			if !discovered {
				discovered = true
				return false
			}
			http.Error(w, "busy", http.StatusServiceUnavailable)
			return true
		}
		return false
	}
	r := runCfg(t, m.cfg(30*time.Second, 30*time.Second))
	if r.code != exitPass {
		t.Fatalf("exit %d\n%s", r.code, r.out)
	}
	if v, ok := r.metrics["cduUnhealthy"]; ok {
		t.Errorf("cduUnhealthy = %q; a class whose every read failed must be omitted", v)
	}
	expect(t, r, map[string]string{"redfishSampleFailures": "2"})
}

func lastLine(s string) string {
	lines := strings.Split(strings.TrimRight(s, "\n"), "\n")
	return lines[len(lines)-1]
}
