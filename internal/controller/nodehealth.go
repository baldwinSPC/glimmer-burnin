package controller

import (
	"context"
	"fmt"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/log"

	burninv1alpha1 "github.com/baldwinSPC/glimmer-burnin/api/v1alpha1"
	"github.com/baldwinSPC/glimmer-burnin/pkg/runner"
)

// ─── A node lost under load ───────────────────────────────────────────────────
//
// A node that drops out WHILE A BURN-IN IS LOADING IT is the outcome a burn-in
// exists to provoke: a power supply that cannot hold the board at full draw, a
// VRM that trips, a part that thermal-shuts the host down. Before this it was
// recorded as nothing at all — the pod sat on a node the control plane could no
// longer reach until the deadline, and the result read as an Error, which is
// retried and so put the same failing part back under load as if nothing had
// been observed.
//
// Two readings of the node's Ready condition are told apart, because they mean
// different things:
//
//   - Ready=False: the KUBELET on that node reports the node itself unhealthy
//     (runtime down, PLEG stuck, the node's own conditions). The node is
//     answering and says it is not well, under load. That is a statement about
//     the machine, and it is a Fail: NodeLostUnderLoad.
//   - Ready=Unknown: the control plane has LOST CONTACT. That is just as
//     consistent with a switch, a cable or an apiserver problem as with the
//     node, and nothing here can tell them apart — so it is an Error,
//     NodeUnreachable, and an interruption (see chargeInterruption), never a
//     Fail. Indicting a part for its network is the confusion Error exists to
//     prevent.
//
// Both only count when the transition happened AFTER the load started, and only
// once it has held for nodeLostGrace: a kubelet restart or a brief flap is not
// a lost node, and a node that was already NotReady before the pod started is a
// placement problem, not a finding.

// nodeLostGrace is how long a node must stay not-Ready, after going not-Ready
// during the load window, before it is judged.
const nodeLostGrace = 3 * time.Minute

const (
	// nodeLostCause leads the Fail for a node that reported itself not Ready
	// while loaded.
	nodeLostCause = "NodeLostUnderLoad"
	// nodeUnreachableCause leads the Error for a node the control plane lost
	// contact with while loaded.
	nodeUnreachableCause = "NodeUnreachable"
)

// nodeLostUnderLoad judges the nodes of one execution unit whose load started
// at `since`. It returns the result to record and true when one of them has
// been lost; the caller records it and defers destroying the pods until that
// record is durable, as for an overdue pod.
func (r *BurnInRunReconciler) nodeLostUnderLoad(ctx context.Context, nodes []string, since *time.Time) (runner.Result, bool) {
	if since == nil {
		return runner.Result{}, false
	}
	now := r.now()
	for _, name := range nodes {
		var node corev1.Node
		if err := r.Get(ctx, types.NamespacedName{Name: name}, &node); err != nil {
			// A read that fails is not evidence about the node; the next pass
			// asks again, and the heartbeat watchdog still bounds a hang.
			continue
		}
		cond := readyCondition(&node)
		if cond == nil || cond.Status == corev1.ConditionTrue {
			continue
		}
		went := cond.LastTransitionTime.Time
		if went.IsZero() || went.Before(*since) || now.Sub(went) < nodeLostGrace {
			continue
		}
		detail := strings.TrimSpace(strings.Join([]string{cond.Reason, cond.Message}, ": "))
		if cond.Status == corev1.ConditionFalse {
			return runner.Result{
				Verdict: runner.VerdictFail,
				Message: fmt.Sprintf("%s: node %s reported itself NotReady (%s) %s into its load window and stayed "+
					"NotReady for %s — the node failed while it was being loaded",
					nodeLostCause, name, detail, went.Sub(*since).Round(time.Second), now.Sub(went).Round(time.Second)),
			}, true
		}
		return runner.Result{
			Verdict: runner.VerdictError,
			Message: fmt.Sprintf("%s: the control plane lost contact with node %s (%s) %s into its load window, "+
				"for %s — the node, its network or the control plane; nothing here can tell which; no verdict",
				nodeUnreachableCause, name, detail, went.Sub(*since).Round(time.Second), now.Sub(went).Round(time.Second)),
		}, true
	}
	return runner.Result{}, false
}

// loadStart is when a pod's load window began, or nil if it has not.
func loadStart(pod *corev1.Pod) *time.Time {
	if pod == nil || pod.Status.StartTime == nil {
		return nil
	}
	t := pod.Status.StartTime.Time
	return &t
}

func readyCondition(node *corev1.Node) *corev1.NodeCondition {
	for i := range node.Status.Conditions {
		if node.Status.Conditions[i].Type == corev1.NodeReady {
			return &node.Status.Conditions[i]
		}
	}
	return nil
}

// ─── Pause on drain ───────────────────────────────────────────────────────────
//
// Between two segments of a soak there is a moment with no pod, and launching
// the next segment onto a node that is being drained, or that is not Ready,
// only buys an eviction or an unschedulable pod — an interruption the soak
// pays for and a window it does not measure. So the next segment WAITS: the
// result stays open, the node stays held (holdingNodes reads the open result),
// and nothing is charged to any budget. It resumes on the first pass the node
// is fit again. The run's own deadline still bounds the wait.
//
// "Draining" is read from TAINTS the runner pod would not tolerate — the
// node lifecycle's not-ready/unreachable taints, the out-of-service taint, an
// autoscaler's or a node manager's ToBeDeleted/disrupted taints — never from
// Unschedulable alone, because this operator's own cordon sets that and the
// runner tolerates it by design.

// nodeUnfit says why a soak's next segment should not launch on a node yet, or
// "" when it may.
func (r *BurnInRunReconciler) nodeUnfit(ctx context.Context, run *burninv1alpha1.BurnInRun, name string) string {
	var node corev1.Node
	if err := r.Get(ctx, types.NamespacedName{Name: name}, &node); err != nil {
		return "" // not this function's question; the launch path handles a missing node
	}
	if c := readyCondition(&node); c != nil && c.Status != corev1.ConditionTrue {
		return fmt.Sprintf("node %s is not Ready (%s)", name, c.Status)
	}
	tolerations := runnerTolerations(run.Spec.Target.Tolerations)
	for i := range node.Spec.Taints {
		taint := &node.Spec.Taints[i]
		if taint.Effect == corev1.TaintEffectPreferNoSchedule {
			continue
		}
		tolerated := false
		for j := range tolerations {
			if tolerations[j].ToleratesTaint(log.FromContext(ctx), taint, false) {
				tolerated = true
				break
			}
		}
		if !tolerated {
			return fmt.Sprintf("node %s carries the taint %s", name, taint.ToString())
		}
	}
	return ""
}

// pauseSegment reports whether the next segment of an open soak must wait for
// its nodes, recording why on the result. The bool says the soak is paused;
// changed says the result's message was rewritten and a status write is owed.
func (r *BurnInRunReconciler) pauseSegment(ctx context.Context, run *burninv1alpha1.BurnInRun, res *burninv1alpha1.TestResult, nodes []string) (paused, changed bool) {
	if res == nil || res.SegmentsRequired <= 0 || len(res.Attempts) == 0 || res.Phase.IsTerminal() {
		return false, false
	}
	for _, n := range nodes {
		if why := r.nodeUnfit(ctx, run, n); why != "" {
			msg := fmt.Sprintf("soak paused before segment %d: %s; it resumes when the node is fit again",
				res.SegmentsCompleted+1, why)
			if res.Message == msg {
				return true, false
			}
			res.Message = msg
			return true, true
		}
	}
	return false, false
}
