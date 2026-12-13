package nodeagent

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/baldwinSPC/glimmer-burnin/pkg/nodetelemetry"
)

// Test windows over the node series (#647).
//
// The agent runs the same pkg/nodetelemetry sampler `burnin run` does, for as
// long as the host is up. A consumer opens a WINDOW when its test starts and
// closes it when the test ends; closing returns the window's node* aggregates,
// the same numbers `burnin run` folds into an attempt's metrics. While a
// window is open its series (the node-telemetry.jsonl format) can be read.
//
//	POST /v1/windows?test=T&attempt=N[&since=RFC3339]
//	                                    open; 201 and a WindowResult with ID
//	GET  /v1/windows/{id}/series        the window's series so far, as JSONL
//	POST /v1/windows/{id}/close         close; the WindowResult with aggregates
//
// Closing twice returns the same result. A window is kept only in memory and
// is bounded: at most MaxWindows are open at once (opening one more evicts the
// oldest, whose close then answers 410 Gone), and each one's series is cut at
// SeriesLimit bytes, which SeriesTruncated says. The aggregates do not depend
// on the series, so a cut series never changes them.
//
// since is the run's start. Given it, a closed window also reports
// UncleanStopsMetric from the agent's boot record (boots.go), or omits it
// with the reason when the record does not cover the run.

// WindowSchema names the WindowResult wire format.
const WindowSchema = "glimmer-burnin.nodeagent.window/v1"

// Window bounds. Each is the default for the Config field of the same name.
const (
	DefaultMaxWindows  = 32
	DefaultSeriesLimit = 1 << 20
	keepClosed         = 64
)

// WindowResult is one window as the agent reports it.
type WindowResult struct {
	Schema  string `json:"schema"`
	ID      string `json:"id"`
	Test    string `json:"test,omitempty"`
	Attempt int32  `json:"attempt,omitempty"`
	// Since is the run start the window was opened with; zero when none.
	Since  time.Time `json:"since,omitzero"`
	Opened time.Time `json:"opened"`
	// Closed is zero while the window is open.
	Closed    time.Time `json:"closed,omitzero"`
	IntervalS float64   `json:"sampleIntervalS"`
	// The rest are set once the window is closed: nodetelemetry.Aggregates.
	Samples         int               `json:"samples"`
	Unreadable      int               `json:"unreadable"`
	Absent          int               `json:"absent,omitempty"`
	Metrics         map[string]string `json:"metrics,omitempty"`
	Reasons         map[string]string `json:"reasons,omitempty"`
	SeriesTruncated bool              `json:"seriesTruncated,omitempty"`
}

type window struct {
	res    WindowResult
	win    *nodetelemetry.Window
	series *cappedBuffer
	closed bool
}

// windows is the agent's set of open and recently closed windows.
type windows struct {
	mu     sync.Mutex
	s      *nodetelemetry.Sampler
	now    func() time.Time
	max    int
	limit  int
	open   []*window // oldest first
	closed []*window // oldest first, at most keepClosed
	byID   map[string]*window
	// boots returns the agent's boot record; nil reports none.
	boots func() BootHistory
}

func newWindows(s *nodetelemetry.Sampler, now func() time.Time, maxOpen, limit int, boots func() BootHistory) *windows {
	return &windows{s: s, now: now, max: maxOpen, limit: limit, byID: map[string]*window{}, boots: boots}
}

func (ws *windows) openWindow(test string, attempt int32, since time.Time) (WindowResult, error) {
	id, err := newID()
	if err != nil {
		return WindowResult{}, err
	}
	ws.mu.Lock()
	defer ws.mu.Unlock()
	for len(ws.open) >= ws.max {
		// The oldest open window is the likeliest to have been abandoned by a
		// consumer that died without closing it. Its close answers 410, so the
		// consumer it belonged to reports the window unavailable, never empty.
		old := ws.open[0]
		ws.open = ws.open[1:]
		ws.s.Close(old.win)
		delete(ws.byID, old.res.ID)
	}
	buf := &cappedBuffer{limit: ws.limit}
	w := &window{
		res: WindowResult{
			Schema: WindowSchema, ID: id, Test: test, Attempt: attempt, Since: since.UTC(),
			Opened: ws.now().UTC(), IntervalS: ws.s.Interval().Seconds(),
		},
		series: buf,
	}
	w.win = ws.s.Open(test, attempt, buf)
	ws.open = append(ws.open, w)
	ws.byID[id] = w
	return w.res, nil
}

var errGone = errors.New("no such window: never opened, or evicted")

func (ws *windows) closeWindow(id string) (WindowResult, error) {
	ws.mu.Lock()
	defer ws.mu.Unlock()
	w := ws.byID[id]
	if w == nil {
		return WindowResult{}, errGone
	}
	if w.closed {
		return w.res, nil
	}
	agg := ws.s.Close(w.win)
	w.closed = true
	w.res.Closed = ws.now().UTC()
	w.res.Samples, w.res.Unreadable, w.res.Absent = agg.Samples, agg.Unreadable, agg.Absent
	w.res.Metrics, w.res.Reasons = agg.Metrics, agg.Reasons
	w.res.SeriesTruncated = w.series.truncated()
	ws.addUncleanStops(&w.res)
	for i, o := range ws.open {
		if o == w {
			ws.open = append(ws.open[:i], ws.open[i+1:]...)
			break
		}
	}
	ws.closed = append(ws.closed, w)
	if len(ws.closed) > keepClosed {
		delete(ws.byID, ws.closed[0].res.ID)
		ws.closed = ws.closed[1:]
	}
	return w.res, nil
}

// addUncleanStops reports the boot record's count for the run, or omits it
// with the reason. Never zero for a run it cannot cover.
func (ws *windows) addUncleanStops(res *WindowResult) {
	if res.Since.IsZero() {
		return // a consumer that asked for no run evidence
	}
	var h BootHistory
	if ws.boots != nil {
		h = ws.boots()
	}
	n, why := h.UncleanStopsSince(res.Since)
	if why != "" {
		if res.Reasons == nil {
			res.Reasons = map[string]string{}
		}
		res.Reasons[UncleanStopsMetric] = "omitted, so a gate on it fails closed: " + why
		return
	}
	if res.Metrics == nil {
		res.Metrics = map[string]string{}
	}
	res.Metrics[UncleanStopsMetric] = strconv.Itoa(n)
}

func (ws *windows) seriesOf(id string) ([]byte, bool) {
	ws.mu.Lock()
	w := ws.byID[id]
	ws.mu.Unlock()
	if w == nil {
		return nil, false
	}
	return w.series.bytes(), true
}

func newID() (string, error) {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

// cappedBuffer keeps whole lines up to limit bytes and drops the rest. The
// sampler writes it under its own lock; a reader may read it at any time.
type cappedBuffer struct {
	mu    sync.Mutex
	limit int
	buf   bytes.Buffer
	cut   bool
}

func (c *cappedBuffer) Write(p []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.cut || c.buf.Len()+len(p) > c.limit {
		c.cut = true
		return len(p), nil
	}
	return c.buf.Write(p)
}

func (c *cappedBuffer) bytes() []byte {
	c.mu.Lock()
	defer c.mu.Unlock()
	return bytes.Clone(c.buf.Bytes())
}

func (c *cappedBuffer) truncated() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.cut
}

// maxTestName bounds what a consumer may name a window; it is echoed into
// the series header and the result.
const maxTestName = 253

func (ws *windows) register(mux *http.ServeMux) {
	mux.HandleFunc("POST /v1/windows", func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		test := q.Get("test")
		if len(test) > maxTestName {
			http.Error(w, "test name too long", http.StatusBadRequest)
			return
		}
		var attempt int64
		if s := q.Get("attempt"); s != "" {
			var err error
			if attempt, err = strconv.ParseInt(s, 10, 32); err != nil || attempt < 0 {
				http.Error(w, "attempt is not a non-negative integer", http.StatusBadRequest)
				return
			}
		}
		var since time.Time
		if s := q.Get("since"); s != "" {
			var err error
			if since, err = time.Parse(time.RFC3339, s); err != nil {
				http.Error(w, "since is not an RFC 3339 time", http.StatusBadRequest)
				return
			}
		}
		res, err := ws.openWindow(test, int32(attempt), since)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		writeJSON(w, http.StatusCreated, res)
	})
	mux.HandleFunc("POST /v1/windows/{id}/close", func(w http.ResponseWriter, r *http.Request) {
		res, err := ws.closeWindow(r.PathValue("id"))
		if err != nil {
			http.Error(w, err.Error(), http.StatusGone)
			return
		}
		writeJSON(w, http.StatusOK, res)
	})
	mux.HandleFunc("GET /v1/windows/{id}/series", func(w http.ResponseWriter, r *http.Request) {
		b, ok := ws.seriesOf(r.PathValue("id"))
		if !ok {
			http.Error(w, errGone.Error(), http.StatusGone)
			return
		}
		w.Header().Set("Content-Type", "application/x-ndjson")
		_, _ = w.Write(b)
	})
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

// ─── The client side ──────────────────────────────────────────────────────────

// Client talks to an agent's socket.
type Client struct {
	Socket string
	// Timeout bounds each request; zero means 10 seconds.
	Timeout time.Duration
}

func (c Client) http() *http.Client {
	t := c.Timeout
	if t <= 0 {
		t = 10 * time.Second
	}
	return &http.Client{
		Timeout: t,
		Transport: &http.Transport{
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				var d net.Dialer
				return d.DialContext(ctx, "unix", c.Socket)
			},
		},
	}
}

// OpenWindow opens a window for one attempt of a test. A nonzero since, the
// run's start, asks the closed window for the run's UncleanStopsMetric too.
func (c Client) OpenWindow(ctx context.Context, test string, attempt int32, since time.Time) (WindowResult, error) {
	q := url.Values{"test": {test}, "attempt": {strconv.Itoa(int(attempt))}}
	if !since.IsZero() {
		q.Set("since", since.UTC().Format(time.RFC3339))
	}
	return c.post(ctx, "/v1/windows?"+q.Encode(), http.StatusCreated)
}

// CloseWindow closes a window and returns its aggregates.
func (c Client) CloseWindow(ctx context.Context, id string) (WindowResult, error) {
	return c.post(ctx, "/v1/windows/"+url.PathEscape(id)+"/close", http.StatusOK)
}

func (c Client) post(ctx context.Context, path string, want int) (WindowResult, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://agent"+path, nil)
	if err != nil {
		return WindowResult{}, err
	}
	resp, err := c.http().Do(req)
	if err != nil {
		return WindowResult{}, err
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return WindowResult{}, err
	}
	if resp.StatusCode != want {
		return WindowResult{}, fmt.Errorf("agent answered %s: %s", resp.Status, bytes.TrimSpace(body))
	}
	var res WindowResult
	if err := json.Unmarshal(body, &res); err != nil {
		return WindowResult{}, fmt.Errorf("agent answer does not parse: %w", err)
	}
	if res.Schema != WindowSchema {
		return WindowResult{}, fmt.Errorf("agent speaks %q, not %q", res.Schema, WindowSchema)
	}
	return res, nil
}

// ─── The termination message ──────────────────────────────────────────────────

// TerminationSchema names the message the window sidecar (`burnin agent
// window`) leaves as its container's termination message, which is how the
// operator reads a window without a log read or a socket of its own.
const TerminationSchema = "glimmer-burnin.nodeagent.termination/v1"

// MaxTerminationBytes is the kubelet's limit on one container's termination
// message. A message longer than this would be cut mid-JSON.
const MaxTerminationBytes = 4096

// Termination is the sidecar's account of one window. Either Unavailable is
// set and nothing else counts, or Metrics holds every node* aggregate the
// window produced (NotAvailable for those it could not measure).
type Termination struct {
	Schema      string            `json:"schema"`
	Opened      time.Time         `json:"opened,omitzero"`
	Closed      time.Time         `json:"closed,omitzero"`
	Samples     int               `json:"samples,omitempty"`
	Metrics     map[string]string `json:"metrics,omitempty"`
	Unavailable string            `json:"unavailable,omitempty"`
}

// EncodeTermination renders t within MaxTerminationBytes. A window whose
// metrics do not fit is reported unavailable rather than cut, so a reader
// never sees part of a window as the whole of it.
func EncodeTermination(t Termination) []byte {
	t.Schema = TerminationSchema
	if t.Unavailable != "" {
		t = Termination{Schema: TerminationSchema, Opened: t.Opened, Unavailable: clampReason(t.Unavailable)}
	}
	b, err := json.Marshal(t)
	if err == nil && len(b) <= MaxTerminationBytes {
		return b
	}
	// Metric names share long prefixes and compress about threefold, which
	// keeps a much larger field set than today's within the cap.
	if err == nil {
		if z, ok := gzipBase64(b); ok && len(terminationGzipPrefix)+len(z) <= MaxTerminationBytes {
			return append([]byte(terminationGzipPrefix), z...)
		}
	}
	b, _ = json.Marshal(Termination{Schema: TerminationSchema, Opened: t.Opened, Unavailable: TerminationTruncated})
	return b
}

// TerminationTruncated is the Unavailable reason of a window whose metrics
// would not fit MaxTerminationBytes. The operator records it on the result.
// The message carries one value per node* METRIC, folded across every
// device, so its size does not grow with the device count; past the cap it
// is compressed first (TestTerminationFitsTheWholeNodeMetricSet).
const TerminationTruncated = "node telemetry truncated: the window's aggregates exceed the kubelet's 4096-byte termination message, so none were reported"

func clampReason(s string) string {
	const limit = 1024
	if len(s) > limit {
		return s[:limit] + "…"
	}
	return s
}

// DecodeTermination reads a termination message. An empty message, another
// schema or a message that does not parse is an error: the caller treats the
// window as unavailable.
func DecodeTermination(msg string) (Termination, error) {
	if msg == "" {
		return Termination{}, errors.New("the window sidecar left no termination message")
	}
	raw := []byte(msg)
	if z, ok := strings.CutPrefix(msg, terminationGzipPrefix); ok {
		var err error
		if raw, err = gunzipBase64(z); err != nil {
			return Termination{}, fmt.Errorf("the window sidecar's compressed termination message does not decode: %w", err)
		}
	}
	var t Termination
	if err := json.Unmarshal(raw, &t); err != nil {
		return Termination{}, fmt.Errorf("the window sidecar's termination message does not parse: %w", err)
	}
	if t.Schema != TerminationSchema {
		return Termination{}, fmt.Errorf("the window sidecar's termination message is %q, not %q", t.Schema, TerminationSchema)
	}
	if t.Unavailable == "" && len(t.Metrics) == 0 {
		return Termination{}, errors.New("the window sidecar's termination message holds no metrics and no reason")
	}
	return t, nil
}

// terminationGzipPrefix marks a message that is base64 of gzipped JSON.
const terminationGzipPrefix = "gz:"

func gzipBase64(b []byte) ([]byte, bool) {
	var buf bytes.Buffer
	zw, err := gzip.NewWriterLevel(&buf, gzip.BestCompression)
	if err != nil {
		return nil, false
	}
	if _, err := zw.Write(b); err != nil {
		return nil, false
	}
	if err := zw.Close(); err != nil {
		return nil, false
	}
	out := make([]byte, base64.StdEncoding.EncodedLen(buf.Len()))
	base64.StdEncoding.Encode(out, buf.Bytes())
	return out, true
}

// gunzipBase64 is bounded: a message is at most 4 KiB, and what it expands to
// is read only up to 64 KiB.
func gunzipBase64(s string) ([]byte, error) {
	z, err := base64.StdEncoding.DecodeString(s)
	if err != nil {
		return nil, err
	}
	zr, err := gzip.NewReader(bytes.NewReader(z))
	if err != nil {
		return nil, err
	}
	defer func() { _ = zr.Close() }()
	const limit = 64 << 10
	b, err := io.ReadAll(io.LimitReader(zr, limit+1))
	if err != nil {
		return nil, err
	}
	if len(b) > limit {
		return nil, errors.New("expands past 64 KiB")
	}
	return b, nil
}
