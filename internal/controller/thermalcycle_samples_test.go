package controller

import (
	"fmt"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/yaml"

	burninv1alpha1 "github.com/baldwinSPC/glimmer-burnin/api/v1alpha1"
	burninplan "github.com/baldwinSPC/glimmer-burnin/pkg/plan"
)

// The thermal cycling samples (#943, #1222) are the starting point for the
// hardware runs that check the loop together with the cross-segment reference
// gates (#763). These tests load the shipped files and hold them to what their
// comments promise: four cycles, the reference gates sized to the segment
// count, a run of the non-destructive sample that a healthy node passes
// through the operator, and a power-cycling variant that is refused unless the
// operator was started with --allow-node-cycling=power-cycle.

type sampleSuite struct {
	tests    map[string]*burninv1alpha1.BurnInTest
	profiles []*burninv1alpha1.BurnInProfile
	runs     []*burninv1alpha1.BurnInRun
}

func loadSampleSuite(t *testing.T, file string) sampleSuite {
	t.Helper()
	raw, err := os.ReadFile("../../config/samples/" + file)
	if err != nil {
		t.Fatal(err)
	}
	s := sampleSuite{tests: map[string]*burninv1alpha1.BurnInTest{}}
	for _, doc := range strings.Split(string(raw), "\n---") {
		var meta struct {
			Kind string `json:"kind"`
		}
		if err := yaml.Unmarshal([]byte(doc), &meta); err != nil {
			t.Fatalf("%s: %v", file, err)
		}
		var obj client.Object
		switch meta.Kind {
		case "":
			continue
		case "BurnInTest":
			obj = &burninv1alpha1.BurnInTest{}
		case "BurnInProfile":
			p := &burninv1alpha1.BurnInProfile{}
			obj = p
			s.profiles = append(s.profiles, p)
		case "BurnInRun":
			r := &burninv1alpha1.BurnInRun{}
			obj = r
			s.runs = append(s.runs, r)
		default:
			t.Fatalf("%s: unexpected document kind %s", file, meta.Kind)
		}
		if err := yaml.UnmarshalStrict([]byte(doc), obj); err != nil {
			t.Fatalf("%s: %v", file, err)
		}
		obj.SetNamespace("burnin")
		if bt, ok := obj.(*burninv1alpha1.BurnInTest); ok {
			s.tests[bt.Name] = bt
		}
	}
	if len(s.profiles) != 1 || len(s.runs) != 1 {
		t.Fatalf("%s: %d profile(s) and %d run(s), want one of each", file, len(s.profiles), len(s.runs))
	}
	return s
}

// objects is the suite as harness input, the run last.
func (s sampleSuite) objects() []client.Object {
	var out []client.Object
	for _, bt := range s.tests {
		out = append(out, bt)
	}
	return append(out, s.profiles[0], s.runs[0])
}

// planTests is the profile's tests in order, as the plan sees them.
func (s sampleSuite) planTests(t *testing.T) []burninplan.Test {
	t.Helper()
	var out []burninplan.Test
	for _, ref := range s.profiles[0].Spec.Tests {
		bt, ok := s.tests[ref.TestRef]
		if !ok {
			t.Fatalf("profile names %q, which the sample does not declare", ref.TestRef)
		}
		out = append(out, burninplan.Test{Name: bt.Name, Required: true, Spec: bt.Spec})
	}
	return out
}

func gateValue(t *testing.T, bt *burninv1alpha1.BurnInTest, metric string, cmp burninv1alpha1.Comparison) string {
	t.Helper()
	for _, th := range bt.Spec.Thresholds {
		if th.Metric == metric && th.Comparison == cmp {
			return th.Value
		}
	}
	t.Fatalf("%s does not gate %s %s", bt.Name, metric, cmp)
	return ""
}

// gateImages are the published images whose source prints every metric the
// thermal-cycle samples gate, and whose host-health has the watch mode the
// fault-watch sample needs. The default images are older and have none of them.
// Name a new image here only after reading all of it in the source it was built
// from.
var gateImages = map[burninv1alpha1.TestKind]string{
	"host-health":  "ghcr.io/baldwinspc/glimmer-burnin-host-health:v0.12.0-unverified@sha256:7bd94843984068d2214c3a668a65461df2e0574822215400e59e87f3a12f2fdf",
	"thermal-soak": "ghcr.io/baldwinspc/glimmer-burnin-thermal-soak:v0.12.0-unverified@sha256:b7390b31ce36e8cdf1616054624f010020dbc8af05c3ae32ea1073bc2db06a7f",
}

// The gates whose value must follow the cycle count, and the ones that must be
// there at all, for both samples.
func checkThermalCycleSample(t *testing.T, s sampleSuite, soakName string) int32 {
	t.Helper()
	soak := s.tests[soakName]
	if soak == nil || soak.Spec.Soak == nil || soak.Spec.Soak.ThermalCycle == nil {
		t.Fatalf("%s is not a thermal cycling soak", soakName)
	}
	if err := burninplan.RefuseMisplacedThermalCycle(s.planTests(t)); err != nil {
		t.Fatalf("the sample is refused at plan time: %v", err)
	}
	cycles := burninplan.ThermalCycles(soak.Spec)
	if cycles != 4 {
		t.Fatalf("%d cycles, want the 4 the sample's comments describe", cycles)
	}
	n := strconv.Itoa(int(cycles))
	for metric, want := range map[string]string{
		"thermalCyclesCompleted": n,
		"xidWindowsWatched":      n,
		// Each seed's first window has nothing to compare with.
		"referenceChecked": strconv.Itoa(int(cycles) - seedVariants),
	} {
		if got := gateValue(t, soak, metric, burninv1alpha1.GTE); got != want {
			t.Errorf("%s >= %s, want %s for %d cycles", metric, got, want, cycles)
		}
	}
	for _, metric := range []string{"referenceDrift", "thermalEccGrowth", "miscompares", "xidEvents", "eccUncorrected"} {
		if got := gateValue(t, soak, metric, burninv1alpha1.EQ); got != "0" {
			t.Errorf("%s Equal %s, want 0", metric, got)
		}
	}
	// The default host-health and thermal-soak images print neither
	// kernelFatalErrors nor referenceDrift, so on them a healthy node Fails
	// this sample and stays cordoned.
	for _, name := range []string{soakName, soak.Spec.Soak.ThermalCycle.HealthTest} {
		bt := s.tests[name]
		if bt == nil || bt.Spec.Runner == nil {
			t.Errorf("%s names no image: the default image does not print the metrics it gates", name)
			continue
		}
		if want := gateImages[bt.Spec.Kind]; want == "" || bt.Spec.Runner.Image != want {
			t.Errorf("%s (%s) names image %q, want %q, which prints the metrics it gates", name, bt.Spec.Kind, bt.Spec.Runner.Image, want)
		}
		if q := bt.Spec.Resources.Limits[corev1.ResourceName("nvidia.com/gpu")]; q.Value() < 1 {
			t.Errorf("%s requests no GPU: a pod that requests none may be shown none (#1233)", name)
		}
	}
	return cycles
}

func TestThermalCycleSample_PassesAHealthyNodeThroughTheOperator(t *testing.T) {
	s := loadSampleSuite(t, "thermal-cycle.yaml")
	const soakName, healthName = "thermal-cycle-soak", "thermal-cycle-health"
	cycles := checkThermalCycleSample(t, s, soakName)
	tc := s.tests[soakName].Spec.Soak.ThermalCycle
	if tc.HealthTest != healthName || tc.PowerCycleTest != "" {
		t.Fatalf("thermalCycle = %+v: the non-destructive sample must not power cycle", tc)
	}
	runName, node := s.runs[0].Name, s.runs[0].Spec.Target.NodeNames[0]
	h := newHarness(t, append([]client.Object{cycleNode(node)}, s.objects()...)...)
	uid := string(h.run(runName).UID)

	// A healthy node, answering as the runners do.
	healthy := healthOut("4", "0", "35") + "xid_events=0\nkernel_fatal_errors=0\n"
	digest := map[string]string{}
	loads := 0
	result := func() *burninv1alpha1.TestResult { return resultFor(h.run(runName), soakName, node) }
	for i := 0; i < 200; i++ {
		if h.run(runName).Status.Phase.IsTerminal() {
			break
		}
		h.reconcile(runName)
		if res := result(); res != nil && res.ThermalCycle != nil && res.ThermalCycle.Stage == burninv1alpha1.ThermalStageIdle {
			h.nowVal = h.nowVal.Add(time.Duration(tc.IdleSeconds+1) * time.Second)
			continue
		}
		for _, pod := range h.allPods(runName) {
			if pod.Status.Phase == corev1.PodSucceeded || pod.Status.Phase == corev1.PodFailed {
				continue
			}
			out := healthy
			if pod.Labels[labelTest()] == soakName && pod.Labels[labelCycleStep()] == "" {
				loads++
				seed := envOf(pod, segmentSeedEnv)
				if want := strconv.FormatUint(uint64(segmentSeed(uid, int32(loads-1))), 10); seed != want {
					t.Fatalf("load window %d: seed %q, want %q", loads, seed, want)
				}
				if digest[seed] == "" {
					digest[seed] = strconv.Itoa(1000 + len(digest))
				}
				out = thermalSegmentStdout("900", "78.0", "83.2", "0") +
					"miscompares=0\nxid_windows_watched=1\necc_uncorrected=0\n" +
					"reference_seed=" + seed + "\nreference_digest=" + digest[seed] + "\n"
				if carried := envOf(pod, referenceDigestEnv); carried != "" {
					out += "reference_checked=1\nreference_drift=0\n"
				}
			}
			h.startPod(pod)
			h.reconcile(runName)
			h.finishPod(pod, 0, out, "Completed")
		}
	}

	res := result()
	if res == nil || res.Phase != burninv1alpha1.RunPassed {
		t.Fatalf("the shipped thermal-cycle sample did not pass a healthy node: %+v", res)
	}
	if loads != int(cycles) {
		t.Errorf("%d load windows ran, want %d", loads, cycles)
	}
	for k, want := range map[string]string{
		"thermalCyclesCompleted": strconv.Itoa(int(cycles)),
		"referenceChecked":       strconv.Itoa(int(cycles) - seedVariants),
		"referenceDrift":         "0",
		"thermalSwingMinC":       "43.0",
	} {
		if got := res.Metrics[k]; got != want {
			t.Errorf("%s = %q, want %q", k, got, want)
		}
	}
	if h.run(runName).Status.Phase != burninv1alpha1.RunPassed {
		t.Errorf("run phase %s", h.run(runName).Status.Phase)
	}
}

func TestThermalCyclePowerSample_IsRefusedUnlessPowerCyclingIsAllowed(t *testing.T) {
	s := loadSampleSuite(t, "thermal-cycle-power.yaml")
	const soakName = "thermal-cycle-power-soak"
	checkThermalCycleSample(t, s, soakName)
	pc := s.tests[s.tests[soakName].Spec.Soak.ThermalCycle.PowerCycleTest]
	if pc == nil || pc.Spec.Kind != burninv1alpha1.KindNodeCycle || pc.Spec.Cycle == nil ||
		pc.Spec.Cycle.Method != burninv1alpha1.CycleMethodPowerCycle {
		t.Fatalf("powerCycleTest does not name a PowerCycle node-cycle test in the sample: %+v", pc)
	}
	runName, node := s.runs[0].Name, s.runs[0].Spec.Target.NodeNames[0]
	// The credential Secret the sample's comments tell the operator to create.
	objs := append([]client.Object{cycleNode(node), bmcSecret(pc.Spec.Redfish.CredentialsSecret, true, bmcData)}, s.objects()...)

	t.Run("refused without --allow-node-cycling", func(t *testing.T) {
		h := newHarness(t, objs...)
		h.reconcileUntilSettled(runName)
		run := h.run(runName)
		if run.Status.Phase != burninv1alpha1.RunError || !strings.Contains(fmt.Sprint(run.Status), "--allow-node-cycling=power-cycle") {
			t.Fatalf("phase %s, want Error naming --allow-node-cycling=power-cycle: %+v", run.Status.Phase, run.Status)
		}
		if n := len(h.allPods(runName)); n != 0 {
			t.Errorf("%d pod(s) created for a refused run", n)
		}
	})
	t.Run("admitted with it", func(t *testing.T) {
		h := newHarness(t, objs...)
		allowCycling(h, burninv1alpha1.CycleMethodPowerCycle)
		h.reconcile(runName)
		h.reconcile(runName)
		run := h.run(runName)
		if run.Status.Phase.IsTerminal() {
			t.Fatalf("phase %s: the sample is refused even with power cycling allowed: %+v", run.Status.Phase, run.Status)
		}
		if len(h.allPods(runName)) == 0 {
			t.Fatalf("no pod started: %+v", run.Status)
		}
	})
}
