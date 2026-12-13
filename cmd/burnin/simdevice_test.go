//go:build unix

package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	api "github.com/baldwinSPC/glimmer-burnin/api/v1alpha1"
	"github.com/baldwinSPC/glimmer-burnin/internal/simdevice"
	"github.com/baldwinSPC/glimmer-burnin/pkg/contract"
	"github.com/baldwinSPC/glimmer-burnin/pkg/hostinfo"
	"github.com/baldwinSPC/glimmer-burnin/pkg/localrun"
	"github.com/baldwinSPC/glimmer-burnin/pkg/nodetelemetry"
)

// simImage is the image a simulated suite for part p names for one kind and
// vendor: the runner a profile for p would name (the SM10x compute-smoke image
// on a B200), and the vendor's primary image for the other vendor. Which one
// ran is in the runtime stand-in's argv log, so plan resolution is observable.
func simImage(k simdevice.DeviceKind, p simdevice.Part, vendor string) string {
	dir := string(k.Kind)
	if vendor == p.Vendor() {
		dir = k.RunnerFor(p).Dir
	}
	return "sim.invalid/" + dir + ":" + vendor
}

// simKinds are the device-runner kinds with an image for part p.
func simKinds(p simdevice.Part) []simdevice.DeviceKind {
	var out []simdevice.DeviceKind
	for _, k := range simdevice.DeviceKinds {
		if k.RunnerFor(p) != nil {
			out = append(out, k)
		}
	}
	return out
}

// simSuite is one profile with every device-runner kind the part's vendor has
// an image for, each asking for the whole board and gating on its size — what
// a fleet writes per SKU (docs/dev/multi-device.md) — plus eccErrors where the
// runner reports it.
func simSuite(p simdevice.Part) string {
	var b strings.Builder
	var refs []string
	for _, k := range simKinds(p) {
		r := k.RunnerFor(p)
		fmt.Fprintf(&b, `---
apiVersion: burnin.glimmer.ai/v1alpha1
kind: BurnInTest
metadata:
  name: %[1]s
spec:
  kind: %[1]s
  runner:
    imagesByVendor:
      - vendor: nvidia
        image: %[2]s
      - vendor: amd
        image: %[3]s
  resources:
    limits:
      %[4]s: "%[5]d"
  thresholds:
    - metric: deviceCount
      comparison: Equal
      value: "%[5]d"
`, k.Kind, simImage(k, p, "nvidia"), simImage(k, p, "amd"), p.Resource(), p.GPUs)
		if slices.Contains(r.Fold, "ecc_errors") {
			b.WriteString(`    - metric: eccErrors
      comparison: Equal
      value: "0"
      applicability: RequiredIfMeasurable
`)
		}
		refs = append(refs, "    - testRef: "+string(k.Kind))
	}
	fmt.Fprintf(&b, `---
apiVersion: burnin.glimmer.ai/v1alpha1
kind: BurnInProfile
metadata:
  name: acceptance
spec:
  tests:
%s
`, strings.Join(refs, "\n"))
	return b.String()
}

// simRun is `burnin run` on a simulated node: the host probe reads the node's
// sysfs, and docker is the node's runtime stand-in.
func simRun(t *testing.T, n *simdevice.Node) (code int, env contract.Envelope, argv string) {
	t.Helper()
	bin := t.TempDir()
	docker := filepath.Join(bin, "docker")
	images := map[string]string{}
	for _, k := range simKinds(n.Part) {
		images[simImage(k, n.Part, n.Part.Vendor())] = string(k.Kind)
	}
	if err := n.WriteRuntime(docker, images); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	saved := probeHost
	probeHost = func() hostinfo.Host {
		return hostinfo.Probe(hostinfo.Options{SysfsRoot: n.SysfsRoot(), ProcRoot: n.ProcRoot(), EtcRoot: n.EtcRoot()})
	}
	t.Cleanup(func() { probeHost = saved })
	savedEnv := nodeTelemetryEnv
	nodeTelemetryEnv = func() nodetelemetry.Env {
		return nodetelemetry.Env{SysfsRoot: n.SysfsRoot(), ProcRoot: n.ProcRoot()}
	}
	t.Cleanup(func() { nodeTelemetryEnv = savedEnv })
	// The simulated machine's AMD devices are its fake runtime's, not this
	// host's /dev: the preflight would refuse every AMD part on a CI runner.
	savedPreflight := amdPreflight
	amdPreflight = func() error { return nil }
	t.Cleanup(func() { amdPreflight = savedPreflight })

	results := t.TempDir()
	args := []string{"-f", writeSuite(t, simSuite(n.Part)), "--node", "sim-" + n.Part.Name,
		"--runtime", "docker", "--results-dir", results, "--node-telemetry-interval", "5ms"}
	// The simulated images are tag references by construction; accept each
	// exactly, as an operator would on a host with its own tags (#869).
	for ref := range images {
		args = append(args, "--allow-image", ref)
	}
	err := runRun(args)
	var ee *exitErr
	switch {
	case err == nil:
	case errors.As(err, &ee):
		code = ee.code
		if ee.code == exitError {
			t.Fatalf("burnin run: machinery error: %v", err)
		}
	default:
		t.Fatalf("burnin run: %v", err)
	}
	b, rerr := os.ReadFile(filepath.Join(results, "envelopes", "001-RunPhaseChanged.json"))
	if rerr != nil {
		t.Fatalf("no envelope: %v", rerr)
	}
	if err := json.Unmarshal(b, &env); err != nil {
		t.Fatal(err)
	}
	a, _ := os.ReadFile(simdevice.ArgvLog(docker))
	checkNodeTelemetry(t, results, n)
	return code, env, string(a)
}

// #949: every test's window of the node series is filed as
// raw/<test>/node-telemetry.jsonl: a versioned header, the samples, and a
// summary whose unreadable fields carry their reasons. The simulated node has
// accelerators on its PCI bus and no hwmon, so the GPU fields are unreadable
// for a stated reason, never zero.
func checkNodeTelemetry(t *testing.T, results string, n *simdevice.Node) {
	t.Helper()
	for _, k := range simKinds(n.Part) {
		b, err := os.ReadFile(filepath.Join(results, "raw", string(k.Kind), "node-telemetry.jsonl"))
		if err != nil {
			t.Errorf("%s: no node-telemetry.jsonl: %v", k.Kind, err)
			continue
		}
		lines := strings.Split(strings.TrimSpace(string(b)), "\n")
		var head struct {
			Schema  string `json:"schema"`
			Version int    `json:"version"`
			Test    string `json:"test"`
		}
		if err := json.Unmarshal([]byte(lines[0]), &head); err != nil || head.Schema != nodetelemetry.SchemaName ||
			head.Version != nodetelemetry.SchemaVersion || head.Test != string(k.Kind) {
			t.Errorf("%s: header %s (%v)", k.Kind, lines[0], err)
		}
		var tail struct {
			Summary struct {
				Metrics map[string]string `json:"metrics"`
				Reasons map[string]string `json:"reasons"`
			} `json:"summary"`
		}
		if err := json.Unmarshal([]byte(lines[len(lines)-1]), &tail); err != nil {
			t.Errorf("%s: summary %s (%v)", k.Kind, lines[len(lines)-1], err)
			continue
		}
		if got := tail.Summary.Metrics["nodeGpuJunctionTempC"]; got != nodetelemetry.NotAvailable {
			t.Errorf("%s: nodeGpuJunctionTempC = %q on a node with no hwmon, want n/a", k.Kind, got)
		}
		if tail.Summary.Reasons["nodeGpuJunctionTempC"] == "" {
			t.Errorf("%s: an n/a node metric without a reason", k.Kind)
		}
	}
}

// #771: `burnin run` from plan to verdict on every supported part, for every
// device-runner kind its vendor has an image for. The plan resolves the
// vendor's image from the simulated PCI tree, each runner's output is the
// part's board, the thresholds and the fold's deviceCount judge it, and the
// envelope names the hardware it judged.
func TestBurninRunOnEverySimulatedPart(t *testing.T) {
	for _, p := range simdevice.Parts {
		t.Run(p.Name, func(t *testing.T) {
			// AMD access is /dev/kfd and this host's own render nodes (#866);
			// the simulated machine's render nodes are not this host's, so only
			// the kfd node is certain to be named.
			gpuFlag := "--device /dev/kfd"
			if p.VendorID == simdevice.VendorNVIDIA {
				gpuFlag = "--gpus all"
			}
			for _, fault := range []simdevice.Fault{"", simdevice.Throttle, simdevice.ECCUncorrected, simdevice.LostDevice} {
				name := string(fault)
				if name == "" {
					name = "healthy"
				}
				t.Run(name, func(t *testing.T) {
					var faults []simdevice.Fault
					if fault != "" {
						faults = append(faults, fault)
					}
					n, err := simdevice.Build(t.TempDir(), p, faults...)
					if err != nil {
						t.Fatal(err)
					}
					code, env, argv := simRun(t, n)

					fp := env.Fingerprint["sim-"+p.Name]
					wantAcc := fmt.Sprintf("accelerator=%s:0x%04x", p.Vendor(), p.DeviceID)
					if got := strings.Count(fp, wantAcc); got != p.GPUs {
						t.Errorf("fingerprint names %d x %s, want %d — the bus still lists a lost device: %q", got, wantAcc, p.GPUs, fp)
					}

					results := map[string]contract.TestResult{}
					for _, r := range env.Results {
						results[r.Name] = r
					}
					wantCode := 0
					for _, k := range simKinds(p) {
						r, ok := results[string(k.Kind)]
						if !ok {
							t.Errorf("%s: no result", k.Kind)
							continue
						}
						if !strings.Contains(argv, gpuFlag+" ") || !strings.Contains(argv, simImage(k, p, p.Vendor())) {
							t.Errorf("%s: the plan did not resolve the %s image with its device flags:\n%s", k.Kind, p.Vendor(), argv)
						}
						want := expectedPhase(p, k, fault)
						if want == string(api.RunFailed) {
							wantCode = 1
						}
						if r.Phase != want {
							t.Errorf("%s: phase %s, want %s: %s %+v", k.Kind, r.Phase, want, r.Message, r.Violations)
						}
						switch fault {
						case simdevice.LostDevice:
							if want != string(api.RunFailed) {
								break
							}
							if !strings.HasPrefix(r.Message, localrun.ReasonExpectedHardwareAbsent+":") {
								t.Errorf("%s: a device that fell off the bus must be named as %s: %q",
									k.Kind, localrun.ReasonExpectedHardwareAbsent, r.Message)
							}
						case "":
							if _, gated := k.RunnerFor(p).GatePhase(p); gated || (k.PeersOnly && p.GPUs < 2) {
								break
							}
							if got := r.Metrics["deviceCount"]; got != fmt.Sprint(p.GPUs) {
								t.Errorf("%s: deviceCount = %q, want %d", k.Kind, got, p.GPUs)
							}
						}
					}
					if code != wantCode {
						t.Errorf("exit %d, want %d", code, wantCode)
					}
				})
			}
		})
	}
}

// expectedPhase is what a kind's result must be on part p with fault f.
func expectedPhase(p simdevice.Part, k simdevice.DeviceKind, f simdevice.Fault) string {
	r := k.RunnerFor(p)
	if phase, gated := r.GatePhase(p); gated && (f != simdevice.LostDevice || p.GPUs > 1) {
		// The image's own arch gate settles it on a device it reached, before
		// any fault could show: compute-smoke's FP4 image on an H100 is a
		// Skip, not a hardware verdict either way. With no device left to
		// reach, the bus check below decides instead.
		return phase
	}
	if k.PeersOnly && p.GPUs < 2 && f != simdevice.LostDevice {
		// p2p_soak.h skips a lone device: there is no peer link to soak.
		return string(api.RunSkipped)
	}
	switch f {
	case simdevice.LostDevice:
		// A board one device short (or with none left) while the bus still
		// lists the device is a Fail — never "nothing judged" (#771).
		return string(api.RunFailed)
	case simdevice.Throttle:
		if r.FailsOnThrottle {
			return string(api.RunFailed)
		}
	case simdevice.ECCUncorrected:
		if p.ECC && slices.Contains(r.Fold, "ecc_errors") {
			return string(api.RunFailed) // the eccErrors gate, or the runner's own
		}
	}
	return string(api.RunPassed)
}
