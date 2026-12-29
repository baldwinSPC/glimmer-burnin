// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package main

import (
	"errors"
	"strings"
	"testing"
)

// The decision this runner exists to own (#656). Each case is a state a real
// node can be in, with a GPU and an RDMA device present. The assertion is on
// the ANSWER: measured over which path, Skip only when the driver says the GPU
// cannot be a GPUDirect target, and Error for everything that should work and
// does not.
func TestDecide(t *testing.T) {
	const bus = "0000:18:00.0"
	dev := func(dmabuf, gdr int) probeResult {
		return probeResult{Devices: []probeDevice{{Index: 0, Bus: bus, DMABuf: dmabuf, GDR: gdr}}}
	}
	withPeermem := applicability{GPUPresent: true, PeermemModule: true}
	withProvider := applicability{GPUPresent: true, Providers: []string{"some_vendor_mem"}}
	bare := applicability{GPUPresent: true}

	for _, tc := range []struct {
		name     string
		app      applicability
		pr       probeResult
		force    string
		wantExit int
		wantPath string
		mentions string
	}{
		{
			// THE ISSUE: a dma-buf-only stack used to read as "not applicable".
			name: "dma-buf supported, no provider: measured over dma-buf",
			app:  bare, pr: dev(1, 1), wantPath: pathDMABuf,
		},
		{
			name: "both available: dma-buf is preferred",
			app:  withPeermem, pr: dev(1, 1), wantPath: pathDMABuf,
		},
		{
			// Proprietary kernel modules: no dma-buf, nvidia_peermem loaded.
			name: "no dma-buf, provider registered: measured over the provider",
			app:  withProvider, pr: dev(0, 1), wantPath: pathPeermem,
		},
		{
			name: "driver too old to report gdr, provider loaded: the provider",
			app:  withPeermem, pr: dev(-1, -1), wantPath: pathPeermem,
		},
		{
			// THE ISSUE: a misconfigured node used to read as "not applicable".
			name: "GPUDirect attested, no provider, no dma-buf: Error",
			app:  bare, pr: dev(0, 1), wantExit: exitError,
			mentions: "no peer-memory provider is registered",
		},
		{
			name: "driver reports nothing and no provider: Error, never a Skip",
			app:  bare, pr: dev(-1, -1), wantExit: exitError,
			mentions: "did not report dma-buf support",
		},
		{
			// GB10: the driver says the device is no GPUDirect target at all.
			name: "driver attests neither path (GB10): Skip",
			app:  bare, pr: dev(0, 0), wantExit: exitSkip,
			mentions: "GB10",
		},
		{
			name: "a provider does not make a non-target a target",
			app:  withPeermem, pr: dev(0, 0), wantExit: exitSkip,
		},
		{
			name: "CUDA sees no device though the driver bound one: Error",
			app:  applicability{GPUPresent: true, GPUs: []string{bus}}, pr: probeResult{}, wantExit: exitError,
			mentions: "CUDA enumerates none",
		},
		{
			name: "forced peermem with a provider uses it even when dma-buf works",
			app:  withPeermem, pr: dev(1, 1), force: pathPeermem, wantPath: pathPeermem,
		},
		{
			name: "forced dmabuf on a GPU without it is an Error, not a fallback",
			app:  withPeermem, pr: dev(0, 1), force: pathDMABuf, wantExit: exitError,
			mentions: "rules out the peer-memory provider",
		},
		{
			name: "forced peermem with no provider is an Error",
			app:  bare, pr: dev(1, 1), force: pathPeermem, wantExit: exitError,
			mentions: "rules out dma-buf",
		},
		{
			name: "an unknown forced path is an Error",
			app:  withPeermem, pr: dev(1, 1), force: "nvlink", wantExit: exitError,
			mentions: "is not one of",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := decide(tc.app, tc.pr, tc.force)
			if d.Exit != tc.wantExit {
				t.Fatalf("exit = %d (%q), want %d", d.Exit, d.Reason, tc.wantExit)
			}
			if tc.wantExit != 0 {
				if len(d.Measure) != 0 {
					t.Errorf("a refused run must measure nothing, got %v", d.Measure)
				}
				if !strings.Contains(d.Reason, tc.mentions) {
					t.Errorf("reason %q does not mention %q", d.Reason, tc.mentions)
				}
				return
			}
			if len(d.Measure) != 1 || d.Measure[0].Path != tc.wantPath {
				t.Fatalf("measure = %v, want one GPU over %s", d.Measure, tc.wantPath)
			}
		})
	}
}

// A board with one non-target among targets measures the targets and counts
// the other as unjudged; one GPU with no working path among good ones is an
// Error for the whole node, because a pass would certify the board.
func TestDecideMixedBoards(t *testing.T) {
	app := applicability{GPUPresent: true}
	d := decide(app, probeResult{Devices: []probeDevice{
		{Index: 0, Bus: "0000:18:00.0", DMABuf: 1, GDR: 1},
		{Index: 1, Bus: "0000:2a:00.0", DMABuf: 0, GDR: 0},
	}}, "")
	if d.Exit != 0 || len(d.Measure) != 1 || len(d.Unjudged) != 1 {
		t.Fatalf("decision = %+v, want one measured and one unjudged", d)
	}

	d = decide(app, probeResult{Devices: []probeDevice{
		{Index: 0, Bus: "0000:18:00.0", DMABuf: 1, GDR: 1},
		{Index: 1, Bus: "0000:2a:00.0", DMABuf: 0, GDR: 1},
	}}, "")
	if d.Exit != exitError || !strings.Contains(d.Reason, "0000:2a:00.0") {
		t.Fatalf("decision = %+v, want an Error naming 0000:2a:00.0", d)
	}
}

// The GB10 skip must say WHY it is architectural. Without that, the next
// engineer's first move is to try to install nvidia_peermem on a part that
// cannot use it, and their second is to file a bug against this runner.
func TestGB10SkipExplainsItself(t *testing.T) {
	d := decide(applicability{GPUPresent: true},
		probeResult{Devices: []probeDevice{{Bus: "000f:01:00.0", DMABuf: 0, GDR: 0}}}, "")
	for _, want := range []string{"GB10", "NVLink-C2C", "ARCHITECTURAL", "ib-write-bw", "000f:01:00.0"} {
		if !strings.Contains(d.Reason, want) {
			t.Errorf("the skip reason should mention %q so it is actionable; got:\n%s", want, d.Reason)
		}
	}
}

func TestParseProbe(t *testing.T) {
	pr, err := parseProbe("driver_api_version=12090\ndevices=2\n" +
		"device index=1 bus=0000:2A:00.0 dmabuf=1 gdr=1\n" +
		"device index=0 bus=00000000:18:00.0 dmabuf=0 gdr=-1\n")
	if err != nil {
		t.Fatal(err)
	}
	if pr.DriverVersion != 12090 || len(pr.Devices) != 2 {
		t.Fatalf("parsed %+v", pr)
	}
	// Sorted by bus, normalised to sysfs spelling.
	if pr.Devices[0].Bus != "0000:18:00.0" || pr.Devices[0].GDR != -1 || pr.Devices[1].Bus != "0000:2a:00.0" {
		t.Errorf("devices = %+v", pr.Devices)
	}

	if pr, err := parseProbe("devices=0\n"); err != nil || len(pr.Devices) != 0 {
		t.Errorf("no device: %+v, %v", pr, err)
	}

	for name, out := range map[string]string{
		"driver error":       "error=cuInit failed: CUDA_ERROR_NOT_INITIALIZED (3)\n",
		"no count":           "device index=0 bus=0000:18:00.0 dmabuf=1 gdr=1\n",
		"count disagrees":    "devices=2\ndevice index=0 bus=0000:18:00.0 dmabuf=1 gdr=1\n",
		"unparseable device": "devices=1\ndevice index=0 bus=nope dmabuf=1 gdr=1\n",
		"missing attribute":  "devices=1\ndevice index=0 bus=0000:18:00.0 dmabuf=1\n",
		"attribute range":    "devices=1\ndevice index=0 bus=0000:18:00.0 dmabuf=2 gdr=1\n",
		"empty":              "",
	} {
		if _, err := parseProbe(out); !errors.Is(err, errProbe) {
			t.Errorf("%s: err = %v, want errProbe", name, err)
		}
	}
}

func TestNormBus(t *testing.T) {
	for in, want := range map[string]string{
		"0000:18:00.0":     "0000:18:00.0",
		"00000000:18:00.0": "0000:18:00.0",
		"0009:01:00.0":     "0009:01:00.0",
		"000F:01:00.1":     "000f:01:00.1",
		"18:00.0":          "0000:18:00.0",
	} {
		if got, ok := normBus(in); !ok || got != want {
			t.Errorf("normBus(%q) = %q, %v; want %q", in, got, ok, want)
		}
	}
	for _, bad := range []string{"", "0000:18:00", "0000:18:20.0", "0000:18:00.8", "x:18:00.0", "1:2:3:4.0"} {
		if got, ok := normBus(bad); ok {
			t.Errorf("normBus(%q) = %q, want refused", bad, got)
		}
	}
}

func TestGPUModel(t *testing.T) {
	dir := t.TempDir()
	write := func(name, content string) string {
		p := dir + "/" + name
		if err := osWriteFile(p, content); err != nil {
			t.Fatal(err)
		}
		return p
	}
	// GB10's driver genuinely reports "Unknown" here. That is the driver's
	// answer, not a parse failure, and it must be passed through rather than
	// turned into an error a reader would chase.
	if got := gpuModel(write("gb10", "Model: \t\t Unknown\nIRQ: \t\t 490\n")); got != "model Unknown" {
		t.Errorf("gpuModel = %q, want %q", got, "model Unknown")
	}
	if got := gpuModel(write("named", "Model: \t\t NVIDIA H100 80GB HBM3\n")); got != "model NVIDIA H100 80GB HBM3" {
		t.Errorf("gpuModel = %q", got)
	}
	if got := gpuModel(dir + "/absent"); got != "model unreadable" {
		t.Errorf("gpuModel on a missing file = %q", got)
	}
}
