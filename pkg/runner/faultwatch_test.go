package runner

import (
	"testing"
	"time"
)

func TestParseFaultWatchNoMarkerIsNoWatch(t *testing.T) {
	// An image that predates the contract: its ordinary short sample. It must
	// not be read as though it covered the run.
	out := "xid_count=0\nfault_watch_exit=0\nHOST_HEALTH_OK\n"
	if _, ok := ParseFaultWatch("host-health", out); ok {
		t.Fatal("output with no block marker must not parse as a watch")
	}
}

func TestParseFaultWatchReadsOnlyTheLastBlock(t *testing.T) {
	out := FaultWatchBlockMarker + "\n" +
		"fault_watch_through_unix=100\nxid_count=0\nfault_watch_exit=0\nHOST_HEALTH_OK\n" +
		"fault_watch_through_unix=110\n" +
		FaultWatchBlockMarker + "\n" +
		// xid_count RETRACTED: the log was lost after the first block.
		"fault_watch_through_unix=120\nxid_log_dropped=1\nfault_watch_exit=3\n" +
		"-----BEGIN BURNIN ARTIFACT " + FaultWatchEventsArtifact + " application/x-ndjson-----\n" +
		`{"time":"2026-12-01T12:00:05Z","source":"kmsg","seq":7,"severity":"fatal","code":79,"detail":"Xid 79"}` + "\n" +
		"not json\n" +
		"-----END BURNIN ARTIFACT-----\n" +
		"HOST_HEALTH_ERROR: nothing\n" +
		"fault_watch_through_unix=130\n"
	rep, ok := ParseFaultWatch("host-health", out)
	if !ok {
		t.Fatal("no block found")
	}
	if v, has := rep.Result.Metrics["xidEvents"]; has {
		t.Errorf("xidEvents = %q from an EARLIER block must not survive into the last", v)
	}
	if rep.Result.Verdict != VerdictError {
		t.Errorf("verdict = %v, want Error from fault_watch_exit=3", rep.Result.Verdict)
	}
	if rep.Through.Unix() != 130 {
		t.Errorf("through = %d, want the last heartbeat 130", rep.Through.Unix())
	}
	if rep.Result.Message != "HOST_HEALTH_ERROR: nothing" {
		t.Errorf("message = %q", rep.Result.Message)
	}
	if len(rep.Events) != 1 || rep.Events[0].Code != 79 ||
		!rep.Events[0].Time.Equal(time.Date(2026, 12, 1, 12, 0, 5, 0, time.UTC)) {
		t.Errorf("events = %+v", rep.Events)
	}
	if rep.EventsUnparsed != 1 {
		t.Errorf("EventsUnparsed = %d, want 1 — a bad line is counted, not dropped silently", rep.EventsUnparsed)
	}
	if len(rep.Result.Artifacts) != 0 {
		t.Errorf("the events artifact must be lifted out: %+v", rep.Result.Artifacts)
	}
}

func TestParseFaultWatchWithoutAnExitCodeIsAnError(t *testing.T) {
	rep, ok := ParseFaultWatch("host-health", FaultWatchBlockMarker+"\nxid_count=0\nHOST_HEALTH_OK\n")
	if !ok {
		t.Fatal("no block")
	}
	if rep.Result.Verdict != VerdictError {
		t.Errorf("verdict = %v, want Error: a watcher that does not say whether it is content has not said it", rep.Result.Verdict)
	}
}
