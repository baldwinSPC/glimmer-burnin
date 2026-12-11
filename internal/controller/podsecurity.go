package controller

import (
	corev1 "k8s.io/api/core/v1"

	burninv1alpha1 "github.com/baldwinSPC/glimmer-burnin/api/v1alpha1"
	"github.com/baldwinSPC/glimmer-burnin/pkg/contract"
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
//     to allow them — see kindSecurityTable, which is the only place that
//     knowledge lives.

// kindSecurity is what this project knows about one kind's runner image.
type kindSecurity struct {
	// readOnlyRoot: the runner writes nothing outside /tmp, which it gets as an
	// emptyDir. False means "not shown to be safe", never "shown to be unsafe".
	readOnlyRoot bool
	// nonRoot: every image this project publishes for the kind runs as the
	// non-root uid 65532, so the kubelet may refuse one that does not.
	nonRoot bool
	// why is the reason for a false readOnlyRoot, for the reader of the table.
	why string
}

// gpuRuntime is the reason shared by every kind whose runner loads a vendor GPU
// runtime or drives a vendor tool this project does not build.
//
// Those write caches and scratch files under $HOME or next to themselves, and
// the failure mode of a write that is refused is the expensive one: dcgm-diag's
// nv-hostengine, refused a working file, reported a FAILED subtest about a
// healthy GPU (#304). Until a kind has run read-only on real hardware it keeps
// a writable root. Flip an entry only with that run in hand.
const gpuRuntime = "loads a vendor GPU runtime or tool that may write outside /tmp; not yet run read-only on hardware"

// kindSecurityTable is the per-kind hardening, one row per TestKind this
// project ships a runner for.
//
// A kind not listed here — KindCustom, or any unknown kind, which the API
// admits for custom runners — gets neither readOnlyRoot nor nonRoot: its image
// is the author's, and this operator cannot know what it needs.
//
// nonRoot is true on every row because every runner Dockerfile in runners/ ends
// on `USER 65532:65532`. An image OVERRIDE for a built-in kind must run as a
// non-root uid as well, or say spec.runner.runAsUser explicitly, which takes
// precedence over this table.
//
// readOnlyRoot is true only for the runners whose whole process tree this
// project builds and that were read for file writes: a Go or C++ binary, plus
// iperf3 (which makes its buffer file under /tmp) and stressapptest.
var kindSecurityTable = map[contract.TestKind]kindSecurity{
	contract.KindCPUBench:         {readOnlyRoot: true, nonRoot: true},
	contract.KindDiskIO:           {readOnlyRoot: true, nonRoot: true},
	contract.KindFingerprintProbe: {readOnlyRoot: true, nonRoot: true},
	contract.KindMemoryRetention:  {readOnlyRoot: true, nonRoot: true},
	contract.KindMemoryStress:     {readOnlyRoot: true, nonRoot: true},
	contract.KindTCPBaseline:      {readOnlyRoot: true, nonRoot: true},

	contract.KindHostHealth: {nonRoot: true, why: "execs the node's own vendor SMI tool, which this project does not ship"},
	contract.KindIBWriteBW:  {nonRoot: true, why: "perftest and rdma-core not yet run read-only on hardware"},
	contract.KindFabricSoak: {nonRoot: true, why: "perftest and rdma-core not yet run read-only on hardware"},

	contract.KindGPUBurn:      {nonRoot: true, why: gpuRuntime},
	contract.KindComputeSmoke: {nonRoot: true, why: gpuRuntime},
	contract.KindDCGMDiag:     {nonRoot: true, why: gpuRuntime},
	contract.KindXPUDiag:      {nonRoot: true, why: gpuRuntime},
	contract.KindThermalSoak:  {nonRoot: true, why: gpuRuntime},
	contract.KindPowerSwing:   {nonRoot: true, why: gpuRuntime},
	contract.KindNCCL:         {nonRoot: true, why: gpuRuntime},
	contract.KindGPUDirect:    {nonRoot: true, why: gpuRuntime},
	contract.KindMemoryBW:     {nonRoot: true, why: gpuRuntime},
	contract.KindClockProbe:   {nonRoot: true, why: gpuRuntime},
	contract.KindGemmSweep:    {nonRoot: true, why: gpuRuntime},
}

// scratchVolumeName is the emptyDir a read-only-root runner gets at /tmp.
const scratchVolumeName = "scratch-tmp"

// scratchMountPath is where it is mounted.
const scratchMountPath = "/tmp"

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
	row := kindSecurityTable[kind]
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
	} else if row.nonRoot {
		t := true
		sc.RunAsNonRoot = &t
	}

	if row.readOnlyRoot {
		t := true
		sc.ReadOnlyRootFilesystem = &t
	}
	return sc, row.readOnlyRoot
}

// prepareSecurityContext is the SecurityContext of a Prepare initContainer.
//
// The step runs `sh -c 'cp -a …'` out of a vendor image into an emptyDir, so it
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
