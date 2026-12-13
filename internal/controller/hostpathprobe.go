package controller

import (
	"fmt"
	"path"
	"sort"
	"strconv"
	"strings"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"

	burninv1alpha1 "github.com/baldwinSPC/glimmer-burnin/api/v1alpha1"
	"github.com/baldwinSPC/glimmer-burnin/pkg/runner"
	"github.com/baldwinSPC/glimmer-burnin/pkg/runnerimages"
)

// A WRITABLE HOST PATH THE RUNNER CANNOT WRITE, in a cluster (#1137).
//
// disk-io and disk-soak write under the directory their DISK_IO_PATH or
// DISK_SOAK_PATH names, mounted from a writable hostPaths entry. fsGroup does
// not apply to hostPath volumes, so a scratch directory made with `sudo mkdir`
// (root:root 0755) stays unwritable for the runner's uid, and the test used to
// Error deep inside the runner after its pod had started, with nothing naming
// the uid or the fix, on every node that has the same directory.
//
// So a pod whose test writes under a hostPath gets one more initContainer,
// hostpath-probe, which runs FIRST and as the runner's uid, with the pod's
// supplementalGroups, mounts the same volume read-write and creates and
// removes one file. If it cannot, the runner never starts and the attempt is an
// Error that names the uid:gid, the directory and the fix (the wording
// `burnin run` gives, runner.WriteFixHint). It reports no measurement, and it
// is a configuration Error: the retry budget is not spent on it, because
// nothing about the hardware or the cluster will change on a second pod.
//
// The operator never changes ownership or mode of a host path, and the probe
// only ever creates and removes its own file.
//
// The probe runs from the operator's own image, which already carries /burnin
// (the node agent's DaemonSet runs from it too): the runner images are
// distroless and have no shell or touch, and a second image would be one more
// pin to publish, sign and hardware-verify. The manager is told it with
// --hostpath-probe-image. Without it no probe is added and the runner's own
// "could not write" Error stands, as before.
//
// Where the runner's uid is not known from the spec (a custom kind with no
// runAsUser, whose uid is the image's own USER) there is no probe: a probe as
// some other uid would assert nothing about the runner.

const (
	// hostPathProbeContainer is the init container's name.
	hostPathProbeContainer = "hostpath-probe"
	// hostPathNotWritable leads the Error's message, and is how the retry rule
	// recognises it.
	hostPathNotWritable = "HostPathNotWritable:"
)

// probeTarget is a directory a writable mount exposes and a *_PATH variable
// names.
type probeTarget struct {
	container string // the directory in the runner container
	host      string // the same directory on the node
	env       string // the variable that names it
	volume    string // the pod volume that carries it
	mount     string // where that volume is mounted
}

// hostPathProbeTargets are the directories a test's runner is told to write
// under: DISK_IO_PATH, DISK_SOAK_PATH, and any runner's own *_PATH, where a
// writable hostPaths entry exposes them. A writable mount no variable names (a
// device directory) is not a scratch directory and is not probed. A
// comma-separated value is each of its entries. Sorted by container path.
func hostPathProbeTargets(spec *burninv1alpha1.BurnInTestSpec) []probeTarget {
	if spec == nil || spec.Runner == nil {
		return nil
	}
	var out []probeTarget
	seen := map[string]bool{}
	for _, e := range spec.Runner.Env {
		if !strings.HasSuffix(e.Name, "_PATH") {
			continue
		}
		for _, entry := range strings.Split(e.Value, ",") {
			entry = strings.TrimSpace(entry)
			if !path.IsAbs(entry) {
				continue
			}
			entry = path.Clean(entry)
			for i, m := range spec.Runner.HostPaths {
				if hostPathReadOnly(m) {
					continue
				}
				t := path.Clean(m.MountPath)
				rel, ok := strings.CutPrefix(entry, t)
				if !ok || (rel != "" && !strings.HasPrefix(rel, "/") && t != "/") {
					continue
				}
				if !seen[entry] {
					seen[entry] = true
					out = append(out, probeTarget{
						container: entry,
						host:      path.Join(m.Path, rel),
						env:       e.Name,
						volume:    hostPathVolumeName(i, m.MountPath),
						mount:     m.MountPath,
					})
				}
				break
			}
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].container < out[j].container })
	return out
}

// probeIdentity is the uid:gid the runner container runs as, when the spec
// says. An explicit runAsUser is that uid, and a root runner needs no probe.
// Otherwise a kind whose posture is non-root runs as the image's USER, which
// every such image sets to runnerimages.NonRootUID (TestNonRootKindsShip
// NonRootImages). The gid is that of the shipped images too.
func probeIdentity(spec *burninv1alpha1.BurnInTestSpec) (uid, gid int64, ok bool) {
	switch {
	case spec.Runner != nil && spec.Runner.RunAsUser != nil:
		if *spec.Runner.RunAsUser == 0 {
			return 0, 0, false
		}
		return *spec.Runner.RunAsUser, runnerimages.NonRootUID, true
	case runnerimages.PostureFor(spec.Kind).NonRoot:
		return runnerimages.NonRootUID, runnerimages.NonRootUID, true
	}
	return 0, 0, false
}

// withHostPathProbe adds the probe initContainer to a runner pod, first in the
// list so that nothing else (a Prepare copy, the node agent's window) starts
// for a pod that cannot run. A no-op with no image, no writable scratch
// directory, or a runner uid the spec does not give.
func withHostPathProbe(pod *corev1.Pod, image string, spec *burninv1alpha1.BurnInTestSpec) {
	if pod == nil || image == "" {
		return
	}
	targets := hostPathProbeTargets(spec)
	uid, gid, ok := probeIdentity(spec)
	if len(targets) == 0 || !ok {
		return
	}
	args := []string{"hostpath-probe"}
	var mounts []corev1.VolumeMount
	mounted := map[string]bool{}
	for _, t := range targets {
		args = append(args, t.container)
		if !mounted[t.volume] {
			mounted[t.volume] = true
			mounts = append(mounts, corev1.VolumeMount{Name: t.volume, MountPath: t.mount})
		}
	}
	f, tr := false, true
	probe := corev1.Container{
		Name:         hostPathProbeContainer,
		Image:        image,
		Command:      []string{"/burnin"},
		Args:         args,
		VolumeMounts: mounts,
		// What the probe says on failure is the termination message.
		TerminationMessagePolicy: corev1.TerminationMessageFallbackToLogsOnError,
		Resources: corev1.ResourceRequirements{
			Requests: corev1.ResourceList{
				corev1.ResourceCPU:    resource.MustParse("5m"),
				corev1.ResourceMemory: resource.MustParse("16Mi"),
			},
			Limits: corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("64Mi")},
		},
		SecurityContext: &corev1.SecurityContext{
			RunAsUser:                &uid,
			RunAsGroup:               &gid,
			RunAsNonRoot:             &tr,
			AllowPrivilegeEscalation: &f,
			Privileged:               &f,
			ReadOnlyRootFilesystem:   &tr,
			Capabilities:             &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}},
		},
	}
	pod.Spec.InitContainers = append([]corev1.Container{probe}, pod.Spec.InitContainers...)
}

// hostPathProbeFailure is what the probe said, when it ran and could not write
// a directory. Any other end for the init container (an image that would not
// pull, a bad argument) is not this, and takes the generic path.
func hostPathProbeFailure(pod *corev1.Pod) (detail string, failed bool) {
	if pod == nil {
		return "", false
	}
	for _, cs := range pod.Status.InitContainerStatuses {
		if cs.Name != hostPathProbeContainer {
			continue
		}
		if term := cs.State.Terminated; term != nil && term.ExitCode == runner.HostPathProbeExit {
			return strings.TrimSpace(term.Message), true
		}
	}
	return "", false
}

// hostPathNotWritableMessage is the attempt's Error: the uid:gid, the
// directory, why, and the fix. detail is the probe's own termination message,
// one "dir: error" line per directory it could not write; the directories it
// names are the ones reported, and all of the test's are when it names none.
func hostPathNotWritableMessage(spec *burninv1alpha1.BurnInTestSpec, detail string) string {
	uid, gid, _ := probeIdentity(spec)
	owner := strconv.FormatInt(uid, 10) + ":" + strconv.FormatInt(gid, 10)
	targets := hostPathProbeTargets(spec)
	var named []probeTarget
	for _, t := range targets {
		if strings.Contains(detail, t.container+":") {
			named = append(named, t)
		}
	}
	if len(named) == 0 {
		named = targets
	}
	dirs := make([]string, len(named))
	for i, t := range named {
		dirs[i] = fmt.Sprintf("%s (%s)", t.host, t.env)
	}
	msg := fmt.Sprintf("%s the runner runs as %s and cannot write %s on the node, so the runner was not started and nothing was measured",
		hostPathNotWritable, owner, strings.Join(dirs, ", "))
	if detail != "" {
		msg += " [probe: " + clampPodDetail(detail) + "]"
	}
	msg += ". "
	if len(named) > 0 {
		msg += runner.WriteFixHint(owner, named[0].host)
	}
	return msg + ". fsGroup does not apply to hostPath volumes, and the operator never changes a host path's owner or mode. " +
		"This is a configuration fault, not hardware: the attempt is not retried"
}
