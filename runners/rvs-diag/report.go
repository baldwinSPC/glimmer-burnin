package main

import (
	"fmt"
	"io"
	"math"
	"strconv"
)

// The keys this runner prints. They are the RUNNER's spelling, not the
// project's canonical metric names: pkg/runner normalises snake_case to
// lowerCamelCase and applies the "rvs-diag" alias table on top. Keeping them as
// constants in one place is what lets the parser test assert the whole chain.
const (
	keyDiagLevel       = "diag_level"
	keyDiagLevelSource = "diag_level_source"
	// The modules that were asked for, and what each one concluded. Evidence: a
	// stored result answers "what did this run actually exercise?" by itself,
	// not by re-deriving it from whatever the profile is believed to say.
	keyDiagTests   = "diag_tests"
	keyDiagModules = "diag_modules"
	keyDiagConfig  = "diag_config"
	keyDiagTimeout = "diag_timeout_s"
	keyRVSVersion  = "rvs_version"
	keyGPUCount    = "devices_visible"
	keyTestsRun    = "tests_run"
	keyTestsFailed = "tests_failed"
	keyTestsErrors = "tests_errored"
	keyTestsNotRun = "tests_not_run"
	// mem's error count summed over devices, omitted unless mem produced a
	// readable count for every record it wrote.
	keyDeviceMemoryErrors = "device_memory_errors"
	keyRVSExitCode        = "rvs_exit_code"
	keyElapsedS           = "elapsed_s"
	keyReason             = "reason"
)

// emittedKeys is every key this runner can print, so a test can enumerate them.
var emittedKeys = []string{
	keyDiagLevel, keyDiagLevelSource, keyDiagTests, keyDiagModules,
	keyDiagConfig, keyDiagTimeout, keyRVSVersion, keyGPUCount, keyTestsRun,
	keyTestsFailed, keyTestsErrors, keyTestsNotRun, keyDeviceMemoryErrors,
	keyRVSExitCode, keyElapsedS, keyReason,
}

// report is the ordered set of key=value metrics the runner prints.
//
// Insertion order, not map order: a node that just failed acceptance is read by
// a human before it is read by a parser, and a stable layout is what makes two
// runs diffable. The parser is last-occurrence-wins, so re-setting a key keeps
// its original position and takes the new value — which is what we want when a
// later, better measurement supersedes an earlier estimate.
type report struct {
	order []string
	vals  map[string]string
}

func newReport() *report {
	return &report{vals: map[string]string{}}
}

func (r *report) set(key, value string) {
	if _, seen := r.vals[key]; !seen {
		r.order = append(r.order, key)
	}
	r.vals[key] = sanitize(value)
}

func (r *report) setInt(key string, v int64) {
	r.set(key, strconv.FormatInt(v, 10))
}

// setNumber prints an integral float without a spurious ".0" so a counter reads
// as a counter, and a fractional one at full precision.
func (r *report) setNumber(key string, v float64) {
	r.set(key, formatNumber(v))
}

func (r *report) writeTo(w io.Writer) {
	for _, k := range r.order {
		fmt.Fprintf(w, "%s=%s\n", k, r.vals[k])
	}
}

func formatNumber(v float64) string {
	if !math.IsInf(v, 0) && !math.IsNaN(v) && v == math.Trunc(v) && math.Abs(v) < 1e15 {
		return strconv.FormatInt(int64(v), 10)
	}
	return strconv.FormatFloat(v, 'f', -1, 64)
}

// finish prints every metric gathered so far, then the marker line, then hands
// back the exit code.
//
// Metrics come FIRST on every path, including the failing and erroring ones. A
// run that ends without evidence tells whoever reads the log nothing about the
// node, and the paths where that matters most are exactly the ones where it is
// tempting to bail out early.
//
// The marker cannot be mistaken for a metric even when the reason contains an
// "=": the parser splits on the first "=" and rejects a key containing
// whitespace, and every reason is preceded by "MARKER: ".
func finish(w io.Writer, rep *report, code int, marker, reason string) int {
	rep.writeTo(w)
	if reason == "" {
		fmt.Fprintln(w, marker)
	} else {
		fmt.Fprintf(w, "%s: %s\n", marker, sanitize(reason))
	}
	return code
}
