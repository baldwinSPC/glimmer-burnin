// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/baldwinSPC/glimmer-burnin/pkg/runner"
)

// fakeRASWindow stands a shell script in for ras_window.cc, speaking its
// protocol: "open", then on stdin EOF the deltas, an optional fail line, and
// the exit status.
func fakeRASWindow(t *testing.T, body string) {
	t.Helper()
	p := filepath.Join(t.TempDir(), "ras-window")
	if err := os.WriteFile(p, []byte("#!/bin/sh\n"+body), 0o755); err != nil {
		t.Fatal(err)
	}
	old := rasWindowBin
	rasWindowBin = p
	t.Cleanup(func() { rasWindowBin = old })
}

func TestRASWindowRelaysDeltasAndJudges(t *testing.T) {
	cases := []struct {
		name    string
		script  string
		failed  bool
		wantErr bool
	}{
		{"quiet", "echo open\ncat >/dev/null\necho amd_bad_pages_window=0\necho amd_ras_umc_ce_window=2\nexit 0\n", false, false},
		{"page retired", "echo open\ncat >/dev/null\necho amd_bad_pages_window=1\necho 'RAS_WINDOW_FAIL: gpu_vram_bad_pages +1'\nexit 1\n", true, false},
		{"ue rose", "echo open\ncat >/dev/null\necho amd_bad_pages_window=n/a\necho amd_ras_umc_ue_window=1\necho 'RAS_WINDOW_FAIL: umc ue rose by 1'\nexit 1\n", true, false},
		{"crashed", "echo open\ncat >/dev/null\nexit 139\n", false, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			fakeRASWindow(t, c.script)
			var failed bool
			var why string
			var err error
			out := captureStdout(t, func() {
				w, oerr := openRASWindow()
				if oerr != nil {
					t.Fatalf("open: %v", oerr)
				}
				failed, why, err = w.close()
			})
			if failed != c.failed || (err != nil) != c.wantErr {
				t.Fatalf("failed=%v why=%q err=%v, want failed=%v err=%v", failed, why, err, c.failed, c.wantErr)
			}
			if c.failed && !strings.Contains(why, "rose") && !strings.Contains(why, "gpu_vram_bad_pages") {
				t.Errorf("why = %q", why)
			}
			if strings.Contains(out, "RAS_WINDOW_FAIL") || strings.Contains(out, "open\n") {
				t.Errorf("protocol lines leaked to stdout:\n%s", out)
			}
			if c.name != "crashed" {
				res := runner.Parse(kind, out, exitPass)
				if len(res.Metrics) == 0 || len(res.InvalidNames) != 0 {
					t.Errorf("relayed deltas did not parse to metrics: %+v\n%s", res, out)
				}
				_, measured := res.Metrics["amdBadPagesWindow"]
				_, declared := res.Unmeasurable["amdBadPagesWindow"]
				if !measured && !declared {
					t.Errorf("the bad-page growth was not relayed: %+v\n%s", res.Metrics, out)
				}
			}
		})
	}
}

func TestRASWindowThatNeverOpensIsAnError(t *testing.T) {
	fakeRASWindow(t, "exit 2\n")
	if _, err := openRASWindow(); err == nil {
		t.Fatal("a helper that never said open must not open a window")
	}
	rasWindowBin = filepath.Join(t.TempDir(), "absent")
	if _, err := openRASWindow(); err == nil {
		t.Fatal("an absent helper must not open a window")
	}
}
