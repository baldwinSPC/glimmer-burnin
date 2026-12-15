// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package main

import (
	"errors"
	"io"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/baldwinSPC/glimmer-burnin/pkg/contract"
	"github.com/baldwinSPC/glimmer-burnin/pkg/runner"
)

// Every device a rank, a selectable collective at every scope, a soak with
// periodic emission, and every rank's own readings (#677). The C++ half is
// tested by runners/common/collective/collective_test.cc and by the host harness
// (runners/hostharness_ncclpair_test.go); this is the wrapper's half.

// captureStdout runs f with os.Stdout redirected and returns what it printed.
func captureStdout(t *testing.T, f func()) string {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	old := os.Stdout
	os.Stdout = w
	done := make(chan string)
	go func() {
		b, _ := io.ReadAll(r)
		done <- string(b)
	}()
	f()
	os.Stdout = old
	_ = w.Close()
	return <-done
}

func TestResolveModeRefusesWhatItCannotRun(t *testing.T) {
	for _, tc := range []struct {
		raw      string
		duration int
		want     string
		bad      bool
	}{
		{"", 60, modeSweep, false},
		{"sweep", 0, modeSweep, false},
		{"soak", 3600, modeSoak, false},
		{"soak", 0, "", true},
		{"Soak", 60, "", true},
		{"burn", 60, "", true},
	} {
		t.Setenv("BURNIN_NCCL_MODE", tc.raw)
		got, err := resolveMode(tc.duration)
		if (err != nil) != tc.bad || got != tc.want {
			t.Errorf("resolveMode(%q, %d) = %q, %v; want %q, error %v", tc.raw, tc.duration, got, err, tc.want, tc.bad)
		}
	}
}

func TestSendRecvIsASelectableCollective(t *testing.T) {
	t.Setenv("BURNIN_VARIANT_COLLECTIVE", "sendrecv")
	if c, err := resolveCollective(); err != nil || c != "sendrecv" {
		t.Fatalf("resolveCollective = %q, %v", c, err)
	}
	t.Setenv("BURNIN_VARIANT_COLLECTIVE", "send_recv")
	if _, err := resolveCollective(); err == nil {
		t.Fatal("a misspelt collective was accepted")
	}
}

// The factors nccl-tests publishes (doc/PERFORMANCE.md; sendrecv.cu for
// SendRecv), at a global rank count only a multi-GPU clique reaches.
func TestBusBandwidthFactorsAtCliqueSize(t *testing.T) {
	for _, tc := range []struct {
		c    string
		n    int
		want float64
	}{
		{"allreduce", 72, 2.0 * 71 / 72},
		{"allgather", 72, 71.0 / 72},
		{"reducescatter", 16, 15.0 / 16},
		{"alltoall", 8, 7.0 / 8},
		{"sendrecv", 72, 1},
		{"sendrecv", 1, 0},
	} {
		if got := busBandwidthFactorForCollective(tc.c, tc.n); got != tc.want {
			t.Errorf("%s at %d ranks: %v, want %v", tc.c, tc.n, got, tc.want)
		}
	}
}

// Every scope hands the harness the collective, the mode and the driver's
// device count; a soak also its duration and snapshot interval.
func TestEveryScopePassesTheRunChoice(t *testing.T) {
	soak := runChoice{collective: "alltoall", mode: modeSoak, duration: 3600, snapshotSeconds: 15, localDevices: 4}
	cfg := plan{bootstrapPort: 18535, warmup: 5, iters: 20, run: soak}
	for name, args := range map[string][]string{
		"pair":  harnessArgs(1, "10.0.0.9", cfg),
		"group": groupHarnessArgs(5, 18, "10.0.0.7", cfg),
		"node":  nodeScopeArgs(soak, 5, 20, ""),
	} {
		for flag, want := range map[string]string{
			"--collective": "alltoall", "--mode": "soak", "--duration": "3600",
			"--snapshot-seconds": "15", "--local-devices": "4",
		} {
			if got := argOf(args, flag); got != want {
				t.Errorf("%s: %s = %q, want %q (%v)", name, flag, got, want, args)
			}
		}
	}
	sweep := runChoice{collective: "allreduce", mode: modeSweep}
	a := strings.Join(groupHarnessArgs(0, 3, "", plan{run: sweep}), " ")
	if strings.Contains(a, "--duration") || strings.Contains(a, "--local-devices") {
		t.Errorf("a sweep with no device count passed soak or device flags: %q", a)
	}
}

func TestHarnessTimeoutFollowsTheSoak(t *testing.T) {
	if got := harnessTimeout(modeSweep, 28800); got != 20*time.Minute {
		t.Errorf("sweep timeout = %s, want the 20 minutes it always had", got)
	}
	if got := harnessTimeout(modeSoak, 28800); got != 8*time.Hour+20*time.Minute {
		t.Errorf("an 8-hour soak's timeout = %s, want its duration plus 20 minutes", got)
	}
}

const cliqueOut = `RESULT_CLIQUE ranks=72 local=4 collective=allreduce mode=soak
RESULT size_bytes=1048576 time_us=100.000 algbw_gbs=10.4858 busbw_gbs=20.6798
RESULT size_bytes=268435456 time_us=1000.000 algbw_gbs=268.4355 busbw_gbs=529.3922
SNAPSHOT seq=1 elapsed_s=15.01 batches=40 wrong=0 min_busbw_gbs=520.0000 min_algbw_gbs=263.6620 last_busbw_gbs=521.0000
RESULT_SOAK batches=200 min_busbw_gbs=510.0000 min_algbw_gbs=258.5915 elapsed_s=60.10
RESULT_WRONG 0
`

func TestParseSweepReadsTheCliqueAndTheSoak(t *testing.T) {
	s, err := parseSweep(cliqueOut)
	if err != nil {
		t.Fatal(err)
	}
	if s.Ranks != 72 || s.Local != 4 || s.Collective != "allreduce" || s.Mode != "soak" {
		t.Errorf("clique = %d/%d %s %s", s.Ranks, s.Local, s.Collective, s.Mode)
	}
	if !s.SoakReported || s.SoakBatches != 200 || s.SoakMinBusGBs != 510 {
		t.Errorf("soak = %v %d %v", s.SoakReported, s.SoakBatches, s.SoakMinBusGBs)
	}
	for _, bad := range []string{
		"RESULT_CLIQUE ranks=0 local=4\nRESULT size_bytes=8 time_us=1 algbw_gbs=1 busbw_gbs=1\n",
		"RESULT_SOAK batches=x min_busbw_gbs=1 min_algbw_gbs=1\nRESULT size_bytes=8 time_us=1 algbw_gbs=1 busbw_gbs=1\n",
	} {
		if _, err := parseSweep(bad); err == nil {
			t.Errorf("accepted a malformed line in %q", bad)
		}
	}
}

// The scaling-factor cross-check and the reported rank count use the GLOBAL
// rank count: 18 processes with 4 devices each are a 72-rank all-reduce.
func TestReportUsesGlobalRanksAndTheSoakMinimum(t *testing.T) {
	s, err := parseSweep(cliqueOut)
	if err != nil {
		t.Fatal(err)
	}
	var code int
	out := captureStdout(t, func() {
		code = reportCollective(s, 18, "17 peer(s)", runChoice{collective: "allreduce", mode: modeSoak}, time.Minute)
	})
	if code != exitPass {
		t.Fatalf("code %d\n%s", code, out)
	}
	res := runner.Parse(kind, out, code)
	for name, want := range map[string]string{
		"ranks": "72", "deviceCount": "4", "minBusBandwidthGBs": "510.00", "iterationsCompleted": "200",
		"miscompares": "0", "busBandwidthGBs": "529.39", "elapsedS": "60.00",
	} {
		if got := res.Metrics[name]; got != want {
			t.Errorf("%s = %q, want %q", name, got, want)
		}
	}
	if err := contract.ValidateMetrics(res.Metrics); err != nil {
		t.Errorf("ValidateMetrics: %v", err)
	}
}

func TestASoakThatNeverSoakedIsAnError(t *testing.T) {
	s, err := parseSweep("RESULT size_bytes=8 time_us=1 algbw_gbs=1 busbw_gbs=1\nRESULT_WRONG 0\n")
	if err != nil {
		t.Fatal(err)
	}
	var code int
	_ = captureStdout(t, func() {
		code = reportCollective(s, 2, "peer", runChoice{collective: "allreduce", mode: modeSoak}, time.Second)
	})
	if code != exitError {
		t.Errorf("code %d, want an Error: the soak the profile asked for did not run", code)
	}
}

func TestTheHarnessMustMeasureTheCollectiveAskedFor(t *testing.T) {
	s, err := parseSweep("RESULT_CLIQUE ranks=4 local=2 collective=allgather mode=sweep\n" +
		"RESULT size_bytes=8 time_us=1 algbw_gbs=1 busbw_gbs=0.75\nRESULT_WRONG 0\n")
	if err != nil {
		t.Fatal(err)
	}
	var code int
	_ = captureStdout(t, func() {
		code = reportCollective(s, 2, "peer", runChoice{collective: "allreduce", mode: modeSweep}, time.Second)
	})
	if code != exitError {
		t.Errorf("code %d, want an Error for a harness that measured a different collective", code)
	}
}

func TestResultsThenANonzeroExitIsAnError(t *testing.T) {
	clean, _ := parseSweep("RESULT size_bytes=8 time_us=1 algbw_gbs=1 busbw_gbs=1\nRESULT_WRONG 0\n")
	bad, _ := parseSweep("RESULT size_bytes=8 time_us=1 algbw_gbs=1 busbw_gbs=1\nRESULT_WRONG 3\n")
	exit := errors.New("exit status 3")
	_ = captureStdout(t, func() {
		if _, done := harnessExitedBadly(clean, nil, time.Second, "h"); done {
			t.Error("a clean exit was settled")
		}
		if code, done := harnessExitedBadly(clean, exit, time.Second, "h"); !done || code != exitError {
			t.Error("results then a nonzero exit was not an Error")
		}
		if _, done := harnessExitedBadly(bad, exit, time.Second, "h"); done {
			t.Error("miscompares must outrank the exit status and reach the caller's Fail")
		}
	})
}

// A SNAPSHOT line becomes a progress snapshot; only the reporting end prints
// the collective's worst batch, every end its own readings.
func TestSnapshotsAreEmittedAsTheyArrive(t *testing.T) {
	line := "SNAPSHOT seq=3 elapsed_s=45.20 batches=120 wrong=0 min_busbw_gbs=505.5 min_algbw_gbs=256 last_busbw_gbs=510"
	out := captureStdout(t, func() {
		sn := newSnapshotter(true)
		sn.line("nccl_pair: hello")
		sn.line(line)
	})
	res := runner.Parse(kind, out+"NCCL_ERROR: cut short\n", exitError)
	for name, want := range map[string]string{
		"heartbeatSeq": "1", "elapsedS": "45.20", "iterationsCompleted": "120", "miscompares": "0",
		"minBusBandwidthGBs": "505.50",
	} {
		if got := res.Partial[name]; got != want {
			t.Errorf("snapshot %s = %q, want %q\n%s", name, got, want, out)
		}
	}
	if !strings.Contains(out, "| nccl_pair: hello") || !strings.Contains(out, "| SNAPSHOT seq=3") {
		t.Errorf("harness lines were not echoed with the guard prefix:\n%s", out)
	}
	worker := captureStdout(t, func() { newSnapshotter(false).line(line) })
	if strings.Contains(worker, "minBusBandwidthGBs") {
		t.Errorf("a non-reporting rank printed the collective's figure:\n%s", worker)
	}
	if _, ok := parseSnapshot("SNAPSHOT seq=1 elapsed_s=1"); ok {
		t.Error("a SNAPSHOT line missing fields was read")
	}
}

func TestLineWriterSplitsAcrossWrites(t *testing.T) {
	var got []string
	w := &lineWriter{onLine: func(l string) { got = append(got, l) }}
	_, _ = w.Write([]byte("RESULT size"))
	_, _ = w.Write([]byte("_bytes=8\nSNAP"))
	_, _ = w.Write([]byte("SHOT seq=1\ntail"))
	w.flush()
	want := []string{"RESULT size_bytes=8", "SNAPSHOT seq=1", "tail"}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Errorf("lines = %q, want %q", got, want)
	}
	if w.String() != "RESULT size_bytes=8\nSNAPSHOT seq=1\ntail" {
		t.Errorf("collected %q", w.String())
	}
}
