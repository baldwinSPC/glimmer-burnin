package controller

import (
	"sort"
	"strings"

	corev1 "k8s.io/api/core/v1"

	burninv1alpha1 "github.com/baldwinSPC/glimmer-burnin/api/v1alpha1"
	"github.com/baldwinSPC/glimmer-burnin/pkg/identity"
)

// Foreign cordons: somebody else taking a node out of service while a run holds
// it.
//
// A release restores the schedulability the run FOUND (priorUnschedulable), and
// that is right for every cordon this operator can attribute. The one it cannot
// is a cordon placed on a node the run is already holding: the node is
// unschedulable already, so cordoning it again changes nothing the operator can
// read, and the release used to put the node back in service. A controller that
// quarantines a node on a fault and does not repeat the cordon for a fault it
// has already handled then loses that node to the scheduler.
//
// A bare `kubectl cordon` is still invisible, and nothing here pretends
// otherwise. What this reads is the node SAYING it was taken out of service:
//
//   - a NoSchedule or NoExecute taint;
//   - an annotation whose name says cordon or quarantine, which is what fault
//     controllers write beside the cordon they place;
//   - AnnotationKeepCordonedKey(), the generic statement any controller or
//     person can write so that no product's own keys need to be known here.
//
// Each counts only when it was NOT on the node when the run started
// (status.priorCordonMarkers). A marker already there is part of the state the
// run found, and the run restores that state exactly as before — a GPU node's
// standing dedicated-workload taint must not turn every burn-in into a
// permanent cordon.
//
// Excluded, because they say nothing about anybody's intent: this operator's
// own keys, and the taints the node lifecycle controller and the cloud provider
// set and clear from a node's CONDITION. A kubelet restart during a soak puts
// not-ready:NoExecute on the node for a minute; latching that into a cordon
// would strand the node over a blip. out-of-service is the exception, since an
// administrator sets it.

// conditionTaints are the taints Kubernetes itself manages from a node's
// condition. They come and go with node health and are not a decision.
var conditionTaints = map[string]bool{
	corev1.TaintNodeNotReady:                         true,
	corev1.TaintNodeUnreachable:                      true,
	corev1.TaintNodeUnschedulable:                    true,
	corev1.TaintNodeMemoryPressure:                   true,
	corev1.TaintNodeDiskPressure:                     true,
	corev1.TaintNodeNetworkUnavailable:               true,
	corev1.TaintNodePIDPressure:                      true,
	"node.cloudprovider.kubernetes.io/uninitialized": true,
	"node.cloudprovider.kubernetes.io/shutdown":      true,
}

// ownKey reports whether key is one of this operator's own (burnin.<domain>/…).
func ownKey(key string) bool {
	return strings.HasPrefix(key, identity.OwnDomain(identity.Domain())+"/")
}

// cordonMarkers lists, sorted, what the node carries that says somebody wants
// it out of service: taints as "<key>:<effect>", annotations as their key.
// Taint keys and annotation keys cannot contain ':', so the two never collide.
func cordonMarkers(node *corev1.Node) []string {
	var out []string
	for _, t := range node.Spec.Taints {
		if t.Effect != corev1.TaintEffectNoSchedule && t.Effect != corev1.TaintEffectNoExecute {
			continue
		}
		if conditionTaints[t.Key] || ownKey(t.Key) {
			continue
		}
		out = append(out, t.Key+":"+string(t.Effect))
	}
	for k := range node.Annotations {
		if k == burninv1alpha1.AnnotationKeepCordonedKey() {
			out = append(out, k)
			continue
		}
		if ownKey(k) {
			continue
		}
		name := strings.ToLower(k[strings.LastIndex(k, "/")+1:])
		if strings.Contains(name, "cordon") || strings.Contains(name, "quarantine") {
			out = append(out, k)
		}
	}
	sort.Strings(out)
	return out
}

// foreignCordonMarkers is what the node carries now that it did not carry when
// the run found it: the evidence that somebody took it out of service while the
// run held it. It is nil for a node the run has no start-time reading of — a
// target that did not exist at start, or a run started under an operator that
// took none — which is restored as before.
func foreignCordonMarkers(run *burninv1alpha1.BurnInRun, node *corev1.Node) []string {
	if _, read := run.Status.PriorUnschedulable[node.Name]; !read {
		return nil
	}
	before := map[string]bool{}
	for _, m := range run.Status.PriorCordonMarkers[node.Name] {
		before[m] = true
	}
	var out []string
	for _, m := range cordonMarkers(node) {
		if !before[m] {
			out = append(out, m)
		}
	}
	return out
}

// releaseTarget is the schedulability a release puts the node back to, and the
// foreign markers that decided it, if any did. A run that found the node
// schedulable leaves it cordoned when somebody marked it out of service while
// the run held it; in every other case it restores what the run found.
func releaseTarget(run *burninv1alpha1.BurnInRun, node *corev1.Node) (bool, []string) {
	prior := restoredUnschedulable(run, node)
	if prior {
		return true, nil
	}
	if foreign := foreignCordonMarkers(run, node); len(foreign) > 0 {
		return true, foreign
	}
	return false, nil
}

// keepCordonedMessage is the Event text for a release that left a node cordoned
// on somebody else's word. It names the markers, and the keep-cordoned reason
// when one was given, so the node's history says who kept it.
func keepCordonedMessage(node *corev1.Node, foreign []string) string {
	msg := "left node " + node.Name + " cordoned: marked out of service during the run by " + strings.Join(foreign, ", ")
	if reason := node.Annotations[burninv1alpha1.AnnotationKeepCordonedKey()]; reason != "" {
		msg += " (" + reason + ")"
	}
	return msg
}
