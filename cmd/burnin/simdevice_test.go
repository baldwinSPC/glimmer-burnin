//go:build unix

package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/baldwinSPC/glimmer-burnin/internal/simdevice"
	"github.com/baldwinSPC/glimmer-burnin/pkg/contract"
	"github.com/baldwinSPC/glimmer-burnin/pkg/hostinfo"
	"github.com/baldwinSPC/glimmer-burnin/pkg/runnerimages"
)

// The images a simulated suite names, one per vendor. Resolving the right one
// for the simulated host is plan resolution; which one ran is in the argv log.
const (
	simImageNVIDIA = "sim.invalid/thermal-soak:nvidia"
	simImageAMD    = "sim.invalid/thermal-soak:amd"
)

// simSuite is one profile, the same for every part except the board it asks
// for: the vendor's accelerator resource and the count its deviceCount gate
// expects — which is what a fleet writes per SKU (docs/dev/multi-device.md).
func simSuite(p simdevice.Part) string {
	return fmt.Sprintf(`
apiVersion: burnin.glimmer.ai/v1alpha1
kind: BurnInTest
metadata:
  name: soak
spec:
  kind: thermal-soak
  durationSeconds: 60
  runner:
    imagesByVendor:
      - vendor: nvidia
        image: %s
      - vendor: amd
        image: %s
  resources:
    limits:
      %s.com/gpu: "%d"
  thresholds:
    - metric: deviceCount
      comparison: Equal
      value: "%d"
    - metric: miscompares
      comparison: Equal
      value: "0"
    - metric: nonfiniteCount
      comparison: Equal
      value: "0"
    - metric: sustainedClockPct
      comparison: GreaterThanOrEqual
      value: "60"
    - metric: throttleEvents
      comparison: Equal
      value: "0"
      applicability: RequiredIfMeasurable
    - metric: eccErrors
      comparison: Equal
      value: "0"
      applicability: RequiredIfMeasurable
---
apiVersion: burnin.glimmer.ai/v1alpha1
kind: BurnInProfile
metadata:
  name: acceptance
spec:
  tests:
    - testRef: soak
`, simImageNVIDIA, simImageAMD, p.Vendor(), p.GPUs, p.GPUs)
}

// simRun is `burnin run` on a simulated node: the host probe reads the node's
// sysfs, and docker is the node's runtime stand-in.
func simRun(t *testing.T, n *simdevice.Node) (code int, env contract.Envelope, argv string) {
	t.Helper()
	bin := t.TempDir()
	docker := filepath.Join(bin, "docker")
	// The kind's default image too: a host with no accelerator left to probe
	// has no vendor, and an unknown vendor resolves to the default.
	def, _ := runnerimages.Default(contract.KindThermalSoak)
	if err := n.WriteRuntime(docker, map[string]string{
		simImageNVIDIA: "thermal-soak", simImageAMD: "thermal-soak", def: "thermal-soak",
	}); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	saved := probeHost
	probeHost = func() hostinfo.Host {
		return hostinfo.Probe(hostinfo.Options{SysfsRoot: n.SysfsRoot(), ProcRoot: n.ProcRoot(), EtcRoot: n.EtcRoot()})
	}
	t.Cleanup(func() { probeHost = saved })

	results := t.TempDir()
	err := runRun([]string{"-f", writeSuite(t, simSuite(n.Part)), "--node", "sim-" + n.Part.Name,
		"--runtime", "docker", "--results-dir", results})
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
	return code, env, string(a)
}

// #771: `burnin run` from plan to verdict on every supported part. The plan
// resolves the vendor's image from the simulated PCI tree, the runner's output
// is the part's board size, the thresholds and the fold's deviceCount judge
// it, and the envelope names the hardware it judged.
func TestBurninRunOnEverySimulatedPart(t *testing.T) {
	for _, p := range simdevice.Parts {
		t.Run(p.Name, func(t *testing.T) {
			nvidia := p.VendorID == simdevice.VendorNVIDIA
			wantImage, wantGPUFlag := simImageAMD, "--device /dev/kfd --device /dev/dri"
			if nvidia {
				wantImage, wantGPUFlag = simImageNVIDIA, "--gpus all"
			}

			cases := []struct {
				fault simdevice.Fault
				// want is the run's exit code: 0 pass, 1 fail, 2 nothing judged.
				want int
				why  string
			}{
				{"", 0, "a healthy board passes every gate"},
				{simdevice.Throttle, 1, "the soak fails itself on a throttled board"},
				{simdevice.ECCUncorrected, map[bool]int{true: 1, false: 0}[nvidia && p.ECC],
					"an uncorrected ECC count fails eccErrors where the soak can read one, and is n/a where it cannot"},
				{simdevice.LostDevice, map[bool]int{true: 1, false: 2}[p.GPUs > 1],
					"a board one device short fails deviceCount; a one-device node with its only device gone has nothing to soak"},
			}
			for _, c := range cases {
				name := string(c.fault)
				if name == "" {
					name = "healthy"
				}
				t.Run(name, func(t *testing.T) {
					var faults []simdevice.Fault
					if c.fault != "" {
						faults = append(faults, c.fault)
					}
					n, err := simdevice.Build(t.TempDir(), p, faults...)
					if err != nil {
						t.Fatal(err)
					}
					code, env, argv := simRun(t, n)
					if code != c.want {
						t.Errorf("exit %d, want %d — %s; results: %+v", code, c.want, c.why, env.Results)
					}
					if n.Visible() == 0 {
						// Nothing left on the bus to name a vendor, so the plan has
						// none and resolves the kind's default image; the device
						// flags still follow the resource the test asked for.
						def, _ := runnerimages.Default(contract.KindThermalSoak)
						if !strings.Contains(argv, def) || !strings.Contains(argv, wantGPUFlag+" ") {
							t.Errorf("with no accelerator visible the plan should run the default image with %s:\n%s", wantGPUFlag, argv)
						}
					} else if !strings.Contains(argv, wantGPUFlag+" ") || !strings.Contains(argv, wantImage) {
						t.Errorf("the plan did not resolve the %s image with its device flags:\n%s", p.Vendor(), argv)
					}

					fp := env.Fingerprint["sim-"+p.Name]
					wantAcc := fmt.Sprintf("accelerator=%s:0x%04x", p.Vendor(), p.DeviceID)
					if got := strings.Count(fp, wantAcc); got != n.Visible() {
						t.Errorf("fingerprint names %d x %s, want %d: %q", got, wantAcc, n.Visible(), fp)
					}

					if len(env.Results) != 1 {
						t.Fatalf("results = %+v, want one", env.Results)
					}
					r := env.Results[0]
					if c.want == 2 {
						return // skipped: no metrics to look at
					}
					if got := r.Metrics["deviceCount"]; got != fmt.Sprint(n.Visible()) {
						t.Errorf("deviceCount = %q, want %d", got, n.Visible())
					}
					if c.fault == simdevice.LostDevice && !violated(r, "deviceCount") {
						t.Errorf("a lost device did not violate deviceCount: %+v", r.Violations)
					}
					if c.fault == simdevice.ECCUncorrected && c.want == 1 && !violated(r, "eccErrors") {
						t.Errorf("an ECC error did not violate eccErrors: %+v", r.Violations)
					}
					if c.fault == "" && len(r.Violations) != 0 {
						t.Errorf("a healthy board violated %+v", r.Violations)
					}
				})
			}
		})
	}
}

func violated(r contract.TestResult, metric string) bool {
	for _, v := range r.Violations {
		if v.Metric == metric {
			return true
		}
	}
	return false
}
