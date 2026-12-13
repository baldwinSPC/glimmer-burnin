// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

// Package plan turns a profile entry into the executions a dispatcher runs.
//
// ONE BRAIN, TWO DISPATCHERS — the same argument pkg/verdict and pkg/runner
// are public for, applied one stage earlier. The operator resolves a profile
// into pods; cmd/burnin resolves the SAME profile into containers on a bare
// host. Everything downstream of this package (result identity, topology
// validation, the verdict, the delivery envelope) already agrees between the
// two, because both read the same runner output through the same parser and
// judge it with the same evaluator.
//
// Variant expansion did not agree. It lived unexported in the reconciler, so
// `burnin run` SILENTLY DROPPED spec.tests[].variants: a profile whose four
// FP4/FP8/BF16/TF32 cells are the entire point of the acceptance ran as one
// execution of the parent test, and nothing said so. The cell's thresholds
// were not applied, its BURNIN_VARIANT_* variables never reached the runner,
// and the report named one result where the profile asked for four. A user
// comparing a bare-metal run against the same profile in-cluster would have
// found a different number of results and no explanation for it.
//
// So expansion moved HERE, where both dispatchers call it, rather than being
// reimplemented on the CLI side. A second implementation would have been the
// same category of mistake this package exists to end: two answers to one
// question, drifting, with nothing comparing them.
//
// WHAT THIS PACKAGE DOES NOT DO. It does not interpret an axis, ever. Axes are
// opaque labels that mean something to a runner and nothing to a dispatcher —
// see TestVariant's own doc comment, which is the canonical statement of that
// rule. This package upper-cases a name, refuses one that cannot become an
// environment variable, and passes the value through.
package plan

import (
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"

	api "github.com/baldwinSPC/glimmer-burnin/api/v1alpha1"
	"github.com/baldwinSPC/glimmer-burnin/pkg/runnerimages"
	"github.com/baldwinSPC/glimmer-burnin/pkg/verdict"
)

// Test is one execution: a test name, the spec pinned as it was when the plan
// was built, and the variant labels it came from.
//
// The JSON tags are load-bearing on the operator's side — this is the shape
// stored in the run's pinned plan, and an in-flight run reads back what an
// older manager wrote. They are inert on the CLI's side, which never
// serialises a plan. Do not rename one without the other in mind.
type Test struct {
	Name     string             `json:"name"`
	Required bool               `json:"required"`
	Spec     api.BurnInTestSpec `json:"spec"`

	// Axes are the variant labels this execution came from, or nil for a test
	// with no variants. They are carried, echoed and never interpreted.
	//
	// Pinned like the rest of the spec, so editing the profile mid-run cannot
	// change what an in-flight cell reports it was.
	Axes map[string]string `json:"axes,omitempty"`

	// Parent is the profile entry this cell was expanded from, or empty when
	// the entry was not expanded at all.
	//
	// Recorded rather than recovered from Name. Splitting "<test>-<variant>"
	// on the last hyphen works until a test is called "gemm-sweep" or a variant
	// "fp8-dense", and then it is wrong silently — which is the same reason
	// TestResult.VariantAxes exists instead of asking a consumer to parse names.
	Parent string `json:"parent,omitempty"`

	// Stage is the mixed-load stage the profile entry put this execution in,
	// or empty when it runs on its own. Every cell of a varied entry inherits
	// it. Both dispatchers run a stage's members concurrently, under the rules
	// in stage.go; see api/v1alpha1.ProfileTest.Stage.
	Stage string `json:"stage,omitempty"`
	// PairNodes are this unit's two endpoints, server first, when it is one
	// pair of a PairSchedule; nil for every other test, including a plain Pair
	// test, whose endpoints are the run's two targets. Pinned so a pair's roles
	// cannot be re-derived differently mid-run (see ExpandPairSchedule).
	PairNodes []string `json:"pairNodes,omitempty"`
	// Matrix is the PairSchedule test this pair was expanded from, and Wave is
	// its 1-based wave: no node appears twice within one wave of one matrix.
	Matrix string `json:"matrix,omitempty"`
	Wave   int    `json:"wave,omitempty"`
	// Rail is the rail a RailByRail pair measures (also its "rail" axis).
	Rail string `json:"rail,omitempty"`

	// Manifest is the profile's expected inventory, read once when the run
	// starts and pinned with the test, so editing the ConfigMap mid-run cannot
	// change what a result is compared with. Nil when the profile declares none.
	// Applied to every result of the test by ApplyManifest.
	Manifest *verdict.Manifest `json:"manifest,omitempty"`

	// ManifestsByModel is the per-model form (spec.manifestRef.perModel),
	// keyed by ModelKey of the catalog model. Pinned like Manifest; at most
	// one of the two is set.
	ManifestsByModel map[string]verdict.Manifest `json:"manifestsByModel,omitempty"`
}

// ExpandVariants turns one profile entry into one Test per cell.
//
// This is the whole of the matrix feature, and it is deliberately the whole of
// it. Expansion happens ONCE, here, before either dispatcher builds its plan —
// so every stage downstream (the duplicate-name check, Pair and Group topology
// validation, pod or container naming, result identity, verdict, delivery keys,
// TestResult.Nodes) works unchanged, because none of them ever learns variants
// exist. That is why this is a small function rather than a reconciler rewrite,
// and it is the property to protect if this is ever extended.
//
// With no variants it returns exactly the one test it was given, so a profile
// written before variants existed plans identically on both dispatchers.
func ExpandVariants(
	name string,
	spec api.BurnInTestSpec,
	required bool,
	variants []api.TestVariant,
) []Test {
	// An empty scope is Node. The apiserver defaults it, but the plan must not
	// depend on that having happened: a suite file read off a laptop never went
	// near an apiserver at all, and the operator's settleWithoutPod and
	// pkg/localrun already read "" as Node. A real TestResult must carry the
	// scope it ran at now that the schema no longer refuses one without (see
	// TestResult.Scope). One place, before variants are expanded, so every cell
	// inherits it.
	if spec.Scope == "" {
		spec.Scope = api.ScopeNode
	}
	if len(variants) == 0 {
		return []Test{{Name: name, Spec: spec, Required: required}}
	}

	out := make([]Test, 0, len(variants))
	for _, v := range variants {
		// A deep copy per cell: the overlays below must not reach back into the
		// parent spec, or the second variant would inherit the first's edits and
		// a sweep would silently measure the wrong thing in every cell after the
		// first.
		cell := *spec.DeepCopy()

		if v.DurationSeconds != nil {
			cell.DurationSeconds = *v.DurationSeconds
		}
		// A VARIANT THAT OVERLAYS A RUNNER FIELD IS ASKING FOR A RUNNER BLOCK,
		// and the test it overlays usually has none: a built-in kind resolves its
		// image from pkg/runnerimages, so there is nothing for its author to put
		// in `runner:`. That is the CANONICAL use of this feature — five cells
		// differing by one environment variable — and writing through a nil
		// pointer panicked the reconciler on the first profile anybody wrote.
		//
		// A nil dereference here is not one failed run. controller-runtime
		// recovers the panic and requeues, so it crash-loops every pass and the
		// operator stops making progress for every OTHER run in the cluster too.
		// On the CLI side it is a stack trace instead of an acceptance report.
		//
		// Creating an empty block is safe for image resolution: Resolve treats an
		// empty Image and an empty ImagesByVendor exactly as it treats a nil
		// RunnerSpec, so a cell that gains one still lands on the kind's default.
		if v.Args != nil || v.Env != nil {
			if cell.Runner == nil {
				cell.Runner = &api.RunnerSpec{}
			}
		}
		if v.Args != nil {
			cell.Runner.Args = append([]string(nil), v.Args...)
		}
		if v.Env != nil {
			cell.Runner.Env = append([]corev1.EnvVar(nil), v.Env...)
		}
		if v.RepeatCount != nil {
			cell.RepeatCount = v.RepeatCount
		}
		if v.Thresholds != nil {
			// REPLACE, never merge. See TestVariant.Thresholds: merging by
			// metric name would silently retain a gate the author believed
			// replaced, and a node failed against a threshold nobody can find
			// in the profile has a verdict with nothing to read that explains
			// it. An empty non-nil list therefore means "no thresholds", which
			// is a thing a variant may legitimately want.
			cell.Thresholds = append([]api.Threshold(nil), v.Thresholds...)
		}

		out = append(out, Test{
			Name:     name + "-" + v.Name,
			Spec:     cell,
			Required: required,
			Axes:     CopyAxes(v.Axes),
			Parent:   name,
		})
	}
	return out
}

// CopyAxes returns an independent copy, or nil for an empty map.
//
// Callers pin a plan precisely so that editing the profile mid-run changes
// nothing in flight, and a map handed over by reference would leave a live
// pointer back into the thing the pinning exists to isolate it from.
func CopyAxes(in map[string]string) map[string]string {
	if len(in) == 0 {
		return nil
	}
	out := make(map[string]string, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}

// EnvVar is one name/value pair, in neither dispatcher's shape.
//
// Deliberately not corev1.EnvVar: the operator turns these into a container's
// env list and the CLI turns them into a map for a `docker run -e`, and a
// shared decision that arrived pre-shaped for one of them would make the other
// unpack it again. What is shared is WHICH axes reach the runner and under
// WHAT NAME — that is the part that must not differ.
type EnvVar struct {
	Name  string
	Value string
}

// VariantEnv renders a cell's axes as BURNIN_VARIANT_<AXIS>=<value>.
//
// Sorted by axis name so the output is deterministic: an unsorted map would
// make two identical plans produce two different container specs, and a diff
// of a pod against itself is a diff nobody can act on.
//
// An axis whose name is not usable as an environment variable is SKIPPED
// rather than mangled. A mangled name would collide two axes onto one variable,
// and the runner would read one cell's value while reporting the other's — the
// same class of error as rewriting an artifact name into a colliding ConfigMap
// key. RefuseUnreachableAxes makes that skip unreachable at plan time; this
// stays as the backstop.
func VariantEnv(axes map[string]string) []EnvVar {
	if len(axes) == 0 {
		return nil
	}
	names := make([]string, 0, len(axes))
	for k := range axes {
		if EnvSafeAxis(k) {
			names = append(names, k)
		}
	}
	sort.Strings(names)

	out := make([]EnvVar, 0, len(names))
	for _, k := range names {
		out = append(out, EnvVar{Name: VariantEnvName(k), Value: axes[k]})
	}
	return out
}

// VariantEnvName is the environment variable one axis becomes.
//
// Exported because it is the contract a runner reads — `nccl` looks for
// BURNIN_VARIANT_COLLECTIVE — and a test asserting a runner receives its axis
// should spell the name the same way the dispatcher does.
func VariantEnvName(axis string) string {
	return "BURNIN_VARIANT_" + strings.ToUpper(axis)
}

// EnvSafeAxis is whether an axis name maps to an environment variable without
// rewriting. Letters, digits and underscore only, and not leading with a digit.
func EnvSafeAxis(name string) bool {
	if name == "" {
		return false
	}
	for i, r := range name {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r == '_':
		case r >= '0' && r <= '9' && i > 0:
		default:
			return false
		}
	}
	return true
}

// RefuseUnreachableAxes rejects a plan whose axis would never reach the runner.
//
// VariantEnv skips such an axis rather than mangling it, which is the right
// instinct — a mangled name would silently configure the WRONG thing — but the
// axis is still copied into TestResult.VariantAxes and delivered in the
// envelope. So the cell runs the runner's default configuration while the run
// reports it under a distinct axis label (#296).
//
// That is a confident wrong answer dressed as evidence, and worse than a
// crash. pkg/contract tells a consumer to group a sweep's cells BY these
// labels, so a precision sweep or a message-size sweep reports N cells that all
// measured the same thing — and if the cells carry per-variant thresholds, as
// config/samples/variant-sweep.yaml demonstrates, those gates are applied to a
// run that was never told which measurand to take. It is the sample's own
// warning ("a sweep certified against measurements nobody took") reached
// through the axis name rather than through the kind.
//
// Refused at plan time — before any node is cordoned in-cluster, before any
// container starts on bare metal — for the reason every other rule here is: a
// run that quietly produces a meaningless sweep is a much worse report than one
// that refuses at start and says which axis and why.
func RefuseUnreachableAxes(tests []Test) error {
	for _, t := range tests {
		for _, k := range SortedAxisKeys(t.Axes) {
			if EnvSafeAxis(k) {
				continue
			}
			return fmt.Errorf(
				"test %q declares variant axis %q, which cannot become an environment variable, so the runner "+
					"would never receive it: the cell would run the default configuration while the run reported "+
					"it under this axis label, and any threshold on the cell would gate a measurement nobody asked "+
					"for. An axis name must be letters, digits and underscores, and must not start with a digit "+
					"(it becomes %s)",
				t.Name, k, VariantEnvName("<name>"))
		}
	}
	return nil
}

// SortedAxisKeys makes a refusal deterministic: Go randomises map iteration,
// and a run that refuses naming a different axis on each attempt is a run
// nobody can act on.
func SortedAxisKeys(axes map[string]string) []string {
	if len(axes) == 0 {
		return nil
	}
	out := make([]string, 0, len(axes))
	for k := range axes {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// RefuseUnsupportedCapabilities rejects a profile whose
// spec.runner.capabilities names anything outside api.SupportedCapabilities
// (#302: SYSLOG, and nothing else).
//
// In-cluster the CRD's enum already refuses such a value at apply time, so
// this is the operator's backstop. For `burnin run` it is the ONLY check:
// the CLI decodes YAML into the Go types with no apiserver in front of it,
// so without this a `capabilities: [SYS_ADMIN]` the operator would never
// admit became a `--cap-add SYS_ADMIN` on a bare host.
func RefuseUnsupportedCapabilities(tests []Test) error {
	var bad []string
	for _, t := range tests {
		if t.Spec.Runner == nil {
			continue
		}
		for _, c := range t.Spec.Runner.Capabilities {
			if !slices.Contains(api.SupportedCapabilities, c) {
				bad = append(bad, fmt.Sprintf("test %q: %q", t.Name, c))
			}
		}
	}
	if len(bad) == 0 {
		return nil
	}
	allowed := make([]string, 0, len(api.SupportedCapabilities))
	for _, c := range api.SupportedCapabilities {
		allowed = append(allowed, string(c))
	}
	return fmt.Errorf(
		"%d spec.runner.capabilities value(s) are not supported, so the run is refused before any node is "+
			"touched — the only capability a runner may add is %s: %s",
		len(bad), strings.Join(allowed, ", "), strings.Join(bad, "; "))
}

// RefuseCapabilitiesWithoutRunAsUserZero rejects a profile that sets
// spec.runner.capabilities without spec.runner.runAsUser: 0 (#302).
//
// A capability added to the bounding set does nothing for a non-root uid
// without ambient capabilities — measured on real hardware while root-causing
// #134, the same finding that showed `privileged: true` alone fails for a
// container that stayed at its image's default uid. Left unrefused, that
// combination produces a probe that silently reads nothing, which is
// indistinguishable from hardware nobody granted the reading to see — refused
// here, before a node is cordoned, at the same severity as an unsatisfiable
// threshold.
//
// Shared by both dispatchers (#567): `burnin run` passes the same fields as
// --user and --cap-add, so the combination is exactly as meaningless there,
// and a profile the operator refuses must not quietly run on bare metal.
func RefuseCapabilitiesWithoutRunAsUserZero(tests []Test) error {
	var bad []string
	for _, t := range tests {
		if t.Spec.Runner == nil || len(t.Spec.Runner.Capabilities) == 0 {
			continue
		}
		if t.Spec.Runner.RunAsUser == nil || *t.Spec.Runner.RunAsUser != 0 {
			bad = append(bad, fmt.Sprintf("test %q", t.Name))
		}
	}
	if len(bad) == 0 {
		return nil
	}
	return fmt.Errorf(
		"%d test(s) set spec.runner.capabilities without spec.runner.runAsUser: 0, so the run is refused "+
			"before any node is touched — a capability added to the bounding set does nothing for a "+
			"non-root uid without ambient capabilities, and this would produce a probe that silently "+
			"reads nothing rather than an error naming why: %s",
		len(bad), strings.Join(bad, "; "))
}

// RefuseInvalidSharedMemorySize rejects a spec.runner.sharedMemorySize that is
// not positive. The CRD schema admits any quantity, "-1Gi" and "0" included;
// a pod cannot be given a negative sizeLimit and `--shm-size 0` means the
// runtime's own 64 MB, which is the very /dev/shm the field exists to replace.
// Shared by both dispatchers, so a profile one refuses the other refuses too.
func RefuseInvalidSharedMemorySize(tests []Test) error {
	var bad []string
	for _, t := range tests {
		if t.Spec.Runner == nil || t.Spec.Runner.SharedMemorySize == nil {
			continue
		}
		if q := t.Spec.Runner.SharedMemorySize; q.Sign() <= 0 {
			bad = append(bad, fmt.Sprintf("test %q (%s)", t.Name, q.String()))
		}
	}
	if len(bad) == 0 {
		return nil
	}
	return fmt.Errorf(
		"%d test(s) set spec.runner.sharedMemorySize to a size that is not positive, so the run is refused "+
			"before any node is touched — leave it unset for the kind's default: %s",
		len(bad), strings.Join(bad, "; "))
}

// RefuseMemoryLimitBelowSharedMemory rejects a test whose memory limit cannot
// hold its /dev/shm. In a cluster the shared-memory volume is a Memory emptyDir,
// and its pages count against the pod's memory limit, so a limit below what the
// runner writes there gets the pod OOM-killed with nothing in the plan to say
// why. The floor is the effective sharedMemorySize (runnerimages.SharedMemorySize)
// plus runnerimages.SharedMemoryRunnerHeadroom for the runner itself.
//
// Only a limit the test sets is checked: spec.resources.limits.memory and, for a
// per-vendor entry that replaces spec.resources, that entry's limit. A namespace
// LimitRange is not read here — the operator would need an extra list RBAC rule
// and a call per plan to see it — so a cap that only a LimitRange imposes still
// surfaces as an OOM; see the sharedMemorySize field's documentation.
// `burnin run` applies no memory limit, so only the operator calls this.
func RefuseMemoryLimitBelowSharedMemory(tests []Test) error {
	var bad []string
	for _, t := range tests {
		shm := runnerimages.SharedMemorySize(&t.Spec)
		if shm <= 0 {
			continue
		}
		floor := shm + runnerimages.SharedMemoryRunnerHeadroom
		check := func(where string, r *corev1.ResourceRequirements) {
			if r == nil {
				return
			}
			lim, ok := r.Limits[corev1.ResourceMemory]
			if !ok || lim.Value() >= floor {
				return
			}
			bad = append(bad, fmt.Sprintf(
				"test %q: %s memory limit %s is below sharedMemorySize %s plus %s runner headroom (%s)",
				t.Name, where, lim.String(), resource.NewQuantity(shm, resource.BinarySI).String(),
				resource.NewQuantity(runnerimages.SharedMemoryRunnerHeadroom, resource.BinarySI).String(),
				resource.NewQuantity(floor, resource.BinarySI).String()))
		}
		check("spec.resources", &t.Spec.Resources)
		if t.Spec.Runner != nil {
			for i := range t.Spec.Runner.ImagesByVendor {
				v := &t.Spec.Runner.ImagesByVendor[i]
				check(fmt.Sprintf("imagesByVendor[%s].resources", v.Vendor), v.Resources)
			}
		}
	}
	if len(bad) == 0 {
		return nil
	}
	return fmt.Errorf(
		"%d test(s) cap memory below their /dev/shm, so the run is refused before any node is touched — "+
			"the shared-memory volume counts against the pod's memory limit and the pod would be OOM-killed "+
			"mid-run; raise the limit or lower spec.runner.sharedMemorySize: %s",
		len(bad), strings.Join(bad, "; "))
}

// dcgmLevelBudgets4 and dcgmLevelBudgets8 are the minimum durations, indexed by
// DCGM run level (index 0 unused), for a 4-GPU and an 8-GPU node. They are
// NVIDIA's published figures: the DCGM Diagnostics user guide's run-level table
// (r2 < 2.5 min / 10.5 min, r3 < 10 min / 35 min, r4 < 45 min / 2.25 h on 4 / 8
// GPUs) and the dcgmi diag reference (level 3 "approximately 15 minutes").
//
// This duplicates runners/dcgm-diag's levelBudgets because a runner image
// builds as a throwaway module and cannot import this package; both are pinned
// to the same literals by their own tests.
var (
	dcgmLevelBudgets4 = [5]time.Duration{1: time.Minute, 2: 150 * time.Second, 3: 15 * time.Minute, 4: 45 * time.Minute}
	dcgmLevelBudgets8 = [5]time.Duration{1: time.Minute, 2: 630 * time.Second, 3: 35 * time.Minute, 4: 135 * time.Minute}
)

// DCGMLevelBudget is the minimum duration for a DCGM run level on a node with
// the given GPU count: the 4-GPU figure up to 4 GPUs (and when the count is not
// known, gpus <= 0), the 8-GPU figure up to 8, and the 8-GPU figure per started
// group of 8 beyond that.
func DCGMLevelBudget(level, gpus int) time.Duration {
	if level < 1 || level > 4 {
		return 0
	}
	switch {
	case gpus <= 4:
		return dcgmLevelBudgets4[level]
	case gpus <= 8:
		return dcgmLevelBudgets8[level]
	default:
		return dcgmLevelBudgets8[level] * time.Duration((gpus+7)/8)
	}
}

var dcgmLevelNames = map[string]int{
	"1": 1, "2": 2, "3": 3, "4": 4,
	"short": 1, "quick": 1, "medium": 2, "long": 3, "xlong": 4,
}

// RefuseDCGMDurationBelowLevel rejects a dcgm-diag test whose literal
// BURNIN_DCGM_LEVEL needs more time than the test's durationSeconds, before any
// node is touched. The runner makes the same check at start-up as a backstop
// (and again once it has counted the GPUs); this is the early one, so a
// profile that could never complete refuses instead of occupying a node.
//
// gpus is the target's GPU count, or 0 when it is not known at plan time, in
// which case the 4-GPU basis applies and the runner rescales on the node. An
// unset duration (0) is never refused: the runner bounds itself. A level that
// is not a literal env value, or not recognised, is left to the runner, which
// owns the spelling rules. Soak tests are skipped: their per-pod duration is
// segmented.
func RefuseDCGMDurationBelowLevel(tests []Test, gpus int) error {
	for _, t := range tests {
		if t.Spec.Kind != api.KindDCGMDiag || t.Spec.DurationSeconds <= 0 ||
			t.Spec.Soak != nil || t.Spec.Runner == nil {
			continue
		}
		for _, e := range t.Spec.Runner.Env {
			if e.Name != "BURNIN_DCGM_LEVEL" || e.ValueFrom != nil {
				continue
			}
			level, ok := dcgmLevelNames[strings.ToLower(strings.TrimSpace(e.Value))]
			if !ok {
				continue
			}
			have := time.Duration(t.Spec.DurationSeconds) * time.Second
			if need := DCGMLevelBudget(level, gpus); have < need {
				return fmt.Errorf(
					"test %q asks for DCGM level %d, which needs at least %s (NVIDIA's documented runtime on a "+
						"%s), but durationSeconds is %s: raise the duration or lower the level — the runner "+
						"never downgrades a level for you, and the run is refused before any node is touched",
					t.Name, level, need, dcgmBasis(gpus), have)
			}
		}
	}
	return nil
}

func dcgmBasis(gpus int) string {
	if gpus <= 0 {
		return "4-GPU node; the target's GPU count is not known at plan time"
	}
	return fmt.Sprintf("%d-GPU node", gpus)
}

// RefuseMisplacedRedfish rejects a profile whose spec.redfish and kind
// disagree (#680), shared by both dispatchers.
//
// A redfish-oob test with no spec.redfish has nothing to read and would exit 3
// on every node, spending the retry budget on a profile error. The reverse is
// the one that matters: spec.redfish on any other kind would put a BMC
// credential into the environment of an image that never asked for one. And
// the kind is Node scope only — a Pair or Group rendezvous means nothing to a
// runner that talks to a BMC, not to a peer.
func RefuseMisplacedRedfish(tests []Test) error {
	var bad []string
	for _, t := range tests {
		rf := t.Spec.Redfish
		switch {
		case t.Spec.Kind == api.KindRedfishOOB && rf == nil:
			bad = append(bad, fmt.Sprintf("test %q is kind %s with no spec.redfish", t.Name, api.KindRedfishOOB))
		case isPowerCycle(t.Spec) && rf == nil:
			bad = append(bad, fmt.Sprintf("test %q is a %s PowerCycle with no spec.redfish naming the BMC to reset", t.Name, api.KindNodeCycle))
		case t.Spec.Kind != api.KindRedfishOOB && !isPowerCycle(t.Spec) && rf != nil:
			bad = append(bad, fmt.Sprintf("test %q sets spec.redfish on kind %q; only %s reads it", t.Name, t.Spec.Kind, api.KindRedfishOOB))
		case rf == nil:
		case t.Spec.Scope != "" && t.Spec.Scope != api.ScopeNode:
			bad = append(bad, fmt.Sprintf("test %q is kind %s at scope %s; it is Node scope only", t.Name, api.KindRedfishOOB, t.Spec.Scope))
		case !redfishEndpointShape(rf.Endpoint):
			bad = append(bad, fmt.Sprintf("test %q: spec.redfish.endpoint %q is not https://host[:port]", t.Name, rf.Endpoint))
		case strings.TrimSpace(rf.CredentialsSecret) == "":
			bad = append(bad, fmt.Sprintf("test %q: spec.redfish.credentialsSecret is empty", t.Name))
		}
	}
	if len(bad) == 0 {
		return nil
	}
	return fmt.Errorf("%d test(s) misuse spec.redfish, so the run is refused before any node is touched: %s",
		len(bad), strings.Join(bad, "; "))
}

// redfishEndpointShape is the CRD's pattern, repeated for the paths that never
// pass through an apiserver (the fake client, `burnin run`).
func redfishEndpointShape(ep string) bool {
	rest, ok := strings.CutPrefix(ep, "https://")
	if !ok {
		return false
	}
	rest = strings.TrimSuffix(rest, "/")
	return rest != "" && !strings.ContainsAny(rest, "/?#@ \t\r\n")
}

func isPowerCycle(spec api.BurnInTestSpec) bool {
	return spec.Kind == api.KindNodeCycle && spec.Cycle != nil && spec.Cycle.Method == api.CycleMethodPowerCycle
}

// RefuseMisplacedCycle rejects a profile whose spec.cycle and kind disagree,
// or whose cycle cannot be carried out as written (#764). Shared by both
// dispatchers; `burnin run` then refuses node-cycle itself, because a loop that
// reboots the machine it is running on cannot be driven from that machine.
//
// The bounds are repeated from the CRD because a pinned plan, the fake client
// and the CLI never pass through an apiserver: a node-cycle test must not be
// one hand-built object away from rebooting a node a thousand times.
func RefuseMisplacedCycle(tests []Test) error {
	var bad []string
	for _, t := range tests {
		c := t.Spec.Cycle
		switch {
		case t.Spec.Kind == api.KindNodeCycle && c == nil:
			bad = append(bad, fmt.Sprintf("test %q is kind %s with no spec.cycle", t.Name, api.KindNodeCycle))
			continue
		case t.Spec.Kind != api.KindNodeCycle && c != nil:
			bad = append(bad, fmt.Sprintf("test %q sets spec.cycle on kind %q; only %s reads it", t.Name, t.Spec.Kind, api.KindNodeCycle))
			continue
		case c == nil:
			continue
		}
		if t.Spec.Scope != "" && t.Spec.Scope != api.ScopeNode {
			bad = append(bad, fmt.Sprintf("test %q is kind %s at scope %s; a node is cycled on its own, so it is Node scope only", t.Name, api.KindNodeCycle, t.Spec.Scope))
		}
		if c.Cycles < 1 || c.Cycles > api.MaxCycles {
			bad = append(bad, fmt.Sprintf("test %q: spec.cycle.cycles is %d; it must be 1..%d", t.Name, c.Cycles, api.MaxCycles))
		}
		if t.Spec.Soak != nil {
			bad = append(bad, fmt.Sprintf("test %q: a %s test cannot be a segmented soak", t.Name, api.KindNodeCycle))
		}
		if t.Spec.Redfish != nil && t.Spec.Redfish.ConcurrentWith != "" {
			bad = append(bad, fmt.Sprintf("test %q: spec.redfish.concurrentWith does not apply to %s; a node being power-cycled is not running anything to watch", t.Name, api.KindNodeCycle))
		}
		if t.Spec.RepeatCount != nil && *t.Spec.RepeatCount > 1 {
			bad = append(bad, fmt.Sprintf("test %q: repeatCount multiplies cycles past the spec.cycle.cycles bound; raise cycles instead", t.Name))
		}
		switch c.Method {
		case api.CycleMethodPowerCycle, api.CycleMethodReboot:
			if c.ProbeTest == "" {
				bad = append(bad, fmt.Sprintf("test %q: a %s needs spec.cycle.probeTest — a cycle that is not followed by an inventory comparison finds nothing", t.Name, c.Method))
			}
			if c.Interface != "" {
				bad = append(bad, fmt.Sprintf("test %q: spec.cycle.interface is for LinkFlap only", t.Name))
			}
			if c.Method == api.CycleMethodReboot && c.ResetType != "" {
				bad = append(bad, fmt.Sprintf("test %q: spec.cycle.resetType is for PowerCycle only", t.Name))
			}
		case api.CycleMethodLinkFlap:
			if !interfaceNameShape(c.Interface) {
				bad = append(bad, fmt.Sprintf("test %q: LinkFlap needs spec.cycle.interface naming one interface (got %q)", t.Name, c.Interface))
			}
			if c.ProbeTest != "" || c.ResetType != "" {
				bad = append(bad, fmt.Sprintf("test %q: probeTest and resetType do not apply to LinkFlap, which does not reboot the node", t.Name))
			}
		default:
			bad = append(bad, fmt.Sprintf("test %q: spec.cycle.method %q is not PowerCycle, Reboot or LinkFlap", t.Name, c.Method))
		}
		switch c.ResetType {
		case "", "PowerCycle", "FullPowerCycle", "ForceRestart":
		default:
			bad = append(bad, fmt.Sprintf("test %q: spec.cycle.resetType %q is not PowerCycle, FullPowerCycle or ForceRestart", t.Name, c.ResetType))
		}
	}
	if len(bad) == 0 {
		return nil
	}
	return fmt.Errorf("%d test(s) misuse spec.cycle, so the run is refused before any node is touched: %s",
		len(bad), strings.Join(bad, "; "))
}

// interfaceNameShape is the CRD's pattern for spec.cycle.interface: a Linux
// interface name (IFNAMSIZ-1 bytes), and never "lo".
func interfaceNameShape(name string) bool {
	if name == "" || len(name) > 15 || name == "lo" || name == "." || name == ".." {
		return false
	}
	for _, r := range name {
		ok := r == '_' || r == '.' || r == ':' || r == '-' ||
			(r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9')
		if !ok {
			return false
		}
	}
	return true
}
