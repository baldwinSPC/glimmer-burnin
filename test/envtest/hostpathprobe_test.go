package envtest

import (
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"

	burninv1alpha1 "github.com/baldwinSPC/glimmer-burnin/api/v1alpha1"
)

// A scratch hostPath the runner's uid cannot write, against a real apiserver
// (#1137).
//
// fsGroup does not apply to hostPath, so a root-owned scratch directory used to
// make a disk-io pod Error deep inside the runner. The operator now puts an
// init step in the pod, as the runner's uid, that creates and removes one file
// there. What only this tier can see: that the apiserver admits the pod (init
// container, the same hostPath volume mounted twice, the restricted-profile
// security context) from the operator's own service account; that a directory
// the probe can write lets the runner run to a pass; and that one it cannot is
// an Error, naming the uid:gid, the directory and the fix, carrying no
// measurement, and not retried however much retry budget the run has.
func TestAnUnwritableScratchHostPathIsAClearErrorAndNotRetried(t *testing.T) {
	const probeSays = "/mnt/scratch: open /mnt/scratch/.burnin-write-probe-1: permission denied"
	cases := []struct {
		name         string
		probeFailure string
	}{
		{"a directory the runner can write", ""},
		{"a root-owned directory", probeSays},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ns := newNamespace(t)
			node := nodeName(t, "scratch")
			newNode(t, node)
			dir := corev1.HostPathDirectory
			rw := false
			disk := customTest(ns, "disk", func(bt *burninv1alpha1.BurnInTest) {
				bt.Spec.Kind = burninv1alpha1.KindDiskIO
				bt.Spec.Runner = &burninv1alpha1.RunnerSpec{
					HostPaths: []burninv1alpha1.HostPathMount{{Path: "/mnt/scratch", MountPath: "/mnt/scratch", ReadOnly: &rw, Type: &dir}},
					Env:       []corev1.EnvVar{{Name: "DISK_IO_PATH", Value: "/mnt/scratch"}},
				}
			})
			create(t, disk, profile(ns, "acceptance", nil, burninv1alpha1.ProfileTest{TestRef: "disk"}),
				runFor(ns, "run", "acceptance", []string{node}, func(r *burninv1alpha1.BurnInRun) {
					r.Spec.RetryOnErrorLimit = int32p(2)
				}))

			d := newDriver(t, ns)
			d.script("", script{stdout: "seqWriteMBps=1000\nDONE\n", probeFailure: tc.probeFailure})
			d.reconcilerOver(asShippedServiceAccount(t)).HostPathProbeImage = "registry.invalid/operator:v1"

			var probe *corev1.Container
			for i := 0; i < 40; i++ {
				if _, err := d.reconcile("run"); err != nil {
					t.Fatalf("reconcile %d: %v%s", i, err, forbiddenHint(err))
				}
				for _, p := range d.pods("run") {
					if len(p.Spec.InitContainers) > 0 && probe == nil {
						probe = p.Spec.InitContainers[0].DeepCopy()
					}
				}
				if isTerminalPhase(getRun(t, ns, "run").Status.Phase) {
					break
				}
				d.playKubelet("run")
			}
			final := getRun(t, ns, "run")
			if !isTerminalPhase(final.Status.Phase) {
				t.Fatalf("run did not finish: %s", summarise(final))
			}
			if probe == nil || probe.Name != "hostpath-probe" {
				t.Fatalf("no hostpath-probe init container on the runner pod: %+v", probe)
			}
			if probe.SecurityContext == nil || probe.SecurityContext.RunAsUser == nil || *probe.SecurityContext.RunAsUser != 65532 {
				t.Errorf("the probe must run as the runner's uid 65532, got %+v", probe.SecurityContext)
			}
			res := resultFor(final, "disk", node)
			if res == nil {
				t.Fatalf("no result: %s", summarise(final))
			}

			if tc.probeFailure == "" {
				if final.Status.Phase != burninv1alpha1.RunPassed {
					t.Fatalf("a writable directory: phase = %s, want Passed: %s", final.Status.Phase, summarise(final))
				}
				return
			}
			if final.Status.Phase != burninv1alpha1.RunError {
				t.Fatalf("phase = %s, want Error: %s", final.Status.Phase, summarise(final))
			}
			for _, want := range []string{"HostPathNotWritable", "65532:65532", "/mnt/scratch", "DISK_IO_PATH",
				"sudo chown 65532:65532 /mnt/scratch", "supplementalGroups", "permission denied"} {
				if !strings.Contains(res.Message, want) {
					t.Errorf("message %q does not contain %q", res.Message, want)
				}
			}
			if len(res.Metrics) != 0 {
				t.Errorf("an attempt that never started the runner reported metrics: %v", res.Metrics)
			}
			if len(res.Attempts) != 1 || res.ErrorRetries != 0 {
				t.Errorf("attempts = %d, errorRetries = %d, want one attempt and no retry spent on a configuration fault",
					len(res.Attempts), res.ErrorRetries)
			}
			if res.Attempts[0].ExitCode == nil || *res.Attempts[0].ExitCode == 0 {
				t.Errorf("attempt exit code = %v, want non-zero", res.Attempts[0].ExitCode)
			}
		})
	}
}
