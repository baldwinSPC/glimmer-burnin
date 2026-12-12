// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package main

import (
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// --- Which rails, and how the two nodes' rails pair up ----------------------

func TestEveryActiveRailIsSoakedAndADownOneIsNot(t *testing.T) {
	primary := rdmaPort{Device: "mlx5_0", Port: 1, LinkLayer: "InfiniBand", State: "ACTIVE", GIDIndex: -1}
	ports := []rdmaPort{
		primary,
		{Device: "mlx5_1", Port: 1, LinkLayer: "InfiniBand", State: "4: ACTIVE", GIDIndex: -1},
		{Device: "mlx5_2", Port: 1, LinkLayer: "InfiniBand", State: "1: DOWN", GIDIndex: -1},
	}
	rails, err := exercisableRails(ports, primary, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(rails) != 2 || rails[0].Key != "mlx5_0/1" || rails[1].Key != "mlx5_1/1" {
		t.Fatalf("rails = %+v, want the two ACTIVE ports", rails)
	}
	if !rails[0].Primary || rails[1].Primary {
		t.Errorf("only the routed port is the primary: %+v", rails)
	}
}

// An ACTIVE rail perftest cannot be pointed at is an Error naming it — never a
// rail quietly left out of a soak that then reports every rail clean.
func TestAnActiveRailThatCannotBeExercisedIsAnErrorNamingIt(t *testing.T) {
	primary := rdmaPort{Device: "roce0", Port: 1, LinkLayer: linkLayerEthernet, State: "ACTIVE", GIDIndex: 3}
	ports := []rdmaPort{
		primary,
		{Device: "roce1", Port: 1, LinkLayer: linkLayerEthernet, State: "ACTIVE", GIDIndex: -1},
	}
	_, err := exercisableRails(ports, primary, nil)
	if err == nil {
		t.Fatal("a RoCE rail with no usable GID was skipped silently")
	}
	if !strings.Contains(err.Error(), "roce1/1") {
		t.Errorf("the error does not name the rail: %v", err)
	}
}

// The same cable lands on different device names at its two ends, so pairing
// goes by route, then by subnet, and only then by position.
func TestRailsPairByRouteThenSubnetNotByName(t *testing.T) {
	client := []railInfo{
		{Key: "roceP2p1s0f0/1", LinkLayer: linkLayerEthernet, Subnet: "10.0.2.0/24"},
		{Key: "roceP2p1s0f1/1", LinkLayer: linkLayerEthernet, Subnet: "10.0.1.0/24", Primary: true},
		{Key: "roceP3p1s0f0/1", LinkLayer: linkLayerEthernet, Subnet: "10.0.3.0/24"},
	}
	server := []railInfo{
		{Key: "roceP2p1s0f0/1", LinkLayer: linkLayerEthernet, Subnet: "10.0.1.0/24", Primary: true},
		{Key: "roceP2p1s0f1/1", LinkLayer: linkLayerEthernet, Subnet: "10.0.3.0/24"},
		{Key: "roceP3p1s0f0/1", LinkLayer: linkLayerEthernet, Subnet: "10.0.2.0/24"},
	}
	pairs, err := pairRails(client, server)
	if err != nil {
		t.Fatal(err)
	}
	got := make([]string, 0, len(pairs))
	for _, p := range pairs {
		got = append(got, p.String())
	}
	want := []string{
		"roceP2p1s0f1/1<->roceP2p1s0f0/1", // the primaries, first
		"roceP2p1s0f0/1<->roceP3p1s0f0/1", // 10.0.2.0/24
		"roceP3p1s0f0/1<->roceP2p1s0f1/1", // 10.0.3.0/24
	}
	if strings.Join(got, " ") != strings.Join(want, " ") {
		t.Errorf("pairs = %v, want %v", got, want)
	}
}

func TestRailsTheSubnetsCannotTellApartPairByPosition(t *testing.T) {
	ib := func(key string) railInfo {
		return railInfo{Key: key, LinkLayer: "InfiniBand", Subnet: "fe80:0000:0000:0000"}
	}
	pairs, err := pairRails([]railInfo{ib("mlx5_1/1"), ib("mlx5_0/1")}, []railInfo{ib("mlx5_3/1"), ib("mlx5_2/1")})
	if err != nil {
		t.Fatal(err)
	}
	if len(pairs) != 2 || pairs[0].String() != "mlx5_0/1<->mlx5_2/1" || pairs[1].String() != "mlx5_1/1<->mlx5_3/1" {
		t.Errorf("pairs = %v", pairs)
	}
}

func TestARailWithNoPartnerIsAnErrorNamingIt(t *testing.T) {
	ib := func(key string) railInfo { return railInfo{Key: key, LinkLayer: "InfiniBand"} }
	_, err := pairRails([]railInfo{ib("mlx5_0/1"), ib("mlx5_1/1"), ib("mlx5_2/1")}, []railInfo{ib("mlx5_0/1"), ib("mlx5_1/1")})
	if err == nil {
		t.Fatal("three client rails paired with two server rails; one was dropped silently")
	}
	if !strings.Contains(err.Error(), "mlx5_2/1") {
		t.Errorf("the error does not name the unpaired rail: %v", err)
	}

	_, err = pairRails([]railInfo{ib("mlx5_0/1")}, []railInfo{ib("mlx5_0/1"), ib("mlx5_9/1")})
	if err == nil || !strings.Contains(err.Error(), "mlx5_9/1") {
		t.Errorf("an extra SERVER rail must be named too: %v", err)
	}
}

func TestRailsOfDifferentLinkLayersDoNotPair(t *testing.T) {
	_, err := pairRails(
		[]railInfo{{Key: "mlx5_0/1", LinkLayer: "InfiniBand"}},
		[]railInfo{{Key: "roce0/1", LinkLayer: linkLayerEthernet}})
	if err == nil || !strings.Contains(err.Error(), "mlx5_0/1<->roce0/1") {
		t.Errorf("an InfiniBand rail paired with a RoCE one: %v", err)
	}
}

// --- The rotation -------------------------------------------------------------

func twoPairs() *rotation {
	return newRotation([]railPair{
		{Client: railInfo{Key: "c0/1"}, Server: railInfo{Key: "s0/1"}},
		{Client: railInfo{Key: "c1/1"}, Server: railInfo{Key: "s1/1"}},
	})
}

func TestTheRotationVisitsEveryRailInBothDirections(t *testing.T) {
	r := twoPairs()
	seen := map[string]int{}
	for n := 0; n < 8; n++ {
		seen[r.name(r.at(n))]++
	}
	for _, want := range []string{"c0/1<->s0/1 forward", "c0/1<->s0/1 reverse", "c1/1<->s1/1 forward", "c1/1<->s1/1 reverse"} {
		if seen[want] != 2 {
			t.Errorf("%s ran %d of 8 windows, want 2 — the soak's time is shared evenly: %v", want, seen[want], seen)
		}
	}
}

// The total duration is the profile's and does not grow with the rail count,
// so a soak too short to visit every slot is refused rather than run partly.
func TestASoakTooShortToVisitEverySlotIsRefused(t *testing.T) {
	r := twoPairs()
	if err := checkCoverage(60, 20, r); err == nil {
		t.Error("three windows cannot cover four rail-directions")
	}
	if err := checkCoverage(80, 20, r); err != nil {
		t.Errorf("four windows cover four: %v", err)
	}
}

func TestASlotNoWindowRanOnIsNamed(t *testing.T) {
	r := twoPairs()
	var s soak
	s.recordAt(0, 97, true)
	s.recordAt(1, 0, false) // ran and failed: a failure, not unexercised
	s.recordAt(2, 96, true)
	got := r.unexercised(&s)
	if len(got) != 1 || got[0] != "c1/1<->s1/1 reverse" {
		t.Errorf("unexercised = %v, want only the slot with no window", got)
	}
}

// --- Aggregation --------------------------------------------------------------

func metricsOf(out string) map[string]string {
	m := map[string]string{}
	for _, line := range strings.Split(out, "\n") {
		if k, v, ok := strings.Cut(line, "="); ok {
			m[k] = v
		}
	}
	return m
}

func TestTheFloorIsTheMinimumOverEveryRailAndDirection(t *testing.T) {
	r := twoPairs()
	var s soak
	// slot 0 c0 fwd, 1 c0 rev, 2 c1 fwd, 3 c1 rev
	for _, w := range []struct {
		slot int
		gbps float64
	}{{0, 97.5}, {1, 96.0}, {2, 98.0}, {3, 80.0}, {0, 97.0}, {1, 95.5}, {2, 97.9}, {3, 81.0}} {
		s.recordAt(w.slot, w.gbps, true)
	}
	m := metricsOf(captureStdout(t, func() { emit(&s, r, nil, false) }))

	want := map[string]string{
		"minBandwidthGbps":        "80.00", // c1's reverse direction: the floor of the whole node
		"forwardMinBandwidthGbps": "97.00",
		"reverseMinBandwidthGbps": "80.00",
		"directionImbalancePct":   "17.53", // (97 − 80) / 97
		"railMinBandwidths":       "c0/1=95.50,c1/1=80.00",
		"worstRail":               "c1/1<->s1/1",
		"railBandwidthSpreadPct":  "16.23", // (95.5 − 80) / 95.5
		"railsSoaked":             "2",
	}
	for k, v := range want {
		if m[k] != v {
			t.Errorf("%s = %q, want %q", k, m[k], v)
		}
	}
}

func TestOneRailHasNoSpreadAndSaysSo(t *testing.T) {
	r := newRotation([]railPair{{Client: railInfo{Key: "c0/1"}, Server: railInfo{Key: "s0/1"}}})
	var s soak
	s.recordAt(0, 97, true)
	s.recordAt(1, 96, true)
	m := metricsOf(captureStdout(t, func() { emit(&s, r, nil, false) }))
	if m["railBandwidthSpreadPct"] != "n/a" {
		t.Errorf("railBandwidthSpreadPct = %q, want n/a on a one-rail node", m["railBandwidthSpreadPct"])
	}
}

// A direction or rail with no completed window has no minimum. Omitted, never
// a zero: a zero would be a bandwidth nobody measured.
func TestADirectionWithNoCompletedWindowIsOmittedNotZero(t *testing.T) {
	r := twoPairs()
	var s soak
	s.recordAt(0, 97, true)
	s.recordAt(1, 0, false)
	s.recordAt(2, 98, true)
	s.recordAt(3, 0, false)
	m := metricsOf(captureStdout(t, func() { emit(&s, r, nil, false) }))
	for _, name := range []string{"reverseMinBandwidthGbps", "directionImbalancePct"} {
		if v, ok := m[name]; ok {
			t.Errorf("%s = %q with no reverse window completed", name, v)
		}
	}
	if m["forwardMinBandwidthGbps"] != "97.00" {
		t.Errorf("forwardMinBandwidthGbps = %q", m["forwardMinBandwidthGbps"])
	}

	var one soak
	one.recordAt(0, 97, true)
	m = metricsOf(captureStdout(t, func() { emit(&one, r, nil, false) }))
	for _, name := range []string{"railBandwidthSpreadPct", "worstRail"} {
		if v, ok := m[name]; ok {
			t.Errorf("%s = %q while rail c1 has no completed window", name, v)
		}
	}
}

// --- Loopback: both ends, the control channel and a fake perftest -------------

// fakePerftest installs a stand-in for ib_write_bw. It logs each invocation as
// "<listen|send> <device>" and, when sending, prints a perftest table whose
// bandwidth is read from bw/<device>, or fails the window when that file says
// "fail". Returns the log path and a setter for a device's bandwidth.
func fakePerftest(t *testing.T) (logPath string, set func(device, value string)) {
	t.Helper()
	dir := t.TempDir()
	logPath = filepath.Join(dir, "calls.log")
	bwDir := filepath.Join(dir, "bw")
	if err := os.MkdirAll(bwDir, 0o755); err != nil {
		t.Fatal(err)
	}
	script := `#!/bin/sh
dev=""; send=0
while [ $# -gt 0 ]; do
  case "$1" in
    -d) dev="$2"; shift ;;
    -D) send=1 ;;
  esac
  shift
done
if [ $send = 0 ]; then echo "listen $dev" >> "` + logPath + `"; exit 0; fi
echo "send $dev" >> "` + logPath + `"
bw=$(cat "` + bwDir + `/$dev" 2>/dev/null || echo 97.50)
if [ "$bw" = fail ]; then echo "Completion with error at client" >&2; exit 1; fi
echo " #bytes     #iterations    BW peak[Gb/sec]    BW average[Gb/sec]   MsgRate[Mpps]"
echo " 1048576    116220         0.00               $bw                 0.011622"
`
	bin := filepath.Join(dir, "ib_write_bw")
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	old := perftestBin
	perftestBin = bin
	t.Cleanup(func() { perftestBin = old })
	return logPath, func(device, value string) {
		if err := os.WriteFile(filepath.Join(bwDir, device), []byte(value), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

// loopbackServer starts a server end's control channel on 127.0.0.1 offering
// rails, and returns a client windowRunner pointed at it.
func loopbackServer(t *testing.T, rails []railInfo) (windowRunner, *controlServer) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	cs := newControlServer(func() (railCounters, railCounters) { return nil, nil }, rails, "", "127.0.0.1")
	go serveControl(ln.(*net.TCPListener), cs)
	return newWindowRunner(mustPeers(t, "127.0.0.1"), "127.0.0.1", ln.Addr().(*net.TCPAddr).Port, 1, 4096, 1), cs
}

func ibRail(dev string) railInfo {
	return railInfo{Key: dev + "/1", Device: dev, Port: 1, LinkLayer: "InfiniBand", GIDIndex: -1}
}

// The whole rotation over loopback: every rail pair runs in both directions,
// the forward window is sent by the client and the reverse one by the server,
// and the reverse window's result crosses the control channel to be judged by
// the client.
func TestTheRotationRunsEveryRailBothWaysOverTheControlChannel(t *testing.T) {
	logPath, set := fakePerftest(t)
	set("srv1", "61.00") // the server's second rail transmits slowly

	wr, cs := loopbackServer(t, []railInfo{ibRail("srv0"), ibRail("srv1")})
	rot := newRotation([]railPair{
		{Client: ibRail("cli0"), Server: ibRail("srv0")},
		{Client: ibRail("cli1"), Server: ibRail("srv1")},
	})

	var s soak
	if msg := soakWindows(&s, rot, wr, time.Now().Add(1500*time.Millisecond), 1<<30); msg != "" {
		t.Fatal(msg)
	}
	if missing := rot.unexercised(&s); len(missing) > 0 {
		t.Fatalf("slots never ran: %v", missing)
	}
	if s.failures() != 0 || s.connectFailures != 0 {
		t.Fatalf("failures=%d setup/connect failures=%d, want 0/0", s.failures(), s.connectFailures)
	}

	raw, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	calls := map[string]int{}
	for _, l := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		calls[l]++
	}
	// Forward: the server listens, the client sends. Reverse: the other way.
	for _, want := range []string{"listen srv0", "send cli0", "listen cli0", "send srv0",
		"listen srv1", "send cli1", "listen cli1", "send srv1"} {
		if calls[want] == 0 {
			t.Errorf("no %q in the perftest calls: %v", want, calls)
		}
	}
	if cs.launches.Load() == 0 {
		t.Error("the server counted no perftest launches")
	}

	m := metricsOf(captureStdout(t, func() { emit(&s, rot, nil, false) }))
	if m["minBandwidthGbps"] != "61.00" || m["reverseMinBandwidthGbps"] != "61.00" || m["forwardMinBandwidthGbps"] != "97.50" {
		t.Errorf("the slow reverse rail did not set the floor: %v", m)
	}
	if m["worstRail"] != "cli1/1<->srv1/1" {
		t.Errorf("worstRail = %q", m["worstRail"])
	}
}

// A reverse window that fails on the server's side is a failed window on that
// slot — the link carried traffic and stopped — exactly as a forward one is.
func TestAReverseWindowThatFailsAtTheServerIsAFailedWindow(t *testing.T) {
	_, set := fakePerftest(t)
	set("srv0", "fail")
	wr, _ := loopbackServer(t, []railInfo{ibRail("srv0")})
	rot := newRotation([]railPair{{Client: ibRail("cli0"), Server: ibRail("srv0")}})

	var s soak
	if msg := soakWindows(&s, rot, wr, time.Now().Add(500*time.Millisecond), 1<<30); msg != "" {
		t.Fatal(msg)
	}
	if s.failures() == 0 {
		t.Fatal("the server's failed send was not counted as a failed window")
	}
	for _, w := range s.windows {
		if !w.ok && rot.slots[w.slot].dir != dirReverse {
			t.Errorf("a failure was recorded on the %s slot", rot.slots[w.slot].dir)
		}
	}
}

// A window the server cannot set up never touched the fabric: it is not a
// failed window, and a slot that only ever got that far is named as never run.
func TestAWindowTheServerCannotSetUpIsNotALinkFailure(t *testing.T) {
	fakePerftest(t)
	wr, _ := loopbackServer(t, []railInfo{ibRail("srv0")}) // srv1 is not offered
	rot := newRotation([]railPair{
		{Client: ibRail("cli0"), Server: ibRail("srv0")},
		{Client: ibRail("cli1"), Server: ibRail("srv1")},
	})

	var s soak
	if msg := soakWindows(&s, rot, wr, time.Now().Add(2500*time.Millisecond), 1<<30); msg != "" {
		t.Fatal(msg)
	}
	if s.failures() != 0 {
		t.Errorf("failures() = %d: a window that was never set up indicted the link", s.failures())
	}
	if s.connectFailures == 0 {
		t.Error("the setup failures were not counted")
	}
	missing := strings.Join(rot.unexercised(&s), "; ")
	if !strings.Contains(missing, "cli1/1<->srv1/1 forward") || !strings.Contains(missing, "cli1/1<->srv1/1 reverse") {
		t.Errorf("unexercised = %q, want both directions of the rail the server could not set up", missing)
	}
}

func TestTheServerSaysWhichOfItsRailsCannotBeExercised(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	cs := newControlServer(nil, nil, "roce1/1 is ACTIVE but has no RoCE v2 IPv4 GID to run perftest over", "")
	go serveControl(ln.(*net.TCPListener), cs)

	_, err = fetchServerRails(mustPeers(t, "127.0.0.1"), "127.0.0.1", ln.Addr().(*net.TCPAddr).Port, time.Second)
	if err == nil || !strings.Contains(err.Error(), "roce1/1") {
		t.Fatalf("the client was not told which server rail is at fault: %v", err)
	}
	select {
	case <-cs.servedCh:
	case <-time.After(time.Second):
		t.Error("the server was not told the client has its answer, so it would wait out its deadline")
	}
}
