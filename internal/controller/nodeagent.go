package controller

import (
	"context"
	"maps"
	"path"
	"slices"
	"strconv"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/log"

	burninv1alpha1 "github.com/baldwinSPC/glimmer-burnin/api/v1alpha1"
	"github.com/baldwinSPC/glimmer-burnin/pkg/contract"
	"github.com/baldwinSPC/glimmer-burnin/pkg/nodeagent"
	"github.com/baldwinSPC/glimmer-burnin/pkg/nodetelemetry"
	"github.com/baldwinSPC/glimmer-burnin/pkg/runner"
)

// Node telemetry in a cluster, through the node agent (#647).
//
// `burnin run` samples the node itself and folds each attempt's window into
// the node* metrics. A runner pod cannot: the sampler reads host sysfs and
// procfs, and the runner holds no grant for that. The node agent already
// does, so when the profile sets spec.nodeAgent every runner pod gets one
// more container, a NATIVE SIDECAR (an initContainer with restartPolicy
// Always) running `burnin agent window`:
//
//   - it starts before the runner, and opens a window on the agent's socket;
//   - the kubelet stops it only after the runner has exited, and it then closes
//     the window and leaves the node* aggregates as its termination message;
//   - the pod reaches a terminal phase only once it has stopped, so the
//     message is in the pod status the operator already holds when it
//     harvests. No log read, no socket and no grant of the operator's own.
//
// Absent, never zero. Whenever the window cannot be shown to cover the whole
// runner (no agent, no message, a sidecar that restarted or opened late), NO
// node* metric is merged, so a gate on one fails closed exactly as it does
// with no agent installed. A metric the agent could not measure is merged as
// unmeasurable, as `burnin run` does.
//
// Security. The sidecar mounts only the socket directory, read-only, runs as
// uid 65532 with spec.nodeAgent.socketGroup as its group (the agent's
// --socket-gid, the socket being 0660), drops every capability and cannot
// escalate. The runner container gets neither the mount nor the group, except
// in a kind that reads the socket itself (withNodeAgentSocket, below).

// nodeAgentNotTaken prefixes the note a result carries when its window was
// not merged.
const nodeAgentNotTaken = "node telemetry window not merged, so no node* metric was reported: "

// nodeAgentContainer is the sidecar's container name.
const nodeAgentContainer = "node-telemetry"

const (
	nodeAgentVolume     = "node-agent-socket"
	nodeAgentDefaultDir = "/run/glimmer-burnin"
	nodeAgentUID        = int64(65532)
)

// withNodeAgent adds the window sidecar to a runner pod. A nil spec leaves
// the pod untouched.
//
// since is the run's start. The sidecar passes it to the agent, whose window
// then also reports nodeUncleanStops: the boots of this node that ended
// without a clean stop since the run began (pkg/nodeagent/boots.go), so a
// node that hard-locked mid-run and came back carries that into every later
// test. With no start, or a record that does not cover the run, the metric
// is omitted and a gate on it fails closed.
func withNodeAgent(pod *corev1.Pod, na *burninv1alpha1.NodeAgentSpec, test string, attempt int32, since *metav1.Time) {
	if pod == nil || na == nil {
		return
	}
	dir, gid := nodeAgentSocket(na)
	// OrCreate, not Directory: on a node with no agent the pod must still
	// start, so the runner runs and the sidecar reports the window
	// unavailable. Directory would hold the pod in ContainerCreating.
	dirType := corev1.HostPathDirectoryOrCreate
	always := corev1.ContainerRestartPolicyAlways
	f, t := false, true
	uid := nodeAgentUID
	pod.Spec.Volumes = append(pod.Spec.Volumes, corev1.Volume{
		Name:         nodeAgentVolume,
		VolumeSource: corev1.VolumeSource{HostPath: &corev1.HostPathVolumeSource{Path: dir, Type: &dirType}},
	})
	command := []string{"/burnin", "agent", "window",
		"--socket=" + path.Join(dir, "agent.sock"),
		"--test=" + test,
		"--attempt=" + strconv.Itoa(int(attempt)),
	}
	if since != nil && !since.IsZero() {
		command = append(command, "--since="+since.UTC().Format(time.RFC3339))
	}
	pod.Spec.InitContainers = append(pod.Spec.InitContainers, corev1.Container{
		Name:          nodeAgentContainer,
		Image:         na.Image,
		Command:       command,
		RestartPolicy: &always,
		// The default, stated: the result travels in this file.
		TerminationMessagePath:   corev1.TerminationMessagePathDefault,
		TerminationMessagePolicy: corev1.TerminationMessageReadFile,
		VolumeMounts:             []corev1.VolumeMount{{Name: nodeAgentVolume, MountPath: dir, ReadOnly: true}},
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
			RunAsNonRoot:             &t,
			AllowPrivilegeEscalation: &f,
			Privileged:               &f,
			ReadOnlyRootFilesystem:   &t,
			Capabilities:             &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}},
		},
	})
}

// The agent's socket in the runner (#647).
//
// host-health can read the kernel log through the agent when the agent's
// socket is mounted into it, and then needs neither privileged: true nor
// runAsUser: 0 for Xid, MCE, EDAC and AER records. Before this a profile had
// to declare that mount itself, as a hostPath plus a supplementalGroup. With
// spec.nodeAgent set the operator now does it for the kinds that read the
// socket (nodeAgentSocketKinds): the socket directory, read-only, the
// socket's group, and BURNIN_NODE_AGENT_SOCKET naming the socket.
//
// FAIL CLOSED. host-health decides on whether anything is at the socket path:
// with nothing there it reads the kernel log directly. The socket directory is
// DirectoryOrCreate (the sidecar's own volume), so on a node where the agent
// is not running the runner would see an empty directory and quietly take the
// narrower path the profile was written to avoid. So the runner also mounts
// the socket itself, as a hostPath of type Socket at an inert path: the
// kubelet does not start the pod until the agent's socket exists on the node.
// The pod is held in ContainerCreating, and once its window has passed the
// overdue sweep records the attempt as an Error, as for any pod that never
// starts (a fault watcher that never ran is an Error too). A stale socket left
// by a dead agent passes the kubelet's check, and the runner, which cannot
// connect, reports the node unjudged.
//
// The runner reads the socket through the directory mount, not the Socket
// mount: an agent that restarts replaces the socket, and a bind mount of the
// old one would stay dead for the rest of the pod.

// nodeAgentSocketEnv names the socket to the runner. It is host-health's
// envNodeAgentSocket (runners/host-health/agentlog.go, #1051): the two must
// agree, and the runner treats anything at that path as its only kernel-log
// source.
const nodeAgentSocketEnv = "BURNIN_NODE_AGENT_SOCKET"

const (
	// nodeAgentSocketFile is the socket's name in SocketDir (pkg/nodeagent
	// serves /run/glimmer-burnin/agent.sock by default).
	nodeAgentSocketFile = "agent.sock"
	// nodeAgentReadyVolume is the Socket-typed hostPath that holds the pod
	// until the agent's socket exists.
	nodeAgentReadyVolume = "node-agent-socket-ready"
	// nodeAgentReadyMountPath is where that volume lands in the runner: at
	// the root, so never inside the read-only SocketDir mount. Nothing reads
	// it.
	nodeAgentReadyMountPath = "/burnin-node-agent-ready.sock"
)

// nodeAgentSocketKinds are the kinds whose runner reads the agent's socket.
var nodeAgentSocketKinds = map[burninv1alpha1.TestKind]bool{
	burninv1alpha1.KindHostHealth: true,
}

// nodeAgentSocket returns the socket directory and group a spec resolves to.
// The CRD defaults both; a spec that bypassed defaulting gets the same.
func nodeAgentSocket(na *burninv1alpha1.NodeAgentSpec) (string, int64) {
	dir, gid := na.SocketDir, na.SocketGroup
	if dir == "" {
		dir = nodeAgentDefaultDir
	}
	if gid <= 0 {
		gid = burninv1alpha1.DefaultNodeAgentSocketGroup
	}
	return dir, gid
}

// withNodeAgentSocket mounts the agent's socket into the runner container of
// a pod whose kind reads it. A nil spec, or any other kind, leaves the pod
// untouched.
func withNodeAgentSocket(pod *corev1.Pod, na *burninv1alpha1.NodeAgentSpec, kind burninv1alpha1.TestKind) {
	if pod == nil || na == nil || !nodeAgentSocketKinds[kind] {
		return
	}
	var c *corev1.Container
	for i := range pod.Spec.Containers {
		if pod.Spec.Containers[i].Name == "runner" {
			c = &pod.Spec.Containers[i]
		}
	}
	if c == nil {
		return
	}
	dir, gid := nodeAgentSocket(na)
	sock := path.Join(dir, nodeAgentSocketFile)

	// The directory: the sidecar's volume, added here when the pod has none
	// (a fault watcher).
	if !slices.ContainsFunc(pod.Spec.Volumes, func(v corev1.Volume) bool { return v.Name == nodeAgentVolume }) {
		dirType := corev1.HostPathDirectoryOrCreate
		pod.Spec.Volumes = append(pod.Spec.Volumes, corev1.Volume{
			Name:         nodeAgentVolume,
			VolumeSource: corev1.VolumeSource{HostPath: &corev1.HostPathVolumeSource{Path: dir, Type: &dirType}},
		})
	}
	// A profile written before this declared the mount itself; two mounts at
	// one path is an invalid pod, and the profile's already does the job.
	if !slices.ContainsFunc(c.VolumeMounts, func(m corev1.VolumeMount) bool { return path.Clean(m.MountPath) == path.Clean(dir) }) {
		c.VolumeMounts = append(c.VolumeMounts, corev1.VolumeMount{Name: nodeAgentVolume, MountPath: dir, ReadOnly: true})
	}

	// The gate: no socket on the node, no pod start.
	sockType := corev1.HostPathSocket
	pod.Spec.Volumes = append(pod.Spec.Volumes, corev1.Volume{
		Name:         nodeAgentReadyVolume,
		VolumeSource: corev1.VolumeSource{HostPath: &corev1.HostPathVolumeSource{Path: sock, Type: &sockType}},
	})
	c.VolumeMounts = append(c.VolumeMounts, corev1.VolumeMount{
		Name: nodeAgentReadyVolume, MountPath: nodeAgentReadyMountPath, ReadOnly: true,
	})

	// The socket is mode 0660, so the runner needs its group. Pod-level,
	// where Kubernetes puts supplemental groups.
	if pod.Spec.SecurityContext == nil {
		pod.Spec.SecurityContext = &corev1.PodSecurityContext{}
	}
	if !slices.Contains(pod.Spec.SecurityContext.SupplementalGroups, gid) {
		pod.Spec.SecurityContext.SupplementalGroups = append(pod.Spec.SecurityContext.SupplementalGroups, gid)
	}

	// First, so a spec.runner.env naming another socket still wins (the
	// kubelet takes the last duplicate).
	c.Env = append([]corev1.EnvVar{{Name: nodeAgentSocketEnv, Value: sock}}, c.Env...)
}

func hasNodeAgentSidecar(pod *corev1.Pod) bool {
	for _, c := range pod.Spec.InitContainers {
		if c.Name == nodeAgentContainer {
			return true
		}
	}
	return false
}

// nodeAgentWindow returns the node* metrics the sidecar left on a terminated
// pod, or nil and why there are none to take.
func nodeAgentWindow(pod *corev1.Pod) (map[string]string, string) {
	var side *corev1.ContainerStatus
	for i := range pod.Status.InitContainerStatuses {
		if pod.Status.InitContainerStatuses[i].Name == nodeAgentContainer {
			side = &pod.Status.InitContainerStatuses[i]
		}
	}
	if side == nil {
		return nil, "the window sidecar has no status"
	}
	if side.RestartCount > 0 {
		return nil, "the window sidecar restarted, so its window does not cover the whole test"
	}
	term := side.State.Terminated
	if term == nil {
		return nil, "the window sidecar had not terminated"
	}
	w, err := nodeagent.DecodeTermination(term.Message)
	if err != nil {
		return nil, err.Error()
	}
	if w.Unavailable != "" {
		return nil, w.Unavailable
	}
	// Container start times have one-second resolution, so a window opened
	// in the same second as the runner started is taken to precede it.
	if started := runnerStartedAt(pod); !started.IsZero() && w.Opened.Truncate(time.Second).After(started) {
		return nil, "the window opened at " + w.Opened.Format(time.RFC3339Nano) +
			", after the runner started at " + started.Format(time.RFC3339)
	}
	// Only registered node* names: the message is a channel into the
	// verdict, and nothing arriving on it may stand in for a runner's metric.
	node := map[string]bool{}
	for _, n := range contract.NodeTelemetryMetrics() {
		node[n] = true
	}
	out := map[string]string{}
	for k, v := range w.Metrics {
		if node[k] {
			out[k] = v
		}
	}
	if len(out) == 0 {
		return nil, "the window sidecar reported no node-telemetry metric"
	}
	return out, ""
}

func runnerStartedAt(pod *corev1.Pod) time.Time {
	for _, cs := range pod.Status.ContainerStatuses {
		if cs.Name != "runner" {
			continue
		}
		switch {
		case cs.State.Terminated != nil:
			return cs.State.Terminated.StartedAt.Time
		case cs.State.Running != nil:
			return cs.State.Running.StartedAt.Time
		}
	}
	return time.Time{}
}

// mergeNodeAgentWindow adds the window's node* metrics to a harvested result,
// under pkg/nodetelemetry's MergeInto rule: never over a name the runner
// reported, n/a as unmeasurable. Nothing is merged into a result that
// reported nothing (it is judged unmeasured), from a pod with no sidecar, or
// from a window that cannot be shown to cover the runner.
func mergeNodeAgentWindow(ctx context.Context, pod *corev1.Pod, parsed runner.Result) runner.Result {
	if !hasNodeAgentSidecar(pod) || parsed.ReportedNothing() {
		return parsed
	}
	agg, why := nodeAgentWindow(pod)
	if agg == nil {
		// Recorded on the result, not only logged: a gate on a node* metric
		// then fails closed with the reason beside it (a truncated message,
		// an unreachable agent) instead of only "metric missing".
		log.FromContext(ctx).Info("node telemetry window not taken; node* metrics omitted", "pod", pod.Name, "reason", why)
		note := nodeAgentNotTaken + why
		if parsed.Message == "" {
			parsed.Message = note
		} else {
			parsed.Message += " [" + note + "]"
		}
		return parsed
	}
	metrics := maps.Clone(parsed.Metrics)
	if metrics == nil {
		metrics = map[string]string{}
	}
	unmeasurable := maps.Clone(parsed.Unmeasurable)
	if unmeasurable == nil {
		unmeasurable = map[string]bool{}
	}
	nodetelemetry.MergeInto(metrics, unmeasurable, agg)
	parsed.Metrics, parsed.Unmeasurable = metrics, unmeasurable
	return parsed
}
