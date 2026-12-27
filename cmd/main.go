// Command manager runs the Glimmer Burn-In Operator: it reconciles BurnInRun
// objects into test pods across the targeted nodes and exports verdicts to the
// configured sinks. Standalone — no control-plane dependency.
package main

import (
	"context"
	"crypto/tls"
	"flag"
	"fmt"
	"io"
	"math"
	"os"
	"strings"
	"time"

	"k8s.io/apimachinery/pkg/runtime"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/client-go/kubernetes"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/healthz"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
	ctrlmetrics "sigs.k8s.io/controller-runtime/pkg/metrics"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	corev1 "k8s.io/api/core/v1"
	resourcev1 "k8s.io/api/resource/v1"
	"k8s.io/apimachinery/pkg/types"

	burninv1alpha1 "github.com/baldwinSPC/glimmer-burnin/api/v1alpha1"
	"github.com/baldwinSPC/glimmer-burnin/internal/controller"
	"github.com/baldwinSPC/glimmer-burnin/internal/sink"
	"github.com/baldwinSPC/glimmer-burnin/pkg/contract"
	"github.com/baldwinSPC/glimmer-burnin/pkg/identity"
)

var (
	scheme   = runtime.NewScheme()
	setupLog = ctrl.Log.WithName("setup")
)

// envelopeSigningKey is an operator flag, never a BurnInSink field: a sink
// author may not choose — or drop — the key that vouches for this operator's
// verdicts. Mount it from a Secret.
var envelopeSigningKey = flag.String("envelope-signing-key", "",
	"PKCS#8 PEM private key (Ed25519 or ECDSA P-256), typically a mounted Secret. When set, every "+
		"Webhook delivery carries a DSSE/in-toto attestation of its exact body in the "+
		sink.AttestationHeader+" header, every ConfigMap-sink entry carries one in binaryData[<id>"+
		sink.ConfigMapAttestationSuffix+"], and a key that cannot be read stops the operator from starting.")

func init() {
	utilruntime.Must(clientgoscheme.AddToScheme(scheme))
	utilruntime.Must(burninv1alpha1.AddToScheme(scheme))
}

// leaderElectionID is the name of the Lease the managers elect through. It is
// not a display string: two managers that disagree about it are two managers
// that both believe they are the leader.
//
// It is named after the API group, which is fixed, not the label domain: two
// operators with different label domains on one cluster still serve one set of
// CRDs and must still elect one leader.
const leaderElectionID = identity.APIGroup

// scopeToNamespaces narrows the manager's cache to the namespaces named in
// --watch-namespaces, so it can run under per-namespace Roles instead of a
// ClusterRole over every namespace.
//
// What it does NOT narrow, deliberately:
//
//   - cluster-scoped objects (Nodes): controller-runtime caches those
//     cluster-wide whatever DefaultNamespaces says, and a run must cordon its
//     targets wherever they are;
//   - the UNCACHED reads: admission lists every BurnInRun in the cluster,
//     because two runs in different namespaces contend for the same hardware
//     just as thoroughly as two in one, and the cordon reaper reads whichever
//     run a node's stamp names. The chart keeps get+list on burninruns in its
//     small ClusterRole for exactly those two.
//
// The manager's own namespace is always added: NodeFingerprints and their
// Events live there, and a fingerprint controller that cannot see its own
// objects would rewrite every one on every node event.
func scopeToNamespaces(opts *ctrl.Options, flagValue, podNamespace string) error {
	if strings.TrimSpace(flagValue) == "" {
		return nil
	}
	namespaces := map[string]cache.Config{}
	for _, ns := range strings.Split(flagValue, ",") {
		ns = strings.TrimSpace(ns)
		if ns == "" {
			continue
		}
		if errs := validation.IsDNS1123Label(ns); len(errs) > 0 {
			return fmt.Errorf("%q is not a namespace name: %s", ns, strings.Join(errs, "; "))
		}
		namespaces[ns] = cache.Config{}
	}
	if len(namespaces) == 0 {
		return fmt.Errorf("%q names no namespace; omit the flag to watch every namespace", flagValue)
	}
	if podNamespace == "" {
		return fmt.Errorf("--watch-namespaces needs POD_NAMESPACE, the namespace NodeFingerprints are written to")
	}
	namespaces[podNamespace] = cache.Config{}
	opts.Cache.DefaultNamespaces = namespaces
	return nil
}

// defaultScheduleRunTTL is how long a schedule-created run is kept after it
// finishes when its template says nothing: a week, long enough to cover a
// weekly schedule's previous run and the post-mortem of a failing one.
const defaultScheduleRunTTL = 7 * 24 * time.Hour

// managerOptions builds the manager's configuration.
//
// It is a function rather than an inline literal so it can be tested. Each of
// the three settings below is load-bearing somewhere the rest of the suite
// cannot see:
//
//   - the Secret cache exclusion is what keeps the operator's ClusterRole free
//     of list+watch on every secret in the cluster;
//   - the leader-election ID is the Lease name, and config/manager grants
//     access to leases in ONE namespace;
//   - the leader-election NAMESPACE is passed explicitly rather than inferred.
//     controller-runtime falls back to reading the in-cluster service-account
//     file, which works in the shipped Deployment and fails outside it, and
//     everything else in this operator that needs a namespace refuses to guess
//     (see the NodeFingerprint wiring below). An empty value keeps the old
//     inference, so nothing regresses for a pod that does not project it.
//
// With ownedOnly (--cache-owned-only, on by default) the cache holds only what
// the operator reconciles over (issue #636). Without it, the first Pod,
// Service or ConfigMap read starts an informer over every one of them in the
// cluster, and on a busy fleet that is most of a 512 Mi limit spent on other
// people's workloads:
//
//   - Pods and Services are cached only when they carry OwnedObjectLabel(), which
//     every pod and rendezvous Service this operator creates has always
//     carried. Nothing here reads a pod or Service it did not create.
//   - ConfigMaps are not cached at all. They are read twice per artifact
//     harvest or ConfigMap-sink delivery, and the sink's ConfigMap is named by
//     the user and carries no label, so a label-scoped cache would answer
//     NotFound for it. A direct read is both correct and cheap at that rate.
//   - managedFields are stripped from every cached object; nothing here reads
//     them, and on a Node they are a large share of the bytes.
func managerOptions(metricsAddr, probeAddr string, enableLeaderElection bool, podNamespace string, ownedOnly bool) ctrl.Options {
	// Secrets are read once per delivery to resolve a sink's bearer token.
	// Reading them through the cache would lazily start a cluster-wide
	// Secret informer, which needs list+watch RBAC on every secret — a
	// needlessly broad grant. Bypass the cache so a plain namespaced get
	// suffices.
	//
	// The DRA claims a test lists (#675) are read the same way, for the same
	// reason and one more: most clusters running this operator use no DRA, and
	// an informer started for them would want list+watch on every claim in the
	// cluster. A plain get is all dra.go needs, and it is made only for a test
	// that lists claims.
	uncached := []client.Object{&corev1.Secret{}, &resourcev1.ResourceClaim{}, &resourcev1.ResourceClaimTemplate{}}
	var cacheOpts cache.Options
	if ownedOnly {
		uncached = append(uncached, &corev1.ConfigMap{})
		owned := controller.OwnedObjectSelector()
		cacheOpts.ByObject = map[client.Object]cache.ByObject{
			&corev1.Pod{}:     {Label: owned},
			&corev1.Service{}: {Label: owned},
		}
		cacheOpts.DefaultTransform = cache.TransformStripManagedFields()
	}
	return ctrl.Options{
		Scheme: scheme,
		Cache:  cacheOpts,
		Client: client.Options{
			Cache: &client.CacheOptions{DisableFor: uncached},
		},
		Metrics: metricsserver.Options{
			BindAddress: metricsAddr,
			TLSOpts:     []func(*tls.Config){func(c *tls.Config) { c.MinVersion = tls.VersionTLS12 }},
		},
		HealthProbeBindAddress:  probeAddr,
		LeaderElection:          enableLeaderElection,
		LeaderElectionID:        leaderElectionID,
		LeaderElectionNamespace: podNamespace,
	}
}

func main() {
	var metricsAddr, probeAddr, clusterName, allowNodeCycling string
	var enableLeaderElection bool
	var watchNamespaces, labelDomain, hostPathProbeImage string
	var allowEviction bool
	var refuseMissingTargets bool
	var maxConcurrentReconciles int
	var cacheOwnedOnly, admissionIndex, reapRendezvous bool
	var scheduleRunTTL time.Duration
	var sinkPolicy sink.TransportPolicy
	var sinkMaxAge, sinkBreakerCooldown time.Duration
	var sinkBreakerThreshold int
	flag.StringVar(&metricsAddr, "metrics-bind-address", ":8080", "The address the metrics endpoint binds to.")
	flag.StringVar(&probeAddr, "health-probe-bind-address", ":8081", "The address the probe endpoint binds to.")
	flag.StringVar(&clusterName, "cluster-name", "",
		"Name of this cluster, echoed into every delivered envelope so a stored verdict is "+
			"portable evidence on its own. NEVER guessed: unset emits no cluster name, because "+
			"a verdict attributed to the wrong fleet is worse than one attributed to none.")
	flag.BoolVar(&enableLeaderElection, "leader-elect", false,
		"Enable leader election for controller manager. Ensures only one active manager.")
	flag.StringVar(&allowNodeCycling, "allow-node-cycling", "",
		"Comma-separated node-cycle methods this operator may carry out: power-cycle, reboot, "+
			"link-flap. Empty (the default) allows none, and a profile with a node-cycle test is "+
			"refused at run start: rebooting a fleet is enabled here, never by a profile alone.")
	flag.BoolVar(&allowEviction, "allow-eviction", false,
		"The operator's role grants create on pods/eviction (the chart's drain.allowEviction). Off, a run "+
			"with spec.target.drain.mode Evict is refused at start with reason EvictionNotGranted.")
	flag.BoolVar(&refuseMissingTargets, "refuse-missing-targets", false,
		"Run the NodeExists pre-flight check on every BurnInRun, with or without spec.preflight, unless "+
			"its spec.preflight.skip names NodeExists (the chart's preflight.refuseMissingTargets). A run "+
			"with a target that matches no Node is then refused at start. Off (the default), only a run "+
			"that asks for NodeExists is refused; any other waits out its pod's scheduling window and ends as an Error.")
	flag.StringVar(&watchNamespaces, "watch-namespaces", "",
		"Comma-separated namespaces whose BurnInRuns, BurnInSchedules and their objects this manager "+
			"reconciles. Empty (the default) watches every namespace. When set, the manager's own "+
			"namespace is always added, because NodeFingerprints live there; Nodes stay cluster-wide, "+
			"and the cross-namespace admission check still sees every BurnInRun (see the chart's "+
			"rbac.watchNamespaces).")
	// Fleet scale (issue #636) and garbage collection (issue #645). Every one
	// of these can be turned off; the defaults are the maintained behaviour.
	flag.IntVar(&maxConcurrentReconciles, "max-concurrent-reconciles", 1,
		"How many BurnInRuns are reconciled at once. One run is never reconciled twice at once, and runs "+
			"that want the same node are kept apart by admission and the cordon stamp, so raising this "+
			"only stops unrelated runs queueing behind one another.")
	flag.BoolVar(&cacheOwnedOnly, "cache-owned-only", true,
		"Cache only the Pods and Services this operator created (by label), and read ConfigMaps directly. "+
			"Off caches every Pod, Service and ConfigMap in the cluster.")
	flag.BoolVar(&admissionIndex, "admission-index", true,
		"Admit a run by asking a cache index which runs hold its target nodes and re-reading only those "+
			"from the apiserver, instead of listing every BurnInRun in the cluster uncached. "+
			"Off restores the uncached list.")
	// Garbage collection (issue #645).
	flag.BoolVar(&reapRendezvous, "reap-rendezvous", true,
		"Delete a Pair or Group attempt's rendezvous Service once its result is recorded, and its pods too "+
			"when it passed and its logs were read. Failing attempts keep their pods until the run's TTL. "+
			"Off keeps every Service and pod until the run is collected.")
	flag.DurationVar(&scheduleRunTTL, "schedule-run-ttl", defaultScheduleRunTTL,
		"ttlSecondsAfterFinished for runs a BurnInSchedule creates when its runTemplate sets none. "+
			"0 sets none, and the schedule's history limits are then what removes old runs.")
	var racks controller.RackDefaults
	var rackNodes int
	flag.StringVar(&racks.TopologyKey, "rack-topology-key", "",
		"Node label whose value names a node's rack, for per-rack burn-in limits and target.rack. "+
			"Empty means topology.kubernetes.io/zone. A run's spec.racks.topologyKey overrides it.")
	flag.IntVar(&rackNodes, "max-concurrent-nodes-per-rack", 0,
		"Facility limit on nodes under burn-in load in any one rack, counted across every BurnInRun. "+
			"0 sets no limit. A run may set a lower one, never a higher one.")
	flag.Int64Var(&racks.PowerBudgetWatts, "rack-power-budget-watts", 0,
		"Facility limit on the summed estimated draw of nodes under burn-in in any one rack, counted "+
			"across every BurnInRun. 0 sets no budget. Node draw comes from the burnin.<label-domain>/power-watts "+
			"node annotation or the run's spec.racks.nodePowerWatts; an unknown draw fails closed.")
	// Both default off, and neither can be turned on from a BurnInSink: a sink
	// author may ASK for plain HTTP or certificate skipping, only whoever
	// installs the operator can GRANT it. A credential over plain HTTP is
	// refused regardless.
	flag.BoolVar(&sinkPolicy.AllowPlainHTTP, "sink-allow-plain-http", false,
		"Allow Webhook sinks with an http:// URL. Never with a token or userinfo, which are refused over plain HTTP regardless.")
	flag.BoolVar(&sinkPolicy.AllowInsecureSkipVerify, "sink-allow-insecure-skip-verify", false,
		"Honour insecureSkipVerify on Webhook sinks. Without it such a sink is refused rather than silently verified.")
	flag.DurationVar(&sinkMaxAge, "sink-delivery-max-age", 24*time.Hour,
		"How long a delivery may keep failing transiently, counted from when it became owed (a terminal "+
			"envelope: the run's finishedAt), before it is given up. A given-up terminal delivery is recorded on "+
			"the run as the TerminalDeliveryFailed condition; the verdict itself is unaffected.")
	flag.IntVar(&sinkBreakerThreshold, "sink-breaker-threshold", 5,
		"Consecutive transient delivery failures that open a sink's circuit breaker. Negative disables the breaker.")
	flag.DurationVar(&sinkBreakerCooldown, "sink-breaker-cooldown", time.Minute,
		"How long an open circuit breaker pauses deliveries to a sink before one probe is sent.")
	var rampNodes int
	flag.IntVar(&rampNodes, "rack-ramp-nodes", 0,
		"Facility ramp: at most this many nodes in any one rack may be brought to burn-in load per "+
			"--rack-ramp-interval, counted across every BurnInRun. 0 sets no ramp. Set both or neither.")
	flag.DurationVar(&racks.RampInterval, "rack-ramp-interval", 0,
		"Facility ramp interval; see --rack-ramp-nodes. A run may ramp more slowly, never faster.")
	// Production logging: JSON, info level, sampled. Development mode (console
	// output, debug level, stack traces on every warning) is one flag away for a
	// person at a terminal: --zap-devel.
	flag.StringVar(&labelDomain, "label-domain", identity.DefaultDomain,
		"Domain of every label, annotation and taint key the operator writes or reads on nodes, pods, "+
			"secrets and runs: its own keys are burnin.<domain>/..., and the platform node labels it reads "+
			"(gpu-arch, hw-class) are <domain>/.... The API group stays burnin.glimmer.ai whatever this is. "+
			"Changing it on a running install orphans every key written under the old domain; "+
			"see docs/label-domain.md before you do.")
	flag.StringVar(&hostPathProbeImage, "hostpath-probe-image", "",
		"Image for the init step that checks a runner pod's writable hostPath scratch directory is writable by the "+
			"runner's uid before the runner starts (disk-io, disk-soak). It must carry /burnin: this operator's own "+
			"image does. Empty adds no probe, and the runner's own \"could not write\" Error stands.")
	opts := zap.Options{Development: false}
	opts.BindFlags(flag.CommandLine)
	flag.Parse()
	// First, before anything builds a key: a cache selector or index built
	// with the default domain would silently watch the wrong objects.
	if err := identity.SetDomain(labelDomain); err != nil {
		fmt.Fprintln(os.Stderr, "--label-domain:", err)
		os.Exit(2)
	}
	if rackNodes < 0 || rackNodes > math.MaxInt32 || racks.PowerBudgetWatts < 0 {
		fmt.Fprintln(os.Stderr, "--max-concurrent-nodes-per-rack and --rack-power-budget-watts must be >= 0")
		os.Exit(2)
	}
	racks.MaxConcurrentNodesPerRack = int32(rackNodes)
	if rampNodes < 0 || rampNodes > math.MaxInt32 || racks.RampInterval < 0 ||
		(rampNodes > 0) != (racks.RampInterval > 0) {
		fmt.Fprintln(os.Stderr, "--rack-ramp-nodes and --rack-ramp-interval must be >= 0 and set together")
		os.Exit(2)
	}
	racks.RampNodes = int32(rampNodes)

	allowedCycles, err := controller.ParseAllowedCycleMethods(allowNodeCycling)
	if err != nil {
		setupLog.Error(err, "invalid flag")
		os.Exit(1)
	}

	ctrl.SetLogger(zap.New(zap.UseFlagOptions(&opts)))

	// Projected by config/manager through the downward API. Two things need it:
	// leader election above, and the NodeFingerprint capture below.
	podNamespace := os.Getenv("POD_NAMESPACE")

	// Fail closed: an operator told to sign that cannot must not run and
	// deliver unsigned verdicts that look exactly like an unconfigured one's.
	if *envelopeSigningKey != "" {
		keyID, err := sink.LoadEnvelopeSigner(*envelopeSigningKey)
		if err != nil {
			setupLog.Error(err, "unable to load the envelope signing key")
			os.Exit(1)
		}
		setupLog.Info("signing webhook deliveries", "keyID", keyID)
	}

	mgrOpts := managerOptions(metricsAddr, probeAddr, enableLeaderElection, podNamespace, cacheOwnedOnly)
	if err := scopeToNamespaces(&mgrOpts, watchNamespaces, podNamespace); err != nil {
		setupLog.Error(err, "invalid --watch-namespaces")
		os.Exit(1)
	}
	if watchNamespaces != "" && admissionIndex {
		// The admission index is a cache index, and a scoped cache holds only
		// the watched namespaces' runs. Admission must see every run that could
		// hold a node, so a scoped manager lists them uncached instead.
		setupLog.Info("--watch-namespaces set: admitting runs by an uncached cluster-wide list, not the cache index")
		admissionIndex = false
	}
	mgr, err := ctrl.NewManager(ctrl.GetConfigOrDie(), mgrOpts)
	if err != nil {
		setupLog.Error(err, "unable to start manager")
		os.Exit(1)
	}

	if admissionIndex {
		if err := controller.SetupIndexes(context.Background(), mgr.GetFieldIndexer()); err != nil {
			setupLog.Error(err, "unable to register cache indexes")
			os.Exit(1)
		}
	}

	// A plain clientset for pod logs: controller-runtime's client does not
	// serve subresource log streams, and the runner's stdout IS the metrics
	// channel — without it every verdict would be exit-code-only.
	clientset, err := kubernetes.NewForConfig(mgr.GetConfig())
	if err != nil {
		setupLog.Error(err, "unable to build clientset for pod logs")
		os.Exit(1)
	}

	// Delivery metrics, on controller-runtime's registry so they are served
	// from the manager's existing /metrics endpoint.
	outboxMetrics := controller.NewOutboxMetrics()
	if err := outboxMetrics.Register(ctrlmetrics.Registry); err != nil {
		setupLog.Error(err, "unable to register sink outbox metrics")
		os.Exit(1)
	}

	if err := (&controller.BurnInRunReconciler{
		Client:  mgr.GetClient(),
		Scheme:  mgr.GetScheme(),
		Cluster: clusterRef(context.Background(), mgr.GetAPIReader(), clusterName),
		// #1137: the init step that checks a runner's hostPath scratch dir.
		HostPathProbeImage: hostPathProbeImage,
		// #764: off unless whoever runs the operator turned it on.
		AllowedCycleMethods: allowedCycles,
		// Sink delivery runs on the outbox's own workers, never inside a
		// reconcile: a slow webhook must not delay a pod kill or a cordon
		// release on any run. SetupWithManager starts it with the manager.
		Outbox: &controller.DeliveryOutbox{
			Client:           mgr.GetClient(),
			Policy:           sinkPolicy,
			Log:              ctrl.Log.WithName("sink-outbox"),
			Recorder:         mgr.GetEventRecorderFor("sink-outbox"),
			Metrics:          outboxMetrics,
			MaxAge:           sinkMaxAge,
			BreakerThreshold: sinkBreakerThreshold,
			BreakerCooldown:  sinkBreakerCooldown,
		},
		SinkPolicy: sinkPolicy,
		// The same namespace the NodeFingerprint controller writes to, so a run
		// can read a node's accelerator vendor and pick that vendor's runner
		// image. Empty (no downward API) simply means the vendor is never read.
		FingerprintNamespace: podNamespace,
		// The uncached reader, for the two node reads whose staleness costs the
		// fleet a node rather than a reconcile. See BurnInRunReconciler.APIReader.
		APIReader: mgr.GetAPIReader(),
		// The StatusWriteFailing Event (the one way to say a run is stuck that
		// does not itself need a status write) and the given-up delivery Event.
		Recorder:      mgr.GetEventRecorderFor("burninrun-controller"),
		Evict:         controller.EvictWithoutRetry(clientset.CoreV1().RESTClient()),
		AllowEviction: allowEviction,
		// Issue #1282: opt-in, see the flag.
		RefuseMissingTargets: refuseMissingTargets,
		// Issues #636 and #645; see the flags above.
		MaxConcurrentReconciles: maxConcurrentReconciles,
		AdmissionIndex:          admissionIndex,
		ReapRendezvous:          reapRendezvous,
		// Operator-wide rack limits. The zero value bounds nothing.
		Racks: racks,
		PodLogs: func(ctx context.Context, namespace, name string) (string, error) {
			// Tail window and client-side cap, never both server-side; see
			// controller.ReadRunnerLogs.
			return controller.ReadRunnerLogs(ctx, func(ctx context.Context, o *corev1.PodLogOptions) (io.ReadCloser, error) {
				return clientset.CoreV1().Pods(namespace).GetLogs(name, o).Stream(ctx)
			})
		},
	}).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "unable to create controller", "controller", "BurnInRun")
		os.Exit(1)
	}

	if err := (&controller.BurnInScheduleReconciler{
		Client:        mgr.GetClient(),
		Scheme:        mgr.GetScheme(),
		DefaultRunTTL: scheduleRunTTL,
	}).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "unable to create controller", "controller", "BurnInSchedule")
		os.Exit(1)
	}

	// NodeFingerprint capture: record what each node is made of, and flag it
	// when that changes. NodeFingerprint is namespaced and Node is not, so the
	// namespace has to be supplied; POD_NAMESPACE (downward API) is preferred
	// and SetupWithManager falls back to the in-cluster service-account file.
	// It refuses to guess, and a fingerprint written where nobody looks is a
	// verdict nobody can audit — so an unresolvable namespace is fatal here
	// rather than silently disabling the capture.
	//
	// It also carries the orphaned-cordon reaper, which is why it gets the
	// uncached reader: the reaper removes a cordon stamp on the strength of its
	// owning run being absent, and a cache miss is not an absence.
	if err := (&controller.NodeFingerprintReconciler{
		Client:    mgr.GetClient(),
		Scheme:    mgr.GetScheme(),
		APIReader: mgr.GetAPIReader(),
		Recorder:  mgr.GetEventRecorderFor("nodefingerprint-controller"),
		Namespace: podNamespace,
	}).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "unable to create controller", "controller", "NodeFingerprint")
		os.Exit(1)
	}

	if err := mgr.AddHealthzCheck("healthz", healthz.Ping); err != nil {
		setupLog.Error(err, "unable to set up health check")
		os.Exit(1)
	}
	if err := mgr.AddReadyzCheck("readyz", healthz.Ping); err != nil {
		setupLog.Error(err, "unable to set up ready check")
		os.Exit(1)
	}

	setupLog.Info("starting manager")
	if err := mgr.Start(ctrl.SetupSignalHandler()); err != nil {
		setupLog.Error(err, "problem running manager")
		os.Exit(1)
	}
}

// clusterRef assembles the cluster identity carried in every envelope.
//
// The NAME comes from a flag and is never inferred. There is no reliable way to
// learn what an operator calls a cluster from inside it, and a guess that is
// wrong attributes a hardware verdict to the wrong fleet — which is worse than
// carrying no name at all, because a consumer cannot tell a guess from a fact.
//
// The UID is the kube-system namespace UID, the closest thing Kubernetes has to
// a stable cluster identity: it survives renames and node replacement, and it
// differs between two clusters an operator happened to give the same name. It is
// read ONCE, here, through the uncached reader — the manager's cache is not
// started yet at this point, and a value that cannot change is not worth a watch.
//
// Either half may be absent and the envelope stays valid. An operator with
// neither configured emits no cluster block at all.
func clusterRef(ctx context.Context, reader client.Reader, name string) *contract.ClusterRef {
	ref := &contract.ClusterRef{Name: name}

	var ns corev1.Namespace
	if err := reader.Get(ctx, types.NamespacedName{Name: "kube-system"}, &ns); err != nil {
		// Not fatal, and deliberately quiet at info level: an RBAC that does not
		// grant this read is a legitimate deployment, and the envelope simply
		// carries less. Failing to start over an optional identity field would
		// trade hardware acceptance for provenance.
		setupLog.Info("could not read the kube-system namespace UID; envelopes will carry no cluster UID",
			"error", err.Error())
	} else {
		ref.UID = string(ns.UID)
	}

	if ref.Name == "" && ref.UID == "" {
		return nil
	}
	return ref
}
