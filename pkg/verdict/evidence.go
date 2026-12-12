package verdict

// ReasonNoEvidence is why a run whose results contain no failure and no error
// still did not pass: on at least one target node, not enough REQUIRED tests
// settled Passed to say anything about the hardware.
const ReasonNoEvidence = "NoEvidence"

// DefaultMinimumEvidence is how many required test executions must settle
// Passed on each target node when a profile does not say: one.
const DefaultMinimumEvidence = 1

// Evidence is one settled test result as the run-level verdict sees it.
//
// It is deliberately three facts and no phase type, so that this package stays
// free of api/v1alpha1 (#274): the run verdict only needs to know whether the
// result was a required Pass and which machines it is about.
type Evidence struct {
	// Required is the profile's flag for the test this result came from.
	Required bool
	// Passed is true only for a result that settled Passed. Skipped, Failed
	// and Error are all false here: none of them is a measurement that cleared
	// the acceptance bar.
	Passed bool
	// Nodes are the machines the result is about — one at Node scope, every
	// endpoint at Pair or Group scope.
	Nodes []string
}

// NodesWithoutEvidence returns, in target order, the targets on which fewer
// than minimum required executions settled Passed.
//
// This is the rule that stops a run from passing on nothing measured. Without
// it a run whose every required test SKIPPED on a node — or a profile whose
// tests are all optional — has no Failed and no Error result, and so reads as
// Passed: an acceptance record for hardware no acceptance test ran on. A skip
// is the runner's honest "this does not apply here", and it stays out of the
// failure count; what it cannot do is stand in for a pass.
//
// It is per NODE, not per run, because a run is a verdict about every target.
// One node that measured clean does not vouch for a second node whose every
// required test skipped.
//
// Optional tests never count towards the minimum, in either direction: an
// optional test that skips does not hurt a node that has its required passes,
// and an optional test that passes does not rescue one that has none.
//
// minimum below 1 is treated as DefaultMinimumEvidence. There is no setting
// that turns the rule off; a run that is allowed to pass on zero measurements
// is not a burn-in.
//
// Only call this when the run would otherwise be Passed. A run with a required
// failure or error already has a verdict, and that verdict outranks this one.
func NodesWithoutEvidence(targets []string, results []Evidence, minimum int) []string {
	if minimum < 1 {
		minimum = DefaultMinimumEvidence
	}
	passes := make(map[string]int, len(targets))
	for _, r := range results {
		if !r.Required || !r.Passed {
			continue
		}
		for _, n := range r.Nodes {
			passes[n]++
		}
	}
	var out []string
	seen := make(map[string]bool, len(targets))
	for _, n := range targets {
		if seen[n] {
			continue
		}
		seen[n] = true
		if passes[n] < minimum {
			out = append(out, n)
		}
	}
	return out
}
