package controller

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"sort"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/log"

	burninv1alpha1 "github.com/baldwinSPC/glimmer-burnin/api/v1alpha1"
	"github.com/baldwinSPC/glimmer-burnin/pkg/identity"
	burninplan "github.com/baldwinSPC/glimmer-burnin/pkg/plan"
	"github.com/baldwinSPC/glimmer-burnin/pkg/runner"
	"github.com/baldwinSPC/glimmer-burnin/pkg/runnerimages"
)

// The run-scoped fault watch (#717).
//
// host-health samples twice, 15 to 30 seconds apart, while the node is idle,
// and it runs first in an acceptance profile. An Xid, an AER storm or a link
// flap during a LATER test was therefore visible only as ungated *_preexisting
// evidence on the NEXT run — after this one had already certified the node.
//
// spec.faultWatch on the profile closes that. One watcher pod per node — a
// host-health runner with BURNIN_FAULT_WATCH=1 — starts as the run first puts
// work on the node and is read when the run ends, so its window is the run's.
// It reports host-health's own counters over that window, and every fault it
// saw with the moment it happened; this file attributes each fault to the test
// that was running on that node at that moment.
//
// Four decisions carry the rest, and each is a way the watch could otherwise
// certify something it did not see.
//
//   - A WATCHER IS NOT LOAD. It carries its own label and NOT labelRun, so
//     nothing that counts a run's pods — the concurrency interlock, the wave's
//     cordon release, the overdue sweep — ever sees it. A watcher on every
//     target would otherwise make every target look busy and serialise the
//     fleet behind it. It is still owned by the run, and deleteLivePods sweeps
//     it at every terminal path, after the verdict is durable. Because it lacks
//     labelRun, the manager's owned-only pod cache (--cache-owned-only, which
//     selects on that label) never holds it, so watchers are LISTED UNCACHED:
//     through the cache the operator could not see the pods it created, and
//     reported the node unwatched and leaked the watcher (#1232).
//   - THE WATCH IS READ BEFORE IT IS STOPPED. Reading is what ends the window,
//     and a deleted pod's log goes with it. So the result is recorded at
//     finalize, from the last self-contained block the watcher printed (see
//     pkg/runner/faultwatch.go), and finalize waits — briefly, bounded — for a
//     block that reaches past the node's last test.
//   - A GAP IS AN ERROR, NEVER A PASS. A watcher that never ran, exited early,
//     speaks no watch protocol (an image older than this mode runs its 15-second
//     sample and exits) or did not reach the end of the run did not watch the
//     whole run, and its clean counters are not evidence that nothing happened.
//     A fault it DID see before the gap still Fails: a fault observed is a fault.
//   - THE VERDICT RULES ARE THE TESTS' OWN. attemptOutcome decides the phase,
//     so a threshold on the watch fails closed, an unmeasurable counter is not
//     evaluated, and an empty report is an Error exactly as they are for any
//     test. What the watch does not have is an ATTEMPT: there is no retry (the
//     window cannot be watched again), no repeat and no segment, which is why
//     it does not go through completeAttempt.

// faultWatchResultName names the one result per node the watch records. A
// profile that asks for a watch may not also name a test this.
const faultWatchResultName = "fault-watch"

// labelFaultWatch marks a watcher pod with its run's name. Deliberately NOT
// labelRun: see the file comment.
func labelFaultWatch() string { return identity.Key("fault-watch") }

// faultWatchInterval is the cadence the operator asks the watcher to re-read its
// counters at. It is passed explicitly so the wait below is sized from the same
// number the watcher uses.
const faultWatchInterval = 15 * time.Second

// faultWatchSettle bounds how long finalize waits for the watcher's report to
// reach past the node's last test. Several intervals: a report is at most one
// interval stale, and the pod log is read through the apiserver.
const faultWatchSettle = 4 * faultWatchInterval

// faultWatchPoll is the requeue while finalize waits.
const faultWatchPoll = 5 * time.Second

// faultEventsArtifact names the attributed event list stored as evidence.
const faultEventsArtifact = "fault-events.json"

// maxFaultWatchMessage bounds a watch result's message, which a status write
// and every delivered envelope carry.
const maxFaultWatchMessage = 1024

// maxAttributionSummary bounds the per-test tally a result message spells out.
const maxAttributionSummary = 6

func faultWatchPodName(run *burninv1alpha1.BurnInRun, node string) string {
	h := sha256.Sum256([]byte(string(run.UID) + "\x00" + run.Name + "\x00fault-watch\x00" + node))
	return fmt.Sprintf("%s-fw-%s", truncate(run.Name, 44), hex.EncodeToString(h[:4]))
}

// watcherPod builds the pod for one node: the pinned watch spec through
// podForTest, which is the one place a runner pod is built, so the watcher gets
// exactly the image, host paths and privilege the spec asks for — then the
// three things that make it a watcher.
func (r *BurnInRunReconciler) watcherPod(ctx context.Context, run *burninv1alpha1.BurnInRun, fw *plannedTest, node string) (*corev1.Pod, error) {
	pod, err := podForTest(run, 0, 1, fw.Name, &fw.Spec, nil, node, r.vendorFor(ctx, node), run.Spec.Target, nil)
	if err != nil {
		return nil, err
	}
	pod.Name = faultWatchPodName(run, node)
	pod.Labels = map[string]string{
		labelFaultWatch(): run.Name,
		labelNode():       node,
		labelTest():       fw.Name,
	}
	// No deadline of its own: its window is the run's, and the run ends it.
	pod.Spec.ActiveDeadlineSeconds = nil
	env := []corev1.EnvVar{
		{Name: "BURNIN_FAULT_WATCH", Value: "1"},
		{Name: "BURNIN_FAULT_WATCH_INTERVAL_SECONDS", Value: fmt.Sprint(int(faultWatchInterval / time.Second))},
	}
	if run.Status.StartedAt != nil {
		// The run began before this pod did; the watcher files a kernel record
		// stamped after this moment under the run, not as pre-existing.
		env = append(env, corev1.EnvVar{Name: "BURNIN_FAULT_WATCH_SINCE", Value: run.Status.StartedAt.UTC().Format(time.RFC3339)})
	}
	// Appended LAST, after the spec's own env: these are the operator's
	// contract, and refuseReservedEnvOverride already refused a spec that set
	// them.
	pod.Spec.Containers[0].Env = append(pod.Spec.Containers[0].Env, env...)
	return pod, nil
}

// watcherPods returns this run's watcher pods by node.
//
// It reads uncached, and not because of staleness: the manager's pod cache is
// scoped to OwnedObjectLabel (labelRun), which a watcher deliberately lacks, so
// the cache can never hold one. A cached list here returned nothing on every
// pass under the default flags — no watcher was ever harvested or deleted
// (#1232). The list is one namespace and one label, made only for a run whose
// profile asks for a watch.
func (r *BurnInRunReconciler) watcherPods(ctx context.Context, run *burninv1alpha1.BurnInRun) (map[string]*corev1.Pod, error) {
	var pods corev1.PodList
	if err := r.uncached().List(ctx, &pods, client.InNamespace(run.Namespace), client.MatchingLabels{labelFaultWatch(): run.Name}); err != nil {
		return nil, err
	}
	out := map[string]*corev1.Pod{}
	for i := range pods.Items {
		pod := &pods.Items[i]
		if ownedBy(pod, run) {
			out[pod.Labels[labelNode()]] = pod
		}
	}
	return out, nil
}

// ensureFaultWatchers starts a watcher on every node the run has put work on
// and that has none yet. busy is the pass's wave — the nodes holding a live pod
// or an open result, including the ones admitted during this pass — so a
// watcher is requested in the same pass as the node's first test pod.
//
// A node is watched ONCE per run: a watcher that has already terminated is not
// replaced, because a second watcher's window would silently skip the gap
// between them. The harvest reports the early exit instead.
func (r *BurnInRunReconciler) ensureFaultWatchers(ctx context.Context, run *burninv1alpha1.BurnInRun, p *plan, busy map[string]bool) error {
	if p.FaultWatch == nil {
		return nil
	}
	want := touchedNodes(run)
	for n := range busy {
		want[n] = true
	}
	if len(want) == 0 {
		return nil
	}
	have, err := r.watcherPods(ctx, run)
	if err != nil {
		return err
	}
	for _, node := range p.Targets {
		if !want[node] || have[node] != nil {
			continue
		}
		pod, buildErr := r.watcherPod(ctx, run, p.FaultWatch, node)
		if buildErr != nil {
			// Not fatal to the run: the harvest records the node as unwatched,
			// with this reason, which is where a reader will look for it.
			log.FromContext(ctx).Error(buildErr, "cannot build fault watcher", "node", node)
			continue
		}
		// A watcher is a host-health pod: it reads the kernel log through the
		// agent when the profile runs one (see nodeagent.go).
		withNodeAgentSocket(pod, p.NodeAgent, p.FaultWatch.Spec.Kind)
		if err := controllerutil.SetControllerReference(run, pod, r.Scheme); err != nil {
			return err
		}
		if err := r.Create(ctx, pod); err != nil && !apierrors.IsAlreadyExists(err) {
			return err
		}
	}
	return nil
}

// touchedNodes are the nodes any test result names — every node the run has
// started, or tried to start, work on.
func touchedNodes(run *burninv1alpha1.BurnInRun) map[string]bool {
	out := map[string]bool{}
	for i := range run.Status.Results {
		res := &run.Status.Results[i]
		if res.Name == faultWatchResultName {
			continue
		}
		for _, n := range res.Nodes {
			if n != "" {
				out[n] = true
			}
		}
	}
	return out
}

// lastActivity is when the last attempt on a node ended (or, still open, began).
func lastActivity(run *burninv1alpha1.BurnInRun, node string) *time.Time {
	var last *time.Time
	consider := func(t *metav1.Time) {
		if t != nil && (last == nil || t.After(*last)) {
			v := t.Time
			last = &v
		}
	}
	for i := range run.Status.Results {
		res := &run.Status.Results[i]
		if res.Name == faultWatchResultName || !containsNode(res.Nodes, node) {
			continue
		}
		for j := range res.Attempts {
			consider(res.Attempts[j].StartedAt)
			consider(res.Attempts[j].FinishedAt)
		}
	}
	return last
}

func containsNode(nodes []string, node string) bool {
	for _, n := range nodes {
		if n == node {
			return true
		}
	}
	return false
}

// harvestFaultWatch records the watch's result for every watched node.
//
// With wait it may instead return a positive duration: a watcher is still
// running and its last report does not yet reach past the node's last test, so
// the caller should come back rather than close the watch on a stale read.
// finalize waits; cancel and expire do not, because a run being stopped is
// stopped now.
//
// It is idempotent: each call REPLACES the node's watch result, so a terminal
// write that loses a resourceVersion race simply harvests again next pass.
func (r *BurnInRunReconciler) harvestFaultWatch(ctx context.Context, run *burninv1alpha1.BurnInRun, p *plan, wait bool) (time.Duration, error) {
	if p.FaultWatch == nil {
		return 0, nil
	}
	pods, err := r.watcherPods(ctx, run)
	if err != nil {
		return 0, err
	}
	watched := touchedNodes(run)
	for n := range pods {
		watched[n] = true
	}

	type harvested struct {
		node   string
		result burninv1alpha1.TestResult
		events []attributedFault
		pod    string
	}
	var out []harvested
	now := r.now()
	for _, node := range p.Targets {
		if !watched[node] {
			continue
		}
		last := lastActivity(run, node)
		pod := pods[node]
		var logs string
		var logErr error
		if pod != nil {
			logs, logErr = readWatcherLog(r.fetchLogs(ctx, pod))
		}
		rep, ok := runner.ParseFaultWatch(string(p.FaultWatch.Spec.Kind), logs)

		if wait && pod != nil && podLive(pod) && logErr == nil && last != nil && now.Sub(*last) < faultWatchSettle &&
			(!ok || rep.Through.Before(*last)) {
			return faultWatchPoll, nil
		}

		res, events := r.faultWatchResult(run, p.FaultWatch, node, pod, rep, ok, logErr, last)
		out = append(out, harvested{node: node, result: res, events: events, pod: podNameOf(pod)})
	}

	for _, h := range out {
		dropFaultWatchResult(run, h.node)
		run.Status.Results = append(run.Status.Results, h.result)
		if len(h.events) > 0 && h.pod != "" {
			payload, err := json.MarshalIndent(h.events, "", "  ")
			if err == nil {
				recordArtifacts(resultFor(run, faultWatchResultName, h.node), r.storeArtifacts(ctx, run, faultWatchResultName, h.pod, []runner.Artifact{{
					Name:      faultEventsArtifact,
					MediaType: "application/json",
					Payload:   string(payload) + "\n",
					SizeBytes: len(payload) + 1,
				}}))
			}
		}
	}
	recount(run)
	return 0, nil
}

// readWatcherLog accepts a log whose head was dropped. A watcher's log is
// EXPECTED to outgrow the read window on any run longer than a few hours, and
// the protocol is built for that: the report is the last self-contained block,
// at the end, and the head read adds only identity lines, never a marker. So a
// truncated read that returned text is a good read; whether that text holds a
// current block is ParseFaultWatch's question, and "no block" is still an
// Error. A truncated read with no text, or any other error, is a read failure.
func readWatcherLog(text string, err error) (string, error) {
	if errors.Is(err, ErrLogTruncated) && strings.TrimSpace(text) != "" {
		return text, nil
	}
	return text, err
}

func dropFaultWatchResult(run *burninv1alpha1.BurnInRun, node string) {
	kept := run.Status.Results[:0]
	for _, res := range run.Status.Results {
		if res.Name == faultWatchResultName && containsNode(res.Nodes, node) {
			continue
		}
		kept = append(kept, res)
	}
	run.Status.Results = kept
}

// faultWatchResult decides one node's watch.
func (r *BurnInRunReconciler) faultWatchResult(
	run *burninv1alpha1.BurnInRun,
	fw *plannedTest,
	node string,
	pod *corev1.Pod,
	rep runner.FaultWatchReport,
	ok bool,
	logErr error,
	last *time.Time,
) (burninv1alpha1.TestResult, []attributedFault) {
	now := metav1.NewTime(r.now())
	res := burninv1alpha1.TestResult{
		Name:       fw.Name,
		Kind:       fw.Spec.Kind,
		Scope:      burninv1alpha1.ScopeNode,
		Nodes:      []string{node},
		FinishedAt: &now,
	}
	if pod != nil && podStarted(pod) {
		s := attemptStart(pod, r.now())
		res.StartedAt = &s
	}
	unwatched := func(why string) (burninv1alpha1.TestResult, []attributedFault) {
		res.Phase = burninv1alpha1.RunError
		res.Message = "faults on this node during the run were NOT fully watched: " + why +
			" — the node is unjudged by the fault watch, not clean"
		return res, nil
	}

	switch {
	case pod == nil:
		return unwatched("no watcher pod ran here (it could not be built or created; see the operator log)")
	case logErr != nil:
		return unwatched(fmt.Sprintf("the watcher's log could not be read (%v)", logErr))
	case !ok && !podLive(pod):
		if image := pod.Spec.Containers[0].Image; runnerimages.PredatesFaultWatch(image) {
			why := predatesFaultWatch(image)
			if fw.Spec.Runner != nil && len(fw.Spec.Runner.ImagesByVendor) > 0 {
				why += ". spec.runner.imagesByVendor gave this node no image: it needs an entry for the node's vendor, " +
					"and a NodeFingerprint that names the vendor before the node's first test"
			}
			return unwatched(why)
		}
		exit, _, reason, detail := podOutcome(pod)
		why := fmt.Sprintf("the watcher exited (exit %d, reason %q) without a run-scoped report — its image does not "+
			"speak BURNIN_FAULT_WATCH (a host-health image built before this mode runs its 15-second sample and exits) "+
			"or it died before its first report", exit, reason)
		if d := strings.TrimSpace(detail); d != "" {
			why += ": " + clampPodDetail(d)
		}
		return unwatched(why)
	case !ok:
		return unwatched("the watcher has not produced a report yet (it may still be starting)")
	}

	parsed := rep.Result
	switch {
	case !podLive(pod):
		// The watcher is only ever stopped AFTER this harvest, so a pod that
		// has already terminated stopped on its own, and everything after its
		// last report went unwatched.
		parsed = gapResult(parsed, fmt.Sprintf("the watcher stopped on its own; its last report covers until %s",
			formatWatchTime(rep.Through)))
	case last != nil && rep.Through.Before(*last):
		parsed = gapResult(parsed, fmt.Sprintf("the watcher's last report covers until %s but the node's last test ran until %s",
			formatWatchTime(rep.Through), last.UTC().Format(time.RFC3339)))
	}

	gated, unread := watchModeGates(*fw, parsed)
	phase, message, ev := attemptOutcome(gated, parsed)
	res.Phase = phase
	res.Metrics = parsed.Metrics
	res.Violations = ev.violations
	res.NotEvaluated = append(ev.notEvaluated, unread...)
	res.Applied = ev.applied
	res.Unmeasurable = ev.unmeasurable

	events := attributeFaults(run, node, rep.Events, r.now())
	summary := summariseFaults(events, rep)
	res.Message = truncateAtRune(strings.TrimSpace(message+" "+summary), maxFaultWatchMessage, "… (truncated)")
	return res, events
}

// watchUnreadMetrics are the host-health gates whose metric is a STATE of the
// node — a lifetime count or a SMART log — rather than a fault inside a window,
// and that the run-scoped watch does not read (#1239). The watch never reads
// NVMe SMART at all (watch.go calls no emitNVMe), and the ECC and row-remapper
// states come only from NVML, which a watcher built without a GPU allocation
// (the usual one, since holding the node's GPUs for the whole run would starve
// every test) does not have. These are the standalone host-health test's to
// judge, at its point in the profile; the watch exists for what happens
// BETWEEN such reads.
var watchUnreadMetrics = map[string]bool{
	"eccUncorrectedLifetime": true,
	"remappedRowsFailure":    true,
	"remappedRowsPending":    true,
	"nvmeCriticalWarning":    true,
	"nvmeMediaErrorsDelta":   true,
}

// reasonNotReadInWatch is the NotEvaluated reason for such a gate.
const reasonNotReadInWatch = "not read by the run-scoped fault watch (a node state, not a windowed fault); " +
	"the profile's own host-health test gates it"

// watchModeGates returns the watch spec with the thresholds the watch cannot
// be asked to satisfy taken out, and those thresholds as NotEvaluated.
//
// It is as narrow as it can be and still let a clean watch pass:
//   - only a host-health watch (a custom image speaks for itself);
//   - only a threshold marked RequiredIfMeasurable, the one applicability whose
//     author already said "only if this could be read" — a Required gate on
//     the same metric still fails closed as NotReported;
//   - only one of watchUnreadMetrics;
//   - and only when the watch did NOT report it. A value the watcher did read
//     (a watcher that had NVML) is gated as written: a fault observed is a fault.
func watchModeGates(fw plannedTest, parsed runner.Result) (plannedTest, []burninv1alpha1.NotEvaluated) {
	if fw.Spec.Kind != burninv1alpha1.KindHostHealth {
		return fw, nil
	}
	var kept []burninv1alpha1.Threshold
	var unread []burninv1alpha1.NotEvaluated
	for _, th := range fw.Spec.Thresholds {
		_, reported := parsed.Metrics[th.Metric]
		if th.Applicability == burninv1alpha1.RequiredIfMeasurable && watchUnreadMetrics[th.Metric] &&
			!reported && !parsed.Unmeasurable[th.Metric] {
			unread = append(unread, burninv1alpha1.NotEvaluated{Metric: th.Metric, Reason: reasonNotReadInWatch})
			continue
		}
		kept = append(kept, th)
	}
	if len(unread) == 0 {
		return fw, nil
	}
	out := fw
	out.Spec = *fw.Spec.DeepCopy()
	out.Spec.Thresholds = kept
	return out, unread
}

// gapResult turns a watch with a hole in it into an Error — unless what it DID
// see was already a fault, which stands.
func gapResult(parsed runner.Result, why string) runner.Result {
	if parsed.Verdict == runner.VerdictFail {
		parsed.Message = strings.TrimSpace(parsed.Message + " [" + why + "]")
		return parsed
	}
	parsed.Verdict = runner.VerdictError
	parsed.Message = "the run was not fully watched: " + why + " — no verdict from the fault watch"
	return parsed
}

func formatWatchTime(t time.Time) string {
	if t.IsZero() {
		return "an unknown time"
	}
	return t.UTC().Format(time.RFC3339)
}

// attributedFault is one fault with the test it happened during.
type attributedFault struct {
	runner.FaultEvent
	Node string `json:"node"`
	// Test is the test whose attempt was running on Node at Time; empty when
	// none was (between tests, before the first, after the last).
	Test    string `json:"test,omitempty"`
	Attempt int32  `json:"attempt,omitempty"`
	Pod     string `json:"pod,omitempty"`
}

// attributeFaults assigns each fault to the attempt that was running on the
// node at the moment it happened.
//
// An attempt's bounds are the kubelet's own, at one-second resolution, so the
// comparison widens each by that second rather than file a fault at the very
// edge of a test as "between tests". A fault whose time is the moment it was
// READ (a sysfs counter, a text log) is only as precise as the watcher's read
// cadence, which its Source says.
func attributeFaults(run *burninv1alpha1.BurnInRun, node string, events []runner.FaultEvent, now time.Time) []attributedFault {
	out := make([]attributedFault, 0, len(events))
	for _, ev := range events {
		af := attributedFault{FaultEvent: ev, Node: node}
		for i := range run.Status.Results {
			res := &run.Status.Results[i]
			if res.Name == faultWatchResultName || !containsNode(res.Nodes, node) {
				continue
			}
			for j := range res.Attempts {
				a := &res.Attempts[j]
				if a.StartedAt == nil {
					continue
				}
				end := now
				if a.FinishedAt != nil {
					end = a.FinishedAt.Time
				}
				if ev.Time.Before(a.StartedAt.Add(-time.Second)) || ev.Time.After(end.Add(time.Second)) {
					continue
				}
				af.Test, af.Attempt, af.Pod = res.Name, a.Attempt, a.PodName
				break
			}
			if af.Test != "" {
				break
			}
		}
		out = append(out, af)
	}
	return out
}

// summariseFaults is the sentence a reader of the result sees first: how many
// faults, during which tests.
func summariseFaults(events []attributedFault, rep runner.FaultWatchReport) string {
	total := len(events)
	unlisted := 0
	if v, has := rep.Result.Metrics[runner.FaultWatchMetricName("fault_watch_events_unlisted")]; has {
		_, _ = fmt.Sscan(v, &unlisted)
	}
	var notes []string
	if rep.EventsUnparsed > 0 {
		notes = append(notes, fmt.Sprintf("%d event line(s) did not parse", rep.EventsUnparsed))
	}
	if total == 0 && unlisted == 0 {
		return strings.TrimSpace("[fault watch: no fault events on this node during the run. " + strings.Join(notes, "; ") + "]")
	}
	byTest := map[string]int{}
	var order []string
	for _, e := range events {
		key := "no test running"
		if e.Test != "" {
			key = fmt.Sprintf("%s (attempt %d)", e.Test, e.Attempt)
		}
		if byTest[key] == 0 {
			order = append(order, key)
		}
		byTest[key]++
	}
	sort.SliceStable(order, func(i, j int) bool { return byTest[order[i]] > byTest[order[j]] })
	parts := make([]string, 0, len(order))
	for i, k := range order {
		if i == maxAttributionSummary {
			parts = append(parts, fmt.Sprintf("and %d more", len(order)-maxAttributionSummary))
			break
		}
		parts = append(parts, fmt.Sprintf("%d during %s", byTest[k], k))
	}
	msg := fmt.Sprintf("[fault watch: %d fault event(s) on this node during the run: %s", total+unlisted, strings.Join(parts, ", "))
	if unlisted > 0 {
		msg += fmt.Sprintf("; %d more not listed", unlisted)
	}
	if len(events) > 0 {
		first := events[0]
		msg += fmt.Sprintf("; first: %s %s at %s", first.Severity, strings.Join(first.Classes, "+"), first.Time.UTC().Format(time.RFC3339))
	}
	if len(notes) > 0 {
		msg += "; " + strings.Join(notes, "; ")
	}
	return msg + "; the full list is the " + faultEventsArtifact + " artifact]"
}

// deleteFaultWatchers stops every live watcher of this run. Called only from
// deleteLivePods, i.e. only once the run's verdict is durable.
func (r *BurnInRunReconciler) deleteFaultWatchers(ctx context.Context, run *burninv1alpha1.BurnInRun) error {
	pods, err := r.watcherPods(ctx, run)
	if err != nil {
		return err
	}
	for _, pod := range pods {
		if !podLive(pod) {
			continue
		}
		if err := r.Delete(ctx, pod); err != nil && !apierrors.IsNotFound(err) {
			return err
		}
	}
	return nil
}

// resolveFaultWatch resolves the profile's spec.faultWatch into the spec the
// plan pins, or nil when the profile asks for none.
func (r *BurnInRunReconciler) resolveFaultWatch(ctx context.Context, run *burninv1alpha1.BurnInRun, profile *burninv1alpha1.BurnInProfile) (*plannedTest, error) {
	fw := profile.Spec.FaultWatch
	if fw == nil {
		return nil, nil
	}
	required := fw.Required == nil || *fw.Required
	if fw.TestRef == "" {
		// The CRD rejects this (MinLength=1); kept for objects that reached
		// the reconciler some other way, such as a unit test.
		return nil, fmt.Errorf("spec.faultWatch names no testRef")
	}
	var t burninv1alpha1.BurnInTest
	if err := r.Get(ctx, types.NamespacedName{Namespace: run.Namespace, Name: fw.TestRef}, &t); err != nil {
		return nil, fmt.Errorf("spec.faultWatch.testRef %q: %w", fw.TestRef, err)
	}
	return &plannedTest{Name: faultWatchResultName, Required: required, Spec: t.Spec}, nil
}

// attachFaultWatch validates the resolved watch and pins it on the plan.
func attachFaultWatch(p *plan, fw *plannedTest) error {
	if fw == nil {
		return nil
	}
	switch fw.Spec.Kind {
	case burninv1alpha1.KindHostHealth, burninv1alpha1.KindCustom:
	default:
		return fmt.Errorf("spec.faultWatch is of kind %q, but only host-health speaks the run-scoped watch "+
			"(BURNIN_FAULT_WATCH); a custom image may, if it implements the same contract (pkg/runner/faultwatch.go)",
			fw.Spec.Kind)
	}
	for _, t := range p.Tests {
		if t.Name == faultWatchResultName {
			return fmt.Errorf("this profile asks for spec.faultWatch, whose per-node result is named %q, and also lists "+
				"a test of that name — result identity is (name, node), so one would overwrite the other", faultWatchResultName)
		}
	}
	one := []plannedTest{*fw}
	for _, check := range []func([]plannedTest) error{
		refuseReservedEnvOverride, refuseCapabilitiesWithoutRunAsUserZero, refuseUnsatisfiableThresholds,
	} {
		if err := check(one); err != nil {
			return fmt.Errorf("spec.faultWatch: %w", err)
		}
	}
	if err := refuseGatedBaseline(one, p.Baseline); err != nil {
		return fmt.Errorf("spec.faultWatch: %w", err)
	}
	if err := validateHostPaths(*fw); err != nil {
		return fmt.Errorf("spec.faultWatch: %w", err)
	}
	// The watcher's pod is built outside the ordinary launcher and carries no
	// DRA claims or claim budget (#675), so a claim here would be dropped.
	if burninplan.HasResourceClaims(fw.Spec) {
		return fmt.Errorf("spec.faultWatch: test %q lists resource claims, which the run-scoped watch does not carry", fw.Name)
	}
	pinned := *fw
	p.FaultWatch = &pinned
	return nil
}

// maxUnwatchableNodes bounds the node names a refusal spells out per reason.
const maxUnwatchableNodes = 10

// refuseUnwatchable refuses a required watch that cannot cover the run on some
// target: its image does not resolve for the node, or it is a default built
// before the watch mode. Either would run every test and could not settle the
// run Passed (#1275). Any other image is taken at the author's word; the
// watcher's own output is what says whether it speaks the mode.
//
// A node with no known vendor is not judged in full when the watch has
// imagesByVendor: its fingerprint may still arrive, and the image and resources
// are picked when its watcher is built. An explicit spec.runner.image wins over
// imagesByVendor, though, so that image is the node's whatever its vendor turns
// out to be, and it is checked now.
func (r *BurnInRunReconciler) refuseUnwatchable(ctx context.Context, p *plan) error {
	if p.FaultWatch == nil || !p.FaultWatch.Required {
		return nil
	}
	rs := p.FaultWatch.Spec.Runner
	byVendor := rs != nil && len(rs.ImagesByVendor) > 0
	nodes := map[string][]string{}
	for _, node := range p.Targets {
		vendors := r.vendorFor(ctx, node)
		if byVendor && len(vendors) == 0 {
			// The resources may still depend on the vendor, so only the image
			// is judged here.
			if rs.Image != "" && runnerimages.PredatesFaultWatch(rs.Image) {
				why := predatesFaultWatch(rs.Image)
				nodes[why] = append(nodes[why], node)
			}
			continue
		}
		why := ""
		sel, err := runnerimages.ResolveTest(&p.FaultWatch.Spec, vendors)
		switch {
		case err != nil:
			why = err.Error()
		case runnerimages.PredatesFaultWatch(sel.Image):
			why = predatesFaultWatch(sel.Image)
		default:
			continue
		}
		nodes[why] = append(nodes[why], node)
	}
	if len(nodes) == 0 {
		return nil
	}
	var lines []string
	for _, why := range slices.Sorted(maps.Keys(nodes)) {
		on, more := nodes[why], ""
		if extra := len(on) - maxUnwatchableNodes; extra > 0 {
			on, more = on[:maxUnwatchableNodes], fmt.Sprintf(" and %d more", extra)
		}
		lines = append(lines, fmt.Sprintf("%s (on %s%s)", why, strings.Join(on, ", "), more))
	}
	return fmt.Errorf("spec.faultWatch cannot watch this run: %s", strings.Join(lines, "; "))
}

// predatesFaultWatch says why a watch on image cannot work, and what to set.
func predatesFaultWatch(image string) string {
	return fmt.Sprintf("the default image %s was built before the watch mode (BURNIN_FAULT_WATCH); set "+
		"spec.runner.image on the watch's BurnInTest to a host-health image that has it", image)
}
