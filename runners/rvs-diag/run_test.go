package main

import (
	"bytes"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/baldwinSPC/glimmer-burnin/pkg/contract"
	"github.com/baldwinSPC/glimmer-burnin/pkg/runner"
)

// fakeRVS installs a stand-in for `rvs` that behaves the way the documented
// command line does: `-c <conf> -j <path>` writes a JSON document at <path>.
// It stands in for the tool, not for a part — so these tests prove the
// wrapper's handling of what a run produces, and nothing about RVS itself.
func fakeRVS(t *testing.T, fixtureName string, exit int, writeNothing bool) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("shell stand-in")
	}
	dir := t.TempDir()
	fx, _ := filepath.Abs(filepath.Join("testdata", fixtureName))
	body := "#!/bin/sh\n" +
		"if [ \"$1\" = \"--version\" ]; then echo 'ROCm Validation Suite (version 1.4.21)'; exit 0; fi\n" +
		"out=''; conf=''\n" +
		"while [ $# -gt 0 ]; do case \"$1\" in -j) shift; out=\"$1\";; -c) shift; conf=\"$1\";; esac; shift; done\n" +
		"[ -f \"$conf\" ] || { echo 'no config' >&2; exit 255; }\n"
	if !writeNothing {
		body += "cat '" + fx + "' > \"$out\"\n"
	} else {
		body += "echo 'rvs: something went wrong' >&2\n"
	}
	body += "exit " + string(rune('0'+exit)) + "\n"
	bin := filepath.Join(dir, "rvs")
	if err := os.WriteFile(bin, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	kfd := filepath.Join(dir, "kfd")
	if err := os.WriteFile(kfd, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("BURNIN_RVS_BIN", bin)
	t.Setenv("BURNIN_RVS_KFD_PATH", kfd)
	for _, k := range []string{"BURNIN_RVS_LEVEL", "BURNIN_RVS_MODULES", "BURNIN_RVS_CONFIG",
		"BURNIN_DURATION_SECONDS", "BURNIN_RVS_GST_TARGET_GFLOPS", "BURNIN_RVS_IET_TARGET_POWER_W",
		"BURNIN_RVS_TST_TARGET_TEMP_C", "BURNIN_RVS_TST_THROTTLE_TEMP_C", "BURNIN_RVS_STRESS_SECONDS"} {
		t.Setenv(k, "")
	}
}

func runOnce(t *testing.T) (int, string, runner.Result) {
	t.Helper()
	var out bytes.Buffer
	code := run(&out)
	return code, out.String(), runner.Parse("rvs-diag", out.String(), code)
}

func TestHealthyLevel2PassesEndToEnd(t *testing.T) {
	fakeRVS(t, "level2-pass.json", 0, false)
	t.Setenv("BURNIN_RVS_LEVEL", "2")
	code, out, res := runOnce(t)
	if code != exitPass || res.Verdict != runner.VerdictPass {
		t.Fatalf("code %d verdict %v\n%s", code, res.Verdict, out)
	}
	if res.Metrics["devicesVisible"] != "2" || res.Metrics["testsRun"] != "4" ||
		res.Metrics["diagTestsFailed"] != "0" || res.Metrics["deviceMemoryErrors"] != "0" {
		t.Errorf("metrics = %v", res.Metrics)
	}
	if res.Metrics["diagLevel"] != "2" || res.Metrics["diagLevelSource"] != "explicit" ||
		res.Metrics["diagModules"] != "gpup=pass,peqt=pass,mem=pass,babel=pass" {
		t.Errorf("provenance metrics = %v", res.Metrics)
	}
}

func TestAFailedModuleExitsOneEvenWhenRVSExitsZero(t *testing.T) {
	// RVS exits 0 over a document with a failing module: its exit code is not
	// the verdict. (rvsexec_do_yaml.cpp returns 0 whatever an action's run
	// returned, in the default mode.)
	fakeRVS(t, "mem-fail.json", 0, false)
	t.Setenv("BURNIN_RVS_LEVEL", "2")
	code, out, res := runOnce(t)
	if code != exitFail || res.Verdict != runner.VerdictFail {
		t.Fatalf("code %d verdict %v\n%s", code, res.Verdict, out)
	}
	if res.Metrics["diagTestsFailed"] != "1" || res.Metrics["deviceMemoryErrors"] != "3" {
		t.Errorf("metrics = %v", res.Metrics)
	}
	if !strings.HasPrefix(res.Message, markerFail) {
		t.Errorf("message = %q", res.Message)
	}
}

func TestAFailStaysAFailWhenRVSAlsoExitsNonZero(t *testing.T) {
	fakeRVS(t, "mem-fail.json", 1, false)
	t.Setenv("BURNIN_RVS_LEVEL", "2")
	if code, out, _ := runOnce(t); code != exitFail {
		t.Fatalf("code %d, want fail\n%s", code, out)
	}
}

func TestANonZeroExitOverAnAllPassDocumentIsAnError(t *testing.T) {
	fakeRVS(t, "level2-pass.json", 1, false)
	t.Setenv("BURNIN_RVS_LEVEL", "2")
	code, out, res := runOnce(t)
	if code != exitError || res.Verdict != runner.VerdictError {
		t.Fatalf("code %d verdict %v\n%s", code, res.Verdict, out)
	}
	if !strings.Contains(res.Message, "contradiction") {
		t.Errorf("message = %q", res.Message)
	}
}

func TestNoResultFileIsAnErrorWhateverTheExitCode(t *testing.T) {
	for _, exit := range []int{0, 1} {
		fakeRVS(t, "level2-pass.json", exit, true)
		t.Setenv("BURNIN_RVS_LEVEL", "1")
		code, out, res := runOnce(t)
		if code != exitError || res.Verdict != runner.VerdictError {
			t.Fatalf("exit %d: code %d verdict %v\n%s", exit, code, res.Verdict, out)
		}
		if !strings.Contains(res.Message, "wrote no result file") ||
			!strings.Contains(res.Message, "something went wrong") {
			t.Errorf("message = %q, want it to carry the tool's own words", res.Message)
		}
	}
}

func TestATruncatedFileIsAnErrorNotAPass(t *testing.T) {
	fakeRVS(t, "truncated.json", 0, false)
	t.Setenv("BURNIN_RVS_LEVEL", "2")
	if code, out, _ := runOnce(t); code != exitError {
		t.Fatalf("code %d\n%s", code, out)
	}
}

func TestAMissingModuleIsAnErrorEvenThoughEverythingPresentPassed(t *testing.T) {
	fakeRVS(t, "level2-pass.json", 0, false)
	t.Setenv("BURNIN_RVS_LEVEL", "3") // asks for pebb; the document has none
	code, out, res := runOnce(t)
	if code != exitError {
		t.Fatalf("code %d\n%s", code, out)
	}
	if res.Metrics["testsNotRun"] != "1" || !strings.Contains(res.Metrics["diagModules"], "pebb=error") {
		t.Errorf("metrics = %v", res.Metrics)
	}
}

func TestAbsentRVSIsAnErrorNeverASkip(t *testing.T) {
	fakeRVS(t, "level2-pass.json", 0, false)
	t.Setenv("BURNIN_RVS_BIN", filepath.Join(t.TempDir(), "no-such-rvs"))
	code, out, res := runOnce(t)
	if code != exitError || res.Verdict != runner.VerdictError {
		t.Fatalf("code %d verdict %v\n%s", code, res.Verdict, out)
	}
	if !strings.Contains(res.Message, "not in this image") {
		t.Errorf("message = %q", res.Message)
	}
}

func TestAMissingKFDIsAnErrorNeverASkip(t *testing.T) {
	fakeRVS(t, "level2-pass.json", 0, false)
	t.Setenv("BURNIN_RVS_KFD_PATH", filepath.Join(t.TempDir(), "nokfd"))
	code, out, res := runOnce(t)
	if code != exitError || !strings.Contains(res.Message, "hostPaths") {
		t.Fatalf("code %d message %q\n%s", code, res.Message, out)
	}
}

func TestNoDevicesIsAnErrorNeverASkip(t *testing.T) {
	fakeRVS(t, "no-devices.json", 0, false)
	t.Setenv("BURNIN_RVS_LEVEL", "1")
	if code, out, _ := runOnce(t); code != exitError {
		t.Fatalf("code %d\n%s", code, out)
	}
}

// The runner never exits 2, so it can never print a skip the parser would honour.
func TestThisRunnerNeverExitsTwo(t *testing.T) {
	src, err := os.ReadFile("main.go")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(src), "exitSkip") || strings.Contains(string(src), "_SKIP\"") {
		t.Error("main.go declares a skip; see the package comment for why this runner has none")
	}
}

func TestStressModuleWithoutATargetIsRefusedBeforeRVSRuns(t *testing.T) {
	fakeRVS(t, "gst-fail.json", 0, false)
	t.Setenv("BURNIN_RVS_MODULES", "gst")
	code, out, res := runOnce(t)
	if code != exitError || !strings.Contains(res.Message, "BURNIN_RVS_GST_TARGET_GFLOPS") {
		t.Fatalf("code %d message %q\n%s", code, res.Message, out)
	}
	if _, ran := res.Metrics["rvsExitCode"]; ran {
		t.Error("RVS was run despite the refusal")
	}
	t.Setenv("BURNIN_RVS_GST_TARGET_GFLOPS", "3500")
	if code, out, _ := runOnce(t); code != exitFail {
		t.Fatalf("with a target the failing fixture should be a fail, got %d\n%s", code, out)
	}
}

func TestASiteConfigNeedsTheModulesItRuns(t *testing.T) {
	fakeRVS(t, "level2-pass.json", 0, false)
	conf := filepath.Join(t.TempDir(), "site.conf")
	if err := os.WriteFile(conf, []byte("actions: []\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("BURNIN_RVS_CONFIG", conf)
	if code, _, res := runOnce(t); code != exitError || !strings.Contains(res.Message, "BURNIN_RVS_MODULES") {
		t.Fatalf("code %d message %q", code, res.Message)
	}
	t.Setenv("BURNIN_RVS_MODULES", "mem,babel,peqt")
	code, out, res := runOnce(t)
	if code != exitPass || res.Metrics["diagConfig"] != "site" {
		t.Fatalf("code %d metrics %v\n%s", code, res.Metrics, out)
	}
}

func TestTheRunnerBoundsItselfAtTheDuration(t *testing.T) {
	fakeRVS(t, "level2-pass.json", 0, false)
	dir := t.TempDir()
	slow := filepath.Join(dir, "rvs")
	if err := os.WriteFile(slow, []byte("#!/bin/sh\n[ \"$1\" = \"--version\" ] && exit 0\nexec sleep 30\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("BURNIN_RVS_BIN", slow)
	t.Setenv("BURNIN_DURATION_SECONDS", "1")
	t.Setenv("BURNIN_RVS_LEVEL", "1")
	start := time.Now()
	code, out, res := runOnce(t)
	if code != exitError || !strings.Contains(res.Message, "did not finish within") {
		t.Fatalf("code %d message %q\n%s", code, res.Message, out)
	}
	if time.Since(start) > 10*time.Second {
		t.Errorf("took %s; the timer did not fire at the duration", time.Since(start))
	}
}

// ── parser contract ──────────────────────────────────────────────────────────

// Every key this runner can print must survive the parser as a distinct,
// grammar-valid name; otherwise a threshold written against it matches nothing
// and fails closed on a healthy node.
func TestEmittedKeysSurviveTheParser(t *testing.T) {
	rep := newReport()
	for _, key := range emittedKeys {
		rep.set(key, "0")
	}
	var out bytes.Buffer
	rep.writeTo(&out)
	res := runner.Parse("rvs-diag", out.String(), 0)
	if len(res.InvalidNames) > 0 {
		t.Fatalf("rejected names: %v", res.InvalidNames)
	}
	if len(res.Metrics) != len(emittedKeys) {
		t.Fatalf("emitted %d keys but the parser kept %d: two collided on one canonical name", len(emittedKeys), len(res.Metrics))
	}
	for name := range res.Metrics {
		if err := contract.ValidateMetricName(name); err != nil {
			t.Errorf("%q: %v", name, err)
		}
	}
}

func TestOwnedMetricsLandOnTheirRegisteredNames(t *testing.T) {
	want := map[string]string{
		keyTestsFailed:        "diagTestsFailed",
		keyGPUCount:           "devicesVisible",
		keyElapsedS:           "elapsedS",
		keyDeviceMemoryErrors: "deviceMemoryErrors",
	}
	rep := newReport()
	for key := range want {
		rep.set(key, "1")
	}
	var out bytes.Buffer
	rep.writeTo(&out)
	res := runner.Parse("rvs-diag", out.String(), 0)
	for key, canonical := range want {
		if _, ok := res.Metrics[canonical]; !ok {
			t.Errorf("%q did not reach %q; got %v", key, canonical, res.Metrics)
		}
		if _, registered := contract.Lookup(canonical); !registered {
			t.Errorf("%q is not registered in pkg/contract", canonical)
		}
	}
}

func TestMarkerLineIsNeverParsedAsAMetric(t *testing.T) {
	for _, tc := range []struct {
		marker, reason string
		code           int
	}{
		{markerPass, "", exitPass},
		{markerFail, "mem: failed on GPU 3254, errors=3", exitFail},
		{markerError, "rvs exited 255 and wrote no result file", exitError},
	} {
		rep := newReport()
		rep.set(keyDiagLevel, "2")
		var out bytes.Buffer
		code := finish(&out, rep, tc.code, tc.marker, tc.reason)
		res := runner.Parse("rvs-diag", out.String(), code)
		if !strings.HasPrefix(res.Message, tc.marker) || len(res.Metrics) != 1 {
			t.Errorf("%s: message %q metrics %v", tc.marker, res.Message, res.Metrics)
		}
	}
}

func TestExitCodesMeanWhatTheContractSays(t *testing.T) {
	for code, want := range map[int]runner.Verdict{
		exitPass: runner.VerdictPass, exitFail: runner.VerdictFail, exitError: runner.VerdictError,
	} {
		if got := runner.VerdictFor(code); got != want {
			t.Errorf("exit %d = %v, want %v", code, got, want)
		}
	}
}

func TestTheKindIsDeclared(t *testing.T) {
	found := false
	for _, k := range contract.BuiltInKinds {
		if k == contract.KindRVSDiag {
			found = true
		}
	}
	if !found || string(contract.KindRVSDiag) != "rvs-diag" {
		t.Error("rvs-diag is not a built-in kind")
	}
}
