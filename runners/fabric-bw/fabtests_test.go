// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package main

import (
	"errors"
	"math"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// PROVENANCE OF testdata/. None of these files is a capture from hardware —
// this runner has not run on any yet. They are the formats upstream documents
// at the pinned commit, so the parser is tested against what the tools are
// specified to print rather than against stdout imagined here:
//
//   - fi_info-verbs.txt and fi_info-tcp.txt are the two examples in fi_info(1),
//     OUTPUT section (man/fi_info.1.md), verbatim.
//   - fi_info-enodata.txt is util/info.c's "fi_getinfo: %d (%s)" with
//     -FI_ENODATA, which is what fi_info prints when nothing matches.
//   - fi_rdm_bw-m.txt and fi_rdm_pingpong-m.txt follow show_perf_mr in
//     fabtests/common/shared.c field for field; the NUMBERS are illustrative,
//     chosen to be internally consistent (MB/sec = total / elapsed µs,
//     usec/xfer = elapsed / iterations / transfers-per-iteration).
//
// Replace the last two with captures on the first hardware session.

func fixture(t *testing.T, name string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", name))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestParseFiInfoTakesEveryEntryInRankOrder(t *testing.T) {
	for _, tc := range []struct {
		file, provider, fabric, domain string
	}{
		{"fi_info-verbs.txt", "verbs", "IB-0xfe80000000000000", "mlx5_0-dgram"},
		{"fi_info-tcp.txt", "tcp", "192.168.7.0/24", "eth0"},
	} {
		got, err := parseFiInfo(fixture(t, tc.file))
		if err != nil {
			t.Fatalf("%s: %v", tc.file, err)
		}
		if len(got) != 1 || got[0].Provider != tc.provider || got[0].Fabric != tc.fabric || got[0].Domain != tc.domain {
			t.Errorf("%s: got %+v", tc.file, got)
		}
	}

	// Two interfaces: the first printed is the one fi_getinfo ranked first,
	// and it is the one the runner measures over.
	both := fixture(t, "fi_info-tcp.txt") + "\n" + fixture(t, "fi_info-verbs.txt")
	got, err := parseFiInfo(both)
	if err != nil || len(got) != 2 || got[0].Provider != "tcp" || got[1].Domain != "mlx5_0-dgram" {
		t.Errorf("got %+v, %v", got, err)
	}
}

// ENODATA is an answer about the node; any other failure is about the tool,
// and the two must not be confused.
func TestParseFiInfoDistinguishesNoDataFromNoOutput(t *testing.T) {
	if _, err := parseFiInfo(fixture(t, "fi_info-enodata.txt")); !errors.Is(err, errNoProvider) {
		t.Errorf("ENODATA: err = %v, want errNoProvider", err)
	}
	_, err := parseFiInfo("fi_info: error while loading shared libraries: libfabric.so.1\n")
	if err == nil || errors.Is(err, errNoProvider) {
		t.Errorf("a broken tool must not read as 'no provider on this node': %v", err)
	}
}

func TestProviderMatches(t *testing.T) {
	for _, tc := range []struct {
		expect, got string
		want        bool
	}{
		{"verbs", "verbs", true},
		// The core provider is what the profile asks about; RxM is how
		// libfabric layers reliable datagrams on top of it.
		{"verbs", "verbs;ofi_rxm", true},
		{"verbs;ofi_rxm", "verbs;ofi_rxm", true},
		{"VERBS", "verbs;ofi_rxm", true},
		// The utility layer is not the hardware path.
		{"ofi_rxm", "verbs;ofi_rxm", false},
		// The fallback this check exists to catch.
		{"cxi", "tcp", false},
		{"verbs", "tcp;ofi_rxm", false},
		{"efa", "efa", true},
		{"", "tcp", false},
	} {
		if got := providerMatches(tc.expect, tc.got); got != tc.want {
			t.Errorf("providerMatches(%q, %q) = %v, want %v", tc.expect, tc.got, got, tc.want)
		}
	}
}

func TestExpectationFailureOnlyWhenSetAndUnmet(t *testing.T) {
	tcp := providerInfo{Provider: "tcp", Domain: "eth0"}
	if why := expectationFailure(config{}, tcp); why != "" {
		t.Errorf("no expectation must never fail: %q", why)
	}
	if why := expectationFailure(config{expect: "tcp"}, tcp); why != "" {
		t.Errorf("met expectation failed: %q", why)
	}
	why := expectationFailure(config{expect: "cxi"}, tcp)
	if !strings.Contains(why, `"tcp"`) || !strings.Contains(why, `"cxi"`) {
		t.Errorf("the reason must name both the provider found and the one expected: %q", why)
	}
}

func TestProviderAgreement(t *testing.T) {
	for _, tc := range []struct {
		name, expect, mine, peer string
		want                     int
	}{
		{"same provider", "", "verbs;ofi_rxm", "verbs;ofi_rxm", -1},
		{"same provider, case differs", "verbs", "verbs;ofi_rxm", "Verbs;ofi_rxm", -1},
		{"older peer that did not say", "verbs", "verbs;ofi_rxm", "", -1},
		{"differ with no expectation: unjudged", "", "verbs;ofi_rxm", "tcp;ofi_rxm", exitError},
		{"differ, one end off the expected path", "verbs", "verbs;ofi_rxm", "tcp;ofi_rxm", exitFail},
		{"differ, the other end off the expected path", "verbs", "tcp;ofi_rxm", "verbs;ofi_rxm", exitFail},
		{"differ, both match the expected core", "verbs", "verbs;ofi_rxm", "verbs;ofi_rxd", exitFail},
	} {
		code, why := providerAgreement(config{expect: tc.expect}, tc.mine, tc.peer)
		if code != tc.want {
			t.Errorf("%s: code = %d, want %d (%s)", tc.name, code, tc.want, why)
			continue
		}
		if code >= 0 && (!strings.Contains(why, tc.mine) || !strings.Contains(why, tc.peer)) {
			t.Errorf("%s: the reason must name both providers: %q", tc.name, why)
		}
	}
}

// The client's provider reaches the server in the hello, through the shared
// rendezvous code, unchanged.
func TestHelloCarriesTheClientsProvider(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	port := ln.Addr().(*net.TCPAddr).Port
	quiet := func(string, ...any) {}
	peers := mustPeers(t, "127.0.0.1")
	done := make(chan error, 1)
	go func() {
		ch, err := dialPeer(peers, "127.0.0.1", port, message{Reason: "tcp;ofi_rxm"}, 5*time.Second, quiet)
		if err == nil {
			ch.Close()
		}
		done <- err
	}()
	ch, err := acceptPeer(ln, 5*time.Second, quiet)
	if err != nil {
		t.Fatal(err)
	}
	defer ch.Close()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if got := ch.peerHello.Reason; got != "tcp;ofi_rxm" {
		t.Errorf("server saw the client's provider as %q, want tcp;ofi_rxm", got)
	}
}

func TestParsePerfMRBandwidth(t *testing.T) {
	r, err := parsePerfMR(fixture(t, "fi_rdm_bw-m.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if r.XferSize != 1048576 || r.Iterations != 64 || r.TimeS != 0.005592 {
		t.Errorf("row = %+v", r)
	}
	// fabtests' MB/sec is DECIMAL megabytes per second; ×8/1000 is Gb/s.
	if got := r.Gbps(); math.Abs(got-96.009) > 0.001 {
		t.Errorf("Gbps = %v, want 96.009", got)
	}
}

// usec/xfer on a ping-pong is already HALF the round trip, because fabtests
// divides by two transfers per iteration. The runner reports it as is.
func TestParsePerfMRLatency(t *testing.T) {
	r, err := parsePerfMR(fixture(t, "fi_rdm_pingpong-m.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if r.UsecXfer != 15.6 || r.XferSize != 8 {
		t.Errorf("row = %+v", r)
	}
}

// The human table rounds and abbreviates; it is never a fallback.
func TestParsePerfMRRefusesTheHumanTable(t *testing.T) {
	human := "bytes   iters   total       time     MB/sec    usec/xfer   Mxfers/sec\n" +
		"1m      64      64m         0.01s  12001.12      87.38       0.01\n"
	if _, err := parsePerfMR(human); !errors.Is(err, errNoPerfRow) {
		t.Errorf("err = %v, want errNoPerfRow", err)
	}
	// A truncated row is not a result either.
	if _, err := parsePerfMR("- { xfer_size: 1048576, iterations: 64 }\n"); !errors.Is(err, errNoPerfRow) {
		t.Errorf("truncated row: err = %v", err)
	}
}

func TestItersForFillsTheWindow(t *testing.T) {
	calib := perfRow{Iterations: 64, TimeS: 0.064} // 1 ms per iteration
	if got := itersFor(40, calib); got != 40000 {
		t.Errorf("itersFor(40s) = %d, want 40000", got)
	}
	// Never fewer than the calibration itself, never more than the cap.
	if got := itersFor(1, perfRow{Iterations: 64, TimeS: 64}); got != calibrationIters {
		t.Errorf("slow link: %d", got)
	}
	if got := itersFor(3600, perfRow{Iterations: 64, TimeS: 1e-9}); got != maxBandwidthIters {
		t.Errorf("fast link: %d", got)
	}
}

// The command line pins the resolved provider and domain, and asks for the
// machine-readable row the parser reads.
func TestBenchArgs(t *testing.T) {
	prov := providerInfo{Provider: "verbs;ofi_rxm", Domain: "mlx5_0"}
	bw := benchArgs(message{Phase: phaseBandwidth, Port: 18522, Bytes: 1 << 20, QPs: 16, Iters: 1000}, prov, "10.0.0.2")
	want := "fi_rdm_bw -p verbs;ofi_rxm -b=18522 -S 1048576 -I 1000 -m -d mlx5_0 -W 16 10.0.0.2"
	if got := strings.Join(bw, " "); got != want {
		t.Errorf("bandwidth client:\n got %s\nwant %s", got, want)
	}
	lat := benchArgs(message{Phase: phaseLatency, Port: 18523, Bytes: 8, Iters: 10000}, prov, "")
	want = "fi_rdm_pingpong -p verbs;ofi_rxm -b=18523 -S 8 -I 10000 -m -d mlx5_0"
	if got := strings.Join(lat, " "); got != want {
		t.Errorf("latency server:\n got %s\nwant %s", got, want)
	}
}

func TestMeasurandRefusesUnknownValues(t *testing.T) {
	for in, want := range map[string]measurand{"": measurandBoth, "Bandwidth": measurandBandwidth, "latency": measurandLatency} {
		if got, err := measurandFrom(in); err != nil || got != want {
			t.Errorf("measurandFrom(%q) = %q, %v", in, got, err)
		}
	}
	if _, err := measurandFrom("throughput"); err == nil {
		t.Error("an unknown measurand must be refused, not defaulted")
	}
}
