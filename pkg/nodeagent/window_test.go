package nodeagent

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"math"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/baldwinSPC/glimmer-burnin/pkg/contract"
	"github.com/baldwinSPC/glimmer-burnin/pkg/nodetelemetry"
)

// edacRising is a node whose corrected-error counter rises by one per sample
// and which has no NVMe controller.
type edacRising struct {
	mu sync.Mutex
	n  float64
}

func (*edacRising) Name() string { return "edac" }
func (e *edacRising) Collect(_ context.Context, _ nodetelemetry.Env, s *nodetelemetry.Sample) {
	e.mu.Lock()
	e.n++
	v := e.n
	e.mu.Unlock()
	s.Set("edac.correctedErrors", "0", v)
	s.Unread("nvme.compositeTempC", "", "no NVMe controller on this node")
}

func windowAgent(t *testing.T, mutate func(*Config)) (*Agent, Client) {
	t.Helper()
	// Unix socket paths are short (104 bytes on darwin); t.TempDir can exceed it.
	dir, err := os.MkdirTemp("", "nw")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	cfg := Config{
		StateDir: filepath.Join(dir, "state"), Host: hostOpts(t.TempDir(), t.TempDir()),
		SMI: noSMI, Collectors: []nodetelemetry.Collector{&edacRising{}},
	}
	if mutate != nil {
		mutate(&cfg)
	}
	a := New(cfg)
	sock := filepath.Join(dir, "a.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: a.Handler(), ReadHeaderTimeout: time.Second}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })
	return a, Client{Socket: sock}
}

// A window opened over the socket folds exactly the samples taken while it
// was open into the same node* aggregates `burnin run` produces: a counter's
// increase, and n/a with the reason for a field the node could not read.
func TestWindowOverTheSocketFoldsOnlyItsOwnSamples(t *testing.T) {
	a, c := windowAgent(t, nil)
	ctx := context.Background()
	a.sampler.Sample(ctx) // before the window: not counted

	w, err := c.OpenWindow(ctx, "thermal-soak", 2, time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	if w.ID == "" || w.Test != "thermal-soak" || w.Attempt != 2 || w.Opened.IsZero() || !w.Closed.IsZero() {
		t.Fatalf("opened = %+v", w)
	}
	for i := 0; i < 3; i++ {
		a.sampler.Sample(ctx)
	}

	resp, err := c.http().Get("http://agent/v1/windows/" + w.ID + "/series")
	if err != nil {
		t.Fatal(err)
	}
	var lines []string
	sc := bufio.NewScanner(resp.Body)
	for sc.Scan() {
		lines = append(lines, sc.Text())
	}
	_ = resp.Body.Close()
	if len(lines) != 4 || !strings.Contains(lines[0], `"schema":"glimmer.node-telemetry"`) || !strings.Contains(lines[0], `"test":"thermal-soak"`) {
		t.Fatalf("series while open = %q, want a header and three samples", lines)
	}

	got, err := c.CloseWindow(ctx, w.ID)
	if err != nil {
		t.Fatal(err)
	}
	a.sampler.Sample(ctx) // after the window: not counted
	if got.Samples != 3 || got.Closed.IsZero() {
		t.Errorf("closed = %+v, want 3 samples", got)
	}
	if v := got.Metrics["nodeEdacCorrectedErrors"]; v != "2" {
		t.Errorf("nodeEdacCorrectedErrors = %q, want 2 (the increase over three readings)", v)
	}
	if v := got.Metrics["nodeNvmeTempC"]; v != nodetelemetry.NotAvailable {
		t.Errorf("nodeNvmeTempC = %q, want n/a, never zero", v)
	}
	if !strings.Contains(got.Reasons["nodeNvmeTempC"], "no NVMe controller") {
		t.Errorf("reason = %q", got.Reasons["nodeNvmeTempC"])
	}

	again, err := c.CloseWindow(ctx, w.ID)
	if err != nil || again.Samples != 3 || again.Metrics["nodeEdacCorrectedErrors"] != "2" {
		t.Errorf("second close = %+v, %v; want the same result", again, err)
	}
	if _, err := c.CloseWindow(ctx, "never-opened"); err == nil || !strings.Contains(err.Error(), "410") {
		t.Errorf("closing an unknown window: %v, want 410 Gone", err)
	}
}

// An abandoned window cannot hold the agent: opening past MaxWindows evicts
// the oldest, and the consumer that owned it learns so instead of reading an
// empty window as a clean one.
func TestOpeningPastTheBoundEvictsTheOldestWindow(t *testing.T) {
	_, c := windowAgent(t, func(cfg *Config) { cfg.MaxWindows = 1 })
	ctx := context.Background()
	first, err := c.OpenWindow(ctx, "a", 1, time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	second, err := c.OpenWindow(ctx, "b", 1, time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.CloseWindow(ctx, first.ID); err == nil {
		t.Error("the evicted window still closed")
	}
	if _, err := c.CloseWindow(ctx, second.ID); err != nil {
		t.Errorf("the newer window: %v", err)
	}
}

// A long soak's series is cut at its bound and says so; its aggregates do
// not depend on the series and are unchanged.
func TestSeriesIsBoundedAndTheCutIsReported(t *testing.T) {
	a, c := windowAgent(t, func(cfg *Config) { cfg.SeriesLimit = 64 })
	ctx := context.Background()
	w, err := c.OpenWindow(ctx, "soak", 1, time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 5; i++ {
		a.sampler.Sample(ctx)
	}
	got, err := c.CloseWindow(ctx, w.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !got.SeriesTruncated {
		t.Error("a series past its bound was not reported truncated")
	}
	if got.Samples != 5 || got.Metrics["nodeEdacCorrectedErrors"] != "4" {
		t.Errorf("aggregates changed by the cut: %+v", got)
	}
	if b, _ := a.windows.seriesOf(w.ID); len(b) > 64 {
		t.Errorf("series holds %d bytes, bound 64", len(b))
	}
}

// The agent runs its sampler for as long as it serves: a window opened over
// a running agent's socket receives samples without anyone calling Sample.
func TestRunSamplesTheNodeForWindows(t *testing.T) {
	dir, err := os.MkdirTemp("", "nr")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	sock := filepath.Join(dir, "a.sock")
	k := &fakeKmsg{done: make(chan struct{})}
	defer close(k.done)
	a := New(Config{
		Socket: sock, StateDir: filepath.Join(dir, "state"), Interval: time.Hour,
		TelemetryInterval: 10 * time.Millisecond,
		Host:              hostOpts(t.TempDir(), procWithBoot(t, "boot-a")),
		SMI:               noSMI, Kmsg: k, Collectors: []nodetelemetry.Collector{&edacRising{}},
	})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- a.Run(ctx) }()
	defer func() {
		cancel()
		if err := <-done; err != nil {
			t.Errorf("Run: %v", err)
		}
	}()

	c := Client{Socket: sock, Timeout: time.Second}
	var w WindowResult
	deadline := time.Now().Add(5 * time.Second)
	for w, err = c.OpenWindow(ctx, "t", 1, time.Time{}); err != nil; w, err = c.OpenWindow(ctx, "t", 1, time.Time{}) {
		if time.Now().After(deadline) {
			t.Fatalf("agent never served: %v", err)
		}
		time.Sleep(10 * time.Millisecond)
	}
	time.Sleep(100 * time.Millisecond)
	got, err := c.CloseWindow(ctx, w.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Samples < 2 || got.Metrics["nodeEdacCorrectedErrors"] == nodetelemetry.NotAvailable {
		t.Errorf("window over a running agent = %+v, want samples", got)
	}
}

func TestTerminationRoundTripAndBounds(t *testing.T) {
	opened := time.Date(2026, 12, 12, 10, 0, 0, 0, time.UTC)
	in := Termination{Opened: opened, Samples: 3, Metrics: map[string]string{"nodeEdacCorrectedErrors": "2", "nodeNvmeTempC": "n/a"}}
	b := EncodeTermination(in)
	out, err := DecodeTermination(string(b))
	if err != nil {
		t.Fatal(err)
	}
	if out.Schema != TerminationSchema || !out.Opened.Equal(opened) || out.Metrics["nodeEdacCorrectedErrors"] != "2" || out.Unavailable != "" {
		t.Errorf("round trip = %+v", out)
	}

	// Unavailable drops everything else: a reason is never read beside numbers.
	u, err := DecodeTermination(string(EncodeTermination(Termination{Metrics: in.Metrics, Unavailable: "dial unix: no such file"})))
	if err != nil || u.Unavailable == "" || len(u.Metrics) != 0 {
		t.Errorf("unavailable = %+v, %v", u, err)
	}

	// Too large to fit the kubelet's limit: reported unavailable, never cut.
	big := map[string]string{}
	for i := 0; i < 400; i++ {
		// Incompressible: distinct pseudo-random values.
		big["nodeMetric"+strconv.Itoa(i)] = strconv.FormatUint(uint64(i)*0x9E3779B97F4A7C15, 36)
	}
	enc := EncodeTermination(Termination{Metrics: big})
	if len(enc) > MaxTerminationBytes {
		t.Fatalf("encoded %d bytes, limit %d", len(enc), MaxTerminationBytes)
	}
	if o, err := DecodeTermination(string(enc)); err != nil || o.Unavailable != TerminationTruncated || len(o.Metrics) != 0 {
		t.Errorf("oversize = %+v, %v; want unavailable", o, err)
	}

	for _, bad := range []string{"", "not json", `{"schema":"other"}`, `{"schema":"` + TerminationSchema + `"}`} {
		if _, err := DecodeTermination(bad); err == nil {
			t.Errorf("DecodeTermination(%q) accepted", bad)
		}
	}
	var probe map[string]any
	if err := json.Unmarshal(b, &probe); err != nil || bytes.Contains(b, []byte(`"closed"`)) {
		t.Errorf("zero times should be omitted: %s", b)
	}
}

func noSMI(context.Context) (map[string]smiReading, error) { return nil, nil }

// The worst case the kubelet's 4096-byte cap must hold: every registered
// node* metric at once, each with the longest value a float renders as. The
// aggregates are one value per METRIC, folded across every device (FoldMax,
// FoldMin, FoldIncrease summed), so a node with 8 or 64 accelerators, 512
// CPUs or 32 NVMe drives produces the same set of keys as a node with one.
// The device count therefore cannot push it past the cap; only a new metric
// can, and this test is where that shows.
func TestTerminationFitsTheWholeNodeMetricSet(t *testing.T) {
	all := map[string]string{}
	for _, name := range contract.NodeTelemetryMetrics() {
		all[name] = strconv.FormatFloat(-math.MaxFloat64/3, 'f', -1, 64)[:24] // longer than any reading
	}
	if len(all) == 0 {
		t.Fatal("no node metrics registered")
	}
	opened := time.Date(2026, 12, 12, 10, 0, 0, 123456789, time.UTC)
	enc := EncodeTermination(Termination{Opened: opened, Closed: opened.Add(7 * 24 * time.Hour), Samples: math.MaxInt32, Metrics: all})
	got, err := DecodeTermination(string(enc))
	if err != nil {
		t.Fatal(err)
	}
	if got.Unavailable != "" || len(got.Metrics) != len(all) {
		t.Fatalf("the full node* set (%d metrics) does not fit %d bytes: %d encoded, %q", len(all), MaxTerminationBytes, len(enc), got.Unavailable)
	}
	t.Logf("worst case: %d metrics in %d of %d bytes", len(all), len(enc), MaxTerminationBytes)

	// Headroom: three times today's set, under fresh names, still fits once
	// compressed. Past whatever does not, the reason is truncation, never a cut.
	tripled := map[string]string{}
	for k, v := range all {
		for _, suffix := range []string{"", "Second", "Third"} {
			tripled[k+suffix] = v
		}
	}
	enc = EncodeTermination(Termination{Opened: opened, Samples: math.MaxInt32, Metrics: tripled})
	if len(enc) > MaxTerminationBytes {
		t.Fatalf("encoded %d bytes past the cap", len(enc))
	}
	if got, err := DecodeTermination(string(enc)); err != nil || got.Unavailable != "" || len(got.Metrics) != len(tripled) {
		t.Fatalf("three times the node* set: %d bytes, %v, unavailable %q", len(enc), err, got.Unavailable)
	}
}
