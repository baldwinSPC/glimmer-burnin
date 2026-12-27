// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package main

import (
	"math"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// A real iperf3 3.16 --json summary, trimmed to the objects this runner reads.
const goodRun = `{
  "start": {"version": "iperf 3.16"},
  "end": {
    "streams": [
      {"sender": {"socket": 5, "bits_per_second": 94200000000, "retransmits": 12, "mean_rtt": 143, "max_rtt": 502}}
    ],
    "sum_sent": {"seconds": 30.000431, "bytes": 353250000000, "bits_per_second": 94200000000, "retransmits": 12},
    "sum_received": {"seconds": 30.000431, "bits_per_second": 94100000000}
  }
}`

func TestARealRunIsReadFromTheSenderSummary(t *testing.T) {
	// The sender's summary, because retransmits and RTT are properties the
	// SENDING stack observes and the receiver cannot report. Mixing ends would
	// produce a result whose three numbers came from two places.
	res, err := parseIperf(goodRun)
	if err != nil {
		t.Fatalf("parseIperf: %v", err)
	}
	if math.Abs(res.ThroughputGbps-94.2) > 0.001 {
		t.Errorf("throughput = %v Gbps, want 94.2", res.ThroughputGbps)
	}
	if res.Retransmits != 12 {
		t.Errorf("retransmits = %d, want 12", res.Retransmits)
	}
	if !res.HasRTT || res.MeanRttUs != 143 {
		t.Errorf("rtt = %v (present=%v), want 143us", res.MeanRttUs, res.HasRTT)
	}
	if math.Abs(res.Seconds-30.000431) > 0.0001 {
		t.Errorf("seconds = %v", res.Seconds)
	}
}

func TestAMissingRTTIsOmittedAndNotReportedAsZero(t *testing.T) {
	// mean_rtt is absent on platforms with no TCP_INFO. A zero there is a
	// measurement nobody took, and a gate on it would certify a path this
	// runner never timed — the same rule host-health follows for xidEvents.
	noRTT := `{"end": {
		"streams": [{"sender": {"bits_per_second": 1000000000}}],
		"sum_sent": {"seconds": 10, "bits_per_second": 1000000000, "retransmits": 0}
	}}`
	res, err := parseIperf(noRTT)
	if err != nil {
		t.Fatalf("parseIperf: %v", err)
	}
	if res.HasRTT {
		t.Error("an absent mean_rtt was reported as present")
	}
	if res.MeanRttUs != 0 {
		t.Errorf("MeanRttUs = %v with nothing to report", res.MeanRttUs)
	}
}

func TestZeroRetransmitsIsAMeasurementAndNotAnAbsence(t *testing.T) {
	// The other direction, and it matters just as much: a clean link really
	// does retransmit zero times, and dropping the key would make a gate on it
	// fail closed against a healthy node.
	clean := `{"end": {
		"streams": [{"sender": {"mean_rtt": 90}}],
		"sum_sent": {"seconds": 30, "bits_per_second": 99000000000, "retransmits": 0}
	}}`
	res, err := parseIperf(clean)
	if err != nil {
		t.Fatalf("parseIperf: %v", err)
	}
	if res.Retransmits != 0 {
		t.Errorf("retransmits = %d, want 0", res.Retransmits)
	}
	if res.ThroughputGbps <= 0 {
		t.Error("a clean run reported no throughput")
	}
}

func TestIperfsOwnErrorIsNotEvidenceAboutACable(t *testing.T) {
	// iperf3 reports its own failures inside the JSON. These are machinery —
	// "unable to connect" says the run did not happen, not that the link is
	// bad — and the runner turns them into an Error rather than a Fail.
	body := `{"error": "unable to connect to server - server may have stopped running or use a different port number"}`
	res, err := parseIperf(body)
	if err != nil {
		t.Fatalf("parseIperf: %v", err)
	}
	if !strings.Contains(res.Error, "unable to connect") {
		t.Errorf("the error did not survive parsing: %+v", res)
	}
}

func TestOutputThatIsNotIperfJSONIsRefused(t *testing.T) {
	for _, raw := range []string{"", "iperf3: error - the server is busy", "<html>502</html>"} {
		if _, err := parseIperf(raw); err == nil {
			t.Errorf("accepted %q as iperf3 JSON", raw)
		}
	}
}

func TestEnvIntRejectsNonsenseRatherThanRunningForZeroSeconds(t *testing.T) {
	t.Setenv("X", "")
	if got := envInt("X", 30); got != 30 {
		t.Errorf("empty → %d, want the default 30", got)
	}
	for _, bad := range []string{"abc", "-5", "0"} {
		t.Setenv("X", bad)
		if got := envInt("X", 30); got != 30 {
			t.Errorf("%q → %d, want the default 30 — a zero-second test measures nothing", bad, got)
		}
	}
	t.Setenv("X", "900")
	if got := envInt("X", 30); got != 900 {
		t.Errorf("900 → %d", got)
	}
}

// refusedRun is what iperf3 3.19 prints with --json when its connect is
// refused: nothing was measured, and the reason is in "error".
const refusedRun = `{"start": {}, "intervals": [], "end": {}, "error": "unable to connect to server - server may have stopped running or use a different port, firewall issue, etc.: Connection refused"}`

// fakeIperf3 puts an iperf3 on PATH that answers its first `refusals` runs
// with a refused connect and every later run with goodRun, and returns the
// file it counts its runs in.
func fakeIperf3(t *testing.T, refusals int) string {
	t.Helper()
	dir := t.TempDir()
	count := filepath.Join(dir, "runs")
	refused := filepath.Join(dir, "refused.json")
	good := filepath.Join(dir, "good.json")
	for path, body := range map[string]string{refused: refusedRun, good: goodRun} {
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	script := "#!/bin/sh\n" +
		"echo run >> '" + count + "'\n" +
		"n=$(wc -l < '" + count + "')\n" +
		"if [ \"$n\" -le " + strconv.Itoa(refusals) + " ]; then cat '" + refused + "'; exit 1; fi\n" +
		"cat '" + good + "'\n"
	if err := os.WriteFile(filepath.Join(dir, "iperf3"), []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	return count
}

func iperfRuns(t *testing.T, count string) int {
	t.Helper()
	b, err := os.ReadFile(count)
	if err != nil {
		return 0
	}
	return strings.Count(string(b), "\n")
}

func TestAClientThatStartsFirstWaitsInsteadOfDying(t *testing.T) {
	// The failure mode this whole design exists to avoid. iperf3's own
	// --connect-timeout cannot do this job: a connection to a port nothing is
	// listening on is REFUSED immediately with an RST, so the timeout never
	// elapses and the client exits at once with "unable to connect" — which
	// reads to an operator like a fabric fault.
	count := fakeIperf3(t, 2)

	out, err := iperf3Connecting("127.0.0.1", 5201, 1, 1, 10*time.Second)
	if err != nil {
		t.Fatalf("a server whose listener came up on the third attempt was not waited for: %v", err)
	}
	if res, perr := parseIperf(out); perr != nil || res.Error != "" || res.ThroughputGbps <= 0 {
		t.Errorf("returned the output of a refused attempt, not the measurement: %+v, %v", res, perr)
	}
	if got := iperfRuns(t, count); got != 3 {
		t.Errorf("iperf3 ran %d time(s), want 3: two refusals, then the measurement", got)
	}
}

func TestOnlyARefusalIsRetried(t *testing.T) {
	// Any other iperf3 error is about the run that happened, and running a
	// second test behind it would hide that. The server being busy, a
	// timeout, a test that broke halfway: returned at once.
	dir := t.TempDir()
	count := filepath.Join(dir, "runs")
	script := "#!/bin/sh\necho run >> '" + count + "'\n" +
		`echo '{"error": "the server is busy running a test. try again later"}'` + "\nexit 1\n"
	if err := os.WriteFile(filepath.Join(dir, "iperf3"), []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))

	out, err := iperf3Connecting("127.0.0.1", 5201, 1, 1, 10*time.Second)
	if err == nil {
		t.Fatal("a failed iperf3 run was reported as a success")
	}
	if !strings.Contains(out, "busy") {
		t.Errorf("the error output was not returned: %q", out)
	}
	if got := iperfRuns(t, count); got != 1 {
		t.Errorf("iperf3 ran %d time(s), want 1", got)
	}
}

func TestWaitingGivesUpEventuallyRatherThanHanging(t *testing.T) {
	// A server that never comes up must end the run, not hold a node forever.
	fakeIperf3(t, 1<<30)

	start := time.Now()
	out, err := iperf3Connecting("127.0.0.1", 5201, 1, 1, 1500*time.Millisecond)
	if err == nil {
		t.Fatal("waiting on a server that always refuses succeeded")
	}
	if !connectRefused(out) || !strings.Contains(err.Error(), "still refused") {
		t.Errorf("gave up without the refusal that explains it: %v, %q", err, out)
	}
	if elapsed := time.Since(start); elapsed > 8*time.Second {
		t.Errorf("gave up after %v, far past the deadline it was given", elapsed)
	}
}

// #237, found on hardware: a client retried about a second after a killed
// test passed the guard, then its bare connect-and-close probe of iperf3's
// port made iperf3 reset its listener ("unable to receive cookie"), and
// iperf3's real connect, 11 ms behind, was refused. The client must not open
// a connection to iperf3's port itself, and a refusal right after the guard's
// OK must be retried rather than end the run.
func TestTheClientNeverProbesIperfsPortAndRetriesARefusal(t *testing.T) {
	guardPort := freePort(t)
	done := make(chan struct{})
	t.Cleanup(func() { close(done) })
	go func() {
		_, stop, _ := runGuardListener(guardPort, 5*time.Second, "", "wlan0", netnsHost)
		defer stop()
		<-done // the guard stays up for the client's whole run, as the server's does
	}()

	// Stands in for the iperf3 server's port, and counts who connects to it.
	// The fake iperf3 client below never does, so any connection is a probe.
	iperfPort, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer iperfPort.Close()
	var probes atomic.Int32
	go func() {
		for {
			conn, err := iperfPort.Accept()
			if err != nil {
				return
			}
			probes.Add(1)
			_ = conn.Close()
		}
	}()

	count := fakeIperf3(t, 1)
	t.Setenv("TCP_BASELINE_STREAMS", "1")

	code := runClient(mustPeers(t, "127.0.0.1"), "127.0.0.1", "node-b",
		iperfPort.Addr().(*net.TCPAddr).Port, guardPort, 1)
	if n := probes.Load(); n != 0 {
		t.Errorf("the client opened %d connection(s) to iperf3's port before iperf3 did; the iperf3 "+
			"server takes each as a test attempt and resets its listener", n)
	}
	if code != exitPass {
		t.Errorf("exit %d, want %d: a refusal right after the guard's OK is retried, not an Error", code, exitPass)
	}
	if got := iperfRuns(t, count); got != 2 {
		t.Errorf("iperf3 ran %d time(s), want 2: the refused attempt, then the measurement", got)
	}
}
