package controller

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	burninv1alpha1 "github.com/baldwinSPC/glimmer-burnin/api/v1alpha1"
	"github.com/baldwinSPC/glimmer-burnin/pkg/contract"
	"github.com/baldwinSPC/glimmer-burnin/pkg/identity"
	burninplan "github.com/baldwinSPC/glimmer-burnin/pkg/plan"
	"github.com/baldwinSPC/glimmer-burnin/pkg/runnerimages"
)

// Pod labels used to find a run's pods and attribute them to a test/node/attempt.
// Each is a function because the label domain is set at start-up.
func labelRun() string  { return identity.Key("run") }
func labelTest() string { return identity.Key("test") }
func labelNode() string { return identity.Key("node") }

// labelAttempt carries the 1-based attempt index. It exists because a test
// no longer maps to one pod: RepeatCount and RetryOnErrorLimit both mint
// further executions on the same (test, node), and each one is its own pod
// with its own exit code and its own log. Without the label, `kubectl get
// pods -l burnin.glimmer.ai/test=soak` returns a pile of pods with no way
// to tell the third repeat from the retry that followed an error.
func labelAttempt() string { return identity.Key("attempt") }

// labelPairRole is "server" or "client" on the two pods of a Pair-scope
// execution, and is absent at Node scope. It is also the headless Service's
// selector discriminator, so it is what makes the rendezvous addressable.
func labelPairRole() string { return identity.Key("pair-role") }

// labelRank carries the 0-based rank on the pods of a Group-scope execution,
// and is absent at every other scope. It is not a selector — the rendezvous
// Service matches on (run, test, attempt) and addresses individual pods by
// hostname — it exists so that `kubectl get pods -l burnin.glimmer.ai/rank=0`
// finds the root of a collective without anybody decoding a name hash.
func labelRank() string { return identity.Key("rank") }

// defaultDurationSeconds bounds a test whose spec does not: an unbounded
// acceptance pod that hangs would wedge the whole run.
const defaultDurationSeconds int32 = 600

// defaultDeadlineGraceSeconds is added on top of the test's duration before the
// kubelet kills the pod, when the test does not set spec.deadlineGraceSeconds:
// image pull and container start are not the test's fault and must not eat its
// budget. It is pkg/plan's, so `burnin run` kills on the same schedule.
const defaultDeadlineGraceSeconds = burninplan.DefaultDeadlineGraceSeconds

// deadlineGraceSeconds is the grace one pod of this test gets beyond its
// execution duration: spec.deadlineGraceSeconds, or the default when unset.
// Every bound sized from a pod's life reads it from here, so the kubelet's
// deadline and the operator's own overdue check never disagree about a pod.
func deadlineGraceSeconds(spec *burninv1alpha1.BurnInTestSpec) int32 {
	return burninplan.DeadlineGraceSeconds(spec)
}

// rendezvousGraceSeconds is the extra kubelet deadline a pod gets for time it
// spends waiting for peers THIS OPERATOR has not created yet.
//
// EVERY rank of a group waits, which is why this is not scoped to the root. A
// collective makes no progress until the last rank joins, so rank 1 sits idle
// while ranks 2..N-1 are scheduled and pull their image, exactly as the root
// sits idle while all of them do. The root simply waits longest, because it is
// created first and the workers are not created until it reports Ready.
//
// Every second of that was charged against an activeDeadlineSeconds sized for
// ONE pod's start. On a cold 8-node cluster the root is killed part-way through
// a test that had barely begun, reported as "test exceeded its deadline and was
// killed" — a finding about hardware that was fine (issue #122).
//
// THE NUMBER IS NOT INVENTED, and that matters here more than its size: it is
// schedulingGracePeriod, which is already how long this operator waits for a pod
// to start before it gives up on it (podOverdue). The argument is exactly that
// symmetry — the kubelet must not kill the root for waiting out a window the
// operator itself considers a reasonable wait. Anything larger would be a
// tolerance nobody measured, which is the mistake #54 and #61 are about.
//
// The ordering it produces is deliberate. activeDeadlineSeconds runs from the
// pod's StartTime and podOverdue from its CreationTimestamp, and StartTime is
// never earlier, so with equal windows the OPERATOR gives up first — and its
// message names the ranks that did not finish, where the kubelet's says only
// that a deadline passed.
//
// A Pair server has the same shape with ONE peer, and is deliberately left
// alone: 120 s has been sufficient for it on real hardware (the Pair suite
// passed on two Sparks), so there is evidence it does not need this and none
// that it does. Widen it when that evidence exists, not by symmetry.
func rendezvousGraceSeconds(rv *rendezvous) int32 {
	if rv == nil || rv.scope != burninv1alpha1.ScopeGroup {
		return 0
	}
	return int32(schedulingGracePeriod / time.Second)
}

// podName derives the deterministic name for one ATTEMPT of a test on a node.
//
// Determinism is what makes reconciliation idempotent: a crashed controller
// finds the pod it already created instead of starting the test twice.
//
// Three things are part of the identity, and each one prevents a specific way
// of attributing an execution to the wrong thing:
//
//   - the run's UID, because delete-and-recreate of a same-name run must NOT
//     adopt the previous run's pods, or the new run would record the old
//     execution's evidence as its own verdict without touching the hardware;
//   - the test index and node, the coordinates of the execution;
//   - the attempt, because repeats and error-retries run the same test on the
//     same node again. Without it the second attempt would find the first
//     attempt's terminated pod, re-harvest its exit code, and "confirm" a
//     result the hardware never produced a second time.
//
// The hash keeps the name valid regardless of test/node name length.
func podName(run *burninv1alpha1.BurnInRun, testIndex int, node string, attempt int32) string {
	return podNameForRole(run, testIndex, node, attempt, "")
}

// podNameForRole is podName with a Pair-scope role folded in.
//
// A Pair execution is two pods, and they already differ in the hash because the
// node is part of it — but a name that differs only in eight hex characters
// tells an operator staring at `kubectl get pods` nothing about which end of
// the link they are looking at. The role goes into the READABLE part for that
// reason, and into the hash so the two identities are independent by
// construction rather than by the accident that the nodes happened to differ.
//
// An empty role reproduces the Node-scope name byte for byte, deliberately: a
// run that is in flight when the operator is upgraded must keep finding the
// pods it already created, not decide they are missing and start the test again
// on hardware that is already being burned.
func podNameForRole(run *burninv1alpha1.BurnInRun, testIndex int, node string, attempt int32, role string) string {
	seed := string(run.UID) + "\x00" + run.Name + "\x00" +
		strconv.Itoa(testIndex) + "\x00" + node + "\x00" + strconv.Itoa(int(attempt))
	readable := ""
	if role != "" {
		seed += "\x00" + role
		readable = "-" + role
	}
	h := sha256.Sum256([]byte(seed))
	return fmt.Sprintf("%s-t%d-a%d%s-%s", truncate(run.Name, 36), testIndex, attempt, readable, hex.EncodeToString(h[:podNameHashBytes(run)]))
}

// podNameSchemeAnnotation records that a run's pod names carry a 64-bit hash
// rather than a 32-bit one — issue #627.
//
// Every execution of a run with the same test index and attempt differs ONLY in
// the hash, so 32 bits was the whole of the uniqueness between nodes, and a
// collision handed one node's pod to another node's execution. The width is
// chosen when the plan is pinned and read from the run thereafter, because a
// run in flight across an operator upgrade must keep finding the pods it
// already created: changing the width under it would look exactly like every
// pod vanishing at once.
func podNameSchemeAnnotation() string { return identity.Key("pod-name-scheme") }

// podNameSchemeWide is the only value podNameSchemeAnnotation() takes.
const podNameSchemeWide = "hash64"

// podNameHashBytes is how many bytes of the identity hash a pod name carries:
// eight for a run pinned by this version, four for one pinned before.
func podNameHashBytes(run *burninv1alpha1.BurnInRun) int {
	if run.Annotations[podNameSchemeAnnotation()] == podNameSchemeWide {
		return 8
	}
	return 4
}

// rendezvousServiceName is the headless Service one multi-pod attempt
// rendezvous through, and therefore also the DNS subdomain of all its pods.
//
// It is per (run, test, attempt), not per test: a retry mints new pods, and a
// Service whose selector could still match the previous attempt's pod would let
// a member resolve a peer that is already dead. It carries the run UID in its
// hash for the same reason pod names do — a deleted-and-recreated run of the
// same name must not adopt the previous incarnation's rendezvous.
//
// The "pair" literal in the seed is HISTORICAL and must not be tidied: changing
// it changes every name this function produces, and a Pair run in flight across
// an operator upgrade would stop finding the Service its two pods are already
// rendezvousing through. Group scope reuses it unchanged — the test index is
// part of the seed, so a Pair test and a Group test in one profile cannot
// collide.
//
// The "bp-" prefix is not decoration: a Service name must be a DNS-1035 LABEL,
// which has to start with a letter, and a BurnInRun name is a DNS-1123 subdomain
// that may legally start with a digit.
func rendezvousServiceName(run *burninv1alpha1.BurnInRun, testIndex int, attempt int32) string {
	h := sha256.Sum256([]byte(
		string(run.UID) + "\x00" + run.Name + "\x00" +
			strconv.Itoa(testIndex) + "\x00" + strconv.Itoa(int(attempt)) + "\x00pair"))
	return fmt.Sprintf("bp-%s-t%d-a%d-%s", truncate(run.Name, 26), testIndex, attempt, hex.EncodeToString(h[:4]))
}

// peerHost is the DNS name one member of a multi-pod execution uses to reach
// another: the pair's opposite endpoint, or the collective's root.
//
// It is deliberately NOT fully qualified to cluster.local. A cluster's DNS
// domain is configurable, and hard-coding the default would break the
// rendezvous — silently, as a connection error that looks like a bad link — on
// every cluster that changed it. "<pod>.<service>.<namespace>.svc" resolves
// through the pod's own search path under any cluster domain.
func peerHost(service, namespace, role string) string {
	return role + "." + service + "." + namespace + ".svc"
}

// rendezvous carries the facts one pod of a MULTI-POD execution needs in order
// to find the others. Nil at Node scope, which is what keeps a Node pod's shape
// exactly what it was.
//
// One struct serves Pair and Group because the topology they need is the same
// shape — "which member am I, and where do the others answer" — and because
// podForTest must stay the single place a runner pod is built. Two constructors
// would be two chances for the two scopes to drift in host mounts, tolerations
// or deadlines, and a link or a collective measured under different pod shapes
// at each end is not measured.
//
// The env it produces is scope-specific and deliberately minimal: everything
// topological stays in the operator, so one image is a server on one node and a
// client on another, or rank 4 of eleven, without the image learning anything
// about Kubernetes.
type rendezvous struct {
	// scope selects which environment contract this pod gets.
	scope burninv1alpha1.TestScope
	// role is this pod's own identity within the unit, and it is load-bearing
	// twice over: it becomes the pod's HOSTNAME, which is what gives it its own
	// A record under the headless Service, and at Pair scope it is also
	// BURNIN_ROLE. "server"/"client" at Pair scope, "rank-N" at Group scope.
	role string
	// service is the headless Service, and therefore the pod's subdomain.
	service string

	// ── Pair only ──
	// peerRole is the OTHER endpoint's role, used to build BURNIN_PEER_HOST.
	peerRole string
	// peerNode is the node the other endpoint runs on. It is recorded for the
	// message a human reads, never used for addressing.
	peerNode string

	// ── Group only ──
	// rank is this pod's 0-based rank, and rootRole names rank 0.
	rank   int
	nranks int
	// rootNode is the node rank 0 runs on: for messages, never for addressing.
	rootNode string
}

// Group rendezvous role names. Rank 0 is the root — the rank that publishes
// whatever bootstrap handle the collective needs, and the one every other rank
// is gated on.
const (
	groupRootRank = 0
	groupRolePfx  = "rank-"
)

func groupRole(rank int) string { return groupRolePfx + strconv.Itoa(rank) }

// env is the rendezvous contract as the runner sees it.
//
// Pair gets BURNIN_ROLE / BURNIN_PEER_HOST / BURNIN_PEER_NODE, byte for byte
// what it always got — the fabric runners are published, immutable images and
// this must not move under them.
//
// Group gets BURNIN_RANK / BURNIN_NRANKS / BURNIN_ROOT_HOST / BURNIN_ROOT_NODE.
// That is the whole contract: which member of the collective this is, how many
// there are, and where the root answers. It is deliberately NOT a peer list —
// every collective bootstrap in practice has one rank publish a handle that the
// rest fetch, which is what our own nccl runner already does over one TCP
// connection, and an N-entry list would be a topology the operator has to keep
// correct rather than a name the runner resolves.
//
// BURNIN_ROLE is deliberately ABSENT at Group scope. A runner that keys off
// "server"/"client" must not silently treat rank 4 of eleven as a client; making
// it read an unset variable is what turns a wrong assumption into a loud one.
func (r *rendezvous) env(namespace string) []corev1.EnvVar {
	if r.scope == burninv1alpha1.ScopeGroup {
		return []corev1.EnvVar{
			{Name: "BURNIN_RANK", Value: strconv.Itoa(r.rank)},
			{Name: "BURNIN_NRANKS", Value: strconv.Itoa(r.nranks)},
			{Name: "BURNIN_ROOT_HOST", Value: peerHost(r.service, namespace, groupRole(groupRootRank))},
			{Name: "BURNIN_ROOT_NODE", Value: r.rootNode},
		}
	}
	return []corev1.EnvVar{
		{Name: "BURNIN_ROLE", Value: r.role},
		{Name: "BURNIN_PEER_HOST", Value: peerHost(r.service, namespace, r.peerRole)},
		{Name: "BURNIN_PEER_NODE", Value: r.peerNode},
	}
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n]
}

// runnerTolerations adds the toleration without which this operator deadlocks
// against itself.
//
// The run cordons its target, which the node controller expresses as the taint
// node.kubernetes.io/unschedulable:NoSchedule. A pod that does not tolerate it
// is refused by the scheduler — "0/2 nodes are available: 2 node(s) were
// unschedulable" — so the run would hold a node out of service and then wait
// for a pod that can never land on it, until its deadline turned the whole
// thing into an Error. Every test, every node, always.
//
// A burn-in runner is precisely the workload that SHOULD run on a node this
// operator has cordoned: the cordon exists to clear the node FOR it. So the
// toleration is added unconditionally rather than being left to the profile
// author, who would be configuring their way around a self-inflicted deadlock.
//
// It is scoped to that one taint by key. It is emphatically not a blanket
// toleration: a node tainted NotReady, or under an administrator's own taint,
// is still a node the runner should stay off unless the target's own
// tolerations say otherwise.
//
// The two NoExecute tolerations below do not change that — the not-ready and
// unreachable NoSchedule taints still keep a pod OFF such a node. They only
// stop the taint manager EVICTING a running runner five minutes into a
// NotReady (the default tolerationSeconds every pod otherwise gets): the pod
// stays bound, and this operator decides what the loss means — a node that
// reported itself NotReady under load is a Fail (NodeLostUnderLoad), one the
// control plane lost contact with is an interruption (NodeUnreachable), and a
// runner that stopped answering is HeartbeatLost. An eviction would have
// erased the distinction and re-created the pod as if nothing had happened.
func runnerTolerations(fromTarget []corev1.Toleration) []corev1.Toleration {
	out := make([]corev1.Toleration, 0, len(fromTarget)+3)
	out = append(out, fromTarget...)
	return append(out,
		corev1.Toleration{
			Key:      corev1.TaintNodeUnschedulable,
			Operator: corev1.TolerationOpExists,
			Effect:   corev1.TaintEffectNoSchedule,
		},
		corev1.Toleration{
			Key:      corev1.TaintNodeNotReady,
			Operator: corev1.TolerationOpExists,
			Effect:   corev1.TaintEffectNoExecute,
		},
		corev1.Toleration{
			Key:      corev1.TaintNodeUnreachable,
			Operator: corev1.TolerationOpExists,
			Effect:   corev1.TaintEffectNoExecute,
		},
	)
}

// hostPathVolumes turns a runner's declared host mounts into the pod-level
// volumes and the container-level mounts that go with them.
//
// It returns nil, nil when nothing is declared, and that is load-bearing: a test
// that asks for no host access must produce a pod with NO volumes at all. There
// is no implicit mount anywhere in this operator — not a default /dev, not a
// convenience /sys — because a host mount nobody wrote down is a host mount
// nobody reviewed.
//
// Both slices are built in declaration order so a pod's shape is a function of
// the pinned spec alone, which is what lets a controller restart rebuild the same
// pod rather than decide the existing one is wrong.
func hostPathVolumes(mounts []burninv1alpha1.HostPathMount) ([]corev1.Volume, []corev1.VolumeMount) {
	var volumes []corev1.Volume
	var volumeMounts []corev1.VolumeMount
	for i, m := range mounts {
		name := hostPathVolumeName(i, m.MountPath)
		volumes = append(volumes, corev1.Volume{
			Name: name,
			VolumeSource: corev1.VolumeSource{
				HostPath: &corev1.HostPathVolumeSource{Path: m.Path, Type: m.Type},
			},
		})
		volumeMounts = append(volumeMounts, corev1.VolumeMount{
			Name:      name,
			MountPath: m.MountPath,
			ReadOnly:  hostPathReadOnly(m),
		})
	}
	return volumes, volumeMounts
}

// hostPathReadOnly re-applies the CRD's `readOnly` default of true.
//
// The reconciler must not assume apiserver defaulting has happened — an object
// built directly in a test, or one written before the field existed, still has to
// be executed under the policy the field documentation promises. For this field
// in particular a nil that fell through as "false" would hand out write access to
// a host path because nobody mentioned it, which is exactly backwards for a
// privilege grant.
func hostPathReadOnly(m burninv1alpha1.HostPathMount) bool {
	return m.ReadOnly == nil || *m.ReadOnly
}

// hostPathVolumeName derives a pod volume name from a mount's position and its
// mount path.
//
// The index alone would be enough for uniqueness — MountPath is the list's map
// key, so the API already rejects duplicates — but a name like "host-0-dev-kmsg"
// tells whoever is reading `kubectl describe pod` on a node that is refusing to
// start what the pod was actually asking the kubelet for. The index stays in
// front so that two paths which sanitise to the same label still get distinct
// names.
//
// The result is a DNS-1123 label: lowercase alphanumerics and dashes, no leading
// or trailing dash, at most 63 characters.
func hostPathVolumeName(index int, mountPath string) string {
	sanitized := strings.Map(func(r rune) rune {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9':
			return r
		case r >= 'A' && r <= 'Z':
			return r + ('a' - 'A')
		default:
			return '-'
		}
	}, mountPath)
	name := fmt.Sprintf("host-%d-%s", index, sanitized)
	if len(name) > 63 {
		name = name[:63]
	}
	return strings.Trim(name, "-")
}

// prepareStagingPath is where a prepare initContainer copies CopyFrom to,
// inside ITS OWN filesystem, before the runner ever starts. It is fixed and
// internal — never surfaced in the API — because the only thing that has to
// agree with it is the cp command this function generates and the volume
// mount it attaches to the same container; nothing else ever reads it.
const prepareStagingPath = "/burnin-prepare-out"

// systemLibraryDirs are the directories, as shell patterns, in which a Linux
// image keeps the C library its own dynamic loader uses.
var systemLibraryDirs = []string{
	"/lib", "/lib64", "/lib32", "/lib/*-linux-gnu*",
	"/usr/lib", "/usr/lib64", "/usr/lib32", "/usr/lib/*-linux-gnu*",
}

// prepareCopyScript copies "$1" into "$2", keeping mode, timestamps and
// symlinks and never ownership, and leaves out the image's system C library.
//
// A prepare step runs as the image's own user, root in most vendor images, with
// every capability dropped. Without CAP_CHOWN root cannot give a file to a group
// it is not in, and GNU cp running as euid 0 counts that failed chown as an
// error, so `cp -a` of Ubuntu's /usr exits 1 on its root:shadow files (#1263).
// GNU cp is therefore told which attributes to keep. BusyBox cp has no
// --preserve option and leaves a failed chown out of its exit status, so it
// keeps `cp -a`. `cp --version` succeeds only for GNU-compatible cp.
//
// A copied program is started by the RUNNER image's dynamic loader, and glibc's
// loader works only with the C library of its own build. A program whose RPATH
// leads into the copied tree would load the source image's instead, and DCGM's
// died that way on a divide error (#1263). So glibc's own libraries are removed
// from the copy, by name, and the step's log lists them. The program then uses
// the runner's, or fails on a named missing symbol version if that is too old.
//
// Only files that sit in systemDirs inside the image are removed. A C library
// anywhere else, such as /opt/tool/lib, is one the tool brought with a loader of
// its own, and it is kept. So is musl, whose loader and C library are one file.
// Other libraries are kept: they use only glibc's versioned public symbols.
func prepareCopyScript(systemDirs []string) string {
	return `set -eu
if cp --version >/dev/null 2>&1; then
	cp -R -P --preserve=mode,timestamps,links -- "$1"/. "$2"/
else
	cp -a -- "$1"/. "$2"/
fi
from=$(cd -P -- "$1" && pwd -P)
from=${from%/}
out=
for dir in ` + strings.Join(systemDirs, " ") + `; do
	[ -d "$dir" ] || continue
	dir=$(cd -P -- "$dir" && pwd -P)
	case $dir/ in "$from"/*) ;; *) continue ;; esac
	for f in "$2${dir#"$from"}"/* "$2${dir#"$from"}"/glibc-hwcaps/*/*; do
		case ${f##*/} in
		ld-linux*.so.[0-9] | ld64.so.[0-9] | ld-2.*.so) ;;
		libc.so.6 | libm.so.6 | libmvec.so.1 | libdl.so.2 | libpthread.so.0 | librt.so.1) ;;
		libutil.so.1 | libresolv.so.2 | libanl.so.1 | libnsl.so.1 | libBrokenLocale.so.1) ;;
		libthread_db.so.1 | libthread_db-1.0.so | libc_malloc_debug.so.0) ;;
		libnss_compat.so.2 | libnss_db.so.2 | libnss_dns.so.2 | libnss_files.so.2 | libnss_hesiod.so.2) ;;
		libc-2.*.so | libm-2.*.so | libmvec-2.*.so | libdl-2.*.so | libpthread-2.*.so | librt-2.*.so) ;;
		libutil-2.*.so | libresolv-2.*.so | libanl-2.*.so | libnsl-2.*.so | libBrokenLocale-2.*.so) ;;
		libnss_compat-2.*.so | libnss_db-2.*.so | libnss_dns-2.*.so | libnss_files-2.*.so | libnss_hesiod-2.*.so) ;;
		*) continue ;;
		esac
		rm -f -- "$f" 2>/dev/null || {
			chmod u+w "${f%/*}"
			rm -f -- "$f"
			chmod u-w "${f%/*}"
		}
		out="$out ${f#"$2"/}"
	done
done
[ -z "$out" ] || echo "prepare: left out this image's C library, so that the runner's own is used:$out"`
}

// prepareVolumesAndContainers builds the emptyDir volumes, the initContainers
// that populate them, and the runner container's own read-only mounts for
// RunnerSpec.Prepare.
//
// Mirrors hostPathVolumes's shape and its reasoning: nil in, nil out, so a
// test that declares no Prepare steps gets a pod with no extra volumes or
// initContainers at all — and everything here is built from the PINNED plan's
// copy of the spec, the same as every other part of podForTest, so what an
// in-flight attempt copies is fixed at run start.
//
// Each step gets its OWN volume rather than sharing one: MountPath is this
// list's map key (the API already rejects duplicates), and one initContainer
// per step keeps a failure legible — `kubectl describe pod` names exactly
// which image failed to copy, rather than one shared step whose log
// interleaves every source.
func prepareVolumesAndContainers(steps []burninv1alpha1.PrepareStep) ([]corev1.Volume, []corev1.Container, []corev1.VolumeMount) {
	var volumes []corev1.Volume
	var initContainers []corev1.Container
	var mounts []corev1.VolumeMount
	for i, s := range steps {
		name := fmt.Sprintf("prepare-%d", i)
		volumes = append(volumes, corev1.Volume{
			Name:         name,
			VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}},
		})
		initContainers = append(initContainers, corev1.Container{
			Name:  name,
			Image: s.Image,
			// The step's own entrypoint is never invoked — Command overrides
			// it entirely. CopyFrom and the fixed staging path are passed as
			// $1/$2 rather than interpolated into the script body: CopyFrom
			// is schema-validated to start with "/" but is still
			// operator-authored content, and passing it as an argv element
			// rather than splicing it into the shell script is what keeps a
			// path containing a shell metacharacter from being interpreted
			// as one. prepareCopyScript keeps the tree's modes, timestamps
			// and symlinks, which a vendor binary's own layout relies on.
			Command: []string{"sh", "-c", prepareCopyScript(systemLibraryDirs), "prepare"},
			Args:    []string{s.CopyFrom, prepareStagingPath},
			VolumeMounts: []corev1.VolumeMount{{
				Name: name, MountPath: prepareStagingPath,
			}},
			// A copy needs no capability, no escalation and no writable root.
			// See prepareSecurityContext.
			SecurityContext: prepareSecurityContext(),
			Resources:       prepareResources(),
		})
		mounts = append(mounts, corev1.VolumeMount{
			Name:      name,
			MountPath: s.MountPath,
			// The runner only ever needs to READ a vendor tool it did not
			// build; a writable copy of somebody else's binary is a
			// privilege this field has no reason to grant.
			ReadOnly: true,
		})
	}
	return volumes, initContainers, mounts
}

// cpuBenchDefaultCPURequest is what a cpu-bench pod asks for when the test says
// nothing about CPU. A request makes the scheduler place the pod where a core is
// actually free, instead of a BestEffort pod landing on a node that is busy.
//
// There is deliberately NO default limit. cpu-bench pins one thread per CPU in
// its affinity mask, and a CFS quota below that many CPUs throttles the pinned
// threads, which reads as a slow core and condemns healthy hardware. A profile
// that wants a limit, or the exclusive cores a Guaranteed pod gets under the
// static CPU manager policy, sets spec.resources itself and is obeyed.
var cpuBenchDefaultCPURequest = resource.MustParse("1")

// kindDefaultResources fills in CPU for a kind that measures the CPU, only where
// the test set neither a CPU request nor a CPU limit. Everything the test did
// set is copied through untouched.
func kindDefaultResources(kind burninv1alpha1.TestKind, in corev1.ResourceRequirements) corev1.ResourceRequirements {
	if kind != burninv1alpha1.KindCPUBench {
		return in
	}
	if _, ok := in.Requests[corev1.ResourceCPU]; ok {
		return in
	}
	if _, ok := in.Limits[corev1.ResourceCPU]; ok {
		return in // a limit alone already becomes the request
	}
	out := *in.DeepCopy()
	if out.Requests == nil {
		out.Requests = corev1.ResourceList{}
	}
	out.Requests[corev1.ResourceCPU] = cpuBenchDefaultCPURequest.DeepCopy()
	return out
}

// setRunNodeCount tells the runner how many nodes the run selected, from the
// PINNED plan's target list. Applied by every caller that holds the plan rather
// than threaded through podForTest, whose signature a dozen tests share. It
// interprets nothing: the count is a fact about the run, and what a runner makes
// of it (an explained skip, today) is the runner's business.
func setRunNodeCount(pod *corev1.Pod, nodes int) {
	if pod == nil || len(pod.Spec.Containers) == 0 {
		return
	}
	c := &pod.Spec.Containers[0]
	c.Env = append(c.Env, corev1.EnvVar{Name: contract.EnvRunNodeCount, Value: strconv.Itoa(nodes)})
}

// podForTest builds the pod that executes one attempt of one test on one node.
//
// rv is nil for a Node-scope execution and names this pod's place in the
// rendezvous for a Pair- or Group-scope one.
func podForTest(
	run *burninv1alpha1.BurnInRun,
	testIndex int,
	attempt int32,
	testName string,
	spec *burninv1alpha1.BurnInTestSpec,
	// axes are the variant labels this execution came from; nil for a test with
	// no variants. Passed separately from spec because they are not part of the
	// test's definition — they are which CELL of it this pod is.
	axes map[string]string,
	node string,
	vendors []string,
	target burninv1alpha1.TargetSelector,
	rv *rendezvous,
) (*corev1.Pod, error) {
	selection, err := runnerimages.ResolveTest(spec, vendors)
	if err != nil {
		return nil, err
	}

	// The SEGMENT's window for a segmented soak, and the whole duration
	// otherwise. Both the runner's budget and the pod's deadline come from it,
	// because a pod that outlives its segment is a pod an eviction still costs
	// the whole run. See executionDurationSeconds.
	duration := executionDurationSeconds(spec)
	deadline := int64(duration + deadlineGraceSeconds(spec) + rendezvousGraceSeconds(rv))

	container := corev1.Container{
		Name:      "runner",
		Image:     selection.Image,
		Resources: kindDefaultResources(spec.Kind, selection.Resources),
		// Runners that honour a duration read it from the environment; ones
		// that do not are still bounded by the pod's activeDeadlineSeconds.
		Env: []corev1.EnvVar{{
			Name:  "BURNIN_DURATION_SECONDS",
			Value: strconv.Itoa(int(duration)),
		}, {
			// Which pass this is. A runner may use it for seeding or logging;
			// nothing in the contract depends on it, and a runner that ignores
			// it is still correct.
			Name:  "BURNIN_ATTEMPT",
			Value: strconv.Itoa(int(attempt)),
		}},
	}
	// The pod's OWN resource limits, verbatim, so a runner can tell the
	// devices it was ALLOCATED from the devices it can SEE. On a host where
	// the legacy runtime injects from the image's baked
	// NVIDIA_VISIBLE_DEVICES=all, a pod handed one card sees the whole board;
	// a runner iterating "everything visible" would then load devices that
	// belong to other pods and report a device count the pod was never given.
	// The reconciler interprets NOTHING here — it copies spec.resources the
	// way variantEnv copies an axis — because which resource name is the
	// accelerator is vendor knowledge, and that lives in the runner image.
	// See docs/dev/multi-device.md.
	if limits := resourceLimitsEnv(selection.Resources); limits != "" {
		container.Env = append(container.Env, corev1.EnvVar{
			Name:  "BURNIN_RESOURCE_LIMITS",
			Value: limits,
		})
	}

	// Variant axes, injected BEFORE the operator's own env so an explicit
	// setting still wins — the same ordering as everything else here.
	//
	// The controller does not read these. It upper-cases the axis name and
	// passes the value through, because interpreting a precision or a message
	// size is the runner's job: a reconciler that branched on `precision: fp4`
	// would be the `if nvidia {}` this project refuses, wearing a different hat.
	container.Env = append(container.Env, variantEnv(axes)...)

	role := ""
	if rv != nil {
		role = rv.role
		// The rendezvous contract, built in one place for both multi-pod scopes.
		// See rendezvous.env for what each scope gets and why Group does not get
		// BURNIN_ROLE.
		container.Env = append(container.Env, rv.env(run.Namespace)...)
	}

	// redfish-oob (#680): the endpoint for THIS node and the credential as
	// secretKeyRef references — see redfish.go. Contract-owned names, so
	// spec.runner.env cannot override them (refuseReservedEnvOverride).
	container.Env = append(container.Env, redfishEnv(spec.Redfish, node)...)

	var volumes []corev1.Volume
	var initContainers []corev1.Container
	if spec.Runner != nil {
		container.Command = spec.Runner.Command
		container.Args = spec.Runner.Args
		if path := runnerimages.PreparedLibraryPath(spec.Kind, spec.Runner.Prepare); path != "" {
			container.Env = append(container.Env, corev1.EnvVar{Name: "LD_LIBRARY_PATH", Value: path})
		}
		// Appended LAST so an operator's explicit env wins over the injected
		// defaults, which is the existing behaviour for BURNIN_DURATION_SECONDS
		// and stays true of the rendezvous variables.
		container.Env = append(container.Env, spec.Runner.Env...)
		container.ReadinessProbe = spec.Runner.ReadinessProbe
		// Host mounts. This runs for EVERY scope and, at Pair scope, for both
		// roles: podForTest is the one place a runner pod is built, so the server
		// and the client of a pair get identical host access by construction
		// rather than by two code paths agreeing. A fabric test that reached the
		// verbs devices from only one end would measure nothing.
		//
		// spec is the PINNED plan's copy of the test spec, so what a running test
		// mounts is fixed at run start: editing the BurnInTest mid-run cannot
		// change which host paths an in-flight attempt is handed.
		volumes, container.VolumeMounts = hostPathVolumes(spec.Runner.HostPaths)

		// #375: the initContainer route. Same pinned-spec reasoning as
		// HostPaths above, and the same both-ends-of-a-pair treatment — a
		// Pair test's client needs the same prepared tool the server does.
		var prepVolumes []corev1.Volume
		var prepMounts []corev1.VolumeMount
		prepVolumes, initContainers, prepMounts = prepareVolumesAndContainers(spec.Runner.Prepare)
		volumes = append(volumes, prepVolumes...)
		container.VolumeMounts = append(container.VolumeMounts, prepMounts...)
	}

	// Every grant the test did not name is withheld; see podsecurity.go for
	// the per-kind table and the reasoning.
	var readOnlyRoot bool
	container.SecurityContext, readOnlyRoot = runnerSecurityContext(spec.Kind, spec.Runner)
	if readOnlyRoot {
		scratch, scratchMount := scratchVolume(container.VolumeMounts)
		volumes = append(volumes, scratch...)
		container.VolumeMounts = append(container.VolumeMounts, scratchMount...)
	}
	shm, shmMount := sharedMemoryVolume(spec, container.VolumeMounts)
	volumes = append(volumes, shm...)
	container.VolumeMounts = append(container.VolumeMounts, shmMount...)

	labels := map[string]string{
		labelRun():     run.Name,
		labelTest():    testName,
		labelNode():    node,
		labelAttempt(): strconv.Itoa(int(attempt)),
	}
	if rv != nil {
		switch rv.scope {
		case burninv1alpha1.ScopeGroup:
			labels[labelRank()] = strconv.Itoa(rv.rank)
		default:
			labels[labelPairRole()] = rv.role
		}
	}

	noToken := false
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      podNameForRole(run, testIndex, node, attempt, role),
			Namespace: run.Namespace,
			Labels:    labels,
			Annotations: map[string]string{
				// UNCONDITIONALLY, at every scope, for every duration.
				//
				// A burn-in pod is never safely evictable. It is holding a node
				// this operator CORDONED precisely so that nothing else lands
				// there, and moving it discards a measurement in progress —
				// which the operator then records as an Error, spending retry
				// budget on a fault the cluster caused rather than the hardware.
				//
				// There is no case where the honest answer is "yes, move this",
				// so there is no knob. Over a multi-day soak the cluster's own
				// housekeeping — an autoscaler consolidation pass, a drain, a
				// preemption — is the most likely thing to end a run, and this
				// is the one protection Kubernetes offers that costs nothing.
				annotationSafeToEvict: "false",
			},
		},
		Spec: corev1.PodSpec{
			// Never restart: the exit code IS the verdict, and a restarted
			// container would overwrite the evidence.
			RestartPolicy: corev1.RestartPolicyNever,
			// Pin via the scheduler, not spec.nodeName: direct assignment
			// bypasses scheduler accounting for the extended resources
			// (nvidia.com/gpu) the test requests.
			//
			// By the node's NAME (a metadata.name field match), not by the
			// kubernetes.io/hostname label. The label is whatever the kubelet
			// was started with and is not equal to the node name on every
			// distribution; a pod pinned to a hostname no node carries, or to
			// one a different node carries, sits Pending or lands on the wrong
			// hardware. The name is what status.targets holds and what the
			// cordon is applied to, so it is the only identifier that is
			// guaranteed to be the node this run holds.
			Affinity: pinToNodeName(node),
			// The target's own tolerations let the runner land on a node that
			// carries taints of its own; runnerTolerations adds the one this
			// operator cannot do without.
			Tolerations: runnerTolerations(target.Tolerations),
			HostNetwork: spec.HostNetwork,
			// Passthrough only. A site that runs burn-in on contended hardware
			// points tests at a PriorityClass IT manages; this operator never
			// creates one, because a cluster-scoped object minted by a
			// test-runner is a footgun and a permission it should not hold.
			// Unset is the default and means exactly what it means today.
			PriorityClassName: priorityClassOf(spec),
			// Passthrough as well (#1233): the site's RuntimeClass, for a probe
			// that must see the node's accelerators without being allocated
			// any. Nil when the test names none, which is today's pod exactly.
			RuntimeClassName:      runtimeClassOf(spec),
			ActiveDeadlineSeconds: &deadline,
			Containers:            []corev1.Container{container},
			// DRA claims (#675), verbatim and nil when the test lists none. The
			// container names the ones it uses through spec.resources.claims,
			// which arrived above with the rest of the resources; the budget a
			// runner counts them against is set by withClaimBudget (dra.go).
			ResourceClaims: podResourceClaims(spec.ResourceClaims),
			// Nil unless the test declared Prepare steps (#375), so a test
			// that asked for none gets a pod with no initContainers at all —
			// same reasoning as Volumes below.
			InitContainers: initContainers,
			// Nil unless the test declared host mounts or Prepare steps, or its
			// kind runs with a read-only root (which gets a /tmp emptyDir) or
			// passes data through shared memory (a /dev/shm emptyDir), so a test that asked for no host access gets no hostPath volume.
			Volumes: volumes,
			// No runner talks to the apiserver: the runner contract is an exit
			// code and stdout. A token nothing uses is a token anything can
			// steal.
			AutomountServiceAccountToken: &noToken,
			// seccomp RuntimeDefault, plus supplementalGroups (#535) when the
			// test names any.
			SecurityContext: podSecurityContext(spec.Runner),
		},
	}

	if spec.Redfish != nil {
		// The one runner holding a credential has no use for a
		// ServiceAccount token as well; it talks to a BMC, not the apiserver.
		automount := false
		pod.Spec.AutomountServiceAccountToken = &automount
	}

	if rv != nil {
		// hostname + subdomain are what give this pod its own A record under
		// the headless Service, which is how the other members address it.
		// Without both, the Service resolves to the set of endpoints and no
		// member can name another.
		pod.Spec.Hostname = rv.role
		pod.Spec.Subdomain = rv.service
		if spec.HostNetwork {
			// A host-network pod defaults to the node's resolv.conf, which
			// knows nothing about cluster DNS — the rendezvous name would not
			// resolve at all. Fabric runners want host networking (it is how
			// the RDMA device is reached), so the two have to be reconciled,
			// and this is the supported way to do it.
			//
			// Only rendezvous pods get this. A Node-scope host-network runner
			// has no rendezvous to perform and may well depend on host DNS.
			pod.Spec.DNSPolicy = corev1.DNSClusterFirstWithHostNet
		}
	}
	return pod, nil
}

// headlessServiceForRendezvous is the rendezvous, for Pair and Group alike.
//
// It is headless (ClusterIP None) because nothing here wants load balancing:
// the point is per-pod DNS, so that "server" and "client" are names the two
// runners can resolve to each other's addresses. A headless Service is also the
// one Service shape Kubernetes permits with no ports, which matters because the
// operator does not know — and must not need to know — which port a runner
// listens on. Ports are the runner's business; naming is the operator's.
//
// PublishNotReadyAddresses is deliberately true. Readiness is enforced by the
// CONTROLLER, which does not create the client (or the worker ranks) until the
// server (or the root) is Ready; leaving it to DNS instead would add an
// endpoint-propagation race to their very first lookup, and a failed lookup on a
// fabric test is precisely the failure that gets misread as a bad link.
// Publishing every address unconditionally also lets the first pod name its
// peers before they are up, which a runner that wants to whitelist them needs.
func headlessServiceForRendezvous(run *burninv1alpha1.BurnInRun, testIndex int, attempt int32, testName string) *corev1.Service {
	return &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{
			Name:      rendezvousServiceName(run, testIndex, attempt),
			Namespace: run.Namespace,
			Labels: map[string]string{
				labelRun():     run.Name,
				labelTest():    testName,
				labelAttempt(): strconv.Itoa(int(attempt)),
			},
		},
		Spec: corev1.ServiceSpec{
			ClusterIP:                corev1.ClusterIPNone,
			PublishNotReadyAddresses: true,
			Selector: map[string]string{
				labelRun():     run.Name,
				labelTest():    testName,
				labelAttempt(): strconv.Itoa(int(attempt)),
			},
		},
	}
}

// podReady reports whether the kubelet considers the pod able to serve.
//
// This is the client's start gate, and the distinction it draws is the whole
// reason the gate exists: podStarted says a process is running, this says the
// pod has reported itself able to answer. With a readinessProbe on the server
// runner (RunnerSpec.ReadinessProbe) that is a real statement about a listening
// socket; without one it degrades to "the containers started", which is the
// weakest honest gate available and still strictly better than launching both
// pods at once.
func podReady(pod *corev1.Pod) bool {
	if pod.Status.Phase != corev1.PodRunning {
		return false
	}
	for _, c := range pod.Status.Conditions {
		if c.Type == corev1.PodReady {
			return c.Status == corev1.ConditionTrue
		}
	}
	return false
}

// podOutcome reads a terminated pod's exit code. The second return is false
// while the pod is still running or pending.
// The fourth return is the kubelet's own DETAIL, and dropping it is what made a
// cluster-wide outage unreadable (#52). For a StartError the kubelet puts the
// whole createContainer hook failure in Terminated.Message — the literal string
// "No help topic for 'disable-device-node-modification'", which names the broken
// CDI hook and therefore the fix. Discarding it left the stored result saying
// only `runner terminated abnormally (exit 128, reason "StartError")`, which is
// true of every unstartable container and identifies nothing.
//
// It is DETAIL and not a reason: the reason stays the short machine token the
// phase logic keys off, and the message is appended where a human reads it.
func podOutcome(pod *corev1.Pod) (exitCode int, terminated bool, reason, detail string) {
	switch pod.Status.Phase {
	case corev1.PodSucceeded, corev1.PodFailed:
	default:
		return 0, false, "", ""
	}
	// A pod-level failure reason outranks the container's own: when the
	// kubelet kills a pod at its activeDeadlineSeconds it sets
	// pod.Status.Reason="DeadlineExceeded" while the container records
	// whatever its process did on SIGTERM — including a clean exit 0 from a
	// signal-trapping entrypoint. Reading only the container reason would let
	// a deadline-killed test masquerade as a completed one.
	podReason := ""
	if pod.Status.Phase == corev1.PodFailed {
		podReason = pod.Status.Reason
	}
	for _, cs := range pod.Status.ContainerStatuses {
		if cs.Name != "runner" {
			continue
		}
		if term := cs.State.Terminated; term != nil {
			if podReason != "" {
				return int(term.ExitCode), true, podReason, term.Message
			}
			return int(term.ExitCode), true, term.Reason, term.Message
		}
	}
	// PodFailed with no terminated runner container: the pod never started
	// (unpullable image, deadline before start, evicted). The machinery
	// failed, not the hardware — surface whatever reason the pod carries.
	if pod.Status.Phase == corev1.PodFailed {
		reason, detail := firstPodFailure(pod)
		return -1, true, reason, detail
	}
	return 0, false, "", ""
}

func firstPodFailure(pod *corev1.Pod) (reason, detail string) {
	// A waiting container's Message is where an ImagePullBackOff records WHICH
	// image and WHY — "failed to resolve reference ...: not found" — which is the
	// difference between a typo in spec.runner.image and a registry outage.
	for _, cs := range pod.Status.ContainerStatuses {
		if w := cs.State.Waiting; w != nil && w.Reason != "" {
			if pod.Status.Reason != "" {
				return pod.Status.Reason, w.Message
			}
			return w.Reason, w.Message
		}
	}
	if pod.Status.Reason != "" {
		return pod.Status.Reason, pod.Status.Message
	}
	return "pod failed before the runner container terminated", pod.Status.Message
}

// pendingDetail is why a pod that never finished never got going, for the
// overdue Error paths at every scope — the same rule as carrying the kubelet's
// message for a container that never started (#52). A pod that was never
// scheduled has no stdout, so the scheduler's PodScheduled=False message is the
// only evidence there is: "0/3 nodes are available: 3 Insufficient
// nvidia.com/gpu" names the fix — a BurnInTest asking for more accelerators
// than the node holds — where the generic sentence names only the class. A
// pod that WAS scheduled and is stuck pulling has the container's Waiting
// reason and message instead ("ImagePullBackOff: failed to resolve …"). It is
// DETAIL, appended after the reason and clamped, never a substitute for it;
// empty when the pod carries neither, so the message reads as before.
func pendingDetail(pod *corev1.Pod) string {
	if pod == nil {
		return ""
	}
	for _, c := range pod.Status.Conditions {
		if c.Type == corev1.PodScheduled && c.Status == corev1.ConditionFalse {
			d := strings.TrimSpace(c.Message)
			if d == "" {
				d = c.Reason
			}
			if d != "" {
				return " (scheduler: " + clampPodDetail(d) + ")"
			}
		}
	}
	for _, cs := range pod.Status.ContainerStatuses {
		if w := cs.State.Waiting; w != nil && w.Reason != "" {
			d := w.Reason
			if m := strings.TrimSpace(w.Message); m != "" {
				d += ": " + m
			}
			return " (kubelet: " + clampPodDetail(d) + ")"
		}
	}
	return ""
}

// interruptedByDeletion reports whether something deleted this pod before its
// runner finished — issue #617.
//
// A pod carrying a deletion timestamp is on its way out: a drain, a taint
// eviction, the pod garbage collector or a person with kubectl. While it is
// still running, whatever it reports next is a runner being SIGTERMed, not a
// measurement. Once it has terminated it may still have finished FIRST (a pod
// deleted after it exited, which is harmless), and that is told apart from one
// killed mid-run by when deletion was requested: the deletion timestamp is the
// END of the grace period, so the request was that minus the grace seconds. A
// runner that cannot be shown to have exited before then is treated as
// interrupted — fail closed, since the alternative reads a SIGTERM-trapping
// exit 0 as a pass.
//
// This operator never deletes the pod of an attempt that is still open: killPods
// runs only after the attempt's Error is durable, and deleteLivePods only after
// the run is terminal. So a deletion seen here came from outside.
func interruptedByDeletion(pod *corev1.Pod) bool {
	if pod.DeletionTimestamp == nil {
		return false
	}
	if _, terminated, _, _ := podOutcome(pod); !terminated {
		return true
	}
	requested := pod.DeletionTimestamp.Time
	if g := pod.DeletionGracePeriodSeconds; g != nil {
		requested = requested.Add(-time.Duration(*g) * time.Second)
	}
	for _, cs := range pod.Status.ContainerStatuses {
		if cs.Name != "runner" {
			continue
		}
		if term := cs.State.Terminated; term != nil && !term.FinishedAt.IsZero() {
			return !term.FinishedAt.Time.Before(requested)
		}
	}
	return true
}

// interruptionDetail is what the pod says about why it is being deleted, for
// the Error message: the DisruptionTarget condition the eviction API, the
// taint manager and the pod GC set, else the pod-level reason. Empty when the
// deleter said nothing, which a bare kubectl delete does.
func interruptionDetail(pod *corev1.Pod) string {
	for _, c := range pod.Status.Conditions {
		if c.Type == corev1.DisruptionTarget && c.Status == corev1.ConditionTrue {
			d := c.Reason
			if m := strings.TrimSpace(c.Message); m != "" {
				d += ": " + m
			}
			return clampPodDetail(d)
		}
	}
	if pod.Status.Reason != "" {
		d := pod.Status.Reason
		if m := strings.TrimSpace(pod.Status.Message); m != "" {
			d += ": " + m
		}
		return clampPodDetail(d)
	}
	return ""
}

// podOnNode reports whether a fetched pod is really the one this execution
// created on node — issue #627.
//
// A pod NAME is only a hash of the execution's coordinates, and AlreadyExists is
// tolerated on create (a retried create after a lost response is ordinary), so
// a name collision would otherwise hand one node's pod to another node's
// execution and record its result as theirs. The node label and the node-name
// pin are what podForTest wrote; both must name the node we expect.
func podOnNode(pod *corev1.Pod, node string) bool {
	return pod.Labels[labelNode()] == node && pinnedNodeName(pod) == node
}

// pinnedNodeName is the node a pod is pinned to by pinToNodeName, or "" when it
// carries no such pin. A pod created before the pin replaced the hostname
// selector is read by that selector instead.
func pinnedNodeName(pod *corev1.Pod) string {
	if a := pod.Spec.Affinity; a != nil && a.NodeAffinity != nil && a.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution != nil {
		for _, term := range a.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution.NodeSelectorTerms {
			for _, f := range term.MatchFields {
				if f.Key == "metadata.name" && f.Operator == corev1.NodeSelectorOpIn && len(f.Values) == 1 {
					return f.Values[0]
				}
			}
		}
	}
	return pod.Spec.NodeSelector[corev1.LabelHostname]
}

// podLive reports whether a pod is still occupying its node.
//
// This is the unit MaxConcurrentNodes is enforced in, so it must answer the
// facility's question — "is this node under test load right now?" — and not the
// bookkeeping one. A Pending pod counts: it has claimed the slot and will start
// without anybody asking again. A Succeeded or Failed pod does not, even before
// its result has been harvested: the container is gone and the node is drawing
// idle power, so making the next node wait for a status write would serialise
// the run on this controller's write latency rather than on the hardware.
func podLive(pod *corev1.Pod) bool {
	switch pod.Status.Phase {
	case corev1.PodSucceeded, corev1.PodFailed:
		return false
	default:
		return true
	}
}

// podStarted reports whether the kubelet has actually begun executing the pod.
//
// It is the gate for TestResult.StartedAt, which must mean "the hardware began
// being tested" and never "we asked for a pod". A pod that sat unschedulable
// for an hour tested nothing for that hour, and counting the wait as test time
// turns a stuck run into what looks like a slow one — the exact reading that
// sends somebody hunting for a hardware fault that is really a missing
// toleration.
//
// A terminated pod counts as started even without a StartTime: it plainly ran,
// and a controller that only ever observes the pod after it finished must still
// record that the execution happened.
func podStarted(pod *corev1.Pod) bool {
	if pod.Status.StartTime != nil {
		return true
	}
	switch pod.Status.Phase {
	case corev1.PodRunning, corev1.PodSucceeded, corev1.PodFailed:
		return true
	default:
		return false
	}
}

// runnerImageID is the image the kubelet says the pod's runner container ran,
// or "" when that container never started. The value is the runtime's own
// report, normally "registry/repo@sha256:…"; the "docker-pullable://" and
// "docker://" scheme prefixes some runtimes add are dropped so one image reads
// the same whichever runtime ran it.
func runnerImageID(pod *corev1.Pod) string {
	if pod == nil {
		return ""
	}
	for _, cs := range pod.Status.ContainerStatuses {
		if cs.Name != "runner" {
			continue
		}
		id := strings.TrimPrefix(cs.ImageID, "docker-pullable://")
		return strings.TrimPrefix(id, "docker://")
	}
	return ""
}

// noteRunnerImages adds what each pod's runner container ran to
// res.RunnerImages, keeping the list sorted and de-duplicated. It only ever
// adds: an image that ran in an earlier attempt still ran. Reports whether the
// result changed.
func noteRunnerImages(res *burninv1alpha1.TestResult, pods ...*corev1.Pod) bool {
	changed := false
	for _, pod := range pods {
		id := runnerImageID(pod)
		if id == "" {
			continue
		}
		i := sort.SearchStrings(res.RunnerImages, id)
		if i < len(res.RunnerImages) && res.RunnerImages[i] == id {
			continue
		}
		res.RunnerImages = append(res.RunnerImages, "")
		copy(res.RunnerImages[i+1:], res.RunnerImages[i:])
		res.RunnerImages[i] = id
		changed = true
	}
	return changed
}

// attemptStart is when an execution began: the kubelet's own StartTime when it
// is available, and otherwise the moment the controller first saw the pod
// running. The fallback is deliberately the observation time and not the pod's
// creation time — see podStarted.
func attemptStart(pod *corev1.Pod, fallback time.Time) metav1.Time {
	if pod != nil && pod.Status.StartTime != nil {
		return *pod.Status.StartTime
	}
	return metav1.NewTime(fallback)
}

// ownedBy reports whether the pod belongs to this exact run object.
//
// Name is not enough. The run label carries a name, and names are reusable, so
// a delete-and-recreate of the same run would otherwise count the previous
// incarnation's pods towards its concurrency cap and delete them on its way
// out. The controller reference carries the UID, which is the identity that
// cannot be recycled.
func ownedBy(pod *corev1.Pod, run *burninv1alpha1.BurnInRun) bool {
	for _, or := range pod.OwnerReferences {
		if or.UID == run.UID {
			return true
		}
	}
	return false
}

// resourceLimitsEnv renders spec.resources.limits as "name=quantity,…" in
// sorted key order, or "" when there are none.
//
// Limits, not requests: Kubernetes refuses a pod that requests an extended
// resource without an equal limit, so limits are the one place a device count
// is always present. Resource names contain '/' and '.' and never ',' or '=',
// and a Quantity's canonical string has neither, so the format needs no
// escaping. Sorted so two identical plans produce two identical pod specs.
//
// A runner reads only the names it knows are its vendor's accelerator; the
// rest (rdma/hca, cpu, memory) ride along uninterpreted, which is cheaper than
// deciding here what to leave out and safer than being wrong about it.
func resourceLimitsEnv(res corev1.ResourceRequirements) string {
	if len(res.Limits) == 0 {
		return ""
	}
	names := make([]string, 0, len(res.Limits))
	for n := range res.Limits {
		names = append(names, string(n))
	}
	sort.Strings(names)
	parts := make([]string, 0, len(names))
	for _, n := range names {
		q := res.Limits[corev1.ResourceName(n)]
		parts = append(parts, n+"="+q.String())
	}
	return strings.Join(parts, ",")
}

// variantEnv renders a variant's axes as BURNIN_VARIANT_<AXIS>=<value>, in the
// shape a container's env list wants.
//
// The DECISION — which axes reach the runner, under what name, in what order —
// is pkg/plan's, so cmd/burnin makes the same one. Only the shape is local: the
// CLI puts these in a map for `docker run -e`, and a shared helper that arrived
// pre-shaped for a PodSpec would make that side unpack it again.
func variantEnv(axes map[string]string) []corev1.EnvVar {
	vars := burninplan.VariantEnv(axes)
	if len(vars) == 0 {
		return nil
	}
	out := make([]corev1.EnvVar, 0, len(vars))
	for _, v := range vars {
		out = append(out, corev1.EnvVar{Name: v.Name, Value: v.Value})
	}
	return out
}

// annotationSafeToEvict is the cluster-autoscaler's own key. Spelled out here
// rather than imported: it is a string in somebody else's contract, and taking
// a dependency on their module to spell it would be a heavier price than the
// constant.
const annotationSafeToEvict = "cluster-autoscaler.kubernetes.io/safe-to-evict"

// priorityClassOf reads the test's requested PriorityClass, or "" for none.
func priorityClassOf(spec *burninv1alpha1.BurnInTestSpec) string {
	if spec == nil || spec.Runner == nil {
		return ""
	}
	return spec.Runner.PriorityClassName
}

// runtimeClassOf reads the test's requested RuntimeClass, or nil for none.
func runtimeClassOf(spec *burninv1alpha1.BurnInTestSpec) *string {
	if spec == nil || spec.Runner == nil || spec.Runner.RuntimeClassName == "" {
		return nil
	}
	name := spec.Runner.RuntimeClassName
	return &name
}

// pinToNodeName requires scheduling onto the node with exactly this name.
//
// matchFields on metadata.name is the one selector the scheduler offers for a
// node's own name; it is still a scheduler decision, so extended-resource
// accounting applies, which spec.nodeName would bypass.
func pinToNodeName(node string) *corev1.Affinity {
	return &corev1.Affinity{NodeAffinity: &corev1.NodeAffinity{
		RequiredDuringSchedulingIgnoredDuringExecution: &corev1.NodeSelector{
			NodeSelectorTerms: []corev1.NodeSelectorTerm{{
				MatchFields: []corev1.NodeSelectorRequirement{{
					Key:      "metadata.name",
					Operator: corev1.NodeSelectorOpIn,
					Values:   []string{node},
				}},
			}},
		},
	}}
}
