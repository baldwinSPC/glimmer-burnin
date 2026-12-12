package controller

import (
	"fmt"
	"hash/fnv"
	"math"
	"sort"
	"strconv"

	burninv1alpha1 "github.com/baldwinSPC/glimmer-burnin/api/v1alpha1"
	"github.com/baldwinSPC/glimmer-burnin/pkg/contract"
	"github.com/baldwinSPC/glimmer-burnin/pkg/verdict"
	corev1 "k8s.io/api/core/v1"
)

// ─── Segmented soaks ──────────────────────────────────────────────────────────
//
// A soak is divided into a sequence of shorter pod executions so that an
// eviction, a drain, a kubelet restart or a reboot costs ONE SEGMENT rather than
// the whole run. See BurnInTestSpec.Soak for what the field promises; this file
// holds the arithmetic and the folding, and completeAttempt holds the decision.
//
// The decision is deliberately NOT here. There is exactly one place a verdict is
// rendered for both Node and Pair scope, and adding a second — even one that
// only decides "keep going" — would be the beginning of two answers to the same
// question. Everything in this file is pure: it computes windows, folds maps and
// says which violations are provable, and none of it writes a phase.

// minSegmentSeconds is the floor SoakSpec.SegmentSeconds is validated against.
//
// It is enforced HERE as well as by the CRD's Minimum marker, because the
// reconciler must not assume apiserver defaulting or validation has happened: a
// run built in Go, or one pinned before this field existed, still has to be
// executed under the policy the field documentation promises. A one-second
// segment on a seven-day soak is 604,800 pod creations.
const minSegmentSeconds int32 = 300

// keptPassingSegments is how many uneventful segments stay in the attempt
// history. See TestResult.TruncatedAttempts for what this bounds and why it is
// safe: the verdict reads the persisted aggregate, never the attempt list.
const keptPassingSegments = 16

// segmentSeconds is one segment's window, or 0 when the test is not segmented.
func segmentSeconds(spec *burninv1alpha1.BurnInTestSpec) int32 {
	if spec.Soak == nil || spec.Soak.SegmentSeconds <= 0 {
		return 0
	}
	return spec.Soak.SegmentSeconds
}

// segmentsRequired is how many pod executions a test's soak divides into, or 0
// when it is not segmented.
//
// It rounds UP, and every segment is a full window, so a soak runs at least the
// duration it asked for and may overrun by less than one segment. The
// alternative — a short remainder segment — is worse twice over: it is below the
// floor SegmentSeconds exists to enforce, and a counter summed over a
// ten-second window is not comparable to the same counter summed over a
// fifteen-minute one, which is exactly what the Sum aggregation rule assumes.
func segmentsRequired(spec *burninv1alpha1.BurnInTestSpec) int32 {
	seg := segmentSeconds(spec)
	if seg <= 0 {
		return 0
	}
	duration := spec.DurationSeconds
	if duration <= 0 {
		duration = defaultDurationSeconds
	}
	n := duration / seg
	if duration%seg != 0 {
		n++
	}
	if n < 1 {
		n = 1
	}
	return n
}

// abortEarly reports whether this test asked to stop the moment the aggregate
// provably violates a gate. Nil is false: ending a soak early is a decision an
// author makes, never a default.
func abortEarly(spec *burninv1alpha1.BurnInTestSpec) bool {
	return spec.Soak != nil && spec.Soak.AbortEarly != nil && *spec.Soak.AbortEarly
}

// executionDurationSeconds is how long ONE POD of this test runs for.
//
// This is the single place the segment window reaches the cluster, and both
// consumers must read it or they disagree about the same pod: podForTest sizes
// BURNIN_DURATION_SECONDS and activeDeadlineSeconds from it, and podOverdue
// sizes the operator-side window it reaps an unschedulable pod after. A
// segmented soak whose pod deadline came from the whole duration would be
// segmented in name only — the eviction would still cost the week, because
// nothing would end the pod at its segment boundary.
func executionDurationSeconds(spec *burninv1alpha1.BurnInTestSpec) int32 {
	if seg := segmentSeconds(spec); seg > 0 {
		return seg
	}
	if spec.DurationSeconds > 0 {
		return spec.DurationSeconds
	}
	return defaultDurationSeconds
}

// ─── Reference carry and operand seeds ────────────────────────────────────────

const (
	referenceDigestEnv = "BURNIN_SOAK_REFERENCE_DIGEST"
	segmentSeedEnv     = "BURNIN_SOAK_SEGMENT_SEED"
)

// maxReferenceDigest is the largest value the runner emits: 52 bits, so the
// digest is an exact integer in a float64 and survives the metric pipeline.
const maxReferenceDigest = uint64(1)<<52 - 1

// seedVariants is how many distinct operand sets a soak cycles through. A
// digest is only comparable with one computed from the SAME operands, so the
// seed repeats every seedVariants segments and each segment is compared with
// the last one that used its seed. It has to stay below the passing attempts
// the history keeps (keptPassingSegments) or the previous same-seed segment
// would already be truncated away.
const seedVariants = 2

// segmentSeed derives a segment's operand seed from the run's identity and the
// segment index. Stable across a retry of the same segment, different between
// runs, and never 0 (0 means "the original operands" to a runner).
func segmentSeed(uid string, index int32) uint32 {
	h := fnv.New32a()
	_, _ = fmt.Fprintf(h, "%s/%d", uid, index%seedVariants)
	if v := h.Sum32(); v != 0 {
		return v
	}
	return 1
}

// segmentRunnerEnv is the env a segmented soak's next pod gets: this segment's
// operand seed, and the digest the last segment with the SAME seed produced.
//
// The reference GEMM is recomputed from deterministic operands in every pod, so
// within one process it can only agree with itself; carrying it across
// segments is what lets a part that starts computing a different answer be seen
// at all, and varying the operands stops a part passing by being good at one
// fixed matrix. The digest is read from the attempt history (each attempt
// records the seed it ran), so an errored segment, which contributes nothing,
// leaves its retry comparing against the same prior.
//
// A digest that does not parse is not carried: handing a runner something it
// cannot read would turn a bookkeeping gap into an Error, and the missing
// comparison already fails closed at a gate on referenceChecked.
func segmentRunnerEnv(uid string, spec *burninv1alpha1.BurnInTestSpec, res *burninv1alpha1.TestResult) []corev1.EnvVar {
	if res == nil || segmentSeconds(spec) == 0 {
		return nil
	}
	seed := segmentSeed(uid, res.SegmentsCompleted)
	seedStr := strconv.FormatUint(uint64(seed), 10)
	env := []corev1.EnvVar{{Name: segmentSeedEnv, Value: seedStr}}
	for i := len(res.Attempts) - 1; i >= 0; i-- {
		a := res.Attempts[i]
		if a.Phase != burninv1alpha1.RunPassed || a.Metrics["referenceSeed"] != seedStr {
			continue
		}
		v, err := strconv.ParseUint(a.Metrics["referenceDigest"], 10, 64)
		if err == nil && v <= maxReferenceDigest {
			env = append(env, corev1.EnvVar{Name: referenceDigestEnv, Value: strconv.FormatUint(v, 10)})
		}
		break
	}
	return env
}

// ─── Folding ──────────────────────────────────────────────────────────────────

// foldMetrics combines one clean segment's metrics into the running aggregate.
//
// HOW a metric combines is declared beside its NAME, in
// pkg/contract.AggregationFor, and is never decided here. That is the whole
// reason the hint exists: a per-metric switch inside the reconciler would be
// contract-shaped knowledge in the one place this project keeps it out of, and
// it would have to be rewritten by anyone adding a metric. An unregistered name
// answers Last, which is the honest default for EVIDENCE — inventing Sum
// semantics for somebody else's measurement would be this operator deciding
// what it means — and validateSoak refuses a segmented soak that GATES on one,
// because Last shows a gate only the final window.
//
// The kind is needed for exactly one rule: an Attribution-aggregated name
// (worstDeviceIndex, worstDevicePciBusId) travels with the window whose reading
// of the kind's contract.AttributionSubject the aggregate keeps, so the device
// named is the device behind the aggregated figure — see foldAttribution.
//
// The result is a fresh map. The aggregate is read back out of a persisted
// status and handed to the evaluator, and sharing it with whatever the caller
// passed in would let a later parse rewrite a verdict's inputs.
func foldMetrics(kind contract.TestKind, agg, next map[string]string) map[string]string {
	if len(next) == 0 {
		return agg
	}
	out := make(map[string]string, len(agg)+len(next))
	for name, raw := range agg {
		out[name] = raw
	}
	moves := attributionMoves(kind, agg, next)
	for name, raw := range next {
		rule := contract.AggregationFor(name)
		if rule == contract.AggAttribution {
			continue // foldAttribution, below, as a set
		}
		prior, seen := out[name]
		if !seen {
			out[name] = raw
			continue
		}
		out[name] = combineMetric(rule, prior, raw)
	}
	if moves {
		foldAttribution(out, next)
	}
	return out
}

// foldAttribution replaces the aggregate's attribution with this window's, AS A
// SET: a name this window did not report is removed rather than left behind, or
// an index from one window would sit beside a bus address from another and the
// two would name different slots.
func foldAttribution(out, next map[string]string) {
	for name := range out {
		if contract.AggregationFor(name) == contract.AggAttribution {
			if _, ok := next[name]; !ok {
				delete(out, name)
			}
		}
	}
	for name, raw := range next {
		if contract.AggregationFor(name) == contract.AggAttribution {
			out[name] = raw
		}
	}
}

// attributionMoves reports whether this window's attribution replaces the
// aggregate's: whether this window's reading of the kind's attribution subject
// is the one the aggregate now keeps.
//
// The rule mirrors combineMetric so the two can never disagree about which
// window won. A strictly lower reading under Min (higher under Max) moves it; a
// tie keeps the earlier window, as combineMetric keeps the earlier string; a
// non-finite reading poisons the subject from this window and so moves it, and
// once poisoned nothing moves it again. A window that did not report the
// subject cannot have set it and moves nothing — unless no window ever has, in
// which case there is no figure to follow and the attribution is simply the
// latest, which is the Last behaviour a kind with no subject gets too.
func attributionMoves(kind contract.TestKind, agg, next map[string]string) bool {
	subject, ok := contract.AttributionSubject(kind)
	if !ok {
		return true
	}
	rule := contract.AggregationFor(subject)
	if rule != contract.AggMin && rule != contract.AggMax {
		return true
	}
	b, nextHas := next[subject]
	a, aggHas := agg[subject]
	switch {
	case !nextHas:
		return !aggHas
	case !aggHas:
		return true
	}
	av, aOK := finiteValue(a)
	if !aOK {
		return false
	}
	bv, bOK := finiteValue(b)
	if !bOK {
		return true
	}
	if rule == contract.AggMin {
		return bv < av
	}
	return bv > av
}

// combineMetric applies one aggregation rule to two readings of one metric.
//
// Min and Max return one of the two ORIGINAL STRINGS rather than a reformatted
// number, so a runner's own spelling of its measurement survives the fold and a
// stored verdict still shows the value the runner printed.
//
// A value that is not a FINITE number poisons the metric for Sum, Min and Max,
// and the poison is deliberately sticky: a segment that produced something
// nothing can add or order has broken the evidence for that metric, and letting
// a later clean segment launder it away would turn a broken measurement into an
// acceptance. verdict.Evaluate fails such a value closed under every comparison,
// which is where the poison is meant to land. Last is exempt because Last means
// last — it is the rule for a nameplate or a lifetime total the runner reports
// absolutely, and there the newest reading is the answer.
func combineMetric(rule contract.Aggregation, prior, next string) string {
	switch rule {
	case contract.AggSum, contract.AggMin, contract.AggMax:
	default:
		return next
	}

	a, aOK := finiteValue(prior)
	if !aOK {
		return prior
	}
	b, bOK := finiteValue(next)
	if !bOK {
		return next
	}

	switch rule {
	case contract.AggSum:
		return strconv.FormatFloat(a+b, 'f', -1, 64)
	case contract.AggMin:
		if b < a {
			return next
		}
		return prior
	case contract.AggMax:
		if b > a {
			return next
		}
		return prior
	}
	return next
}

func finiteValue(raw string) (float64, bool) {
	v, err := strconv.ParseFloat(raw, 64)
	if err != nil || math.IsNaN(v) || math.IsInf(v, 0) {
		return 0, false
	}
	return v, true
}

// foldUnmeasurable accumulates what the runner DECLARED it could not measure.
//
// A name stays in the set only while no segment has produced a value for it: if
// one segment declared eccErrors unmeasurable and another reported it, the part
// evidently can measure it, and the gate applies to the aggregate. Keeping both
// claims would make verdict.Evaluate report the runner as self-contradictory,
// which would be this operator inventing a contradiction out of two honest
// readings of two different windows.
func foldUnmeasurable(prior []string, declared map[string]bool, agg map[string]string) []string {
	set := make(map[string]bool, len(prior)+len(declared))
	for _, name := range prior {
		set[name] = true
	}
	for name := range declared {
		set[name] = true
	}
	out := make([]string, 0, len(set))
	for name := range set {
		if _, measured := agg[name]; measured {
			continue
		}
		out = append(out, name)
	}
	sort.Strings(out)
	if len(out) == 0 {
		return nil
	}
	return out
}

// unmeasurableSet is the evaluator's shape of the accumulated declaration.
func unmeasurableSet(names []string) map[string]bool {
	if len(names) == 0 {
		return nil
	}
	out := make(map[string]bool, len(names))
	for _, name := range names {
		out[name] = true
	}
	return out
}

// ─── Aborting early ───────────────────────────────────────────────────────────

// provableViolations keeps only the violations of the aggregate SO FAR that no
// later segment could retract.
//
// This is what makes AbortEarly safe to have at all. The aggregate is a moving
// object: a Min falls as segments arrive, a Max rises, a Sum grows. A violation
// is provable exactly when the aggregation is monotone IN THE GATED DIRECTION,
// so the four cases below are the whole list and each is a one-line proof —
//
//	Sum under LessThanOrEqual   a count only grows, so a sum already over its
//	                            ceiling is over it forever.
//	Sum under Equal             once the sum has PASSED the value it can never
//	                            return to it; a sum still short of it can.
//	Min under GreaterThanOrEqual  a minimum only falls, so a floor already
//	                            broken stays broken. The worst window IS the
//	                            verdict, which is what Min means.
//	Max under LessThanOrEqual   a maximum only rises, so a ceiling already
//	                            exceeded stays exceeded.
//
// Everything else stays silent, and the case that matters is a Min-aggregated
// gauge under a ceiling: a later segment can pull the minimum back under the
// bound, so a violation seen at segment three is not a verdict. Aborting a week
// of burn-in on a reading the next fifteen minutes would have retracted is the
// wrong trade in both directions — it wastes the burn-in and it condemns the
// part.
//
// Only a MEASUREMENT violation qualifies. A metric no segment has reported yet
// is Evidence, not a shortfall, and a later segment may well report it; a broken
// threshold is Authoring and implicates no hardware at all. Fail-closed still
// applies at the END of the soak, where an absence really is final.
func provableViolations(
	agg map[string]string,
	out verdict.Outcome,
	thresholds []burninv1alpha1.Threshold,
) []verdict.Violation {
	var provable []verdict.Violation
	for _, v := range out.Violations {
		if v.Cause != verdict.CauseMeasurement {
			continue
		}
		if v.Index < 0 || v.Index >= len(thresholds) {
			continue
		}
		if monotoneBreach(agg, thresholds[v.Index]) {
			provable = append(provable, v)
		}
	}
	return provable
}

// monotoneBreach is the four-case proof above, applied to one threshold.
func monotoneBreach(agg map[string]string, th burninv1alpha1.Threshold) bool {
	switch contract.AggregationFor(th.Metric) {
	case contract.AggSum:
		switch th.Comparison {
		case burninv1alpha1.LTE:
			return true
		case burninv1alpha1.EQ:
			// Only once the sum is PAST the value. Short of it, the next segment
			// can still land on it exactly — which is the ordinary case for
			// `Equal 0`, where any sum above zero is already unreachable.
			got, gotOK := finiteValue(agg[contract.MeasuredKey(th.Metric, agg, nil)])
			want, wantOK := finiteValue(th.Value)
			return gotOK && wantOK && got > want
		}
	case contract.AggMin:
		return th.Comparison == burninv1alpha1.GTE
	case contract.AggMax:
		return th.Comparison == burninv1alpha1.LTE
	}
	return false
}

// ─── Attempt history ──────────────────────────────────────────────────────────

// truncateAttempts caps a segmented result's attempt history.
//
// It keeps the FIRST attempt, EVERY non-passing attempt, and the most recent
// keptPassingSegments passing ones; the rest are counted in TruncatedAttempts.
// A 72-hour soak at fifteen-minute segments is 288 attempt records, each with a
// metrics map, in a status that lives in etcd and is copied into a
// 900 KiB-capped ConfigMap sink.
//
// It is safe precisely because the verdict is read from AggregatedMetrics, which
// is persisted, and never from the attempt list. Two things it must never drop
// and does not: the non-passing attempts, which are already bounded by the retry
// budget and are the whole reason the history is worth keeping, and the LAST
// attempt, which nextAttempt reads to decide which segment comes next — dropping
// it would restart a seven-day soak at segment one.
//
// It applies to segmented results only. A repeated test's history is bounded by
// a RepeatCount its author wrote down; a soak's is derived from a duration and
// can be hundreds of records nobody asked for.
func truncateAttempts(res *burninv1alpha1.TestResult) {
	if res.SegmentsRequired <= 0 || len(res.Attempts) <= keptPassingSegments+1 {
		return
	}

	var passing []int
	for i := range res.Attempts {
		if i == 0 {
			continue
		}
		if res.Attempts[i].Phase == burninv1alpha1.RunPassed {
			passing = append(passing, i)
		}
	}
	drop := len(passing) - keptPassingSegments
	if drop <= 0 {
		return
	}
	dropped := make(map[int]bool, drop)
	for _, i := range passing[:drop] {
		dropped[i] = true
	}

	kept := make([]burninv1alpha1.TestAttempt, 0, len(res.Attempts)-drop)
	for i := range res.Attempts {
		if dropped[i] {
			continue
		}
		kept = append(kept, res.Attempts[i])
	}
	res.Attempts = kept
	res.TruncatedAttempts += int32(drop)
}

// ─── Interrupted segments ─────────────────────────────────────────────────────
//
// A segment can end without measuring its whole window and still have told us
// something about the part. Everything here is about keeping that evidence
// from being retried away, while never letting it make a soak look longer or
// cleaner than it was.

// segmentElapsedFloor is the share of its window a segment must have run to
// count as completed. The slack absorbs start-up and a runner rounding its own
// clock; anything shorter was cut off, whatever its exit code said.
const segmentElapsedFloor = 0.95

// shortSegment reports whether a segment that exited 0 ran for less than
// segmentElapsedFloor of its window, and if so, says so in words.
//
// Such a segment is an INTERRUPTED one and goes the Error way: it does not
// advance SegmentsCompleted and it contributes nothing to the aggregate,
// because counting it would shorten the soak by every early exit, which is
// the failure segmentation exists to prevent. Without this a runner that exits
// 0 after a few seconds (a crash path that forgot its exit code, a kind that
// ignores BURNIN_DURATION_SECONDS) counted a full segment each time.
//
// It reads the runner's own elapsedS. A value that is present but not a finite
// number is short: nothing can say the window was run. An ABSENT value is not
// judged here, because a custom runner is not obliged to report one; the
// verdict's own thresholds are where that absence is gated.
func shortSegment(spec *burninv1alpha1.BurnInTestSpec, metrics map[string]string) (bool, string) {
	seg := segmentSeconds(spec)
	if seg <= 0 {
		return false, ""
	}
	raw, reported := metrics[elapsedMetric]
	if !reported {
		return false, ""
	}
	floor := segmentElapsedFloor * float64(seg)
	got, ok := finiteValue(raw)
	if !ok {
		return true, fmt.Sprintf("segment exited 0 but reported %s=%q, which is not a duration — "+
			"counted as interrupted, not completed", elapsedMetric, raw)
	}
	if got >= floor {
		return false, ""
	}
	return true, fmt.Sprintf("segment exited 0 after %gs of its %ds window (below the %.0fs floor) — "+
		"counted as interrupted, not completed", got, seg, floor)
}

// elapsedMetric is the canonical name a runner's own run length is reported as.
const elapsedMetric = "elapsedS"

// foldInterrupted adds an interrupted segment's windowed counts to
// InterruptedFaults. Every other metric it reported is dropped: it describes a
// partial window and nothing may be averaged or floored from it.
func foldInterrupted(res *burninv1alpha1.TestResult, metrics map[string]string) {
	counts := make(map[string]string)
	for name, raw := range metrics {
		if verdict.IsWindowedCount(name) {
			counts[name] = raw
		}
	}
	if len(counts) == 0 {
		return
	}
	res.InterruptedFaults = foldMetrics(res.Kind, res.InterruptedFaults, counts)
}

// interruptedBreaches returns the gates that the soak's faults so far break
// beyond retraction, counting the faults of interrupted segments as well as
// the clean ones. verdict.InterruptedFaults reads only windowed counts under a
// ceiling, which is what makes adding the interrupted counts safe: they can
// make a part fail, never pass.
func interruptedBreaches(t plannedTest, res *burninv1alpha1.TestResult) []verdict.Violation {
	if len(res.InterruptedFaults) == 0 {
		return nil
	}
	return verdict.InterruptedFaults(foldMetrics(res.Kind, res.AggregatedMetrics, res.InterruptedFaults), t.Spec.Thresholds)
}

// soakMeasured reports whether a segmented soak has measured this hardware at
// all yet: a completed segment, or an interrupted one that reported anything.
// A Skip after that is not "this test does not apply" — the devices were there
// and were measured — so completeAttempt fails the soak instead.
func soakMeasured(res *burninv1alpha1.TestResult) bool {
	if res.SegmentsCompleted > 0 || len(res.AggregatedMetrics) > 0 || len(res.InterruptedFaults) > 0 {
		return true
	}
	// The attempt being settled is the last one and is excluded: it is the
	// Skip. Non-passing attempts are never truncated, so an errored segment
	// that reported metrics is still here to be seen.
	for i := 0; i < len(res.Attempts)-1; i++ {
		if len(res.Attempts[i].Metrics) > 0 {
			return true
		}
	}
	return false
}

// devicesLostMessage explains a Skip that arrived after the soak had measured.
const devicesLostMessage = "DevicesLostDuringSoak: segment %d of %d reported that this test does not apply " +
	"(%s), after %d segment(s) had already measured this hardware. The devices were there and were " +
	"measured; a device that disappears mid-soak is a hardware failure, not a test out of scope"

// ─── Plan-time refusals ───────────────────────────────────────────────────────

// validateSoak refuses a segmented test that could not mean what it says.
//
// Every rule refuses at START, before a node is cordoned, for the reason
// validateTopology does: a soak that is wrong about its own arithmetic does not
// fail loudly, it produces a plausible-looking verdict about a burn-in that did
// not happen, and days later.
func validateSoak(t plannedTest) error {
	s := t.Spec.Soak
	if s == nil {
		return nil
	}
	if t.Spec.Kind.BurstOnly() {
		return fmt.Errorf(
			"test %q sets spec.soak but kind %q is burst-only: its runner does one bounded burst of work and "+
				"ignores BURNIN_DURATION_SECONDS entirely, so segmenting it would run the same millisecond-long "+
				"measurement over and over and report it as a soak. Pair it with a duration-bearing kind in the "+
				"profile instead — a burst is a correctness gate and a soak is a different test",
			t.Name, t.Spec.Kind)
	}
	if !t.Spec.Kind.CanSoak() {
		return fmt.Errorf(
			"test %q sets spec.soak but kind %q does not sustain load for a window: only kinds that fill "+
				"the duration they are given can be segmented, and segmenting any other would count every short "+
				"run as a full segment. Pair it with a soak kind in the profile instead",
			t.Name, t.Spec.Kind)
	}
	if s.SegmentSeconds < minSegmentSeconds {
		return fmt.Errorf(
			"test %q sets spec.soak.segmentSeconds to %d, below the %d-second floor — a segment boundary costs a "+
				"pod teardown, a pod creation and a scheduling round-trip, and below that the run spends more time "+
				"changing pods than measuring hardware",
			t.Name, s.SegmentSeconds, minSegmentSeconds)
	}
	if t.Spec.DurationSeconds <= 0 {
		return fmt.Errorf(
			"test %q sets spec.soak but no spec.durationSeconds — a soak that does not say how long it soaks cannot "+
				"be divided into segments, and defaulting it would decide the length of somebody's burn-in for them",
			t.Name)
	}
	if s.SegmentSeconds > t.Spec.DurationSeconds {
		return fmt.Errorf(
			"test %q asks for %d-second segments of a %d-second soak — a segment longer than the soak is a soak "+
				"that burns the fleet longer than it was asked to; lower spec.soak.segmentSeconds, or raise "+
				"spec.durationSeconds to what you actually want burned in",
			t.Name, s.SegmentSeconds, t.Spec.DurationSeconds)
	}
	for _, th := range t.Spec.Thresholds {
		if _, registered := contract.Lookup(th.Metric); registered {
			continue
		}
		return fmt.Errorf(
			"test %q is a segmented soak that gates on %q, which is not in the metric registry, so nothing has "+
				"declared how it combines across segments. The fold would keep only the LAST segment's reading — a "+
				"count of faults in hour two would be invisible to a gate evaluated after hour seven — and choosing "+
				"Sum, Min or Max on the runner's behalf would be this operator deciding what somebody else's "+
				"measurement means. Register %q in pkg/contract with its Aggregation, gate it in an unsegmented "+
				"test, or drop the threshold",
			t.Name, th.Metric, th.Metric)
	}
	if n := repeatsRequired(&t.Spec); n > 1 {
		return fmt.Errorf(
			"test %q sets both spec.soak and spec.repeatCount %d, and this operator will not guess which one the "+
				"verdict is about — a repeat re-runs a whole test and ANDs the verdicts, while a segment is one "+
				"window of a single verdict rendered over the aggregate. Express the length you want as "+
				"spec.durationSeconds and leave repeatCount at 1",
			t.Name, n)
	}
	return nil
}

// soakElapsedFloorPct is how much of its window a segment must have run, in
// percent. It is the 0.95 the elapsedS gate documented on SoakSpec has always
// used, applied to every soak instead of left to the author.
const soakElapsedFloorPct = 95

// withSoakElapsedFloor returns the test's spec with the implicit elapsedS floor
// added when it is segmented, and the spec unchanged otherwise.
//
// A segment that exits 0 after a few seconds would otherwise advance
// SegmentsCompleted exactly as a full window does, so a runner that gave up
// early could pass a week-long soak. elapsedS sums across segments, so the floor
// is the window times the segment count: every segment is held to its own share
// of it. The floor is added to the PINNED plan rather than checked in the
// reconciler so it is part of the thresholds the verdict reads, is visible in
// the plan, and cannot be bypassed by a code path that forgets it. The Thresholds
// slice is copied; the profile's own is never written to.
func withSoakElapsedFloor(spec burninv1alpha1.BurnInTestSpec) burninv1alpha1.BurnInTestSpec {
	n := segmentsRequired(&spec)
	if n == 0 {
		return spec
	}
	floor := int64(n) * int64(segmentSeconds(&spec)) * soakElapsedFloorPct / 100
	th := make([]burninv1alpha1.Threshold, 0, len(spec.Thresholds)+1)
	th = append(th, spec.Thresholds...)
	spec.Thresholds = append(th, burninv1alpha1.Threshold{
		Metric:     "elapsedS",
		Comparison: burninv1alpha1.GTE,
		Value:      strconv.FormatInt(floor, 10),
	})
	return spec
}
