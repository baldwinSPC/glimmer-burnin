package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// CAPTURED FIXTURES. testdata/gfx1151/ holds the `rvs -j` documents from
// hardware runs of this image (RVS rocm-7.2.4, reporting version 1.3.0), on a
// Ryzen AI Max+ 395 (Radeon 8060S, gfx1151, 40 CUs, one device), each produced
// by this wrapper's own generated config. The first five come from the image
// built with upstream's offload list; gpup-mem.json from the image that
// appends gfx1151 to it (RVS_EXTRA_OFFLOAD_ARCHS), run as the bundled RVS so
// the architecture gate was in force:
//
//	level1-gpup-peqt.json  BURNIN_RVS_LEVEL=1                      0.3 s
//	gpup-only.json         a one-action gpup config                0.4 s
//	gpup-pebb.json         BURNIN_RVS_MODULES=pebb                 5 s
//	gpup-gst.json          BURNIN_RVS_MODULES=gst, target 1000     126 s
//	gpup-mem-segv.json     BURNIN_RVS_MODULES=mem: rvs exit 139    <1 s
//	gpup-mem.json          BURNIN_RVS_MODULES=mem, gfx1151 built   108 s
//
// The multi-action files are NOT valid JSON as a whole, and keep every later
// action under the first module's key: that is what RVS writes, and the reason
// these fixtures exist (parseDocActions).

func capture(t *testing.T, name string, p plan) *doc {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("testdata", "gfx1151", name))
	if err != nil {
		t.Fatal(err)
	}
	d, err := parseDocActions(raw, actionModules(generateConfig(p, targets{gstGflops: 1000, stress: 120e9})))
	if err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	return d
}

func TestCapturedMultiActionDocumentsReadAsPasses(t *testing.T) {
	for _, tc := range []struct {
		file, level, modules string
	}{
		{"level1-gpup-peqt.json", "1", ""},
		{"gpup-pebb.json", "", "pebb"},
		{"gpup-gst.json", "", "gst"},
		{"gpup-only.json", "", "gpup"},
		{"gpup-mem.json", "", "mem"},
	} {
		p, err := resolvePlan(tc.level, tc.modules, 0)
		if err != nil {
			t.Fatalf("%s: %v", tc.file, err)
		}
		ev := evaluate(capture(t, tc.file, p), p)
		if len(ev.roster) != 1 || ev.roster[0] != "46640" {
			t.Errorf("%s: roster = %v, want the one gfx1151 device", tc.file, ev.roster)
		}
		for _, r := range ev.results {
			if r.status != stPass {
				t.Errorf("%s: %s = %v (%s), want pass", tc.file, r.name, r.status, r.reason)
			}
		}
	}
}

func TestCapturedLaterActionsAreNotFiledUnderTheFirstModule(t *testing.T) {
	p, _ := resolvePlan("", "gst", 0)
	d := capture(t, "gpup-gst.json", p)
	if n := len(d.modules[modGPUP]); n != 1 {
		t.Errorf("gpup records = %d, want 1 (the gst record must not be counted as a device)", n)
	}
	if recs := d.modules[modGST]; len(recs) != 1 || recs[0]["gflops"] != "2977" || recs[0]["target"] != "1000" {
		t.Errorf("gst records = %v, want the one measured record", recs)
	}
}

func TestCapturedMemRunHasElevenPassingTests(t *testing.T) {
	p, _ := resolvePlan("", "mem", 0)
	recs := capture(t, "gpup-mem.json", p).modules[modMem]
	if len(recs) != 11 {
		t.Fatalf("mem records = %d, want the 11 tests of the default config", len(recs))
	}
	for _, r := range recs {
		if r["pass"] != "true" || r["errors"] != "0" {
			t.Errorf("mem record %v, want pass with 0 errors", r)
		}
	}
}

// The captured gfx1151 mem run, end to end through the bundled-RVS path: the
// architecture gate must let it through, and the error count must be read.
func TestEndToEndCapturedMemOnGfx1151WithTheBundledRVS(t *testing.T) {
	fakeRVS(t, filepath.Join("gfx1151", "gpup-mem.json"), 0, false)
	bundled(t)
	t.Setenv("BURNIN_RVS_KFD_TOPOLOGY", topology(t, "110501"))
	t.Setenv("BURNIN_RVS_MODULES", "mem")
	code, out, res := runOnce(t)
	if code != exitPass {
		t.Fatalf("code %d, want 0\n%s", code, out)
	}
	if res.Metrics["diagModules"] != "gpup=pass,mem=pass" || res.Metrics["deviceMemoryErrors"] != "0" {
		t.Errorf("metrics = %v", res.Metrics)
	}
}

func TestCapturedMemCrashIsUnreadable(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("testdata", "gfx1151", "gpup-mem-segv.json"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := parseDocActions(raw, map[string]string{"rvs_mem": modMem}); err == nil {
		t.Fatal("a document rvs left open when it crashed was read as a result")
	}
}

func TestTrailingContentOtherThanBracesIsRefused(t *testing.T) {
	if _, err := parseDoc([]byte(`{"version":"1.0","gpup":{"a":[]}} } {"x":1}`)); err == nil {
		t.Fatal("a second document after the first was accepted")
	}
}

func TestEndToEndOnACapturedGfx1151Run(t *testing.T) {
	fakeRVS(t, filepath.Join("gfx1151", "gpup-pebb.json"), 0, false)
	t.Setenv("BURNIN_RVS_MODULES", "pebb")
	code, out, res := runOnce(t)
	if code != exitPass {
		t.Fatalf("code %d\n%s", code, out)
	}
	if res.Metrics["diagModules"] != "gpup=pass,pebb=pass" || res.Metrics["devicesVisible"] != "1" {
		t.Errorf("metrics = %v", res.Metrics)
	}
}

func TestActionModulesReadsTheGeneratedConfig(t *testing.T) {
	p, _ := resolvePlan("3", "", 0)
	got := actionModules(generateConfig(p, targets{}))
	for _, m := range p.modules {
		if got["rvs_"+m] != m {
			t.Errorf("action rvs_%s -> %q, want %s (all: %v)", m, got["rvs_"+m], m, got)
		}
	}
}

func TestArchName(t *testing.T) {
	for v, want := range map[int64]string{110501: "gfx1151", 90010: "gfx90a", 90402: "gfx942", 110000: "gfx1100", 80003: "gfx803"} {
		if got := archName(v); got != want {
			t.Errorf("archName(%d) = %s, want %s", v, got, want)
		}
	}
}

// topology writes a fake KFD topology: a CPU node and one GPU node.
func topology(t *testing.T, gfxVersion string) string {
	t.Helper()
	dir := t.TempDir()
	for n, v := range []string{"0", gfxVersion} {
		nd := filepath.Join(dir, string(rune('0'+n)))
		if err := os.MkdirAll(nd, 0o755); err != nil {
			t.Fatal(err)
		}
		body := "cpu_cores_count 16\ngfx_target_version " + v + "\nsimd_count 80\n"
		if err := os.WriteFile(filepath.Join(nd, "properties"), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

// bundled puts the fake rvs on PATH as `rvs`, the default BURNIN_RVS_BIN, so
// the run is treated as using the image's own RVS.
func bundled(t *testing.T) {
	t.Helper()
	fake := os.Getenv("BURNIN_RVS_BIN")
	t.Setenv("PATH", filepath.Dir(fake)+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("BURNIN_RVS_BIN", "")
}

func TestMemIsRefusedOnAnArchTheBundledRVSIsNotBuiltFor(t *testing.T) {
	fakeRVS(t, "level2-pass.json", 0, false)
	bundled(t)
	// gfx1150 (Strix Point): neither upstream's list nor RVS_EXTRA_OFFLOAD_ARCHS.
	t.Setenv("BURNIN_RVS_KFD_TOPOLOGY", topology(t, "110500"))
	t.Setenv("BURNIN_RVS_LEVEL", "2")
	code, out, _ := runOnce(t)
	if code != exitError || !strings.Contains(out, "mem cannot run on gfx1150") {
		t.Fatalf("code %d, want 3 naming gfx1150\n%s", code, out)
	}
}

func TestMemOnGfx1151IsNotGated(t *testing.T) {
	fakeRVS(t, "level2-pass.json", 0, false)
	bundled(t)
	t.Setenv("BURNIN_RVS_KFD_TOPOLOGY", topology(t, "110501"))
	t.Setenv("BURNIN_RVS_LEVEL", "2")
	if code, out, _ := runOnce(t); code != exitPass {
		t.Fatalf("code %d, want 0: the image builds RVS's kernels for gfx1151\n%s", code, out)
	}
}

func TestGfx1151WithoutMemIsNotGated(t *testing.T) {
	fakeRVS(t, filepath.Join("gfx1151", "gpup-pebb.json"), 0, false)
	bundled(t)
	t.Setenv("BURNIN_RVS_KFD_TOPOLOGY", topology(t, "110501"))
	t.Setenv("BURNIN_RVS_MODULES", "pebb")
	if code, out, _ := runOnce(t); code != exitPass {
		t.Fatalf("code %d, want 0\n%s", code, out)
	}
}

func TestMemOnABuiltArchIsNotGated(t *testing.T) {
	fakeRVS(t, "level2-pass.json", 0, false)
	bundled(t)
	t.Setenv("BURNIN_RVS_KFD_TOPOLOGY", topology(t, "90402"))
	t.Setenv("BURNIN_RVS_LEVEL", "2")
	if code, out, _ := runOnce(t); code != exitPass {
		t.Fatalf("code %d, want 0 on gfx942\n%s", code, out)
	}
}

func TestBareVersionIsRecorded(t *testing.T) {
	if !bareVersionRe.MatchString("1.3.0") || bareVersionRe.MatchString("Segmentation fault") {
		t.Fatal("bare version pattern")
	}
}
