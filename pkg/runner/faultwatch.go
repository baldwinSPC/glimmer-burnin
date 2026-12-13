package runner

import (
	"bufio"
	"encoding/json"
	"fmt"
	"strings"
	"time"
)

// The run-scoped fault watch (#717): one host-health process per node that
// lives for the WHOLE run instead of one test's window, and whose output is
// therefore read while it is still running.
//
// A test runner is read once, after it exits, so its stdout is one report.
// A watcher is never allowed to exit before it is read — the read IS the end of
// its window — and a multi-day run's log is far longer than the tail a
// dispatcher fetches. So the watcher prints its report as a sequence of
// self-contained BLOCKS, and the dispatcher reads only the last one:
//
//	BURNIN_FAULT_WATCH_BLOCK
//	<key=value lines: the whole metric set, cumulative over the run>
//	-----BEGIN BURNIN ARTIFACT fault-events.ndjson application/x-ndjson-----
//	<one JSON FaultEvent per line, cumulative and bounded>
//	-----END BURNIN ARTIFACT-----
//	<verdict line>
//	fault_watch_through_unix=<t>        (heartbeats, between blocks)
//
// Three rules, and each is a way the watch could certify something it did not
// see:
//
//   - A BLOCK IS WHOLE. A key that was printed in an earlier block and is
//     absent from the last one is ABSENT — a scan that later failed retracts
//     its counter rather than leaving the stale value standing under
//     last-occurrence-wins. That is why the reader starts at the marker and not
//     at the top of whatever tail it was given.
//   - ONLY HEARTBEATS FOLLOW A BLOCK. What comes after the last marker is
//     parsed with it, so a heartbeat moves fault_watch_through_unix forward and
//     nothing else; a watcher with anything new to say prints a new block.
//   - NO MARKER, NO WATCH. An image that predates this contract runs its
//     ordinary 15-second sample and exits; its output has no marker, and the
//     dispatcher must record that as "this node was not watched", never parse
//     the short sample as though it covered the run.

// FaultWatchBlockMarker opens one self-contained report.
const FaultWatchBlockMarker = "BURNIN_FAULT_WATCH_BLOCK"

// FaultWatchEventsArtifact names the fenced event list inside a block.
const FaultWatchEventsArtifact = "fault-events.ndjson"

// Runner-side keys every block carries. They are integers so they stay
// diagnostic and unregistered (see CLAUDE.md, "Unregistered is legal").
const (
	// FaultWatchStartedKey is when the watcher opened its window (unix seconds).
	FaultWatchStartedKey = "fault_watch_started_unix"
	// FaultWatchThroughKey is the newest moment the block's counters cover.
	FaultWatchThroughKey = "fault_watch_through_unix"
	// FaultWatchSinceKey is the moment the watcher was asked to cover from, when
	// it could map the kernel's clock onto it; absent when it could not.
	FaultWatchSinceKey = "fault_watch_since_unix"
	// FaultWatchExitKey is the exit code the watcher WOULD return if it stopped
	// now: 0 clean, 1 a gated counter moved, 3 nothing could be read. A watcher
	// is read before it exits, so this is the only exit code there is.
	FaultWatchExitKey = "fault_watch_exit"
)

// FaultEvent is one fault the watcher saw, with the time it happened.
//
// Time is the kernel's own timestamp mapped onto the wall clock when the
// record carried one, and the moment the watcher read it otherwise (a text
// kern.log, a sysfs counter that moved between two reads). Source says which,
// because the two are not equally precise and an attribution to a test must
// not pretend otherwise.
type FaultEvent struct {
	Time     time.Time `json:"time"`
	Source   string    `json:"source"` // "kmsg", "kernlog" or "counter"
	Seq      uint64    `json:"seq,omitempty"`
	Severity string    `json:"severity"`
	Classes  []string  `json:"classes,omitempty"`
	Device   string    `json:"device,omitempty"`
	Code     int       `json:"code,omitempty"`
	Detail   string    `json:"detail"`
}

// FaultWatchReport is the last block of a watcher's log.
type FaultWatchReport struct {
	// Result is the block parsed exactly like a runner's stdout, with
	// FaultWatchExitKey standing in for the exit code. The events artifact is
	// removed from Result.Artifacts and returned in Events instead.
	Result Result
	// Events is the cumulative event list, in the order the watcher saw them.
	Events []FaultEvent
	// EventsUnparsed counts event lines that were not valid JSON. Reported,
	// never silently dropped.
	EventsUnparsed int
	// Started and Through bound the window the block covers. Zero when the
	// watcher did not say.
	Started, Through time.Time
}

// ParseFaultWatch reads the last block of a watcher's log. ok is false when
// the log holds no block at all — the watcher image does not speak this
// contract, or it died before its first report.
func ParseFaultWatch(kind, stdout string) (rep FaultWatchReport, ok bool) {
	block, ok := lastFaultWatchBlock(stdout)
	if !ok {
		return rep, false
	}
	// The exit code is the block's own claim. A missing or unparseable one is
	// an Error: a watcher that cannot say whether it is content has not said it.
	exit := 3
	probe := Parse(kind, block, 0)
	if v, has := probe.Metrics[snakeToLowerCamel(FaultWatchExitKey)]; has {
		if n, err := parseSmallInt(v); err == nil {
			exit = n
		}
	}
	rep.Result = Parse(kind, block, exit)

	kept := rep.Result.Artifacts[:0]
	for _, a := range rep.Result.Artifacts {
		if a.Name != FaultWatchEventsArtifact || a.Dropped != "" {
			kept = append(kept, a)
			continue
		}
		rep.Events, rep.EventsUnparsed = parseFaultEvents(a.Payload)
	}
	rep.Result.Artifacts = kept

	// The window bounds are read whatever the verdict: an Error block still
	// says which window it covered, and Parse keeps an Error's lines in Partial.
	rep.Started = unixMetric(rep.Result.Printed(), FaultWatchStartedKey)
	rep.Through = unixMetric(rep.Result.Printed(), FaultWatchThroughKey)
	return rep, true
}

// lastFaultWatchBlock returns everything from the last marker line onwards.
func lastFaultWatchBlock(stdout string) (string, bool) {
	at := -1
	for i := 0; i < len(stdout); {
		j := strings.IndexByte(stdout[i:], '\n')
		end := len(stdout)
		if j >= 0 {
			end = i + j
		}
		if strings.TrimSpace(stdout[i:end]) == FaultWatchBlockMarker {
			at = end
		}
		if j < 0 {
			break
		}
		i = end + 1
	}
	if at < 0 {
		return "", false
	}
	return stdout[at:], true
}

func parseFaultEvents(payload string) ([]FaultEvent, int) {
	var out []FaultEvent
	bad := 0
	sc := bufio.NewScanner(strings.NewReader(payload))
	sc.Buffer(make([]byte, 0, 64*1024), MaxArtifactBytes)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		var ev FaultEvent
		if err := json.Unmarshal([]byte(line), &ev); err != nil {
			bad++
			continue
		}
		out = append(out, ev)
	}
	return out, bad
}

func unixMetric(m map[string]string, key string) time.Time {
	v, ok := m[snakeToLowerCamel(key)]
	if !ok {
		return time.Time{}
	}
	var n int64
	if _, err := fmt.Sscan(v, &n); err != nil || n <= 0 {
		return time.Time{}
	}
	return time.Unix(n, 0).UTC()
}

func parseSmallInt(s string) (int, error) {
	var n int
	if _, err := fmt.Sscan(strings.TrimSpace(s), &n); err != nil {
		return 0, err
	}
	return n, nil
}

// FaultWatchMetricName is the canonical name a watcher key parses to, so a
// dispatcher reading a field does not re-derive the normalisation.
func FaultWatchMetricName(key string) string { return snakeToLowerCamel(key) }
