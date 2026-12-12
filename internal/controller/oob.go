package controller

import (
	"context"
	"fmt"
	"net"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/log"

	burninv1alpha1 "github.com/baldwinSPC/glimmer-burnin/api/v1alpha1"
	"github.com/baldwinSPC/glimmer-burnin/pkg/identity"
)

// Out-of-band tests (#680): the redfish-oob kind reads a BMC over the network
// rather than a device on the node, and three things follow from that. They
// live here, behind a handful of one-line hooks in the sweep, so the in-band
// path reads exactly as it did.
//
//  1. OFF-NODE. The pod measures the node under test without running on it.
//     It is placed on any node that is NOT a target of this run, it is never
//     cordon-bound, and it neither counts against MaxConcurrentNodes nor holds
//     a node: a passive network read is not load in the room. Its results are
//     still keyed by the target node, because that is the hardware they judge.
//
//     It stays in the RUN's namespace, not the operator's. An owner reference
//     cannot cross namespaces, so a pod elsewhere would outlive the run that
//     created it; and a pod's secretKeyRef can only name a Secret in its own
//     namespace, which is where the bmc-credential opt-in is checked. Moving
//     the pod would mean copying a credential across namespaces, which is the
//     thing the opt-in exists to stop.
//
//  2. EGRESS. Before the pod exists, a NetworkPolicy selecting exactly that
//     pod allows egress to the BMC's addresses on its port and to DNS, and to
//     nothing else. A hostname is resolved by the operator at launch; one that
//     does not resolve fails the attempt rather than launching a pod with no
//     policy. A cluster whose API serves no NetworkPolicy is skipped cleanly
//     (logged), and the runner's own dialer, which refuses every other address,
//     is then the only enforcement — as it is on any CNI that does not enforce
//     NetworkPolicy at all.
//
//  3. CONCURRENCY. spec.redfish.concurrentWith names the in-band test this one
//     watches. The sweep runs tests one at a time, so the companion is driven
//     from its anchor's per-node step instead of its own place in the order: it
//     launches on a node once the anchor's pod there has started, with the
//     anchor's window pinned onto it at plan time. If the anchor has settled
//     everywhere (or never ran on a node, say after a retry), the companion
//     falls back to running on its own in profile order.

const (
	// dnsLookupTimeout bounds the operator's resolution of a BMC hostname.
	dnsLookupTimeout = 5 * time.Second
)

// labelOutOfBand marks a pod that is not load on its node label's node.
func labelOutOfBand() string { return identity.Key("out-of-band") }

// lookupIPAddr resolves a BMC hostname for its egress policy. A variable so a
// test can answer without a resolver.
var lookupIPAddr = net.DefaultResolver.LookupIPAddr

func isOutOfBand(spec *burninv1alpha1.BurnInTestSpec) bool { return spec.Redfish != nil }

// anchorOf is the test this one runs alongside, or "".
func anchorOf(spec *burninv1alpha1.BurnInTestSpec) string {
	if spec.Redfish == nil {
		return ""
	}
	return spec.Redfish.ConcurrentWith
}

// ─── Plan time ───────────────────────────────────────────────────────────────

// refuseUnenforceableOutOfBand rejects what the three properties above cannot
// honour, and pins each companion's window to its anchor's. It runs inside
// buildPlan, so the pinned plan already carries the companion's duration.
func refuseUnenforceableOutOfBand(tests []plannedTest) error {
	byName := map[string][]int{}
	for i := range tests {
		byName[tests[i].Name] = append(byName[tests[i].Name], i)
	}
	var bad []string
	for i := range tests {
		t := &tests[i]
		if !isOutOfBand(&t.Spec) {
			continue
		}
		if t.Spec.HostNetwork {
			// A host-network pod is outside every NetworkPolicy, and off-node
			// it would be on some OTHER machine's host network.
			bad = append(bad, fmt.Sprintf("test %q: %s cannot use hostNetwork — it runs off the node under test and its egress is pinned by a NetworkPolicy, which a host-network pod escapes", t.Name, burninv1alpha1.KindRedfishOOB))
			continue
		}
		anchor := anchorOf(&t.Spec)
		if anchor == "" {
			continue
		}
		idx := byName[anchor]
		if len(idx) != 1 {
			bad = append(bad, fmt.Sprintf("test %q: concurrentWith %q matches %d planned executions, want exactly one (a variant parent expands to several; name one cell)", t.Name, anchor, len(idx)))
			continue
		}
		a := tests[idx[0]]
		switch {
		case a.Name == t.Name:
			bad = append(bad, fmt.Sprintf("test %q: concurrentWith names itself", t.Name))
		case isOutOfBand(&a.Spec):
			bad = append(bad, fmt.Sprintf("test %q: concurrentWith %q is itself out-of-band; name the in-band test whose load it watches", t.Name, anchor))
		case a.Spec.Scope != "" && a.Spec.Scope != burninv1alpha1.ScopeNode:
			bad = append(bad, fmt.Sprintf("test %q: concurrentWith %q is %s scope; only a Node-scope test has one window per node to watch", t.Name, anchor, a.Spec.Scope))
		case a.Spec.Soak != nil:
			bad = append(bad, fmt.Sprintf("test %q: concurrentWith %q is a segmented soak; its window is many pods long and this one would watch only the first", t.Name, anchor))
		case repeatsRequired(&a.Spec) > 1:
			bad = append(bad, fmt.Sprintf("test %q: concurrentWith %q repeats; this one would watch only the first repeat", t.Name, anchor))
		default:
			t.Spec.DurationSeconds = executionDurationSeconds(&a.Spec)
		}
	}
	if len(bad) == 0 {
		return nil
	}
	return fmt.Errorf("%d out-of-band test(s) cannot be run as written, so the run is refused before any node is touched: %s",
		len(bad), strings.Join(bad, "; "))
}

// ─── The sweep ───────────────────────────────────────────────────────────────

// anchorSettled reports whether the named test has a terminal result on every
// target, i.e. it will never again start a pod a companion could watch.
func anchorSettled(run *burninv1alpha1.BurnInRun, p *plan, anchor string) bool {
	for _, node := range p.Targets {
		res := resultFor(run, anchor, node)
		if res == nil || !res.Phase.IsTerminal() {
			return false
		}
	}
	return true
}

// drivenByAnchor is true for a companion whose anchor is still live: the
// anchor's step advances it, so the sweep must not also run it in order.
func drivenByAnchor(run *burninv1alpha1.BurnInRun, p *plan, t plannedTest) bool {
	anchor := anchorOf(&t.Spec)
	return anchor != "" && !anchorSettled(run, p, anchor)
}

// advanceCompanions steps every companion of anchor t on node, folding each
// outcome into the anchor's pass through apply. A companion launches only once
// the anchor's own pod on this node has started.
func (r *BurnInRunReconciler) advanceCompanions(
	ctx context.Context,
	run *burninv1alpha1.BurnInRun,
	p *plan,
	anchorIndex int,
	anchor plannedTest,
	node string,
	launch bool,
	busy map[string]bool,
	w *wave,
	apply func(advanceState, advanceEffect),
) error {
	var companions []int
	for j := range p.Tests {
		if anchorOf(&p.Tests[j].Spec) == anchor.Name {
			companions = append(companions, j)
		}
	}
	if len(companions) == 0 || anchorSettled(run, p, anchor.Name) {
		return nil
	}
	started := false
	if launch {
		attempt, _ := nextAttempt(resultFor(run, anchor.Name, node))
		var pod corev1.Pod
		err := r.Get(ctx, types.NamespacedName{Namespace: run.Namespace, Name: podName(run, anchorIndex, node, attempt)}, &pod)
		switch {
		case err == nil:
			started = podStarted(&pod) && podLive(&pod)
		case !apierrors.IsNotFound(err):
			return err
		}
	}
	for _, j := range companions {
		state, effect, err := r.advance(ctx, run, p, j, p.Tests[j], node, launch && started, busy, w)
		if err != nil {
			return err
		}
		apply(state, effect)
	}
	return nil
}

// ─── Launch ──────────────────────────────────────────────────────────────────

// prepareOutOfBand places an out-of-band pod off the targets and pins its
// egress. A non-empty refusal is a machinery Error for this attempt; err is a
// transient failure to retry.
func (r *BurnInRunReconciler) prepareOutOfBand(
	ctx context.Context,
	run *burninv1alpha1.BurnInRun,
	p *plan,
	t plannedTest,
	pod *corev1.Pod,
) (refusal string, err error) {
	placeOffNode(pod, p.Targets)
	np, refusal := egressPolicyFor(ctx, pod, t.Spec.Redfish, pod.Labels[labelNode()])
	if refusal != "" {
		return refusal, nil
	}
	if err := controllerutil.SetControllerReference(run, np, r.Scheme); err != nil {
		return "", err
	}
	err = r.Create(ctx, np)
	switch {
	case err == nil, apierrors.IsAlreadyExists(err):
		return "", nil
	case apimeta.IsNoMatchError(err) || runtime.IsNotRegisteredError(err):
		log.FromContext(ctx).Info("this cluster serves no NetworkPolicy; the redfish-oob runner's own dialer is the only egress limit",
			"run", run.Name, "pod", pod.Name)
		return "", nil
	default:
		return "", err
	}
}

// placeOffNode re-places a pod built for node onto any node that is not a
// target. It keeps the node label, which says which hardware it judges.
func placeOffNode(pod *corev1.Pod, targets []string) {
	pod.Labels[labelOutOfBand()] = "true"
	pod.Spec.NodeSelector = nil
	// Not the cordon toleration: an out-of-band pod has no business on a node
	// somebody cordoned, this run's or anyone else's.
	pod.Spec.Tolerations = nil
	avoid := append([]string(nil), targets...)
	sort.Strings(avoid)
	pod.Spec.Affinity = &corev1.Affinity{NodeAffinity: &corev1.NodeAffinity{
		RequiredDuringSchedulingIgnoredDuringExecution: &corev1.NodeSelector{
			NodeSelectorTerms: []corev1.NodeSelectorTerm{{
				MatchExpressions: []corev1.NodeSelectorRequirement{{
					Key: corev1.LabelHostname, Operator: corev1.NodeSelectorOpNotIn, Values: avoid,
				}},
			}},
		},
	}}
}

// egressPolicyFor builds the NetworkPolicy for one out-of-band pod: egress to
// the BMC's addresses on its port, and DNS. Nothing else.
func egressPolicyFor(ctx context.Context, pod *corev1.Pod, rf *burninv1alpha1.RedfishSpec, node string) (*networkingv1.NetworkPolicy, string) {
	u, err := url.Parse(strings.ReplaceAll(rf.Endpoint, redfishNodeToken, node))
	if err != nil || u.Hostname() == "" {
		return nil, fmt.Sprintf("spec.redfish.endpoint %q does not parse; no egress policy can be pinned to it", rf.Endpoint)
	}
	port := intstr.FromInt32(443)
	if ps := u.Port(); ps != "" {
		// A TCP port is 16 bits; ParseUint refuses anything wider.
		p, perr := strconv.ParseUint(ps, 10, 16)
		if perr != nil || p == 0 {
			return nil, fmt.Sprintf("spec.redfish.endpoint %q has a bad port", rf.Endpoint)
		}
		port = intstr.FromInt32(int32(p))
	}
	var ips []net.IP
	if ip := net.ParseIP(u.Hostname()); ip != nil {
		ips = []net.IP{ip}
	} else {
		lctx, cancel := context.WithTimeout(ctx, dnsLookupTimeout)
		addrs, err := lookupIPAddr(lctx, u.Hostname())
		cancel()
		if err != nil || len(addrs) == 0 {
			return nil, fmt.Sprintf("the BMC host %q did not resolve from the operator (%v), so its egress could not be pinned and no pod was launched — no verdict", u.Hostname(), err)
		}
		for _, a := range addrs {
			ips = append(ips, a.IP)
		}
	}
	var to []networkingv1.NetworkPolicyPeer
	seen := map[string]bool{}
	for _, ip := range ips {
		cidr := ip.String() + "/32"
		if ip.To4() == nil {
			cidr = ip.String() + "/128"
		}
		if seen[cidr] {
			continue
		}
		seen[cidr] = true
		to = append(to, networkingv1.NetworkPolicyPeer{IPBlock: &networkingv1.IPBlock{CIDR: cidr}})
	}
	sort.Slice(to, func(i, j int) bool { return to[i].IPBlock.CIDR < to[j].IPBlock.CIDR })
	tcp, udp := corev1.ProtocolTCP, corev1.ProtocolUDP
	bmcPort, dns := port, intstr.FromInt32(53)
	return &networkingv1.NetworkPolicy{
		ObjectMeta: metav1.ObjectMeta{
			Name:      pod.Name,
			Namespace: pod.Namespace,
			Labels:    map[string]string{labelRun(): pod.Labels[labelRun()]},
		},
		Spec: networkingv1.NetworkPolicySpec{
			PodSelector: metav1.LabelSelector{MatchLabels: map[string]string{
				labelRun():     pod.Labels[labelRun()],
				labelTest():    pod.Labels[labelTest()],
				labelNode():    pod.Labels[labelNode()],
				labelAttempt(): pod.Labels[labelAttempt()],
			}},
			PolicyTypes: []networkingv1.PolicyType{networkingv1.PolicyTypeEgress},
			Egress: []networkingv1.NetworkPolicyEgressRule{
				{To: to, Ports: []networkingv1.NetworkPolicyPort{{Protocol: &tcp, Port: &bmcPort}}},
				{Ports: []networkingv1.NetworkPolicyPort{{Protocol: &udp, Port: &dns}, {Protocol: &tcp, Port: &dns}}},
			},
		},
	}, ""
}
