// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package main

import (
	"encoding/json"
	"fmt"
	"io"
	"math"
	"os"
	"sort"
	"strings"
	"sync"
	"time"
)

// devlog.go — the Go soaks' copy of the GPU soak engines' device log (#755,
// runners/thermal-soak/devlog.h): per-device buckets of [min, mean, max] for
// whatever this runner measures over time, and an event log, both in UTC,
// emitted as the fenced devlog.ndjson artifact with the same schema 1 header.
// A reader that understands one soak's record understands every soak's.
//
// BYTE-IDENTICAL in runners/fabric-soak, runners/memory-stress and
// runners/memory-retention; runners/sharedsource_test.go enforces it and
// runners/devlog_test.go checks each runner emits it.
//
// Evidence, never a verdict: nothing reads it back into a metric or a phase.

const (
	devlogSchema      = 1
	devlogBudget      = 96 * 1024 // well under pkg/runner's 256 KiB per-artifact cap
	devlogMaxBuckets  = 1024      // per device; neighbours merge beyond it
	devlogEventsKept  = 512       // first half and last half of the run
	devlogMaxDetailSz = 240
)

type devlogAgg struct {
	n             int
	min, max, sum float64
}

func (a *devlogAgg) add(v float64) {
	if a.n == 0 || v < a.min {
		a.min = v
	}
	if a.n == 0 || v > a.max {
		a.max = v
	}
	a.sum += v
	a.n++
}

func (a *devlogAgg) merge(o devlogAgg) {
	if o.n == 0 {
		return
	}
	if a.n == 0 || o.min < a.min {
		a.min = o.min
	}
	if a.n == 0 || o.max > a.max {
		a.max = o.max
	}
	a.sum += o.sum
	a.n += o.n
}

type devlogBucket struct {
	slot        int64
	first, last time.Time
	n           int
	fields      map[string]*devlogAgg
}

func (b *devlogBucket) merge(o *devlogBucket) {
	if o.first.Before(b.first) {
		b.first = o.first
	}
	if o.last.After(b.last) {
		b.last = o.last
	}
	b.n += o.n
	for k, v := range o.fields {
		if b.fields[k] == nil {
			b.fields[k] = &devlogAgg{}
		}
		b.fields[k].merge(*v)
	}
}

type devlogDevice struct {
	index   int
	width   time.Duration
	origin  time.Time
	buckets []*devlogBucket
}

type devlogEvent struct {
	at     time.Time
	device int
	kind   string
	detail string
}

// devLog is safe for concurrent use and usable as its zero value.
type devLog struct {
	mu      sync.Mutex
	devs    []*devlogDevice
	head    []devlogEvent
	tail    []devlogEvent
	next    int
	dropped int
}

// sample folds one reading of each named field into device's current bucket.
// A field absent from fields was not measured this time and is not zeroed.
func (l *devLog) sample(device int, at time.Time, fields map[string]float64) {
	l.mu.Lock()
	defer l.mu.Unlock()
	d := l.device(device)
	if d.origin.IsZero() {
		d.origin = at
	}
	slot := int64(at.Sub(d.origin) / d.width)
	if len(d.buckets) == 0 || d.buckets[len(d.buckets)-1].slot < slot {
		d.buckets = append(d.buckets, &devlogBucket{slot: slot, first: at, last: at, fields: map[string]*devlogAgg{}})
	}
	b := d.buckets[len(d.buckets)-1]
	if at.After(b.last) {
		b.last = at
	}
	b.n++
	for k, v := range fields {
		if math.IsNaN(v) || math.IsInf(v, 0) {
			continue
		}
		if b.fields[k] == nil {
			b.fields[k] = &devlogAgg{}
		}
		b.fields[k].add(v)
	}
	for len(d.buckets) > devlogMaxBuckets {
		d.buckets, d.width = devlogCoarsen(d.buckets, d.width)
	}
}

// event records something that happened at a moment. device -1 is the node.
func (l *devLog) event(device int, at time.Time, kind, detail string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	e := devlogEvent{at: at, device: device, kind: kind, detail: detail}
	switch {
	case len(l.head) < devlogEventsKept/2:
		l.head = append(l.head, e)
	case len(l.tail) < devlogEventsKept-devlogEventsKept/2:
		l.tail = append(l.tail, e)
	default:
		l.tail[l.next] = e
		l.next = (l.next + 1) % len(l.tail)
		l.dropped++
	}
}

func (l *devLog) empty() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return len(l.devs) == 0 && len(l.head) == 0
}

func (l *devLog) device(index int) *devlogDevice {
	for _, d := range l.devs {
		if d.index == index {
			return d
		}
	}
	d := &devlogDevice{index: index, width: time.Second}
	l.devs = append(l.devs, d)
	sort.Slice(l.devs, func(i, j int) bool { return l.devs[i].index < l.devs[j].index })
	return d
}

// devlogCoarsen doubles the width and merges buckets that now share a slot.
func devlogCoarsen(bs []*devlogBucket, width time.Duration) ([]*devlogBucket, time.Duration) {
	out := make([]*devlogBucket, 0, len(bs)/2+1)
	for _, b := range bs {
		c := &devlogBucket{slot: b.slot / 2, first: b.first, last: b.last, n: b.n, fields: map[string]*devlogAgg{}}
		for k, v := range b.fields {
			a := *v
			c.fields[k] = &a
		}
		if n := len(out); n > 0 && out[n-1].slot == c.slot {
			out[n-1].merge(c)
			continue
		}
		out = append(out, c)
	}
	return out, width * 2
}

// devlogf formats an event's detail.
func devlogf(format string, a ...any) string { return fmt.Sprintf(format, a...) }

func devlogUTC(t time.Time) string { return t.UTC().Format("2006-01-02T15:04:05.000Z") }

func devlogJSON(s string, max int) string {
	s = strings.ToValidUTF8(s, "?")
	if len(s) > max {
		s = strings.ToValidUTF8(s[:max], "") + "..."
	}
	b, _ := json.Marshal(s)
	return string(b)
}

func devlogNum(v float64) string { return fmt.Sprintf("%.3f", v) }

func devlogBucketLine(device int, b *devlogBucket) string {
	var sb strings.Builder
	fmt.Fprintf(&sb, `{"type":"bucket","device":%d,"t":"%s","tEnd":"%s","n":%d`,
		device, devlogUTC(b.first), devlogUTC(b.last), b.n)
	keys := make([]string, 0, len(b.fields))
	for k := range b.fields {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		a := b.fields[k]
		if a.n == 0 {
			continue
		}
		fmt.Fprintf(&sb, `,%s:[%s,%s,%s]`, devlogJSON(k, 64), devlogNum(a.min), devlogNum(a.sum/float64(a.n)), devlogNum(a.max))
	}
	sb.WriteString("}\n")
	return sb.String()
}

// render is the fenced devlog.ndjson artifact within budget bytes. Events take
// at most half, losing the middle first; then every device's buckets coarsen
// together until they fit.
func (l *devLog) render(budget int) string {
	l.mu.Lock()
	defer l.mu.Unlock()
	const begin, end = devlogBegin, devlogEnd
	avail := budget - len(begin) - len(end) - 256 - 96*len(l.devs)
	if avail < 0 {
		avail = 0
	}

	evs := append([]devlogEvent{}, l.head...)
	for i := range l.tail {
		evs = append(evs, l.tail[(l.next+i)%len(l.tail)])
	}
	sort.SliceStable(evs, func(i, j int) bool { return evs[i].at.Before(evs[j].at) })
	var lines []string
	evBytes := 0
	for _, e := range evs {
		line := fmt.Sprintf(`{"type":"event","device":%d,"t":"%s","kind":%s,"detail":%s}`+"\n",
			e.device, devlogUTC(e.at), devlogJSON(e.kind, 32), devlogJSON(e.detail, devlogMaxDetailSz))
		lines = append(lines, line)
		evBytes += len(line)
	}
	thinned := 0
	for len(lines) > 0 && evBytes > avail/2 {
		mid := len(lines) / 2
		evBytes -= len(lines[mid])
		lines = append(lines[:mid], lines[mid+1:]...)
		thinned++
	}

	type view struct {
		index   int
		width   time.Duration
		buckets []*devlogBucket
		kept    int
	}
	views := make([]view, len(l.devs))
	for i, d := range l.devs {
		views[i] = view{index: d.index, width: d.width, buckets: d.buckets, kept: len(d.buckets)}
	}
	var body strings.Builder
	for {
		body.Reset()
		for _, v := range views {
			for _, b := range v.buckets {
				body.WriteString(devlogBucketLine(v.index, b))
			}
		}
		if body.Len()+evBytes <= avail {
			break
		}
		shrank := false
		for i := range views {
			if len(views[i].buckets) > 1 {
				views[i].buckets, views[i].width = devlogCoarsen(views[i].buckets, views[i].width)
				shrank = true
			}
		}
		if !shrank {
			body.Reset()
			for i := range views {
				views[i].buckets = nil
			}
			break
		}
	}

	var head strings.Builder
	fmt.Fprintf(&head, `{"schema":%d,"kind":"devlog","generatedAt":"%s","devices":[`, devlogSchema, devlogUTC(time.Now()))
	for i, v := range views {
		if i > 0 {
			head.WriteString(",")
		}
		fmt.Fprintf(&head, `{"device":%d,"bucketS":%.3f,"buckets":%d,"bucketsInMemory":%d}`,
			v.index, v.width.Seconds(), len(v.buckets), v.kept)
	}
	fmt.Fprintf(&head, `],"events":%d,"eventsDropped":%d}`+"\n", len(lines), l.dropped+thinned)

	return begin + head.String() + body.String() + strings.Join(lines, "") + end
}

// The devlog artifact's fence (pkg/runner/artifact.go).
const (
	devlogBegin = "-----BEGIN BURNIN ARTIFACT devlog.ndjson application/x-ndjson-----\n"
	devlogEnd   = "-----END BURNIN ARTIFACT-----\n"
)

// writeDevlog prints a rendered devlog block to w: the one multi-line value a
// runner prints on purpose, so it cannot go through sanitize(). It is safe by
// construction instead: the fence lines are constants and every string inside
// went through devlogJSON, so no raw newline from a device or a tool reaches
// stdout through it. That is checked here, not assumed: a block that is not
// exactly one fence, opened and closed, is refused (said on stderr, not
// printed), because an unterminated or doubled fence would swallow the lines
// after it or refuse the artifact.
func writeDevlog(w io.Writer, block string) {
	if block == "" {
		return
	}
	if !strings.HasPrefix(block, devlogBegin) || !strings.HasSuffix(block, devlogEnd) ||
		strings.Count(block, "-----BEGIN BURNIN ARTIFACT") != 1 ||
		strings.Count(block, "-----END BURNIN ARTIFACT") != 1 || strings.ContainsRune(block, '\r') {
		fmt.Fprintf(os.Stderr, "devlog: refusing a malformed artifact block (%d bytes)\n", len(block))
		return
	}
	_, _ = io.WriteString(w, block)
}
