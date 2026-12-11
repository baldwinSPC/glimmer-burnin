package controller

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"

	burninv1alpha1 "github.com/baldwinSPC/glimmer-burnin/api/v1alpha1"
	"github.com/baldwinSPC/glimmer-burnin/pkg/contract"
	"github.com/baldwinSPC/glimmer-burnin/pkg/runnerimages"
)

func hardenedPod(t *testing.T, spec *burninv1alpha1.BurnInTestSpec) *corev1.Pod {
	t.Helper()
	pod, err := podForTest(newRun("r", "p", "n1"), 0, 1, "t", spec, nil, "n1", "",
		burninv1alpha1.TargetSelector{}, nil)
	if err != nil {
		t.Fatalf("podForTest: %v", err)
	}
	return pod
}

// builtinKinds is every kind this project ships a runner for.
func builtinKinds() []contract.TestKind {
	var out []contract.TestKind
	for k := range runnerimages.All() {
		out = append(out, k)
	}
	for _, k := range runnerimages.WithoutDefault() {
		if k != contract.KindCustom {
			out = append(out, k)
		}
	}
	return out
}

// Every built-in kind has a row, and the table names no kind that is not one. A
// new kind that forgot its row would silently run with neither runAsNonRoot nor
// a read-only root — the custom-runner posture — which is a hardening loss
// nobody decided on.
func TestEveryBuiltinKindHasASecurityRow(t *testing.T) {
	known := map[contract.TestKind]bool{}
	for _, k := range builtinKinds() {
		known[k] = true
		row, ok := kindSecurityTable[k]
		if !ok {
			t.Errorf("kind %q has no row in kindSecurityTable", k)
			continue
		}
		if !row.readOnlyRoot && row.why == "" {
			t.Errorf("kind %q keeps a writable root without saying why", k)
		}
	}
	for k := range kindSecurityTable {
		if !known[k] {
			t.Errorf("kindSecurityTable has a row for %q, which is not a built-in kind", k)
		}
	}
	if _, ok := kindSecurityTable[contract.KindCustom]; ok {
		t.Error("KindCustom must not have a row: its image is the author's")
	}
}

// nonRoot is a claim about the IMAGES, and the images are in this repository:
// every runner Dockerfile for a nonRoot kind (and its -rocm sibling, which the
// samples point imagesByVendor at) must end on the non-root uid. Otherwise
// runAsNonRoot would make the kubelet refuse the project's own runner.
func TestNonRootKindsShipNonRootImages(t *testing.T) {
	root := filepath.Join("..", "..", "runners")
	for kind, row := range kindSecurityTable {
		if !row.nonRoot {
			continue
		}
		for _, dir := range []string{string(kind), string(kind) + "-rocm"} {
			data, err := os.ReadFile(filepath.Join(root, dir, "Dockerfile"))
			if err != nil {
				if dir == string(kind) {
					t.Errorf("kind %q is nonRoot but runners/%s/Dockerfile cannot be read: %v", kind, dir, err)
				}
				continue
			}
			last := ""
			for _, line := range strings.Split(string(data), "\n") {
				if f := strings.Fields(line); len(f) == 2 && f[0] == "USER" {
					last = f[1]
				}
			}
			if last != "65532:65532" && last != "65532" {
				t.Errorf("runners/%s/Dockerfile ends on USER %q; kind %q is marked nonRoot", dir, last, kind)
			}
		}
	}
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
			row := kindSecurityTable[kind]
			ro := sc.ReadOnlyRootFilesystem != nil && *sc.ReadOnlyRootFilesystem
			if ro != row.readOnlyRoot {
				t.Errorf("readOnlyRootFilesystem = %v, table says %v", ro, row.readOnlyRoot)
			}
			if got := hasScratch(pod); got != row.readOnlyRoot {
				t.Errorf("/tmp scratch emptyDir present = %v, want %v (only a read-only root needs one)", got, row.readOnlyRoot)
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
