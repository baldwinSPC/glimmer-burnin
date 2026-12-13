//go:build e2e

package e2e

import (
	"context"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	burninv1alpha1 "github.com/baldwinSPC/glimmer-burnin/api/v1alpha1"
)

// TestTheHostPathProbeRefusesAnUnwritableScratchDirectory runs the hostpath-probe
// init container on a real kubelet.
//
// A disk-io test writes under DISK_IO_PATH, mounted from a writable hostPath,
// and fsGroup does not apply to hostPath volumes. So the operator puts an init
// step first in the pod, from its own image and as the runner's uid, that
// creates and removes one file there. envtest plays the kubelet; only here does
// a real one mount the directory, run /burnin from the operator image as uid
// 65532, and report the exit code and termination message the controller reads.
//
// Two runs, side by side on two workers:
//
//   - /usr/local on the kind node, root:root 0755: the probe cannot write it.
//     The run is an Error naming the uid and the directory, carries no
//     measurement, and spends none of its retry budget.
//   - /tmp on the kind node, 1777: the probe can, and the runner then runs.
//
// The probe only creates and removes its own file; neither directory is
// changed.
func TestTheHostPathProbeRefusesAnUnwritableScratchDirectory(t *testing.T) {
	workers := workerNodes(t)
	if len(workers) < 2 {
		t.Fatalf("need two workers, have %v", workers)
	}
	ns := newNamespace(t)
	dir := corev1.HostPathDirectory
	rw := false
	uid := int64(65532)
	diskTest := func(name, hostPath string, mutate func(*burninv1alpha1.BurnInTest)) *burninv1alpha1.BurnInTest {
		return shellTest(ns, name,
			`touch "$DISK_IO_PATH/e2e-$$" && rm "$DISK_IO_PATH/e2e-$$" && echo seqWriteMBps=1000`,
			func(bt *burninv1alpha1.BurnInTest) {
				bt.Spec.Kind = burninv1alpha1.KindDiskIO
				bt.Spec.DurationSeconds = 10
				bt.Spec.Runner.HostPaths = []burninv1alpha1.HostPathMount{
					{Path: hostPath, MountPath: "/scratch", ReadOnly: &rw, Type: &dir},
				}
				bt.Spec.Runner.Env = []corev1.EnvVar{{Name: "DISK_IO_PATH", Value: "/scratch"}}
				if mutate != nil {
					mutate(bt)
				}
			})
	}
	retries := func(r *burninv1alpha1.BurnInRun) { r.Spec.RetryOnErrorLimit = int32p(2) }

	create(t,
		// No runAsUser: the shipped disk-io posture (non-root, the image's uid
		// 65532) is what decides who the probe runs as.
		diskTest("unwritable", "/usr/local", nil),
		// busybox runs as root unless told otherwise; run it as the shipped
		// runner's uid so the probe and the runner are the same identity.
		diskTest("writable", "/tmp", func(bt *burninv1alpha1.BurnInTest) { bt.Spec.Runner.RunAsUser = &uid }),
		profileFor(ns, "unwritable", nil, "unwritable"),
		profileFor(ns, "writable", nil, "writable"),
		runFor(ns, "unwritable", "unwritable", []string{workers[0]}, retries),
		runFor(ns, "writable", "writable", []string{workers[1]}, retries),
	)

	bad := awaitTerminal(t, ns, "unwritable", 5*time.Minute)
	good := awaitTerminal(t, ns, "writable", 5*time.Minute)

	if bad.Status.Phase != burninv1alpha1.RunError {
		t.Errorf("unwritable: phase = %s, want Error: %s", bad.Status.Phase, summarise(bad))
	}
	if res := resultFor(bad, "unwritable", workers[0]); res == nil {
		t.Errorf("unwritable: no result: %s", summarise(bad))
	} else {
		for _, want := range []string{"HostPathNotWritable", "65532:65532", "/usr/local", "DISK_IO_PATH", "nothing was measured"} {
			if !strings.Contains(res.Message, want) {
				t.Errorf("unwritable: message %q does not contain %q", res.Message, want)
			}
		}
		if len(res.Metrics) != 0 {
			t.Errorf("unwritable: an attempt that never started the runner reported metrics: %v", res.Metrics)
		}
		if len(res.Attempts) != 1 || res.ErrorRetries != 0 {
			t.Errorf("unwritable: attempts = %d, errorRetries = %d; a configuration fault must not spend the retry budget",
				len(res.Attempts), res.ErrorRetries)
		}
	}
	assertProbeRanFromTheManagersImage(t, ns, "unwritable", false)

	if good.Status.Phase != burninv1alpha1.RunPassed {
		t.Errorf("writable: phase = %s, want Passed: %s", good.Status.Phase, summarise(good))
	}
	assertProbeRanFromTheManagersImage(t, ns, "writable", true)

	assertNoStrandedCordon(t, ns, "unwritable", workers[0])
	assertNoStrandedCordon(t, ns, "writable", workers[1])
}

// assertProbeRanFromTheManagersImage checks the run's pods carry the probe,
// first, from the image the manager itself runs (so the deployment's
// --hostpath-probe-image is wired), and that it ended as expected.
func assertProbeRanFromTheManagersImage(t *testing.T, ns, runName string, wantOK bool) {
	t.Helper()
	dep := managerDeployment(t)
	managerImage := dep.Spec.Template.Spec.Containers[0].Image
	var pods corev1.PodList
	if err := k8s.List(context.Background(), &pods, client.InNamespace(ns),
		client.MatchingLabels{"burnin.glimmer.ai/run": runName}); err != nil {
		t.Fatalf("%s: list pods: %v", runName, err)
	}
	if len(pods.Items) == 0 {
		t.Fatalf("%s: no runner pods left to inspect", runName)
	}
	for _, pod := range pods.Items {
		if len(pod.Spec.InitContainers) == 0 || pod.Spec.InitContainers[0].Name != "hostpath-probe" {
			t.Errorf("%s: pod %s has no hostpath-probe as its first init container", runName, pod.Name)
			continue
		}
		if got := pod.Spec.InitContainers[0].Image; got != managerImage {
			t.Errorf("%s: the probe ran %s but the manager runs %s; --hostpath-probe-image is not the manager's own image",
				runName, got, managerImage)
		}
		for _, cs := range pod.Status.InitContainerStatuses {
			if cs.Name != "hostpath-probe" {
				continue
			}
			term := cs.State.Terminated
			switch {
			case term == nil:
				t.Errorf("%s: pod %s: the probe never finished: %+v", runName, pod.Name, cs.State)
			case wantOK && term.ExitCode != 0:
				t.Errorf("%s: pod %s: the probe exited %d on a writable directory: %s", runName, pod.Name, term.ExitCode, term.Message)
			case !wantOK && term.ExitCode == 0:
				t.Errorf("%s: pod %s: the probe passed on a directory the runner's uid cannot write", runName, pod.Name)
			}
		}
	}
}
