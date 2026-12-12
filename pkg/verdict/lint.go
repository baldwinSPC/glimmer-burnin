package verdict

import (
	"fmt"
	"math"
	"strconv"
	"strings"

	"github.com/baldwinSPC/glimmer-burnin/pkg/contract"
)

// Severity says how a caller deciding whether to admit a profile should treat a
// problem. Both are worth refusing; they differ in what goes wrong if nobody
// does.
type Severity string

const (
	// SeverityMalformed is a threshold that cannot be evaluated at all. It fails
	// closed on every node, forever, regardless of the hardware — so it reads as
	// a fleet-wide hardware verdict when it is a typo in a profile.
	SeverityMalformed Severity = "Malformed"

	// SeverityUnsound is a threshold that evaluates but whose verdict does not
	// mean what its author intends. This is the more dangerous of the two,
	// because the result looks exactly like a real judgement: a gate on a metric
	// that is only evidence, or an exact comparison against a continuous
	// measurement, produces a pass or a fail that nobody should act on.
	SeverityUnsound Severity = "Unsound"
)

// Problem is one threshold that cannot decide what its author meant.
type Problem struct {
	// Index is the threshold's position in the slice it was found in, so a
	// caller can point at the offending entry rather than at the test.
	Index int
	// Metric is the threshold's metric name, as written.
	Metric string
	// Severity says which kind of unusable this is.
	Severity Severity
	// Reason is a full sentence naming the fix, not just the fault.
	Reason string
}

func (p Problem) Error() string {
	return fmt.Sprintf("threshold %d (%s, %s): %s", p.Index, p.Metric, p.Severity, p.Reason)
}

// ValidateThresholds reviews thresholds for gates that cannot decide anything,
// and is meant to run at AUTHORING TIME — admission of a BurnInTest or
// BurnInProfile, a CI check over a repository of profiles, a linter in an
// editor — while the author is still there to fix them.
//
// That timing is the whole point. Every problem it reports is one that surfaces
// at verdict time as an ordinary-looking test outcome: a permanent failure that
// reads as a bad part, or a pass that was never really measured. By then a node
// has been condemned or accepted, the author is somewhere else, and the shape of
// the report gives nobody a reason to suspect the profile rather than the
// hardware. The same threshold rejected at admission costs one error message.
//
// It is advisory and it changes nothing about evaluation. Evaluate applies the
// thresholds it is given and still fails closed; this function does not filter,
// rewrite, or relax them, and a caller that ignores it gets exactly today's
// behaviour. An empty result means no problem THIS package can see — a
// threshold can still be wrong about the hardware in ways only its author knows.
//
// It reports every problem it finds rather than the first, including several on
// one threshold: an author fixing a profile should not have to rediscover them
// one run at a time.
//
// This is the KIND-AGNOSTIC form, and it stays that way: it applies exactly the
// checks that hold for any runner honouring the contract, so an unregistered
// metric name passes it clean. Where the caller knows which kind's runner will
// be asked for the metric, ValidateThresholdsForKind says more.
func ValidateThresholds(thresholds []contract.Threshold) []Problem {
	return ValidateThresholdsForKind(contract.KindCustom, thresholds)
}

// ValidateThresholdsForKind is ValidateThresholds plus the one check that
// cannot be made without knowing whose runner is about to be asked: whether an
// UNREGISTERED metric name is expected or is a gap.
//
// pkg/contract's registry is an open world on purpose, and this does not close
// it. An unregistered lowerCamelCase name is legal, it is what lets a runner
// report a new measurement without a release of this package, and on somebody
// else's runner it is the normal case — so for KindCustom, and for any kind this
// project does not ship (TestKind is an open enum), nothing is reported and the
// result is identical to ValidateThresholds.
//
// For a BUILT-IN kind the same silence is a trap. The runner, its parser and its
// metric names are all owned here, so a name the registry has never heard of is
// one of two things: a first-party measurement whose registry entry was
// forgotten, or a metric no runner emits at all — and the second fails closed on
// every node forever while reporting it in the shape of a hardware verdict. That
// is the failure #65 found, where a clockprobe gate on a metric whose values are
// "true"/"false"/"unknown" passed every check this package had.
//
// The finding is UNSOUND, never MALFORMED, and the severity is the whole
// argument. This cannot prove the metric is absent — it has not run the runner,
// and a first-party runner may legitimately emit an unregistered evidence metric
// that a stricter profile then gates on perfectly well. Advice is what an
// unprovable suspicion is worth. What makes it worth saying at all is that
// writing a THRESHOLD is the moment a name stops being incidental evidence and
// starts deciding acceptance, and a name this project owns and decides
// acceptance on belongs in the registry.
func ValidateThresholdsForKind(kind contract.TestKind, thresholds []contract.Threshold) []Problem {
	var problems []Problem

	for i, th := range thresholds {
		add := func(sev Severity, format string, args ...any) {
			problems = append(problems, Problem{
				Index:    i,
				Metric:   th.Metric,
				Severity: sev,
				Reason:   fmt.Sprintf(format, args...),
			})
		}

		// A name that fails the contract's grammar is not merely untidy: the
		// runner's parser drops metrics it cannot validate, so a threshold
		// naming one waits for a value that can never arrive and fails closed on
		// every node.
		nameErr := contract.ValidateMetricName(th.Metric)
		if nameErr != nil {
			add(SeverityMalformed,
				"%s; a metric whose name fails the contract grammar is dropped by the runner's parser, so this gate can never be satisfied", nameErr)
		}

		want, valErr := strconv.ParseFloat(th.Value, 64)
		switch {
		case th.Value == "" && th.FromBaseline != nil:
			// Resolution happens when the plan is pinned; reaching here means
			// nothing resolved it, and an empty value gates nothing.
			add(SeverityMalformed, "fromBaseline %q was never resolved to a value; a dispatcher resolves it when the plan is pinned", th.FromBaseline.Baseline)
		case valErr != nil:
			add(SeverityMalformed, "value %q is not numeric; a threshold value is compared as float64", th.Value)
		case math.IsNaN(want) || math.IsInf(want, 0):
			// "NaN" and "Inf" parse. NaN in particular compares false against
			// everything, which quietly turns NotEqual into a gate that always
			// passes.
			add(SeverityMalformed, "value %q is not a finite number; it cannot express a bound", th.Value)
		}

		switch th.Comparison {
		case contract.GTE, contract.LTE:
			// A floor or a ceiling on any metric is sound; the pair of them is
			// how a continuous quantity gets a band.

		case contract.EQ, contract.NEQ:
			// The intended use is a dimensionless counter against a whole
			// number: eccErrors Equal 0. Anything else is asking a continuous
			// quantity to reproduce a decimal string exactly.
			unit := contract.UnitOf(th.Metric)
			switch {
			case unit != contract.UnitNone:
				add(SeverityUnsound,
					"%s and %s compare exactly, with no tolerance, and %q carries the unit %q — it is a continuous measurement, and no run reproduces a decimal exactly, so this gate fails on every healthy node and the failure reads as a hardware verdict. Use %s and/or %s (both, for a band); reserve exact comparison for dimensionless counters such as eccErrors",
					contract.EQ, contract.NEQ, th.Metric, unit, contract.GTE, contract.LTE)
			case valErr == nil && want != math.Trunc(want):
				add(SeverityUnsound,
					"%s and %s compare exactly, and the value %q is not a whole number; exact comparison is for dimensionless counters, whose values are integers. Use %s and/or %s to gate a fractional quantity",
					contract.EQ, contract.NEQ, th.Value, contract.GTE, contract.LTE)
			}

		default:
			add(SeverityMalformed,
				"comparison %q is not one of %s, %s, %s, %s; an unrecognised comparison fails closed, so this gate fails on every node",
				th.Comparison, contract.GTE, contract.LTE, contract.EQ, contract.NEQ)
		}

		// A predicted value is a deliberately loose BOUND derived from
		// specifications (pkg/hwcatalog/predict). An exact comparison is not a
		// bound: a count the catalog states (deviceCount Equal 8) or a counter
		// that must be zero is a fact, and marking it predicted would label a
		// fact's pass provisional. Advice, because the gate still evaluates.
		switch th.Provenance {
		case "":
		case contract.ProvenancePredicted:
			if th.Comparison == contract.EQ || th.Comparison == contract.NEQ {
				add(SeverityUnsound,
					"provenance %q marks a bound derived from specifications, and %s is not a bound. An exact count or a zero counter is a fact: write it without provenance, and keep %q for %s/%s gates",
					th.Provenance, th.Comparison, contract.ProvenancePredicted, contract.GTE, contract.LTE)
			}
		default:
			add(SeverityUnsound,
				"provenance %q is not recognised (the only value is %q); the gate evaluates, but no report can say what its value is worth",
				th.Provenance, contract.ProvenancePredicted)
		}

		// A metric this project's own runner is being asked for, that this
		// project's own registry does not list. See the doc comment for why this
		// is advice and why it is asked only of a built-in kind.
		//
		// Skipped when the name already failed the grammar: "and it is not
		// registered" adds nothing to "the parser will drop it", and a second
		// finding on one typo is how a check earns its reputation for noise.
		if _, registered := contract.Lookup(th.Metric); !registered && nameErr == nil && kind.IsBuiltIn() && !isManifestDerived(th.Metric) {
			add(SeverityUnsound,
				"%q is not in the metric registry, and %q is a kind whose runner this project ships. Either it is a first-party measurement whose entry in pkg/contract was forgotten — register it, since gating on a name is what promotes it from evidence to acceptance — or no runner emits it, in which case this gate is never satisfied, fails every node forever, and reports it in the shape of a hardware verdict. The registry stays open for runners this project does not ship: on kind %q an unregistered name is expected and nothing is said about it",
				th.Metric, kind, contract.KindCustom)
		}

		// A name this kind's runner used to report and no longer does. The gate
		// is never satisfied — nothing arrives under the old name — so it fails
		// closed on every node, and the report reads as a hardware verdict.
		if repl, retired := contract.ReplacementFor(kind, th.Metric); retired {
			add(SeverityUnsound,
				"kind %q no longer reports %q; the measurand this gate meant is now %q. %q is a different quantity on the kinds that still report it, so this gate is never satisfied on %q and fails every node, and the failure reads as a hardware verdict. Rename the metric to %q",
				kind, th.Metric, repl, th.Metric, kind, repl)
		}

		// A metric the registry marks MayBeUnmeasurable is n/a — a positive
		// claim, never an omission — on EVERY single-device node: a
		// cross-device spread ("nothing to spread across") or a peer-bandwidth
		// matrix (no peer path with one accelerator). The default applicability
		// is Required, which fails closed on n/a. A profile that gates one of
		// these and forgets RequiredIfMeasurable therefore fails every healthy
		// single-device node forever, on the one phase that is never retried,
		// and the failure reads as a hardware verdict. Advice, not a refusal:
		// on a multi-GPU node the same gate is exactly right (#405). See
		// docs/dev/multi-device.md.
		//
		// Deliberately does NOT cover eccErrors/remappedRows, which are n/a
		// only on SOME SKUs (a part with no ECC subsystem) rather than on
		// every single-device node — see Metric.MayBeUnmeasurable's own
		// comment for why flagging those would be noise on the common case.
		if contract.MayBeUnmeasurable(th.Metric) && applicabilityOf(th) != contract.RequiredIfMeasurable {
			add(SeverityUnsound,
				"%q is n/a on every single-device node (a positive claim, not an omission); its applicability is %s, which fails closed on n/a, so this gate fails every healthy single-device node forever and the failure reads as a hardware verdict. Set applicability: %s, under which an n/a is reported as not evaluated",
				th.Metric, applicabilityOf(th), contract.RequiredIfMeasurable)
		}

		// The registry's own opinion about what may decide acceptance. An
		// unregistered name answers true — a third-party runner's author knows
		// what their measurement means and this package does not.
		if !contract.SafeToThresholdOn(th.Metric) {
			reason := "the metric registry classifies it as evidence rather than acceptance"
			if m, ok := contract.Lookup(th.Metric); ok && m.Description != "" {
				reason = m.Description
			}
			add(SeverityUnsound,
				"%q is recorded as evidence and is not safe to decide acceptance on: %s", th.Metric, reason)
		}
	}

	return problems
}

// isManifestDerived reports whether name is what ApplyManifest derives from a
// REGISTERED metric (cpuModel -> cpuModelConformant). The pair is the
// registry's own name plus a suffix this package defines, and the derived
// value is always 1 or 0, so a gate on it is neither a forgotten registry
// entry nor a gate no runner can satisfy: it is satisfied exactly when the
// profile carries a manifest component for the base name, which is checked
// where the manifest is.
func isManifestDerived(name string) bool {
	base, ok := strings.CutSuffix(name, conformantSuffix)
	if !ok || base == "" {
		return false
	}
	_, registered := contract.Lookup(base)
	return registered
}
