// Package controller holds the reconcilers for the Glimmer Burn-In Operator.
package controller

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	crcontroller "sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/source"

	burninv1alpha1 "github.com/baldwinSPC/glimmer-burnin/api/v1alpha1"
	"github.com/baldwinSPC/glimmer-burnin/internal/metrics"
	"github.com/baldwinSPC/glimmer-burnin/internal/sink"
	"github.com/baldwinSPC/glimmer-burnin/pkg/contract"
	"github.com/baldwinSPC/glimmer-burnin/pkg/identity"
	burninplan "github.com/baldwinSPC/glimmer-burnin/pkg/plan"
	"github.com/baldwinSPC/glimmer-burnin/pkg/runner"
	"github.com/baldwinSPC/glimmer-burnin/pkg/verdict"
)

// BurnInRunReconciler drives a BurnInRun from Pending to a terminal verdict:
// resolve the profile ONCE into a pinned plan, capture the target fingerprint,
// hold the target nodes out of the scheduler, execute each test's pod on each
// target node under the run's concurrency interlock, evaluate thresholds
// against parsed metrics, and export the verdict to the plan's sinks.
//
// Node, Pair and Group scope tests are all executed (pair.go and group.go). A
// required test the operator cannot run — a Pair or Group test whose topology
// or image cannot be satisfied — is recorded as Error rather than silently
// skipped: hardware must never pass by omission.
//
// The reconciler is vendor-neutral by construction. There is no accelerator,
// no vendor and no product name in any branch here, and there must not be one:
// whether a test applies to a given part is the RUNNER's answer, delivered as
// exit code 2, because the runner is the only thing in the system that has
// actually looked at the hardware. A controller-side "this kind does not apply
// to that GPU" is a claim made from a label, it goes stale the moment a driver
// or a firmware revision changes the answer, and it produces a Skipped verdict
// for hardware nobody tested.
type BurnInRunReconciler struct {
	client.Client
	Scheme *runtime.Scheme

	// APIReader reads straight from the apiserver, bypassing the informer
	// cache. The manager wires it from mgr.GetAPIReader(); nil falls back to
	// the cached client, which is what a test that does not care gets.
	//
	// THE RULE, stated once here for anyone adding a read: a read goes uncached
	// ONLY when a stale answer would cost the fleet something a later pass
	// cannot get back — a node permanently out of the scheduler, or hardware
	// driven past what it was budgeted for.
	//
	// The test that decides it: does the answer get RECORDED somewhere else, or
	// used to decide NOT TO ACT? Neither has an optimistic-concurrency check
	// standing behind it. A read whose only consequence is an Update of the SAME
	// object does — the apiserver refuses a stale write on resourceVersion and
	// the next pass reads again — and stays cached.
	//
	// The five that qualify, all of them the cordon interlock:
	//
	//	capturePriorSchedulability   recorded into the run's status
	//	cordonNode's node read       two arms decline to cordon and write nothing
	//	releaseNode's node read      two arms drop the node from status, writing nothing
	//	releaseCordons' scan         finds nothing, concludes nothing is owed
	//	the admission scan           decides this run may take hardware another holds
	//	                             (with AdmissionIndex: the re-read of each candidate)
	//
	// Everything else — pods, the run itself, profiles, tests — stays cached,
	// because a stale answer there costs a wasted pass and is corrected by the
	// next one.
	//
	// The failure this exists to prevent (issue #84): a run that cordons a node
	// and releases it seconds later leaves the informer holding the cordoned
	// version. The NEXT run's capture then reads Unschedulable=true, records it
	// as pre-existing, and honours that record at teardown — leaving a node
	// permanently out of the scheduler that nothing in the cluster knows is
	// held. It is intermittent by construction: it needs a recent cordon on the
	// same node, which is exactly what a back-to-back schedule produces.
	//
	// The admission read (issue #81) has the same shape and a heavier cost: the
	// runs that contend are created seconds apart, so an informer that has not
	// yet observed the first one lets the second admit itself onto hardware the
	// first is already saturating.
	APIReader client.Reader

	// PodLogs fetches a pod's stdout — the runner's metrics channel. It is
	// called both when a pod terminates and, for checkpointing, while it is
	// still running; the parser's last-occurrence-wins rule is what makes a
	// partial log a valid snapshot rather than a corrupt one.
	//
	// controller-runtime's client cannot read subresource logs, so the manager
	// wires this from a plain clientset; tests stub it.
	PodLogs func(ctx context.Context, namespace, name string) (string, error)

	// Events records the run's Kubernetes Events (see observe.go). SetupWithManager
	// fills it from the manager when nil; a unit test that leaves it nil gets no
	// Events and no failure, because observability must never be the reason a
	// reconcile does not finish.
	Events record.EventRecorder

	// ArtifactArchive, when set, receives payloads the run's artifact
	// ConfigMap evicts to stay within budget (artifacts.go). Nil means an
	// evicted payload is gone and its ref says so.
	ArtifactArchive ArtifactArchive

	// Now is the clock, swappable in tests. Nil means time.Now.
	Now func() time.Time

	// heartbeats is the heartbeat watchdog's soft state (see watchdog.go).
	// Losing it on a restart delays a stall's detection and never causes one.
	heartbeats heartbeatWatch

	// FingerprintNamespace is where NodeFingerprints live, so a run can read the
	// accelerator vendor of a node it is about to test and pick that vendor's
	// runner image.
	//
	// The same value the NodeFingerprint controller writes them to, resolved
	// from the downward API in main rather than guessed here. Empty means the
	// vendor is never read: every test then resolves its image from an explicit
	// pin or the kind's default, which is exactly the behaviour that existed
	// before imagesByVendor and is correct for a single-vendor fleet.
	FingerprintNamespace string

	// Cluster identifies the cluster in every delivered envelope. Nil emits no
	// cluster fields at all, which is a valid envelope: an operator that has not
	// been told its cluster's name must not guess one, because a verdict
	// attributed to the wrong fleet is worse than one attributed to none.
	Cluster *contract.ClusterRef

	// ForgetMetrics drops a run's exported Prometheus series. Nil uses the
	// package-level exporter. The series are a view of a live object, so they
	// are dropped when the object goes away and NOT when it merely finishes —
	// a finished run's verdict is exactly what a dashboard is there to show.
	ForgetMetrics func(namespace, name string)

	// AllowedCycleMethods are the node-cycle methods (#764) this operator may
	// carry out, from --allow-node-cycling. Nil allows none: rebooting,
	// power-cycling or flapping a link on a fleet is enabled by whoever runs
	// the operator, never by a profile alone. See cycle.go.
	AllowedCycleMethods map[burninv1alpha1.CycleMethod]bool

	// SetStuck raises or clears burnin_run_stuck for a run. Nil uses the
	// package-level exporter.
	SetStuck func(namespace, name string, stuck bool)

	// Evict asks the Eviction API to remove a pod, for spec.target.drain. Nil
	// uses the client's eviction subresource; the manager wires
	// EvictWithoutRetry, because the ordinary client sleeps through a
	// disruption budget's 429 instead of returning it.
	Evict func(ctx context.Context, pod *corev1.Pod) error

	// Outbox, when set, takes sink delivery off the reconcile path: reconcile
	// Submits envelopes and the outbox's own workers do the network I/O with
	// per-delivery backoff (see DeliveryOutbox). Nil delivers inline, bounded
	// by deliveryTimeout — what unit tests get, and what the operator did
	// before the outbox existed.
	Outbox *DeliveryOutbox

	// SinkPolicy is the operator's transport policy for webhook sinks on the
	// inline path. The Outbox carries its own copy; main wires both from the
	// same flags.
	SinkPolicy sink.TransportPolicy

	// Recorder emits the StatusWriteFailing Event and the Event for a terminal
	// delivery that was given up on. Nil is tolerated: the metric, the
	// terminating annotation and the run's condition still carry the state.
	Recorder record.EventRecorder

	// ResultsBudgetBytes bounds the settled detail a run keeps in
	// status.results; the rest is in its BurnInResult records (see results.go).
	// Zero means whatever statusTarget leaves once the rest of the status is
	// counted. Tests set it to reach the bounded path with a small run.
	ResultsBudgetBytes int
	// MaxConcurrentReconciles is how many runs are reconciled at once. Zero
	// means one, which is what the controller always did. controller-runtime
	// never reconciles the same run twice at once, and two runs that want the
	// same node are kept apart by admission and the cordon stamp rather than
	// by there being one worker, so raising it only lets unrelated runs stop
	// queueing behind one another. Issue #636.
	MaxConcurrentReconciles int

	// AdmissionIndex answers admission from the cache's indexRunHeldNode index
	// and re-reads only the candidate runs from the apiserver, instead of
	// listing every run in the cluster uncached. It needs SetupIndexes to have
	// registered the index with the cache this reconciler's Client reads.
	// The manager turns it on by default (--admission-index); the zero value
	// here keeps a hand-built reconciler on the uncached list. See
	// findConflictIndexed. Issue #636.
	AdmissionIndex bool

	// ReapRendezvous deletes a Pair or Group attempt's rendezvous Service once
	// the attempt is recorded durably, and that attempt's pods too when it
	// passed with its logs read. Failing attempts keep their pods for the
	// post-mortem until the run's TTL. The manager turns it on by default
	// (--reap-rendezvous); off keeps every Service and pod until the run is
	// collected. Issue #645.
	ReapRendezvous bool
	// AllowEviction says the operator was installed with create on
	// pods/eviction (the chart's drain.allowEviction; --allow-eviction). The
	// generated role never grants it. Without it a run whose drain mode is
	// Evict is refused at start with Admitted=False, reason
	// EvictionNotGranted, before it holds anything. The zero value refuses.
	AllowEviction bool
	// Racks are the operator-wide rack limits from the manager's flags. The
	// zero value bounds nothing, which is the behaviour before rack limits
	// existed. See racks.go.
	Racks RackDefaults
}

func (r *BurnInRunReconciler) now() time.Time {
	if r.Now != nil {
		return r.Now()
	}
	return time.Now()
}

// uncached is the reader for the two node reads that must not be served from a
// cache. It degrades to the cached client when no APIReader is wired, so a
// reconciler built by hand still works — but the manager always wires one.
func (r *BurnInRunReconciler) uncached() client.Reader {
	if r.APIReader != nil {
		return r.APIReader
	}
	return r.Client
}

func (r *BurnInRunReconciler) forgetMetrics(namespace, name string) {
	if r.ForgetMetrics != nil {
		r.ForgetMetrics(namespace, name)
		return
	}
	metrics.Default.Forget(namespace, name)
}

// resolveGracePeriod is how long a young run tolerates NotFound on its
// profile/tests before concluding they are genuinely missing. `kubectl apply
// -f dir/` creates the run and its profile together, and the run's watch
// event can arrive before the profile lands in the informer cache — a valid
// run must not be terminally errored by that race.
const resolveGracePeriod = 2 * time.Minute

// schedulingGracePeriod is how long a pod may sit unstarted before the run
// gives up on it. activeDeadlineSeconds cannot cover this: the kubelet
// enforces it relative to the pod's StartTime, which an unschedulable pod
// never gets — without this guard a typo'd node name wedges the run in
// Running forever.
const schedulingGracePeriod = 5 * time.Minute

// waitingPollInterval is the liveness backstop while pods are in flight.
// Pod events drive reconciles in the common case; this catches the pod that
// never emits one (stuck Pending on an unschedulable selector).
const waitingPollInterval = 30 * time.Second

// settledPollInterval is the backstop once every in-flight pod has started and
// no checkpoint is due sooner.
//
// It is the difference between a seven-day soak reconciling 20,000 times and
// reconciling 2,000. Nothing is lost by it: pod events still drive every state
// change, the run deadline still clamps the wake, and a checkpoint that is due
// sooner still wins. What it removes is the poll that exists only to re-ask a
// question nothing has changed the answer to.
const settledPollInterval = 5 * time.Minute

// terminalDeliveryRetryInterval paces re-sends of a terminal envelope that a
// sink refused. The terminal transition has no later transition to piggyback
// on, so it gets its own retry loop.
const terminalDeliveryRetryInterval = 5 * time.Minute

// +kubebuilder:rbac:groups=burnin.glimmer.ai,resources=burninruns,verbs=get;list;watch;create;update;delete
// +kubebuilder:rbac:groups=burnin.glimmer.ai,resources=burninruns/status,verbs=update
// +kubebuilder:rbac:groups=burnin.glimmer.ai,resources=burninruns/finalizers,verbs=update
// +kubebuilder:rbac:groups=burnin.glimmer.ai,resources=burninprofiles;burnintests;burninsinks;nodefingerprints,verbs=get;list;watch
// +kubebuilder:rbac:groups=burnin.glimmer.ai,resources=burninsinks/status,verbs=update
// A run's per-execution detail lives in BurnInResult records it owns. See results.go.
// +kubebuilder:rbac:groups=burnin.glimmer.ai,resources=burninresults,verbs=get;list;create;update
// +kubebuilder:rbac:groups=burnin.glimmer.ai,resources=nodefingerprints/status,verbs=update
// +kubebuilder:rbac:groups="",resources=pods,verbs=get;list;watch;create;delete
// +kubebuilder:rbac:groups="",resources=pods/log,verbs=get
// spec.target.drain mode Evict needs create on pods/eviction (the Eviction API,
// never a delete, because eviction is what honours a PodDisruptionBudget). It
// is deliberately NOT a marker: the generated role omits it, and the chart
// grants it only with drain.allowEviction, which also passes --allow-eviction.
// Without it the operator refuses an Evict drain. See drain.go.
// Pair- and Group-scope tests rendezvous through a headless Service, which is
// the only thing that lets the members name each other. See pair.go. Created,
// and deleted by --reap-rendezvous (gc.go); never read back.
// +kubebuilder:rbac:groups="",resources=services,verbs=create;delete
// Nodes are updated, not just read: a run holds its targets out of the
// scheduler for its duration and restores them afterwards. See cordon.go
// (patchNode: a merge patch with a resourceVersion precondition).
// +kubebuilder:rbac:groups="",resources=nodes,verbs=get;list;watch;update;patch
// The kube-system namespace UID is the closest thing Kubernetes has to a stable
// cluster identity, and it rides in every envelope so a stored verdict is
// portable evidence. Read once at manager start; an RBAC that does not grant it
// is a legitimate deployment and the envelope simply carries less.
// +kubebuilder:rbac:groups="",resources=namespaces,verbs=get
// +kubebuilder:rbac:groups="",resources=configmaps,verbs=get;list;watch;create;update
// +kubebuilder:rbac:groups="",resources=secrets,verbs=get
// +kubebuilder:rbac:groups="",resources=events,verbs=create;patch
// +kubebuilder:rbac:groups=networking.k8s.io,resources=networkpolicies,verbs=create

// Reconcile is the entrypoint: level-based, so every pass re-derives where the
// run stands from its pinned plan, its status, its pods and the cluster's
// nodes. Nothing is remembered in process memory, which is what makes the run
// survivable across a manager restart at any point in its lifecycle.
func (r *BurnInRunReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	var run burninv1alpha1.BurnInRun
	if err := r.Get(ctx, req.NamespacedName, &run); err != nil {
		if apierrors.IsNotFound(err) {
			metrics.ClearRunStalled(req.Namespace, req.Name)
		}
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	return r.reconcileObserved(ctx, &run, r.reconcileRun)
}

func (r *BurnInRunReconciler) reconcileRun(ctx context.Context, run *burninv1alpha1.BurnInRun) (ctrl.Result, error) {
	// Deletion outranks every other consideration. The run is going away; the
	// only thing that still matters is that the nodes it took out of the
	// scheduler are given back, which is what the finalizer is holding
	// deletion open for.
	if !run.DeletionTimestamp.IsZero() {
		return r.reconcileDeleted(ctx, run)
	}

	// A finished run has no stall to report, whichever way it finished.
	if isTerminal(run.Status.Phase) {
		metrics.ClearRunStalled(run.Namespace, run.Name)
	}

	if isTerminal(run.Status.Phase) {
		return r.reconcileTerminal(ctx, run)
	}

	p, pinned, err := loadPlan(run)
	if err != nil {
		// A pinned plan that no longer decodes is unrecoverable corruption of
		// our own annotation; the honest verdict is Error.
		return r.finalizeError(ctx, run, nil, err)
	}
	if !pinned {
		return r.start(ctx, run)
	}
	// Every decision below reads status.results, so it must see the executions
	// whose detail has moved to BurnInResult records too. See results.go.
	hydrate(run, p)
	ctx = contextWithPlan(ctx, run, p)
	if run.Status.Phase == "" || run.Status.Phase == burninv1alpha1.RunPending {
		// Crash landed between pinning the plan and writing Running status:
		// finish the transition.
		return r.markRunning(ctx, run, p)
	}
	return r.step(ctx, run, p)
}

// ─── Start: resolve once, pin the plan ────────────────────────────────────────

// start resolves the profile and pins the plan. Resolution errors are
// classified: transient ones are retried by the controller's backoff, young
// NotFounds wait out the apply race, and only confirmed-permanent
// misconfiguration finalizes the run.
func (r *BurnInRunReconciler) start(ctx context.Context, run *burninv1alpha1.BurnInRun) (ctrl.Result, error) {
	profile, tests, resolveErr := r.resolveProfile(ctx, run)
	var targets []string
	var watch *plannedTest
	if resolveErr == nil {
		watch, resolveErr = r.resolveFaultWatch(ctx, run, profile)
	}
	if resolveErr == nil {
		targets, resolveErr = r.resolveTargets(ctx, run)
	}
	if resolveErr == nil {
		// Before admission and before the plan: a BMC credential Secret that
		// has not opted in is refused while the run still holds nothing.
		resolveErr = r.refuseUnlabelledBMCCredentials(ctx, run.Namespace, tests)
	}
	if resolveErr == nil {
		// And a profile that cycles nodes by a method this operator was not
		// started to allow (cycle.go).
		resolveErr = r.refuseUnauthorisedCycles(tests)
	}
	if resolveErr != nil {
		if !isConfigError(resolveErr) {
			// Transient (API throttling, cache warming): let controller-runtime
			// retry with backoff rather than latching a permanent Error.
			return ctrl.Result{}, resolveErr
		}
		if r.now().Sub(run.CreationTimestamp.Time) < resolveGracePeriod {
			return ctrl.Result{RequeueAfter: 15 * time.Second}, nil
		}
		return r.finalizeError(ctx, run, profileSinks(profile), resolveErr)
	}

	// An Evict drain this operator has no permission to perform is refused
	// now, while the run holds nothing, rather than as a Forbidden eviction on
	// a node it has already cordoned.
	if run.Spec.Target.Drain.EffectiveMode() == burninv1alpha1.DrainEvict && !r.AllowEviction {
		msg := "EvictionNotGranted: spec.target.drain.mode is Evict, but this operator was installed without " +
			"permission to evict pods (set the chart's drain.allowEviction=true, which grants create on " +
			"pods/eviction and passes --allow-eviction); use drain mode Refuse or None, or reinstall; no verdict"
		r.setAdmitted(run, metav1.ConditionFalse, burninv1alpha1.ReasonEvictionNotGranted, msg)
		return r.refuse(ctx, run, profileSinks(profile), msg)
	}

	// ADMISSION, and it is here for a reason: after the targets are known and
	// before the plan is pinned, which is the last moment at which the run still
	// holds nothing — no finalizer, no cordon, no pod. A refusal from this point
	// costs the fleet nothing to undo, and one taken any later would not.
	//
	// It answers the question maxConcurrentNodes cannot: not "how many nodes is
	// THIS run driving" but "is anybody else already driving these". See
	// admission.go.
	// share is the most of a node's full-load draw this run's tests put on it
	// at once, for the facility power budget (powershare.go).
	admitted, res, err := r.admit(ctx, run, targets, profileSinks(profile), powerPercent(tests))
	if err != nil || !admitted {
		return res, err
	}

	// A rack-synchronised power step needs a declared budget; see rackpulse.go.
	if refusal, transient := r.refuseUnbudgetedRackPulse(ctx, run, tests, targets); transient != nil {
		return ctrl.Result{}, transient
	} else if refusal != nil {
		return r.finalizeError(ctx, run, profileSinks(profile), refusal)
	}
	// Its alignment thresholds must be readable before the rack draws power;
	// see rackalign.go.
	if refusal := refuseMalformedRackAlignment(run, tests); refusal != nil {
		return r.finalizeError(ctx, run, profileSinks(profile), refusal)
	}

	labels, err := r.pairScheduleLabels(ctx, tests, targets)
	if err != nil {
		return ctrl.Result{}, err
	}
	p, err := buildPlanWithLabels(profile, tests, targets, labels, maxConcurrentNodes(run), isBaseline(run))
	if err == nil {
		err = attachFaultWatch(p, watch)
		if err == nil {
			err = planStages(p, profile.Spec.Order, run.Spec.Order) // stages.go
		}
	}
	if err != nil {
		return r.finalizeError(ctx, run, profileSinks(profile), err)
	}
	// PRE-FLIGHT, for admission's reason: the run still holds nothing. See
	// preflight.go.
	// Each check that ran is its own Preflight<Check> condition, passed or
	// failed; Admitted carries only the decision.
	outcome, err := r.preflight(ctx, run, p)
	if err != nil {
		return ctrl.Result{}, err
	}
	r.applyPreflightConditions(run, outcome, len(p.Targets))
	if outcome.failed() {
		r.setAdmitted(run, metav1.ConditionFalse, burninv1alpha1.ReasonPreflightFailed, preflightAdmittedMessage(outcome))
		return r.refuse(ctx, run, p.Sinks, preflightRefusal(outcome))
	}
	if err := r.checkRackFit(ctx, run, p); err != nil {
		if !isConfigError(err) {
			return ctrl.Result{}, err
		}
		return r.finalizeError(ctx, run, p.Sinks, err)
	}
	// A mixed-load stage whose members' summed requests a target cannot hold
	// at once is refused now, while the run holds nothing (stages.go).
	if err := r.checkStageFit(ctx, p); err != nil {
		if !isConfigError(err) {
			return ctrl.Result{}, err
		}
		return r.finalizeError(ctx, run, p.Sinks, err)
	}
	// Scale-up domains: a Same-domain Pair or Group inside one domain, and no
	// Rack or Group run taking only part of a domain.
	if err := r.checkScaleUpDomains(ctx, p); err != nil {
		if !isConfigError(err) {
			return ctrl.Result{}, err
		}
		return r.finalizeError(ctx, run, p.Sinks, err)
	}
	// Rack scope: every target placed in a rack, or the run refused now. The
	// skeleton is pinned with the plan's status write in markRunning.
	verdicts, topology, err := r.rackVerdictSkeleton(ctx, run, p)
	if err != nil {
		if !isConfigError(err) {
			return ctrl.Result{}, err
		}
		return r.finalizeError(ctx, run, p.Sinks, err)
	}
	run.Status.RackVerdicts = verdicts
	run.Status.TopologyVerdicts = topology
	// #686: a rack-synchronised power-swing request is validated and pinned
	// beside the plan, in the same write. See powersync.go.
	if err := pinPowerSync(run, p, maxConcurrentNodes(run)); err != nil {
		return r.finalizeError(ctx, run, p.Sinks, err)
	}
	// #761: a load ramp and start jitter, pinned the same way. See loadshaping.go.
	if err := pinLoadShaping(run, p); err != nil {
		return r.finalizeError(ctx, run, p.Sinks, err)
	}
	if err := pinPlan(run, p); err != nil {
		return r.finalizeError(ctx, run, p.Sinks, err)
	}
	// The finalizer goes on in the SAME write as the plan, which is the last
	// write before anything can cordon a node. It must never be possible to
	// hold a node without holding the finalizer that guarantees its release.
	controllerutil.AddFinalizer(run, burninv1alpha1.FinalizerCordonCleanup)
	// updateKeepingStatus, not a bare Update: the admission decision above lives
	// in run.Status.Conditions and has not been persisted yet, and Update
	// refreshes the object in place from the server's response — which still
	// holds the empty pre-start status. A bare write here would silently discard
	// the record of why this run was allowed to take its targets.
	if err := r.updateKeepingStatus(ctx, run); err != nil {
		return ctrl.Result{}, err
	}
	return r.markRunning(ctx, run, p)
}

func (r *BurnInRunReconciler) markRunning(ctx context.Context, run *burninv1alpha1.BurnInRun, p *plan) (ctrl.Result, error) {
	// Recovery path: a crash between pinning the plan and here can land on a
	// run that never got the finalizer written.
	if controllerutil.AddFinalizer(run, burninv1alpha1.FinalizerCordonCleanup) {
		if err := r.updateKeepingStatus(ctx, run); err != nil {
			return ctrl.Result{}, err
		}
	}
	// Nothing is cordoned here. Nodes are held one wave at a time, immediately
	// before load lands on them, so that a run's footprint on the fleet tracks
	// MaxConcurrentNodes instead of the length of its target list. See
	// cordonNode.
	//
	// But how the targets were FOUND is recorded here, and only here, because
	// this is the last moment at which the answer is uncontaminated: after this
	// the run starts cordoning, and a reading taken later cannot tell the run's
	// own hold from a hold that was there first. Written once and never
	// overwritten, so re-entering this path after a failed status write — or a
	// manager restart — cannot change what the run believes it must restore.
	if run.Status.PriorUnschedulable == nil {
		run.Status.PriorUnschedulable = r.capturePriorSchedulability(ctx, p.Targets)
	}
	// Recovery path again: a crash after pinning the plan loses the in-memory
	// rack skeleton start built, so rebuild it before anything can run.
	if run.Status.RackVerdicts == nil {
		verdicts, topology, err := r.rackVerdictSkeleton(ctx, run, p)
		if err != nil {
			return ctrl.Result{}, err
		}
		run.Status.RackVerdicts = verdicts
		run.Status.TopologyVerdicts = topology
	}

	run.Status.Phase = burninv1alpha1.RunRunning
	started := metav1.NewTime(r.now())
	run.Status.StartedAt = &started
	run.Status.Fingerprint = r.captureFingerprint(ctx, p.Targets)
	run.Status.ObservedGeneration = run.Generation
	r.applyThresholdsSoundCondition(ctx, run, p)
	r.applyPlanExpandedCondition(ctx, run, p)
	pinEffectiveDeadline(run, p)

	// Deliver before writing: a crash in between redelivers with the same
	// derived DeliveryID, which receivers dedupe. The reverse order would
	// drop the transition entirely.
	r.deliverPhase(ctx, run, p.Sinks, burninv1alpha1.RunRunning)
	if err := r.Status().Update(ctx, run); err != nil {
		return ctrl.Result{}, err
	}
	return ctrl.Result{Requeue: true}, nil
}

// applyThresholdsSoundCondition records what the threshold linter made of the
// gates this run is about to apply.
//
// This is the surface `pkg/verdict.ValidateThresholds` was written for and never
// had. It runs once, at the transition into Running, against the PINNED plan —
// early enough that an operator watching the run sees the note before any
// verdict exists, and late enough that it describes exactly the thresholds that
// will decide it.
//
// It never changes the phase, and it never fails the write it rides on: an
// advisory that could wedge a run would be a worse bug than the one it warns
// about. Malformed thresholds are not here at all — they refused the run at plan
// time, before this point is reachable.
func (r *BurnInRunReconciler) applyThresholdsSoundCondition(ctx context.Context, run *burninv1alpha1.BurnInRun, p *plan) {
	advice := p.unsoundThresholds()

	cond := metav1.Condition{
		Type:               burninv1alpha1.ConditionThresholdsSound,
		Status:             metav1.ConditionTrue,
		Reason:             burninv1alpha1.ReasonThresholdsReviewed,
		ObservedGeneration: run.Generation,
		LastTransitionTime: metav1.NewTime(r.now()),
		Message: "every threshold in this run's pinned plan is a gate this operator can vouch for as a form of comparison. " +
			"That is not a claim about its NUMBER: whether a bound is calibrated for the hardware is measured, not linted.",
	}
	if len(advice) > 0 {
		cond.Status = metav1.ConditionFalse
		cond.Reason = burninv1alpha1.ReasonUnsoundThresholds
		cond.Message = clampConditionMessage(summariseThresholdAdvice(advice))
		log.FromContext(ctx).Info("unsound thresholds in pinned plan", "run", run.Name, "count", len(advice), "detail", cond.Message)
	}
	meta.SetStatusCondition(&run.Status.Conditions, cond)
}

// applyPlanExpandedCondition says how much work this run actually is.
//
// Only set when variants expanded something: a run whose profile means what it
// says needs no note, and a condition that always appears is a condition nobody
// reads. Like the threshold advisory it never changes the phase and never fails
// the write it rides on.
func (r *BurnInRunReconciler) applyPlanExpandedCondition(
	ctx context.Context, run *burninv1alpha1.BurnInRun, p *plan,
) {
	sum := p.variantSummary()
	if len(sum.Expanded) == 0 {
		return
	}
	perNode := sum.Executions * len(p.Targets)
	msg := fmt.Sprintf(
		"variants expanded %d profile entries into %d executions (%s). Across %d target "+
			"nodes that is %d node-executions; at maxConcurrentNodes %d they are not all "+
			"concurrent. This arithmetic is not visible in the profile, which is why it "+
			"is stated here rather than discovered by waiting.",
		sum.Entries, sum.Executions, strings.Join(sum.Expanded, ", "),
		len(p.Targets), perNode, maxConcurrentNodes(run))

	meta.SetStatusCondition(&run.Status.Conditions, metav1.Condition{
		Type:               burninv1alpha1.ConditionPlanExpanded,
		Status:             metav1.ConditionTrue,
		Reason:             burninv1alpha1.ReasonVariantsExpanded,
		ObservedGeneration: run.Generation,
		LastTransitionTime: metav1.NewTime(r.now()),
		Message:            clampConditionMessage(msg),
	})
	log.FromContext(ctx).Info("variants expanded the plan",
		"run", run.Name, "entries", sum.Entries, "executions", sum.Executions)
}

// isConfigError reports whether a resolution failure is the spec's fault
// (missing referent, invalid combination) rather than the cluster's.
func isConfigError(err error) bool {
	if apierrors.IsNotFound(err) {
		return true
	}
	// Structural errors from our own validation carry no API status at all.
	return !apierrors.IsInternalError(err) && apierrors.ReasonForError(err) == metav1.StatusReasonUnknown && !apierrors.IsTimeout(err) &&
		!isTransportError(err)
}

// isTransportError catches the errors a live client surfaces that carry no
// structured API reason (connection refused, context deadline).
func isTransportError(err error) bool {
	s := err.Error()
	return strings.Contains(s, "connection refused") ||
		strings.Contains(s, "context deadline exceeded") ||
		strings.Contains(s, "TLS handshake timeout") ||
		strings.Contains(s, "unavailable")
}

func profileSinks(profile *burninv1alpha1.BurnInProfile) []string {
	if profile == nil {
		return nil
	}
	return profile.Spec.Sinks
}

func (r *BurnInRunReconciler) resolveProfile(ctx context.Context, run *burninv1alpha1.BurnInRun) (*burninv1alpha1.BurnInProfile, []plannedTest, error) {
	var profile burninv1alpha1.BurnInProfile
	if err := r.Get(ctx, types.NamespacedName{Namespace: run.Namespace, Name: run.Spec.ProfileRef}, &profile); err != nil {
		return nil, nil, fmt.Errorf("profile %q: %w", run.Spec.ProfileRef, err)
	}

	tests := make([]plannedTest, 0, len(profile.Spec.Tests))
	for i, pt := range profile.Spec.Tests {
		required := pt.Required == nil || *pt.Required
		switch {
		case pt.TestRef != "" && pt.Inline != nil:
			return &profile, nil, fmt.Errorf("profile test %d sets both testRef and inline", i)
		case pt.TestRef != "":
			var t burninv1alpha1.BurnInTest
			if err := r.Get(ctx, types.NamespacedName{Namespace: run.Namespace, Name: pt.TestRef}, &t); err != nil {
				return &profile, nil, fmt.Errorf("testRef %q: %w", pt.TestRef, err)
			}
			tests = append(tests, inStage(pt.Stage, expandVariants(t.Name, t.Spec, required, pt.Variants))...)
		case pt.Inline != nil:
			tests = append(tests, inStage(pt.Stage, expandVariants(
				fmt.Sprintf("inline-%d-%s", i, pt.Inline.Kind), *pt.Inline, required, pt.Variants))...)
		default:
			return &profile, nil, fmt.Errorf("profile test %d names no testRef and no inline spec", i)
		}
	}
	prof, tests, err := r.withManifest(ctx, run, &profile, tests) // spec.manifestRef; see manifest.go
	if err != nil {
		return prof, tests, err
	}
	return prof, tests, r.resolvePlanBaselines(ctx, run.Namespace, tests) // #699: fromBaseline, pinned with the plan
}

// expandVariants is pkg/plan's, and lives there so cmd/burnin gets the same
// expansion rather than a second implementation of it.
//
// It was unexported here for a while, and the consequence was that `burnin run`
// SILENTLY DROPPED spec.tests[].variants: a four-cell precision sweep ran as
// one execution of the parent test, with none of the cell's thresholds applied
// and no BURNIN_VARIANT_* reaching the runner. See pkg/plan's package comment.
func expandVariants(
	name string,
	spec burninv1alpha1.BurnInTestSpec,
	required bool,
	variants []burninv1alpha1.TestVariant,
) []plannedTest {
	return burninplan.ExpandVariants(name, spec, required, variants)
}

func copyAxes(in map[string]string) map[string]string { return burninplan.CopyAxes(in) }

func (r *BurnInRunReconciler) resolveTargets(ctx context.Context, run *burninv1alpha1.BurnInRun) ([]string, error) {
	sel := run.Spec.Target
	if len(sel.NodeNames) > 0 {
		return sel.NodeNames, nil
	}
	if len(sel.NodeSelector) == 0 && sel.Rack == "" {
		return nil, fmt.Errorf("target selects no nodes: set nodeNames, nodeSelector or rack")
	}
	// target.rack is one more label term, on the run's rack key, ANDed with
	// the selector. A run naming a rack and a selector that disagrees about
	// the key would be selecting a rack it does not count load in.
	match := client.MatchingLabels{}
	for k, v := range sel.NodeSelector {
		match[k] = v
	}
	if sel.Rack != "" {
		key := r.rackKey(run)
		if v, ok := match[key]; ok && v != sel.Rack {
			return nil, fmt.Errorf("target.rack %q and target.nodeSelector %s=%q name different racks", sel.Rack, key, v)
		}
		match[key] = sel.Rack
	}
	var nodes corev1.NodeList
	if err := r.List(ctx, &nodes, match); err != nil {
		return nil, fmt.Errorf("list nodes: %w", err)
	}
	if len(nodes.Items) == 0 {
		return nil, fmt.Errorf("target %v matches no nodes", map[string]string(match))
	}
	names := make([]string, 0, len(nodes.Items))
	for _, n := range nodes.Items {
		names = append(names, n.Name)
	}
	return names, nil
}

// captureFingerprint records what hardware this verdict applies to. v1 reads
// the salient identity from the Node objects; the richer NodeFingerprint CRD
// flow can replace this without changing the envelope shape.
//
// This is data capture, not dispatch: nothing in this controller branches on
// what it finds here. The fingerprint travels with the verdict so a consumer
// can tell which part was judged, and a vendor label appearing in it must never
// become a reason to run a different test.
func (r *BurnInRunReconciler) captureFingerprint(ctx context.Context, targets []string) map[string]string {
	fp := map[string]string{}
	for _, name := range targets {
		var node corev1.Node
		if err := r.Get(ctx, types.NamespacedName{Name: name}, &node); err != nil {
			fp[name] = "node object unavailable at run start"
			continue
		}
		parts := []string{
			"kernel=" + node.Status.NodeInfo.KernelVersion,
			"os=" + node.Status.NodeInfo.OSImage,
			"arch=" + node.Status.NodeInfo.Architecture,
		}
		// Accelerator identity labels if present (device-plugin / GFD / glimmer).
		for _, k := range []string{"nvidia.com/gpu.product", identity.NodeLabel("gpu-arch"), identity.NodeLabel("hw-class")} {
			if v, ok := node.Labels[k]; ok {
				parts = append(parts, k+"="+v)
			}
		}
		fp[name] = strings.Join(parts, " ")
	}
	return fp
}

// ─── Step: execute the pinned plan ────────────────────────────────────────────

// step advances a Running run.
//
// The order of the gates is a policy statement. Cancel dominates everything,
// because a run that could not be stopped would be unstoppable without deleting
// the object. The whole-run deadline comes next, because a suspended run still
// burns the wall clock it was budgeted. Suspend comes last, and only stops new
// work.
func (r *BurnInRunReconciler) step(ctx context.Context, run *burninv1alpha1.BurnInRun, p *plan) (ctrl.Result, error) {
	// Before anything else, cancel included: a run that has decided its terminal
	// phase must never execute again. See resumeTermination.
	if phase := run.Annotations[terminatingAnnotation()]; phase != "" {
		return r.resumeTermination(ctx, run, p, burninv1alpha1.RunPhase(phase))
	}
	if cancelRequested(run) || run.Annotations[cancellingAnnotation()] != "" {
		return r.cancel(ctx, run, p)
	}
	if r.deadlineExceeded(run) {
		return r.expire(ctx, run, p)
	}
	// A checkpoint still owed — after a manager restart, the one the old
	// manager's outbox lost — goes back into the outbox before anything else
	// is sent, and a settled one has its marker cleared.
	r.replayCheckpoint(ctx, run, p)
	// The same for a Running or TestCompleted envelope still owed, and a
	// settled one is struck off (issue #635).
	if err := r.replayPendingDeliveries(ctx, run, p); err != nil {
		return ctrl.Result{}, err
	}

	pass, err := r.execute(ctx, run, p, !suspended(run))
	if err != nil {
		return ctrl.Result{}, err
	}
	// Progress and stall bookkeeping rides the status write this pass makes
	// anyway; a change in it makes the pass dirty so it is written.
	pass.dirty = r.observeProgress(ctx, run, p) || pass.dirty
	// #686: the rack-level fold of a synchronised power-swing test's per-node
	// alignment, as evidence. See powersync.go.
	if r.applyPowerSyncAlignment(run, p) {
		pass.dirty = true
	}

	switch {
	case pass.running || pass.pending:
		return r.persistPass(ctx, run, p, pass)
	case pass.harvested:
		// A test finished this pass: persist before moving on, so the delivery
		// and the recorded result stay adjacent in time.
		if err := r.Status().Update(ctx, run); err != nil {
			return ctrl.Result{}, err
		}
		if err := r.afterDurableWrite(ctx, pass); err != nil {
			return ctrl.Result{}, err
		}
		if pass.checkpointed {
			r.deliverCheckpoint(ctx, run, p.Sinks, r.checkpointSequence(run, p))
		}
		return ctrl.Result{Requeue: true}, nil
	case suspended(run):
		// Every planned execution has reported, but the run is suspended and a
		// suspended run reaches no terminal phase and produces no verdict. It
		// waits, holding its cordons, because that is what the operator asked
		// for; the way to actually end a run is spec.cancel, which is one-way
		// and says so in the phase.
		// A zero pass, deliberately: nothing is in flight, so nothing votes for
		// a faster cadence. A suspended run holding its cordons and waiting for
		// a human gets the settled backstop, which is what it should have — the
		// thing it is waiting for is a spec edit, and that arrives as an event.
		return ctrl.Result{RequeueAfter: r.nextWake(run, passResult{})}, nil
	}
	return r.finalize(ctx, run, p)
}

// passResult is what one sweep of the plan achieved.
type passResult struct {
	// wake, when > 0, caps the next wake-up: the soonest a held launch wants
	// to be asked again (#761).
	wake time.Duration
	// running means at least one execution has a live pod on a node.
	running bool
	// pending means work remains that this pass did not launch — blocked by
	// the concurrency interlock, by suspension, or by a cancel drain.
	pending bool
	// harvested means at least one attempt completed and was recorded.
	harvested bool
	// checkpointed means at least one in-flight result had its evidence
	// refreshed and a Checkpoint envelope is owed.
	checkpointed bool
	// kill are pods to destroy ONCE the status recording why is durable. See
	// advanceEffect.kill for the failure this ordering prevents.
	kill []*corev1.Pod
	// reap are terminated segment pods to delete once status is durable. See
	// advanceEffect.reap.
	reap []*corev1.Pod
	// reapServices are rendezvous Services to delete once status is durable.
	// See advanceEffect.reapServices.
	reapServices []*corev1.Service
	// checkpointEvery is the shortest checkpoint interval among the tests
	// actually IN FLIGHT this pass, or 0 when none of them checkpoints.
	//
	// This is the whole of #158. The wake used to come from the plan-wide
	// minimum, so one test with a 60-second interval set the cadence for a
	// profile whose other tests check in hourly — INCLUDING while those other
	// tests were the only ones running. The information was already on the
	// pass; it was simply not threaded through.
	checkpointEvery time.Duration
	// awaitingStart means some in-flight pod has not started yet.
	//
	// That is the window where scheduling problems appear — unschedulable,
	// ImagePullBackOff, a node that went away — and where a fast reaction is
	// worth the apiserver traffic. Once every pod is running, the run is doing
	// exactly what it was asked to do and there is nothing to learn by asking
	// again in thirty seconds.
	awaitingStart bool
	// dirty means status was mutated and has to be written back. It is tracked
	// separately from harvested because merely OPENING a result — recording
	// that an execution has started on a node — is a status change with no
	// completion attached, and losing it would leave a long soak with no
	// StartedAt and nothing on a dashboard until the day it finishes.
	dirty bool
	// rendezvous means a Pair execution is between its two pods: the server is
	// up and the client is gated on it becoming Ready. It only affects how soon
	// the next pass is scheduled — the window is dead time on hardware the run
	// is already holding, so it is worth a tighter backstop than the general
	// waiting poll.
	rendezvous bool
	// rackWait means a rack limit held back work this pass. The capacity it is
	// waiting for is freed by other runs, whose pods raise no event here, so
	// it keeps the waiting poll rather than the settled one.
	rackWait bool
	// rackWake, when positive, is when the rack ramp next lets this run take
	// a step; the pass wakes then rather than at the waiting poll.
	rackWake time.Duration
}

// advanceEffect is the side effect one execution had on the run's status.
type advanceEffect struct {
	// wake, when > 0, is how soon a launch held back on purpose (start jitter,
	// the facility ceiling — #761) wants to be asked again.
	wake         time.Duration
	dirty        bool
	checkpointed bool
	rendezvous   bool
	// kill are pods this pass decided to destroy, DEFERRED until the status
	// recording that decision is durable.
	//
	// This is the #84 rule applied to the timeout paths, which is issue #247:
	// terminate had it right and these five sites had it inverted. They deleted
	// the pod, then recorded the Error in memory, and left the write to step —
	// so a lost resourceVersion race, or an error from any LATER target in the
	// same pass, discarded the record while the pod stayed destroyed. The
	// attempt then never happened as far as the apiserver was concerned,
	// ErrorRetries was never incremented, and the run recreated the same pod
	// under the same attempt number: a loop that spends no retry budget and
	// records nothing, which is exactly what a rolling update of the manager
	// produces.
	//
	// Carrying the pods here instead of deleting in place keeps ONE place
	// responsible for the ordering, the same way completeAttempt is the one
	// place a verdict is decided.
	kill []*corev1.Pod
	// reap are TERMINATED segment pods whose harvest is recorded and which no
	// longer back an attempt kept in status (issue #765). Deleted, like kill,
	// only once that status is durable.
	reap []*corev1.Pod
	// reapServices are rendezvous Services of attempts this pass closed
	// (issue #645, ReapRendezvous). Deleted, like reap, once status is durable.
	reapServices []*corev1.Service
	// logsRead is set by a Pair or Group harvest that read every terminated
	// member's log; ReapRendezvous deletes a passing attempt's pods only then.
	logsRead bool
}

// execute sweeps the plan once. launch=false harvests and checkpoints exactly
// as usual but starts nothing new, which is what both suspension and a graceful
// cancel need: neither is a reason to throw away an execution already paid for.
func (r *BurnInRunReconciler) execute(ctx context.Context, run *burninv1alpha1.BurnInRun, p *plan, launch bool) (passResult, error) {
	var out passResult
	// resultFor is called for every unit below; index it for this sweep only.
	// See resultindex.go for why the index must not outlive the pass.
	defer passIndex.track(run)()

	busy, awaitingStart, err := r.busyNodes(ctx, run)
	if err != nil {
		return out, err
	}
	// A WAVE CAN BE MANY PODS LONG, so the nodes this run HOLDS are not only the
	// ones with a pod alive this instant.
	//
	// busyNodes counts live pods, which was the whole truth while every execution
	// was one pod. A segmented soak is not: between segment N and segment N+1
	// there is a moment with no pod at all, and a repeat and an error-retry have
	// the same gap. Reading the interlock from live pods alone made that gap look
	// like released capacity, so a second target took the slot and
	// releaseHeldNodes gave the first node's cordon back — halfway through a
	// multi-day acceptance soak.
	//
	// Both halves of that are severe. The soak STOPS BEING A SOAK: at cap 1 over
	// two targets each node runs one window then idles for one, and a part
	// allowed to cool for as long as it was loaded never reaches the thermal
	// steady state the test exists to hold it at, so throttling and
	// heat-dependent faults are precisely what that schedule cannot find. And the
	// cordon is the only thing keeping FOREIGN workload off a node under burn-in
	// — runner pods tolerate node.kubernetes.io/unschedulable, so the cordon
	// never protected against this operator, only against everything else — which
	// means ordinary fleet work could land beside a measurement in progress.
	//
	// Seeding rather than replacing is deliberate: this can only ever make the
	// run hold MORE, never less, so the live-pod count stays the floor and a
	// controller restart still cannot lose track of what is already running.
	for node := range holdingNodes(run) {
		busy[node] = true
	}
	for node := range nodeMajorHolding(run, p) { // stages.go
		busy[node] = true
	}
	// A pod that exists and has not started keeps the fast cadence: that is the
	// window where scheduling problems appear — unschedulable, ImagePullBackOff,
	// a node that went away — and where a fast reaction is worth the traffic.
	out.awaitingStart = awaitingStart
	racks, err := r.newRackGate(ctx, run, p.Targets)
	if err != nil {
		return out, err
	}
	w := &wave{capNodes: maxConcurrentNodes(run), racks: racks}

	for i := range p.Tests {
		t := p.Tests[i]
		if p.FailFast && hasRequiredFailure(run, p) {
			// Remaining tests are never scheduled; termination cleans up any
			// pods already in flight. Their absence from Results is the record
			// that they did not run.
			break
		}

		// Tests the operator can settle without scheduling anything.
		if settled := r.settleWithoutPod(ctx, run, p, t); settled {
			continue
		}
		// A companion runs from its anchor's step below, not in order (oob.go).
		if drivenByAnchor(run, p, t) {
			continue
		}

		var test passResult
		apply := func(state advanceState, effect advanceEffect) {
			test.wake = minWake(test.wake, effect.wake)
			test.checkpointed = test.checkpointed || effect.checkpointed
			test.dirty = test.dirty || effect.dirty
			test.rendezvous = test.rendezvous || effect.rendezvous
			test.kill = append(test.kill, effect.kill...)
			test.reap = append(test.reap, effect.reap...)
			test.reapServices = append(test.reapServices, effect.reapServices...)
			switch state {
			case advanceRunning:
				test.running = true
				// This test is in flight, so ITS checkpoint interval is one the
				// wake has to respect. A test that is not running does not get
				// a vote, which is the fix.
				if cp := checkpointInterval(&t.Spec); cp > 0 &&
					(test.checkpointEvery == 0 || cp < test.checkpointEvery) {
					test.checkpointEvery = cp
				}
			case advancePending:
				test.pending = true
			case advanceHarvested:
				test.harvested = true
			}
		}

		switch t.Spec.Scope {
		case burninv1alpha1.ScopePair:
			// One execution over two nodes, not two executions. advancePair
			// owns the whole unit — both pods, the rendezvous Service, the
			// ready gate and the single combined verdict.
			state, effect, err := r.advancePair(ctx, run, p, i, t, launch, busy, w)
			if err != nil {
				return out, err
			}
			apply(state, effect)
		case burninv1alpha1.ScopeGroup:
			// One execution over EVERY target node. advanceGroup owns the whole
			// unit — every rank's pod, the rendezvous Service, the root ready
			// gate and the single combined verdict.
			state, effect, err := r.advanceGroup(ctx, run, p, i, t, launch, busy, w)
			if err != nil {
				return out, err
			}
			apply(state, effect)
		default:
			for _, node := range p.Targets {
				if !reachable(run, p, i, node) { // node-major: an earlier step is owed here (stages.go)
					apply(advancePending, advanceEffect{})
					continue
				}
				if isNodeCycle(&t.Spec) { // a loop across reboots: cycle.go
					state, effect, err := r.advanceCycle(ctx, run, p, i, t, node, launch, busy, w)
					if err != nil {
						return out, err
					}
					apply(state, effect)
					continue
				}
				if isThermalCycle(&t.Spec) { // load, cool-down, health: thermalcycle.go
					state, effect, err := r.advanceThermalCycle(ctx, run, p, i, t, node, launch, busy, w)
					if err != nil {
						return out, err
					}
					apply(state, effect)
					continue
				}
				state, effect, err := r.advance(ctx, run, p, i, t, node, launch, busy, w)
				if err != nil {
					return out, err
				}
				apply(state, effect)
				if err := r.advanceCompanions(ctx, run, p, i, t, node, launch, busy, w, apply); err != nil {
					return out, err
				}
			}
		}

		out.wake = minWake(out.wake, test.wake)
		out.running = out.running || test.running
		out.pending = out.pending || test.pending
		out.harvested = out.harvested || test.harvested
		out.checkpointed = out.checkpointed || test.checkpointed
		out.dirty = out.dirty || test.dirty
		out.rendezvous = out.rendezvous || test.rendezvous
		out.kill = append(out.kill, test.kill...)
		out.reap = append(out.reap, test.reap...)
		out.reapServices = append(out.reapServices, test.reapServices...)
		if test.checkpointEvery > 0 &&
			(out.checkpointEvery == 0 || test.checkpointEvery < out.checkpointEvery) {
			out.checkpointEvery = test.checkpointEvery
		}

		// Tests run in plan order, one at a time: the next test must not start
		// on a node while this one still owes it a result there. Two tests
		// overlapping on one node would also break the concurrency interlock's
		// meaning, since the cap counts nodes, not pods.
		//
		// The one exception is a wave of a pair matrix: its pairs are
		// node-disjoint by construction (pkg/plan.SchedulePairs), so the next
		// pair of the SAME wave may start beside this one, still subject to
		// the interlock in startPair. The next wave waits for this one. The
		// members of a mixed-load stage, and every test under node-major order,
		// are swept on too (sweepOn, stages.go).
		if (test.running || test.pending || test.harvested) && !sweepOn(p, i) {
			if sameMatrixWave(p, i) {
				continue
			}
			break
		}
	}

	// The run-scoped fault watch follows the wave onto each node, in the same
	// pass as the node's first test pod. A watcher is not load and is not in
	// busy; see faultwatch.go.
	if launch {
		if err := r.ensureFaultWatchers(ctx, run, p, busy); err != nil {
			return out, err
		}
	}

	out.dirty = foldStages(run, p, r.now()) || out.dirty // stages.go

	// Give back everything this run is holding that it is no longer using.
	// busy is the wave — nodes with a live pod, plus the ones admitted during
	// this pass — so anything cordoned and not in it is capacity the run is
	// sitting on for nothing.
	released, err := r.releaseHeldNodes(ctx, run, busy)
	if err != nil {
		return out, err
	}
	out.dirty = out.dirty || released
	// Say when a rack limit is what is holding work back, and keep the fast
	// cadence while it is: the capacity frees up when ANOTHER run lets go,
	// which raises no event on this run's pods.
	if racks != nil && racks.blocked != "" {
		out.rackWait = true
		out.rackWake = racks.rampWake()
	}
	if r.applyRackCondition(run, racks) {
		out.dirty = true
	}
	return out, nil
}

// persistPass writes whatever the pass produced and schedules the next wake-up.
func (r *BurnInRunReconciler) persistPass(ctx context.Context, run *burninv1alpha1.BurnInRun, p *plan, pass passResult) (ctrl.Result, error) {
	if pass.dirty || pass.harvested || pass.checkpointed || len(pass.kill) > 0 || len(pass.reap) > 0 {
		if err := r.Status().Update(ctx, run); err != nil {
			return ctrl.Result{}, err
		}
	}
	// Issue #616: this arm is taken whenever ANY execution is still running or
	// pending, which on a multi-target run is nearly every pass. It used to
	// write status and drop the kill list, so an overdue pod recorded as Error
	// stayed alive, kept its node in the busy set and kept its cordon — and at
	// maxConcurrentNodes 1 every other target waited behind it until the run
	// was deleted.
	if err := r.afterDurableWrite(ctx, pass); err != nil {
		return ctrl.Result{}, err
	}
	if pass.checkpointed {
		// Delivered after the status write, unlike a phase change: a checkpoint
		// is evidence rather than a transition, so the cheap failure is a
		// consumer seeing a snapshot the object already holds. The expensive
		// one would be re-deriving a delivery from status that never landed.
		r.deliverCheckpoint(ctx, run, p.Sinks, r.checkpointSequence(run, p))
	}
	wake := r.nextWake(run, pass)
	if pass.rendezvous && wake > rendezvousPollInterval {
		wake = rendezvousPollInterval
	}
	wake = minWake(wake, pass.wake)
	return ctrl.Result{RequeueAfter: wake}, nil
}

// nextWake is the backstop poll interval while work is outstanding.
//
// Pod events drive the common case; this covers the pod that never emits one,
// the checkpoint that is due before the next event, and the run deadline that
// would otherwise be noticed up to a poll interval late.
//
// # Why this is not a constant — issue #158
//
// It used to floor at 30 seconds for the whole of a run, so a seven-day soak
// reconciled roughly 20,000 times, and every pass listed pods to recompute the
// busy set, possibly fetched logs, and possibly wrote status. For a run that is
// BY DESIGN doing nothing observable for hours at a stretch, that is a lot of
// apiserver traffic to learn nothing.
//
// Two things decide the cadence now, and both come from the pass rather than
// from the plan:
//
//   - the checkpoint intervals of the tests actually IN FLIGHT. The plan-wide
//     minimum meant one 60-second test set the cadence for a profile whose
//     other tests check in hourly, including while those other tests were the
//     only ones running.
//   - whether every in-flight pod has STARTED. Before they start is the window
//     where scheduling problems appear and a fast reaction is worth the
//     traffic; after, the run is doing exactly what it was asked to and there
//     is nothing to learn by asking again in thirty seconds.
//
// A day-long run goes from roughly 2,880 wakes to roughly 288.
//
// checkpointSequence is deliberately NOT changed by any of this: it stays
// derived from the pinned plan-wide minimum, because it is what makes a
// checkpoint's DeliveryID stable across retries, and changing its basis
// mid-flight would break idempotency for every consumer.
func (r *BurnInRunReconciler) nextWake(run *burninv1alpha1.BurnInRun, pass passResult) time.Duration {
	wake := settledPollInterval
	if pass.awaitingStart || pass.rackWait {
		wake = waitingPollInterval
	}
	if cp := pass.checkpointEvery; cp > 0 && cp < wake {
		wake = cp
	}
	if rw := pass.rackWake; rw > 0 && rw < wake {
		wake = rw
	}
	if d := runDeadline(run); d > 0 && run.Status.StartedAt != nil {
		if remaining := run.Status.StartedAt.Add(d).Sub(r.now()); remaining > 0 && remaining < wake {
			wake = remaining
		}
	}
	// No zero guard, deliberately. Every assignment above is positive-guarded —
	// the backstop constants are positive, checkpointEvery is taken only when
	// `> 0`, and the deadline remainder only when `> 0` — so a non-positive wake
	// is unreachable. A guard for it was written first and removed when mutating
	// it away changed nothing: an unreachable branch in the shape of a safety
	// net is worse than none, because it invites the reader to believe something
	// is being defended. TestTheWakeIsAlwaysPositive pins the property itself.
	return wake
}

// advanceState is what one (test, node) execution did this pass.
type advanceState int

const (
	// advanceDone: the execution has a terminal result and owes nothing.
	advanceDone advanceState = iota
	// advanceRunning: a pod exists and has not terminated.
	advanceRunning
	// advancePending: work remains but nothing was launched for it.
	advancePending
	// advanceHarvested: an attempt completed and was recorded this pass.
	advanceHarvested
)

// advance moves one (test, node) execution forward by exactly one step.
func (r *BurnInRunReconciler) advance(
	ctx context.Context,
	run *burninv1alpha1.BurnInRun,
	p *plan,
	index int,
	t plannedTest,
	node string,
	launch bool,
	busy map[string]bool,
	w *wave,
) (advanceState, advanceEffect, error) {
	var none advanceEffect
	nodes := []string{node}

	res := resultFor(run, t.Name, node)
	if res != nil && res.Phase.IsTerminal() {
		return advanceDone, none, nil
	}

	attempt, opened := nextAttempt(res)
	name := podName(run, index, node, attempt)

	var pod corev1.Pod
	key := types.NamespacedName{Namespace: run.Namespace, Name: name}
	err := r.Get(ctx, key, &pod)
	if apierrors.IsNotFound(err) && opened {
		// THE ATTEMPT IS OPEN, so this run has seen its pod start, and the pod
		// is gone — issue #617. A drain, a taint eviction or the pod GC took it.
		// Launching again here re-created the same pod under the same attempt:
		// the soak restarted from zero with no Error, no retry budget spent and
		// the original StartedAt. The informer is asked a second time through
		// the uncached reader first, so a cache that merely lags is not mistaken
		// for a deletion.
		err = r.uncached().Get(ctx, key, &pod)
		if apierrors.IsNotFound(err) {
			r.completeAttempt(ctx, run, p, t, nodes, attempt, name, nil, runner.Result{
				Verdict: runner.VerdictError,
				Message: podVanishedMessage,
			})
			return advanceHarvested, advanceEffect{dirty: true}, nil
		}
	}
	switch {
	case apierrors.IsNotFound(err):
		if !launch {
			return advancePending, none, nil
		}
		if paused, changed := r.pauseSegment(ctx, run, res, nodes); paused {
			return advancePending, advanceEffect{dirty: changed}, nil
		}
		// The facility interlock. This is the single place a run can add load
		// to the room, and the cap is enforced here rather than by slicing the
		// target list up front so that it is honoured across tests, across
		// repeats, and across a controller restart — the count comes from the
		// pods that actually exist, not from a wave index nobody persisted.
		oob := isOutOfBand(&t.Spec) // off-node, no cordon, no slot: see oob.go
		if !oob && !w.admits(busy, nodes) {
			return advancePending, none, nil
		}
		// Admitted: a soak resumed from an earlier run opens its result now.
		r.resumeSoak(ctx, run, t, nodes)
		newPod, buildErr := podForTest(run, index, attempt, t.Name, &t.Spec, t.Axes, node, r.vendorFor(ctx, node), run.Spec.Target, nil)
		withNodeAgent(newPod, p.NodeAgent, t.Name, attempt, run.Status.StartedAt) // see nodeagent.go
		r.expectAccelerators(ctx, node, newPod)
		setRunNodeCount(newPod, len(p.Targets))
		if buildErr != nil {
			// Unbuildable pod (no image for the kind): machinery error, and
			// asking again cannot fix it.
			r.completeAttempt(ctx, run, p, t, nodes, attempt, "", nil,
				runner.Result{Verdict: runner.VerdictError, Message: buildErr.Error()})
			return advanceHarvested, advanceEffect{dirty: true}, nil
		}
		// Segment N runs on its own operands and compares its reference against the
		// last segment that used the same ones. Prepended so
		// an explicit spec.runner.env still wins.
		if carry := segmentRunnerEnv(string(run.UID), &t.Spec, res); len(carry) > 0 && len(newPod.Spec.Containers) > 0 {
			c := &newPod.Spec.Containers[0]
			c.Env = append(carry, c.Env...)
		}
		if oob {
			refusal, oobErr := r.prepareOutOfBand(ctx, run, p, t, newPod)
			if oobErr != nil {
				return advancePending, none, oobErr
			}
			if refusal != "" {
				r.completeAttempt(ctx, run, p, t, nodes, attempt, "", nil,
					runner.Result{Verdict: runner.VerdictError, Message: refusal})
				return advanceHarvested, advanceEffect{dirty: true}, nil
			}
		}
		// #686: the shared wall-clock schedule, for a synchronised power-swing
		// test only. See powersync.go.
		if syncErr := r.stampPowerSync(ctx, run, p, t, node, newPod); syncErr != nil {
			return advancePending, none, syncErr
		}
		// #761: start jitter, the facility ceiling and the load ramp. See
		// loadshaping.go. An out-of-band test loads no node, so it is not
		// gated or counted against the ceiling.
		var gate launchGate
		if !oob {
			var gateErr error
			gate, gateErr = r.gateLaunch(ctx, run, t, nodes, attempt, newPod)
			if gateErr != nil || gate.wait > 0 {
				return advancePending, gate.effect(), gateErr
			}
		}
		// Hold the node BEFORE the pod exists, so nothing else can be scheduled
		// beside a burn-in that is about to saturate it.
		cordoned := false
		if !oob {
			var cordonErr error
			if cordoned, cordonErr = r.cordonNode(ctx, run, node, &t.Spec); cordonErr != nil {
				return advancePending, none, cordonErr
			}
		}
		// Cordoned, so nothing new lands; now what was already there. See
		// drain.go.
		proceed, state, effect, drainErr := r.drainBeforeLoad(ctx, run, p, t, nodes, attempt, busy, cordoned)
		if !proceed {
			return state, effect, drainErr
		}
		cordoned = effect.dirty
		if ownErr := controllerutil.SetControllerReference(run, newPod, r.Scheme); ownErr != nil {
			return advancePending, advanceEffect{dirty: cordoned}, ownErr
		}
		if createErr := r.Create(ctx, newPod); createErr != nil && !apierrors.IsAlreadyExists(createErr) {
			return advancePending, advanceEffect{dirty: cordoned}, createErr
		}
		if !oob {
			busy[node] = true
		}
		return advanceRunning, advanceEffect{dirty: cordoned || gate.dirty}, nil
	case err != nil:
		return advancePending, none, err
	}

	if podLive(&pod) && !isOutOfBand(&t.Spec) {
		busy[node] = true
	}

	// An out-of-band pod runs OFF its node by design (oob.go), so only its
	// label can say which node it is about.
	if !podOnNode(&pod, node) && !(isOutOfBand(&t.Spec) && pod.Labels[labelNode()] == node) {
		// Issue #627: the name resolved to some OTHER execution's pod. Nothing
		// it reports is about this node, so it is neither harvested nor killed;
		// this attempt is closed as an Error and the next one gets a new name.
		r.completeAttempt(ctx, run, p, t, nodes, attempt, "", nil, runner.Result{
			Verdict: runner.VerdictError,
			Message: collisionMessage(&pod, node),
		})
		return advanceHarvested, advanceEffect{dirty: true}, nil
	}

	if interruptedByDeletion(&pod) {
		// Deleted from outside while this attempt was running — issue #617.
		// Whatever it says next is a runner being stopped, not a measurement.
		// The Error spends retry budget, and a soak re-runs the same segment.
		msg := podInterruptedMessage
		if d := interruptionDetail(&pod); d != "" {
			msg += " [" + d + "]"
		}
		r.completeAttempt(ctx, run, p, t, nodes, attempt, pod.Name, &pod, runner.Result{
			Verdict: runner.VerdictError,
			Message: msg,
		})
		return advanceHarvested, advanceEffect{dirty: true}, nil
	}

	_, terminated, _, _ := podOutcome(&pod)
	if !terminated {
		// activeDeadlineSeconds only starts once the pod is bound to a node;
		// an unschedulable pod (typo'd node name, missing toleration) has no
		// deadline at all and would wedge the run in Running forever.
		if r.podOverdue(&pod, &t.Spec) {
			// Recorded now, destroyed by step once the record is durable.
			overdue := pod
			r.completeAttempt(ctx, run, p, t, nodes, attempt, pod.Name, &pod, runner.Result{
				Verdict: runner.VerdictError,
				Message: fmt.Sprintf("pod never completed within its window (last phase %q) — unschedulable target or stuck image pull; no verdict%s",
					pod.Status.Phase, pendingDetail(&pod)),
			})
			return advanceHarvested, advanceEffect{dirty: true, kill: []*corev1.Pod{&overdue}}, nil
		}
		if !podStarted(&pod) {
			// Scheduled but not executing. Nothing has been tested yet, so no
			// result is opened and StartedAt stays unset.
			return advanceRunning, none, nil
		}
		if verdict, ended := r.liveVerdict(ctx, t, nodes, &pod); ended {
			// Recorded now, destroyed by step once the record is durable —
			// the overdue rule, for a node lost or a runner hung under load.
			stalled := pod
			r.completeAttempt(ctx, run, p, t, nodes, attempt, pod.Name, &pod, verdict)
			return advanceHarvested, advanceEffect{dirty: true, kill: []*corev1.Pod{&stalled}}, nil
		}
		_, opened := r.beginAttempt(run, t, nodes, attempt, &pod)
		checkpointed := r.checkpoint(ctx, run, t, node, &pod)
		return advanceRunning, advanceEffect{dirty: opened || checkpointed, checkpointed: checkpointed}, nil
	}

	// Terminated. Open the result if we never observed the pod running — the
	// execution plainly happened and must not be recorded as having no start.
	r.beginAttempt(run, t, nodes, attempt, &pod)

	parsed, logErr := r.harvestPod(ctx, t, &pod)
	if logErr != nil && parsed.Verdict == runner.VerdictPass && len(t.Spec.Thresholds) > 0 &&
		missingThresholdMetric(parsed, t.Spec.Thresholds) {
		// The exit code says pass but the metrics are gone and thresholds
		// exist. Fail-closed evaluation would blame the hardware for a log
		// fetch failure; the honest verdict is Error, machinery's fault.
		parsed.Verdict = runner.VerdictError
		parsed.Message = fmt.Sprintf("runner logs unavailable (%v) — thresholds cannot be evaluated; no verdict", logErr)
	}
	kept := passedAttempts(resultFor(run, t.Name, node))
	r.completeAttempt(ctx, run, p, t, nodes, attempt, pod.Name, &pod, parsed)
	// After completeAttempt, which is what guarantees the result exists — and
	// before the pod is deleted, because a container's log is the only copy of
	// its stdout and the kubelet reclaims it with the pod.
	r.harvestArtifacts(ctx, run, t.Name, nodes, pod.Name, parsed.Artifacts)
	return advanceHarvested, advanceEffect{
		dirty: true,
		reap: segmentPodsToReap(run.Namespace, kept, resultFor(run, t.Name, node), func(a int32) []string {
			return []string{podName(run, index, node, a)}
		}),
	}, nil
}

// podVanishedMessage and podInterruptedMessage are the two ways issue #617
// reaches an attempt: the pod is gone, or it is going.
const (
	podVanishedMessage = "PodVanished: this attempt's pod was deleted from outside the run (a drain, an eviction or pod " +
		"garbage collection) after it started and before it reported — the execution was interrupted; no verdict"
	podInterruptedMessage = "PodInterrupted: this attempt's pod was deleted from outside the run before its runner " +
		"finished — the execution was interrupted; no verdict"
)

// passedAttempts is the set of PASSED attempt numbers a result lists.
func passedAttempts(res *burninv1alpha1.TestResult) map[int32]bool {
	out := map[int32]bool{}
	if res == nil {
		return out
	}
	for _, a := range res.Attempts {
		if a.Phase == burninv1alpha1.RunPassed {
			out[a.Attempt] = true
		}
	}
	return out
}

// segmentPodsToReap is issue #765's rule: a passing segment's pods are deleted
// once truncateAttempts has dropped its attempt from status. Those are the
// uneventful windows past the last keptPassingSegments; every attempt status
// still lists — the first one, the recent passing ones and every non-passing
// one — keeps its pods and therefore its logs. Only attempts that were in
// `before` qualify, so an attempt this pass never saw listed as Passed cannot
// be named.
//
// podsOf names every pod of one attempt: one at Node scope, both ends at Pair,
// every rank at Group. The names are derived, not read from the attempt,
// because an attempt records only its initiating pod.
func segmentPodsToReap(namespace string, before map[int32]bool, res *burninv1alpha1.TestResult,
	podsOf func(attempt int32) []string) []*corev1.Pod {
	if res == nil || res.SegmentsRequired <= 0 || len(before) == 0 {
		return nil
	}
	after := passedAttempts(res)
	var out []*corev1.Pod
	for attempt := range before {
		if after[attempt] {
			continue
		}
		for _, name := range podsOf(attempt) {
			out = append(out, &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name}})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// collisionMessage is the Error for a pod found under an execution's name but
// placed for another node — issue #627.
func collisionMessage(pod *corev1.Pod, planned string) string {
	return fmt.Sprintf("pod %s is labelled for node %q but this execution planned it on node %q — "+
		"a pod name collision; its result is not this node's and no verdict was taken from it",
		pod.Name, pod.Labels[labelNode()], planned)
}

// harvestPod turns a terminated pod into a parsed runner result, plus whatever
// went wrong reading its log.
//
// It deliberately stops short of the log-fetch rule ("a pass we cannot verify is
// an Error, not a Fail"), because that rule is about an EXECUTION and a Pair
// execution has two pods. Applying it per pod would error a pair whose client
// reported every number a threshold asks for merely because the server's log
// was unreadable. The callers apply it once, to the unit.
func (r *BurnInRunReconciler) harvestPod(ctx context.Context, t plannedTest, pod *corev1.Pod) (runner.Result, error) {
	exitCode, _, reason, detail := podOutcome(pod)
	stdout, logErr := r.fetchLogs(ctx, pod)
	parsed := runner.Parse(string(t.Spec.Kind), stdout, exitCode)
	parsed = mergeNodeAgentWindow(ctx, pod, parsed)             // see nodeagent.go
	parsed = r.applyManifest(ctx, t, pod.Spec.NodeName, parsed) // see manifest.go
	if parsed.Verdict == runner.VerdictError {
		// THE KUBELET'S OWN DETAIL, and it is the whole point of carrying it
		// (#52). A container that never started produces no stdout at all, so
		// this is the ONLY thing that can say why: for a StartError the message
		// is the createContainer hook failure, and for an ImagePullBackOff it
		// names the image and the registry error. Without it every unstartable
		// container recorded the same sentence, and a fleet-wide outage caused
		// by a broken CDI hook was indistinguishable from a typo in
		// spec.runner.image.
		account := fmt.Sprintf("runner terminated abnormally (exit %d, reason %q)", exitCode, reason)
		if d := strings.TrimSpace(detail); d != "" {
			account += ": " + clampPodDetail(d)
		}
		switch {
		case parsed.Message == "":
			parsed.Message = account
		case !runnerChoseExitCode(exitCode):
			// The runner said something AND the exit code is not one it can
			// produce, so the process was ended by something outside it and the
			// kubelet is the only witness to what. Both are kept: the runner's
			// last words say how far it got, the kubelet's account says what
			// stopped it.
			//
			// This branch used to be missing, and the omission cost exactly the
			// evidence #280 is short of. A pod SIGKILLed after printing its
			// marker parses as Error (137 is not a contract code) with a
			// non-empty Message, so it took the FIRST branch's place and the
			// kubelet's reason was dropped — including "OOMKilled", which is the
			// one field that distinguishes an out-of-memory kill from every
			// other 137. The stored result read as though the runner had had its
			// say and ended itself.
			parsed.Message += " [" + account + "]"
		}
	}
	if reason == "DeadlineExceeded" {
		// The kubelet killed the pod at its deadline. Whatever the container
		// exited with — including 0 from a SIGTERM-trapping entrypoint — the
		// test did not run to completion, so there is no verdict.
		parsed.Verdict = runner.VerdictError
		parsed.Message = "test exceeded its deadline and was killed — no verdict"
	}
	return parsed, logErr
}

// settleWithoutPod records results for tests that must not schedule anything.
//
// The list is deliberately short, and it is about what THIS OPERATOR cannot
// execute — never about what a given piece of hardware supports. "This test
// does not apply to this part" is the runner's judgement, returned as exit 2,
// and it is made after looking at the device rather than at a label.
//
// Node, Pair, Group and Rack all execute. What is left here is an UNRECOGNISED scope,
// which is reachable because TestScope is an open string on the API: a run
// created against a newer CRD, or simply a typo, must land as Error rather than
// be quietly dropped — a required acceptance test the operator cannot run must
// never let hardware pass by omission.
func (r *BurnInRunReconciler) settleWithoutPod(ctx context.Context, run *burninv1alpha1.BurnInRun, p *plan, t plannedTest) bool {
	switch t.Spec.Scope {
	case "", burninv1alpha1.ScopeNode, burninv1alpha1.ScopePair, burninv1alpha1.ScopeGroup, burninv1alpha1.ScopeRack:
		return false
	}
	if resultFor(run, t.Name, "") == nil {
		now := metav1.NewTime(r.now())
		r.appendSettled(ctx, run, p, burninv1alpha1.TestResult{
			Name:       t.Name,
			Kind:       t.Spec.Kind,
			Scope:      t.Spec.Scope,
			Phase:      burninv1alpha1.RunError,
			FinishedAt: &now,
			Message: fmt.Sprintf("scope %q is not a scope this operator version recognises (it runs Node, Pair, Group and Rack scope) — "+
				"the test was NOT run; treat this hardware as unjudged for it", t.Spec.Scope),
		})
	}
	return true
}

func (r *BurnInRunReconciler) fetchLogs(ctx context.Context, pod *corev1.Pod) (string, error) {
	if r.PodLogs == nil {
		return "", nil
	}
	out, err := r.PodLogs(ctx, pod.Namespace, pod.Name)
	if errors.Is(err, ErrLogTruncated) {
		// The end of the log is intact; callers decide what a dropped head costs.
		return out, err
	}
	if err != nil {
		log.FromContext(ctx).Error(err, "could not read runner logs", "pod", pod.Name)
		return "", err
	}
	return out, nil
}

// podWindow is the whole life this operator allows ONE pod of a test: its
// execution duration, plus the deadline grace the kubelet gets for start-up,
// plus the scheduling grace it gets for being placed at all.
//
// One SEGMENT's window for a segmented soak; podForTest sizes the pod's own
// deadline from the same executionDurationSeconds, and the two must not
// disagree about the same pod. It is a function rather than an expression
// because the heat declaration's expiry is sized from it too (see heatExpiry),
// and a marker that could expire before the operator itself gave up on the pod
// would let a soak be drained mid-measurement.
func podWindow(spec *burninv1alpha1.BurnInTestSpec) time.Duration {
	return time.Duration(executionDurationSeconds(spec)+deadlineGraceSeconds)*time.Second + schedulingGracePeriod
}

// podOverdue reports whether a non-terminated pod has outlived its whole
// window: duration + deadline grace + scheduling grace since creation.
func (r *BurnInRunReconciler) podOverdue(pod *corev1.Pod, spec *burninv1alpha1.BurnInTestSpec) bool {
	// A zero CreationTimestamp means the server never stamped the object
	// (only possible in tests); "overdue since year 1" is not a judgment.
	if pod.CreationTimestamp.IsZero() {
		return false
	}
	return r.now().Sub(pod.CreationTimestamp.Time) > podWindow(spec)
}

// ─── Attempts ─────────────────────────────────────────────────────────────────

// beginAttempt opens the result for (test, node) if it does not exist and
// records that an execution has started. The second return says whether it
// changed anything, so the caller knows a status write is owed.
//
// It is idempotent, and it is the ONLY place TestResult.StartedAt is set. The
// distinction it encodes: a pod that exists is scheduling, a pod the kubelet
// has started is testing. Only the second is time the hardware was occupied,
// which is why StartedAt is left nil for a pod that never started at all — an
// unschedulable pod reaped after its grace period has an Error and a
// FinishedAt, and honestly no start.
func (r *BurnInRunReconciler) beginAttempt(
	run *burninv1alpha1.BurnInRun,
	t plannedTest,
	nodes []string,
	attempt int32,
	pod *corev1.Pod,
) (*burninv1alpha1.TestResult, bool) {
	before := len(run.Status.Results)
	res := ensureResult(run, t, nodes)
	changed := len(run.Status.Results) != before

	var started *metav1.Time
	if pod != nil && podStarted(pod) {
		s := attemptStart(pod, r.now())
		started = &s
		if res.StartedAt == nil {
			res.StartedAt = &s
			changed = true
		}
	}

	if n, inProgress := nextAttempt(res); inProgress && n == attempt {
		a := &res.Attempts[len(res.Attempts)-1]
		if a.StartedAt == nil && started != nil {
			a.StartedAt = started
			changed = true
		}
		return res, changed
	}
	res.Attempts = append(res.Attempts, burninv1alpha1.TestAttempt{
		Attempt: attempt,
		Trigger: triggerFor(res),
		// The rank-0 / initiating node, which at Node scope is the only one and
		// at Pair scope is the server. TestResult.Nodes carries the full set.
		Node:      nodes[0],
		PodName:   podNameOf(pod),
		Phase:     burninv1alpha1.RunRunning,
		StartedAt: started,
	})
	return res, true
}

// completeAttempt records the outcome of one execution and decides what it
// means for the test as a whole.
//
// The two rules that live here are the ones the whole design hangs off:
//
//   - REPEATS ARE AN AND. Every execution demanded by RepeatCount must pass.
//     The first Failed attempt settles the test as Failed and no further pass
//     can retract it, because the point of a repeat is to catch the fault that
//     does not reproduce every time.
//
//   - A RETRY ONLY EVER FOLLOWS AN ERROR. An Error means the machinery
//     malfunctioned and the hardware was never judged, so running it again is
//     the correct response. A Failed attempt is a measurement, and re-running a
//     measurement until it comes out clean launders a hardware fault into an
//     acceptance — marginal hardware is precisely the hardware that passes on
//     the second try.
//
//   - A SEGMENT IS NEITHER. When the test is a segmented soak
//     (TestResult.SegmentsRequired > 0), the exit code alone decides what one
//     window means and THE VERDICT IS RENDERED ONCE, over the accumulated
//     aggregate, on the last segment. That separation is the whole of issue
//     #157: a threshold evaluated per segment would gate fifteen minutes of a
//     week and fail a soak on a window, and it would also make the run's own
//     answer depend on how finely it happened to be sliced.
//
// The switch below is exhaustive over the attempt phases and only the Error arm
// consults the retry budget. That is not an accident of structure; it is the
// rule, and TestAttempt.Trigger records enough history to audit it after the
// fact — including for segments, which is why AttemptSegment exists rather than
// being reported as a repeat.
//
// This stays the ONLY place a verdict is decided, for Node, Pair and Group scope
// and for segmented and unsegmented tests alike. attemptOutcome and gateOutcome
// are called from here and from one other place: the run-scoped fault watch
// (faultWatchResult), which has a verdict but no ATTEMPT — no retry, no repeat,
// no segment — and so takes the same verdict rules without the attempt
// bookkeeping around them. A second decision point would be two answers to one
// question, and the answer that matters is which hardware gets shipped. (A
// thermal cycle's health check reads attemptOutcome to judge its own pod, then
// settles the soak through here.)
func (r *BurnInRunReconciler) completeAttempt(
	ctx context.Context,
	run *burninv1alpha1.BurnInRun,
	p *plan,
	t plannedTest,
	nodes []string,
	attempt int32,
	podName string,
	pod *corev1.Pod,
	parsed runner.Result,
) {
	res, _ := r.beginAttempt(run, t, nodes, attempt, pod)
	// Before settle, which delivers: the completion envelope must already name
	// the image that produced it. Pair and Group callers note their other
	// pods' images before calling here.
	noteRunnerImages(res, pod)
	now := metav1.NewTime(r.now())
	phase, message, ev := attemptOutcome(t, parsed)
	if phase == burninv1alpha1.RunPassed {
		r.recordProbeObservation(ctx, t, nodes, parsed.Metrics)
	}
	if phase == burninv1alpha1.RunSkipped {
		// A skip the node's own fingerprint refutes is a fault, not "not
		// applicable". Fail rather than Error: the hardware was looked at and is
		// not what the fingerprint says it is, and a retry cannot change that.
		if msg, contradicted := r.skipContradictedByFingerprint(ctx, t, nodes, message); contradicted {
			phase, message = burninv1alpha1.RunFailed, msg
		}
	}
	metrics.Operator.AttemptFinished(phase)

	// A SEGMENT THAT STOPPED SHORT WAS INTERRUPTED, whatever it exited with.
	// Counting it as completed would shorten the soak by every early exit, so
	// it takes the Error path below: no segment advanced, nothing folded into
	// the aggregate, and the retry budget decides what happens next.
	if phase == burninv1alpha1.RunPassed && res.SegmentsRequired > 0 {
		if short, why := shortSegment(&t.Spec, parsed.Metrics); short {
			phase, message, ev = burninv1alpha1.RunError, why, attemptEvidence{unmeasurable: ev.unmeasurable}
		}
	}

	a := &res.Attempts[len(res.Attempts)-1]
	exit := int32(parsed.ExitCode)
	a.Phase = phase
	a.ExitCode = &exit
	a.FinishedAt = &now
	a.Metrics = parsed.Metrics
	a.Message = message
	if podName != "" {
		a.PodName = podName
	}
	recordContinuity(res, a, now)

	// Only ever grows the history it is given, so it must run after the last
	// write through `a` above and before anything can return.
	truncateAttempts(res)

	// The in-progress result carries the latest evidence; on settle it is
	// overwritten by the metrics of the attempt that decided the verdict.
	if len(parsed.Metrics) > 0 {
		res.Metrics = parsed.Metrics
	}

	// settle takes its evidence as arguments rather than closing over the
	// attempt's, because a segmented soak's verdict is read from the AGGREGATE
	// and not from the window that happened to be last. The three fields still
	// travel together and are still written unconditionally, which is the rule
	// that matters: a settle that is not a threshold failure passes a zero
	// attemptEvidence, which CLEARS any violations left by an earlier errored
	// attempt — a retry that then passes must not keep the gates its predecessor
	// missed.
	settle := func(final burninv1alpha1.RunPhase, msg string, metrics map[string]string, ev attemptEvidence) {
		r.settleResult(ctx, run, p, res, nodes, now, final, msg, metrics, ev, parsed.PerNode)
	}

	switch phase {
	case burninv1alpha1.RunPassed:
		if res.SegmentsRequired > 0 {
			foldSegment(res, parsed)
			publishContinuity(res)
			if done, final, msg, aggEv := segmentVerdict(t, res, parsed); done {
				if isThermalCycle(&t.Spec) && res.SegmentsCompleted >= res.SegmentsRequired {
					// A thermal cycling soak (#943) still owes the last
					// window's cool-down and health check, and the gates may
					// read the loop's own metrics (thermalSwingMinC), which
					// do not exist yet: concludeThermalCycle renders this same
					// segmentVerdict once they do. AbortEarly, which fires
					// before the last window, still settles here.
					res.Message = fmt.Sprintf("segment %d/%d complete; the last cool-down and health check are next",
						res.SegmentsCompleted, res.SegmentsRequired)
					break
				}
				if final == burninv1alpha1.RunPassed {
					// The one repeat a segmented test owes is the soak itself.
					res.RepeatsCompleted = res.RepeatsRequired
				}
				settle(final, msg, res.AggregatedMetrics, aggEv)
				return
			}
			res.Message = fmt.Sprintf("segment %d/%d complete", res.SegmentsCompleted, res.SegmentsRequired)
			break
		}
		res.RepeatsCompleted++
		if res.RepeatsCompleted >= res.RepeatsRequired {
			settle(burninv1alpha1.RunPassed, message, parsed.Metrics, ev)
			return
		}
		// More repeats owed. The test stays open and the next pass starts the
		// next execution; repeats are sequential because two concurrent copies
		// on one node would contend for the very resource under test.
		res.Message = fmt.Sprintf("attempt %d/%d passed", res.RepeatsCompleted, res.RepeatsRequired)

	case burninv1alpha1.RunFailed:
		// A SEGMENT THAT EXITS 1 SETTLES THE SOAK, at whatever hour it happened.
		// A fault observed at hour six is a fault; continuing to burn is not
		// evidence-gathering, it is hoping. Nothing folds it into the aggregate
		// either — the verdict is the runner's own assertion about the hardware,
		// and the metrics that explain it are this window's.
		settle(burninv1alpha1.RunFailed, message, parsed.Metrics, ev)

	case burninv1alpha1.RunSkipped:
		// A SKIP AFTER THE SOAK HAS MEASURED IS A LOST DEVICE. The runner skips
		// when it can see no accelerator, and on segment one that means the
		// test does not apply. On segment forty, after the devices were there
		// and measured, it means they went away under load — and settling
		// Skipped would let the run pass on the segments before.
		if res.SegmentsRequired > 0 && soakMeasured(res) {
			settle(burninv1alpha1.RunFailed,
				fmt.Sprintf(devicesLostMessage, res.SegmentsCompleted+1, res.SegmentsRequired,
					strings.TrimSpace(message), res.SegmentsCompleted),
				res.AggregatedMetrics, attemptEvidence{unmeasurable: res.Unmeasurable})
			return
		}
		// The test does not apply to this hardware. Repeating it will not make
		// it start applying, retrying it will not either, and neither will
		// burning another 287 windows of it.
		settle(burninv1alpha1.RunSkipped, message, parsed.Metrics, ev)

	default:
		// A FAULT COUNTED BEFORE THE ERROR IS STILL A FAULT. An Error is
		// retryable because it says the hardware was not judged, but a runner
		// that counted miscompares or Xids before it crashed, hung or was
		// killed at its deadline did judge it, and a retry that comes out
		// clean must not erase that. A segment's counts are kept in
		// InterruptedFaults so a later one can add to them; an unsegmented
		// test's retry re-measures the whole test, so only this attempt's
		// counts are read. Either way, only a gate the counts break beyond
		// retraction fails the test (see verdict.InterruptedFaults).
		var proven []verdict.Violation
		if res.SegmentsRequired > 0 {
			foldInterrupted(res, parsed.Metrics)
			proven = interruptedBreaches(t, res)
		} else {
			proven = verdict.InterruptedFaults(parsed.Metrics, t.Spec.Thresholds)
		}
		if len(proven) > 0 {
			out := verdict.Outcome{Violations: proven}
			msg := fmt.Sprintf("attempt %d errored (%s), but the faults it had already counted break a gate "+
				"no retry could retract: %s", attempt, message, proven[0].Reason)
			if more := out.ViolationSummary(); more != "" {
				msg = strings.TrimSpace(msg + " [" + more + "]")
			}
			metrics, unmeasurable := parsed.Metrics, ev.unmeasurable
			if res.SegmentsRequired > 0 {
				metrics = foldMetrics(res.Kind, res.AggregatedMetrics, res.InterruptedFaults)
				unmeasurable = res.Unmeasurable
			}
			settle(burninv1alpha1.RunFailed, msg, metrics, attemptEvidence{
				violations:   violationsFor(out),
				unmeasurable: unmeasurable,
			})
			return
		}
		if chargeInterruption(t, res, message) {
			// The cluster took this segment, not the hardware: it is paid for
			// from the soak's interruption budget and resumes at the SAME index,
			// exactly as a retry would (see SoakSpec.MaxInterruptions).
			res.Message = fmt.Sprintf("segment %d interrupted (%s); resuming (%d of %d interruption(s) allowed)",
				res.SegmentsCompleted+1, message, res.Continuity.Interruptions, maxInterruptions(&t.Spec))
			return
		}
		if res.ErrorRetries < retryLimitFor(run, t) { // a stage member: never (stages.go)
			res.ErrorRetries++
			// An errored attempt measured nothing, so it consumes neither a
			// repeat nor a segment: RepeatsCompleted and SegmentsCompleted are
			// both deliberately untouched here, which is what makes the retry
			// re-run THE SAME segment index and contribute nothing to the
			// aggregate.
			res.Message = fmt.Sprintf("attempt %d errored (%s); retrying", attempt, message)
			return
		}
		// AN ERROR AT THE END DOES NOT DISCARD THE SOAK.
		//
		// settle overwrites the result's evidence with the deciding attempt's,
		// which is right for a Pass and for a Fail: both are assertions about the
		// hardware, and the window that made the assertion is what explains it.
		// An Error asserts nothing about hardware. It says this attempt produced
		// no measurement — which is not a reason to throw away the attempts that
		// did.
		//
		// The loss is worst exactly where segmentation is most valuable. An
		// evicted or unschedulable pod prints nothing at all, so parsed.Metrics is
		// empty, and a six-day soak that errored in its last hour reported Error
		// with no metrics whatsoever. AggregatedMetrics still held the evidence,
		// but res.Metrics is the field consumers read and the envelope carries, so
		// six days of measurement was unreachable outside the object.
		//
		// The folded Unmeasurable set goes the same way and for the same reason: a
		// runner positively established that this part has no ECC to read, and an
		// eviction two windows later is not new information about that. Violations
		// and NotEvaluated are deliberately NOT carried across — a segmented soak
		// gates only at the end, so there are none to carry, and synthesising some
		// here would report gate outcomes for a test that never reached its gate.
		if res.SegmentsRequired > 0 && len(res.AggregatedMetrics) > 0 {
			settle(burninv1alpha1.RunError, message, res.AggregatedMetrics,
				attemptEvidence{unmeasurable: res.Unmeasurable})
			return
		}
		settle(burninv1alpha1.RunError, message, parsed.Metrics, ev)
	}
	recount(run)
}

// settleResult writes a terminal phase and its evidence onto a result and
// delivers the completion. It is completeAttempt's settle, and the one other
// caller is concludeThermalCycle, which renders the verdict completeAttempt
// deferred for a thermal cycling soak through the same segmentVerdict.
func (r *BurnInRunReconciler) settleResult(
	ctx context.Context,
	run *burninv1alpha1.BurnInRun,
	p *plan,
	res *burninv1alpha1.TestResult,
	nodes []string,
	now metav1.Time,
	final burninv1alpha1.RunPhase,
	msg string,
	metrics map[string]string,
	ev attemptEvidence,
	perNode map[string]map[string]string,
) {
	res.Phase = final
	res.FinishedAt = &now
	res.Message = msg
	res.Metrics = metrics
	res.Violations = ev.violations
	res.NotEvaluated = ev.notEvaluated
	res.Applied = ev.applied
	res.Unmeasurable = ev.unmeasurable
	// Each node's own readings from the deciding attempt, for a Pair or
	// Group execution. Carried in memory to the BurnInResult records and
	// never written into status (issue #121).
	res.NodeMetrics = perNode
	recount(run)
	r.verdictEvent(run, res, nodes)
	// One completion per execution unit: the nodes are part of the event
	// identity, or a second node's completion would dedupe away against
	// the first's. A pair is one unit and gets one key naming both ends.
	r.deliverTestCompleted(ctx, run, p.Sinks, res.Name+"/"+strings.Join(nodes, "+"))
}

// foldSegment records one CLEAN segment against the soak's running aggregate.
//
// Only a segment that exited 0 reaches here, and that is the rule: an errored
// segment measured nothing and a failed one is the verdict itself, so neither
// contributes. The aggregate is persisted on the result, which is what makes
// attempt truncation and a controller restart mid-soak safe.
func foldSegment(res *burninv1alpha1.TestResult, parsed runner.Result) {
	res.SegmentsCompleted++
	prior := res.SegmentsCompleted - 1
	res.AggregatedMetrics = foldMetrics(res.Kind, res.AggregatedMetrics, parsed.Metrics)
	res.AggregatedMetrics = foldSlopes(res.AggregatedMetrics, parsed.Metrics, deviceSeries(parsed.Artifacts), prior, res.SegmentSeconds)
	res.Unmeasurable = foldUnmeasurable(res.Unmeasurable, parsed.Unmeasurable, res.AggregatedMetrics)
	// A reader mid-soak wants the accumulated numbers, not the last window's:
	// the soak is the thing being measured, and the window is an implementation
	// detail of how it survives an eviction.
	if len(res.AggregatedMetrics) > 0 {
		res.Metrics = res.AggregatedMetrics
	}
}

// segmentVerdict says whether a segmented soak is over, and with what.
//
// It is the only caller of gateOutcome on the aggregate, and it is reached only
// from completeAttempt. Two ways a soak ends here and they are not the same
// thing: the LAST segment, where every gate is applied once to everything that
// was measured; and AbortEarly, where the aggregate already violates a gate no
// later segment could retract. Everything else keeps the test open.
func segmentVerdict(
	t plannedTest,
	res *burninv1alpha1.TestResult,
	parsed runner.Result,
) (bool, burninv1alpha1.RunPhase, string, attemptEvidence) {
	declared := unmeasurableSet(res.Unmeasurable)

	if res.SegmentsCompleted >= res.SegmentsRequired {
		phase, message, ev := gateOutcome(res.AggregatedMetrics, declared, t.Spec.Thresholds, parsed.Message)
		if phase == burninv1alpha1.RunPassed {
			// The aggregate holds only clean segments. Faults counted by the
			// ones that errored still happened, and are added here for the
			// gates they can break (see interruptedBreaches) — never for a
			// floor, which they could only help to clear.
			if proven := interruptedBreaches(t, res); len(proven) > 0 {
				out := verdict.Outcome{Violations: proven}
				phase = burninv1alpha1.RunFailed
				message = "counting the faults of interrupted segments: " + proven[0].Reason
				if more := out.ViolationSummary(); more != "" {
					message = strings.TrimSpace(message + " [" + more + "]")
				}
				ev = attemptEvidence{violations: violationsFor(out)}
			}
		}
		ev.unmeasurable = append([]string(nil), res.Unmeasurable...)
		// How much was actually burned in leads the message, because it is the
		// first thing anyone reading a soak's verdict wants and the only place
		// it is stated in words.
		prefix := fmt.Sprintf("%d segment(s) of %ds completed",
			res.SegmentsCompleted, segmentSeconds(&t.Spec))
		if rest := strings.TrimSpace(message); rest != "" {
			prefix += "; " + rest
		}
		return true, phase, prefix, ev
	}

	if !abortEarly(&t.Spec) {
		return false, "", "", attemptEvidence{}
	}
	out := verdict.Evaluate(res.AggregatedMetrics, declared, t.Spec.Thresholds)
	provable := provableViolations(res.AggregatedMetrics, out, t.Spec.Thresholds)
	if len(provable) == 0 {
		return false, "", "", attemptEvidence{}
	}

	ev := attemptEvidence{
		// The PROVABLE ones only. A violation a later segment could still
		// retract did not end this soak and must not be recorded as though it
		// had — a report naming a gate that was still moving would send an
		// engineer after a part the soak never actually condemned.
		violations:   violationsFor(verdict.Outcome{Violations: provable}),
		unmeasurable: append([]string(nil), res.Unmeasurable...),
	}
	message := fmt.Sprintf(
		"soak aborted after segment %d of %d: %s. The aggregate already violates a gate no later segment could "+
			"retract, so the remaining %d segment(s) were not burned",
		res.SegmentsCompleted, res.SegmentsRequired, provable[0].Reason,
		res.SegmentsRequired-res.SegmentsCompleted)
	if more := (verdict.Outcome{Violations: provable}).ViolationSummary(); more != "" {
		message = strings.TrimSpace(message + " [" + more + "]")
	}
	return true, burninv1alpha1.RunFailed, message, ev
}

// emptyHarvestMessage is what an execution that produced no runner output at
// all is recorded as. It says what actually happened — the runner measured
// nothing — rather than naming whichever threshold happened to be evaluated
// first, which is what made this failure mode so misleading to read.
// undeclaredSkipMessage explains an Error that arrived wearing the skip code.
//
// pkg/runner sets Result.UndeclaredSkip when a runner exits 2 without printing a
// skip declaration. The phase is already right — Error, hardware unjudged,
// retryable — and this is only about the record, which is kept for years after
// the Event that accompanied it has expired.
//
// Without it the stored message is the runner's last non-key=value line, and for
// a Go panic that is a stack frame: "/src/main.go:132 +0x1d". Someone reading the
// status a month later sees an Error explained by a file path and an instruction
// offset, with nothing saying the runner exited 2, never declared a skip, or
// most likely crashed. The flag was added for exactly this and nothing read it.
const undeclaredSkipMessage = "runner exited 2 (the skip code) without declaring a skip — it never " +
	"reported that this test does not apply to this hardware. An unrecovered Go panic exits 2, as does " +
	"every Go runtime fatal error (out of memory, concurrent map writes, stack exhaustion), so the " +
	"likeliest cause is a crashed runner: the hardware is UNJUDGED, not out of scope"

// undeclaredSkipBrief is the same statement compressed for a Pair summary.
//
// The Pair path does NOT go through attemptOutcome — pairSide.summary() builds
// its own line and pairMessage composes TWO of them into one verdict about the
// link — so the explanation has to be applied there separately, and at a length
// that survives being said twice in one message. It already carries the role,
// node, verdict and exit code, so this states only what those cannot.
const undeclaredSkipBrief = "exited 2 without declaring a skip — likely a crashed runner, hardware unjudged"

// explainUndeclaredSkip leads with the explanation and DEMOTES the runner's own
// last line to context rather than dropping it.
//
// For a panic that line is the tail of the trace, which is the only clue to what
// actually died and is worth keeping — it is simply not an explanation on its
// own. The bracketed form matches how this function already reports contract-
// rejected metric names, so a reader meets one shape rather than two.
func explainUndeclaredSkip(runnerSaid string) string {
	if s := strings.TrimSpace(runnerSaid); s != "" {
		return undeclaredSkipMessage + " [runner said: " + s + "]"
	}
	return undeclaredSkipMessage
}

const emptyHarvestMessage = "runner exited 0 but reported no metrics at all — it measured nothing, so the test's %d threshold(s) could not be evaluated; no verdict (a runner killed or evicted before it printed looks like this)"

// attemptOutcome converts one runner execution into a phase.
//
// Thresholds are evaluated HERE, once, against a completed execution — never
// against a checkpoint. A mid-run sample that dips below a bar is not a
// failure, because the run is not over.
//
// EXCEPT FOR A SEGMENTED SOAK, where they are not evaluated here at all. One
// segment is one window of a test, not a test, and gating a window would fail a
// week-long soak on fifteen minutes — while also making the answer depend on how
// finely the soak happened to be sliced, which is a scheduling decision and not
// a property of the hardware. completeAttempt applies them once, to the
// aggregate, through gateOutcome. Note that the EMPTY-HARVEST rule below still
// reads the test's real thresholds and still fires: a segment that exits 0
// having printed nothing measured nothing, and counting it as a completed
// segment would quietly shorten the soak by every interruption it suffered.
//
// This is the single choke point where a runner.Result becomes a phase, for
// Node and Pair scope alike, which is why the empty-harvest rule below lives
// here rather than beside the log-fetch rule in each caller. It is also why the
// returned violations are identical in shape for both scopes: a link measured
// from one end is not measured, and a link reported from one end is not
// reported either.
//
// The violations are non-empty only when thresholds decided the phase. A
// runner's own exit-1 is its assertion about the hardware, not a threshold
// verdict, so it carries none — there is no gate to point at.
func attemptOutcome(t plannedTest, parsed runner.Result) (burninv1alpha1.RunPhase, string, attemptEvidence) {
	var phase burninv1alpha1.RunPhase
	var ev attemptEvidence
	message := parsed.Message

	// The runner's own declarations survive whatever the thresholds decide.
	// "This part cannot produce this measurement" is a claim about the HARDWARE
	// and it is true of a passing run as much as a failing one, so it is recorded
	// on every phase rather than only where a gate happened to notice it.
	for name := range parsed.Unmeasurable {
		ev.unmeasurable = append(ev.unmeasurable, name)
	}
	sort.Strings(ev.unmeasurable)

	switch parsed.Verdict {
	case runner.VerdictPass:
		switch {
		case len(t.Spec.Thresholds) > 0 && parsed.ReportedNothing():
			// Exit 0 and not one key=value line, with an acceptance bar to
			// clear. The runner did not measure this hardware — a SIGTERM, an
			// eviction or a controller replacement mid-run all land exactly
			// here — so there is nothing for the thresholds to judge. Handing
			// an empty map to fail-closed evaluation manufactures a hardware
			// verdict out of an absence, and condemns a healthy node for the
			// machinery's fault. Error means "we do not know", and we do not.
			//
			// THIS DOES NOT RELAX FAIL-CLOSED, and it must never be widened
			// until it does. A runner that reported SOME metrics and omitted a
			// gated one still Fails below: it looked at the hardware, and a
			// measurement it owed and did not produce is exactly the silence
			// that must never satisfy acceptance. Only the TOTAL absence of
			// output qualifies, because that is not evidence of anything.
			//
			// Error is also the retryable phase, so retryOnErrorLimit now
			// re-runs such an execution instead of settling a hardware verdict
			// on the first interrupted attempt. That is the desired behaviour:
			// an interrupted test is precisely the thing worth running again,
			// and a genuine hardware fault will still be there next time.
			phase = burninv1alpha1.RunError
			message = fmt.Sprintf(emptyHarvestMessage, len(t.Spec.Thresholds))
			if parsed.Message != "" {
				// The last non-metric line, when there was one. A runner that
				// died saying "CUDA driver version is insufficient" has told us
				// the actual cause, and it must not be dropped on the floor.
				message = strings.TrimSpace(message + " [runner said: " + parsed.Message + "]")
			}

		case parsed.Silent() && runner.OutputRequired(t.Spec.Kind, t.Spec.RequireOutput):
			// The same absence with NO acceptance bar — a baseline or
			// evidence-only test. With no threshold there was nothing for
			// fail-closed evaluation to catch, so a runner killed before its
			// first line used to settle Passed. A pass marker is enough here
			// (there is no gate needing a number), but silence is not: it is the
			// same "we do not know" as above, and the same retryable Error.
			phase = burninv1alpha1.RunError
			message = runner.SilentPassMessage
			if parsed.Message != "" {
				message = strings.TrimSpace(message + " [runner said: " + parsed.Message + "]")
			}

		default:
			// Exit 0 says the runner is content; the thresholds are the
			// profile's own acceptance bar. A segmented soak passes none here —
			// gateOutcome is called once, later, on the aggregate.
			gates := t.Spec.Thresholds
			if segmentSeconds(&t.Spec) > 0 {
				gates = nil
			}
			var gateEv attemptEvidence
			phase, message, gateEv = gateOutcome(parsed.Metrics, parsed.Unmeasurable, gates, parsed.Message)
			ev.violations = gateEv.violations
			ev.notEvaluated = gateEv.notEvaluated
			ev.applied = gateEv.applied
		}

	case runner.VerdictFail:
		// Exit 1 is the runner's OWN assertion that this hardware failed, and
		// it is honoured whether or not any metric came with it. The empty
		// harvest above is a guard against a Fail this operator invented; it is
		// not licence to overturn one the runner reported. A runner that
		// detects a fault and dies before printing has still detected a fault,
		// and erasing that into a retryable Error would lose it.
		phase = burninv1alpha1.RunFailed
	case runner.VerdictSkip:
		// Exit 2 is likewise the runner's own declaration, made after looking
		// at the device: this test does not apply here. Zero metrics is the
		// NORMAL shape of a skip — there was nothing to measure — and no
		// threshold is evaluated on this path, so there is no invented Fail to
		// prevent. Applying the empty-harvest rule here would turn every clean
		// skip into a retried Error, which is the "skip must stay distinct"
		// invariant broken in a new direction.
		phase = burninv1alpha1.RunSkipped
	default:
		phase = burninv1alpha1.RunError
		if parsed.UndeclaredSkip {
			message = explainUndeclaredSkip(message)
		}
	}

	if len(parsed.InvalidNames) > 0 {
		// The COUNT is exact and the LIST is bounded. A Group execution
		// concatenates every rank's names, and pkg/runner adds one per offending
		// line — so an unbounded join grows as ranks x samples and lands in a
		// status written once per attempt per retry. Naming a handful is enough
		// to go and fix the runner; naming two thousand loses the verdict.
		shown := parsed.InvalidNames
		suffix := ""
		if len(shown) > maxNamedInvalidMetrics {
			shown = shown[:maxNamedInvalidMetrics]
			suffix = fmt.Sprintf(", and %d more", len(parsed.InvalidNames)-maxNamedInvalidMetrics)
		}
		message = strings.TrimSpace(message + fmt.Sprintf(
			" [runner emitted %d metric name(s) the contract rejects: %s%s]",
			len(parsed.InvalidNames), strings.Join(shown, ", "), suffix))
	}
	return phase, message, ev
}

// gateOutcome applies a set of thresholds to a set of metrics and returns the
// phase they decide, the message that explains it, and the structured evidence.
//
// It is the ONE place a threshold becomes a phase, and it has exactly two
// callers, both of which arrive through completeAttempt: attemptOutcome, with
// one execution's own metrics, and segmentVerdict, with a soak's accumulated
// aggregate. Keeping them on the same function is what guarantees that a
// segmented soak and an unsegmented one report a shortfall in the same words,
// with the same violations, the same not-evaluated notes and the same
// truncation — a consumer must not be able to tell how a test was scheduled
// from how its verdict reads.
//
// Evaluation is fail-closed: a threshold naming a metric the runner never
// emitted is a failure, not a pass. runnerSaid is the runner's own last line,
// kept as context rather than replaced.
func gateOutcome(
	metrics map[string]string,
	unmeasurable map[string]bool,
	thresholds []burninv1alpha1.Threshold,
	runnerSaid string,
) (burninv1alpha1.RunPhase, string, attemptEvidence) {
	var ev attemptEvidence
	phase := burninv1alpha1.RunPassed
	message := runnerSaid

	out := verdict.Evaluate(metrics, unmeasurable, thresholds)
	if !out.Passed {
		phase = burninv1alpha1.RunFailed
		// THE RUNNER'S OWN MESSAGE IS KEPT, not replaced. Overwriting it was
		// invisible at Node scope, where runnerSaid is one runner's last line —
		// but a Pair or Group result's message is CONSTRUCTED by this operator
		// and carries things nothing else says: the clause stating that the
		// verdict is about the LINK or the COLLECTIVE rather than about any one
		// node, each end's or each rank's own report, and the note that ranks
		// disagreed about a metric. An 8-rank group failing a bandwidth gate lost
		// all of it and stored a bare threshold line beside eight node names,
		// which is exactly the misattribution the lead clause exists to prevent.
		message = out.Message
		if prior := strings.TrimSpace(runnerSaid); prior != "" {
			message = strings.TrimSpace(message + " [" + prior + "]")
		}
		ev.violations = violationsFor(out)
		// Message names the first gate only, and that field is frozen. Without
		// this tail a node that missed three gates reads as a node that missed
		// one, and an engineer replaces one part per burn-in cycle. The summary
		// names the CAUSE of each, because a broken threshold and a thermal
		// ceiling arrive here as the same Failed test and only one is a reason to
		// walk to a rack.
		if more := out.ViolationSummary(); more != "" {
			message = strings.TrimSpace(message + " [" + more + "]")
		}
	}
	// A RequiredIfMeasurable gate the hardware cannot measure was not applied,
	// and the report has to say so. Appending it to the message puts it on the
	// TestResult and therefore in the delivered envelope: a Passed test whose ECC
	// gate never ran must never be indistinguishable from one whose ECC gate ran
	// and was satisfied.
	for _, n := range out.NotEvaluated {
		ev.notEvaluated = append(ev.notEvaluated, burninv1alpha1.NotEvaluated{
			Metric: n.Metric, Reason: n.Reason,
		})
	}
	if why := out.NotEvaluatedMessage(); why != "" {
		message = strings.TrimSpace(message + " [" + why + "]")
	}
	// Unconditional, like NotEvaluated above and unlike Violations: a Failed
	// test still cleared some OTHER gates, and those are as real a fact about
	// this attempt as the gate that failed it (#262).
	ev.applied = appliedFor(out)
	return phase, message, ev
}

// attemptEvidence is the structured half of an outcome — everything a consumer
// would otherwise have to parse out of Message, which names only the first
// violation and is frozen there.
type attemptEvidence struct {
	violations   []burninv1alpha1.Violation
	notEvaluated []burninv1alpha1.NotEvaluated
	applied      []burninv1alpha1.AppliedGate
	unmeasurable []string
}

// violationsFor maps an evaluated outcome onto the API's own violation shape.
//
// The two types are mirrored rather than shared because pkg/verdict imports the
// API package, so importing it back would be a cycle. This function is the ONE
// place that crossing happens; keep it that way, or the API and the evaluator
// will drift and a violation will exist that an operator cannot see.
func violationsFor(out verdict.Outcome) []burninv1alpha1.Violation {
	if len(out.Violations) == 0 {
		return nil
	}
	violations := make([]burninv1alpha1.Violation, 0, len(out.Violations))
	for _, v := range out.Violations {
		violations = append(violations, burninv1alpha1.Violation{
			Index:      int32(v.Index),
			Metric:     v.Metric,
			Cause:      string(v.Cause),
			Kind:       string(v.Kind),
			Reason:     v.Reason,
			Provenance: string(v.Provenance),
		})
	}
	return violations
}

// appliedFor maps an evaluated outcome's satisfied thresholds onto the API's
// own shape (#262), the same crossing violationsFor makes for Violations and
// for the same reason: pkg/verdict cannot import this package back.
func appliedFor(out verdict.Outcome) []burninv1alpha1.AppliedGate {
	if len(out.Applied) == 0 {
		return nil
	}
	applied := make([]burninv1alpha1.AppliedGate, 0, len(out.Applied))
	for _, a := range out.Applied {
		applied = append(applied, burninv1alpha1.AppliedGate{
			Index:      int32(a.Index),
			Metric:     a.Metric,
			Comparison: string(a.Comparison),
			Value:      a.Value,
			Provenance: string(a.Provenance),
		})
	}
	return applied
}

// triggerFor says why the next execution of an already-open result is
// happening. It is derived from the previous attempt's phase rather than
// tracked separately, so the recorded history cannot disagree with what
// actually caused the attempt.
func triggerFor(res *burninv1alpha1.TestResult) burninv1alpha1.AttemptTrigger {
	if len(res.Attempts) == 0 {
		return burninv1alpha1.AttemptInitial
	}
	if res.Attempts[len(res.Attempts)-1].Phase == burninv1alpha1.RunError {
		return burninv1alpha1.AttemptErrorRetry
	}
	// A soak's next window, not a repeat. The distinction is the point of the
	// field: the previous execution succeeded AND folded into the aggregate this
	// test's one verdict will be read from, where a repeat is the whole test run
	// again for a verdict of its own. Derived from SegmentsRequired, which is
	// pinned onto the result, so the history cannot disagree with the plan.
	if res.SegmentsRequired > 0 {
		return burninv1alpha1.AttemptSegment
	}
	return burninv1alpha1.AttemptRepeat
}

// nextAttempt is the attempt number the (test, node) execution is currently on,
// and whether that attempt has already been opened.
func nextAttempt(res *burninv1alpha1.TestResult) (int32, bool) {
	if res == nil || len(res.Attempts) == 0 {
		return 1, false
	}
	last := res.Attempts[len(res.Attempts)-1]
	if !last.Phase.IsTerminal() {
		return last.Attempt, true
	}
	return last.Attempt + 1, false
}

func podNameOf(pod *corev1.Pod) string {
	if pod == nil {
		return ""
	}
	return pod.Name
}

// ─── Checkpoints ──────────────────────────────────────────────────────────────

// checkpoint refreshes an in-flight execution's evidence from the runner's
// stdout so far, and reports whether it wrote anything.
//
// A CHECKPOINT IS EVIDENCE, NEVER A VERDICT. It does not look at an exit code,
// it does not evaluate a threshold, and it cannot move a phase. Its whole job
// is that a multi-hour soak which is cancelled, evicted or lost to a node
// reboot at minute 200 still says what the temperatures and clocks were doing,
// instead of reporting nothing at all because the metrics only reach the status
// when the pod terminates.
//
// It is safe to read a running pod's log precisely because the parser is
// last-occurrence-wins: a runner reporting progressively emits the same keys
// repeatedly, so a truncated log is a valid earlier snapshot rather than a
// corrupt record. The values overwrite in place and never accumulate, so a long
// soak cannot grow its status object without bound.
//
// A log read that fails is not a failure of anything: the next checkpoint, or
// the terminal harvest, carries the same cumulative state.
//
// IT MUST NEVER FOLD INTO TestResult.AggregatedMetrics, and the temptation is
// real because it already writes TestResult.Metrics. A checkpoint is a partial
// window: folding its elapsedS into a Sum would count the same seconds again
// when the segment finishes, and a soak would certify a duration it never ran.
// Only a segment that EXITED CLEANLY contributes, which is completeAttempt's
// business and not this function's.
func (r *BurnInRunReconciler) checkpoint(
	ctx context.Context,
	run *burninv1alpha1.BurnInRun,
	t plannedTest,
	node string,
	pod *corev1.Pod,
) bool {
	interval := checkpointInterval(&t.Spec)
	if interval <= 0 {
		return false
	}
	res := resultFor(run, t.Name, node)
	if res == nil || res.Phase.IsTerminal() {
		return false
	}

	// Due only once a full interval has passed since the last sample — or,
	// for the first one, since the execution actually started.
	since := res.LastCheckpointAt
	if since == nil {
		since = res.StartedAt
	}
	if since != nil && r.now().Sub(since.Time) < interval {
		return false
	}

	stdout, err := r.fetchLogs(ctx, pod)
	if err != nil && !errors.Is(err, ErrLogTruncated) {
		return false
	}
	// The exit code is deliberately not consulted: the pod has not exited, and
	// only the parsed metrics are wanted. Passing 0 here selects no behaviour
	// — attemptOutcome, which is what turns a verdict into a phase, is not on
	// this path at all.
	parsed := runner.Parse(string(t.Spec.Kind), stdout, 0)
	if len(parsed.Metrics) == 0 {
		// Nothing to publish yet. Not stamping LastCheckpointAt means the next
		// pass tries again rather than waiting out another whole interval for
		// a runner that is simply slow to emit its first line.
		return false
	}

	now := metav1.NewTime(r.now())

	// A CHECKPOINT MUST NOT PUBLISH OVER THE FOLD.
	//
	// foldSegment maintains res.Metrics = res.AggregatedMetrics after every clean
	// segment, because a reader mid-soak wants the accumulated numbers rather
	// than the last window's. Overwriting that with ONE partial window erased the
	// soak so far from the only metric field anything outside this package reads:
	// the delivery envelope carries res.Metrics and not AggregatedMetrics, and so
	// do all four renderers and the Prometheus exposition.
	//
	// The damage was silent and in the certifying direction. A soak that had
	// peaked at 89 C over 1800 seconds, checkpointed 300 seconds into a cooler
	// window, published 70 C and 300 s — under a `segments` block still saying
	// two windows had completed, which docs/sinks.md tells consumers to read as a
	// fold. The progress record that is the whole reason to checkpoint a
	// multi-day soak sawtoothed instead of advancing.
	//
	// So the published view is the fold COMBINED WITH the window in flight, which
	// is the honest answer to "how is this soak going": foldMetrics applies each
	// metric's own rule, so elapsedS sums and gpuTempC takes the peak.
	// AggregatedMetrics itself is deliberately NOT touched — a checkpoint is not
	// a completed segment, and folding it in would count the same seconds again
	// when the segment finishes, which TestSoak_ACheckpointNeverFoldsIntoTheAggregate
	// pins.
	published := parsed.Metrics
	if res.SegmentsRequired > 0 && len(res.AggregatedMetrics) > 0 {
		published = foldMetrics(res.Kind, res.AggregatedMetrics, parsed.Metrics)
	}
	res.Metrics = published
	res.LastCheckpointAt = &now
	if n := len(res.Attempts); n > 0 && !res.Attempts[n-1].Phase.IsTerminal() {
		// The ATTEMPT record keeps this window's own reading. An attempt is one
		// pod, and the fold is not a property of it.
		res.Attempts[n-1].Metrics = parsed.Metrics
		res.Attempts[n-1].LastCheckpointAt = &now
	}
	return true
}

// checkpointSequence numbers a run's checkpoints.
//
// It is the index of the interval window the checkpoint falls in, counted from
// the run's start, and it is DERIVED rather than counted so that nothing has to
// persist a counter. That matters because the sequence feeds the envelope's
// DeliveryID: a key that moved on every attempt would mint a new identity per
// retry and defeat the receiver's dedupe, turning a flaky endpoint into a flood
// of near-identical records.
func (r *BurnInRunReconciler) checkpointSequence(run *burninv1alpha1.BurnInRun, p *plan) int {
	interval := p.checkpointInterval()
	if interval <= 0 || run.Status.StartedAt == nil {
		return 0
	}
	elapsed := r.now().Sub(run.Status.StartedAt.Time)
	if elapsed <= 0 {
		return 0
	}
	return int(elapsed / interval)
}

// ─── Suspension, cancellation, deadline ───────────────────────────────────────

// cancel stops the run for good and drives it to Cancelled.
//
// Cancelled is terminal and is NOT a verdict. Tests that finished before the
// cancel keep their real results; tests that had not run are settled as
// Cancelled rather than Failed, because nobody measured them and a consumer
// must be able to tell "I stopped this" from "this hardware is bad".
//
// The Graceful policy drains: no new executions start, and the ones already in
// flight are allowed to finish and record. An in-flight burn-in is expensive
// evidence — a soak four hours in has already cost the fleet those four hours,
// and discarding it means paying them again. Immediate deletes the pods now,
// which is what a facility power or cooling event calls for, since there the
// load itself is the reason for stopping.
func (r *BurnInRunReconciler) cancel(ctx context.Context, run *burninv1alpha1.BurnInRun, p *plan) (ctrl.Result, error) {
	// Cancellation is one-way. Record that it was observed before doing
	// anything irreversible, so clearing spec.cancel mid-drain cannot resume a
	// run that has already begun releasing what it was holding.
	if run.Annotations[cancellingAnnotation()] == "" {
		reason := run.Spec.CancelReason
		if reason == "" {
			reason = "cancelled with no reason given"
		}
		if run.Annotations == nil {
			run.Annotations = map[string]string{}
		}
		run.Annotations[cancellingAnnotation()] = reason
		if err := r.updateKeepingStatus(ctx, run); err != nil {
			return ctrl.Result{}, err
		}
	}

	message := "run cancelled: " + run.Annotations[cancellingAnnotation()]

	// Harvest under BOTH policies before doing anything else. An execution
	// whose pod has already terminated is not "in flight" under any reading of
	// the word — its exit code and its metrics are sitting there — and throwing
	// that away because the cancel arrived a moment later would discard evidence
	// the fleet has already paid for. Immediate is about not waiting; it is not
	// about refusing to read.
	pass, err := r.execute(ctx, run, p, false)
	if err != nil {
		return ctrl.Result{}, err
	}
	if run.Spec.CancelPolicy != burninv1alpha1.CancelImmediate {
		if pass.running {
			// Still draining. Persist what was harvested and come back; the
			// run stays Running until the last in-flight execution reports.
			return r.persistPass(ctx, run, p, pass)
		}
		if pass.harvested || pass.dirty {
			if err := r.Status().Update(ctx, run); err != nil {
				return ctrl.Result{}, err
			}
			if err := r.afterDurableWrite(ctx, pass); err != nil {
				return ctrl.Result{}, err
			}
			if pass.checkpointed {
				r.deliverCheckpoint(ctx, run, p.Sinks, r.checkpointSequence(run, p))
			}
			return ctrl.Result{Requeue: true}, nil
		}
	}

	r.settleRemaining(run, p, burninv1alpha1.RunCancelled, message)
	// A cancelled run is stopped now, so the watch is read as it stands.
	if _, err := r.harvestFaultWatch(ctx, run, p, false); err != nil {
		return ctrl.Result{}, err
	}
	return r.terminate(ctx, run, p.Sinks, burninv1alpha1.RunCancelled)
}

// deadlineExceeded reports whether the run has outlived spec.deadlineSeconds,
// measured from status.startedAt across every test, node, repeat and retry.
func (r *BurnInRunReconciler) deadlineExceeded(run *burninv1alpha1.BurnInRun) bool {
	d := runDeadline(run)
	if d <= 0 || run.Status.StartedAt == nil {
		return false
	}
	return r.now().Sub(run.Status.StartedAt.Time) > d
}

// expire ends a run that ran out of time.
//
// The terminal phase is Error, and the two things it is not are the point.
// It is not Failed, because a run that ran out of time did not judge the
// hardware it never reached, and reporting that as a hardware verdict condemns
// parts nobody tested. It is not Cancelled, because nobody asked — Cancelled is
// reserved for an explicit request, so a consumer can tell an operator's
// decision from a bound being hit.
func (r *BurnInRunReconciler) expire(ctx context.Context, run *burninv1alpha1.BurnInRun, p *plan) (ctrl.Result, error) {
	// runDeadline, not spec.deadlineSeconds: a policy ceiling can be the
	// deadline of a run whose spec sets none.
	message := fmt.Sprintf("run deadline of %ds expired before this execution completed — the hardware was not judged",
		int64(runDeadline(run)/time.Second))
	r.markStuck(ctx, run, message)
	r.settleRemaining(run, p, burninv1alpha1.RunError, message)
	if _, err := r.harvestFaultWatch(ctx, run, p, false); err != nil {
		return ctrl.Result{}, err
	}
	return r.terminate(ctx, run, p.Sinks, burninv1alpha1.RunError)
}

// settleRemaining gives every execution that never reached a verdict an
// explicit one, so the status says which hardware was left unjudged instead of
// leaving a reader to infer it from an absence.
//
// It never touches a settled result: a deadline or a cancel stops a run, it
// does not retract evidence already gathered.
//
// These results are not delivered individually. They are not completions, and
// the terminal envelope that follows carries all of them at once.
func (r *BurnInRunReconciler) settleRemaining(
	run *burninv1alpha1.BurnInRun,
	p *plan,
	phase burninv1alpha1.RunPhase,
	message string,
) {
	now := metav1.NewTime(r.now())
	for i := range p.Tests {
		t := p.Tests[i]
		// An unexecutable scope is settled once for the whole test, with no
		// node attached; do not then add a per-node result beside it.
		if existing := resultFor(run, t.Name, ""); existing != nil && len(existing.Nodes) == 0 {
			continue
		}
		for _, nodes := range executionUnits(p, t) {
			res := ensureResult(run, t, nodes)
			if res.Phase.IsTerminal() {
				continue
			}
			res.Phase = phase
			res.FinishedAt = &now
			res.Message = message
			if n := len(res.Attempts); n > 0 && !res.Attempts[n-1].Phase.IsTerminal() {
				res.Attempts[n-1].Phase = phase
				res.Attempts[n-1].FinishedAt = &now
				res.Attempts[n-1].Message = message
			}
		}
	}
	recount(run)
}

// ─── Finalize and terminal handling ───────────────────────────────────────────

// finalize derives the run's terminal phase from its results.
//
// Precedence: Failed beats Error beats Passed. A required test that FAILED is
// a hardware verdict and wins outright; a required test that ERRORED leaves
// the hardware unjudged, which must not be called Passed. Skips count toward
// neither — a test the hardware cannot take is not evidence either way.
//
// AND A SKIP IS NOT A PASS EITHER. With no failure and no error left, Passed
// still needs evidence: spec.minimumEvidence required tests settled Passed on
// every target node (verdict.NodesWithoutEvidence). A node whose every required
// test skipped was measured by nothing, and the run settles Error — "we do not
// know" — with the EvidenceSufficient condition naming it, rather than certify
// hardware no acceptance test ran on.
func (r *BurnInRunReconciler) finalize(ctx context.Context, run *burninv1alpha1.BurnInRun, p *plan) (ctrl.Result, error) {
	// The fault watch is read BEFORE the phase is derived, because a required
	// watch that saw a fault fails the run like any required test. It may ask
	// to wait for a report that reaches past the last test; the wait is
	// bounded by faultWatchSettle. Status is written while waiting so whatever
	// the pass changed (a released cordon) is not held only in memory.
	if wait, err := r.harvestFaultWatch(ctx, run, p, true); err != nil {
		return ctrl.Result{}, err
	} else if wait > 0 {
		if err := r.Status().Update(ctx, run); err != nil {
			return ctrl.Result{}, err
		}
		return ctrl.Result{RequeueAfter: wait}, nil
	}
	// Before any rule reads a phase: an execution whose detail cannot be shown
	// is unknown, and unknown is never a pass. See verifyRecords.
	if err := r.verifyRecords(ctx, run); err != nil {
		return ctrl.Result{}, err
	}
	applyFleetGates(ctx, run, p) // #699: fleet-relative gates need every node's result, so they run here
	// #686: a Group pulse run's alignment needs the run's out-of-band shelf
	// readings, which are only all in now.
	if err := r.applyRackPulseAlignment(ctx, run, p); err != nil {
		return ctrl.Result{}, err
	}
	// Settle the rack verdicts: a tray still owed a result now never ran.
	recountRacks(run, true)
	phase := burninv1alpha1.RunPassed
	if hasRequiredError(run, p) {
		phase = burninv1alpha1.RunError
	}
	if hasRequiredFailure(run, p) {
		phase = burninv1alpha1.RunFailed
	}
	if phase == burninv1alpha1.RunPassed {
		if short := nodesWithoutEvidence(run, p); len(short) > 0 {
			phase = burninv1alpha1.RunError
			floor := p.MinimumEvidence
			if floor < 1 {
				floor = verdict.DefaultMinimumEvidence
			}
			meta.SetStatusCondition(&run.Status.Conditions, metav1.Condition{
				Type:               burninv1alpha1.ConditionEvidenceSufficient,
				Status:             metav1.ConditionFalse,
				Reason:             burninv1alpha1.ReasonNoEvidence,
				ObservedGeneration: run.Generation,
				LastTransitionTime: metav1.NewTime(r.now()),
				Message: clampConditionMessage(fmt.Sprintf(
					"no required test failed or errored, but fewer than %d required test(s) settled Passed on %d of %d target node(s): %s. "+
						"A skip is the runner saying the test does not apply; it is not a measurement, so these nodes are UNJUDGED, not passed.",
					floor, len(short), len(p.Targets), strings.Join(short, ", "))),
			})
			log.FromContext(ctx).Info("run has no evidence on some targets", "run", run.Name, "nodes", short)
		}
	}
	return r.terminate(ctx, run, p.Sinks, phase)
}

// nodesWithoutEvidence adapts the run's results to verdict.NodesWithoutEvidence,
// the rule pkg/localrun applies too.
func nodesWithoutEvidence(run *burninv1alpha1.BurnInRun, p *plan) []string {
	req := p.requiredByName()
	ev := make([]verdict.Evidence, 0, len(run.Status.Results))
	for _, res := range run.Status.Results {
		ev = append(ev, verdict.Evidence{
			// A synthetic result has no test behind it and is never required
			// evidence; its Error has already decided the phase anyway.
			Required: !res.IsSynthetic() && req[res.Name],
			Passed:   res.Phase == burninv1alpha1.RunPassed,
			Nodes:    res.Nodes,
		})
	}
	return verdict.NodesWithoutEvidence(p.Targets, ev, p.MinimumEvidence)
}

// finalizeError terminates a run the operator cannot execute at all.
func (r *BurnInRunReconciler) finalizeError(ctx context.Context, run *burninv1alpha1.BurnInRun, sinks []string, cause error) (ctrl.Result, error) {
	log.FromContext(ctx).Error(cause, "run cannot be executed")
	// A synthetic result: no Kind (which is the marker — see
	// TestResult.IsSynthetic), no Scope, no Nodes. It is a result and not a
	// condition because it is the only carrier of the reason that reaches a
	// sink.
	now := metav1.NewTime(r.now())
	run.Status.Results = append(run.Status.Results, burninv1alpha1.TestResult{
		Name:       burninv1alpha1.SyntheticResultResolve,
		Phase:      burninv1alpha1.RunError,
		FinishedAt: &now,
		Message:    cause.Error(),
	})
	return r.terminate(ctx, run, sinks, burninv1alpha1.RunError)
}

// terminate writes the terminal phase, stops the hardware being burned,
// releases every node the run was holding, and delivers the terminal envelope
// with its own retry loop.
//
// THE ORDER, and why each step is where it is:
//
//  1. Intent, as METADATA: terminatingAnnotation() (the decided phase) and
//     pendingDeliveryAnnotation(), in one small write. Nothing has been destroyed
//     yet, so a failure here costs one pass and nothing else.
//  2. Kill the live pods, then — only if that succeeded — release the cordons.
//     Kill before release is issue #246: releasing first put a node under full
//     load back into the scheduler with nothing saying it was loaded.
//  3. The terminal STATUS write.
//  4. Delivery, then the finalizer.
//
// Steps 2 and 3 used to be the other way round, and that was issue #631: a
// status write that kept failing returned before the pods or the cordons were
// touched, so the run held its nodes — including on the deadline path — until
// somebody deleted it. Status went first because of issue #84: killing before
// the verdict was durable let a lost write send the run back to Running, where
// its next pass harvested the pod it had just killed and recorded `Error: exit
// 137` against a healthy node. Step 1 is what lets the order change without
// reopening #84: once the annotation is durable, step never executes the run
// again (see resumeTermination) — it goes straight back to the terminal
// decision, which reads only durable results, and lands here.
//
// Each of steps 2 and 3 is attempted whatever the other did, and the
// first error is returned so the pass is retried. A kill or release that fails
// leaves the finalizer on, and reconcileTerminal repeats both on every pass, so
// cleanup stays level-based rather than depending on one call. A status write
// that fails raises burnin_run_stuck and a StatusWriteFailing Warning Event for
// the run, which a condition could not do: a condition IS status.
func (r *BurnInRunReconciler) terminate(ctx context.Context, run *burninv1alpha1.BurnInRun, sinks []string, phase burninv1alpha1.RunPhase) (ctrl.Result, error) {
	run.Status.Phase = phase
	finished := metav1.NewTime(r.now())
	run.Status.FinishedAt = &finished

	// An execution still open at termination judged nothing. Saying so is the
	// difference between a status that reads as unfinished forever and one
	// that says which hardware was left unmeasured.
	for i := range run.Status.Results {
		res := &run.Status.Results[i]
		if res.Phase.IsTerminal() {
			continue
		}
		res.Phase = burninv1alpha1.RunError
		res.FinishedAt = &finished
		res.Message = "the run reached a terminal phase before this execution completed — no verdict"
	}
	recount(run)

	// A run that never got its finalizer never pinned a plan, so it never
	// cordoned a node or created a pod: there is nothing for step 2 to do and
	// no pass that could harvest anything, so it needs no intent mark either.
	holds := controllerutil.ContainsFinalizer(run, burninv1alpha1.FinalizerCordonCleanup)

	// 1. INTENT. pendingDeliveryAnnotation() rides along: the envelope is owed
	// from this point, and until #461 a terminate that exited early could leave
	// the verdict terminal with the annotation never set, so
	// reconcileTerminal's retry loop never knew a delivery was owed. It is
	// cleared once delivery succeeds, further down.
	if run.Annotations == nil {
		run.Annotations = map[string]string{}
	}
	run.Annotations[pendingDeliveryAnnotation()] = string(phase)
	// The verdict supersedes any checkpoint still owed, and every Running or
	// TestCompleted envelope still owed: the terminal envelope carries them.
	// The list is cleared in memory here and written with the verdict below.
	r.dropCheckpoints(run, sinks)
	dropPendingDeliveries(run)
	if holds {
		run.Annotations[terminatingAnnotation()] = string(phase)
	}
	if err := r.updateKeepingStatus(ctx, run); err != nil {
		return ctrl.Result{}, err
	}

	// 2. THE LOAD OFF, THEN THE NODES BACK. Fail-fast, a resolution error, an
	// immediate cancel and the deadline can all leave pods in flight, and a
	// terminal run must not keep loading a node. Terminated pods are kept until
	// the run's own TTL for post-mortem logs.
	//
	// The release waits for the kill to have SUCCEEDED (#246). CancelImmediate
	// is documented as the tool for a facility power or cooling event, where
	// the load itself is the reason for stopping, and it must not hand a node
	// back before stopping the load. A held cordon is the safe direction and
	// converges on a later pass.
	var sideErr error
	released := false
	if holds {
		sideErr = r.deleteLivePods(ctx, run)
		if sideErr == nil {
			// releaseCordons clears status.cordonedNodes in memory, and the
			// status write below carries that to the apiserver.
			released, sideErr = r.releaseCordons(ctx, run)
		}
		if sideErr != nil {
			log.FromContext(ctx).Error(sideErr, "could not release what a terminating run holds; retrying", "run", run.Name)
		}
	}

	// 3. THE VERDICT.
	if err := r.Status().Update(ctx, run); err != nil {
		r.setStuck(run, true)
		// An Event, not a condition: a condition IS status, which is the one
		// thing that cannot be written right now.
		if r.Recorder != nil {
			r.Recorder.Eventf(run, corev1.EventTypeWarning, "StatusWriteFailing",
				"terminal phase %s cannot be written to status (%v); pods killed: %t, cordons released: %t — "+
					"retrying; the %s annotation names the decided phase",
				phase, err, holds && sideErr == nil, released, terminatingAnnotation())
		}
		log.FromContext(ctx).Error(err, "terminal status cannot be written; pods and cordons were released regardless",
			"run", run.Name, "phase", phase, "released", released)
		return ctrl.Result{}, errors.Join(err, sideErr)
	}
	r.setStuck(run, false)
	if sideErr != nil {
		// Durably terminal with something still held: the finalizer stays on,
		// and reconcileTerminal sweeps until both converge.
		return ctrl.Result{}, sideErr
	}

	// 4. Delivery LAST, because it is network I/O to somebody else's endpoint
	// and nothing about the fleet's safety may wait on it.
	// pendingDeliveryAnnotation was persisted in step 1; this only clears it
	// on success, and reconcileTerminal's retry loop handles the rest.
	// deliverTerminal (not deliverPhase) so the sink also evicts the run's
	// single checkpoint key once the verdict is written.
	delivered := r.deliverTerminal(ctx, run, sinks, phase)
	if delivered {
		delete(run.Annotations, pendingDeliveryAnnotation())
		if err := r.updateKeepingStatus(ctx, run); err != nil {
			return ctrl.Result{}, err
		}
	}

	// The finalizer comes off LAST, because it is the standing record that this
	// run still owes the cluster something — a cordon to give back, and a pod to
	// stop. reconcileTerminal's sweep is gated on it, so dropping it before a
	// failed pod deletion would leave a runner burning a node with nothing left
	// to reap it. The intent mark goes with it: the phase is durable now, and a
	// terminal run is never routed to step again.
	_, marked := run.Annotations[terminatingAnnotation()]
	delete(run.Annotations, terminatingAnnotation())
	if controllerutil.RemoveFinalizer(run, burninv1alpha1.FinalizerCordonCleanup) || marked {
		if err := r.updateKeepingStatus(ctx, run); err != nil {
			return ctrl.Result{}, err
		}
	}
	if !delivered {
		return ctrl.Result{RequeueAfter: terminalDeliveryRetryInterval}, nil
	}
	return r.handleTTL(ctx, run)
}

// resumeTermination finishes a termination whose status write was lost after
// its intent was recorded — issue #631.
//
// It NEVER EXECUTES. By the time terminatingAnnotation() is durable, terminate may
// already have killed the run's pods, and execute would harvest those as
// interrupted or crashed attempts: issue #84, the operator condemning a node
// for its own act. Instead it re-derives the terminal decision from durable
// status alone, by the same function that made it the first time, and hands it
// back to terminate.
//
// What is lost is only what the failed write was carrying: a cancel that had
// just harvested a finished pod in memory settles that execution as Cancelled
// rather than with its verdict.
func (r *BurnInRunReconciler) resumeTermination(ctx context.Context, run *burninv1alpha1.BurnInRun, p *plan, phase burninv1alpha1.RunPhase) (ctrl.Result, error) {
	switch {
	case phase == burninv1alpha1.RunCancelled:
		message := "run cancelled"
		if reason := run.Annotations[cancellingAnnotation()]; reason != "" {
			message += ": " + reason
		}
		r.settleRemaining(run, p, burninv1alpha1.RunCancelled, message)
		return r.terminate(ctx, run, p.Sinks, burninv1alpha1.RunCancelled)
	case phase == burninv1alpha1.RunError && r.deadlineExceeded(run):
		return r.expire(ctx, run, p)
	default:
		return r.finalize(ctx, run, p)
	}
}

// setStuck reflects whether a run's terminal status could not be written.
func (r *BurnInRunReconciler) setStuck(run *burninv1alpha1.BurnInRun, stuck bool) {
	if r.SetStuck != nil {
		r.SetStuck(run.Namespace, run.Name, stuck)
		return
	}
	metrics.Default.SetStuck(run.Namespace, run.Name, stuck)
}

// updateKeepingStatus writes an object's METADATA without letting the write
// clobber the status the caller has just computed.
//
// Update refreshes the object in place from the server's response, and the
// server still holds the PRE-terminal status — so a bare Update silently
// reverts everything the caller wrote into run.Status and the subsequent
// Status().Update persists the reversion. This exists so that trap is written
// down once instead of being re-derived at each of the four call sites.
//
// The body carries the bounded status.results rather than the hydrated one:
// the apiserver ignores status on this write, and a large run's stand-ins would
// otherwise be sent with every metadata write for nothing.
func (r *BurnInRunReconciler) updateKeepingStatus(ctx context.Context, run *burninv1alpha1.BurnInRun) error {
	saved := run.Status
	run.Status.Results, _ = boundResults(saved.Results, nil, 0)
	err := r.Update(ctx, run)
	run.Status = saved
	return err
}

// reconcileTerminal serves an already-finished run.
//
// A terminal phase is FINAL: nothing here writes status.phase, so a cancel
// request, a spec edit or a late pod event arriving after the verdict cannot
// change it. What it does do is converge the side effects — release any cordon
// still held (the recovery path when a manager died between the terminal write
// and the release), retry a pending terminal delivery, and let the TTL reap it.
func (r *BurnInRunReconciler) reconcileTerminal(ctx context.Context, run *burninv1alpha1.BurnInRun) (ctrl.Result, error) {
	// The finalizer is removed in the same write that follows a successful
	// release, so its absence is proof there is nothing left to give back.
	// Checking it here keeps a terminal run that is merely waiting out its TTL
	// from listing every node in the cluster on each poll.
	if controllerutil.ContainsFinalizer(run, burninv1alpha1.FinalizerCordonCleanup) {
		// A terminal run must not still be loading a node. terminate deletes
		// its live pods once its decision to stop is durable, and a failed
		// delete, a restart or an apiserver blip there can leave one behind;
		// converging here rather than trusting that one call is what keeps the
		// cleanup level-based. It costs nothing on the ordinary path, where
		// there is nothing live to find.
		if err := r.deleteLivePods(ctx, run); err != nil {
			return ctrl.Result{}, err
		}
		released, err := r.releaseCordons(ctx, run)
		if err != nil {
			return ctrl.Result{}, err
		}
		if released {
			if err := r.Status().Update(ctx, run); err != nil {
				return ctrl.Result{}, err
			}
		}
		controllerutil.RemoveFinalizer(run, burninv1alpha1.FinalizerCordonCleanup)
		if err := r.updateKeepingStatus(ctx, run); err != nil {
			return ctrl.Result{}, err
		}
	}

	if phase, pending := run.Annotations[pendingDeliveryAnnotation()]; pending {
		p, pinned, err := loadPlan(run)
		if err != nil || !pinned {
			// No plan means no sinks were ever known; nothing to deliver.
			delete(run.Annotations, pendingDeliveryAnnotation())
			if updErr := r.Update(ctx, run); updErr != nil {
				return ctrl.Result{}, updErr
			}
			return r.handleTTL(ctx, run)
		}
		ctx = contextWithPlan(ctx, run, p)
		if r.deliverTerminal(ctx, run, p.Sinks, burninv1alpha1.RunPhase(phase)) {
			delete(run.Annotations, pendingDeliveryAnnotation())
			if err := r.Update(ctx, run); err != nil {
				return ctrl.Result{}, err
			}
			return r.handleTTL(ctx, run)
		}
		return ctrl.Result{RequeueAfter: terminalDeliveryRetryInterval}, nil
	}
	return r.handleTTL(ctx, run)
}

// reconcileDeleted releases what a deleted run was holding and then lets the
// deletion proceed.
//
// `kubectl delete burninrun` is the most natural reaction to a run behaving
// badly, and therefore the likeliest moment to strand a node: without the
// finalizer, deleting the run removes the only object that knows which nodes
// are being held, and the fleet quietly loses them. Deletion blocks here until
// the last owned cordon is released.
func (r *BurnInRunReconciler) reconcileDeleted(ctx context.Context, run *burninv1alpha1.BurnInRun) (ctrl.Result, error) {
	if !controllerutil.ContainsFinalizer(run, burninv1alpha1.FinalizerCordonCleanup) {
		return ctrl.Result{}, nil
	}
	if err := r.deleteLivePods(ctx, run); err != nil {
		return ctrl.Result{}, err
	}
	if _, err := r.releaseCordons(ctx, run); err != nil {
		return ctrl.Result{}, err
	}
	// The exported series are a view of a live object and must not outlive it.
	r.forgetMetrics(run.Namespace, run.Name)

	controllerutil.RemoveFinalizer(run, burninv1alpha1.FinalizerCordonCleanup)
	return ctrl.Result{}, client.IgnoreNotFound(r.Update(ctx, run))
}

// holdingNodes are the nodes this run is holding BETWEEN pods.
//
// A result that has not settled owes more work on its nodes, whether the next
// pod is the next segment of a soak, the next repeat, or a retry after an error.
// The node is not free in the gap and must not be offered to another target: the
// run is mid-measurement on it, and the pause is an artefact of how the
// measurement is scheduled rather than a statement that the hardware is idle.
//
// Every node of the result, not just the first: a Pair holds both of its nodes
// for the whole test and a Group holds all of its ranks, which is the same rule
// admission already applies when the unit starts.
//
// Read from status rather than from pods on purpose. Status is what survives a
// controller restart, and it is the same record `recount` and the deadline sweep
// read, so the interlock cannot disagree with them about which executions are
// still open.
func holdingNodes(run *burninv1alpha1.BurnInRun) map[string]bool {
	held := map[string]bool{}
	for i := range run.Status.Results {
		res := &run.Status.Results[i]
		if res.Phase.IsTerminal() || res.Kind == burninv1alpha1.KindRedfishOOB {
			continue // an out-of-band result holds no node (oob.go)
		}
		for _, n := range res.Nodes {
			if n != "" {
				held[n] = true
			}
		}
	}
	return held
}

// busyNodes is the set of nodes this run currently holds under test load. It is
// the live input to the MaxConcurrentNodes interlock, counted from the pods
// that actually exist so that a controller restart cannot lose track of what is
// already running and fan out on top of it.
func (r *BurnInRunReconciler) busyNodes(ctx context.Context, run *burninv1alpha1.BurnInRun) (map[string]bool, bool, error) {
	var pods corev1.PodList
	if err := r.List(ctx, &pods, client.InNamespace(run.Namespace), client.MatchingLabels{labelRun(): run.Name}); err != nil {
		return nil, false, err
	}
	busy := map[string]bool{}
	// awaitingStart is derived HERE because this is the one place that already
	// has every live pod in hand — the sweep below sees them one execution at a
	// time and would have to be told, at each of a dozen return sites, whether
	// the pod it holds has started. Deriving it once from the same list costs
	// nothing and cannot drift from what the sweep does.
	awaitingStart := false
	for i := range pods.Items {
		pod := &pods.Items[i]
		if !ownedBy(pod, run) || !podLive(pod) {
			continue
		}
		if !podStarted(pod) {
			awaitingStart = true
		}
		if pod.Labels[labelOutOfBand()] == "true" {
			continue // not load on the node it is labelled with (oob.go)
		}
		busy[pod.Labels[labelNode()]] = true
	}
	return busy, awaitingStart, nil
}

// deleteLivePods removes every pod of this run that has not terminated.
//
// Terminated pods are left alone: their logs are the post-mortem, and they are
// reaped with the run at its TTL. A live pod behind a stopped run is different
// in kind — it is load on a node the run no longer accounts for, on hardware it
// may already have handed back to the scheduler.
func (r *BurnInRunReconciler) deleteLivePods(ctx context.Context, run *burninv1alpha1.BurnInRun) error {
	var pods corev1.PodList
	if err := r.List(ctx, &pods, client.InNamespace(run.Namespace), client.MatchingLabels{labelRun(): run.Name}); err != nil {
		return err
	}
	for i := range pods.Items {
		pod := &pods.Items[i]
		if !ownedBy(pod, run) || !podLive(pod) {
			continue
		}
		if err := r.Delete(ctx, pod); err != nil && !apierrors.IsNotFound(err) {
			return err
		}
	}
	// The fault watchers carry their own label (they are not load, so nothing
	// that counts a run's pods may see them) and are swept here, on every
	// terminal path, for the same reason as the runners: after the verdict.
	return r.deleteFaultWatchers(ctx, run)
}

// handleTTL garbage-collects a finished run after TTLSecondsAfterFinished.
// Zero or unset keeps the run (and its verdict) indefinitely.
func (r *BurnInRunReconciler) handleTTL(ctx context.Context, run *burninv1alpha1.BurnInRun) (ctrl.Result, error) {
	ttl := run.Spec.TTLSecondsAfterFinished
	if ttl == nil || *ttl <= 0 || run.Status.FinishedAt == nil {
		return ctrl.Result{}, nil
	}
	expiry := run.Status.FinishedAt.Add(time.Duration(*ttl) * time.Second)
	if remaining := expiry.Sub(r.now()); remaining > 0 {
		return ctrl.Result{RequeueAfter: remaining}, nil
	}
	// The run is about to stop existing, so its series must stop existing too.
	r.forgetMetrics(run.Namespace, run.Name)
	// Owned pods go with the run via ownerRefs.
	return ctrl.Result{}, client.IgnoreNotFound(r.Delete(ctx, run))
}

// ─── Result bookkeeping ───────────────────────────────────────────────────────

// resultFor returns the result for (test, node), or nil.
//
// An empty node matches any result with that test name, which is how the
// node-less results (an unsupported scope, a resolution error) are found.
func resultFor(run *burninv1alpha1.BurnInRun, testName, node string) *burninv1alpha1.TestResult {
	return passIndex.lookup(run, testName, node)
}

// resultForScan is resultFor by linear scan: the definition the index in
// resultindex.go must agree with, and what it falls back to.
func resultForScan(run *burninv1alpha1.BurnInRun, testName, node string) *burninv1alpha1.TestResult {
	for i := range run.Status.Results {
		res := &run.Status.Results[i]
		if res.Name != testName {
			continue
		}
		if node == "" {
			return res
		}
		for _, n := range res.Nodes {
			if n == node {
				return res
			}
		}
	}
	return nil
}

// executionUnits enumerates the independent executions a test owes.
//
// At Node scope that is one per target node. At Pair scope it is exactly ONE
// unit covering both nodes, because a point-to-point measurement is a property
// of the link between them and cannot be attributed to either end. At Group
// scope it is likewise ONE unit, covering every target: a collective is a
// property of the whole group, and splitting it per node would produce N claims
// no single node can support.
//
// Everything that walks a test's work — the pass sweep, the deadline settle, the
// cancel settle — goes through here so none of them can disagree about how many
// verdicts a test owes.
func executionUnits(p *plan, t plannedTest) [][]string {
	switch t.Spec.Scope {
	case burninv1alpha1.ScopePair, burninv1alpha1.ScopeGroup:
		// One pair of a PairSchedule owes exactly its own two nodes.
		if len(t.PairNodes) == 2 {
			return [][]string{append([]string(nil), t.PairNodes...)}
		}
		return [][]string{append([]string(nil), p.Targets...)}
	}
	out := make([][]string, 0, len(p.Targets))
	for _, node := range p.Targets {
		out = append(out, []string{node})
	}
	return out
}

// sameMatrixWave reports whether plan test i+1 is another pair of the same
// wave of the same pair matrix as test i, and so shares no node with it.
func sameMatrixWave(p *plan, i int) bool {
	if i+1 >= len(p.Tests) {
		return false
	}
	a, b := p.Tests[i], p.Tests[i+1]
	return a.Matrix != "" && a.Matrix == b.Matrix && a.Wave == b.Wave
}

// ensureResult returns the open result for one execution unit, creating it if
// needed. It is looked up by the unit's first node, which is the whole node at
// Node scope and the server at Pair scope.
//
// RepeatsRequired is pinned onto the result at creation from the plan's copy of
// the spec, so a verdict stays readable — "3 of 3 executions passed" — after
// the BurnInTest it came from has been edited or deleted.
func ensureResult(run *burninv1alpha1.BurnInRun, t plannedTest, nodes []string) *burninv1alpha1.TestResult {
	if res := resultFor(run, t.Name, nodes[0]); res != nil {
		return res
	}
	run.Status.Results = append(run.Status.Results, burninv1alpha1.TestResult{
		Name:            t.Name,
		Kind:            t.Spec.Kind,
		Scope:           t.Spec.Scope,
		Phase:           burninv1alpha1.RunRunning,
		Nodes:           append([]string(nil), nodes...),
		VariantAxes:     copyAxes(t.Axes),
		RepeatsRequired: repeatsRequired(&t.Spec),
		// Pinned from the plan's copy of the spec for the same reason as
		// RepeatsRequired, and additionally because it is what the reconciler
		// branches on: a positive value here is what makes this result's verdict
		// a statement about the aggregate rather than about one attempt. Zero
		// for every test that does not set spec.soak, which is the behaviour
		// every result had before segments existed.
		SegmentsRequired: segmentsRequired(&t.Spec),
		SegmentSeconds:   segmentSeconds(&t.Spec),
	})
	return &run.Status.Results[len(run.Status.Results)-1]
}

// appendSettled records a result that is complete the moment it is created and
// delivers its completion.
func (r *BurnInRunReconciler) appendSettled(ctx context.Context, run *burninv1alpha1.BurnInRun, p *plan, result burninv1alpha1.TestResult) {
	run.Status.Results = append(run.Status.Results, result)
	recount(run)
	key := result.Name
	if len(result.Nodes) > 0 {
		key = result.Name + "/" + strings.Join(result.Nodes, "+")
	}
	r.deliverTestCompleted(ctx, run, p.Sinks, key)
}

// recount tallies per-(test,node) executions by phase.
//
// The four counters are kept apart on purpose. Errored must never be folded
// into Failed — a summary reading "0 failed" beside eight tests that never ran
// is a clean sweep of hardware nothing measured — and Skipped must never be
// either, since a node that cannot take a test has not failed it. Results still
// in flight count towards nothing.
func recount(run *burninv1alpha1.BurnInRun) {
	var passed, failed, errored, skipped int32
	for _, res := range run.Status.Results {
		switch res.Phase {
		case burninv1alpha1.RunPassed:
			passed++
		case burninv1alpha1.RunFailed:
			failed++
		case burninv1alpha1.RunError:
			errored++
		case burninv1alpha1.RunSkipped:
			skipped++
		}
	}
	run.Status.Passed, run.Status.Failed = passed, failed
	run.Status.Errored, run.Status.Skipped = errored, skipped
	recountRacks(run, run.Status.Phase.IsTerminal())
}

func hasRequiredFailure(run *burninv1alpha1.BurnInRun, p *plan) bool {
	req := p.requiredByName()
	for _, res := range run.Status.Results {
		if res.Phase == burninv1alpha1.RunFailed && req[res.Name] {
			return true
		}
	}
	return false
}

func hasRequiredError(run *burninv1alpha1.BurnInRun, p *plan) bool {
	if hasRequiredStageError(run, p) { // stages.go
		return true
	}
	req := p.requiredByName()
	for _, res := range run.Status.Results {
		if res.Phase != burninv1alpha1.RunError {
			continue
		}
		// A synthetic result is marked by its empty Kind, so a real test that
		// happens to be named "resolve" gates on its own required flag.
		if res.IsSynthetic() && res.Name == burninv1alpha1.SyntheticResultResolve {
			return true
		}
		if req[res.Name] {
			return true
		}
	}
	return false
}

// isTerminal reports whether a RUN phase is final. It deliberately omits
// Skipped, which a run never takes; RunPhase.IsTerminal covers the TestResult
// case where it does.
func isTerminal(p burninv1alpha1.RunPhase) bool {
	switch p {
	case burninv1alpha1.RunPassed, burninv1alpha1.RunFailed, burninv1alpha1.RunError, burninv1alpha1.RunCancelled:
		return true
	}
	return false
}

// SetupWithManager wires the reconciler to BurnInRun events and to the pods
// it owns, so a test pod terminating re-triggers the run's reconcile.
//
// With an Outbox, the outbox is also added to the manager (its workers run for
// as long as the manager does) and wired to wake a run whose terminal delivery
// settled, so the run clears its pending marker at once rather than on its next
// timed retry.
func (r *BurnInRunReconciler) SetupWithManager(mgr ctrl.Manager) error {
	if r.Events == nil {
		r.Events = mgr.GetEventRecorderFor("burnin-operator")
	}
	metrics.Operator.Watch(mgr.GetCache())
	workers := r.MaxConcurrentReconciles
	if workers < 1 {
		workers = 1
	}
	b := ctrl.NewControllerManagedBy(mgr).
		For(&burninv1alpha1.BurnInRun{}).
		Owns(&corev1.Pod{}).
		Named("burninrun").
		WithOptions(crcontroller.Options{MaxConcurrentReconciles: workers})
	if r.Outbox != nil {
		if err := mgr.Add(r.Outbox); err != nil {
			return err
		}
		wake := make(chan event.GenericEvent, 1024)
		r.Outbox.Wake = func(nn types.NamespacedName) {
			run := &burninv1alpha1.BurnInRun{ObjectMeta: metav1.ObjectMeta{Namespace: nn.Namespace, Name: nn.Name}}
			select {
			case wake <- event.GenericEvent{Object: run}:
			default:
				// Full: the run's own terminalDeliveryRetryInterval requeue
				// still comes round. Never block a delivery worker on it.
			}
		}
		b = b.WatchesRawSource(source.Channel(wake, &handler.EnqueueRequestForObject{}))
	}
	return b.Complete(r)
}

// maxPodDetail bounds the kubelet message this operator copies into a
// TestResult. The kubelet does not bound Terminated.Message, and a status write
// the apiserver refuses would lose the whole verdict rather than the tail of one
// sentence — so it is truncated visibly rather than trusted.
const maxPodDetail = 512

// maxNamedInvalidMetrics bounds how many rejected metric names a message spells
// out. The count is always exact.
const maxNamedInvalidMetrics = 8

// runnerChoseExitCode reports whether an exit code is one the runner contract
// defines, i.e. whether the runner picked it.
//
// 0 pass, 1 fail, 2 not applicable, 3 the runner's own error — see pkg/runner's
// VerdictFor, which maps everything else onto Error. Anything outside that range
// came from somewhere other than the runner: a signal (137, 143), a container
// that never started (128), a wrapped tool's own code (dcgmi's 226), or -1 for a
// pod with no terminated runner container at all. In those cases the runner did
// not report an outcome, whatever it may have printed first.
func runnerChoseExitCode(exitCode int) bool {
	return exitCode >= 0 && exitCode <= 3
}

func clampPodDetail(s string) string {
	// truncateAtRune, not a byte slice: the kubelet's message is whatever the
	// runtime produced and may be any encoding at all, and this value goes
	// straight into a stored status and a delivered envelope.
	return truncateAtRune(strings.Join(strings.Fields(s), " "), maxPodDetail, "… (truncated)")
}

// afterDurableWrite does what a pass deferred until the status recording WHY was
// durable: it kills the pods the pass condemned and reaps the segment pods it
// finished with. Every arm that writes a pass's status calls it right after the
// write — the harvested arm, the running/pending arm (#616) and the cancel
// drain — so no arm can drop the list.
//
// THE RECORD IS DURABLE before this runs: issue #247, and the same rule
// terminate states at length. A kill failure leaves an overdue pod running for
// one more pass, which the next pass's own overdue check settles; the opposite
// order left a destroyed pod with no record that it ever ran.
func (r *BurnInRunReconciler) afterDurableWrite(ctx context.Context, pass passResult) error {
	if err := r.killPods(ctx, pass.kill); err != nil {
		return err
	}
	r.reapPods(ctx, pass.reap)
	r.reapServices(ctx, pass.reapServices)
	return nil
}

// reapPods deletes terminated segment pods whose result is already durable —
// issue #765.
//
// A segmented soak mints one pod per window, 672 a week per node at 15-minute
// segments, and none of them was ever deleted until the run's TTL. On a small
// fleet that reaches the cluster's terminated-pod GC threshold, and the pod GC
// then deletes the OLDEST terminated pods cluster-wide — other people's
// post-mortems included. The pods reaped here are exactly the ones whose
// attempts truncateAttempts dropped from status: passing windows, past the
// last keptPassingSegments. A non-passing segment's pod is never reaped, and
// neither is the first attempt's or any attempt status still lists, so every
// attempt a reader can see still has its logs.
//
// Best effort, deliberately. A failed delete costs a pod object, never
// evidence, and the owner reference still collects it with the run; failing
// the pass over it would make housekeeping able to stall a measurement.
//
// The pods arrive as names (segmentPodsToReap), not as fetched objects, so
// there is no phase here to re-check: what makes each one safe to delete is
// that status recorded its attempt as Passed, which only a terminated pod
// produces.
func (r *BurnInRunReconciler) reapPods(ctx context.Context, pods []*corev1.Pod) {
	for _, pod := range pods {
		if pod == nil {
			continue
		}
		if err := r.Delete(ctx, pod); err != nil && !apierrors.IsNotFound(err) {
			log.FromContext(ctx).Error(err, "could not delete a harvested segment pod", "pod", pod.Name)
		}
	}
}

// killPods destroys pods whose fate is already recorded durably.
//
// A TERMINATED pod is left alone: it is drawing no power, and its logs are the
// post-mortem. That rule came from deletePods and deletePairPods, which this
// replaced — losing it would delete the evidence for the very Error just
// recorded.
//
// NotFound is success: the pod may have finished on its own between the
// decision and the write, and that is the ordinary case rather than an error.
func (r *BurnInRunReconciler) killPods(ctx context.Context, pods []*corev1.Pod) error {
	for _, pod := range pods {
		if pod == nil || !podLive(pod) {
			continue
		}
		if err := r.Delete(ctx, pod); err != nil && !apierrors.IsNotFound(err) {
			return err
		}
	}
	return nil
}
