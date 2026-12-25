package controller

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	burninv1alpha1 "github.com/baldwinSPC/glimmer-burnin/api/v1alpha1"
	"github.com/baldwinSPC/glimmer-burnin/pkg/contract"
	"github.com/baldwinSPC/glimmer-burnin/pkg/runner"
	"github.com/baldwinSPC/glimmer-burnin/pkg/runnerimages"
)

// watchTestName is the BurnInTest every watchProfile's spec.faultWatch names.
const watchTestName = "watch"

// watchImage is a host-health image built with the watch mode. The default one
// has none, and a required watch on it is refused.
const watchImage = "ghcr.io/baldwinspc/glimmer-burnin-host-health:v0.11.2-unverified@sha256:a779d1cf4808a3a248cb9bb77eab2fe56dc1f3b674c124d984378fe24ff8fc27"

// watchTest is the host-health watcher a watchProfile refers to, gated on
// xidEvents. spec.faultWatch takes only a testRef, so every harness running a
// watchProfile must also hold this object.
func watchTest() *burninv1alpha1.BurnInTest {
	bt := healthTest(watchTestName, burninv1alpha1.Threshold{Metric: "xidEvents", Comparison: burninv1alpha1.EQ, Value: "0"})
	bt.Spec.Runner = &burninv1alpha1.RunnerSpec{Image: watchImage}
	return bt
}

// watchProfile is a profile whose run is watched by watchTest.
func watchProfile(name string, tests ...burninv1alpha1.ProfileTest) *burninv1alpha1.BurnInProfile {
	p := profile(name, nil, false, tests...)
	p.Spec.FaultWatch = &burninv1alpha1.FaultWatchSpec{TestRef: watchTestName}
	return p
}

// watchLog is what a run-scoped host-health watcher prints: one block, then a
// heartbeat at `through`.
func watchLog(through time.Time, xids int, events ...runner.FaultEvent) string {
	exit, verdict := 0, "HOST_HEALTH_OK"
	if xids > 0 {
		exit, verdict = 1, fmt.Sprintf("HOST_HEALTH_FAULT: xid_count=%d", xids)
	}
	var b strings.Builder
	b.WriteString(runner.FaultWatchBlockMarker + "\n")
	fmt.Fprintf(&b, "fault_watch_started_unix=%d\n", through.Add(-time.Hour).Unix())
	fmt.Fprintf(&b, "xid_count=%d\nxid_source=kmsg\nnic_link_down=0\nfault_watch_exit=%d\n", xids, exit)
	b.WriteString("-----BEGIN BURNIN ARTIFACT " + runner.FaultWatchEventsArtifact + " application/x-ndjson-----\n")
	for _, e := range events {
		j, _ := json.Marshal(e)
		b.Write(j)
		b.WriteByte('\n')
	}
	b.WriteString("-----END BURNIN ARTIFACT-----\n" + verdict + "\n")
	fmt.Fprintf(&b, "fault_watch_through_unix=%d\n", through.Unix())
	return b.String()
}

func (h *harness) watchers(runName string) map[string]*corev1.Pod {
	h.t.Helper()
	var list corev1.PodList
	if err := h.c.List(context.Background(), &list, client.InNamespace("burnin"),
		client.MatchingLabels{labelFaultWatch(): runName}); err != nil {
		h.t.Fatalf("list watchers: %v", err)
	}
	out := map[string]*corev1.Pod{}
	for i := range list.Items {
		out[list.Items[i].Labels[labelNode()]] = &list.Items[i]
	}
	return out
}

// podOf is the run's pod for one test (every test here runs once per node).
func (h *harness) podOf(runName, test string) *corev1.Pod {
	h.t.Helper()
	for _, p := range h.allPods(runName) {
		if p.Labels[labelTest()] == test {
			return p
		}
	}
	return nil
}

func faultWatchResult(run *burninv1alpha1.BurnInRun, node string) *burninv1alpha1.TestResult {
	return resultFor(run, faultWatchResultName, node)
}

// The issue in one test: an Xid during the SECOND test of a profile, which a
// host-health that runs first can never see, fails the run through the watch
// and is attributed to the test that was running when it happened.
func TestFaultWatch_AFaultDuringALaterTestFailsTheRunAndIsAttributed(t *testing.T) {
	h := newHarness(t,
		gb10Node("spark-a"),
		smokeTest("first"), smokeTest("second"), watchTest(),
		watchProfile("acceptance", testRef("first"), testRef("second")),
		newRun("run1", "acceptance", "spark-a"),
	)
	t0 := h.nowVal

	h.reconcile("run1") // Running
	h.reconcile("run1") // first test's pod, and the node's watcher
	w := h.watchers("run1")["spark-a"]
	if w == nil {
		t.Fatal("no watcher was started with the node's first test")
	}
	if _, has := w.Labels[labelRun()]; has {
		t.Error("a watcher must not carry labelRun: it is not load, and the interlock counts labelRun pods")
	}
	if w.Spec.ActiveDeadlineSeconds != nil {
		t.Error("a watcher's window is the run's; it must not have a deadline of its own")
	}
	if envOf(w, "BURNIN_FAULT_WATCH") != "1" || envOf(w, "BURNIN_FAULT_WATCH_SINCE") == "" {
		t.Errorf("watcher env missing the watch contract: %+v", w.Spec.Containers[0].Env)
	}
	if !tolerates(w, corev1.TaintNodeUnschedulable, corev1.TaintEffectNoSchedule) {
		t.Error("a watcher must tolerate the run's own cordon")
	}
	if len(h.livePods("run1")) != 1 {
		t.Fatalf("live runner pods = %d, want 1 — the watcher must not be counted as one", len(h.livePods("run1")))
	}
	h.startPod(w)

	first := h.podOf("run1", "first")
	h.startPod(first)
	h.reconcile("run1")
	h.nowVal = t0.Add(10 * time.Second)
	h.finishPod(first, 0, fp4Stdout, "Completed")
	h.reconcile("run1")

	h.nowVal = t0.Add(20 * time.Second)
	h.reconcile("run1")
	second := h.podOf("run1", "second")
	if second == nil {
		t.Fatal("second test's pod was not created")
	}
	h.startPod(second)
	h.reconcile("run1")

	xidAt := t0.Add(30 * time.Second)
	h.nowVal = t0.Add(40 * time.Second)
	h.finishPod(second, 0, fp4Stdout, "Completed")
	h.reconcile("run1") // harvested at t0+40
	h.logs[w.Name] = watchLog(t0.Add(45*time.Second), 1, runner.FaultEvent{
		Time: xidAt, Source: "kmsg", Seq: 77, Severity: "fatal",
		Classes: []string{"nvidia-xid", "nvidia-xid-fatal"}, Device: "0000:01:00", Code: 79,
		Detail: "NVRM: Xid (PCI:0000:01:00): 79, GPU has fallen off the bus.",
	})
	h.nowVal = t0.Add(50 * time.Second)
	h.reconcileUntilSettled("run1")

	run := h.run("run1")
	if run.Status.Phase != burninv1alpha1.RunFailed {
		t.Fatalf("phase = %q, want Failed — a required watch saw an Xid (results: %+v)", run.Status.Phase, run.Status.Results)
	}
	for _, name := range []string{"first", "second"} {
		if res := resultFor(run, name, "spark-a"); res == nil || res.Phase != burninv1alpha1.RunPassed {
			t.Errorf("test %s = %+v, want Passed: the watch fails the run, it does not rewrite a test's own verdict", name, res)
		}
	}
	fw := faultWatchResult(run, "spark-a")
	if fw == nil {
		t.Fatal("no fault-watch result")
	}
	// The watcher's own exit 1 decides it, exactly as host-health's does:
	// xidEvents is one of the counters it gates on itself.
	if fw.Phase != burninv1alpha1.RunFailed || fw.Metrics["xidEvents"] != "1" {
		t.Errorf("watch result = %s %v, want Failed with xidEvents=1", fw.Phase, fw.Metrics)
	}
	if !strings.Contains(fw.Message, "1 during second (attempt 1)") {
		t.Errorf("message %q must attribute the Xid to the test running when it happened", fw.Message)
	}
	if len(fw.Artifacts) != 1 || fw.Artifacts[0].Name != faultEventsArtifact || fw.Artifacts[0].Dropped != "" {
		t.Errorf("artifacts = %+v, want the attributed event list", fw.Artifacts)
	}
	if w := h.watchers("run1")["spark-a"]; w != nil && podLive(w) {
		t.Error("the watcher must be stopped once the verdict is durable")
	}
}

// Attribution reads the kubelet's attempt bounds, and a fault between tests is
// said to be between tests rather than pinned on a neighbour.
func TestFaultWatch_AttributionUsesTheAttemptWindows(t *testing.T) {
	t0 := time.Unix(1750000000, 0).UTC()
	at := func(s int) *metav1.Time { v := metav1.NewTime(t0.Add(time.Duration(s) * time.Second)); return &v }
	run := &burninv1alpha1.BurnInRun{}
	run.Status.Results = []burninv1alpha1.TestResult{
		{Name: "a", Nodes: []string{"n1"}, Attempts: []burninv1alpha1.TestAttempt{
			{Attempt: 1, StartedAt: at(0), FinishedAt: at(10), PodName: "pa1"},
			{Attempt: 2, StartedAt: at(20), FinishedAt: at(30), PodName: "pa2"},
		}},
		{Name: "b", Nodes: []string{"n2"}, Attempts: []burninv1alpha1.TestAttempt{
			{Attempt: 1, StartedAt: at(0), FinishedAt: at(100)},
		}},
		{Name: "c", Nodes: []string{"n1"}, Attempts: []burninv1alpha1.TestAttempt{
			{Attempt: 1, StartedAt: at(50)}, // still running
		}},
	}
	evs := []runner.FaultEvent{
		{Time: t0.Add(5 * time.Second)},
		{Time: t0.Add(15 * time.Second)},
		{Time: t0.Add(25 * time.Second)},
		{Time: t0.Add(31 * time.Second)}, // inside the one-second widening
		{Time: t0.Add(60 * time.Second)},
	}
	got := attributeFaults(run, "n1", evs, t0.Add(70*time.Second))
	want := []string{"a/1", "/0", "a/2", "a/2", "c/1"}
	for i, w := range want {
		if g := fmt.Sprintf("%s/%d", got[i].Test, got[i].Attempt); g != w {
			t.Errorf("event %d attributed to %s, want %s", i, g, w)
		}
	}
}

// spec.faultWatch takes only a testRef. One naming no BurnInTest refuses the
// run as a config Error before any pod starts, exactly as a profile test's
// dangling testRef does — never a run that quietly goes unwatched.
func TestFaultWatch_ADanglingTestRefRefusesTheRun(t *testing.T) {
	h := newHarness(t,
		gb10Node("spark-a"),
		smokeTest("only"), // and no watchTest()
		watchProfile("acceptance", testRef("only")),
		newRun("run1", "acceptance", "spark-a"),
	)
	h.reconcileUntilSettled("run1")
	run := h.run("run1")
	if run.Status.Phase != burninv1alpha1.RunError {
		t.Fatalf("phase = %q, want Error", run.Status.Phase)
	}
	var named bool
	for _, res := range run.Status.Results {
		if res.Name == burninv1alpha1.SyntheticResultResolve && strings.Contains(res.Message, "spec.faultWatch.testRef") {
			named = true
		}
	}
	if !named {
		t.Errorf("no %s result names spec.faultWatch.testRef: %+v", burninv1alpha1.SyntheticResultResolve, run.Status.Results)
	}
	if n := len(h.allPods("run1")); n != 0 {
		t.Errorf("%d pod(s) started for a run whose watch could not be resolved", n)
	}
}

// A required watch that could never cover the run refuses it before any pod
// starts (#1275): on the default image, which has no watch mode, and on a node
// whose vendor has no image. An optional watch never decides a run, so it does
// not refuse one either.
func TestFaultWatch_ARequiredWatchThatCannotWatchRefusesTheRun(t *testing.T) {
	def, _ := runnerimages.Default(burninv1alpha1.KindHostHealth)
	for name, tc := range map[string]struct {
		vendor   string
		runner   *burninv1alpha1.RunnerSpec
		required *bool
		refused  string
	}{
		"the default image":              {"nvidia", nil, nil, "the default image " + def + " was built before the watch mode"},
		"the default, vendor unknown":    {"", nil, nil, "the default image " + def},
		"the default image, by name":     {"nvidia", &burninv1alpha1.RunnerSpec{Image: def}, nil, "set spec.runner.image on the watch's BurnInTest"},
		"no image for the node's vendor": {"amd", nil, nil, "no image for vendor"},
		"an image for another vendor only": {"nvidia", &burninv1alpha1.RunnerSpec{
			ImagesByVendor: []burninv1alpha1.VendorImage{{Vendor: "amd", Image: watchImage}}}, nil, "the default image " + def},
		"an image for a vendor not known yet": {"", &burninv1alpha1.RunnerSpec{
			ImagesByVendor: []burninv1alpha1.VendorImage{{Vendor: "nvidia", Image: watchImage}}}, nil, ""},
		// An explicit image wins over imagesByVendor, so there is nothing to
		// wait for: the image is the node's whatever its vendor turns out to be.
		"the default image by name, vendor not known yet": {"", &burninv1alpha1.RunnerSpec{Image: def,
			ImagesByVendor: []burninv1alpha1.VendorImage{{Vendor: "nvidia", Image: watchImage}}}, nil, "the default image " + def},
		// Its resources may still depend on the vendor, so those wait.
		"a named image, resources for a vendor not known yet": {"", &burninv1alpha1.RunnerSpec{Image: watchImage,
			ImagesByVendor: []burninv1alpha1.VendorImage{{Vendor: "nvidia", Image: watchImage, Resources: &corev1.ResourceRequirements{
				Limits: corev1.ResourceList{"nvidia.com/gpu": resource.MustParse("1")}}}}}, nil, ""},
		"a named image":               {"amd", &burninv1alpha1.RunnerSpec{Image: watchImage}, nil, ""},
		"an optional watch":           {"nvidia", nil, boolp(false), ""},
		"an optional watch, no image": {"amd", nil, boolp(false), ""},
	} {
		t.Run(name, func(t *testing.T) {
			watch := watchTest()
			watch.Spec.Runner = tc.runner
			p := watchProfile("acceptance", testRef("only"))
			p.Spec.FaultWatch.Required = tc.required
			p.Spec.Sinks = []string{"results"}
			only := smokeTest("only")
			only.Spec.Runner = &burninv1alpha1.RunnerSpec{Image: "example.test/only@sha256:" + strings.Repeat("a", 64)}
			objs := []client.Object{gb10Node("node-a"), only, watch, p, newRun("run1", "acceptance", "node-a"),
				cmSink("results", "burnin-results")}
			if tc.vendor != "" {
				objs = append(objs, fingerprintOf("node-a", gpusOf(tc.vendor, 1)...))
			}
			h := newHarness(t, objs...)
			h.r.FingerprintNamespace = "burnin"
			h.reconcile("run1")
			h.reconcile("run1")

			run := h.run("run1")
			if tc.refused == "" {
				if run.Status.Phase != burninv1alpha1.RunRunning || h.podOf("run1", "only") == nil {
					t.Fatalf("phase = %q with results %+v, want the run started", run.Status.Phase, run.Status.Results)
				}
				return
			}
			if run.Status.Phase != burninv1alpha1.RunError {
				t.Fatalf("phase = %q, want Error", run.Status.Phase)
			}
			var said []string
			for _, res := range run.Status.Results {
				said = append(said, res.Message)
			}
			if all := strings.Join(said, "\n"); !strings.Contains(all, "spec.faultWatch cannot watch this run") || !strings.Contains(all, tc.refused) || !strings.HasSuffix(all, "(on node-a)") {
				t.Errorf("the refusal reads %q, want it to say %q", all, tc.refused)
			}
			if n := len(h.allPods("run1")) + len(h.watchers("run1")); n != 0 {
				t.Errorf("%d pod(s) started for a run that could not be watched", n)
			}
			if h.node("node-a").Spec.Unschedulable {
				t.Error("the node was cordoned for a run that was refused")
			}
			// The refusal reaches the profile's sinks: a consumer that only
			// reads envelopes must learn why the run never started.
			var delivered []string
			for _, env := range h.envelopesWithReason("burnin-results", contract.ReasonPhaseChanged) {
				if env.Phase != string(burninv1alpha1.RunError) {
					continue
				}
				for _, res := range env.Results {
					delivered = append(delivered, res.Message)
				}
			}
			if all := strings.Join(delivered, "\n"); !strings.Contains(all, "spec.faultWatch cannot watch this run") || !strings.Contains(all, tc.refused) {
				t.Errorf("the terminal envelope carries %q, want the refusal saying %q", all, tc.refused)
			}
		})
	}
}

// A refusal gives its reason before the nodes, names every node it covers up to
// a bound, and says how many it left out, so a large run's refusal still says
// what to set.
func TestFaultWatch_ARefusalGivesItsReasonThenTheNodes(t *testing.T) {
	refusal := func(t *testing.T, spec *burninv1alpha1.RunnerSpec, vendors map[string]string, names ...string) string {
		t.Helper()
		watch := watchTest()
		watch.Spec.Runner = spec
		objs := []client.Object{smokeTest("only"), watch, watchProfile("acceptance", testRef("only")), newRun("run1", "acceptance", names...)}
		for _, n := range names {
			objs = append(objs, gb10Node(n))
			if v := vendors[n]; v != "" {
				objs = append(objs, fingerprintOf(n, gpusOf(v, 1)...))
			}
		}
		h := newHarness(t, objs...)
		h.r.FingerprintNamespace = "burnin"
		h.reconcile("run1")
		h.reconcile("run1")
		run := h.run("run1")
		if run.Status.Phase != burninv1alpha1.RunError || len(run.Status.Results) != 1 {
			t.Fatalf("phase = %q with results %+v, want one refusal", run.Status.Phase, run.Status.Results)
		}
		return run.Status.Results[0].Message
	}

	t.Run("only the nodes it covers", func(t *testing.T) {
		msg := refusal(t,
			&burninv1alpha1.RunnerSpec{ImagesByVendor: []burninv1alpha1.VendorImage{{Vendor: "nvidia", Image: watchImage}}},
			map[string]string{"node-a": "nvidia", "node-b": "amd", "node-c": "amd"}, "node-a", "node-b", "node-c")
		if !strings.HasSuffix(msg, "(on node-b, node-c)") {
			t.Errorf("the refusal reads %q, want it to end with the two nodes it covers", msg)
		}
	})

	// Nodes refused for different reasons each keep theirs: dropping all but
	// the first would hide what to set on the others.
	t.Run("two reasons", func(t *testing.T) {
		def, _ := runnerimages.Default(burninv1alpha1.KindHostHealth)
		msg := refusal(t,
			&burninv1alpha1.RunnerSpec{ImagesByVendor: []burninv1alpha1.VendorImage{{Vendor: "nvidia", Image: def,
				Resources: &corev1.ResourceRequirements{Limits: corev1.ResourceList{"nvidia.com/gpu": resource.MustParse("1")}}}}},
			map[string]string{"node-a": "nvidia", "node-b": "amd"}, "node-a", "node-b")
		for _, want := range []string{
			"the default image " + def + " was built before the watch mode", "(on node-a)",
			`no resource selection for vendor "amd"`, "(on node-b)",
		} {
			if !strings.Contains(msg, want) {
				t.Errorf("the refusal reads %q, want it to say %q", msg, want)
			}
		}
	})

	t.Run("a large run", func(t *testing.T) {
		var names []string
		for i := range 260 {
			names = append(names, fmt.Sprintf("gpu-worker-with-a-rather-long-name-n%05d", i))
		}
		msg := refusal(t, nil, nil, names...)
		for _, want := range []string{"set spec.runner.image on the watch's BurnInTest", "(on " + names[0] + ", ", names[9] + " and 250 more)"} {
			if !strings.Contains(msg, want) {
				t.Errorf("the refusal reads %q, want it to say %q", msg, want)
			}
		}
	})
}

// A node whose vendor is not known when the run starts is judged when its
// watcher is built, not refused: a node can be enrolled, and fingerprinted,
// after the run that targets it was created.
func TestFaultWatch_ANodeFingerprintedAfterTheStartIsWatched(t *testing.T) {
	byVendor := watchTest()
	byVendor.Spec.Runner = &burninv1alpha1.RunnerSpec{ImagesByVendor: []burninv1alpha1.VendorImage{{Vendor: "nvidia", Image: watchImage}}}
	start := func(t *testing.T, run *burninv1alpha1.BurnInRun) *harness {
		t.Helper()
		h := newHarness(t, gb10Node("node-a"), gb10Node("node-b"), fingerprintOf("node-a", gpusOf("nvidia", 1)...),
			smokeTest("only"), byVendor.DeepCopy(), watchProfile("acceptance", testRef("only")), run)
		h.r.FingerprintNamespace = "burnin"
		h.reconcile("run1")
		h.reconcile("run1")
		if got := h.run("run1"); got.Status.Phase != burninv1alpha1.RunRunning {
			t.Fatalf("phase = %q with results %+v, want the run started", got.Status.Phase, got.Status.Results)
		}
		return h
	}
	fingerprint := func(t *testing.T, h *harness) {
		t.Helper()
		if err := h.c.Create(context.Background(), fingerprintOf("node-b", gpusOf("nvidia", 1)...)); err != nil {
			t.Fatal(err)
		}
	}
	imageOf := func(t *testing.T, h *harness, node string) string {
		t.Helper()
		w := h.watchers("run1")[node]
		if w == nil {
			t.Fatalf("%s has no watcher", node)
		}
		return w.Spec.Containers[0].Image
	}

	t.Run("before its wave", func(t *testing.T) {
		run := newRun("run1", "acceptance", "node-a", "node-b")
		run.Spec.MaxConcurrentNodes = i32(1)
		h := start(t, run)
		if h.watchers("run1")["node-b"] != nil {
			t.Fatal("node-b was watched before its wave: the case needs it to wait")
		}
		fingerprint(t, h)
		pod := h.pods("run1")["node-a"]
		h.startPod(pod)
		h.finishPod(pod, 0, fp4Stdout, "Completed")
		h.reconcile("run1")
		h.reconcile("run1")
		if got := imageOf(t, h, "node-b"); got != watchImage {
			t.Errorf("node-b's watcher runs %s, want %s", got, watchImage)
		}
	})

	t.Run("while the run was suspended", func(t *testing.T) {
		run := newRun("run1", "acceptance", "node-b")
		run.Spec.Suspend = boolp(true)
		h := start(t, run)
		fingerprint(t, h)
		got := h.run("run1")
		got.Spec.Suspend = boolp(false)
		if err := h.c.Update(context.Background(), got); err != nil {
			t.Fatal(err)
		}
		h.reconcile("run1")
		if got := imageOf(t, h, "node-b"); got != watchImage {
			t.Errorf("node-b's watcher runs %s, want %s", got, watchImage)
		}
	})

	t.Run("never", func(t *testing.T) {
		h := start(t, newRun("run1", "acceptance", "node-b"))
		w := h.watchers("run1")["node-b"]
		h.startPod(w)
		h.finishPod(w, 0, gb10HostHealthStdout, "Completed")
		pod := h.pods("run1")["node-b"]
		h.startPod(pod)
		h.finishPod(pod, 0, fp4Stdout, "Completed")
		h.reconcileUntilSettled("run1")
		run := h.run("run1")
		fw := faultWatchResult(run, "node-b")
		if fw == nil || fw.Phase != burninv1alpha1.RunError || run.Status.Phase != burninv1alpha1.RunError {
			t.Fatalf("run %q with watch result %+v, want both Error", run.Status.Phase, fw)
		}
		for _, want := range []string{"built before the watch mode", "spec.runner.image", "a NodeFingerprint that names the vendor"} {
			if !strings.Contains(fw.Message, want) {
				t.Errorf("the watch result reads %q, want it to say %q", fw.Message, want)
			}
		}
	})
}

// An image older than the watch mode runs its 15-second sample and exits. That
// must never read as a clean watch.
func TestFaultWatch_AnImageThatDoesNotSpeakTheWatchIsAnError(t *testing.T) {
	h := newHarness(t,
		gb10Node("spark-a"),
		smokeTest("only"), watchTest(),
		watchProfile("acceptance", testRef("only")),
		newRun("run1", "acceptance", "spark-a"),
	)
	h.reconcile("run1")
	h.reconcile("run1")
	w := h.watchers("run1")["spark-a"]
	h.startPod(w)
	h.finishPod(w, 0, gb10HostHealthStdout, "Completed") // the ordinary sample, no block
	pod := h.pods("run1")["spark-a"]
	h.startPod(pod)
	h.reconcile("run1")
	h.finishPod(pod, 0, fp4Stdout, "Completed")
	h.reconcileUntilSettled("run1")

	run := h.run("run1")
	if run.Status.Phase != burninv1alpha1.RunError {
		t.Fatalf("phase = %q, want Error: the run was not watched and the watch is required", run.Status.Phase)
	}
	fw := faultWatchResult(run, "spark-a")
	if fw == nil || fw.Phase != burninv1alpha1.RunError || !strings.Contains(fw.Message, "BURNIN_FAULT_WATCH") {
		t.Errorf("watch result = %+v, want an Error naming the missing watch mode", fw)
	}
	if len(fw.Metrics) != 0 {
		t.Errorf("metrics %v from a 15-second sample must not be recorded as the run's watch", fw.Metrics)
	}
}

// An optional watch is evidence: a broken one is recorded and does not decide
// the run.
func TestFaultWatch_AnOptionalWatchDoesNotDecideTheRun(t *testing.T) {
	p := watchProfile("acceptance", testRef("only"))
	p.Spec.FaultWatch.Required = boolp(false)
	h := newHarness(t, gb10Node("spark-a"), smokeTest("only"), watchTest(), p, newRun("run1", "acceptance", "spark-a"))
	h.reconcile("run1")
	h.reconcile("run1")
	pod := h.pods("run1")["spark-a"]
	h.startPod(pod)
	h.reconcile("run1")
	h.finishPod(pod, 0, fp4Stdout, "Completed")
	// The watcher never starts. finalize waits for it, bounded, and then
	// records the node as unwatched.
	h.reconcile("run1")
	h.nowVal = h.nowVal.Add(faultWatchSettle)
	h.reconcileUntilSettled("run1")
	run := h.run("run1")
	if run.Status.Phase != burninv1alpha1.RunPassed {
		t.Fatalf("phase = %q, want Passed with an optional watch", run.Status.Phase)
	}
	if fw := faultWatchResult(run, "spark-a"); fw == nil || fw.Phase != burninv1alpha1.RunError {
		t.Errorf("watch result = %+v, want it recorded as an Error", fw)
	}
}

// A watch that passed is not a test that passed (#1274): it never makes up a
// node's minimumEvidence, and it takes nothing away from tests that do.
func TestFaultWatch_APassedWatchIsNoEvidenceForItsNode(t *testing.T) {
	for name, tc := range map[string]struct {
		only    *burninv1alpha1.BurnInTest
		code    int
		stdout  string
		minimum *int32
		want    burninv1alpha1.RunPhase
	}{
		"the only test skipped":              {smokeTest("only"), 2, "FP4_GEMM_SKIP: not this part\n", nil, burninv1alpha1.RunError},
		"the only test passed":               {smokeTest("only"), 0, fp4Stdout, nil, burninv1alpha1.RunPassed},
		"one test passed where two are owed": {smokeTest("only"), 0, fp4Stdout, int32p(2), burninv1alpha1.RunError},
		"the only test has the watch's kind": {healthTest("only"), 0, gb10HostHealthStdout, nil, burninv1alpha1.RunPassed},
	} {
		t.Run(name, func(t *testing.T) {
			p := watchProfile("acceptance", testRef("only"))
			p.Spec.MinimumEvidence = tc.minimum
			h := newHarness(t, gb10Node("spark-a"), tc.only, watchTest(), p, newRun("run1", "acceptance", "spark-a"))
			t0 := h.nowVal
			h.reconcile("run1")
			h.reconcile("run1")
			w := h.watchers("run1")["spark-a"]
			h.startPod(w)
			pod := h.pods("run1")["spark-a"]
			h.startPod(pod)
			h.reconcile("run1")
			h.nowVal = t0.Add(20 * time.Second)
			reason := "Completed"
			if tc.code != 0 {
				reason = "Error"
			}
			h.finishPod(pod, tc.code, tc.stdout, reason)
			h.reconcile("run1") // harvest the test before the report that covers it
			h.logs[w.Name] = watchLog(t0.Add(25*time.Second), 0)
			h.nowVal = t0.Add(26 * time.Second)
			h.reconcileUntilSettled("run1")

			run := h.run("run1")
			if fw := faultWatchResult(run, "spark-a"); fw == nil || fw.Phase != burninv1alpha1.RunPassed {
				t.Fatalf("watch result = %+v, want Passed: the case needs a watch that passed", fw)
			}
			if run.Status.Phase != tc.want {
				t.Errorf("run phase = %q, want %q", run.Status.Phase, tc.want)
			}
			c := meta.FindStatusCondition(run.Status.Conditions, burninv1alpha1.ConditionEvidenceSufficient)
			if short := c != nil && c.Status == metav1.ConditionFalse && c.Reason == burninv1alpha1.ReasonNoEvidence; short != (tc.want == burninv1alpha1.RunError) {
				t.Errorf("EvidenceSufficient = %+v for a run that should be %s", c, tc.want)
			}
		})
	}
}

// Without a watch, "fault-watch" is an ordinary test name, and a pass under it
// is evidence like any other: only the run's own watch is set aside.
func TestFaultWatch_WithoutAWatchATestNamedLikeItIsEvidence(t *testing.T) {
	h := newHarness(t, gb10Node("spark-a"), smokeTest(faultWatchResultName),
		profile("acceptance", nil, false, testRef(faultWatchResultName)), newRun("run1", "acceptance", "spark-a"))
	h.reconcile("run1")
	h.reconcile("run1")
	pod := h.pods("run1")["spark-a"]
	if pod == nil {
		t.Fatal("no pod started for the test")
	}
	h.startPod(pod)
	h.finishPod(pod, 0, fp4Stdout, "Completed")
	h.reconcileUntilSettled("run1")

	run := h.run("run1")
	if run.Status.Phase != burninv1alpha1.RunPassed {
		t.Errorf("phase = %q with conditions %+v, want Passed: the test's pass is the node's evidence",
			run.Status.Phase, run.Status.Conditions)
	}
}

// finalize does not close the watch on a report older than the node's last
// test: it waits, bounded, and the run stays Running meanwhile.
func TestFaultWatch_FinalizeWaitsForAReportPastTheLastTest(t *testing.T) {
	h := newHarness(t,
		gb10Node("spark-a"),
		smokeTest("only"), watchTest(),
		watchProfile("acceptance", testRef("only")),
		newRun("run1", "acceptance", "spark-a"),
	)
	t0 := h.nowVal
	h.reconcile("run1")
	h.reconcile("run1")
	w := h.watchers("run1")["spark-a"]
	h.startPod(w)
	pod := h.pods("run1")["spark-a"]
	h.startPod(pod)
	h.reconcile("run1")
	h.nowVal = t0.Add(20 * time.Second)
	h.finishPod(pod, 0, fp4Stdout, "Completed")
	h.logs[w.Name] = watchLog(t0.Add(10*time.Second), 0) // stale: before the test ended
	h.reconcile("run1")                                  // harvest the test
	res := h.reconcile("run1")                           // finalize: must wait
	if res.RequeueAfter == 0 || h.run("run1").Status.Phase != burninv1alpha1.RunRunning {
		t.Fatalf("finalize closed the watch on a stale report (requeue %v, phase %s)", res.RequeueAfter, h.run("run1").Status.Phase)
	}

	h.logs[w.Name] = watchLog(t0.Add(25*time.Second), 0)
	h.nowVal = t0.Add(26 * time.Second)
	h.reconcileUntilSettled("run1")
	run := h.run("run1")
	if run.Status.Phase != burninv1alpha1.RunPassed {
		t.Fatalf("phase = %q, want Passed: %s", run.Status.Phase, faultWatchResult(run, "spark-a").Message)
	}
	if fw := faultWatchResult(run, "spark-a"); !strings.Contains(fw.Message, "no fault events") {
		t.Errorf("message = %q", fw.Message)
	}
}

// A run longer than the read window (#1025). The watcher's log is then always
// read with ErrLogTruncated, and the intact tail is exactly what the watch
// protocol is built for: its last block decides. What stays an Error is a tail
// that holds no block, and a truncated read that returned no text at all.
func TestFaultWatch_ATruncatedWatcherLogIsReadFromItsTail(t *testing.T) {
	heartbeats := func(from time.Time, n int) string {
		var b strings.Builder
		for i := 0; i < n; i++ {
			fmt.Fprintf(&b, "fault_watch_through_unix=%d\n", from.Add(time.Duration(i)*faultWatchInterval).Unix())
		}
		return b.String()
	}
	xid := runner.FaultEvent{Severity: "fatal", Source: "kmsg", Classes: []string{"nvidia-xid"}, Code: 79, Detail: "Xid 79"}
	for _, tc := range []struct {
		name      string
		log       func(t0 time.Time) string
		wantPhase burninv1alpha1.RunPhase
		wantMsg   string
	}{
		{"a current clean block", func(t0 time.Time) string {
			return heartbeats(t0.Add(-9*time.Hour), 1500) + watchLog(t0.Add(25*time.Second), 0)
		}, burninv1alpha1.RunPassed, "no fault events"},
		{"a current block with a fault", func(t0 time.Time) string {
			xid.Time = t0.Add(5 * time.Second)
			return heartbeats(t0.Add(-9*time.Hour), 1500) + watchLog(t0.Add(25*time.Second), 1, xid)
		}, burninv1alpha1.RunFailed, "1 fault event"},
		{"heartbeats only, the block scrolled out", func(t0 time.Time) string {
			return heartbeats(t0.Add(-9*time.Hour), 2000)
		}, burninv1alpha1.RunError, "has not produced a report"},
		{"no text at all", func(time.Time) string { return "" }, burninv1alpha1.RunError, "could not be read"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t,
				gb10Node("spark-a"),
				smokeTest("only"), watchTest(),
				watchProfile("acceptance", testRef("only")),
				newRun("run1", "acceptance", "spark-a"),
			)
			t0 := h.nowVal
			h.reconcile("run1")
			h.reconcile("run1")
			w := h.watchers("run1")["spark-a"]
			h.r.PodLogs = func(_ context.Context, _, name string) (string, error) {
				if name == w.Name {
					return h.logs[name], ErrLogTruncated
				}
				return h.logs[name], nil
			}
			h.startPod(w)
			pod := h.pods("run1")["spark-a"]
			h.startPod(pod)
			h.reconcile("run1")
			h.nowVal = t0.Add(20 * time.Second)
			h.finishPod(pod, 0, fp4Stdout, "Completed")
			h.logs[w.Name] = tc.log(t0)
			h.reconcile("run1")
			h.nowVal = t0.Add(20*time.Second + faultWatchSettle)
			h.reconcileUntilSettled("run1")

			run := h.run("run1")
			fw := faultWatchResult(run, "spark-a")
			if fw == nil {
				t.Fatal("no fault-watch result")
			}
			if run.Status.Phase != tc.wantPhase || fw.Phase != tc.wantPhase || !strings.Contains(fw.Message, tc.wantMsg) {
				t.Fatalf("run %s, watch %s %q — want %s containing %q", run.Status.Phase, fw.Phase, fw.Message, tc.wantPhase, tc.wantMsg)
			}
		})
	}
}

// The wait is bounded. A watcher that never catches up leaves the end of the
// run unwatched, and that is an Error, not a pass.
func TestFaultWatch_AWatcherThatNeverCatchesUpIsAnError(t *testing.T) {
	h := newHarness(t,
		gb10Node("spark-a"),
		smokeTest("only"), watchTest(),
		watchProfile("acceptance", testRef("only")),
		newRun("run1", "acceptance", "spark-a"),
	)
	t0 := h.nowVal
	h.reconcile("run1")
	h.reconcile("run1")
	w := h.watchers("run1")["spark-a"]
	h.startPod(w)
	pod := h.pods("run1")["spark-a"]
	h.startPod(pod)
	h.reconcile("run1")
	h.nowVal = t0.Add(20 * time.Second)
	h.finishPod(pod, 0, fp4Stdout, "Completed")
	h.logs[w.Name] = watchLog(t0.Add(10*time.Second), 0)
	h.reconcile("run1")
	h.nowVal = t0.Add(20*time.Second + faultWatchSettle)
	h.reconcileUntilSettled("run1")
	run := h.run("run1")
	fw := faultWatchResult(run, "spark-a")
	if run.Status.Phase != burninv1alpha1.RunError || fw.Phase != burninv1alpha1.RunError ||
		!strings.Contains(fw.Message, "not fully watched") {
		t.Fatalf("phase %s, watch %s %q — want Error for the unwatched tail", run.Status.Phase, fw.Phase, fw.Message)
	}
}

// Every node gets its own watcher as the wave reaches it, and none of them
// holds a concurrency slot: at a cap of 1 the second node still runs.
func TestFaultWatch_WatchersFollowTheWaveAndHoldNoSlot(t *testing.T) {
	h := newHarness(t,
		gb10Node("n1"), gb10Node("n2"),
		smokeTest("only"), watchTest(),
		watchProfile("acceptance", testRef("only")),
		newRun("run1", "acceptance", "n1", "n2"),
	)
	h.reconcile("run1")
	h.reconcile("run1")
	if ws := h.watchers("run1"); len(ws) != 1 || ws["n1"] == nil {
		t.Fatalf("watchers = %v, want one on n1 only — n2 has no work yet", ws)
	}
	for i := 0; i < 20; i++ {
		for _, w := range h.watchers("run1") {
			if w.Status.Phase == "" {
				h.startPod(w)
			}
			h.logs[w.Name] = watchLog(h.nowVal.Add(time.Minute), 0)
		}
		for _, p := range h.livePods("run1") {
			if p.Status.Phase == "" {
				h.startPod(p)
			} else {
				h.finishPod(p, 0, fp4Stdout, "Completed")
			}
		}
		res := h.reconcile("run1")
		if !res.Requeue && res.RequeueAfter == 0 {
			break
		}
	}
	run := h.run("run1")
	if run.Status.Phase != burninv1alpha1.RunPassed {
		t.Fatalf("phase = %q: %s", run.Status.Phase, summariseResults(run))
	}
	for _, n := range []string{"n1", "n2"} {
		if fw := faultWatchResult(run, n); fw == nil || fw.Phase != burninv1alpha1.RunPassed {
			t.Errorf("watch on %s = %+v", n, fw)
		}
	}
	h.assertNoStrandedCordons()
}

func summariseResults(run *burninv1alpha1.BurnInRun) string {
	var parts []string
	for _, r := range run.Status.Results {
		parts = append(parts, fmt.Sprintf("%s%v=%s(%s)", r.Name, r.Nodes, r.Phase, r.Message))
	}
	return strings.Join(parts, " | ")
}

func TestFaultWatch_PlanRefusals(t *testing.T) {
	base := func() *plan { return &plan{Tests: []plannedTest{{Name: "a"}}} }
	if err := attachFaultWatch(base(), &plannedTest{Name: faultWatchResultName, Spec: burninv1alpha1.BurnInTestSpec{Kind: burninv1alpha1.KindComputeSmoke}}); err == nil {
		t.Error("a watch of a kind that cannot speak the watch contract must be refused")
	}
	p := base()
	p.Tests = append(p.Tests, plannedTest{Name: faultWatchResultName})
	if err := attachFaultWatch(p, &plannedTest{Name: faultWatchResultName, Spec: burninv1alpha1.BurnInTestSpec{Kind: burninv1alpha1.KindHostHealth}}); err == nil {
		t.Error("a test named like the watch's result must be refused: results are keyed by name")
	}
	p = base()
	if err := attachFaultWatch(p, &plannedTest{Name: faultWatchResultName, Required: true, Spec: burninv1alpha1.BurnInTestSpec{Kind: burninv1alpha1.KindHostHealth}}); err != nil {
		t.Fatalf("a valid watch was refused: %v", err)
	}
	if !p.requiredByName()[faultWatchResultName] {
		t.Error("a required watch must count towards the run's verdict")
	}
	p = base()
	err := attachFaultWatch(p, &plannedTest{Name: faultWatchResultName, Spec: burninv1alpha1.BurnInTestSpec{
		Kind:   burninv1alpha1.KindHostHealth,
		Runner: &burninv1alpha1.RunnerSpec{Env: []corev1.EnvVar{{Name: "BURNIN_FAULT_WATCH", Value: "0"}}},
	}})
	if err == nil {
		t.Error("a watch spec that overrides the watch contract's own env must be refused")
	}
}

// #1239: the sample's host-fault-counters as the watch. Five of its gates are
// RequiredIfMeasurable on node STATES the watch does not read (ECC lifetime,
// the row remapper, NVMe SMART). A clean watch reported none of them and the
// run settled Failed on "not reported". They are not evaluated on the watch,
// and say why; a gate the watch can satisfy is still applied.
func TestFaultWatch_StateGatesTheWatchDoesNotReadAreNotEvaluated(t *testing.T) {
	ifm := func(m string) burninv1alpha1.Threshold {
		return burninv1alpha1.Threshold{Metric: m, Comparison: burninv1alpha1.EQ, Value: "0",
			Applicability: burninv1alpha1.RequiredIfMeasurable}
	}
	for _, tc := range []struct {
		name      string
		extra     string // more lines in the watch's block
		gates     []burninv1alpha1.Threshold
		want      burninv1alpha1.RunPhase
		unread    int
		violation string
	}{
		{name: "clean watch, sample gates", want: burninv1alpha1.RunPassed, unread: 5,
			gates: []burninv1alpha1.Threshold{ifm("eccUncorrectedLifetime"), ifm("remappedRowsFailure"),
				ifm("remappedRowsPending"), ifm("nvmeCriticalWarning"), ifm("nvmeMediaErrorsDelta")}},
		{name: "a Required gate on the same metric still fails closed", want: burninv1alpha1.RunFailed,
			gates:     []burninv1alpha1.Threshold{{Metric: "nvmeCriticalWarning", Comparison: burninv1alpha1.EQ, Value: "0"}},
			violation: "nvmeCriticalWarning"},
		{name: "a value the watcher did read is gated", extra: "ecc_errors=2\n", want: burninv1alpha1.RunFailed,
			gates: []burninv1alpha1.Threshold{ifm("eccUncorrectedLifetime")}, violation: "eccUncorrectedLifetime"},
		{name: "a windowed gate the watch never reported still fails closed", want: burninv1alpha1.RunFailed,
			gates: []burninv1alpha1.Threshold{ifm("pcieAerFatal")}, violation: "pcieAerFatal"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			watch := watchTest()
			watch.Spec.Thresholds = append(watch.Spec.Thresholds, tc.gates...)
			h := newHarness(t,
				gb10Node("spark-a"),
				smokeTest("only"), watch,
				watchProfile("acceptance", testRef("only")),
				newRun("run1", "acceptance", "spark-a"),
			)
			t0 := h.nowVal
			h.reconcile("run1")
			h.reconcile("run1")
			w := h.watchers("run1")["spark-a"]
			h.startPod(w)
			pod := h.pods("run1")["spark-a"]
			h.startPod(pod)
			h.reconcile("run1")
			h.nowVal = t0.Add(20 * time.Second)
			h.finishPod(pod, 0, fp4Stdout, "Completed")
			log := watchLog(t0.Add(time.Hour), 0)
			h.logs[w.Name] = strings.Replace(log, "nic_link_down=0\n", "nic_link_down=0\n"+tc.extra, 1)
			h.nowVal = t0.Add(26 * time.Second)
			h.reconcileUntilSettled("run1")
			fw := faultWatchResult(h.run("run1"), "spark-a")
			if fw == nil || fw.Phase != tc.want {
				t.Fatalf("fault-watch = %+v, want %s", fw, tc.want)
			}
			unread := 0
			for _, ne := range fw.NotEvaluated {
				if ne.Reason == reasonNotReadInWatch {
					unread++
				}
			}
			if unread != tc.unread {
				t.Errorf("not evaluated as unread by the watch: %d, want %d (%+v)", unread, tc.unread, fw.NotEvaluated)
			}
			if tc.violation != "" && (len(fw.Violations) == 0 || fw.Violations[0].Metric != tc.violation) {
				t.Errorf("violations = %+v, want one on %s", fw.Violations, tc.violation)
			}
		})
	}
}
