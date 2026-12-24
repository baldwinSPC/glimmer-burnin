package controller

import (
	"slices"
	"testing"

	corev1 "k8s.io/api/core/v1"

	burninv1alpha1 "github.com/baldwinSPC/glimmer-burnin/api/v1alpha1"
	"github.com/baldwinSPC/glimmer-burnin/pkg/contract"
	"github.com/baldwinSPC/glimmer-burnin/pkg/runnerimages"
)

func hardenedPod(t *testing.T, spec *burninv1alpha1.BurnInTestSpec) *corev1.Pod {
	t.Helper()
	pod, err := podForTest(newRun("r", "p", "n1"), 0, 1, "t", spec, nil, "n1", nil,
		burninv1alpha1.TargetSelector{}, nil)
	if err != nil {
		t.Fatalf("podForTest: %v", err)
	}
	return pod
}

// builtinKinds is every kind this project ships a runner for.
func builtinKinds() []contract.TestKind {
	var out []contract.TestKind
	for k := range runnerimages.Postures() {
		out = append(out, k)
	}
	return out
}

// The default posture, for a built-in kind and a test that names no grant.
func TestRunnerPodsAreHardenedByDefault(t *testing.T) {
	for _, kind := range builtinKinds() {
		t.Run(string(kind), func(t *testing.T) {
			pod := hardenedPod(t, &burninv1alpha1.BurnInTestSpec{
				Kind:   kind,
				Runner: &burninv1alpha1.RunnerSpec{Image: "example.invalid/r:v1"},
			})
			assertBaseline(t, pod)
			sc := pod.Spec.Containers[0].SecurityContext
			if sc.RunAsNonRoot == nil || !*sc.RunAsNonRoot {
				t.Errorf("a built-in kind must run non-root: %+v", sc)
			}
			row := runnerimages.PostureFor(kind)
			ro := sc.ReadOnlyRootFilesystem != nil && *sc.ReadOnlyRootFilesystem
			if ro != row.ReadOnlyRoot {
				t.Errorf("readOnlyRootFilesystem = %v, table says %v", ro, row.ReadOnlyRoot)
			}
			if got := hasScratch(pod); got != row.ReadOnlyRoot {
				t.Errorf("/tmp scratch emptyDir present = %v, want %v (only a read-only root needs one)", got, row.ReadOnlyRoot)
			}
		})
	}
}

// A kind with no Runner block at all gets the same posture.
func TestRunnerPodsWithNoRunnerBlockAreHardened(t *testing.T) {
	pod := hardenedPod(t, &burninv1alpha1.BurnInTestSpec{Kind: contract.KindComputeSmoke})
	assertBaseline(t, pod)
}

// A custom runner's image is the author's: no uid or filesystem assumption, but
// everything that is not about the image still applies.
func TestCustomKindGetsNoImageAssumptions(t *testing.T) {
	pod := hardenedPod(t, &burninv1alpha1.BurnInTestSpec{
		Kind:   contract.KindCustom,
		Runner: &burninv1alpha1.RunnerSpec{Image: "busybox:1.37.0"},
	})
	assertBaseline(t, pod)
	sc := pod.Spec.Containers[0].SecurityContext
	if sc.RunAsNonRoot != nil || sc.ReadOnlyRootFilesystem != nil {
		t.Errorf("a custom runner got an image assumption: %+v", sc)
	}
	if hasScratch(pod) {
		t.Error("a custom runner got a /tmp scratch volume it did not need")
	}
}

// Drop ALL, then add exactly what the test names.
func TestCapabilitiesAreDropAllThenTheNamedOnes(t *testing.T) {
	pod := hardenedPod(t, &burninv1alpha1.BurnInTestSpec{
		Kind: contract.KindHostHealth,
		Runner: &burninv1alpha1.RunnerSpec{
			RunAsUser:    int64p(0),
			Capabilities: []burninv1alpha1.Capability{burninv1alpha1.CapabilitySYSLOG},
		},
	})
	sc := pod.Spec.Containers[0].SecurityContext
	if got := sc.Capabilities.Drop; len(got) != 1 || got[0] != "ALL" {
		t.Errorf("drop = %v, want [ALL]", got)
	}
	if got := sc.Capabilities.Add; len(got) != 1 || got[0] != "SYSLOG" {
		t.Errorf("add = %v, want exactly [SYSLOG]", got)
	}
	// An explicit uid outranks the table: runAsUser 0 says non-root is false.
	if sc.RunAsNonRoot == nil || *sc.RunAsNonRoot {
		t.Errorf("runAsUser: 0 must declare RunAsNonRoot=false over the kind's default: %+v", sc)
	}
	if sc.AllowPrivilegeEscalation == nil || *sc.AllowPrivilegeEscalation {
		t.Error("an added capability is no reason to allow escalation")
	}
}

// The apiserver rejects allowPrivilegeEscalation: false beside privileged:
// true, so a privileged test must not get it — every attempt would be refused.
func TestPrivilegedDoesNotSetAllowPrivilegeEscalation(t *testing.T) {
	pod := hardenedPod(t, &burninv1alpha1.BurnInTestSpec{
		Kind:   contract.KindHostHealth,
		Runner: &burninv1alpha1.RunnerSpec{Privileged: true},
	})
	sc := pod.Spec.Containers[0].SecurityContext
	if sc.AllowPrivilegeEscalation != nil {
		t.Errorf("privileged with allowPrivilegeEscalation set is an invalid pod: %+v", sc)
	}
	if sc.Privileged == nil || !*sc.Privileged {
		t.Error("privileged did not reach the container")
	}
	if pullsEscalation(false, []corev1.Capability{"SYS_ADMIN"}) != true {
		t.Error("CAP_SYS_ADMIN is rejected beside allowPrivilegeEscalation: false as well")
	}
}

// Prepare's initContainers get the same treatment, minus a uid: the image is
// the site's.
func TestPrepareContainersAreHardened(t *testing.T) {
	pod := hardenedPod(t, &burninv1alpha1.BurnInTestSpec{
		Kind: contract.KindDCGMDiag,
		Runner: &burninv1alpha1.RunnerSpec{Prepare: []burninv1alpha1.PrepareStep{{
			Image: "example.invalid/dcgm:v1", CopyFrom: "/usr", MountPath: "/usr/local/dcgm",
		}}},
	})
	if len(pod.Spec.InitContainers) != 1 {
		t.Fatalf("want one prepare initContainer, got %d", len(pod.Spec.InitContainers))
	}
	sc := pod.Spec.InitContainers[0].SecurityContext
	if sc == nil {
		t.Fatal("prepare initContainer has no SecurityContext")
	}
	if sc.AllowPrivilegeEscalation == nil || *sc.AllowPrivilegeEscalation {
		t.Error("prepare must not allow privilege escalation")
	}
	if sc.Capabilities == nil || len(sc.Capabilities.Drop) != 1 || sc.Capabilities.Drop[0] != "ALL" || len(sc.Capabilities.Add) != 0 {
		t.Errorf("prepare capabilities = %+v, want drop [ALL] and nothing added", sc.Capabilities)
	}
	if sc.ReadOnlyRootFilesystem == nil || !*sc.ReadOnlyRootFilesystem {
		t.Error("prepare writes only to its emptyDir; its root must be read-only")
	}
	if pod.Spec.SecurityContext.SeccompProfile == nil {
		t.Error("seccomp must be pod-wide so it reaches initContainers")
	}
	res := pod.Spec.InitContainers[0].Resources
	for _, name := range []corev1.ResourceName{corev1.ResourceCPU, corev1.ResourceMemory} {
		if _, ok := res.Requests[name]; !ok {
			t.Errorf("prepare has no %s request", name)
		}
		if _, ok := res.Limits[name]; !ok {
			t.Errorf("prepare has no %s limit", name)
		}
	}
	if len(res.Limits) != 2 {
		t.Errorf("prepare limits = %v; a copy needs no accelerator and no storage limit", res.Limits)
	}
}

// dcgm-diag's prepared tree keeps its libraries where the runner image does not
// look, so the pod names those directories, and the test's own value still wins.
func TestPreparedDCGMLibrariesAreOnTheLoadersPath(t *testing.T) {
	const want = "/usr/local/dcgm/lib:/usr/local/dcgm/lib/x86_64-linux-gnu:/usr/local/dcgm/lib/aarch64-linux-gnu:/usr/local/dcgm/lib64"
	dcgm := []burninv1alpha1.PrepareStep{{Image: "example.invalid/dcgm:v1", CopyFrom: "/usr", MountPath: "/usr/local/dcgm"}}
	for _, tc := range []struct {
		name  string
		kind  contract.TestKind
		steps []burninv1alpha1.PrepareStep
		env   []corev1.EnvVar
		want  []string
	}{
		{"prepared", contract.KindDCGMDiag, dcgm, nil, []string{want}},
		{"the test's own value is last", contract.KindDCGMDiag, dcgm,
			[]corev1.EnvVar{{Name: "LD_LIBRARY_PATH", Value: "/own"}}, []string{want, "/own"}},
		{"nothing prepared", contract.KindDCGMDiag, nil, nil, nil},
		{"prepared elsewhere", contract.KindDCGMDiag,
			[]burninv1alpha1.PrepareStep{{Image: "example.invalid/dcgm:v1", CopyFrom: "/usr", MountPath: "/opt/dcgm"}}, nil, nil},
		{"another kind", contract.KindCustom, dcgm, nil, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pod := hardenedPod(t, &burninv1alpha1.BurnInTestSpec{Kind: tc.kind, Runner: &burninv1alpha1.RunnerSpec{
				Image: "example.invalid/r:v1", Prepare: tc.steps, Env: tc.env,
			}})
			var got []string
			for _, e := range pod.Spec.Containers[0].Env {
				if e.Name == "LD_LIBRARY_PATH" {
					got = append(got, e.Value)
				}
			}
			if !slices.Equal(got, tc.want) {
				t.Errorf("LD_LIBRARY_PATH = %q, want %q", got, tc.want)
			}
		})
	}
}

// A test that mounts its own /tmp keeps it, and gets no second mount there.
func TestScratchDefersToADeclaredTmpMount(t *testing.T) {
	pod := hardenedPod(t, &burninv1alpha1.BurnInTestSpec{
		Kind: contract.KindDiskIO,
		Runner: &burninv1alpha1.RunnerSpec{HostPaths: []burninv1alpha1.HostPathMount{{
			Path: "/var/lib/burnin", MountPath: "/tmp",
		}}},
	})
	n := 0
	for _, m := range pod.Spec.Containers[0].VolumeMounts {
		if m.MountPath == "/tmp" {
			n++
		}
	}
	if n != 1 {
		t.Errorf("%d mounts at /tmp, want exactly the declared one", n)
	}
	if hasScratch(pod) {
		t.Error("scratch emptyDir added beside a declared /tmp mount")
	}
}

func assertBaseline(t *testing.T, pod *corev1.Pod) {
	t.Helper()
	if a := pod.Spec.AutomountServiceAccountToken; a == nil || *a {
		t.Error("automountServiceAccountToken must be false: no runner talks to the apiserver")
	}
	psc := pod.Spec.SecurityContext
	if psc == nil || psc.SeccompProfile == nil || psc.SeccompProfile.Type != corev1.SeccompProfileTypeRuntimeDefault {
		t.Errorf("pod seccomp must be RuntimeDefault: %+v", psc)
	}
	sc := pod.Spec.Containers[0].SecurityContext
	if sc == nil {
		t.Fatal("runner container has no SecurityContext")
	}
	if sc.AllowPrivilegeEscalation == nil || *sc.AllowPrivilegeEscalation {
		t.Error("allowPrivilegeEscalation must be false")
	}
	if sc.Capabilities == nil || len(sc.Capabilities.Drop) != 1 || sc.Capabilities.Drop[0] != "ALL" {
		t.Errorf("capabilities must drop ALL: %+v", sc.Capabilities)
	}
	if len(sc.Capabilities.Add) != 0 {
		t.Errorf("no capability was named, got %v", sc.Capabilities.Add)
	}
	if sc.Privileged != nil {
		t.Error("privileged set without being asked for")
	}
	for _, v := range pod.Spec.Volumes {
		if v.HostPath != nil {
			t.Errorf("a test naming no host path got hostPath volume %q", v.Name)
		}
	}
}

func hasScratch(pod *corev1.Pod) bool {
	for _, v := range pod.Spec.Volumes {
		if v.Name == scratchVolumeName && v.EmptyDir != nil {
			for _, m := range pod.Spec.Containers[0].VolumeMounts {
				if m.Name == scratchVolumeName && m.MountPath == scratchMountPath {
					return true
				}
			}
		}
	}
	return false
}
