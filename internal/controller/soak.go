package controller

import (
	"fmt"
	"hash/fnv"
	"math"
	"sort"
	"strconv"
	"strings"

	burninv1alpha1 "github.com/baldwinSPC/glimmer-burnin/api/v1alpha1"
	"github.com/baldwinSPC/glimmer-burnin/pkg/contract"
	"github.com/baldwinSPC/glimmer-burnin/pkg/engine"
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
	if segmentSeconds(spec) == 0 {
		return nil
	}
	// The first segment's pod is created before its result is opened
	// (podLauncher.Start), so no result is segment 0 with no history. Handing
	// it no seed would run it on the original operands, which no later
	// segment repeats, and a soak of N segments would then be compared N-3
	// times instead of N-2.
	if res == nil {
		res = &burninv1alpha1.TestResult{}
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

// ─── Per-device reference drift ───────────────────────────────────────────────

const (
	referenceDeviceDigestsMetric = "referenceDeviceDigests"
	referenceDriftDevicesMetric  = "referenceDriftDevices"
	referenceDriftWorstMetric    = "referenceDriftWorstDeviceIndex"
)

// foldReferenceDevices compares one clean segment's per-device reference
// digests with those of the segment the runner compared its node digest with,
// and names the device that drifted (#763).
//
// referenceDigest is one value per node: when it moves, referenceDrift says
// SOME device computed a different answer, and nothing says which. The runner
// also prints each device's own digest (referenceDeviceDigests), and this
// compares them device by device. The prior is chosen as segmentRunnerEnv
// chose the carry: the most recent PASSING attempt before this one that ran the
// same seed, so the per-device answer is about the same pair of segments as
// the runner's node-level one. history is the attempt list without this
// segment's own attempt.
//
// The result is two evidence metrics kept in the aggregate, as the slope state
// is: referenceDriftDevices, each compared device's count of drifted segments,
// and referenceDriftWorstDeviceIndex, the device with the most (ties go to the
// lowest index), present only once one has drifted. Nothing is recorded when
// no comparison happened: no seed, a value that does not parse on either side
// (an older image printed none), or no device in common. A device present in
// only one of the two segments is not compared, never counted as drifted: its
// absence is the plan's business, and the node digest is not printed over a
// partial set in the first place.
func foldReferenceDevices(agg, segment map[string]string, history []burninv1alpha1.TestAttempt) map[string]string {
	seed := segment["referenceSeed"]
	if seed == "" {
		return agg
	}
	cur, ok := parseDeviceDigests(segment[referenceDeviceDigestsMetric])
	if !ok {
		return agg
	}
	var prior map[int]uint64
	for i := len(history) - 1; i >= 0; i-- {
		a := history[i]
		if a.Phase != burninv1alpha1.RunPassed || a.Metrics["referenceSeed"] != seed {
			continue
		}
		prior, ok = parseDeviceDigests(a.Metrics[referenceDeviceDigestsMetric])
		if !ok {
			return agg
		}
		break
	}
	if prior == nil {
		return agg
	}
	counts := parseDeviceCounts(agg[referenceDriftDevicesMetric])
	compared := false
	for idx, digest := range cur {
		was, ok := prior[idx]
		if !ok {
			continue
		}
		compared = true
		if digest != was {
			counts[idx]++
		} else if _, seen := counts[idx]; !seen {
			counts[idx] = 0
		}
	}
	if !compared {
		return agg
	}
	out := make(map[string]string, len(agg)+2)
	for k, v := range agg {
		out[k] = v
	}
	out[referenceDriftDevicesMetric] = formatDeviceCounts(counts)
	delete(out, referenceDriftWorstMetric)
	if idx, ok := worstDriftDevice(counts); ok {
		out[referenceDriftWorstMetric] = strconv.Itoa(idx)
	}
	return out
}

// parseDeviceDigests reads "idx:digest,idx:digest". Strict, as the runner's
// own parse of the carried node digest is: a non-negative index, a decimal
// digest within 52 bits, no index twice, and anything else refuses the whole
// value, because a half-read list would compare devices that are not there.
func parseDeviceDigests(raw string) (map[int]uint64, bool) {
	if raw == "" {
		return nil, false
	}
	out := map[int]uint64{}
	for _, part := range strings.Split(raw, ",") {
		k, v, ok := strings.Cut(part, ":")
		if !ok {
			return nil, false
		}
		idx, err := strconv.Atoi(k)
		if err != nil || idx < 0 || strconv.Itoa(idx) != k {
			return nil, false
		}
		d, err := strconv.ParseUint(v, 10, 64)
		if err != nil || d > maxReferenceDigest || strconv.FormatUint(d, 10) != v {
			return nil, false
		}
		if _, dup := out[idx]; dup {
			return nil, false
		}
		out[idx] = d
	}
	return out, true
}

// parseDeviceCounts reads the persisted "idx:count,…". It is the operator's
// own bookkeeping, so an entry that does not parse is dropped rather than
// failing the fold, as parseSlopeStates does.
func parseDeviceCounts(raw string) map[int]int {
	out := map[int]int{}
	for _, part := range strings.Split(raw, ",") {
		k, v, ok := strings.Cut(part, ":")
		if !ok {
			continue
		}
		idx, err1 := strconv.Atoi(k)
		n, err2 := strconv.Atoi(v)
		if err1 != nil || err2 != nil || idx < 0 || n < 0 {
			continue
		}
		out[idx] = n
	}
	return out
}

// formatDeviceCounts renders the counts in index order, so the stored string
// is deterministic.
func formatDeviceCounts(counts map[int]int) string {
	idxs := make([]int, 0, len(counts))
	for idx := range counts {
		idxs = append(idxs, idx)
	}
	sort.Ints(idxs)
	parts := make([]string, 0, len(idxs))
	for _, idx := range idxs {
		parts = append(parts, strconv.Itoa(idx)+":"+strconv.Itoa(counts[idx]))
	}
	return strings.Join(parts, ",")
}

// worstDriftDevice is the device with the most drifted segments, ties to the
// lowest index; false while none has drifted.
func worstDriftDevice(counts map[int]int) (int, bool) {
	best, bestIdx := 0, 0
	for idx, n := range counts {
		if n > best || (n == best && n > 0 && idx < bestIdx) {
			best, bestIdx = n, idx
		}
	}
	return bestIdx, best > 0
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
	// The fold itself is pkg/contract's, shared with `burnin run`, which folds
	// a journalled soak per container. Two implementations would be two
	// answers about the same soak.
	return contract.FoldMetrics(kind, agg, next)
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
	return contract.FoldUnmeasurable(prior, declared, agg)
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
	counts := verdict.WindowedCounts(metrics)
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
// all yet, by engine.SoakMeasured over what status keeps: a completed segment,
// the aggregate, an errored segment's fault counts, or an earlier attempt that
// reported anything. A Skip after that is not "this test does not apply" — the
// devices were there and were measured — so the loop fails the soak instead.
func soakMeasured(res *burninv1alpha1.TestResult) bool {
	prior := []map[string]string{res.AggregatedMetrics, res.InterruptedFaults}
	// The attempt being settled is the last one and is excluded: it is the
	// Skip. Non-passing attempts are never truncated, so an errored segment
	// that reported metrics is still here to be seen.
	for i := 0; i < len(res.Attempts)-1; i++ {
		prior = append(prior, res.Attempts[i].Metrics)
	}
	return engine.SoakMeasured(res.SegmentsCompleted, prior...)
}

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
