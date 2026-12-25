// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package main

import (
	"bytes"
	"fmt"
	"os"
	"sort"
	"strings"
	"testing"

	"github.com/baldwinSPC/glimmer-burnin/pkg/contract"
	"github.com/baldwinSPC/glimmer-burnin/pkg/runner"
)

// #659: pulse_test and memtest are reported under their own names.
//
// The documents below are SHAPE-ONLY. No level-4 document has been captured on
// this project's hardware yet, so these carry statuses and nothing else: no
// bandwidth, no allocation size, no device identity. Their structure is the
// hybrid tree DCGM 4.2.3 and 4.5.2 really emit (testdata/gb10-*.json: "DCGM
// Diagnostic" > "test_categories" > entity results), and the plugin names are
// DCGM's own (nvvs/include/PluginStrings.h: PULSE_TEST_PLUGIN_NAME
// "pulse_test", MEMTEST_PLUGIN_NAME "memtest"). When a real level-4 capture
// lands, it belongs in testdata/ and in versionMatrix below.

func level4Doc(pulse, memtest string) string {
	return `{"DCGM Diagnostic":{"test_categories":[
	  {"category":"Hardware","tests":[
	    {"name":"memory","results":[{"entity_group":"GPU","entity_id":0,"status":"Pass"}]},
	    {"name":"pulse_test","results":[{"entity_group":"GPU","entity_id":0,"status":"` + pulse + `"},
	                                    {"entity_group":"GPU","entity_id":1,"status":"Pass"}]},
	    {"name":"memtest","results":[{"entity_group":"GPU","entity_id":0,"status":"` + memtest + `"}]}
	  ]}]},
	 "metadata":{"version":"4.5.2"}}`
}

func namedPluginReport(t *testing.T, doc string) *report {
	t.Helper()
	rep := newReport()
	reportDiag(rep, mustParse(t, doc))
	return rep
}

func TestNamedPlugins_Outcomes(t *testing.T) {
	cases := []struct {
		name                 string
		pulse, memtest       string
		wantPulse, wantMem   string
		wantPulseP, wantMemP string
	}{
		{"both pass", "Pass", "Pass", "pass", "pass", "1", "1"},
		{"memtest fails", "Pass", "Fail", "pass", "fail", "1", "0"},
		{"pulse warns", "Warn", "Pass", "warn", "pass", "0", "1"},
		{"memtest skipped", "Pass", "Skip", "pass", "skip", "1", "0"},
		// An unrecognised status is NotRun, never Pass (parseStatus).
		{"pulse incomplete", "Incomplete", "Pass", "not_run", "pass", "0", "1"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rep := namedPluginReport(t, level4Doc(tc.pulse, tc.memtest))
			for key, want := range map[string]string{
				keyPulseTestResult: tc.wantPulse, keyPulseTestPassed: tc.wantPulseP,
				keyMemtestResult: tc.wantMem, keyMemtestPassed: tc.wantMemP,
			} {
				if got, ok := rep.vals[key]; !ok || got != want {
					t.Errorf("%s = %q (present %v), want %q", key, got, ok, want)
				}
			}
		})
	}
}

// One GPU failing fails the plugin: the per-GPU aggregation takes the worst.
func TestNamedPlugins_WorstGPUWins(t *testing.T) {
	doc := strings.Replace(level4Doc("Pass", "Pass"),
		`{"entity_group":"GPU","entity_id":1,"status":"Pass"}`,
		`{"entity_group":"GPU","entity_id":1,"status":"Fail"}`, 1)
	rep := namedPluginReport(t, doc)
	if rep.vals[keyPulseTestResult] != "fail" || rep.vals[keyPulseTestPassed] != "0" {
		t.Fatalf("GPU 1 failed pulse_test but the report says %s=%q %s=%q",
			keyPulseTestResult, rep.vals[keyPulseTestResult], keyPulseTestPassed, rep.vals[keyPulseTestPassed])
	}
}

// The fail-closed half. A level-2 document has no pulse_test and no memtest,
// and the keys must be ABSENT rather than 0 or 1: a Required gate on
// diagMemtestPassed then fails the run that never attempted the plugin. These
// are real captures, not shape-only documents.
func TestNamedPlugins_AbsentWhenNotReported(t *testing.T) {
	for _, file := range []string{"gb10-level1.json", "gb10-level2-plugins-allowed.json", "upstream-per-gpu-ids.json"} {
		rep := namedPluginReport(t, testdataDoc(t, file))
		for _, key := range []string{keyPulseTestResult, keyPulseTestPassed, keyMemtestResult, keyMemtestPassed} {
			if v, ok := rep.vals[key]; ok {
				t.Errorf("%s: %s=%q, but the document has no result for that plugin", file, key, v)
			}
		}
	}
}

// DCGM's own test suite resolves "pulse test" to the same plugin
// (modules/diag/tests/DcgmDiagManagerTests.cpp), and the 3.x tree used display
// names. Both spellings must land on the named keys.
func TestNamedPlugins_DisplaySpellings(t *testing.T) {
	const doc = `{"DCGM GPU Diagnostic":{"test_categories":[{"category":"Hardware","tests":[
	  {"name":"Pulse Test","results":[{"gpu_ids":"0","status":"PASS"}]},
	  {"name":"Memtest","results":[{"gpu_ids":"0","status":"FAIL"}]}]}]}}`
	rep := namedPluginReport(t, doc)
	if rep.vals[keyPulseTestPassed] != "1" || rep.vals[keyMemtestPassed] != "0" {
		t.Fatalf("display spellings not matched: %v", rep.vals)
	}
}

// A memtest failure whose only finding is a node setting is excused (#304) and
// reads not_run, consistent with tests_not_run, never pass.
func TestNamedPlugins_ExcusedFailureIsNotRun(t *testing.T) {
	doc := strings.Replace(level4Doc("Pass", "Pass"),
		`{"name":"memtest","results":[{"entity_group":"GPU","entity_id":0,"status":"Pass"}]}`,
		`{"name":"memtest","results":[{"entity_group":"GPU","entity_id":0,"status":"Fail",
		  "warnings":[{"error_category":8,"error_id":29,"error_severity":5,
		    "warning":"Persistence Mode: Persistence mode for GPU 0 is disabled."}]}]}`, 1)
	res := mustParse(t, doc)
	if c := res.Counts(); len(c.ExcusedNames) != 1 {
		t.Fatalf("precondition: want memtest excused, got %+v", c)
	}
	rep := newReport()
	reportDiag(rep, res)
	if rep.vals[keyMemtestResult] != "not_run" || rep.vals[keyMemtestPassed] != "0" {
		t.Fatalf("excused memtest reported %s=%q %s=%q, want not_run / 0",
			keyMemtestResult, rep.vals[keyMemtestResult], keyMemtestPassed, rep.vals[keyMemtestPassed])
	}
}

// The keys reach registered canonical names through the real parser: the
// *Passed flags as gateable Acceptance metrics, the *Result words as Evidence
// so the linter refuses a numeric gate on a label.
func TestNamedPlugins_LandOnRegisteredNames(t *testing.T) {
	want := map[string]struct {
		canonical string
		use       contract.ThresholdUse
		agg       contract.Aggregation
	}{
		keyPulseTestPassed: {"diagPulseTestPassed", contract.ThresholdUseAcceptance, contract.AggMin},
		keyMemtestPassed:   {"diagMemtestPassed", contract.ThresholdUseAcceptance, contract.AggMin},
		keyPulseTestResult: {"diagPulseTestResult", contract.ThresholdUseEvidence, contract.AggLast},
		keyMemtestResult:   {"diagMemtestResult", contract.ThresholdUseEvidence, contract.AggLast},
	}
	rep := namedPluginReport(t, level4Doc("Pass", "Fail"))
	var out bytes.Buffer
	rep.writeTo(&out)
	res := runner.Parse("dcgm-diag", out.String(), 0)
	for key, w := range want {
		if _, ok := res.Metrics[w.canonical]; !ok {
			t.Errorf("%q did not reach %q; got %v", key, w.canonical, res.Metrics)
			continue
		}
		def, ok := contract.Lookup(w.canonical)
		if !ok {
			t.Errorf("%q is not registered in pkg/contract", w.canonical)
			continue
		}
		if def.ThresholdUse != w.use || def.Aggregation != w.agg {
			t.Errorf("%s registered as %v/%v, want %v/%v", w.canonical, def.ThresholdUse, def.Aggregation, w.use, w.agg)
		}
	}
}

// versionMatrix is every DCGM document in testdata/, with the DCGM version and
// shape it was captured from. TestVersionMatrix fails when a file is added to
// testdata/ without a row here, so the matrix (#659) stays complete as
// captures from further DCGM versions arrive.
var versionMatrix = []struct {
	file          string
	dcgm, driver  string
	tests         []string // every subtest name the document reports, sorted
	failed, total int
}{
	// Real captures, GB10, see capture_test.go and gb10_plugins_test.go.
	{"gb10-level1.json", "4.2.3", "580.82.09", []string{"software"}, 0, 1},
	{"gb10-level2-partial-skip.json", "4.2.3", "580.82.09", []string{"memory", "pcie", "software"}, 0, 3},
	{"gb10-level2-plugins-gated.json", "4.5.2", "580.82.09", []string{"memory", "pcie", "software"}, 0, 3},
	{"gb10-level2-plugins-allowed.json", "4.5.2", "580.82.09", []string{"memory", "pcie", "software"}, 0, 3},
	// NVIDIA's own sample of the older per-GPU "gpu_ids" tree, copied from
	// DCGM's testing/TestDiagManagerStrings.h (see NOTICE). Its "version" is
	// the sample's, not a DCGM release this project has run, and it carries no
	// driver version.
	{"upstream-per-gpu-ids.json", "1.7", "", []string{
		"CUDA Main Library", "Denylist", "Environmental Variables", "Fabric Manager",
		"Graphics Processes", "Inforom", "NVML Library", "Page Retirement/Row Remap",
		"Permissions and OS-related Blocks", "Persistence Mode", "diagnostic", "memory",
		"memory_bandwidth", "pcie", "sm_stress", "targeted_power", "targeted_stress",
	}, 1, 17},
}

func TestVersionMatrix(t *testing.T) {
	ents, err := os.ReadDir("testdata")
	if err != nil {
		t.Fatal(err)
	}
	rows := map[string]bool{}
	for _, row := range versionMatrix {
		rows[row.file] = true
	}
	for _, e := range ents {
		if strings.HasSuffix(e.Name(), ".json") && !rows[e.Name()] {
			t.Errorf("testdata/%s has no versionMatrix row", e.Name())
		}
	}

	for _, row := range versionMatrix {
		t.Run(row.file, func(t *testing.T) {
			res := mustParse(t, testdataDoc(t, row.file))
			if res.Version != row.dcgm {
				t.Errorf("DCGM version = %q, want %q", res.Version, row.dcgm)
			}
			if res.DriverVersion != row.driver {
				t.Errorf("driver version = %q, want %q", res.DriverVersion, row.driver)
			}
			if !res.SawResultStructure {
				t.Error("no result structure recognised")
			}
			got := append([]string(nil), res.order...)
			sort.Strings(got)
			if strings.Join(got, "|") != strings.Join(row.tests, "|") {
				t.Errorf("subtests = %q, want %q", got, row.tests)
			}
			c := res.Counts()
			if c.Total != row.total || c.Failed != row.failed {
				t.Errorf("total/failed = %d/%d, want %d/%d", c.Total, c.Failed, row.total, row.failed)
			}
		})
	}
}

// eightGPUDoc is a level-4 document from an 8-GPU node in which pulse_test and
// memtest each passed on GPU 0 and were skipped on GPUs 1-7, the way DCGM
// skips a single GPU whose free memory is too low.
func eightGPUDoc() string {
	var results []string
	results = append(results, `{"entity_group":"GPU","entity_id":0,"status":"Pass"}`)
	for i := 1; i < 8; i++ {
		results = append(results, fmt.Sprintf(`{"entity_group":"GPU","entity_id":%d,"status":"Skip"}`, i))
	}
	r := strings.Join(results, ",")
	return `{"DCGM Diagnostic":{"test_categories":[
	  {"category":"Hardware","tests":[
	    {"name":"pulse_test","results":[` + r + `]},
	    {"name":"memtest","results":[` + r + `]}
	  ]}]},
	 "metadata":{"version":"4.5.2"}}`
}

// #1268: one Pass and seven Skip is not "passed on every GPU". The per-GPU max
// ranks Skip below Pass, which reported memtest_passed=1, tests_skipped=0 and
// exit 0 for a node seven of whose GPUs were never tested.
func TestNamedPlugins_PassOnOneGPUSkipOnTheRestIsNotPassed(t *testing.T) {
	rep := namedPluginReport(t, eightGPUDoc())
	for key, want := range map[string]string{
		keyPulseTestPassed: "0", keyMemtestPassed: "0",
		keyPulseTestResult: "skip", keyMemtestResult: "skip",
		keyTestsSkipped: "2", keyTestsRun: "2",
	} {
		if got, ok := rep.vals[key]; !ok || got != want {
			t.Errorf("%s = %q (present %v), want %q", key, got, ok, want)
		}
	}
	code, msg := runVerdict(t, eightGPUDoc(), 0, nil, "")
	if code != exitError || !strings.Contains(msg, "SKIPPED") {
		t.Errorf("verdict = %d %q, want Error naming the skipped subtests: the skipped GPUs were never tested", code, msg)
	}
}
