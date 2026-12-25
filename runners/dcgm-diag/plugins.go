// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package main

// The two level-4 plugins this runner reports under their own names (#659).
//
// This is a deliberate, owner-decided exception to "the runner holds no list
// of plugin names" (README, "Enabling gated plugins"). That rule is about the
// ALLOWLIST: which plugins may run stays DCGM's decision, and nothing here
// changes it. What the exception adds is a named RESULT for the two plugins
// that only level 4 runs. Without one, a level-4 profile has no way to say
// "pulse_test and memtest ran and passed": diagTestsFailed counts failures,
// so a run in which DCGM silently left both out — a level that fell back to 3,
// a SKU allowlist that gated them off — reads exactly like a run in which they
// passed.
//
// Each plugin gets two keys:
//
//   - <plugin>_result, the outcome as a word (pass, fail, warn, skip,
//     not_run). A LABEL, so it is registered as Evidence.
//   - <plugin>_passed, 1 when the outcome is pass and 0 for any other outcome
//     DCGM reported. Gate it Equal 1. The outcome is pass only when the plugin
//     passed on EVERY GPU: passed on some and skipped on the rest is skip
//     (#1268), so a gate on it cannot be met by one GPU of eight.
//
// BOTH ARE OMITTED when the document has no result for the plugin at all. That
// is the fail-closed half: a Required gate on diagPulseTestPassed then fails a
// run that never attempted the plugin, instead of reading a 0 or a 1 nobody
// measured.
//
// Names are matched on reduceKey, so DCGM 4's plugin names ("pulse_test",
// "memtest", nvvs/include/PluginStrings.h) and the display spellings DCGM's
// own test suite also resolves ("pulse test", modules/diag/tests) land on the
// same plugin.
type namedPlugin struct {
	reduced   string // reduceKey of the DCGM plugin name
	resultKey string
	passedKey string
}

var namedPlugins = []namedPlugin{
	{reduced: "pulsetest", resultKey: keyPulseTestResult, passedKey: keyPulseTestPassed},
	{reduced: "memtest", resultKey: keyMemtestResult, passedKey: keyMemtestPassed},
}

// pluginOutcome is the aggregated outcome of every subtest whose name reduces
// to `reduced`, after the #304 excusal: a failure whose every finding was a
// node setting or an unreadable field is "not_run", as it is in Counts.
// ok is false when the document holds no such subtest.
func (r *diagResults) pluginOutcome(reduced string, excused map[string]bool) (string, bool) {
	found := false
	worst := statusSkip
	for _, name := range r.order {
		if reduceKey(name) != reduced {
			continue
		}
		st := r.tests[name]
		if st == statusFail && excused[name] {
			st = statusNotRun
		}
		if !found || st > worst {
			worst = st
		}
		found = true
	}
	if !found {
		return "", false
	}
	// Passed on some GPUs and skipped on others is not "passed on every GPU"
	// (#1268): the per-GPU max ranks Skip below Pass, so it is undone here.
	if worst == statusPass && r.anySkipped(reduced) {
		worst = statusSkip
	}
	return outcomeWord(worst), true
}

// anySkipped reports whether DCGM skipped any subtest whose name reduces to
// reduced on at least one GPU.
func (r *diagResults) anySkipped(reduced string) bool {
	for name := range r.skippedOn {
		if reduceKey(name) == reduced {
			return true
		}
	}
	return false
}

// outcomeWord is the label printed for a status. "not_run" rather than
// status.String()'s "not run", so the value is one token.
func outcomeWord(s status) string {
	if s == statusNotRun {
		return "not_run"
	}
	return s.String()
}

// reportNamedPlugins prints the named-plugin keys for whichever of the two
// plugins the document reported.
func reportNamedPlugins(rep *report, res *diagResults, c diagCounts) {
	excused := make(map[string]bool, len(c.ExcusedNames))
	for _, n := range c.ExcusedNames {
		excused[n] = true
	}
	for _, p := range namedPlugins {
		word, ok := res.pluginOutcome(p.reduced, excused)
		if !ok {
			continue
		}
		rep.set(p.resultKey, word)
		if word == outcomeWord(statusPass) {
			rep.setInt(p.passedKey, 1)
		} else {
			rep.setInt(p.passedKey, 0)
		}
	}
}
