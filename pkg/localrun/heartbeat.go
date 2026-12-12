package localrun

import (
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/baldwinSPC/glimmer-burnin/pkg/plan"
	"github.com/baldwinSPC/glimmer-burnin/pkg/runner"
)

// heartbeatWatch is `burnin run`'s heartbeat watchdog: the same rule the
// operator applies to a running pod (internal/controller/watchdog.go), applied
// to a running container's stdout as it streams.
//
// A runner that prints a progress counter (plan.HeartbeatKeys) and then stops
// advancing it for longer than the test's bound is killed and recorded as an
// Error leading with plan.HeartbeatLostCause. It arms only once a counter has
// been seen, so a runner that never prints one is never judged; and it is an
// Error, never a Fail — a hang is not a measurement.
//
// Unlike the operator it sees every byte the runner prints, so there is no
// "the heartbeat scrolled out of the tail" case: a line it has not seen is a
// line that was not printed.
type heartbeatWatch struct {
	timeout time.Duration
	now     func() time.Time
	kind    string

	mu      sync.Mutex
	partial string // the incomplete last line of the stream so far
	armed   bool
	value   string
	changed time.Time
	lostMsg string
}

func newHeartbeatWatch(timeout time.Duration, kind string, now func() time.Time) *heartbeatWatch {
	return &heartbeatWatch{timeout: timeout, kind: kind, now: now}
}

// observe takes a fragment of stdout. Only complete lines are read, because a
// pipe delivers chunks that split lines and the runner contract is defined over
// whole ones.
func (w *heartbeatWatch) observe(p []byte) {
	if w == nil {
		return
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	text := w.partial + string(p)
	cut := strings.LastIndexByte(text, '\n')
	if cut < 0 {
		w.partial = text
		return
	}
	w.partial = text[cut+1:]
	value, found := plan.HeartbeatOf(runner.Parse(w.kind, text[:cut+1], 0).Metrics)
	if !found {
		return
	}
	if !w.armed || value != w.value {
		w.armed, w.value, w.changed = true, value, w.now()
	}
}

// check reports whether the heartbeat has stood still past the bound, and
// latches the message the first time it does.
func (w *heartbeatWatch) check() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.lostMsg != "" {
		return true
	}
	if !w.armed {
		return false
	}
	stood := w.now().Sub(w.changed)
	if stood <= w.timeout {
		return false
	}
	w.lostMsg = fmt.Sprintf("%s: the runner's heartbeat (%s) has not advanced for %s, past this test's %s bound — "+
		"the runner or its device stopped answering; the container was stopped; no verdict",
		plan.HeartbeatLostCause, w.value, stood.Round(time.Second), w.timeout)
	return true
}

// lost is the latched message, or "" while the heartbeat is healthy.
func (w *heartbeatWatch) lost() string {
	if w == nil {
		return ""
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.lostMsg
}

// start polls check every fifth of the bound and calls stop once it fires.
// The returned function ends the polling.
func (w *heartbeatWatch) start(stop func()) func() {
	done := make(chan struct{})
	every := w.timeout / 5
	if every <= 0 {
		every = time.Millisecond
	}
	go func() {
		t := time.NewTicker(every)
		defer t.Stop()
		for {
			select {
			case <-done:
				return
			case <-t.C:
				if w.check() {
					stop()
					return
				}
			}
		}
	}()
	var once sync.Once
	return func() { once.Do(func() { close(done) }) }
}
