package controller

import (
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	burninv1alpha1 "github.com/baldwinSPC/glimmer-burnin/api/v1alpha1"
	"github.com/baldwinSPC/glimmer-burnin/pkg/contract"
	"github.com/baldwinSPC/glimmer-burnin/pkg/runnerimages"
)

// devShm returns the size limit of the memory-backed emptyDir a pod mounts at
// /dev/shm, and whether it has one. It fails the test on a /dev/shm volume
// that is not memory-backed: a disk-backed one puts every intra-node message
// through the node's disk.
func devShm(t *testing.T, pod *corev1.Pod) (*resource.Quantity, bool) {
	t.Helper()
	var name string
	n := 0
	for _, m := range pod.Spec.Containers[0].VolumeMounts {
		if m.MountPath == "/dev/shm" {
			name = m.Name
			n++
		}
	}
	if n == 0 {
		return nil, false
	}
	if n > 1 {
		t.Fatalf("%d mounts at /dev/shm: an invalid pod", n)
	}
	for _, v := range pod.Spec.Volumes {
		if v.Name != name {
			continue
		}
		if v.EmptyDir == nil {
			return nil, false // the test's own mount, e.g. a hostPath
		}
		if v.EmptyDir.Medium != corev1.StorageMediumMemory {
			t.Fatalf("/dev/shm emptyDir medium = %q, want Memory", v.EmptyDir.Medium)
		}
		return v.EmptyDir.SizeLimit, true
	}
	t.Fatalf("mount %q at /dev/shm names no volume", name)
	return nil, false
}

// The runtime's 64 MB /dev/shm is too small for NCCL's SHM transport on a
// four-GPU node: communicator setup fails with "failed to extend
// /dev/shm/nccl-... No space left on device". Every kind the posture table
// marks SharedMemory gets a sized, memory-backed /dev/shm, and no other kind
// gets one.
func TestSharedMemoryKindsGetAMemoryBackedDevShm(t *testing.T) {
	want := resource.MustParse("8Gi")
	for _, kind := range builtinKinds() {
		t.Run(string(kind), func(t *testing.T) {
			pod := hardenedPod(t, &burninv1alpha1.BurnInTestSpec{
				Kind:   kind,
				Runner: &burninv1alpha1.RunnerSpec{Image: "example.invalid/r:v1"},
			})
			size, ok := devShm(t, pod)
			if table := runnerimages.PostureFor(kind).SharedMemory; ok != table {
				t.Fatalf("/dev/shm emptyDir present = %v, table says SharedMemory=%v", ok, table)
			}
			if ok && (size == nil || size.Cmp(want) != 0) {
				t.Errorf("/dev/shm sizeLimit = %v, want %s", size, want.String())
			}
		})
	}
	for _, kind := range []contract.TestKind{contract.KindNCCL, contract.KindHPLMxP} {
		if !runnerimages.PostureFor(kind).SharedMemory {
			t.Errorf("%s runs ranks over shared memory and must be marked SharedMemory", kind)
		}
	}
}

func TestSharedMemorySizeIsConfigurable(t *testing.T) {
	size := resource.MustParse("16Gi")

	t.Run("an nccl test sets its own size", func(t *testing.T) {
		pod := hardenedPod(t, &burninv1alpha1.BurnInTestSpec{Kind: contract.KindNCCL,
			Runner: &burninv1alpha1.RunnerSpec{Image: "x:1", SharedMemorySize: &size}})
		if got, ok := devShm(t, pod); !ok || got.Cmp(size) != 0 {
			t.Errorf("/dev/shm = %v (present %v), want 16Gi", got, ok)
		}
	})

	t.Run("a custom kind asks for one", func(t *testing.T) {
		pod := hardenedPod(t, &burninv1alpha1.BurnInTestSpec{Kind: burninv1alpha1.KindCustom,
			Runner: &burninv1alpha1.RunnerSpec{Image: "x:1", SharedMemorySize: &size}})
		if got, ok := devShm(t, pod); !ok || got.Cmp(size) != 0 {
			t.Errorf("/dev/shm = %v (present %v), want 16Gi", got, ok)
		}
	})

	t.Run("a custom kind that does not ask gets none", func(t *testing.T) {
		pod := hardenedPod(t, &burninv1alpha1.BurnInTestSpec{Kind: burninv1alpha1.KindCustom,
			Runner: &burninv1alpha1.RunnerSpec{Image: "x:1"}})
		if _, ok := devShm(t, pod); ok {
			t.Error("a custom kind got a /dev/shm it did not ask for")
		}
	})

	t.Run("a declared /dev/shm mount is kept", func(t *testing.T) {
		pod := hardenedPod(t, &burninv1alpha1.BurnInTestSpec{Kind: contract.KindNCCL,
			Runner: &burninv1alpha1.RunnerSpec{Image: "x:1", HostPaths: []burninv1alpha1.HostPathMount{{
				Path: "/dev/shm", MountPath: "/dev/shm"}}}})
		if _, ok := devShm(t, pod); ok {
			t.Error("emptyDir added beside a declared /dev/shm mount")
		}
	})

	t.Run("no host IPC", func(t *testing.T) {
		pod := hardenedPod(t, &burninv1alpha1.BurnInTestSpec{Kind: contract.KindNCCL,
			Runner: &burninv1alpha1.RunnerSpec{Image: "x:1"}})
		if pod.Spec.HostIPC {
			t.Error("hostIPC set: a sized /dev/shm is all the runner needs")
		}
	})
}

func TestNonPositiveSharedMemorySizeIsRefusedAtPlanTime(t *testing.T) {
	zero := resource.MustParse("0")
	bt := &burninv1alpha1.BurnInTest{
		ObjectMeta: metav1.ObjectMeta{Namespace: "burnin", Name: "nccl-node"},
		Spec: burninv1alpha1.BurnInTestSpec{
			Kind:   burninv1alpha1.KindNCCL,
			Scope:  burninv1alpha1.ScopeNode,
			Runner: &burninv1alpha1.RunnerSpec{Image: "example.invalid/nccl:v1", SharedMemorySize: &zero},
		},
	}
	h := newHarness(t, gb10Node("n1"), bt,
		profile("acceptance", nil, false, testRef("nccl-node")),
		newRun("run1", "acceptance", "n1"))
	h.reconcileUntilSettled("run1")
	if pods := h.allPods("run1"); len(pods) != 0 {
		t.Fatalf("%d pods created for a refused plan", len(pods))
	}
	run := h.run("run1")
	if run.Status.Phase != burninv1alpha1.RunError {
		t.Fatalf("phase = %q, want Error", run.Status.Phase)
	}
	if msg := run.Status.Results[0].Message; !strings.Contains(msg, "sharedMemorySize") {
		t.Errorf("message = %q, want it to name sharedMemorySize", msg)
	}
	h.assertNoStrandedCordons()
}

// A memory limit below the /dev/shm it must hold would OOM the pod mid-run, so
// it is refused at plan time with both values named, and no pod is created.
func TestMemoryLimitBelowSharedMemoryIsRefusedAtPlanTime(t *testing.T) {
	bt := &burninv1alpha1.BurnInTest{
		ObjectMeta: metav1.ObjectMeta{Namespace: "burnin", Name: "nccl-node"},
		Spec: burninv1alpha1.BurnInTestSpec{
			Kind:   burninv1alpha1.KindNCCL,
			Scope:  burninv1alpha1.ScopeNode,
			Runner: &burninv1alpha1.RunnerSpec{Image: "example.invalid/nccl:v1"},
			Resources: corev1.ResourceRequirements{Limits: corev1.ResourceList{
				corev1.ResourceMemory: resource.MustParse("6Gi")}},
		},
	}
	h := newHarness(t, gb10Node("n1"), bt,
		profile("acceptance", nil, false, testRef("nccl-node")),
		newRun("run1", "acceptance", "n1"))
	h.reconcileUntilSettled("run1")
	if pods := h.allPods("run1"); len(pods) != 0 {
		t.Fatalf("%d pods created for a refused plan", len(pods))
	}
	run := h.run("run1")
	if run.Status.Phase != burninv1alpha1.RunError {
		t.Fatalf("phase = %q, want Error", run.Status.Phase)
	}
	msg := run.Status.Results[0].Message
	for _, want := range []string{"6Gi", "8Gi", "memory limit"} {
		if !strings.Contains(msg, want) {
			t.Errorf("message = %q, want it to name %s", msg, want)
		}
	}
	h.assertNoStrandedCordons()
}

// Through the reconciler, not podForTest alone: the pods the operator actually
// creates for a Node-scope nccl and hpl-mxp test, and for every rank of a
// Group-scope nccl test, carry the /dev/shm emptyDir.
func TestReconciledSharedMemoryPodsCarryDevShm(t *testing.T) {
	node := func(name string, kind burninv1alpha1.TestKind) *burninv1alpha1.BurnInTest {
		return &burninv1alpha1.BurnInTest{
			ObjectMeta: metav1.ObjectMeta{Namespace: "burnin", Name: name},
			Spec: burninv1alpha1.BurnInTestSpec{
				Kind:   kind,
				Scope:  burninv1alpha1.ScopeNode,
				Runner: &burninv1alpha1.RunnerSpec{Image: "example.invalid/" + name + ":v1"},
			},
		}
	}
	for _, tc := range []struct {
		name string
		test *burninv1alpha1.BurnInTest
		run  *burninv1alpha1.BurnInRun
		pods int
	}{
		{"nccl node", node("nccl-node", burninv1alpha1.KindNCCL), newRun("run1", "acceptance", "n1"), 1},
		{"hpl-mxp node", node("hpl", burninv1alpha1.KindHPLMxP), newRun("run1", "acceptance", "n1"), 1},
		{"nccl group", groupTest("nccl-group"), groupRun("run1", "acceptance", "n1", "n2"), 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t, gb10Node("n1"), gb10Node("n2"), tc.test,
				profile("acceptance", nil, false, testRef(tc.test.Name)), tc.run)
			if tc.test.Spec.Scope == burninv1alpha1.ScopeGroup {
				h.startGroup("run1", tc.pods)
			}
			pods := reconcileUntilPods(h, "run1", tc.pods)
			if len(pods) != tc.pods {
				t.Fatalf("pods = %d, want %d", len(pods), tc.pods)
			}
			for _, pod := range pods {
				if size, ok := devShm(t, pod); !ok || size.Cmp(resource.MustParse("8Gi")) != 0 {
					t.Errorf("%s: /dev/shm = %v (present %v), want an 8Gi memory-backed emptyDir", pod.Name, size, ok)
				}
			}
		})
	}
}
