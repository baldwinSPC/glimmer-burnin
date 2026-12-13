// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package runners

import (
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
)

// The -rocm runners share one ROCm release and one offload-target list. The
// list (rocm_targets) and the build-time code-object check (check_offload.sh)
// live once, in runners/common, and each -rocm Dockerfile takes them with
// COPY --from=common (#693). This file holds the rest: that every image
// actually reads them, and that the check does what its name says.

func rocmDirs(t *testing.T) []string {
	t.Helper()
	var out []string
	for _, d := range runnerDirs(t) {
		if strings.HasSuffix(d, "-rocm") {
			out = append(out, d)
		}
	}
	if len(out) < 6 {
		t.Fatalf("found %d -rocm runners (%v); expected at least the six this test was written for", len(out), out)
	}
	return out
}

func readRocmTargets(t *testing.T, dir string) []string {
	t.Helper()
	b, err := readRunnerSource(t, dir, "rocm_targets")
	if err != nil {
		t.Fatalf("%s: every -rocm runner carries the shared rocm_targets list: %v", dir, err)
	}
	var out []string
	for _, l := range strings.Split(string(b), "\n") {
		if l = strings.TrimSpace(l); l != "" && !strings.HasPrefix(l, "#") {
			out = append(out, l)
		}
	}
	return out
}

func TestRocmTargetsCoverTheSupportedParts(t *testing.T) {
	got := map[string]bool{}
	for _, tgt := range readRocmTargets(t, "clockprobe-rocm") {
		got[tgt] = true
	}
	// MI210/MI250X, MI300X/MI325X, MI350X/MI355X, and the two RDNA parts the
	// runners were first built for.
	for _, want := range []string{"gfx90a", "gfx942", "gfx950", "gfx1151", "gfx1100"} {
		if !got[want] {
			t.Errorf("rocm_targets has no %s; a part with no code object here is refused by every image", want)
		}
	}
}

func TestRocmDockerfilesShareOneReleaseAndOneList(t *testing.T) {
	imageRE := regexp.MustCompile(`(?m)^ARG ROCM_IMAGE=(\S+)$`)
	images := map[string][]string{}
	for _, d := range rocmDirs(t) {
		b, err := os.ReadFile(filepath.Join(d, "Dockerfile"))
		if err != nil {
			t.Fatal(err)
		}
		df := string(b)

		m := imageRE.FindStringSubmatch(df)
		if m == nil {
			t.Errorf("%s: no ARG ROCM_IMAGE", d)
			continue
		}
		if !strings.HasPrefix(m[1], "docker.io/rocm/") {
			t.Errorf("%s: base image %q must be fully qualified (docker.io/rocm/...)", d, m[1])
		}
		images[m[1]] = append(images[m[1]], d)

		// The list comes from rocm_targets. A literal default would be a second
		// list, and a second list is how one image ends up missing a part.
		if regexp.MustCompile(`(?m)^ARG GPU_TARGETS="[^"]`).MatchString(df) {
			t.Errorf("%s: GPU_TARGETS must default to empty (the shared rocm_targets list), not a literal", d)
		}
		wants := []string{"rocm_targets", "check_offload.sh"}
		if hostCodeOnlyROCm[d] != "" {
			wants = wants[:1]
		}
		for _, want := range wants {
			if !commonFiles(d)[want] {
				t.Errorf("%s: Dockerfile never copies %s into the build (COPY --from=common)", d, want)
			}
		}
		if hostCodeOnlyROCm[d] == "" && !strings.Contains(df, "sh check_offload.sh ") {
			t.Errorf("%s: the build never checks the code objects it produced", d)
		}
		if strings.Contains(df, "repo.radeon.com/rocm/apt") {
			t.Errorf("%s: apt stops at 7.2.4; the runtime must be collected from the devel image", d)
		}
	}
	if len(images) != 1 {
		t.Errorf("the -rocm runners are on %d ROCm images, want one: %v", len(images), images)
	}
}

// rocmLineByName are the runners built on ROCm whose names have no -rocm
// suffix, so rocmDirs does not find them. They are listed here, by name, so
// that a new one is a deliberate addition rather than a name-shaped accident.
var rocmLineByName = []string{"rvs-diag"}

type rocmHold struct{ release, why string }

// rocmLineHolds are the runners named above that may not yet be on the shared
// ROCm line, with the release they are held on and why. A hold is removed by
// the change that moves the runner; it never moves to a new release.
var rocmLineHolds = map[string]rocmHold{
	"rvs-diag": {"7.2.4", "ROCmValidationSuite has published no tag for the shared line, and RVS " +
		"builds only at a real tag of the same ROCm release as its base image (#992)"},
}

var (
	rocmImageArgRE   = regexp.MustCompile(`(?m)^ARG ROCM_IMAGE=(\S+)$`)
	rocmImageRelRE   = regexp.MustCompile(`^docker\.io/rocm/[^:@]+:(\d+\.\d+(?:\.\d+)?)-[^@]*@sha256:[0-9a-f]{64}$`)
	rocmVersionArgRE = regexp.MustCompile(`(?m)^ARG ROCM_VERSION=(\S+)$`)
	rvsRefArgRE      = regexp.MustCompile(`(?m)^ARG RVS_REF=(\S+)$`)
)

// sharedRocmImage is the one ROCM_IMAGE every -rocm runner builds on.
func sharedRocmImage(t *testing.T) string {
	t.Helper()
	images := map[string]bool{}
	for _, d := range rocmDirs(t) {
		b, err := os.ReadFile(filepath.Join(d, "Dockerfile")) //nolint:gosec // a path under runners/
		if err != nil {
			t.Fatal(err)
		}
		if m := rocmImageArgRE.FindStringSubmatch(string(b)); m != nil {
			images[m[1]] = true
		}
	}
	if len(images) != 1 {
		t.Fatalf("the -rocm runners are on %d ROCm images; TestRocmDockerfilesShareOneReleaseAndOneList says why", len(images))
	}
	for img := range images {
		return img
	}
	return ""
}

// checkRocmLine reports why a Dockerfile is off the ROCm line: off the shared
// image (unless held, and then only on its recorded release), its base not
// pinned by digest, or its RVS tag or apt release naming another release.
func checkRocmLine(df, shared string, hold *rocmHold) []string {
	var errs []string
	m := rocmImageArgRE.FindStringSubmatch(df)
	if m == nil {
		return []string{"no ARG ROCM_IMAGE"}
	}
	rel := rocmImageRelRE.FindStringSubmatch(m[1])
	if rel == nil {
		return []string{"ROCM_IMAGE " + m[1] + " must be docker.io/rocm/<image>:<release>-<flavour>@sha256:<digest>"}
	}
	release := rel[1]
	if s := rocmImageRelRE.FindStringSubmatch(shared); s != nil && hold != nil && hold.release == s[1] {
		errs = append(errs, "held on "+hold.release+", which is the shared line: remove the hold")
	}
	switch {
	case hold == nil && m[1] != shared:
		errs = append(errs, "ROCM_IMAGE is "+m[1]+", want the shared "+shared)
	case hold != nil && m[1] != shared && release != hold.release:
		errs = append(errs, "ROCM_IMAGE is release "+release+", but its hold is "+hold.release+
			"; move it to the shared "+shared+" or update the hold")
	}
	if m := rvsRefArgRE.FindStringSubmatch(df); m != nil && m[1] != "rocm-"+release {
		errs = append(errs, "RVS_REF is "+m[1]+", want rocm-"+release+" (the same release as ROCM_IMAGE)")
	}
	if m := rocmVersionArgRE.FindStringSubmatch(df); m != nil && m[1] != release {
		errs = append(errs, "ROCM_VERSION is "+m[1]+", want "+release+" (the same release as ROCM_IMAGE)")
	}
	if (hold == nil || m[1] == shared) && strings.Contains(df, "repo.radeon.com/rocm/apt") {
		errs = append(errs, "apt stops at 7.2.4; the runtime must be collected from the devel image")
	}
	return errs
}

// rvs-diag has no -rocm suffix, so the one-release check above never saw it
// (#992). Listing it by name holds it to the same line, or to a recorded hold.
func TestNamedRocmRunnersAreOnTheROCmLine(t *testing.T) {
	shared := sharedRocmImage(t)
	for _, d := range rocmLineByName {
		if strings.HasSuffix(d, "-rocm") {
			t.Errorf("%s: already covered by its -rocm suffix; do not list it by name", d)
		}
		b, err := os.ReadFile(filepath.Join(d, "Dockerfile")) //nolint:gosec // a path under runners/
		if err != nil {
			t.Errorf("%s: %v", d, err)
			continue
		}
		var hold *rocmHold
		if h, ok := rocmLineHolds[d]; ok {
			hold = &h
		}
		for _, e := range checkRocmLine(string(b), shared, hold) {
			t.Errorf("%s: %s", d, e)
		}
	}
	for d := range rocmLineHolds {
		if !slices.Contains(rocmLineByName, d) {
			t.Errorf("%s: held off the ROCm line but not listed in rocmLineByName", d)
		}
	}
}

func TestCheckRocmLineRefusesADriftedRunner(t *testing.T) {
	const digest = "@sha256:0000000000000000000000000000000000000000000000000000000000000000"
	shared := "docker.io/rocm/dev-ubuntu-24.04:7.14.0-full" + digest
	old := "docker.io/rocm/dev-ubuntu-24.04:7.2.4-complete" + digest
	hold := &rocmHold{"7.2.4", "test"}
	for _, c := range []struct {
		name string
		df   string
		hold *rocmHold
		want string // "" means no error
	}{
		{"on the line", "ARG ROCM_IMAGE=" + shared + "\n", nil, ""},
		{"held, on its release", "ARG ROCM_IMAGE=" + old + "\nARG RVS_REF=rocm-7.2.4\nARG ROCM_VERSION=7.2.4\nRUN echo https://repo.radeon.com/rocm/apt/7.2.4\n", hold, ""},
		{"moved with its RVS tag", "ARG ROCM_IMAGE=" + shared + "\nARG RVS_REF=rocm-7.14.0\n", hold, ""},
		{"off the line, not held", "ARG ROCM_IMAGE=" + old + "\n", nil, "want the shared"},
		{"held, but on a third release", "ARG ROCM_IMAGE=docker.io/rocm/dev-ubuntu-24.04:7.2.3-complete" + digest + "\n", hold, "its hold is 7.2.4"},
		{"not pinned by digest", "ARG ROCM_IMAGE=docker.io/rocm/dev-ubuntu-24.04:7.14.0-full\n", nil, "@sha256"},
		{"RVS tag of another release", "ARG ROCM_IMAGE=" + shared + "\nARG RVS_REF=rocm-7.2.4\n", nil, "RVS_REF is rocm-7.2.4"},
		{"apt of another release", "ARG ROCM_IMAGE=" + old + "\nARG ROCM_VERSION=7.2.3\n", hold, "ROCM_VERSION is 7.2.3"},
		{"apt on the shared line", "ARG ROCM_IMAGE=" + shared + "\nRUN echo https://repo.radeon.com/rocm/apt/x\n", hold, "apt stops"},
		{"stale hold", "ARG ROCM_IMAGE=" + shared + "\n", &rocmHold{"7.14.0", "test"}, "remove the hold"},
	} {
		errs := strings.Join(checkRocmLine(c.df, shared, c.hold), "; ")
		if c.want == "" && errs != "" {
			t.Errorf("%s: want no error, got %s", c.name, errs)
		}
		if c.want != "" && !strings.Contains(errs, c.want) {
			t.Errorf("%s: want an error containing %q, got %q", c.name, c.want, errs)
		}
	}
}

// fakeTool writes an executable shell script into dir.
func fakeTool(t *testing.T, dir, name, body string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/sh\n"+body), 0o755); err != nil {
		t.Fatal(err)
	}
}

func runCheckOffload(t *testing.T, path string, args ...string) (string, error) {
	t.Helper()
	script, err := filepath.Abs(filepath.Join(commonDir, "check_offload.sh"))
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("/bin/sh", append([]string{script}, args...)...)
	cmd.Env = []string{"PATH=" + path}
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func TestCheckOffloadWithRocObjLs(t *testing.T) {
	tools := t.TempDir()
	bin := filepath.Join(t.TempDir(), "runner")
	if err := os.WriteFile(bin, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	listing := "1\thost-x86_64-unknown-linux-gnu-\tfile://" + bin + "#offset=1&size=0\n" +
		"1\thipv4-amdgcn-amd-amdhsa--gfx90a:xnack+\tfile://" + bin + "#offset=2&size=3\n" +
		"1\thipv4-amdgcn-amd-amdhsa--gfx942:sramecc+:xnack-\tfile://" + bin + "#offset=2&size=3\n" +
		"1\thipv4-amdgcn-amd-amdhsa--gfx1100\tfile://" + bin + "#offset=2&size=3\n"
	fakeTool(t, tools, "roc-obj-ls", "cat <<'EOF'\n"+listing+"EOF\n")
	path := tools + ":/usr/bin:/bin"

	if out, err := runCheckOffload(t, path, bin, "gfx90a", "gfx942", "gfx1100"); err != nil {
		t.Errorf("every target present must pass: %v\n%s", err, out)
	}
	// gfx950 is absent, and gfx1100 must not be satisfied by a longer name.
	out, err := runCheckOffload(t, path, bin, "gfx942", "gfx950")
	if err == nil || !strings.Contains(out, "gfx950") {
		t.Errorf("a missing target must fail and name it; err=%v out=%s", err, out)
	}
	if _, err := runCheckOffload(t, path, bin, "gfx110"); err == nil {
		t.Error("gfx110 must not be satisfied by gfx1100")
	}
}

func TestCheckOffloadFailsClosed(t *testing.T) {
	bin := filepath.Join(t.TempDir(), "runner")
	// No roc-obj-ls on PATH: the fallback reads the bundle entry names.
	if err := os.WriteFile(bin, []byte("\x00hipv4-amdgcn-amd-amdhsa--gfx942\x00more\x00"), 0o644); err != nil {
		t.Fatal(err)
	}
	if out, err := runCheckOffload(t, "/usr/bin:/bin", bin, "gfx942"); err != nil {
		t.Errorf("fallback must find the entry: %v\n%s", err, out)
	}
	if _, err := runCheckOffload(t, "/usr/bin:/bin", bin, "gfx942", "gfx950"); err == nil {
		t.Error("fallback must fail on a missing target")
	}

	// A binary with no code objects, and a lister that prints nothing, prove
	// nothing about any target and must not pass.
	empty := filepath.Join(t.TempDir(), "empty")
	if err := os.WriteFile(empty, []byte("host only"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := runCheckOffload(t, "/usr/bin:/bin", empty, "gfx942"); err == nil {
		t.Error("a binary with no code objects must fail")
	}
	tools := t.TempDir()
	fakeTool(t, tools, "roc-obj-ls", "exit 0\n")
	if _, err := runCheckOffload(t, tools+":/usr/bin:/bin", bin, "gfx942"); err == nil {
		t.Error("an empty roc-obj-ls listing must fail")
	}
	if _, err := runCheckOffload(t, "/usr/bin:/bin", bin); err == nil {
		t.Error("no targets given must be a usage error")
	}
}

// nccl-rocm refuses a part its image has no code for BEFORE any communicator is
// initialised, as the other -rocm runners do (#564). The refusal logic is
// gfx_offload.h's, tested in memory-bw-rocm; this holds that nccl-rocm calls it,
// in time, with the list the image was built from.
func TestNcclRocmRefusesUnbuiltArchBeforeBootstrap(t *testing.T) {
	src, err := os.ReadFile("nccl-rocm/rccl_pair.cc")
	if err != nil {
		t.Fatal(err)
	}
	// main() only: the helpers above it are called from main and define, not
	// perform, the RCCL calls.
	full := string(src)
	m := strings.Index(full, "int main()")
	if m < 0 {
		t.Fatal("no main() in rccl_pair.cc")
	}
	s := full[m:]
	refuse := strings.Index(s, "gfxoffload::refusal(gfxoffload::kBuiltTargets")
	if refuse < 0 {
		t.Fatal("rccl_pair.cc never calls gfxoffload::refusal against kBuiltTargets")
	}
	for _, later := range []string{"ncclGetUniqueId", "ncclCommInitAll", "ncclCommInitRank"} {
		if i := strings.Index(s, later); i >= 0 && i < refuse {
			t.Errorf("the arch refusal comes after %s; it must precede every RCCL call", later)
		}
	}
	if !strings.Contains(s[refuse:refuse+400], "errored(") {
		t.Error("a refused arch must be reported as an Error (hardware unjudged), not a Fail or Skip")
	}
	df, err := os.ReadFile("nccl-rocm/Dockerfile")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"gfx_offload.h", `-DBURNIN_BUILT_TARGETS="\"${targets}\""`} {
		if !strings.Contains(string(df), want) {
			t.Errorf("nccl-rocm/Dockerfile lacks %s", want)
		}
	}
}

// hostCodeOnlyROCm are the -rocm runners whose binary is host code with no
// device code of its own, so there are no code objects for check_offload.sh to
// find. A hipcc build with offload targets and no kernel embeds none, and the
// check would fail the image.
var hostCodeOnlyROCm = map[string]string{
	"nccl-rocm":           "host code calling RCCL; its Dockerfile asserts RCCL's code objects instead",
	"pcie-link-soak-rocm": "every byte it moves is a hipMemcpyAsync on the DMA engines; it launches no kernel",
}
