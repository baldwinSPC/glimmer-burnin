package controller

import (
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"

	burninv1alpha1 "github.com/baldwinSPC/glimmer-burnin/api/v1alpha1"
	"github.com/baldwinSPC/glimmer-burnin/pkg/runnerimages"
)

// The default security posture of every pod this operator builds.
//
// Before this file a runner pod got a SecurityContext only when its test asked
// for a privilege, so the ABSENCE of a request meant "whatever the runtime and
// the namespace's admission defaults hand out": the runtime's default
// capability set, privilege escalation allowed, a writable root, and the
// namespace's service-account token mounted into a container running somebody
// else's vendor tool. None of that is anything a burn-in runner needs.
//
// The rule now is that every grant is NAMED in the BurnInTest and everything
// else is withheld:
//
//   - seccompProfile RuntimeDefault, pod-wide, so it covers Prepare's
//     initContainers too;
//   - automountServiceAccountToken false: no runner talks to the apiserver —
//     the runner contract is an exit code and stdout — so a token in the pod is
//     a credential nothing uses and anything could steal;
//   - capabilities drop ALL, then add exactly spec.runner.capabilities;
//   - allowPrivilegeEscalation false, unless the test is privileged (the
//     apiserver rejects the combination, and a privileged container has every
//     privilege anyway);
//   - readOnlyRootFilesystem and runAsNonRoot where the KIND's runner is known
//     to allow them — see runnerimages.PostureFor, which is the only place
//     that knowledge lives.

// The per-kind half — readOnlyRoot and runAsNonRoot — is
// runnerimages.PostureFor, shared with `burnin run` so both dispatchers confine
// a runner the same way.

// scratchVolumeName is the emptyDir a read-only-root runner gets at /tmp.
const scratchVolumeName = "scratch-tmp"

// scratchMountPath is where it is mounted.
const scratchMountPath = runnerimages.ScratchPath

// pullsEscalation reports whether a container cannot be given
// allowPrivilegeEscalation: false. The apiserver rejects that setting beside
// privileged: true or an added CAP_SYS_ADMIN, and either already grants more
// than escalation would.
func pullsEscalation(privileged bool, adds []corev1.Capability) bool {
	if privileged {
		return true
	}
	for _, c := range adds {
		if c == "SYS_ADMIN" || c == "CAP_SYS_ADMIN" {
			return true
		}
	}
	return false
}

// runnerSecurityContext builds the runner container's SecurityContext. It is
// never nil.
//
// readOnlyRoot is returned separately because it decides a volume as well: a
// read-only root needs the /tmp scratch emptyDir, which the caller attaches.
func runnerSecurityContext(kind burninv1alpha1.TestKind, runner *burninv1alpha1.RunnerSpec) (sc *corev1.SecurityContext, readOnlyRoot bool) {
	row := runnerimages.PostureFor(kind)
	sc = &corev1.SecurityContext{
		Capabilities: &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}},
	}
	privileged := false
	if runner != nil {
		privileged = runner.Privileged
		if privileged {
			t := true
			sc.Privileged = &t
		}
		// #302: the narrower alternative to Privileged for the one grant that
		// keeps needing exactly one capability rather than the whole
		// device-cgroup. refuseCapabilitiesWithoutRunAsUserZero (plan.go)
		// already refused this at plan time if RunAsUser is not 0, so by the
		// time a pod is built here the combination is known to mean something
		// rather than silently doing nothing. Added AFTER drop ALL, so these are
		// the only capabilities the container holds.
		for _, c := range runner.Capabilities {
			sc.Capabilities.Add = append(sc.Capabilities.Add, corev1.Capability(c))
		}
	}
	if !pullsEscalation(privileged, sc.Capabilities.Add) {
		f := false
		sc.AllowPrivilegeEscalation = &f
	}

	// Separate from Privileged, because Linux drops the effective capability
	// set when a process switches away from root: a privileged container
	// running as a non-root uid does NOT hold CAP_SYSLOG, which is what reading
	// /dev/kmsg needs wherever kernel.dmesg_restrict=1. Granting one and
	// assuming the other is issue #134.
	if runner != nil && runner.RunAsUser != nil {
		uid := *runner.RunAsUser
		sc.RunAsUser = &uid
		// RunAsNonRoot defaults on some clusters via PodSecurity or a mutating
		// admission policy, and it REFUSES a pod whose uid is 0 — with an error
		// about the image, not about this field. Saying so explicitly makes the
		// intent legible and the failure legible if a policy still refuses it.
		nonRoot := uid != 0
		sc.RunAsNonRoot = &nonRoot
	} else if row.NonRoot {
		t := true
		sc.RunAsNonRoot = &t
	}

	if row.ReadOnlyRoot {
		t := true
		sc.ReadOnlyRootFilesystem = &t
	}
	return sc, row.ReadOnlyRoot
}

// prepareResources are a Prepare initContainer's requests and limits.
//
// A copy is a small, bounded job, and before these it had no requests or
// limits at all, which a namespace with a LimitRange or a ResourceQuota can
// refuse outright. Small requests keep it from moving the pod's effective
// request (the max of any initContainer and the sum of the runners); the
// memory limit is generous because a copy's page cache is charged to it, and a
// copy killed by its limit is an Error that reads as a missing tool. No
// accelerator and no ephemeral-storage limit: the copy lands in an emptyDir,
// which the pod's own storage accounting already covers.
func prepareResources() corev1.ResourceRequirements {
	return corev1.ResourceRequirements{
		Requests: corev1.ResourceList{
			corev1.ResourceCPU:    resource.MustParse("100m"),
			corev1.ResourceMemory: resource.MustParse("64Mi"),
		},
		Limits: corev1.ResourceList{
			corev1.ResourceCPU:    resource.MustParse("1"),
			corev1.ResourceMemory: resource.MustParse("512Mi"),
		},
	}
}

// prepareSecurityContext is the SecurityContext of a Prepare initContainer.
//
// The step runs prepareCopyScript out of a vendor image into an emptyDir, so it
// needs no capability, no escalation and no writable root. The uid is left to
// the image: the copy has to be able to read whatever the image's own owner
// can, and the image is the site's, not this project's.
func prepareSecurityContext() *corev1.SecurityContext {
	f, t := false, true
	return &corev1.SecurityContext{
		AllowPrivilegeEscalation: &f,
		Capabilities:             &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}},
		ReadOnlyRootFilesystem:   &t,
	}
}

// scratchVolume returns the /tmp emptyDir for a read-only-root runner, or
// nothing when the test already mounts something at /tmp itself — two mounts
// at one path is an invalid pod, and the author's mount is the one that was
// asked for.
func scratchVolume(mounts []corev1.VolumeMount) ([]corev1.Volume, []corev1.VolumeMount) {
	for _, m := range mounts {
		if m.MountPath == scratchMountPath {
			return nil, nil
		}
	}
	return []corev1.Volume{{
			Name:         scratchVolumeName,
			VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}},
		}}, []corev1.VolumeMount{{
			Name:      scratchVolumeName,
			MountPath: scratchMountPath,
		}}
}

// sharedMemoryVolumeName is the memory-backed emptyDir a SharedMemory runner
// gets at /dev/shm.
const sharedMemoryVolumeName = "dev-shm"

// sharedMemoryVolume returns the /dev/shm emptyDir for a test whose runner
// passes data between ranks through shared memory, sized by
// runnerimages.SharedMemorySize, the table `burnin run` reads for
// `--shm-size`. Without it the container gets its sandbox's 64 MB, and NCCL's
// SHM transport fails communicator setup on a four-GPU node. Medium Memory,
// because a disk-backed /dev/shm would put every intra-node message through
// the node's disk. Nothing when the test asks for none, or already mounts
// something at /dev/shm itself.
func sharedMemoryVolume(spec *burninv1alpha1.BurnInTestSpec, mounts []corev1.VolumeMount) ([]corev1.Volume, []corev1.VolumeMount) {
	size := runnerimages.SharedMemorySize(spec)
	if size <= 0 {
		return nil, nil
	}
	for _, m := range mounts {
		if m.MountPath == runnerimages.SharedMemoryPath {
			return nil, nil
		}
	}
	limit := resource.NewQuantity(size, resource.BinarySI)
	return []corev1.Volume{{
			Name: sharedMemoryVolumeName,
			VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{
				Medium:    corev1.StorageMediumMemory,
				SizeLimit: limit,
			}},
		}}, []corev1.VolumeMount{{
			Name:      sharedMemoryVolumeName,
			MountPath: runnerimages.SharedMemoryPath,
		}}
}

// podSecurityContext is the pod-level SecurityContext. It is never nil:
// seccomp is pod-wide so it reaches Prepare's initContainers too.
func podSecurityContext(runner *burninv1alpha1.RunnerSpec) *corev1.PodSecurityContext {
	psc := &corev1.PodSecurityContext{
		SeccompProfile: &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault},
	}
	// #535: membership of a host device's own group, the least-privilege way
	// to open a group-only device node such as AMD's /dev/kfd. Pod-level
	// because that is where Kubernetes puts it, which also covers Prepare's
	// initContainers.
	if runner != nil && len(runner.SupplementalGroups) > 0 {
		psc.SupplementalGroups = append([]int64(nil), runner.SupplementalGroups...)
	}
	return psc
}
