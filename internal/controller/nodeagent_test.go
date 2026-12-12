package controller

import (
	"context"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	burninv1alpha1 "github.com/baldwinSPC/glimmer-burnin/api/v1alpha1"
	"github.com/baldwinSPC/glimmer-burnin/pkg/nodeagent"
	"github.com/baldwinSPC/glimmer-burnin/pkg/runner"
)

var runStart = metav1.NewTime(time.Date(2026, 12, 12, 9, 30, 0, 500, time.UTC))

func nodeAgentPod(t *testing.T, na *burninv1alpha1.NodeAgentSpec) *corev1.Pod {
	t.Helper()
	spec := burninv1alpha1.BurnInTestSpec{
		Kind: burninv1alpha1.KindCustom, DurationSeconds: 5,
		Runner: &burninv1alpha1.RunnerSpec{Image: "registry.invalid/r:v1"},
	}
	pod, err := podForTest(newRun("r", "p", "n1"), 0, 2, "soak", &spec, nil, "n1", nil, burninv1alpha1.TargetSelector{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	withNodeAgent(pod, na, "soak", 2, &runStart)
	return pod
}

// Unset, nothing changes: no sidecar, no host mount.
func TestNoNodeAgentLeavesTheRunnerPodAlone(t *testing.T) {
	pod := nodeAgentPod(t, nil)
	if hasNodeAgentSidecar(pod) || len(pod.Spec.InitContainers) != 0 {
		t.Errorf("init containers = %+v, want none", pod.Spec.InitContainers)
	}
	for _, v := range pod.Spec.Volumes {
		if v.HostPath != nil {
			t.Errorf("host path volume %s added with no nodeAgent", v.Name)
		}
	}
}

// The sidecar holds exactly what reading the socket needs and nothing else,
// and the runner container is given none of it.
func TestNodeAgentSidecarHoldsOnlyTheSocketGrant(t *testing.T) {
	pod := nodeAgentPod(t, &burninv1alpha1.NodeAgentSpec{Image: "ghcr.io/x/operator:v1", SocketGroup: 2001})
	if n := len(pod.Spec.InitContainers); n != 1 {
		t.Fatalf("init containers = %d, want the sidecar", n)
	}
	c := pod.Spec.InitContainers[0]
	if c.Name != nodeAgentContainer || c.Image != "ghcr.io/x/operator:v1" {
		t.Errorf("sidecar = %s %s", c.Name, c.Image)
	}
	if c.RestartPolicy == nil || *c.RestartPolicy != corev1.ContainerRestartPolicyAlways {
		t.Error("not a native sidecar: it would block the runner from starting")
	}
	args := strings.Join(c.Command, " ")
	for _, want := range []string{"/burnin agent window", "--socket=/run/glimmer-burnin/agent.sock", "--test=soak", "--attempt=2", "--since=2026-12-12T09:30:00Z"} {
		if !strings.Contains(args, want) {
			t.Errorf("command %q lacks %q", args, want)
		}
	}
	sc := c.SecurityContext
	if sc == nil || sc.RunAsUser == nil || *sc.RunAsUser == 0 || sc.RunAsGroup == nil || *sc.RunAsGroup != 2001 ||
		sc.Privileged == nil || *sc.Privileged || sc.AllowPrivilegeEscalation == nil || *sc.AllowPrivilegeEscalation ||
		sc.ReadOnlyRootFilesystem == nil || !*sc.ReadOnlyRootFilesystem ||
		sc.Capabilities == nil || len(sc.Capabilities.Add) != 0 || len(sc.Capabilities.Drop) != 1 {
		t.Errorf("sidecar security context = %+v", sc)
	}
	if len(c.VolumeMounts) != 1 || !c.VolumeMounts[0].ReadOnly || c.VolumeMounts[0].MountPath != "/run/glimmer-burnin" {
		t.Errorf("sidecar mounts = %+v, want the socket directory only, read-only", c.VolumeMounts)
	}
	var vol *corev1.Volume
	for i := range pod.Spec.Volumes {
		if pod.Spec.Volumes[i].Name == c.VolumeMounts[0].Name {
			vol = &pod.Spec.Volumes[i]
		}
	}
	if vol == nil || vol.HostPath == nil || vol.HostPath.Path != "/run/glimmer-burnin" ||
		vol.HostPath.Type == nil || *vol.HostPath.Type != corev1.HostPathDirectoryOrCreate {
		t.Errorf("socket volume = %+v", vol)
	}
	runnerC := pod.Spec.Containers[0]
	for _, m := range runnerC.VolumeMounts {
		if m.Name == nodeAgentVolume {
			t.Error("the runner container mounts the agent socket")
		}
	}
	if len(pod.Spec.SecurityContext.SupplementalGroups) != 0 {
		t.Errorf("pod-wide supplemental groups %v: the runner would get the socket group", pod.Spec.SecurityContext.SupplementalGroups)
	}
}

// A run that has not recorded its start passes none, and the agent then
// omits nodeUncleanStops rather than counting from an unknown point.
func TestNodeAgentSidecarWithNoRunStartAsksForNoBootEvidence(t *testing.T) {
	pod := nodeAgentPod(t, nil)
	withNodeAgent(pod, &burninv1alpha1.NodeAgentSpec{Image: "img"}, "soak", 2, nil)
	if args := strings.Join(pod.Spec.InitContainers[0].Command, " "); strings.Contains(args, "--since") {
		t.Errorf("command %q passes a run start the run does not have", args)
	}
}

func finishedWithWindow(pod *corev1.Pod, msg string, restarts int32, runnerStart time.Time) *corev1.Pod {
	pod = pod.DeepCopy()
	pod.Status.Phase = corev1.PodSucceeded
	pod.Status.ContainerStatuses = []corev1.ContainerStatus{{Name: "runner", State: corev1.ContainerState{
		Terminated: &corev1.ContainerStateTerminated{StartedAt: metav1.NewTime(runnerStart)},
	}}}
	pod.Status.InitContainerStatuses = []corev1.ContainerStatus{{Name: nodeAgentContainer, RestartCount: restarts,
		State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{Message: msg}}}}
	return pod
}

// The node* metrics reach the result under the same rules as `burnin run`;
// anything that cannot show the window covered the runner merges nothing.
func TestNodeAgentWindowMergesOnlyAWindowThatCoveredTheRunner(t *testing.T) {
	base := nodeAgentPod(t, &burninv1alpha1.NodeAgentSpec{Image: "img", SocketGroup: 2001})
	start := time.Date(2026, 12, 12, 10, 0, 0, 0, time.UTC)
	good := string(nodeagent.EncodeTermination(nodeagent.Termination{
		Opened: start.Add(300 * time.Millisecond), Samples: 60,
		Metrics: map[string]string{
			"nodeEdacCorrectedErrors": "3", "nodeNvmeTempC": "n/a", "nodeCpuPackageTempC": "71",
			// The node locked up earlier in the run and came back.
			"nodeUncleanStops": "1",
			// Not a node metric: a forged or confused message cannot inject it.
			"tflops": "999",
		},
	}))
	runnerSaid := runner.Result{Verdict: runner.VerdictPass, Metrics: map[string]string{"tflops": "100", "nodeCpuPackageTempC": "65"}}

	got := mergeNodeAgentWindow(context.Background(), finishedWithWindow(base, good, 0, start), runnerSaid)
	if got.Metrics["nodeEdacCorrectedErrors"] != "3" {
		t.Errorf("nodeEdacCorrectedErrors = %q, want 3", got.Metrics["nodeEdacCorrectedErrors"])
	}
	if got.Metrics["nodeUncleanStops"] != "1" {
		t.Errorf("nodeUncleanStops = %q, want the agent's count of 1", got.Metrics["nodeUncleanStops"])
	}
	if _, ok := got.Metrics["nodeNvmeTempC"]; ok || !got.Unmeasurable["nodeNvmeTempC"] {
		t.Errorf("n/a merged as %q (unmeasurable=%v), want unmeasurable and no value", got.Metrics["nodeNvmeTempC"], got.Unmeasurable["nodeNvmeTempC"])
	}
	if got.Metrics["tflops"] != "100" || got.Metrics["nodeCpuPackageTempC"] != "65" {
		t.Errorf("the runner's own values were overwritten: %v", got.Metrics)
	}
	if runnerSaid.Metrics["nodeEdacCorrectedErrors"] != "" {
		t.Error("the parsed result's map was mutated in place")
	}

	unavailable := string(nodeagent.EncodeTermination(nodeagent.Termination{Unavailable: "dial unix /run/glimmer-burnin/agent.sock: connect: no such file or directory"}))
	for name, pod := range map[string]*corev1.Pod{
		"agent unreachable":  finishedWithWindow(base, unavailable, 0, start),
		"no message":         finishedWithWindow(base, "", 0, start),
		"garbage message":    finishedWithWindow(base, "{", 0, start),
		"sidecar restarted":  finishedWithWindow(base, good, 1, start),
		"opened after start": finishedWithWindow(base, good, 0, start.Add(-2*time.Second)),
	} {
		got := mergeNodeAgentWindow(context.Background(), pod, runnerSaid)
		for k := range got.Metrics {
			if strings.HasPrefix(k, "node") && k != "nodeCpuPackageTempC" {
				t.Errorf("%s: %s merged; want every node* metric omitted", name, k)
			}
		}
		if len(got.Unmeasurable) != 0 {
			t.Errorf("%s: unmeasurable %v; want omitted, not declared", name, got.Unmeasurable)
		}
	}

	// A runner that reported nothing stays unmeasured.
	if got := mergeNodeAgentWindow(context.Background(), finishedWithWindow(base, good, 0, start), runner.Result{}); !got.ReportedNothing() {
		t.Errorf("node readings turned a silent runner into one that reported: %v", got.Metrics)
	}
	// A pod without the sidecar is never read, whatever its status says.
	plain := finishedWithWindow(nodeAgentPod(t, nil), good, 0, start)
	if got := mergeNodeAgentWindow(context.Background(), plain, runnerSaid); got.Metrics["nodeEdacCorrectedErrors"] != "" {
		t.Error("merged from a pod the operator gave no sidecar")
	}
}

// A window not merged says why on the result, so a failed-closed node* gate
// reads "truncated" or "agent unreachable", not only "metric missing".
func TestANodeAgentWindowNotMergedIsRecordedOnTheResult(t *testing.T) {
	base := nodeAgentPod(t, &burninv1alpha1.NodeAgentSpec{Image: "img", SocketGroup: 2001})
	start := time.Date(2026, 12, 12, 10, 0, 0, 0, time.UTC)
	truncated := string(nodeagent.EncodeTermination(nodeagent.Termination{Unavailable: nodeagent.TerminationTruncated}))
	got := mergeNodeAgentWindow(context.Background(), finishedWithWindow(base, truncated, 0, start),
		runner.Result{Verdict: runner.VerdictPass, Metrics: map[string]string{"tflops": "100"}, Message: "done"})
	if !strings.Contains(got.Message, "truncated") || !strings.HasPrefix(got.Message, "done [") {
		t.Errorf("message = %q, want the runner's own then the truncation", got.Message)
	}
	if _, ok := got.Metrics["nodeEdacCorrectedErrors"]; ok {
		t.Error("merged from a truncated window")
	}
}

// A spec that skipped CRD defaulting still gets the shipped socket group.
func TestNodeAgentSocketGroupDefaults(t *testing.T) {
	pod := nodeAgentPod(t, &burninv1alpha1.NodeAgentSpec{Image: "img"})
	if g := pod.Spec.InitContainers[0].SecurityContext.RunAsGroup; g == nil || *g != burninv1alpha1.DefaultNodeAgentSocketGroup {
		t.Errorf("runAsGroup = %v, want %d", g, burninv1alpha1.DefaultNodeAgentSocketGroup)
	}
}
