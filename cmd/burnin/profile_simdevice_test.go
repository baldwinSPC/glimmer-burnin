//go:build unix

package main

import (
	"slices"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/yaml"

	burninv1alpha1 "github.com/baldwinSPC/glimmer-burnin/api/v1alpha1"
	"github.com/baldwinSPC/glimmer-burnin/internal/simdevice"
	"github.com/baldwinSPC/glimmer-burnin/pkg/contract"
	"github.com/baldwinSPC/glimmer-burnin/pkg/runner"
	"github.com/baldwinSPC/glimmer-burnin/pkg/verdict"
)

// noPlatform are the simulated parts `burnin profile` has no platform for,
// each with why. A part outside this list with no platform fails below, so a
// new part is a conscious choice here.
var noPlatform = map[string]string{
	"rtx-pro-6000-ws":   "the rtx-pro-6000 platform is the Server Edition (0x2bb5)",
	"rtx-pro-6000-maxq": "the rtx-pro-6000 platform is the Server Edition (0x2bb5)",
	"h100-pcie":         "#770 lists the HGX H100 (SXM) only",
	"b200-2909":         "the hgx-b200 platform names the first B200 device ID (0x2901)",
	"gb300-31c3":        "the gb300-nvl72 platform names the first GB300 device ID (0x31c2)",
	"gb10":              "#770 lists no DGX Spark platform",
	"mi350x":            "#770 lists the MI355X (mi355x-8) only",
	"strix-halo":        "not in pkg/hwcatalog, which every platform is generated from",
}

// #771: `burnin profile generate` selects the platform's resource, device
// count and thresholds from the catalog; here that selection is held to the
// simulated node of every part that has a platform. The generated acceptance
// profile's gates, applied to what each device runner prints on that node,
// pass the healthy board and fail closed on a board one device short (its
// deviceCount gate), and fail closed on a board with one device behind its
// peers (its peer-spread gate, or the runner's own clock floor). Every peer
// spread the runner prints is simulated, so the only gate left unanswered is
// one on a spread the real runner never prints either, and that holds the
// verdict back rather than passing it on absence.
func TestGeneratedProfilesSelectEachSimulatedPart(t *testing.T) {
	byID := map[[2]uint16]string{}
	for _, pl := range platforms {
		byID[[2]uint16{pl.vendor, pl.device}] = pl.name
	}
	for _, p := range simdevice.Parts {
		name, ok := byID[[2]uint16{p.VendorID, p.DeviceID}]
		if why := noPlatform[p.Name]; ok == (why != "") {
			t.Errorf("%s: platform %q, noPlatform %q; want exactly one", p.Name, name, why)
			continue
		}
		if !ok {
			continue
		}
		t.Run(p.Name, func(t *testing.T) {
			out, err := generateProfiles(name, "acceptance", p.GPUs)
			if err != nil {
				t.Fatal(err)
			}
			var prof burninv1alpha1.BurnInProfile
			if err := yaml.UnmarshalStrict([]byte(out), &prof); err != nil {
				t.Fatal(err)
			}
			// The catalog's own count, where it states one, must be the
			// simulated node's: the --gpus above only fills a gap.
			if r, err := resolvePlatform(name, "acceptance", 0); err == nil && strings.HasPrefix(r.countSrc, "hwcatalog") && r.count != p.GPUs {
				t.Errorf("%s: the catalog's device count is %d, the simulated node has %d", name, r.count, p.GPUs)
			}
			judged := 0
			for _, pt := range prof.Spec.Tests {
				spec := pt.Inline
				if q, ok := spec.Resources.Limits[corev1.ResourceName(p.Resource())]; spec.Kind != "host-health" && spec.Kind != "memory-stress" &&
					(!ok || q.Value() != int64(p.GPUs)) {
					t.Errorf("%s: asks for %v, want %d %s", spec.Kind, spec.Resources.Limits, p.GPUs, p.Resource())
				}
				k, ok := simdevice.DeviceKindFor(spec.Kind)
				if !ok || k.RunnerFor(p) == nil {
					continue
				}
				judged++
				cases := []struct {
					faults []simdevice.Fault
					pass   bool
				}{{nil, true}, {[]simdevice.Fault{simdevice.LostDevice}, false}}
				if p.GPUs > 1 {
					cases = append(cases, struct {
						faults []simdevice.Fault
						pass   bool
					}{[]simdevice.Fault{simdevice.Straggler}, false})
				}
				for _, c := range cases {
					n, err := simdevice.Build(t.TempDir(), p, c.faults...)
					if err != nil {
						t.Fatal(err)
					}
					stdout, code, err := n.Stdout(string(spec.Kind))
					if err != nil {
						t.Fatal(err)
					}
					res := runner.Parse(string(spec.Kind), stdout, code)
					if res.Verdict != runner.VerdictPass {
						// A one-device node with its device gone is a Skip
						// before the gates; the bus check makes it a Fail. A
						// straggler under a runner's own clock floor is that
						// runner's Fail.
						straggler := slices.Contains(c.faults, simdevice.Straggler)
						if c.pass || (res.Verdict != runner.VerdictSkip && !(straggler && res.Verdict == runner.VerdictFail)) {
							t.Errorf("%s %v: runner verdict %s:\n%s", spec.Kind, c.faults, res.Verdict, stdout)
						}
						continue
					}
					// The gates the simulated output speaks to decide; a gate
					// on a figure it does not print must hold the profile
					// back, never pass it on absence. A peer spread is printed
					// wherever the real runner prints one.
					var spoken, unspoken []contract.Threshold
					for _, th := range spec.Thresholds {
						if _, ok := res.Metrics[th.Metric]; ok || res.Unmeasurable[th.Metric] {
							spoken = append(spoken, th)
						} else {
							unspoken = append(unspoken, th)
							if strings.HasSuffix(th.Metric, "SpreadPct") && !unreportedSpread(string(spec.Kind), k.RunnerFor(p), th.Metric) {
								t.Errorf("%s %v: no simulated %s, which the runner prints", spec.Kind, c.faults, th.Metric)
							}
						}
					}
					if !slices.ContainsFunc(spoken, func(th contract.Threshold) bool { return th.Metric == "deviceCount" }) {
						t.Errorf("%s: no deviceCount gate the runner's output answers", spec.Kind)
					}
					// A straggler is a finding only for a kind that gates a
					// peer spread; one without such a gate has no peers to
					// compare, and its own figures are a healthy board's.
					want := c.pass
					if slices.Contains(c.faults, simdevice.Straggler) &&
						!slices.ContainsFunc(spoken, func(th contract.Threshold) bool { return strings.HasSuffix(th.Metric, "SpreadPct") }) {
						want = true
					}
					if o := verdict.Evaluate(res.Metrics, res.Unmeasurable, spoken); o.Passed != want {
						t.Errorf("%s %v: gates passed=%v, want %v: %s", spec.Kind, c.faults, o.Passed, want, o.Message)
					}
					if len(unspoken) > 0 {
						if o := verdict.Evaluate(res.Metrics, res.Unmeasurable, spec.Thresholds); o.Passed {
							t.Errorf("%s %v: passed with %d gate(s) on figures nobody reported", spec.Kind, c.faults, len(unspoken))
						}
					}
				}
			}
			if judged == 0 {
				t.Errorf("%s: no device-runner kind in the acceptance profile was judged", name)
			}
		})
	}
}

// unreportedSpread is whether runner r declares metric a spread its source
// names but never prints, or does not print metric at all.
func unreportedSpread(kind string, r *simdevice.Runner, metric string) bool {
	for _, s := range r.Spreads {
		if s.Key == metric || simdevice.CanonicalName(kind, s.Key) == metric {
			return s.Unreported != ""
		}
	}
	return true
}
