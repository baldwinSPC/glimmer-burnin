package nodetelemetry

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"sync"
	"time"
)

// DefaultInterval is the node sampler's default period. The runners' own
// 250 ms device sampling is unchanged; this is the node's series beside it.
const DefaultInterval = time.Second

// Options configure a Sampler.
type Options struct {
	// Interval between samples; zero means DefaultInterval.
	Interval time.Duration
	// Env is where collectors read.
	Env Env
	// Collectors to run; nil means every registered collector.
	Collectors []Collector
	// Now is the clock; nil means time.Now.
	Now func() time.Time
}

// Record is one sample: every value read, why each failed read failed, and
// why each absent-by-design field is absent.
type Record struct {
	Seq           int64
	At            time.Time
	Values        map[string]float64
	Unreadable    map[string]string
	NotApplicable map[string]string
}

// Sampler takes one sample of every collector per interval and hands it to
// every open Window. One Sampler per node is the point: concurrent windows
// (a combined-load soak's runners) share its time base.
type Sampler struct {
	o   Options
	cs  []Collector
	mu  sync.Mutex
	seq int64
	sub map[*Window]struct{}
}

// New returns a Sampler. Nothing is read until Sample or Run.
func New(o Options) *Sampler {
	if o.Interval <= 0 {
		o.Interval = DefaultInterval
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	cs := o.Collectors
	if cs == nil {
		cs = Collectors()
	}
	return &Sampler{o: o, cs: cs, sub: map[*Window]struct{}{}}
}

// Interval is the sampling period in use.
func (s *Sampler) Interval() time.Duration { return s.o.Interval }

// Sample reads every collector once and delivers the record to every open
// window. A collector that panics has every field it owns recorded unreadable
// with the panic as the reason; it does not take the sampler down.
func (s *Sampler) Sample(ctx context.Context) Record {
	smp := NewSample()
	for _, c := range s.cs {
		collectOne(ctx, c, s.o.Env, smp)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.seq++
	r := Record{Seq: s.seq, At: s.o.Now(), Values: smp.Values, Unreadable: smp.Unreadable, NotApplicable: smp.NotApplicable}
	for w := range s.sub {
		w.add(r)
	}
	return r
}

func collectOne(ctx context.Context, c Collector, env Env, smp *Sample) {
	defer func() {
		if p := recover(); p != nil {
			reason := fmt.Sprintf("collector %s panicked: %v", c.Name(), p)
			for _, f := range Fields() {
				if f.Source == c.Name() {
					smp.Unread(f.Name, "", reason)
				}
			}
		}
	}()
	c.Collect(ctx, env, smp)
}

// Run samples every Interval until ctx is done.
func (s *Sampler) Run(ctx context.Context) {
	t := time.NewTicker(s.o.Interval)
	defer t.Stop()
	s.Sample(ctx)
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			s.Sample(ctx)
		}
	}
}

// Open starts a window for one attempt of a test: every sample from now until
// Close is written to w as one node-telemetry.jsonl record and folded into the window's aggregates.
// The header line is written now. A nil w keeps only the aggregates.
func (s *Sampler) Open(test string, attempt int32, w io.Writer) *Window {
	win := &Window{test: test, w: w, start: s.o.Now(), keys: map[string]*keyAgg{}, unread: map[string]*unreadTally{}, absent: map[string]string{}}
	win.writeLine(header{
		Schema: SchemaName, Version: SchemaVersion, Test: test, Attempt: attempt,
		IntervalS: s.o.Interval.Seconds(), Start: win.start.UTC().Format(time.RFC3339Nano),
		Fields: headerFields(),
	})
	s.mu.Lock()
	s.sub[win] = struct{}{}
	s.mu.Unlock()
	return win
}

// Close ends a window, writes its summary line and returns its aggregates.
// Closing twice returns the same aggregates and writes nothing more.
func (s *Sampler) Close(win *Window) Aggregates {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.sub, win)
	return win.close()
}

type header struct {
	Schema    string        `json:"schema"`
	Version   int           `json:"version"`
	Test      string        `json:"test,omitempty"`
	Attempt   int32         `json:"attempt,omitempty"`
	IntervalS float64       `json:"sampleIntervalS"`
	Start     string        `json:"start"`
	Fields    []headerField `json:"fields"`
}

type headerField struct {
	Name     string `json:"name"`
	Kind     Kind   `json:"kind"`
	Instance string `json:"instance,omitempty"`
	Fold     Fold   `json:"fold,omitempty"`
	Metric   string `json:"metric,omitempty"`
}

func headerFields() []headerField {
	fs := Fields()
	out := make([]headerField, 0, len(fs))
	for _, f := range fs {
		out = append(out, headerField{Name: f.Name, Kind: f.Kind, Instance: f.Instance, Fold: f.Fold, Metric: f.Metric})
	}
	return out
}

// line is one sample as written: t is seconds since the window opened, ts the
// wall clock shared by every window open at once, omitted how many readings
// this sample did not take, failed or absent by design (their reasons are in
// the summary line).
type line struct {
	Seq     int64              `json:"seq"`
	TS      string             `json:"ts"`
	T       float64            `json:"t"`
	V       map[string]float64 `json:"v"`
	Omitted int                `json:"omitted,omitempty"`
}

func marshalLine(v any) []byte {
	b, err := json.Marshal(v)
	if err != nil {
		// Every value written is a finite float or a string; Sample.Set refuses
		// the rest. An error here is a programming error.
		panic("nodetelemetry: " + err.Error())
	}
	return append(b, '\n')
}
