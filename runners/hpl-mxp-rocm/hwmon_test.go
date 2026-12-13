// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// The solve's power and temperature come from each render node's hwmon. A
// node with no hwmon, or one whose readings cannot be read or parsed, leaves
// powerDrawW, gpuTempC and meanTempUnderLoadC OMITTED — never 0, never n/a —
// and the run's verdict then rests on the residual alone, which a gate on a
// thermal key fails closed on (pkg/verdict).
func TestThermalMetricsAreOmittedWithoutAReadableHwmon(t *testing.T) {
	for name, stage := range map[string]func(t *testing.T, drm string){
		"no hwmon directory": func(t *testing.T, drm string) {
			mustWrite(t, filepath.Join(drm, "renderD128", "device", "mem_info_vram_total"), "68702699520\n")
		},
		"hwmon whose readings are not numbers": func(t *testing.T, drm string) {
			hw := filepath.Join(drm, "renderD128", "device", "hwmon", "hwmon3")
			mustWrite(t, filepath.Join(hw, "power1_average"), "N/A\n")
			mustWrite(t, filepath.Join(hw, "temp1_input"), "\n")
		},
		"hwmon whose readings cannot be opened": func(t *testing.T, drm string) {
			hw := filepath.Join(drm, "renderD128", "device", "hwmon", "hwmon3")
			// A directory where a file should be: open succeeds, read fails.
			for _, f := range []string{"power1_average", "power1_input", "temp1_input"} {
				if err := os.MkdirAll(filepath.Join(hw, f), 0o755); err != nil {
					t.Fatal(err)
				}
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			drm := t.TempDir()
			stage(t, drm)
			out := captureStdout(t, func() {
				w := startWatcher(drm, []string{"renderD128"}, 5*time.Millisecond)
				time.Sleep(30 * time.Millisecond)
				w.finish()
			})
			for _, key := range []string{"powerDrawW", "gpuTempC", "meanTempUnderLoadC"} {
				if strings.Contains(out, key+"=") {
					t.Errorf("%s was printed with nothing read:\n%s", key, out)
				}
			}
		})
	}

	// Control: a readable hwmon prints the keys, so the omissions above are
	// the fault, not a watcher that never samples.
	drm := t.TempDir()
	hw := filepath.Join(drm, "renderD128", "device", "hwmon", "hwmon3")
	mustWrite(t, filepath.Join(hw, "power1_average"), "350000000\n")
	mustWrite(t, filepath.Join(hw, "temp1_input"), "61000\n")
	out := captureStdout(t, func() {
		w := startWatcher(drm, []string{"renderD128"}, 5*time.Millisecond)
		time.Sleep(30 * time.Millisecond)
		w.finish()
	})
	for _, want := range []string{"powerDrawW=350.0", "gpuTempC=61.0"} {
		if !strings.Contains(out, want) {
			t.Errorf("control: %s missing from:\n%s", want, out)
		}
	}
}

func mustWrite(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}
