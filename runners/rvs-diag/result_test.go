package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// FIXTURE PROVENANCE. Every file directly in testdata/ is CONSTRUCTED from RVS's
// documented result format, not captured from a run (see README, "Unverified");
// the captured ones are in testdata/gfx1151/ and gfx1151_test.go. The shape is the one in
//
//	ROCm/ROCmValidationSuite @ rocm-7.2.4 (bbbb2699dd534bce6cbf7bb8be7baf1a866937d6)
//	docs/schemas/{gpup,peqt,mem,pebb,pbqt,gst,iet,tst}.schema
//	  — {"version":"1.0","<module>":{"<action>":[{...,"pass":"<string>"}]}}
//	rvslib/src/rvsliblogger.cpp — the writer that streams that document
//	mem.so/src/rvs_memworker.cpp   — pass = (errors == 0)
//	gst.so/src/gst_worker.cpp      — pass = target met; "err" key on error
//
// Values (gpu ids, rates) are illustrative; the gpu ids are the ones the RVS
// user guide's own examples use (docs/ug1main.md). What these tests establish is
// that the READER and the VERDICT RULES do what the README says given a document
// of the documented shape — not that a real part produces one. The parser test
// waits for a capture, per docs/dev/new-testkind-playbook.md; the
// follow-up issue lists exactly what to capture.

func fixture(t *testing.T, name string) *doc {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("testdata", name))
	if err != nil {
		t.Fatal(err)
	}
	d, err := parseDoc(raw)
	if err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	return d
}

func statuses(ev evaluation) map[string]status {
	m := map[string]status{}
	for _, r := range ev.results {
		m[r.name] = r.status
	}
	return m
}

func TestLevel2PassReadsEveryModuleAsAPass(t *testing.T) {
	p, _ := resolvePlan("2", "", 0)
	ev := evaluate(fixture(t, "level2-pass.json"), p)
	for _, r := range ev.results {
		if r.status != stPass {
			t.Errorf("%s = %v (%s), want pass", r.name, r.status, r.reason)
		}
	}
	if len(ev.roster) != 2 {
		t.Errorf("roster = %v, want the two gpup devices", ev.roster)
	}
	if r, _ := ev.byName(modMem); !r.hasMemErrors || r.memErrors != 0 {
		t.Errorf("mem errors = %d (has=%v), want a read 0", r.memErrors, r.hasMemErrors)
	}
}

func TestAMemoryFailureIsAFailAndCarriesItsCount(t *testing.T) {
	p, _ := resolvePlan("2", "", 0)
	ev := evaluate(fixture(t, "mem-fail.json"), p)
	st := statuses(ev)
	if st[modMem] != stFail || st[modPEQT] != stPass {
		t.Fatalf("statuses = %v, want mem fail and peqt pass", st)
	}
	r, _ := ev.byName(modMem)
	if r.memErrors != 3 || !strings.Contains(r.reason, "3254") {
		t.Errorf("mem result = %+v, want 3 errors attributed to GPU 3254", r)
	}
}

func TestAFailingStressModuleIsAFail(t *testing.T) {
	p, _ := resolvePlan("", "gst", 0)
	ev := evaluate(fixture(t, "gst-fail.json"), p)
	if st := statuses(ev); st[modGST] != stFail {
		t.Fatalf("statuses = %v, want gst fail", st)
	}
}

// A module the run asked for that wrote nothing is NOT a pass. This is the
// "never Pass on missing output" rule in its plainest form.
func TestAModuleThatWroteNothingIsAnErrorNotAPass(t *testing.T) {
	p, _ := resolvePlan("2", "", 0)
	ev := evaluate(fixture(t, "peqt-fail-and-missing-mem.json"), p)
	st := statuses(ev)
	if st[modMem] != stError {
		t.Errorf("mem = %v, want error: it wrote no result", st[modMem])
	}
	if r, _ := ev.byName(modMem); r.records != 0 {
		t.Errorf("mem records = %d, want 0", r.records)
	}
	if st[modPEQT] != stFail {
		t.Errorf("peqt = %v, want fail", st[modPEQT])
	}
}

// One device that stopped answering must not be covered by the others.
func TestASilentDeviceIsACoverageGapNotAPass(t *testing.T) {
	p, _ := resolvePlan("2", "", 0)
	ev := evaluate(fixture(t, "mem-one-device-silent.json"), p)
	r, _ := ev.byName(modMem)
	if r.status != stError || !strings.Contains(r.reason, "no result for GPU") {
		t.Fatalf("mem = %v %q, want an error naming the silent GPU", r.status, r.reason)
	}
	if r.hasMemErrors && r.status != stError {
		t.Error("a partial error count must never be reported as the node's count")
	}
}

// pebb and pbqt print "pass": "true" unconditionally, so a record whose
// throughput is "NA" must not be rescued by it.
func TestAMeasureModuleWithNoMeasurementIsAnError(t *testing.T) {
	p, _ := resolvePlan("3", "", 0)
	ev := evaluate(fixture(t, "pebb-not-measured.json"), p)
	r, _ := ev.byName(modPEBB)
	if r.status != stError {
		t.Fatalf("pebb = %v (%s), want error: every throughput is NA", r.status, r.reason)
	}
}

func TestLevel3PassIncludesTheMeasureModule(t *testing.T) {
	p, _ := resolvePlan("3", "", 0)
	ev := evaluate(fixture(t, "level3-pass.json"), p)
	if st := statuses(ev); st[modPEBB] != stPass {
		t.Fatalf("pebb = %v, want pass", st[modPEBB])
	}
}

func TestNoDevicesIsAnErrorEverywhere(t *testing.T) {
	p, _ := resolvePlan("1", "", 0)
	ev := evaluate(fixture(t, "no-devices.json"), p)
	for _, r := range ev.results {
		if r.status != stError {
			t.Errorf("%s = %v, want error: gpup saw no device", r.name, r.status)
		}
	}
	if len(ev.roster) != 0 {
		t.Errorf("roster = %v", ev.roster)
	}
}

func TestATruncatedDocumentIsNotADocument(t *testing.T) {
	raw, err := os.ReadFile("testdata/truncated.json")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := parseDoc(raw); err == nil {
		t.Fatal("a killed run leaves invalid JSON; reading it as a result would be a guess")
	}
	for _, bad := range []string{"", "   ", "[]", "null", "42"} {
		if _, err := parseDoc([]byte(bad)); err == nil {
			t.Errorf("parseDoc(%q) accepted a non-object", bad)
		}
	}
}

// The walker tolerates what a point release might add, and ignores modules the
// plan did not ask for.
func TestTheWalkerIgnoresWhatItDoesNotUse(t *testing.T) {
	d, err := parseDoc([]byte(`{"version":"1.1","extra":"x","newmodule":{"a":[{"pass":"false"}]},
	  "mem":{"act":[{"gpu_id":"1","errors":"0","pass":"TRUE","novel_field":{"a":1}}]},
	  "gpup":{"act":{"gpu_id":"1","properties":{"simd_count":"1"}}}}`))
	if err != nil {
		t.Fatal(err)
	}
	p, _ := resolvePlan("", "mem", 0)
	ev := evaluate(d, p)
	if st := statuses(ev); st[modMem] != stPass || st[modGPUP] != stPass {
		t.Fatalf("statuses = %v, want mem and gpup pass (case-insensitive pass, single-object action, extra keys)", st)
	}
}

func TestOnlyTrueAndFalseAreVerdicts(t *testing.T) {
	for _, v := range []string{"", "NA", "pass", "1", "yes"} {
		if _, ok := passOf(record{"pass": v}); ok {
			t.Errorf("pass=%q was read as a verdict", v)
		}
	}
	if p, ok := passOf(record{"pass": " True "}); !ok || !p {
		t.Error("True should read as a pass")
	}
	if p, ok := passOf(record{"pass": "FALSE"}); !ok || p {
		t.Error("FALSE should read as a fail")
	}
}

func TestAnErrRecordMakesTheModuleUnjudged(t *testing.T) {
	d, _ := parseDoc([]byte(`{"gpup":{"a":[{"gpu_id":"1","properties":{"x":"1"}}]},
	  "gst":{"a":[{"gpu_id":"1","err":"ramp time exceeded 5000"},{"gpu_id":"1","pass":"true"}]}}`))
	p, _ := resolvePlan("", "gst", 0)
	ev := evaluate(d, p)
	r, _ := ev.byName(modGST)
	if r.status != stError || !strings.Contains(r.reason, "ramp time exceeded") {
		t.Fatalf("gst = %v %q, want the err record to make it unjudged", r.status, r.reason)
	}
}

func TestMemPassWithErrorsIsAContradictionNotAPass(t *testing.T) {
	d, _ := parseDoc([]byte(`{"gpup":{"a":[{"gpu_id":"1","properties":{"x":"1"}}]},
	  "mem":{"a":[{"gpu_id":"1","errors":"2","pass":"true"}]}}`))
	p, _ := resolvePlan("", "mem", 0)
	if r, _ := evaluate(d, p).byName(modMem); r.status != stError {
		t.Fatalf("mem = %v, want error", r.status)
	}
}

func TestPlanResolution(t *testing.T) {
	cases := []struct {
		level, modules string
		dur            time.Duration
		wantLevel      int
		wantSource     string
		wantMods       string
		wantErr        string
	}{
		{"", "", 0, 1, "derived", "gpup,peqt", ""},
		{"", "", 5 * time.Minute, 1, "derived", "gpup,peqt", ""},
		{"", "", levelBudget(2), 2, "derived", "gpup,peqt,mem", ""},
		{"", "", levelBudget(3), 3, "derived", "gpup,peqt,mem,pebb", ""},
		// An explicit level is never downgraded to fit a short duration.
		{"long", "", time.Minute, 3, "explicit", "gpup,peqt,mem,pebb", ""},
		{"2", "", 0, 2, "explicit", "gpup,peqt,mem", ""},
		{"", "mem, GST", 0, 0, "modules", "gpup,mem,gst", ""},
		{"", "tst,iet", 0, 0, "modules", "gpup,iet,tst", ""},
		{"4", "", 0, 0, "", "", "not a level"},
		{"2", "mem", 0, 0, "", "", "mutually exclusive"},
		{"", "rcqt", 0, 0, "", "", "no documented JSON"},
		{"", " , ", 0, 0, "", "", "names no module"},
		// gpup on its own is the roster run #318's first step asks for.
		{"", "gpup", 0, 0, "modules", "gpup", ""},
	}
	for _, tc := range cases {
		p, err := resolvePlan(tc.level, tc.modules, tc.dur)
		if tc.wantErr != "" {
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Errorf("resolvePlan(%q,%q) err = %v, want %q", tc.level, tc.modules, err, tc.wantErr)
			}
			continue
		}
		if err != nil {
			t.Errorf("resolvePlan(%q,%q): %v", tc.level, tc.modules, err)
			continue
		}
		if p.level != tc.wantLevel || p.source != tc.wantSource || strings.Join(p.modules, ",") != tc.wantMods {
			t.Errorf("resolvePlan(%q,%q,%s) = %+v, want level %d %s %s",
				tc.level, tc.modules, tc.dur, p, tc.wantLevel, tc.wantSource, tc.wantMods)
		}
	}
}

// No level may include a module that needs a target the runner cannot know, or
// one that cannot produce a record on a single-device node.
func TestNoLevelNeedsATargetOrAPeer(t *testing.T) {
	for l := 1; l <= maxLevel; l++ {
		for _, m := range levelModules[l] {
			if moduleSpecs[m].stress || m == modPBQT {
				t.Errorf("level %d includes %s", l, m)
			}
		}
	}
}

func TestEveryModuleHasASpecAndAnOrder(t *testing.T) {
	if len(moduleOrder) != len(moduleSpecs) {
		t.Fatalf("moduleOrder has %d entries, moduleSpecs %d", len(moduleOrder), len(moduleSpecs))
	}
	for _, m := range moduleOrder {
		if _, ok := moduleSpecs[m]; !ok {
			t.Errorf("%s in moduleOrder has no spec", m)
		}
	}
}

func TestGeneratedConfigNamesEveryModuleAndTargets(t *testing.T) {
	p, _ := resolvePlan("", "gst,iet,tst,pbqt", 0)
	tg := targets{gstGflops: 3500, ietPowerW: 60, tstTargetC: 70, tstThrottleC: 95, stress: 90 * time.Second}
	conf := generateConfig(p, tg)
	for _, want := range []string{
		"module: gpup", "module: pbqt", "module: gst", "target_stress: 3500", "duration: 90000",
		"module: iet", "target_power: 60", "module: tst", "target_temp: 70", "throttle_temp: 95",
	} {
		if !strings.Contains(conf, want) {
			t.Errorf("config lacks %q:\n%s", want, conf)
		}
	}
	if err := requireTargets(p, tg); err != nil {
		t.Errorf("targets were supplied: %v", err)
	}
	if err := requireTargets(p, targets{}); err == nil ||
		!strings.Contains(err.Error(), "BURNIN_RVS_GST_TARGET_GFLOPS") ||
		!strings.Contains(err.Error(), "BURNIN_RVS_IET_TARGET_POWER_W") ||
		!strings.Contains(err.Error(), "BURNIN_RVS_TST_TARGET_TEMP_C") {
		t.Errorf("missing targets must be named, got %v", err)
	}
	level1, _ := resolvePlan("1", "", 0)
	if err := requireTargets(level1, targets{}); err != nil {
		t.Errorf("a level needs no targets: %v", err)
	}
}

// Every key the reader depends on is declared, because the image build checks
// each one against RVS's own schema.
func TestEveryModuleDeclaresTheKeysItReads(t *testing.T) {
	for _, m := range moduleOrder {
		if len(moduleSpecs[m].readKeys) == 0 {
			t.Errorf("%s declares no readKeys; the build could not check it against RVS's schema", m)
		}
	}
}

// babel is BabelStream code under a licence this project does not ship, so
// the image leaves libbabel.so out and the runner must refuse to ask for it
// rather than hand RVS a module it cannot load.
func TestBabelIsNotOffered(t *testing.T) {
	if _, err := resolvePlan("", "babel", 0); err == nil {
		t.Fatal("babel was accepted; the image does not carry it")
	}
	for _, mods := range levelModules {
		for _, m := range mods {
			if m == "babel" {
				t.Fatal("a level still runs babel")
			}
		}
	}
}
