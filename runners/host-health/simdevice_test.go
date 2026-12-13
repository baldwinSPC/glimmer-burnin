//go:build unix

package main

import (
	"bytes"
	"fmt"
	"testing"
	"time"

	"github.com/baldwinSPC/glimmer-burnin/internal/simdevice"
	"github.com/baldwinSPC/glimmer-burnin/pkg/contract"
	"github.com/baldwinSPC/glimmer-burnin/pkg/runner"
	"github.com/baldwinSPC/glimmer-burnin/pkg/verdict"
)

// #771: host-health against a simulated node of every supported part — the
// real runner code, reading a simulated sysfs, a simulated kernel log and an
// nvidia-smi answering from a simulated NVML tree, with faults injected. Until
// this existed the multi-GPU paths here had run against hand-built fixtures of
// one or two devices and against the one part on hand.
func runOnSimulatedNode(t *testing.T, n *simdevice.Node) (runner.Result, string) {
	t.Helper()
	cfg := config{
		window:       15 * time.Second,
		kmsgPath:     n.Root + "/no-kmsg-in-this-container",
		kernLogPaths: []string{n.KernLog()},
		sysfsRoot:    n.SysfsRoot(),
		nvidiaSMI:    n.NvidiaSMI(),
		probeTimeout: 8 * time.Second,
		run:          execRunner,
		now:          time.Now,
		// The window is where in-window faults land: a link that drops while
		// the runner is watching.
		sleep: func(time.Duration) {
			if err := n.Advance(); err != nil {
				t.Fatal(err)
			}
		},
	}
	var out bytes.Buffer
	code := run(cfg, &out)
	return runner.Parse(string(contract.KindHostHealth), out.String(), code), out.String()
}

func TestHostHealthOnEverySimulatedPart(t *testing.T) {
	for _, p := range simdevice.Parts {
		nvidia := p.VendorID == simdevice.VendorNVIDIA
		t.Run(p.Name, func(t *testing.T) {
			t.Parallel()
			t.Run("healthy", func(t *testing.T) {
				n, err := simdevice.Build(t.TempDir(), p)
				if err != nil {
					t.Fatal(err)
				}
				res, out := runOnSimulatedNode(t, n)
				if res.ExitCode != exitPass {
					t.Fatalf("exit %d, want 0:\n%s", res.ExitCode, out)
				}
				wantECC := "0"
				if !p.ECC {
					wantECC = "" // declared unmeasurable instead
					if !res.Unmeasurable["eccUncorrectedLifetime"] {
						t.Errorf("a part with no ECC must declare eccUncorrectedLifetime unmeasurable:\n%s", out)
					}
				}
				if got := res.Metrics["eccUncorrectedLifetime"]; got != wantECC {
					t.Errorf("eccUncorrectedLifetime = %q, want %q", got, wantECC)
				}
				if got := res.Metrics["nicLinkDownEvents"]; got != "0" {
					t.Errorf("nicLinkDownEvents = %q, want a measured 0", got)
				}
				if nvidia {
					if got := res.Metrics["devicesVisible"]; got != fmt.Sprint(p.GPUs) {
						t.Errorf("devicesVisible = %q, want %d", got, p.GPUs)
					}
					if got := res.Metrics["gpuName"]; got != p.Model {
						t.Errorf("gpuName = %q, want %q", got, p.Model)
					}
				} else {
					if got := res.Metrics["amdGpus"]; got != fmt.Sprint(p.GPUs) {
						t.Errorf("amdGpus = %q, want %d", got, p.GPUs)
					}
					if got := res.Metrics["nvmlStatus"]; got != "absent" {
						t.Errorf("nvmlStatus = %q on an AMD node, want absent", got)
					}
				}
			})

			t.Run("ecc-uncorrected", func(t *testing.T) {
				n, err := simdevice.Build(t.TempDir(), p, simdevice.ECCUncorrected)
				if err != nil {
					t.Fatal(err)
				}
				res, out := runOnSimulatedNode(t, n)
				if !p.ECC {
					// Nowhere to put the error: the part has no ECC NVML can see.
					if res.ExitCode != exitPass || !res.Unmeasurable["eccUncorrectedLifetime"] {
						t.Errorf("exit %d, unmeasurable %v; want a pass with eccUncorrectedLifetime declared n/a:\n%s",
							res.ExitCode, res.Unmeasurable, out)
					}
					return
				}
				if res.ExitCode != exitFail || res.Metrics["eccUncorrectedLifetime"] != "2" {
					t.Errorf("exit %d, eccUncorrectedLifetime %q; want 1 and 2:\n%s", res.ExitCode, res.Metrics["eccUncorrectedLifetime"], out)
				}
			})

			t.Run("degraded-link", func(t *testing.T) {
				n, err := simdevice.Build(t.TempDir(), p, simdevice.DegradedLink)
				if err != nil {
					t.Fatal(err)
				}
				res, out := runOnSimulatedNode(t, n)
				if res.ExitCode != exitFail || res.Metrics["nicLinkDownEvents"] != "1" {
					t.Errorf("exit %d, nicLinkDownEvents %q; want 1 and 1:\n%s",
						res.ExitCode, res.Metrics["nicLinkDownEvents"], out)
				}
			})

			t.Run("lost-device", func(t *testing.T) {
				n, err := simdevice.Build(t.TempDir(), p, simdevice.LostDevice)
				if err != nil {
					t.Fatal(err)
				}
				res, out := runOnSimulatedNode(t, n)
				// The runner passes on what it COULD read. The ECC counter it
				// could not read for every GPU is OMITTED, never zero, so the
				// profile's gate on it fails closed.
				if nvidia {
					if got := res.Printed()["nvmlStatus"]; got != "error" {
						t.Errorf("nvmlStatus = %q, want error", got)
					}
				} else if got := res.Printed()["amdGpus"]; got != fmt.Sprint(p.GPUs) {
					t.Errorf("amdGpus = %q, want %d: the card is still on the bus", got, p.GPUs)
				}
				if !nvidia && !p.ECC {
					// An AMD part with no RAS block (Strix Halo) gives
					// host-health nothing per device to read: the card is on
					// the bus and the ECC counter is honestly n/a either way.
					// The loss is the device runners' to find (one device
					// fewer than the bus lists: ExpectedHardwareAbsent, in
					// cmd/burnin's simulated run).
					if !res.Unmeasurable["eccUncorrectedLifetime"] {
						t.Errorf("eccUncorrectedLifetime must stay declared n/a on a part with no RAS:\n%s", out)
					}
					return
				}
				if v, ok := res.Metrics["eccUncorrectedLifetime"]; ok || res.Unmeasurable["eccUncorrectedLifetime"] {
					t.Errorf("eccUncorrectedLifetime = %q with a GPU unreachable; it must be omitted:\n%s", v, out)
				}
				gate := contract.Threshold{Metric: "eccUncorrectedLifetime", Comparison: contract.EQ, Value: "0",
					Applicability: contract.RequiredIfMeasurable}
				if o := verdict.Evaluate(res.Metrics, res.Unmeasurable, []contract.Threshold{gate}); o.Passed {
					t.Errorf("a node with a lost device passed %s %s %s:\n%s", gate.Metric, gate.Comparison, gate.Value, out)
				}
			})
		})
	}
}
