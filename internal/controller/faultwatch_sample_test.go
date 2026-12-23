package controller

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"sigs.k8s.io/controller-runtime/pkg/client"

	burninv1alpha1 "github.com/baldwinSPC/glimmer-burnin/api/v1alpha1"
	"github.com/baldwinSPC/glimmer-burnin/pkg/runner"
)

// config/samples/fault-watch.yaml is the shipped example of spec.faultWatch
// (#717). These tests load the file and hold it to what its comments and
// docs/concepts.md promise: a watch the operator accepts, on a node that
// carries no accelerator labels, that passes a clean run and settles Error,
// never Passed, when the watcher is lost before the run ends.

const faultWatchSampleFile = "fault-watch.yaml"

// sampleWatchLog is a run-scoped host-health report carrying every metric the
// sample's watch test gates, reported through `through`.
func sampleWatchLog(through time.Time) string {
	var b strings.Builder
	b.WriteString(runner.FaultWatchBlockMarker + "\n")
	fmt.Fprintf(&b, "fault_watch_started_unix=%d\n", through.Add(-time.Hour).Unix())
	b.WriteString("xid_count=0\nxid_source=kmsg\nkernel_fatal_errors=0\npcie_aer_fatal=0\nnic_link_down=0\n")
	b.WriteString("fault_watch_events=0\nfault_watch_exit=0\nnvml_status=absent\n")
	b.WriteString("-----BEGIN BURNIN ARTIFACT " + runner.FaultWatchEventsArtifact + " application/x-ndjson-----\n")
	b.WriteString("-----END BURNIN ARTIFACT-----\nHOST_HEALTH_OK\n")
	fmt.Fprintf(&b, "%s=%d\n", runner.FaultWatchThroughKey, through.Unix())
	return b.String()
}

const sampleMemoryStressStdout = "hardware_incidents=0\nmiscompares=0\nmemory_available_covered_pct=80.0\nSTRESSAPPTEST_PASS\n"

func TestFaultWatchSample_DeclaresAWatchTheOperatorAccepts(t *testing.T) {
	s := loadSampleSuite(t, faultWatchSampleFile)
	fw := s.profiles[0].Spec.FaultWatch
	if fw == nil {
		t.Fatal("the fault-watch sample's profile sets no spec.faultWatch")
	}
	if fw.Required != nil && !*fw.Required {
		t.Error("the sample's watch must be required, so a lost watcher keeps the run from passing")
	}
	bt := s.tests[fw.TestRef]
	if bt == nil {
		t.Fatalf("spec.faultWatch.testRef %q is not declared in the sample", fw.TestRef)
	}
	if bt.Spec.Kind != burninv1alpha1.KindHostHealth {
		t.Errorf("the watch test is of kind %q, want host-health", bt.Spec.Kind)
	}
	if len(bt.Spec.Resources.Limits) != 0 || len(bt.Spec.Resources.Requests) != 0 {
		t.Errorf("the watch test requests %v: a watcher holding accelerators for the whole run starves every test",
			bt.Spec.Resources)
	}
	// The published default pin predates the watch mode, so the sample must
	// name an image that has it.
	if want := gateImages[burninv1alpha1.KindHostHealth]; bt.Spec.Runner == nil || bt.Spec.Runner.Image != want {
		t.Errorf("the watch test's runner is %+v, want image %s: another may not speak BURNIN_FAULT_WATCH", bt.Spec.Runner, want)
	}
	for _, ref := range s.profiles[0].Spec.Tests {
		tt := s.tests[ref.TestRef]
		if tt == nil {
			t.Fatalf("profile names %q, which the sample does not declare", ref.TestRef)
		}
		if tt.Spec.Kind != burninv1alpha1.KindMemoryStress && tt.Spec.Kind != burninv1alpha1.KindHostHealth {
			t.Errorf("test %q is of kind %q: the sample's plan is meant to run on any node, with no accelerator",
				tt.Name, tt.Spec.Kind)
		}
	}
}

// runFaultWatchSample drives the sample's run on one plain node. lose, when
// true, has the watcher stop on its own partway through the stress test.
func runFaultWatchSample(t *testing.T, lose bool) (*burninv1alpha1.BurnInRun, string) {
	t.Helper()
	s := loadSampleSuite(t, faultWatchSampleFile)
	runName, node := s.runs[0].Name, s.runs[0].Spec.Target.NodeNames[0]
	// plainNode carries no accelerator labels: the sample must not depend on
	// any vendor's.
	h := newHarness(t, append([]client.Object{plainNode(node)}, s.objects()...)...)
	t0 := h.nowVal

	h.reconcile(runName)
	h.reconcile(runName)
	w := h.watchers(runName)[node]
	if w == nil {
		t.Fatal("no watcher was started with the node's first test")
	}
	h.startPod(w)
	pod := h.pods(runName)[node]
	if pod == nil {
		t.Fatal("the sample's test pod was not created")
	}
	h.startPod(pod)
	h.reconcile(runName)

	if lose {
		// The node resets mid-run, as on hardware: the watcher's last report
		// covers only the first minute of a five-minute test.
		h.nowVal = t0.Add(90 * time.Second)
		h.finishPod(w, 137, sampleWatchLog(t0.Add(60*time.Second)), "Error")
	}
	end := t0.Add(300 * time.Second)
	h.nowVal = end
	h.finishPod(pod, 0, sampleMemoryStressStdout, "Completed")
	if !lose {
		h.logs[w.Name] = sampleWatchLog(end.Add(5 * time.Second))
	}
	h.reconcile(runName)
	h.nowVal = end.Add(10 * time.Second)
	// Not reconcileUntilSettled: the sample's ttlSecondsAfterFinished keeps a
	// finished run requeued for its deletion.
	for i := 0; i < 60 && !h.run(runName).Status.Phase.IsTerminal(); i++ {
		h.reconcile(runName)
	}
	run := h.run(runName)
	if !run.Status.Phase.IsTerminal() {
		t.Fatalf("the sample's run did not finish: %+v", run.Status)
	}
	return run, node
}

func TestFaultWatchSample_ACleanWatchedRunPasses(t *testing.T) {
	run, node := runFaultWatchSample(t, false)
	fw := faultWatchResult(run, node)
	if fw == nil {
		t.Fatalf("no fault-watch result: %+v", run.Status.Results)
	}
	if fw.Phase != burninv1alpha1.RunPassed || !strings.Contains(fw.Message, "no fault events") {
		t.Fatalf("fault-watch = %s %q, want Passed with no fault events", fw.Phase, fw.Message)
	}
	for _, m := range []string{"xidEvents", "kernelFatalErrors", "pcieAerFatal"} {
		if fw.Metrics[m] != "0" {
			t.Errorf("%s = %q, want 0 over the whole run", m, fw.Metrics[m])
		}
	}
	if run.Status.Phase != burninv1alpha1.RunPassed {
		t.Errorf("run = %s, want Passed: %+v", run.Status.Phase, run.Status.Results)
	}
}

func TestFaultWatchSample_ALostWatcherFailsClosed(t *testing.T) {
	run, node := runFaultWatchSample(t, true)
	fw := faultWatchResult(run, node)
	if fw == nil {
		t.Fatalf("no fault-watch result: %+v", run.Status.Results)
	}
	if fw.Phase != burninv1alpha1.RunError || !strings.Contains(fw.Message, "the watcher stopped on its own") {
		t.Fatalf("fault-watch = %s %q, want an Error naming the lost watcher", fw.Phase, fw.Message)
	}
	if res := resultFor(run, "fault-watch-memory-stress", node); res == nil || res.Phase != burninv1alpha1.RunPassed {
		t.Errorf("memory-stress = %+v, want Passed: the watch does not rewrite a test's own verdict", res)
	}
	if run.Status.Phase != burninv1alpha1.RunError {
		t.Errorf("run = %s, want Error: a required watch that lost the end of the run leaves the node unjudged",
			run.Status.Phase)
	}
}
