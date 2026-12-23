package envtest

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	burninv1alpha1 "github.com/baldwinSPC/glimmer-burnin/api/v1alpha1"
	"github.com/baldwinSPC/glimmer-burnin/pkg/runner"
)

// watchImage is a host-health image built with the watch mode. The default one
// has none, and a required watch on it is refused.
const watchImage = "ghcr.io/baldwinspc/glimmer-burnin-host-health:v0.11.2-unverified@sha256:a779d1cf4808a3a248cb9bb77eab2fe56dc1f3b674c124d984378fe24ff8fc27"

// The run-scoped fault watch (#717) against a real apiserver, through the
// operator's own service account.
//
// What only this tier can see: that the CRD carries spec.faultWatch and
// defaults its required flag; that a watcher pod — privileged, uid 0, a
// /dev/kmsg CharDevice mount and NO activeDeadlineSeconds — is a pod the
// apiserver accepts; that the shipped ClusterRole lets the operator list,
// create and delete it under its own label; and that the watcher is destroyed
// only once the terminal status recording what it saw is durable.
func TestFaultWatchOverARealApiserver(t *testing.T) {
	ns := newNamespace(t)
	node := nodeName(t, "watched")
	newNode(t, node)

	charDev := corev1.HostPathCharDev
	kmsg := burninv1alpha1.HostPathMount{Path: "/dev/kmsg", MountPath: "/dev/kmsg", Type: &charDev}
	prof := profile(ns, "acceptance", nil, burninv1alpha1.ProfileTest{TestRef: "probe"})
	prof.Spec.FaultWatch = &burninv1alpha1.FaultWatchSpec{TestRef: "watch"}
	watch := customTest(ns, "watch", func(bt *burninv1alpha1.BurnInTest) {
		bt.Spec = burninv1alpha1.BurnInTestSpec{
			Kind:  burninv1alpha1.KindHostHealth,
			Scope: burninv1alpha1.ScopeNode,
			Runner: &burninv1alpha1.RunnerSpec{
				Image:      watchImage,
				Privileged: true,
				RunAsUser:  func() *int64 { v := int64(0); return &v }(),
				HostPaths:  []burninv1alpha1.HostPathMount{kmsg},
			},
			Thresholds: []burninv1alpha1.Threshold{{Metric: "xidEvents", Comparison: burninv1alpha1.EQ, Value: "0"}},
		}
	})
	create(t,
		customTest(ns, "probe", nil),
		watch,
		prof,
		runFor(ns, "run", "acceptance", []string{node}, nil),
	)

	var stored burninv1alpha1.BurnInProfile
	if err := admin.Get(context.Background(), types.NamespacedName{Namespace: ns, Name: "acceptance"}, &stored); err != nil {
		t.Fatal(err)
	}
	if stored.Spec.FaultWatch == nil || stored.Spec.FaultWatch.Required == nil || !*stored.Spec.FaultWatch.Required {
		t.Fatalf("spec.faultWatch did not survive the apiserver with required defaulted true: %+v", stored.Spec.FaultWatch)
	}

	d := newDriver(t, ns)
	d.script("", script{stdout: "nonfiniteCount=0\nDONE\n"})
	r := d.reconcilerOver(asShippedServiceAccount(t))
	watcherName := ""
	xidAt := d.now.Truncate(time.Second)
	r.PodLogs = func(ctx context.Context, namespace, name string) (string, error) {
		if name == watcherName {
			return watcherLog(d.now.Add(time.Hour), runner.FaultEvent{
				Time: xidAt, Source: "kmsg", Severity: "fatal", Code: 79,
				Classes: []string{"nvidia-xid"}, Detail: "NVRM: Xid (PCI:0000:01:00): 79",
			}), nil
		}
		return d.podLogs(ctx, namespace, name)
	}

	var final *burninv1alpha1.BurnInRun
	for i := 0; i < 40 && final == nil; i++ {
		if _, err := d.reconcile("run"); err != nil {
			t.Fatalf("reconcile %d: %v%s", i, err, forbiddenHint(err))
		}
		w := watcher(t, ns, "run")
		if w == nil && watcherName != "" {
			// The watcher is gone: the status justifying that must already be
			// durable on the apiserver, not only in the reconciler's memory.
			if run := getRun(t, ns, "run"); !isTerminalPhase(run.Status.Phase) {
				t.Fatalf("watcher deleted while the run is still %s", run.Status.Phase)
			}
		}
		if w != nil && watcherName == "" {
			watcherName = w.Name
			if w.Spec.ActiveDeadlineSeconds != nil {
				t.Errorf("watcher has a deadline of its own: %d", *w.Spec.ActiveDeadlineSeconds)
			}
			if _, has := w.Labels["burnin.glimmer.ai/run"]; has {
				t.Error("watcher carries the run label, so the interlock would count it as load")
			}
			startWatcher(t, w, d.now)
		}
		if run := getRun(t, ns, "run"); isTerminalPhase(run.Status.Phase) {
			if _, err := d.reconcile("run"); err != nil {
				t.Fatalf("terminal reconcile: %v%s", err, forbiddenHint(err))
			}
			final = getRun(t, ns, "run")
			break
		}
		d.playKubelet("run")
	}
	if final == nil {
		t.Fatalf("run did not finish: %s", summarise(getRun(t, ns, "run")))
	}
	if watcherName == "" {
		t.Fatal("no watcher pod was ever created")
	}
	if final.Status.Phase != burninv1alpha1.RunFailed {
		t.Fatalf("phase = %q, want Failed from the watch's Xid: %s", final.Status.Phase, summarise(final))
	}
	fw := resultFor(final, "fault-watch", node)
	if fw == nil || fw.Phase != burninv1alpha1.RunFailed {
		t.Fatalf("fault-watch result = %+v", fw)
	}
	if !strings.Contains(fw.Message, "during probe (attempt 1)") {
		t.Errorf("message %q does not attribute the Xid to the test running at the time", fw.Message)
	}
	if len(fw.Artifacts) != 1 || fw.Artifacts[0].Dropped != "" {
		t.Errorf("event list not stored: %+v", fw.Artifacts)
	}
	if w := watcher(t, ns, "run"); w != nil {
		t.Errorf("watcher %s still exists after the run ended", w.Name)
	}
	// The watch's Xid failed the node, so under the default spec.onFailure
	// (keep cordoned) the run's cordon becomes a failure hold: a node the
	// watch condemned is not handed back to the scheduler, exactly as one a
	// profile test failed is not.
	if got := getNode(t, node); !got.Spec.Unschedulable ||
		got.Annotations[burninv1alpha1.AnnotationFailureHold] == "" ||
		got.Annotations[burninv1alpha1.AnnotationCordonOwner] != "" {
		t.Errorf("node after a run the watch failed: unschedulable=%v annotations=%v, want a failure hold and no run cordon",
			got.Spec.Unschedulable, got.Annotations)
	}
}

func watcher(t *testing.T, ns, run string) *corev1.Pod {
	t.Helper()
	var list corev1.PodList
	if err := admin.List(context.Background(), &list, client.InNamespace(ns),
		client.MatchingLabels{"burnin.glimmer.ai/fault-watch": run}); err != nil {
		t.Fatalf("list watchers: %v", err)
	}
	if len(list.Items) == 0 {
		return nil
	}
	return &list.Items[0]
}

func startWatcher(t *testing.T, pod *corev1.Pod, now time.Time) {
	t.Helper()
	st := metav1.NewTime(now)
	pod.Status.Phase = corev1.PodRunning
	pod.Status.StartTime = &st
	pod.Status.ContainerStatuses = []corev1.ContainerStatus{{
		Name: "runner", State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{StartedAt: st}},
	}}
	if err := admin.Status().Update(context.Background(), pod); err != nil && !apierrors.IsNotFound(err) {
		t.Fatalf("start watcher: %v", err)
	}
}

// watcherLog is one block of a run-scoped host-health watcher that saw one Xid.
func watcherLog(through time.Time, events ...runner.FaultEvent) string {
	var b strings.Builder
	b.WriteString(runner.FaultWatchBlockMarker + "\n")
	fmt.Fprintf(&b, "xid_count=%d\nfault_watch_exit=1\n", len(events))
	b.WriteString("-----BEGIN BURNIN ARTIFACT " + runner.FaultWatchEventsArtifact + " application/x-ndjson-----\n")
	for _, e := range events {
		j, _ := json.Marshal(e)
		b.Write(j)
		b.WriteByte('\n')
	}
	b.WriteString("-----END BURNIN ARTIFACT-----\nHOST_HEALTH_FAULT: xid_count=1\n")
	fmt.Fprintf(&b, "fault_watch_through_unix=%d\n", through.Unix())
	return b.String()
}

// #1239 against a real apiserver: the sample's host-fault-counters as the
// watch, a clean watcher, and the five state gates the watch does not read.
// The run used to settle Failed on "eccUncorrectedLifetime was not reported".
// The NotEvaluated entries must survive the status subresource.
func TestFaultWatchACleanWatchPassesOnTheSampleGates(t *testing.T) {
	ns := newNamespace(t)
	node := nodeName(t, "watched-clean")
	newNode(t, node)

	ifm := func(m string) burninv1alpha1.Threshold {
		return burninv1alpha1.Threshold{Metric: m, Comparison: burninv1alpha1.EQ, Value: "0",
			Applicability: burninv1alpha1.RequiredIfMeasurable}
	}
	prof := profile(ns, "acceptance", nil, burninv1alpha1.ProfileTest{TestRef: "probe"})
	prof.Spec.FaultWatch = &burninv1alpha1.FaultWatchSpec{TestRef: "watch"}
	create(t,
		customTest(ns, "probe", nil),
		customTest(ns, "watch", func(bt *burninv1alpha1.BurnInTest) {
			bt.Spec = burninv1alpha1.BurnInTestSpec{
				Kind:   burninv1alpha1.KindHostHealth,
				Scope:  burninv1alpha1.ScopeNode,
				Runner: &burninv1alpha1.RunnerSpec{Image: watchImage},
				Thresholds: []burninv1alpha1.Threshold{
					{Metric: "xidEvents", Comparison: burninv1alpha1.EQ, Value: "0"},
					ifm("eccUncorrectedLifetime"), ifm("remappedRowsFailure"), ifm("remappedRowsPending"),
					ifm("nvmeCriticalWarning"), ifm("nvmeMediaErrorsDelta"),
				},
			}
		}),
		prof,
		runFor(ns, "run", "acceptance", []string{node}, nil),
	)

	d := newDriver(t, ns)
	d.script("", script{stdout: "nonfiniteCount=0\nDONE\n"})
	r := d.reconcilerOver(asShippedServiceAccount(t))
	watcherName := ""
	r.PodLogs = func(ctx context.Context, namespace, name string) (string, error) {
		if name == watcherName {
			return fmt.Sprintf("%s\nxid_count=0\nfault_watch_events=0\nfault_watch_exit=0\nnvml_status=absent\nHOST_HEALTH_OK\n%s=%d\n",
				runner.FaultWatchBlockMarker, runner.FaultWatchThroughKey, d.now.Add(time.Hour).Unix()), nil
		}
		return d.podLogs(ctx, namespace, name)
	}
	var final *burninv1alpha1.BurnInRun
	for i := 0; i < 40 && final == nil; i++ {
		if _, err := d.reconcile("run"); err != nil {
			t.Fatalf("reconcile %d: %v%s", i, err, forbiddenHint(err))
		}
		if w := watcher(t, ns, "run"); w != nil && watcherName == "" {
			watcherName = w.Name
			startWatcher(t, w, d.now)
		}
		if run := getRun(t, ns, "run"); isTerminalPhase(run.Status.Phase) {
			final = run
			break
		}
		d.playKubelet("run")
	}
	if final == nil {
		t.Fatalf("run did not finish: %s", summarise(getRun(t, ns, "run")))
	}
	fw := resultFor(final, "fault-watch", node)
	if fw == nil || fw.Phase != burninv1alpha1.RunPassed {
		t.Fatalf("fault-watch = %+v, want Passed: %s", fw, summarise(final))
	}
	if final.Status.Phase != burninv1alpha1.RunPassed {
		t.Errorf("run = %s, want Passed: %s", final.Status.Phase, summarise(final))
	}
	if len(fw.NotEvaluated) != 5 {
		t.Errorf("notEvaluated = %+v, want the five state gates", fw.NotEvaluated)
	}
}
