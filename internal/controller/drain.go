package controller

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	policyv1 "k8s.io/api/policy/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	burninv1alpha1 "github.com/baldwinSPC/glimmer-burnin/api/v1alpha1"
	"github.com/baldwinSPC/glimmer-burnin/pkg/runner"
)

// Drain before load: spec.target.drain. Issue #633.
//
// The cordon keeps NEW workload off a node under burn-in; it does nothing about
// workload that was already there, which then shares the hardware with a test
// that saturates it on purpose — the tenant is starved and the measurement is
// contaminated. The drain policy is the answer: refuse such a node (the
// default), or evict what is on it before the runner pod exists (opt-in).
//
// Eviction goes through the Eviction API and never through a delete, because
// the Eviction API is what honours a PodDisruptionBudget. A budget that forbids
// the eviction makes the apiserver answer 429, and that is not an error here:
// the node stays cordoned, nothing new lands on it, and the next pass asks
// again, until spec.target.drain.timeoutSeconds. A budget is somebody's
// statement about how much of THEIR service may be down at once, and a burn-in
// has no standing to overrule it.
//
// ORDER, for the reason cordonNode states: the node is cordoned FIRST, then
// drained, then loaded. Draining an uncordoned node is a loop — the scheduler
// puts the evicted workload's replacement straight back.

// drainPodNodeField is the pod field selector a node's pods are listed by.
const drainPodNodeField = "spec.nodeName"

// drainTimeout resolves spec.target.drain.timeoutSeconds.
func drainTimeout(d *burninv1alpha1.DrainSpec) time.Duration {
	if d == nil || d.TimeoutSeconds == nil || *d.TimeoutSeconds <= 0 {
		return burninv1alpha1.DefaultDrainTimeoutSeconds * time.Second
	}
	return time.Duration(*d.TimeoutSeconds) * time.Second
}

// ignoreDaemonSets resolves spec.target.drain.ignoreDaemonSets (default true).
func ignoreDaemonSets(d *burninv1alpha1.DrainSpec) bool {
	return d == nil || d.IgnoreDaemonSets == nil || *d.IgnoreDaemonSets
}

// isDeviceResource reports whether a resource name is an extended resource —
// a device a plugin advertises, `<domain>/<name>` outside kubernetes.io.
//
// Vendor-neutral by construction: no vendor's domain is named. Native
// resources (cpu, memory, ephemeral-storage, hugepages-*) carry no domain, and
// the kubernetes.io domains are the platform's own.
func isDeviceResource(name corev1.ResourceName) bool {
	s := string(name)
	i := strings.Index(s, "/")
	if i <= 0 {
		return false
	}
	domain := s[:i]
	return domain != "kubernetes.io" && !strings.HasSuffix(domain, ".kubernetes.io")
}

// holdsDevice reports whether any container of a pod requests or limits a
// device.
func holdsDevice(pod *corev1.Pod) bool {
	containers := append(append([]corev1.Container(nil), pod.Spec.InitContainers...), pod.Spec.Containers...)
	for _, c := range containers {
		for name := range c.Resources.Limits {
			if isDeviceResource(name) {
				return true
			}
		}
		for name := range c.Resources.Requests {
			if isDeviceResource(name) {
				return true
			}
		}
	}
	return false
}

func ownedByDaemonSet(pod *corev1.Pod) bool {
	for _, ref := range pod.OwnerReferences {
		if ref.Kind == "DaemonSet" {
			return true
		}
	}
	return false
}

// isOccupant decides whether a pod on a node is one the drain policy acts on.
// sel is the parsed podSelector, nil when none was given.
func isOccupant(pod *corev1.Pod, d *burninv1alpha1.DrainSpec, sel labels.Selector) bool {
	if pod.Status.Phase == corev1.PodSucceeded || pod.Status.Phase == corev1.PodFailed {
		return false
	}
	if _, mirror := pod.Annotations[corev1.MirrorPodAnnotationKey]; mirror {
		// A static pod: the kubelet owns it and the Eviction API cannot remove it.
		return false
	}
	if pod.Labels[labelRun()] != "" {
		// A burn-in runner pod, this run's or another's. Never this policy's to
		// evict: another run's load on the node is admission's business.
		return false
	}
	if ignoreDaemonSets(d) && ownedByDaemonSet(pod) {
		return false
	}
	if sel != nil {
		return sel.Matches(labels.Set(pod.Labels))
	}
	return holdsDevice(pod)
}

// occupants lists the pods on a node the drain policy selects, sorted by
// namespace/name.
//
// UNCACHED, by the APIReader rule: the answer decides whether the run loads a
// node, and "nothing is there" read from a lagging informer would put a
// full-power runner beside a tenant the policy exists to protect.
func (r *BurnInRunReconciler) occupants(ctx context.Context, node string, d *burninv1alpha1.DrainSpec) ([]corev1.Pod, error) {
	var sel labels.Selector
	if d != nil && d.PodSelector != nil {
		s, err := metav1.LabelSelectorAsSelector(d.PodSelector)
		if err != nil {
			return nil, fmt.Errorf("spec.target.drain.podSelector: %w", err)
		}
		sel = s
	}
	var pods corev1.PodList
	if err := r.uncached().List(ctx, &pods, client.MatchingFields{drainPodNodeField: node}); err != nil {
		return nil, fmt.Errorf("list pods on node %s: %w", node, err)
	}
	var out []corev1.Pod
	for i := range pods.Items {
		pod := &pods.Items[i]
		if pod.Spec.NodeName != node {
			continue
		}
		if isOccupant(pod, d, sel) {
			out = append(out, *pod)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].Namespace+"/"+out[i].Name < out[j].Namespace+"/"+out[j].Name
	})
	return out, nil
}

// podRefs is a short, bounded list of pods for a message.
func podRefs(pods []corev1.Pod) string {
	const show = 5
	names := make([]string, 0, show)
	for i := range pods {
		if i == show {
			names = append(names, fmt.Sprintf("and %d more", len(pods)-show))
			break
		}
		names = append(names, pods[i].Namespace+"/"+pods[i].Name)
	}
	return strings.Join(names, ", ")
}

// drainUnit applies the drain policy to every node of an execution unit that
// is about to be loaded. The nodes are already cordoned.
//
// It returns a non-empty refusal when the unit cannot be loaded and the
// attempt must close as an Error — Refuse found an occupant, or an Evict drain
// timed out — and ready=false while an Evict drain is still waiting. dirty
// means run.Status.DrainStartedAt changed.
func (r *BurnInRunReconciler) drainUnit(
	ctx context.Context,
	run *burninv1alpha1.BurnInRun,
	nodes []string,
) (refusal string, ready bool, dirty bool, err error) {
	d := run.Spec.Target.Drain
	mode := d.EffectiveMode()
	if mode == burninv1alpha1.DrainNone {
		return "", true, false, nil
	}
	logger := log.FromContext(ctx)
	ready = true
	for _, node := range nodes {
		pods, listErr := r.occupants(ctx, node, d)
		if listErr != nil {
			return "", false, dirty, listErr
		}
		if len(pods) == 0 {
			if _, ok := run.Status.DrainStartedAt[node]; ok {
				delete(run.Status.DrainStartedAt, node)
				dirty = true
				logger.Info("node drained", "node", node)
			}
			continue
		}

		if mode == burninv1alpha1.DrainRefuse {
			return fmt.Sprintf("NodeOccupied: drain mode Refuse and node %s has %d pod(s) the drain policy selects (%s) — "+
				"the burn-in was not run beside them; no verdict", node, len(pods), podRefs(pods)), false, dirty, nil
		}

		// Evict.
		started, ok := run.Status.DrainStartedAt[node]
		if !ok {
			if run.Status.DrainStartedAt == nil {
				run.Status.DrainStartedAt = map[string]metav1.Time{}
			}
			started = metav1.NewTime(r.now())
			run.Status.DrainStartedAt[node] = started
			dirty = true
		}
		if timeout := drainTimeout(d); r.now().Sub(started.Time) > timeout {
			delete(run.Status.DrainStartedAt, node)
			return fmt.Sprintf("DrainTimedOut: %d pod(s) still on node %s after the drain timeout of %s (%s) — "+
				"a PodDisruptionBudget refusing the eviction, or a pod slow to terminate; the burn-in was not run "+
				"beside them; no verdict", len(pods), node, timeout, podRefs(pods)), false, true, nil
		}
		for i := range pods {
			pod := &pods[i]
			if pod.DeletionTimestamp != nil {
				continue // already going
			}
			evictErr := r.evict(ctx, pod)
			switch {
			case evictErr == nil:
				logger.Info("evicted a pod before burn-in", "node", node, "pod", pod.Namespace+"/"+pod.Name)
			case apierrors.IsNotFound(evictErr):
			case apierrors.IsTooManyRequests(evictErr):
				// A PodDisruptionBudget forbids it right now. Honoured: ask again
				// next pass.
				logger.Info("eviction refused by a disruption budget; waiting", "node", node,
					"pod", pod.Namespace+"/"+pod.Name)
			default:
				return "", false, dirty, fmt.Errorf("evict %s/%s from %s: %w", pod.Namespace, pod.Name, node, evictErr)
			}
		}
		ready = false
	}
	return "", ready, dirty, nil
}

// drainBeforeLoad is drainUnit at an execution unit's launch site, shared by
// Pair and Group scope. proceed=false means the caller returns the state and
// effect given instead of creating its pod. A refused drain closes the attempt
// here; Node scope's launcher closes it itself, through drainOrRefuse.
func (r *BurnInRunReconciler) drainBeforeLoad(
	ctx context.Context,
	run *burninv1alpha1.BurnInRun,
	p *plan,
	t plannedTest,
	nodes []string,
	attempt int32,
	busy map[string]bool,
	cordoned bool,
) (proceed bool, state advanceState, effect advanceEffect, err error) {
	proceed, state, effect, refusal, err := r.drainOrRefuse(ctx, run, nodes, busy, cordoned)
	if refusal != "" {
		r.completeAttempt(ctx, run, p, t, nodes, attempt, "", nil,
			runner.Result{Verdict: runner.VerdictError, Message: refusal})
	}
	return proceed, state, effect, err
}

// drainOrRefuse is drainUnit at an execution unit's launch site. A non-empty
// refusal is the Error the attempt closes with (state advanceHarvested).
//
// The unit's nodes are marked busy whatever happens, because they are cordoned
// and the run is acting on them: releasing them at the end of this pass would
// hand a half-drained node back to the scheduler.
func (r *BurnInRunReconciler) drainOrRefuse(
	ctx context.Context,
	run *burninv1alpha1.BurnInRun,
	nodes []string,
	busy map[string]bool,
	cordoned bool,
) (proceed bool, state advanceState, effect advanceEffect, refusal string, err error) {
	refusal, ready, dirty, err := r.drainUnit(ctx, run, nodes)
	effect = advanceEffect{dirty: cordoned || dirty}
	if err != nil {
		return false, advancePending, effect, "", err
	}
	if ready {
		return true, advanceRunning, effect, "", nil
	}
	for _, n := range nodes {
		busy[n] = true
	}
	if refusal != "" {
		effect.dirty = true
		return false, advanceHarvested, effect, refusal, nil
	}
	// Still draining. The rendezvous backstop is the tight one, and a drain is
	// the same kind of wait: dead time on a node the run already holds.
	effect.rendezvous = true
	return false, advanceRunning, effect, "", nil
}

// evict asks the Eviction API to remove one pod.
func (r *BurnInRunReconciler) evict(ctx context.Context, pod *corev1.Pod) error {
	if r.Evict != nil {
		return r.Evict(ctx, pod)
	}
	return r.SubResource("eviction").Create(ctx, pod, &policyv1.Eviction{
		ObjectMeta: metav1.ObjectMeta{Name: pod.Name, Namespace: pod.Namespace},
	})
}

// EvictWithoutRetry is the eviction the manager wires: a POST to the pod's
// eviction subresource that does NOT retry a 429.
//
// client-go retries a 429 carrying Retry-After up to ten times, sleeping each
// time, and a PodDisruptionBudget refusal is exactly that response — so the
// ordinary client would hold one reconcile for well over a minute per blocked
// pod, stalling every other run on the worker. A refusal here is an answer,
// not a transient failure: the run already asks again on its next pass.
func EvictWithoutRetry(core rest.Interface) func(ctx context.Context, pod *corev1.Pod) error {
	return func(ctx context.Context, pod *corev1.Pod) error {
		return core.Post().
			AbsPath("/api/v1").
			Namespace(pod.Namespace).
			Resource("pods").
			Name(pod.Name).
			SubResource("eviction").
			MaxRetries(0).
			Body(&policyv1.Eviction{ObjectMeta: metav1.ObjectMeta{Name: pod.Name, Namespace: pod.Namespace}}).
			Do(ctx).
			Error()
	}
}
