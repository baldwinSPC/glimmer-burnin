package controller

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"slices"
	"strconv"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/log"

	burninv1alpha1 "github.com/baldwinSPC/glimmer-burnin/api/v1alpha1"
	"github.com/baldwinSPC/glimmer-burnin/pkg/contract"
	"github.com/baldwinSPC/glimmer-burnin/pkg/identity"
	"github.com/baldwinSPC/glimmer-burnin/pkg/localrun"
	burninplan "github.com/baldwinSPC/glimmer-burnin/pkg/plan"
	"github.com/baldwinSPC/glimmer-burnin/pkg/runner"
	"github.com/baldwinSPC/glimmer-burnin/pkg/verdict"
)

// planAnnotation pins the fully-resolved execution plan onto the run at start.
//
// Everything downstream — pod identity, result bookkeeping, the final verdict,
// sink routing — derives from the plan, never from a live re-read of the
// profile or the cluster. A run must be hermetic: editing a profile, deleting
// a BurnInTest, or a node dropping out of a label selector mid-run must not
// change what an in-flight run believes it is executing, which tests count as
// required, or which nodes it owes results for. Re-resolving on every pass
// allowed all of those to silently rewrite history (up to and including a
// required failure being forgotten because its node left the selector).
func planAnnotation() string { return identity.Key("plan") }

// pendingDeliveryAnnotation records that the terminal envelope has not yet
// been accepted by every sink. The terminal transition is the one delivery
// that has no "later transition" to piggyback on, so it gets its own retry
// loop; the annotation is cleared once every sink has taken it.
func pendingDeliveryAnnotation() string { return identity.Key("pending-terminal-delivery") }

// pendingCheckpointAnnotation holds the sequence number of the run's latest
// checkpoint that has not yet settled at every sink. It is what makes a
// checkpoint survive a manager restart: the outbox's queue is in memory, and
// the run's first pass under a new manager re-Submits what this names. One
// integer, overwritten by each newer checkpoint and cleared once it settles or
// the run reaches a verdict.
func pendingCheckpointAnnotation() string { return identity.Key("pending-checkpoint-delivery") }

// cancellingAnnotation records that the controller has OBSERVED spec.cancel and
// has begun stopping the run. Its value is the reason the cancel carried.
//
// It exists because cancellation is one-way and a graceful cancel takes several
// passes: the run stops launching work and waits for the executions already in
// flight to finish. Without a durable mark, clearing spec.cancel during that
// drain would resume a run that had already been told to stop — and a run that
// can un-cancel races its own cleanup, up to and including resuming after its
// cordons have been released, which would put test load back onto nodes the
// scheduler has already been given back.
func cancellingAnnotation() string { return identity.Key("cancelling") }

// terminatingAnnotation records that the run has DECIDED its terminal phase and
// is releasing what it holds — issue #631. Its value is that phase.
//
// It is the small metadata write terminate makes BEFORE it kills pods and
// releases cordons, which is what lets those two happen before the terminal
// status write rather than after it. The order used to be status first, and a
// status write that kept failing — an object grown past what the apiserver
// will store, a webhook refusing it — returned before either, so the run held
// its nodes until somebody deleted it, on the deadline path as much as any.
//
// Writing it first keeps issue #84's rule intact. #84 is a run whose terminal
// write was lost going back to Running and harvesting the pod it had just
// killed as a hardware Error. With this mark durable, a pass that finds it never
// executes again: step goes straight back to the terminal decision, which reads
// only durable results, so a killed pod is never read as evidence.
func terminatingAnnotation() string { return identity.Key("terminating") }

// maxPlanBytes bounds the serialized plan. Annotations share a 256KiB budget
// per object; refusing an oversized plan at start beats an unwritable run.
const maxPlanBytes = 128 * 1024

// plan is the pinned execution plan.
type plan struct {
	// Version guards future shape changes.
	Version int `json:"version"`
	// Order is the run's resolved execution order. Empty — every plan pinned
	// before the field existed — is TestMajor. See stages.go.
	Order burninv1alpha1.ExecutionOrder `json:"order,omitempty"`
	// Targets is the resolved node list. Pinned so a node dropping out of a
	// selector mid-run still owes its results.
	Targets []string `json:"targets"`
	// Sinks is the profile's sink list at start.
	Sinks []string `json:"sinks,omitempty"`
	// FailFast is the profile's policy at start.
	FailFast bool `json:"failFast,omitempty"`
	// MinimumEvidence is the profile's per-node floor of required passes at
	// start. Zero — every plan pinned before the field existed — means
	// verdict.DefaultMinimumEvidence, which is what those runs are judged by.
	MinimumEvidence int `json:"minimumEvidence,omitempty"`
	// Baseline records that this run MEASURES rather than certifies. Pinned like
	// everything else the verdict is read against, so a consumer reading a stored
	// run months later cannot be misled by a spec that has since been edited.
	Baseline bool `json:"baseline,omitempty"`
	// ProfileEntries is how many tests the profile LISTED, before variant
	// expansion. Pinned so the plan can say how much it grew without re-reading
	// a profile that may have changed since.
	ProfileEntries int `json:"profileEntries,omitempty"`
	// Tests are the materialised test specs, in execution order.
	Tests []plannedTest `json:"tests"`
	// FaultWatch is the run-scoped watcher's spec (#717), or nil when the
	// profile asked for none. Pinned like the tests, so editing the profile or
	// the BurnInTest it names mid-run cannot change what a watcher already
	// running is judged against. See faultwatch.go.
	FaultWatch *plannedTest `json:"faultWatch,omitempty"`
	// NodeAgent is the profile's spec.nodeAgent at start (#647), or nil.
	// Pinned so a profile edited mid-run cannot change which pods read the
	// agent, nor the image they read it with. See nodeagent.go.
	NodeAgent *burninv1alpha1.NodeAgentSpec `json:"nodeAgent,omitempty"`
}

// minimumEvidence resolves spec.minimumEvidence. Unset is zero, which
// verdict.NodesWithoutEvidence reads as its default; a value below one cannot
// pass the CRD's own validation, and would be read the same way if it did.
func minimumEvidence(v *int32) int {
	if v == nil {
		return 0
	}
	return int(*v)
}

// variantSummary is what the profile ASKED FOR versus what the plan holds.
//
// Reported because the arithmetic is invisible in the profile: one entry with
// four precision variants is four executions, and across eight nodes at a
// concurrency cap of one it is thirty-two sequential ones. The usual way to
// discover that is to wait for it.
type variantSummary struct {
	// Entries is how many tests the profile lists.
	Entries int
	// Executions is how many the plan holds after expansion.
	Executions int
	// Expanded names the entries that became more than one, and how many.
	Expanded []string
}

func (p *plan) variantSummary() variantSummary {
	sum := variantSummary{Entries: p.ProfileEntries, Executions: len(p.Tests)}
	counts := map[string]int{}
	var order []string
	for _, t := range p.Tests {
		// Keyed on Parent, which expansion recorded. Not on Axes: a variant may
		// legitimately declare none and still be a cell, and not on the name,
		// because splitting it on a hyphen is wrong the moment a test is called
		// "gemm-sweep".
		if t.Parent == "" {
			continue
		}
		if counts[t.Parent] == 0 {
			order = append(order, t.Parent)
		}
		counts[t.Parent]++
	}
	for _, name := range order {
		sum.Expanded = append(sum.Expanded, fmt.Sprintf("%s (%d cells)", name, counts[name]))
	}
	return sum
}

// plannedTest is one execution in the pinned plan.
//
// An ALIAS for pkg/plan.Test, not a copy, and the JSON shape is unchanged — a
// Go alias is the same type, so a run in flight when this landed reads back
// exactly what the older manager wrote. It is aliased rather than renamed
// wholesale because "plannedTest" is what two dozen signatures in this package
// already say, and a rename would bury the actual change (variant expansion
// moving to a package the CLI can reach) under a mechanical diff.
//
// It also absorbed what used to be a SECOND, identical struct here —
// `resolvedTest`, the pre-validation form. The two had the same five fields and
// differed only in which side of buildPlan they sat on, which is a moment in
// time rather than a difference in the thing.
type plannedTest = burninplan.Test

// buildPlan materialises a profile against resolved targets, validating the
// invariants the rest of the controller depends on.
//
// nodeCap is the run's resolved MaxConcurrentNodes. It is validated here even
// though it is read live elsewhere, because a Pair-scope test under a cap of 1
// can never launch, and a run that quietly waits out its deadline to say so is
// a much worse report than one that refuses at start with the reason.
func buildPlan(profile *burninv1alpha1.BurnInProfile, tests []plannedTest, targets []string, nodeCap int, baseline bool) (*plan, error) {
	return buildPlanWithLabels(profile, tests, targets, nil, nodeCap, baseline)
}

// buildPlanWithLabels is buildPlan with the targets' node labels, which only a
// Bipartite pair schedule reads (to split the targets into its two sides).
//
// Pair schedules are expanded FIRST, so every rule below — the unique-name
// check, the topology check, the env and threshold refusals — runs per pair
// unit, exactly as it does per variant cell.
func buildPlanWithLabels(
	profile *burninv1alpha1.BurnInProfile, tests []plannedTest, targets []string,
	labels map[string]map[string]string, nodeCap int, baseline bool,
) (*plan, error) {
	var expanded []plannedTest
	for _, t := range tests {
		units, err := burninplan.ExpandPairSchedule(t, targets, labels)
		if err != nil {
			return nil, err
		}
		expanded = append(expanded, units...)
	}
	tests = expanded
	if err := refuseReservedEnvOverride(tests); err != nil {
		return nil, err
	}
	tests, err := renderModePolicy(profile, tests)
	if err != nil {
		return nil, err
	}
	if err := burninplan.RefuseUnsupportedCapabilities(tests); err != nil {
		return nil, err
	}
	if err := refuseCapabilitiesWithoutRunAsUserZero(tests); err != nil {
		return nil, err
	}
	if err := burninplan.RefuseInvalidSharedMemorySize(tests); err != nil {
		return nil, err
	}
	if err := burninplan.RefuseMemoryLimitBelowSharedMemory(tests); err != nil {
		return nil, err
	}
	// GPU count unknown here, so the 4-GPU basis; the runner rescales on the node.
	if err := burninplan.RefuseDCGMDurationBelowLevel(tests, 0); err != nil {
		return nil, err
	}
	// Host access no runner may have, for objects stored before the CRD's CEL
	// rules existed. See pkg/plan/hostaccess.go.
	if err := burninplan.RefuseUnsafeHostAccess(tests); err != nil {
		return nil, err
	}
	if err := refuseUnsatisfiableThresholds(tests); err != nil {
		return nil, err
	}
	if err := refuseGatedBaseline(tests, baseline); err != nil {
		return nil, err
	}
	if err := burninplan.RefuseMisplacedRedfish(tests); err != nil {
		return nil, err
	}
	if err := refuseUnenforceableOutOfBand(tests); err != nil {
		return nil, err
	}
	if err := burninplan.RefuseMisplacedCycle(tests); err != nil {
		return nil, err
	}
	// DRA claims (#675) that no container uses, or that cannot be allocated
	// once per pod; see pkg/plan/resourceclaims.go and dra.go.
	if err := burninplan.RefuseMalformedResourceClaims(tests); err != nil {
		return nil, err
	}
	if err := refuseUnresolvableCycleProbe(tests); err != nil {
		return nil, err
	}
	if err := burninplan.RefuseMisplacedThermalCycle(tests); err != nil {
		return nil, err
	}
	if err := refuseUnreachableAxes(tests); err != nil {
		return nil, err
	}
	seen := map[string]bool{}
	p := &plan{
		Version:  1,
		Targets:  targets,
		Sinks:    profile.Spec.Sinks,
		FailFast: profile.Spec.FailFast,
		Baseline: baseline,
		// Pinned so a profile edited mid-run cannot move the bar this run's
		// verdict is read against.
		MinimumEvidence: minimumEvidence(profile.Spec.MinimumEvidence),
		// Pinned like everything else here: the advisory it feeds describes the
		// plan this run is executing, not whatever the profile says later.
		ProfileEntries: len(profile.Spec.Tests),
		NodeAgent:      profile.Spec.NodeAgent.DeepCopy(),
	}
	for _, t := range tests {
		// Result identity is (test name, node). A duplicate name would make
		// two different tests share results — the second would never run, and
		// its required flag could be silently overwritten by the first's.
		if seen[t.Name] {
			return nil, fmt.Errorf("profile lists test %q twice — test names are result identity and must be unique", t.Name)
		}
		seen[t.Name] = true
		if err := validateTopology(t, targets, nodeCap); err != nil {
			return nil, err
		}
		if err := validateHostPaths(t); err != nil {
			return nil, err
		}
		if err := validateSoak(t); err != nil {
			return nil, err
		}
		// The CRD refuses this at admission; checked again because a pinned
		// plan may have been built from an object admitted before the field's
		// bounds existed, and a pod deadline must never be sized from it.
		if err := burninplan.ValidateDeadlineGrace(t.Name, &t.Spec); err != nil {
			return nil, err
		}
		p.Tests = append(p.Tests, plannedTest{
			Name: t.Name, Required: t.Required, Spec: withSoakElapsedFloor(t.Spec),
			// COPIED, not shared. The plan is pinned precisely so that editing
			// the profile mid-run changes nothing in flight, and a map handed
			// over by reference would leave a live pointer back into the thing
			// the pinning exists to isolate it from.
			Axes:      copyAxes(t.Axes),
			Parent:    t.Parent,
			PairNodes: append([]string(nil), t.PairNodes...),
			Matrix:    t.Matrix,
			Wave:      t.Wave,
			Rail:      t.Rail,
			Stage:     t.Stage,
			// The manifest read from spec.manifestRef at start; pinned here
			// for the same reason. See manifest.go.
			Manifest:         t.Manifest,
			ManifestsByModel: t.ManifestsByModel,
		})
	}
	return p, nil
}

// pairScheduleLabels reads the targets' node labels, but only when some test's
// pair schedule is Bipartite — the one pattern that splits targets by label. It
// is read ONCE, at start, and the sides it decides are pinned in the plan as
// each pair's endpoints, so relabelling a node mid-run changes nothing.
//
// A target whose Node object does not exist has no labels (and so sits on
// neither side); any other read failure is returned for the caller to retry,
// because a transient apiserver error must not become a permanent refusal.
func (r *BurnInRunReconciler) pairScheduleLabels(
	ctx context.Context, tests []plannedTest, targets []string,
) (map[string]map[string]string, error) {
	need := false
	for _, t := range tests {
		if s := t.Spec.PairSchedule; s != nil && s.Pattern == burninv1alpha1.PairBipartite {
			need = true
		}
	}
	if !need {
		return nil, nil
	}
	out := make(map[string]map[string]string, len(targets))
	for _, name := range targets {
		var node corev1.Node
		err := r.Get(ctx, types.NamespacedName{Name: name}, &node)
		switch {
		case apierrors.IsNotFound(err):
			continue
		case err != nil:
			return nil, fmt.Errorf("read node %q for a bipartite pair schedule: %w", name, err)
		}
		out[name] = node.Labels
	}
	return out, nil
}

// pairMatrixSummaries recomputes status.pairMatrix from the pinned plan and
// the results so far. Pure and idempotent: it is a function of what is already
// recorded, so recomputing it after any settle — or after a restart — gives the
// same answer, and it never feeds back into a verdict.
//
// One summary per matrix, or per (matrix, rail) for RailByRail: a node bad on
// one rail is not bad on the others, and folding the rails together would
// spread one rail's fault across every rail's verdict.
//
// An artifact ref already recorded for a summary is CARRIED OVER, never
// recomputed: the payload is in the ConfigMap, and losing the ref would make it
// unreachable (and would write it again on the next settle).
func pairMatrixSummaries(run *burninv1alpha1.BurnInRun, p *plan) []burninv1alpha1.PairMatrixSummary {
	type key struct{ test, rail string }
	var out []burninv1alpha1.PairMatrixSummary
	index := map[key]int{}
	outcomes := map[key][]burninplan.PairOutcome{}
	minWave, maxWave := map[key]int{}, map[key]int{}
	direction := map[key]bool{}
	for _, t := range p.Tests {
		if t.Matrix == "" {
			continue
		}
		k := key{t.Matrix, t.Rail}
		i, ok := index[k]
		if !ok {
			i = len(out)
			index[k] = i
			s := burninv1alpha1.PairMatrixSummary{Test: t.Matrix, Rail: t.Rail}
			if t.Spec.PairSchedule != nil {
				s.Pattern = t.Spec.PairSchedule.Pattern
			}
			if m, higher, ok := burninplan.MatrixMetric(t.Spec); ok {
				s.Metric, direction[k] = m, higher
			}
			out = append(out, s)
			minWave[k] = t.Wave
		}
		out[i].Pairs++
		if t.Wave > maxWave[k] {
			maxWave[k] = t.Wave
		}
		if t.Wave < minWave[k] {
			minWave[k] = t.Wave
		}
		res := resultFor(run, t.Name, "")
		if res == nil || !res.Phase.IsTerminal() {
			continue
		}
		out[i].Settled++
		o := burninplan.PairOutcome{Server: t.PairNodes[0], Client: t.PairNodes[1], Phase: res.Phase}
		if out[i].Metric != "" {
			o.Value = res.Metrics[out[i].Metric]
		}
		outcomes[k] = append(outcomes[k], o)
	}
	prior := map[key]*burninv1alpha1.ArtifactRef{}
	for _, s := range run.Status.PairMatrix {
		if s.Artifact != nil {
			prior[key{s.Test, s.Rail}] = s.Artifact
		}
	}
	for i := range out {
		k := key{out[i].Test, out[i].Rail}
		out[i].Waves = int32(maxWave[k] - minWave[k] + 1)
		out[i].Nodes, out[i].SuspectNodes, out[i].SuspectLinks = burninplan.FoldPairMatrix(outcomes[k])
		for _, o := range outcomes[k] {
			out[i].Links = append(out[i].Links, burninv1alpha1.PairMatrixLink{
				Server: o.Server, Client: o.Client, Phase: o.Phase, Value: o.Value,
			})
		}
		if out[i].Metric != "" {
			if w, wv, bv, spread, ok := burninplan.WorstLink(out[i].Links, direction[k]); ok {
				out[i].WorstLink = w.Server + "<->" + w.Client
				out[i].WorstValue = burninplan.FormatValue(wv)
				out[i].BestValue = burninplan.FormatValue(bv)
				out[i].SpreadPercent = burninplan.FormatValue(spread)
			}
		}
		out[i].Artifact = prior[k]
	}
	return out
}

// storePairMatrixArtifacts writes the node-by-node matrix of every summary
// whose pairs have ALL settled and which has no artifact yet, and records the
// ref on the summary. Like every artifact, a failure to store it is recorded
// as a dropped ref and never changes a phase.
func (r *BurnInRunReconciler) storePairMatrixArtifacts(ctx context.Context, run *burninv1alpha1.BurnInRun) {
	for i := range run.Status.PairMatrix {
		s := &run.Status.PairMatrix[i]
		if s.Artifact != nil || s.Settled < s.Pairs || s.Pairs == 0 {
			continue
		}
		payload, err := burninplan.MatrixArtifact(*s)
		name := burninplan.MatrixArtifactName(s.Rail)
		a := runner.Artifact{Name: name, MediaType: "application/json"}
		if err != nil {
			a.Dropped = fmt.Sprintf("could not render the matrix: %v", err)
		} else {
			sum := sha256.Sum256([]byte(payload))
			a.Payload, a.SizeBytes, a.Digest = payload, len(payload), "sha256:"+hex.EncodeToString(sum[:])
		}
		refs := r.storeArtifacts(ctx, run, s.Test, "matrix", []runner.Artifact{a})
		if len(refs) == 1 {
			s.Artifact = &refs[0]
		}
	}
}

// validateTopology enforces what a multi-node test needs from the run.
//
// Every rule refuses at START rather than mid-flight, and every one produces an
// Error naming what was actually found. A Pair or Group test that ran against
// the wrong topology would not fail — it would produce a plausible-looking
// number for a link or a collective nobody asked about, which is the one outcome
// worse than no number.
func validateTopology(t plannedTest, targets []string, nodeCap int) error {
	switch t.Spec.Scope {
	case burninv1alpha1.ScopePair:
		return validatePairTopology(t, targets, nodeCap)
	case burninv1alpha1.ScopeGroup:
		return validateGroupTopology(t, targets, nodeCap)
	}
	return nil
}

// validateGroupTopology enforces what a Group-scope test needs from the run.
//
// A Group runs on EVERY target, one rank each, so there is no target-count rule
// beyond needing enough nodes to be a collective at all — and there is no
// upper bound, because the target list IS the group. What there is instead is
// the interlock, which bites much harder here than at Pair scope: a group holds
// all N of its nodes for its whole duration, so it needs N of the cap's slots,
// and at any smaller cap it can never start.
func validateGroupTopology(t plannedTest, targets []string, nodeCap int) error {
	if len(targets) < 2 {
		return fmt.Errorf(
			"test %q is Group scope and needs at least two target nodes, but this run's target resolved to %d (%v) — "+
				"a collective has no meaning with fewer; name more nodes in spec.target.nodeNames, or use a nodeSelector "+
				"that matches them",
			t.Name, len(targets), targets)
	}
	if dup := firstDuplicate(targets); dup != "" {
		return fmt.Errorf(
			"test %q is Group scope but node %q appears in the target list more than once — every rank must be a "+
				"DISTINCT node, or two ranks would contend for the same hardware and the collective would measure "+
				"that contention instead of the fabric",
			t.Name, dup)
	}
	// NO SHIPPED RUNNER IMAGE SPEAKS THE GROUP CONTRACT YET (#118), and a Group
	// test that falls back to a default image does not fail — it SKIPS, which is
	// the worst available outcome.
	//
	// Every fabric runner this project publishes branches on BURNIN_ROLE and
	// treats its absence as "this is a Node-scope run, and a link test with one
	// node has no meaning": exit 2, with a declared _SKIP marker. At Group scope
	// the operator sets BURNIN_RANK/BURNIN_NRANKS and deliberately NOT
	// BURNIN_ROLE, so all three runners take that branch. The result is recorded
	// as Skip — "acceptance does not apply to this hardware" — and the run
	// settles Passed around a collective that never ran.
	//
	// Newer images can and will refuse honestly, but they cannot help here:
	// published tags are IMMUTABLE, so every v0.3.0 image already in the field
	// will behave this way forever. The only thing that protects a fleet running
	// those is the operator declining to dispatch them, which is what this does.
	//
	// It refuses ONLY the default. An explicit spec.runner.image is the author
	// saying they have a runner that speaks the contract, and this operator has
	// no business second-guessing that — it is also the documented way to run
	// Group scope today.
	if (t.Spec.Runner == nil || t.Spec.Runner.Image == "") && !groupCapableKinds[t.Spec.Kind] {
		return fmt.Errorf(
			"test %q is Group scope and names no spec.runner.image, so it would fall back to the "+
				"default image for kind %q — and that image does not speak the Group rendezvous "+
				"contract (issue #118). It branches on BURNIN_ROLE, which is deliberately unset at "+
				"Group scope, and reads its absence as a Node-scope run: it would exit 2 with a skip "+
				"marker, this run would record \"acceptance does not apply to this hardware\", and it "+
				"would settle Passed around a collective that never executed. Set spec.runner.image "+
				"to a runner that reads BURNIN_RANK, BURNIN_NRANKS and BURNIN_ROOT_HOST — or use "+
				"kind %q, whose shipped runner does",
			t.Name, t.Spec.Kind, burninv1alpha1.KindNCCL)
	}
	if nodeCap < len(targets) {
		return fmt.Errorf(
			"test %q is Group scope across %d nodes but spec.maxConcurrentNodes is %d — a group is one indivisible "+
				"unit of load that holds EVERY one of its nodes for the whole test, so it needs %d of the cap's slots "+
				"and can never start at %d; set spec.maxConcurrentNodes to at least %d, having checked that %d nodes "+
				"at full load is within the room's power and cooling headroom",
			t.Name, len(targets), nodeCap, len(targets), nodeCap, len(targets), len(targets))
	}
	return nil
}

// groupCapableKinds are the kinds whose SHIPPED runner image speaks the Group
// rendezvous — BURNIN_RANK, BURNIN_NRANKS, BURNIN_ROOT_HOST — rather than
// branching on BURNIN_ROLE and reading its absence as a Node-scope run.
//
// It is a property of the IMAGE and not of the kind, which is why this list is
// short and why adding to it is a claim rather than bookkeeping. Every other
// published fabric runner refuses Group scope outright, and correctly: a
// point-to-point RDMA write and a GPUDirect peer-memory check are measurements
// of a LINK, and have no N-rank form to implement.
//
// THE ENTRY IS ONLY TRUE FROM THE RELEASE THAT SHIPS IT. Published tags are
// immutable, so a profile pinning an older nccl image gets the old behaviour —
// exit 2 with a skip marker, a collective certified as inapplicable. That is the
// case an explicit spec.runner.image exists for, and the reason this check
// refuses the DEFAULT rather than every unpinned test: the default moves with
// the operator, and the operator and its default images ship together.
var groupCapableKinds = map[burninv1alpha1.TestKind]bool{
	burninv1alpha1.KindNCCL: true,
	// runners/hpl-mxp and runners/hpl-mxp-rocm both speak the Group contract
	// (#684). The kind has no default image yet, so this entry changes nothing
	// until one is published: a Group test of this kind must name
	// spec.runner.image (or imagesByVendor) either way.
	burninv1alpha1.KindHPLMxP: true,
	// The start barrier (rack_barrier.h, in both power-swing images, used by
	// pulse mode and the soak swing in each) reads BURNIN_RANK, BURNIN_NRANKS and
	// BURNIN_ROOT_HOST. power-swing has no
	// published default image yet, so today this only stops the plan-time
	// refusal from naming the wrong fix; rackpulse.go is what gates the run.
	burninv1alpha1.KindPowerSwing: true,
}

// firstDuplicate returns the first node name that appears twice, or "".
func firstDuplicate(targets []string) string {
	seen := map[string]bool{}
	for _, n := range targets {
		if seen[n] {
			return n
		}
		seen[n] = true
	}
	return ""
}

// validatePairTopology enforces what a Pair-scope test needs from the run.
func validatePairTopology(t plannedTest, targets []string, nodeCap int) error {
	if t.Spec.Scope != burninv1alpha1.ScopePair {
		return nil
	}
	if t.Matrix != "" {
		// One pair of a PairSchedule: its endpoints were chosen by the schedule
		// from the targets, not by the target count, so only the per-pair rules
		// apply. pkg/plan already refused duplicate targets.
		if len(t.PairNodes) != 2 || t.PairNodes[0] == t.PairNodes[1] {
			return fmt.Errorf("test %q is one pair of %q but its pinned endpoints are %v — a pair needs two DISTINCT nodes",
				t.Name, t.Matrix, t.PairNodes)
		}
		targets = t.PairNodes
		// THE RAIL IS A PROPERTY OF THE IMAGE, the same argument as
		// groupCapableKinds. Every shipped fabric runner picks the port that
		// carries the route to its peer and never reads BURNIN_VARIANT_RAIL,
		// so a RailByRail test on a default image would measure ONE port N
		// times and report it under N rail labels — a confident wrong answer
		// per rail. An explicit image is the author saying theirs reads it.
		if t.Rail != "" && (t.Spec.Runner == nil || t.Spec.Runner.Image == "") {
			return fmt.Errorf(
				"test %q is a RailByRail pair schedule and names no spec.runner.image, so it would fall back to "+
					"the default image for kind %q — which selects its device from the route to the peer and "+
					"never reads %s. Every rail would measure the same port and be reported under a different "+
					"rail label. Set spec.runner.image to a runner that selects the device for the rail it is given",
				t.Matrix, t.Spec.Kind, burninplan.VariantEnvName(burninplan.RailAxis))
		}
	} else if t.Spec.PairSchedule != nil {
		// Unreachable through buildPlan, which expands every schedule first;
		// kept so a caller that skipped expansion is refused, not run as one pair.
		return fmt.Errorf("test %q carries a pairSchedule that was never expanded", t.Name)
	}
	if len(targets) != 2 {
		return fmt.Errorf(
			"test %q is Pair scope and needs exactly two target nodes, but this run's target resolved to %d (%v) — "+
				"a point-to-point fabric test measures the link between two endpoints and has no meaning with %d; "+
				"name exactly two nodes in spec.target.nodeNames, or use a nodeSelector that matches exactly two — "+
				"or set spec.pairSchedule to measure a set of pairs over all of them",
			t.Name, len(targets), targets, len(targets))
	}
	if targets[0] == targets[1] {
		return fmt.Errorf(
			"test %q is Pair scope but both target nodes are %q — a link test needs two DISTINCT endpoints; "+
				"a node paired with itself would measure a loopback, not the fabric",
			t.Name, targets[0])
	}
	if nodeCap < 2 {
		return fmt.Errorf(
			"test %q is Pair scope but spec.maxConcurrentNodes is %d — a pair is one indivisible unit of load that "+
				"holds BOTH of its nodes for the whole test, so it needs two of the cap's slots and can never start at %d; "+
				"set spec.maxConcurrentNodes to at least 2, having checked that two nodes at full load is within the "+
				"room's power and cooling headroom",
			t.Name, nodeCap, nodeCap)
	}
	return nil
}

// validateHostPaths refuses a host mount that would produce a pod the apiserver
// rejects.
//
// The CRD already enforces most of this — MountPath is the list's map key, and
// both paths carry an absolute-path pattern — so on a real cluster this is a
// backstop. It matters anyway because the failure it prevents has no other exit:
// an invalid pod spec is rejected on Create, the reconcile returns an error, and
// the run retries the same rejection forever while holding a cordon. Refusing at
// START instead turns that into one legible sentence at run start, which is the
// same trade validatePairTopology makes.
// refuseReservedEnvOverride rejects a profile whose spec.runner.env sets a
// name the contract itself owns (#404).
//
// pkg/localrun already refused these — it silently drops the override,
// letting the contract's own value win, so a bare-metal run behaves as if the
// override were never written. This operator did not refuse them at all:
// podForTest builds the injected variables first and appends spec.runner.env
// last, and the kubelet takes the last duplicate, so a profile could set
// BURNIN_ROLE on a Pair server and make it speak the client's half of the
// rendezvous, or set BURNIN_RESOURCE_LIMITS and tell a multi-device runner it
// owns a board it was never handed — exactly the spoof that variable exists
// to prevent (docs/dev/multi-device.md). Refusing here, before a node is
// cordoned, closes the two dispatchers' disagreement about which profiles are
// legal — the class of divergence pkg/localrun's own "mirrors podForTest"
// comment exists to prevent — the same way, and at the same severity, as an
// unsatisfiable threshold.
//
// `tests` is already variant-expanded by the time buildPlan sees it, so this
// covers a variant's own env (which REPLACES the parent's, per the variants
// design) the same as a base test's.
func refuseReservedEnvOverride(tests []plannedTest) error {
	var bad []string
	for _, t := range tests {
		if t.Spec.Runner == nil {
			continue
		}
		for _, e := range t.Spec.Runner.Env {
			if _, reserved := contract.ReservedEnv[e.Name]; reserved {
				bad = append(bad, fmt.Sprintf("test %q sets %s", t.Name, e.Name))
			}
		}
	}
	if len(bad) == 0 {
		return nil
	}
	shown := bad
	if len(shown) > maxAdvisedThresholds {
		shown = append(append([]string{}, bad[:maxAdvisedThresholds]...),
			fmt.Sprintf("and %d more", len(bad)-maxAdvisedThresholds))
	}
	return fmt.Errorf(
		"this profile's spec.runner.env sets %d variable(s) this operator itself injects, so the run is refused "+
			"before any node is touched — a profile that could override one of these could make a Pair server "+
			"speak the client's half of the rendezvous, or tell a multi-device runner it owns a board it was "+
			"never handed: %s",
		len(bad), strings.Join(shown, "; "))
}

// refuseCapabilitiesWithoutRunAsUserZero is pkg/plan's, shared with `burnin run`.
func refuseCapabilitiesWithoutRunAsUserZero(tests []plannedTest) error {
	return burninplan.RefuseCapabilitiesWithoutRunAsUserZero(tests)
}

func validateHostPaths(t plannedTest) error {
	if t.Spec.Runner == nil {
		return nil
	}
	byMountPath := map[string]bool{}
	for _, m := range t.Spec.Runner.HostPaths {
		switch {
		case m.Path == "" || m.MountPath == "":
			return fmt.Errorf(
				"test %q declares a host mount with an empty path (host %q -> container %q) — "+
					"both ends of a host mount have to be written down before this operator will grant it",
				t.Name, m.Path, m.MountPath)
		case !strings.HasPrefix(m.Path, "/") || !strings.HasPrefix(m.MountPath, "/"):
			return fmt.Errorf(
				"test %q declares a host mount with a relative path (host %q -> container %q) — "+
					"both must be absolute; a relative host path names nothing in particular on a node",
				t.Name, m.Path, m.MountPath)
		case byMountPath[m.MountPath]:
			return fmt.Errorf(
				"test %q declares two host mounts at container path %q — a duplicate mount point is an invalid "+
					"pod spec, so every attempt would be refused by the apiserver while the run held the node",
				t.Name, m.MountPath)
		}
		byMountPath[m.MountPath] = true
	}
	return nil
}

// ─── The threshold linter's surface ───────────────────────────────────────────
//
// pkg/verdict.ValidateThresholds has existed since the epsilon question was
// settled, and the answer to that question — no tolerance, the guidance is
// delivered at authoring time instead — rests on an author actually being
// warned. Until this ran, nothing called it. The two severities land in
// different places here, and the split is the point:
//
//   - MALFORMED refuses the run, as a config Error, before a node is cordoned.
//     A threshold that cannot be evaluated at all fails closed on every node
//     forever, and a fleet-wide permanent failure reported as a hardware verdict
//     is the exact confusion `Error` is kept distinct from `Fail` to prevent. It
//     is a broken profile; the honest phase is the one that says our input was
//     wrong, not the one that says the hardware was.
//   - UNSOUND records a condition and runs anyway. It is a suspicion, not a
//     proof — the gate evaluates, and it may well be doing what its author
//     wanted. Refusing on suspicion would let this operator veto profiles it
//     merely does not understand, which is a worse failure than a noisy note.

// maxAdvisedThresholds bounds how many gates a report about thresholds spells
// out — the refusal and the condition both. The count is always exact even when
// the details are elided: a profile gating forty metrics must not produce a
// status write the apiserver refuses, and a truncated list that lied about how
// much it truncated would be worse than no list.
const maxAdvisedThresholds = 5

// refuseUnsatisfiableThresholds rejects a profile carrying a gate that no run
// could satisfy.
//
// It reports EVERY malformed threshold across every test rather than the first,
// because the caller is about to be told to go and fix a file: rediscovering the
// second typo on the next run costs another cordon, another schedule, and
// another wait.
func refuseUnsatisfiableThresholds(tests []plannedTest) error {
	var bad []string
	for _, t := range tests {
		for _, p := range verdict.ValidateThresholdsForKind(t.Spec.Kind, t.Spec.Thresholds) {
			if p.Severity != verdict.SeverityMalformed {
				continue
			}
			bad = append(bad, fmt.Sprintf("test %q %s", t.Name, p.Error()))
		}
	}
	if len(bad) == 0 {
		return nil
	}
	shown := bad
	if len(bad) > maxAdvisedThresholds {
		shown = append(append([]string{}, bad[:maxAdvisedThresholds]...),
			fmt.Sprintf("and %d more", len(bad)-maxAdvisedThresholds))
	}
	return fmt.Errorf(
		"this profile carries %d threshold(s) that can never be satisfied, so the run is refused before any node is touched — "+
			"every one of them would otherwise fail on every node, forever, and be reported in the same shape as a hardware "+
			"verdict: %s",
		len(bad), strings.Join(shown, "; "))
}

// thresholdAdvice is one unsound gate, carrying the test it was found in so an
// operator reading a run's status knows which file to open.
type thresholdAdvice struct {
	test    string
	problem verdict.Problem
}

// unsoundThresholds lints the PINNED plan.
//
// Pinned, not the live profile, for the same reason everything else downstream
// reads the plan: the advisory has to describe the thresholds that actually
// decided this run's verdict. It is also what lets the answer be recomputed
// identically on the recovery path, after a crash between pinning the plan and
// writing the run's status.
func (p *plan) unsoundThresholds() []thresholdAdvice {
	var out []thresholdAdvice
	for _, t := range p.Tests {
		for _, problem := range verdict.ValidateThresholdsForKind(t.Spec.Kind, t.Spec.Thresholds) {
			if problem.Severity != verdict.SeverityUnsound {
				continue
			}
			out = append(out, thresholdAdvice{test: t.Name, problem: problem})
		}
	}
	return out
}

// summariseThresholdAdvice renders the condition message.
func summariseThresholdAdvice(advice []thresholdAdvice) string {
	shown := advice
	if len(shown) > maxAdvisedThresholds {
		shown = shown[:maxAdvisedThresholds]
	}
	parts := make([]string, 0, len(shown)+1)
	for _, a := range shown {
		parts = append(parts, fmt.Sprintf("test %q %s", a.test, a.problem.Error()))
	}
	if elided := len(advice) - len(shown); elided > 0 {
		parts = append(parts, fmt.Sprintf("and %d more", elided))
	}

	gates := "gates"
	if len(advice) == 1 {
		gates = "gate"
	}
	return fmt.Sprintf(
		"%d %s evaluate but may not mean what they say; the run proceeds and these do not affect its verdict: %s",
		len(advice), gates, strings.Join(parts, "; "))
}

// maxDecompressedPlanBytes caps what a compressed annotation may expand to.
//
// maxPlanBytes bounds the STORED bytes, which is the real annotation budget.
// This bounds the other end: gzip expands, and a malformed or hostile annotation
// that decompresses without bound would take the manager down for every run in
// the cluster, not just the one that carries it. 4 MiB is far above any real
// plan — a hundred variants of a large spec is a few hundred KiB — and far below
// anything that matters to a process.
const maxDecompressedPlanBytes = 4 * 1024 * 1024

// pinPlan serialises the plan into the run's annotations (caller persists).
//
// # Why this may compress
//
// The pinned plan is what makes a run hermetic: it is written in the same write
// that adds the finalizer, and everything afterwards reads the pinned copy, so
// editing a BurnInTest mid-run cannot change what an in-flight attempt does.
// That property is load-bearing and is not traded away here.
//
// It is also a full copy of every test's spec, in an annotation sharing a 256
// KiB budget with the run's own churn. Variant expansion multiplies that by the
// number of cells, and the copies are NEARLY IDENTICAL — which is exactly the
// input a compressor is best at, and why compression is the right first answer
// rather than a delta format.
//
// A small plan is still written raw, so `kubectl get -o yaml` shows something a
// human can read. Only a plan that would not otherwise fit is compressed.
func pinPlan(run *burninv1alpha1.BurnInRun, p *plan) error {
	raw, err := json.Marshal(p)
	if err != nil {
		return fmt.Errorf("marshal plan: %w", err)
	}

	stored := string(raw)
	if len(raw) > maxPlanBytes {
		packed, err := compressPlan(raw)
		if err != nil {
			return fmt.Errorf("compress plan: %w", err)
		}
		if len(packed) > maxPlanBytes {
			return fmt.Errorf(
				"resolved plan is %d bytes and %d compressed, over the %d limit — split the "+
					"profile, or reduce the number of variants", len(raw), len(packed), maxPlanBytes)
		}
		stored = packed
	}

	if run.Annotations == nil {
		run.Annotations = map[string]string{}
	}
	run.Annotations[planAnnotation()] = stored
	// Pinned in the same write as the plan, before any pod exists, so every
	// pod this run ever creates is named under one scheme. See
	// podNameSchemeAnnotation().
	run.Annotations[podNameSchemeAnnotation()] = podNameSchemeWide
	run.Status.Estimate = estimateFor(run, p)
	return nil
}

// nodePowerAnnotation optionally gives an average per-node draw in watts, which
// adds an energy figure to status.estimate.
func nodePowerAnnotation() string { return identity.Key("node-power-watts") }

// maxEstimateTests bounds status.estimate.tests; a plan with more cells is
// summarised by its totals alone.
const maxEstimateTests = 16

// estimateFor computes status.estimate from the plan being pinned. It returns
// nil rather than failing the run when the arithmetic cannot be done: an
// estimate is advice, and must never be a reason a run does not start.
func estimateFor(run *burninv1alpha1.BurnInRun, p *plan) *burninv1alpha1.RunEstimate {
	watts, _ := strconv.ParseFloat(run.Annotations[nodePowerAnnotation()], 64)
	if watts < 0 {
		watts = 0
	}
	e, err := burninplan.EstimateRun(burninplan.EstimateInput{
		Tests: p.Tests, Targets: len(p.Targets), TargetNames: p.Targets,
		MaxConcurrentNodes: maxConcurrentNodes(run), RetryOnErrorLimit: int(retryOnErrorLimit(run)),
		NodePowerWatts: watts,
	})
	if err != nil {
		return nil
	}
	out := &burninv1alpha1.RunEstimate{
		TotalSeconds:     int64(e.Wall.Seconds()),
		WorstCaseSeconds: int64(e.WorstWall.Seconds()),
		NodeHours:        strconv.FormatFloat(e.NodeHours, 'f', 1, 64),
	}
	if watts > 0 {
		out.EnergyKWh = strconv.FormatFloat(e.KWh, 'f', 1, 64)
	}
	if len(e.Tests) <= maxEstimateTests {
		for _, t := range e.Tests {
			out.Tests = append(out.Tests, burninv1alpha1.TestEstimate{
				Name: t.Name, Waves: int32(t.Waves), Seconds: int64(t.Wall.Seconds()),
			})
		}
	}
	return out
}

// loadPlan reads the pinned plan. Absent means the run has not started.
//
// The format is SNIFFED rather than versioned, and deliberately: a value
// starting with '{' is raw JSON and is parsed exactly as it always was, so a run
// pinned by an older controller and reconciled by this one is read correctly
// with no migration and no flag day.
//
// The reverse direction does not work, and that is the right way round to fail:
// a run pinned by THIS controller and then reconciled by an OLDER one gets a
// JSON parse error, which finalizes the run as Error rather than misreading the
// plan. A downgrade hazard worth writing down, not a silent one.
func loadPlan(run *burninv1alpha1.BurnInRun) (*plan, bool, error) {
	raw, ok := run.Annotations[planAnnotation()]
	if !ok {
		return nil, false, nil
	}

	data := []byte(raw)
	if !isRawJSONPlan(raw) {
		var err error
		data, err = decompressPlan(raw)
		if err != nil {
			return nil, true, fmt.Errorf("pinned plan does not decode: %w", err)
		}
	}

	var p plan
	if err := json.Unmarshal(data, &p); err != nil {
		return nil, true, fmt.Errorf("pinned plan does not decode: %w", err)
	}
	if p.Version != 1 {
		return nil, true, fmt.Errorf("pinned plan has unknown version %d", p.Version)
	}
	return &p, true, nil
}

// pinnedPlanKey carries the plan a reconcile has already decoded, so the
// readers further down the same pass — envelope building, chiefly — do not
// decompress and parse it again (issue #636). See contextWithPlan.
type pinnedPlanKey struct{}

type pinnedPlanMemo struct {
	raw string
	p   *plan
}

// contextWithPlan records p as the decoding of run's pinned plan annotation.
//
// It is keyed by the annotation's TEXT, not by the run: a plan is pinned once
// and never rewritten, but a reader handed some other run, or this run after
// a re-read that somehow changed it, gets a fresh decode rather than this one.
func contextWithPlan(ctx context.Context, run *burninv1alpha1.BurnInRun, p *plan) context.Context {
	raw, ok := run.Annotations[planAnnotation()]
	if !ok || p == nil {
		return ctx
	}
	return context.WithValue(ctx, pinnedPlanKey{}, pinnedPlanMemo{raw: raw, p: p})
}

// pinnedPlanFor is the run's pinned plan, or nil when it has none that
// decodes. Callers that only READ the plan use it; it never returns a plan
// whose decoding failed.
func pinnedPlanFor(ctx context.Context, run *burninv1alpha1.BurnInRun) *plan {
	raw, ok := run.Annotations[planAnnotation()]
	if !ok {
		return nil
	}
	if m, ok := ctx.Value(pinnedPlanKey{}).(pinnedPlanMemo); ok && m.raw == raw {
		return m.p
	}
	p, pinned, err := loadPlan(run)
	if err != nil || !pinned {
		return nil
	}
	return p
}

// isRawJSONPlan is the format sniff: legacy plans are a JSON object, and the
// compressed form is base64, which never begins with '{'.
func isRawJSONPlan(s string) bool {
	return strings.HasPrefix(strings.TrimLeft(s, " \t\r\n"), "{")
}

func compressPlan(raw []byte) (string, error) {
	var buf bytes.Buffer
	// BestCompression, not Default: this runs once per run, and the byte it
	// saves is a byte of a hard annotation budget.
	zw, err := gzip.NewWriterLevel(&buf, gzip.BestCompression)
	if err != nil {
		return "", err
	}
	if _, err := zw.Write(raw); err != nil {
		return "", err
	}
	if err := zw.Close(); err != nil {
		return "", err
	}
	return base64.StdEncoding.EncodeToString(buf.Bytes()), nil
}

func decompressPlan(s string) ([]byte, error) {
	packed, err := base64.StdEncoding.DecodeString(strings.TrimSpace(s))
	if err != nil {
		return nil, fmt.Errorf("not raw JSON and not base64: %w", err)
	}
	zr, err := gzip.NewReader(bytes.NewReader(packed))
	if err != nil {
		return nil, fmt.Errorf("not gzip: %w", err)
	}
	defer func() { _ = zr.Close() }()

	// LimitReader with ONE byte of headroom, so exceeding the cap is detectable
	// rather than silently truncating a plan into something that parses.
	out, err := io.ReadAll(io.LimitReader(zr, maxDecompressedPlanBytes+1))
	if err != nil {
		return nil, err
	}
	if len(out) > maxDecompressedPlanBytes {
		return nil, fmt.Errorf(
			"decompresses to more than %d bytes; refusing to expand it further",
			maxDecompressedPlanBytes)
	}
	return out, nil
}

// requiredByPlan maps test name to its pinned required flag.
func (p *plan) requiredByName() map[string]bool {
	m := make(map[string]bool, len(p.Tests))
	for _, t := range p.Tests {
		m[t.Name] = t.Required
	}
	if p.FaultWatch != nil {
		m[p.FaultWatch.Name] = p.FaultWatch.Required
	}
	return m
}

// checkpointInterval is the run-level checkpoint cadence: the shortest positive
// interval any pinned test asks for, or zero when none does.
//
// One cadence for the whole run, rather than one per test, because a checkpoint
// delivery is a CUMULATIVE snapshot of the run — it carries every result
// recorded so far, not just the test that happened to be due. Taking the
// shortest interval means the test with the tightest evidence requirement gets
// the resolution it asked for, and every other test is merely sampled more
// often than it demanded, which costs a log read and can never lose data.
//
// It reads from the PINNED plan, so the cadence a run checkpoints at cannot be
// changed underneath it by editing a BurnInTest mid-flight.
func (p *plan) checkpointInterval() time.Duration {
	var out time.Duration
	for i := range p.Tests {
		d := checkpointInterval(&p.Tests[i].Spec)
		if d > 0 && (out == 0 || d < out) {
			out = d
		}
	}
	return out
}

// ─── Resolved knobs ───────────────────────────────────────────────────────────
//
// Each of these re-applies the default declared by the CRD's kubebuilder
// marker. The reconciler must not assume apiserver defaulting has happened: an
// object created before the field existed, or one built directly in a test,
// still has to be executed under the policy the field documentation promises.
// For MaxConcurrentNodes in particular, a nil that fell through as "no cap"
// would turn the facility interlock off exactly where it is least visible.

// repeatsRequired is how many passing executions a test owes on each node.
func repeatsRequired(spec *burninv1alpha1.BurnInTestSpec) int32 {
	if spec.RepeatCount == nil || *spec.RepeatCount < 1 {
		return 1
	}
	return *spec.RepeatCount
}

// checkpointInterval is how often one test publishes its in-progress metrics.
// Zero disables checkpointing for that test.
func checkpointInterval(spec *burninv1alpha1.BurnInTestSpec) time.Duration {
	if spec.CheckpointIntervalSeconds == nil || *spec.CheckpointIntervalSeconds <= 0 {
		return 0
	}
	return time.Duration(*spec.CheckpointIntervalSeconds) * time.Second
}

// maxConcurrentNodes is the facility power/cooling interlock: how many nodes
// this run may hold under test load at once.
//
// It is read LIVE from the run's spec on every pass, and deliberately not
// pinned into the plan the way the profile is. The plan is pinned so that a
// verdict describes a fixed set of tests against a fixed set of nodes; this is
// not part of that description, it is a standing instruction about the room. An
// operator lowering it during a power event needs it to take effect on the next
// node the run would have started, not on the next run.
//
// It never widens on its own: a nil or out-of-range value is 1. And it never
// widens past the ceiling a BurnInPolicy admitted the run under: that ceiling
// lives in status, which the run's author cannot write, so raising the spec
// after admission cannot defeat the namespace ceiling or the facility count
// that admission made against it. Lowering it still works live.
func maxConcurrentNodes(run *burninv1alpha1.BurnInRun) int {
	n := 1
	if run.Spec.MaxConcurrentNodes != nil && *run.Spec.MaxConcurrentNodes >= 1 {
		n = int(*run.Spec.MaxConcurrentNodes)
	}
	if c := run.Status.AdmittedCeilings; c != nil && c.MaxConcurrentNodes != nil && *c.MaxConcurrentNodes >= 1 &&
		int(*c.MaxConcurrentNodes) < n {
		n = int(*c.MaxConcurrentNodes)
	}
	return n
}

// retryOnErrorLimit is how many extra attempts an ERRORED execution gets.
//
// Read live for the same reason as the cap, and floored at zero. It is applied
// only ever to the Error phase; see completeAttempt, which is where the rule
// that a Failed attempt is never re-run actually lives.
func retryOnErrorLimit(run *burninv1alpha1.BurnInRun) int32 {
	if run.Spec.RetryOnErrorLimit == nil || *run.Spec.RetryOnErrorLimit < 0 {
		return 0
	}
	return *run.Spec.RetryOnErrorLimit
}

// runDeadline is the whole-run time bound, measured from status.startedAt.
// Zero means unbounded.
//
// An explicit spec.deadlineSeconds wins, and an explicit 0 is the opt-out. When
// it is unset the bound is the default pinned into status at start (see
// pinEffectiveDeadline); a run that began before that existed has none. A
// BurnInPolicy ceiling recorded at admission bounds it either way, for the same
// reason it bounds maxConcurrentNodes, and supplies the deadline when there is
// none.
func runDeadline(run *burninv1alpha1.BurnInRun) time.Duration {
	var d time.Duration
	switch {
	case run.Spec.DeadlineSeconds != nil:
		if *run.Spec.DeadlineSeconds > 0 {
			d = time.Duration(*run.Spec.DeadlineSeconds) * time.Second
		}
	case run.Status.EffectiveDeadlineSeconds != nil && *run.Status.EffectiveDeadlineSeconds > 0:
		d = time.Duration(*run.Status.EffectiveDeadlineSeconds) * time.Second
	}
	if c := run.Status.AdmittedCeilings; c != nil && c.DeadlineSeconds != nil && *c.DeadlineSeconds > 0 {
		ceiling := time.Duration(*c.DeadlineSeconds) * time.Second
		if d == 0 || ceiling < d {
			d = ceiling
		}
	}
	return d
}

// isBaseline reports whether this run measures rather than certifies. Read from
// the spec at start and then PINNED into the plan, because it is part of what a
// verdict means and must not change under a run that is already executing.
func isBaseline(run *burninv1alpha1.BurnInRun) bool {
	return run.Spec.Baseline != nil && *run.Spec.Baseline
}

// suspended reports whether the run is paused. A suspended run launches nothing
// new, reaches no terminal phase, and produces no verdict.
func suspended(run *burninv1alpha1.BurnInRun) bool {
	return run.Spec.Suspend != nil && *run.Spec.Suspend
}

// cancelRequested reports whether spec.cancel is set.
func cancelRequested(run *burninv1alpha1.BurnInRun) bool {
	return run.Spec.Cancel != nil && *run.Spec.Cancel
}

// refuseGatedBaseline rejects a baseline run whose profile carries a threshold.
//
// A REFUSAL AND NOT A SUPPRESSION, and the distinction is the whole point. Making
// spec.baseline suppress thresholds would turn it into a threshold-laundering
// switch: a way to convert a failing acceptance run into a passing measurement
// run by flipping a boolean, after the fact, with the profile unchanged. This
// operator's premise is that a verdict cannot be edited into existence, and a
// flag that can do it is worse than no flag.
//
// So the two are kept mutually exclusive at the point where it costs nothing —
// before a node is cordoned — and the error names the test, because "your
// profile has gates somewhere" is not actionable on a twelve-test suite.
func refuseGatedBaseline(tests []plannedTest, baseline bool) error {
	if !baseline {
		return nil
	}
	var gated []string
	for _, t := range tests {
		if len(t.Spec.Thresholds) > 0 {
			gated = append(gated, fmt.Sprintf("%q (%d threshold(s))", t.Name, len(t.Spec.Thresholds)))
		}
	}
	if len(gated) == 0 {
		return nil
	}
	shown := gated
	if len(shown) > maxAdvisedThresholds {
		shown = append(append([]string{}, gated[:maxAdvisedThresholds]...),
			fmt.Sprintf("and %d more", len(gated)-maxAdvisedThresholds))
	}
	return fmt.Errorf(
		"this run is marked spec.baseline but its profile carries thresholds on %d test(s): %s. "+
			"A baseline MEASURES and an acceptance run CERTIFIES, and the flag does not suppress "+
			"gates — that would be a way to turn a failing run into a passing one by editing a "+
			"boolean. Either clear spec.baseline and let the gates decide, or point this run at a "+
			"thresholdless profile",
		len(gated), strings.Join(shown, "; "))
}

// refuseUnreachableAxes is pkg/plan's, so cmd/burnin refuses the same axis this
// operator refuses rather than accepting a plan the cluster would reject. The
// full reasoning is in that package; the short version is that an axis which
// cannot become an environment variable would run the cell's DEFAULT
// configuration while the run reported it under a distinct label (#296) — a
// confident wrong answer dressed as evidence.
func refuseUnreachableAxes(tests []plannedTest) error { return burninplan.RefuseUnreachableAxes(tests) }

// ─── Accelerator modes ────────────────────────────────────────────────────────

// profileModePolicy is the profile's spec.acceleratorModes as a policy. Unset
// is the whole-device default.
func profileModePolicy(profile *burninv1alpha1.BurnInProfile) (contract.AcceleratorModePolicy, error) {
	p := contract.DefaultAcceleratorModePolicy()
	if profile == nil || profile.Spec.AcceleratorModes == nil {
		return p, nil
	}
	m := profile.Spec.AcceleratorModes
	var err error
	for _, dim := range []struct {
		name string
		vals []string
	}{
		{contract.ModeDimensionMIG, m.MIG},
		{contract.ModeDimensionCC, m.CC},
		{contract.ModeDimensionVirtualization, m.Virtualization},
		{contract.ModeDimensionComputePartition, m.ComputePartition},
		{contract.ModeDimensionMemoryPartition, m.MemoryPartition},
	} {
		if p, err = p.WithDimension(dim.name, dim.vals); err != nil {
			return nil, fmt.Errorf("profile %q spec.acceleratorModes: %w", profile.Name, err)
		}
	}
	return p, nil
}

// renderModePolicy puts the profile's policy into every host-health test as
// BURNIN_ACCELERATOR_MODES, so the runner judges against the SAME declaration
// the run checked at start.
//
// A test that sets the variable itself must say exactly what the profile says.
// Two declarations that disagree would let the plan-time check and the runner
// certify a node under different rules, and which one a reader trusts would be
// a matter of which they looked at first.
func renderModePolicy(profile *burninv1alpha1.BurnInProfile, tests []plannedTest) ([]plannedTest, error) {
	policy, err := profileModePolicy(profile)
	if err != nil {
		return nil, err
	}
	want := policy.Render()
	out := make([]plannedTest, 0, len(tests))
	for _, t := range tests {
		if t.Spec.Kind != burninv1alpha1.KindHostHealth {
			out = append(out, t)
			continue
		}
		set, found := "", false
		if t.Spec.Runner != nil {
			for _, e := range t.Spec.Runner.Env {
				if e.Name == contract.EnvAcceleratorModes {
					set, found = e.Value, true
				}
			}
		}
		if found {
			theirs, perr := contract.ParseAcceleratorModePolicy(set)
			if perr != nil || theirs.Render() != want {
				return nil, fmt.Errorf("test %q sets %s=%q, which is not what this profile's spec.acceleratorModes "+
					"declares (%q); declare accelerator modes once, in spec.acceleratorModes, which the operator "+
					"passes to the runner", t.Name, contract.EnvAcceleratorModes, set, want)
			}
			out = append(out, t)
			continue
		}
		if want != "" {
			// A deep copy: Runner is a pointer into the BurnInTest the cache
			// handed us, and appending to it would edit that object in place.
			spec := t.Spec.DeepCopy()
			if spec.Runner == nil {
				spec.Runner = &burninv1alpha1.RunnerSpec{}
			}
			spec.Runner.Env = append(spec.Runner.Env, corev1.EnvVar{Name: contract.EnvAcceleratorModes, Value: want})
			t.Spec = *spec
		}
		out = append(out, t)
	}
	return out, nil
}

// touchesAccelerators says whether a planned test is one whose measurement an
// accelerator mode changes: it requests a vendor accelerator resource, or it
// is host-health, which judges the mode itself. A TCP or disk test on a MIG
// node measures the same thing it would otherwise, and is not refused for it.
func touchesAccelerators(t plannedTest) bool {
	if t.Spec.Kind == burninv1alpha1.KindHostHealth {
		return true
	}
	exact := localrun.VendorResourceNames()
	prefixes := localrun.VendorResourcePrefixes()
	for _, rl := range []corev1.ResourceList{t.Spec.Resources.Limits, t.Spec.Resources.Requests} {
		for name := range rl {
			n := string(name)
			if slices.Contains(exact, n) {
				return true
			}
			for _, p := range prefixes {
				if strings.HasPrefix(n, p) {
					return true
				}
			}
		}
	}
	return false
}

// modeCheck is what the plan-time accelerator-mode check found.
type modeCheck struct {
	// refused is "<node> <dimension>:<value>..." for every target recorded in
	// a mode the profile does not accept.
	refused []string
	// unrecorded names the targets whose fingerprint records no mode at all.
	unrecorded []string
}

// checkAcceleratorModes reads each target's NodeFingerprint and judges its
// recorded accelerator modes against the profile.
//
// A target with no fingerprint, or one recording no mode, is NOT refused: the
// mode is unknown, and absence is not a declaration in either direction. It is
// reported, so a run that was admitted without the check having said anything
// about a node says so.
//
// The profile is resolved again rather than handed over, because admission
// runs before the plan is built and is given only the run. It is the same
// cached object the plan is about to be built from.
func (r *BurnInRunReconciler) checkAcceleratorModes(ctx context.Context, run *burninv1alpha1.BurnInRun, targets []string) (modeCheck, bool, error) {
	var check modeCheck
	applies := false
	profile, tests, err := r.resolveProfile(ctx, run)
	if err != nil {
		return check, false, err
	}
	for _, t := range tests {
		if touchesAccelerators(t) {
			applies = true
			break
		}
	}
	if !applies {
		return check, false, nil
	}
	policy, err := profileModePolicy(profile)
	if err != nil {
		return check, true, err
	}
	for _, node := range targets {
		var modes *burninv1alpha1.ObservedAcceleratorModes
		if r.FingerprintNamespace != "" {
			var fp burninv1alpha1.NodeFingerprint
			key := types.NamespacedName{Namespace: r.FingerprintNamespace, Name: fingerprintName(node)}
			if err := r.Get(ctx, key, &fp); err != nil && !apierrors.IsNotFound(err) {
				return check, true, err
			} else if err == nil {
				modes = fp.Status.AcceleratorModes
			}
		}
		recorded := recordedModes(modes)
		if len(recorded) == 0 {
			check.unrecorded = append(check.unrecorded, node)
			continue
		}
		if bad := policy.Undeclared(recorded); len(bad) > 0 {
			check.refused = append(check.refused, node+" "+strings.Join(bad, ","))
		}
	}
	return check, true, nil
}

// admitAcceleratorModes is the plan-time refusal: a target recorded in an
// accelerator mode the profile does not accept refuses the whole run, as an
// Error naming every such node and mode, before anything is cordoned.
//
// Error, not Fail: a mode is configuration, not a fault in the part, and Fail
// is never retried. Never Skip: a skip does not stop a run from passing.
func (r *BurnInRunReconciler) admitAcceleratorModes(
	ctx context.Context,
	run *burninv1alpha1.BurnInRun,
	targets []string,
	sinks []string,
) (bool, ctrl.Result, error) {
	check, applies, err := r.checkAcceleratorModes(ctx, run, targets)
	if err != nil {
		if isConfigError(err) && !apierrors.IsNotFound(err) {
			message := "refused: " + err.Error()
			r.setAdmitted(run, metav1.ConditionFalse, burninv1alpha1.ReasonAcceleratorModeUndeclared, message)
			res, rerr := r.refuse(ctx, run, sinks, message)
			return false, res, rerr
		}
		// A profile or test not found here is the start path's to classify
		// (it waits out the apply race); anything else is transient.
		return false, ctrl.Result{}, err
	}
	if !applies {
		return true, ctrl.Result{}, nil
	}
	if len(check.refused) > 0 {
		message := fmt.Sprintf("refused: accelerator mode not declared by profile %q on %d target(s): %s. In these "+
			"modes a runner does not see the whole device, so a verdict would certify the mode rather than the part. "+
			"No hardware was tested. Declare the mode in the profile's spec.acceleratorModes if it is meant for it, "+
			"or return the node(s) to their whole-device mode",
			run.Spec.ProfileRef, len(check.refused), strings.Join(check.refused, "; "))
		r.setAdmitted(run, metav1.ConditionFalse, burninv1alpha1.ReasonAcceleratorModeUndeclared, message)
		res, err := r.refuse(ctx, run, sinks, message)
		return false, res, err
	}
	cond := metav1.Condition{
		Type:               burninv1alpha1.ConditionAcceleratorModesVerified,
		Status:             metav1.ConditionTrue,
		Reason:             burninv1alpha1.ReasonModesAccepted,
		Message:            "every target records accelerator modes the profile accepts",
		ObservedGeneration: run.Generation,
		LastTransitionTime: metav1.NewTime(r.now()),
	}
	if len(check.unrecorded) > 0 {
		cond.Status = metav1.ConditionFalse
		cond.Reason = burninv1alpha1.ReasonModesNotRecorded
		cond.Message = clampConditionMessage(fmt.Sprintf("%d target(s) record no accelerator mode, so the plan-time "+
			"check could not judge them and did not refuse them: %s. Run host-health or fingerprint-probe on them "+
			"to record one", len(check.unrecorded), strings.Join(check.unrecorded, ", ")))
		log.FromContext(ctx).Info("targets with no recorded accelerator mode were admitted unchecked",
			"run", run.Name, "nodes", check.unrecorded)
	}
	apimeta.SetStatusCondition(&run.Status.Conditions, cond)
	return true, ctrl.Result{}, nil
}
