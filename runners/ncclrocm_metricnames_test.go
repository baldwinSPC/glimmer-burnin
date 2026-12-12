// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package runners

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/baldwinSPC/glimmer-burnin/pkg/contract"
	"github.com/baldwinSPC/glimmer-burnin/pkg/runner"
)

// The seam between nccl-rocm's stdout and the canonical names a threshold is
// written against. It lives here, not in runners/nccl-rocm/, for the reason
// memorybw_metricnames_test.go gives: a Go file beside C++ sources breaks the
// module build.
//
// The fixtures under runners/nccl-rocm/testdata/stdout-*.txt are written in
// the exact shape rccl_pair.cc prints — they are NOT captures from hardware;
// there is no MI300X-class node or RDMA fabric to capture from — and
// TestNcclRocmFixturesPrintOnlyKeysTheSourcePrints holds them to the source,
// so a key renamed in one and not the other fails here.
//
// What this caught when it was written: the runner printed busbw_gbs= and
// algbw_gbs=, which normalise to busbwGbs/algbwGbs — unregistered, so every
// busBandwidthGBs gate on an AMD node failed closed however healthy the link.
// It now prints nccl-tests' busbw=/algbw=, which the nccl kind aliases, the
// same spelling the NVIDIA image prints.

const ncclRocmDir = "nccl-rocm"

func readNcclRocmFixture(t *testing.T, name string) string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(ncclRocmDir, "testdata", name))
	if err != nil {
		t.Fatalf("reading fixture: %v", err)
	}
	return string(raw)
}

func TestNcclRocmGatedFiguresReachTheirCanonicalNames(t *testing.T) {
	cases := []struct {
		fixture string
		exit    int
		verdict runner.Verdict
		want    map[string]string
		absent  []string
	}{
		{
			fixture: "stdout-pair-sweep.txt", exit: 0, verdict: runner.VerdictPass,
			want: map[string]string{
				"busBandwidthGBs": "6.3812", "algBandwidthGBs": "6.3812", "miscompares": "0",
				"ranks": "2", "deviceCount": "1", "devicesVisible": "1", "elapsedS": "0.41", "gfxTarget": "gfx1151",
			},
			// A sweep did not soak, so the soak's gate has nothing to read and
			// fails closed rather than passing on a figure nobody measured.
			absent: []string{"minBusBandwidthGBs", "iterationsCompleted", "busbwGbs", "algbwGbs"},
		},
		{
			fixture: "stdout-group-soak.txt", exit: 0, verdict: runner.VerdictPass,
			want: map[string]string{
				"busBandwidthGBs": "326.0633", "minBusBandwidthGBs": "301.4410", "iterationsCompleted": "51190",
				// Three nodes of eight: ranks is the TOTAL clique, deviceCount
				// what this rank drove.
				"ranks": "24", "deviceCount": "8", "elapsedS": "3600.84",
			},
		},
		{
			// A miscompare is the one hardware verdict, and the soak's figures
			// still arrive beside it.
			fixture: "stdout-node-soak-miscompare.txt", exit: 1, verdict: runner.VerdictFail,
			want: map[string]string{"miscompares": "4096", "minBusBandwidthGBs": "290.0100"},
		},
		{
			// The Node path's "nothing was timed" guard: Error, and no
			// bandwidth figure at all — never a pass with no number.
			fixture: "stdout-node-nothing-timed.txt", exit: 3, verdict: runner.VerdictError,
			absent: []string{"busBandwidthGBs", "algBandwidthGBs"},
		},
		{
			fixture: "stdout-budget-mismatch.txt", exit: 3, verdict: runner.VerdictError,
			absent: []string{"busBandwidthGBs", "deviceCount"},
		},
		{
			fixture: "stdout-rdma-refused.txt", exit: 3, verdict: runner.VerdictError,
			absent: []string{"busBandwidthGBs"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.fixture, func(t *testing.T) {
			res := runner.Parse("nccl", readNcclRocmFixture(t, tc.fixture), tc.exit)
			if res.Verdict != tc.verdict {
				t.Errorf("verdict = %v, want %v (message %q)", res.Verdict, tc.verdict, res.Message)
			}
			for name, want := range tc.want {
				if got, ok := res.Metrics[name]; !ok {
					t.Errorf("%q missing; the operator got %v", name, res.Metrics)
				} else if got != want {
					t.Errorf("%q = %q, want %q", name, got, want)
				}
			}
			for _, name := range tc.absent {
				if _, ok := res.Metrics[name]; ok {
					t.Errorf("%q is present and must not be: %v", name, res.Metrics)
				}
			}
			if len(res.InvalidNames) != 0 {
				t.Errorf("invalid metric names: %v", res.InvalidNames)
			}
			// Every figure a profile can gate on is registered. Evidence-only
			// bookkeeping (rank, nranks, ports, rcclVersion, peakSizeBytes)
			// predates this check and is left as it was.
			for _, name := range []string{"busBandwidthGBs", "algBandwidthGBs", "minBusBandwidthGBs",
				"miscompares", "iterationsCompleted", "deviceCount", "devicesVisible", "ranks", "elapsedS"} {
				if _, ok := res.Metrics[name]; !ok {
					continue
				}
				if _, known := contract.Lookup(name); !known {
					t.Errorf("%q is emitted but not in the registry", name)
				}
			}
		})
	}
}

// TestNcclRocmFixturesPrintOnlyKeysTheSourcePrints keeps the fixtures honest:
// every key=value line in them is one rccl_pair.cc has a printf for.
func TestNcclRocmFixturesPrintOnlyKeysTheSourcePrints(t *testing.T) {
	src, err := os.ReadFile(filepath.Join(ncclRocmDir, "rccl_pair.cc"))
	if err != nil {
		t.Fatal(err)
	}
	// The keys of every printf format: "key=%" at the start or after \n.
	printed := map[string]bool{}
	for _, m := range regexp.MustCompile(`(?:"|\\n)([A-Za-z_]+)=%`).FindAllStringSubmatch(string(src), -1) {
		printed[m[1]] = true
	}
	if len(printed) < 10 {
		t.Fatalf("found only %d printed keys in rccl_pair.cc; the pattern this guard reads has moved", len(printed))
	}
	entries, err := filepath.Glob(filepath.Join(ncclRocmDir, "testdata", "stdout-*.txt"))
	if err != nil || len(entries) == 0 {
		t.Fatalf("no stdout fixtures found: %v", err)
	}
	for _, f := range entries {
		raw, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		for _, line := range strings.Split(string(raw), "\n") {
			k, _, ok := strings.Cut(line, "=")
			if !ok || strings.ContainsAny(k, " :") {
				continue // a marker line or prose
			}
			if !printed[k] {
				t.Errorf("%s prints %q, which rccl_pair.cc never prints", filepath.Base(f), k)
			}
		}
	}
	for _, gone := range []string{"busbw_gbs", "algbw_gbs"} {
		if printed[gone] {
			t.Errorf("rccl_pair.cc prints %s= again; it normalises to an unregistered name", gone)
		}
	}
}
