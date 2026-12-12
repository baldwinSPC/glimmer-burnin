// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package main

import (
	"strings"
	"testing"
)

// The probe's lines are hpl_mxp.cu's runProbe printf formats; the decisions
// behind them (budget, plan) are device_fold.h's, tested in gpu-burn.

const twoDevices = `probe_visible=2
probe_device=0 cc=9.0 mem=85029158912 bus=0000:18:00.0 name=NVIDIA H100 80GB HBM3
probe_device=1 cc=9.0 mem=84987215872 bus=0000:2a:00.0 name=NVIDIA H100 80GB HBM3
probe_min_mem_bytes=84987215872
`

func TestParseProbe(t *testing.T) {
	p := parseProbe(twoDevices, 0)
	if p.problem != "" || p.devices != 2 || p.minMemBytes != 84987215872 {
		t.Fatalf("parseProbe = %+v", p)
	}
	if !strings.Contains(p.identities[1], "NVIDIA H100 80GB HBM3 (CC 9.0, 0000:2a:00.0)") {
		t.Errorf("identity = %q", p.identities[1])
	}

	for name, tc := range map[string]struct {
		out  string
		exit int
		says string
	}{
		"budget mismatch": {"probe_visible=8\nprobe_error=the runtime shows 8 device(s) but this pod was allocated 4; a budget is a count, not an identity\n", 3,
			"allocated 4"},
		"no kernel for the part": {"probe_visible=1\nprobe_nokernel=11.0 no kernel image is available for execution on the device\nprobe_min_mem_bytes=0\n", 3,
			"compute capability 11.0"},
		"nothing visible":                 {"probe_visible=0\nprobe_error=no accelerator visible to this container\n", 3, "no accelerator visible"},
		"a crash with no word":            {"", 139, "exited 139"},
		"zero devices and a clean exit":   {"probe_visible=0\nprobe_min_mem_bytes=0\n", 0, "no NVIDIA accelerator"},
		"fewer reports than devices seen": {"probe_visible=2\nprobe_device=0 cc=9.0 mem=1 bus=x name=y\nprobe_min_mem_bytes=1\n", 0, "1 of 2"},
		"an arch the image was not built for": {"probe_visible=1\nprobe_error=device 0: unsupported device: X reports compute capability 11.0\nprobe_min_mem_bytes=0\n", 3,
			"compute capability 11.0"},
	} {
		got := parseProbe(tc.out, tc.exit)
		if got.problem == "" || !strings.Contains(got.problem, tc.says) {
			t.Errorf("%s: problem = %q, want one containing %q", name, got.problem, tc.says)
		}
	}
}

// A node known to carry more accelerators than the pod can see is a Fail of
// the node, and it is not reported as an Error alongside.
func TestParseProbeExpectedAcceleratorMissing(t *testing.T) {
	got := parseProbe("probe_visible=6\nprobe_fail=ExpectedHardwareAbsent: the node is known to carry 8 accelerator(s)\n", 1)
	if got.problem != "" || !strings.HasPrefix(got.failure, "ExpectedHardwareAbsent:") {
		t.Errorf("parseProbe = %+v, want an ExpectedHardwareAbsent failure and no problem", got)
	}
}

// What `watch` prints — device_fold.h's printFold plus the folded keys — is
// forwarded line for line; anything that is not a snake_case key=value line
// (the spread reasons go to stderr, but a stray line must not become a
// metric) is dropped.
func TestForwardMetrics(t *testing.T) {
	out := captureStdout(t, func() {
		forwardMetrics("gpu_temp_c=81.0\nmean_temp_under_load_c=75.5\npower_draw_w=690.2\n" +
			"device_count=8\ndevices_visible=8\n# spread x not reported: why=because\nHPL=1\n=3\nempty=\n")
	})
	for _, want := range []string{"gpu_temp_c=81.0", "mean_temp_under_load_c=75.5", "power_draw_w=690.2", "device_count=8"} {
		if !strings.Contains(out, want+"\n") {
			t.Errorf("forwarded output lacks %q:\n%s", want, out)
		}
	}
	for _, bad := range []string{"spread", "HPL=", "empty="} {
		if strings.Contains(out, bad) {
			t.Errorf("forwarded %q:\n%s", bad, out)
		}
	}
}
