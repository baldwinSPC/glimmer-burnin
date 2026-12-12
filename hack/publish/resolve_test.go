// Package publish holds the tests for .github/workflows/publish-runner.yml's
// prepare step, hack/publish/resolve-runners.sh.
//
// The publish workflow runs by hand and rarely, so it is the code least likely
// to be noticed when it breaks — and when it breaks it burns an immutable
// version number. Everything that decides WHAT a dispatch publishes lives in
// the script so that it can run here, on every PR.
package publish

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"
)

const (
	script   = "resolve-runners.sh"
	workflow = "../../.github/workflows/publish-runner.yml"
	ciYAML   = "../../.github/workflows/ci.yml"
)

type runnerOut struct {
	Runner  string `json:"runner"`
	Package string `json:"package"`
	Image   string `json:"image"`
	Ref     string `json:"ref"`
	Want    string `json:"want"`
	Count   int    `json:"count"`
}

type buildOut struct {
	Runner   string `json:"runner"`
	Image    string `json:"image"`
	Platform string `json:"platform"`
	Host     string `json:"host"`
	Arch     string `json:"arch"`
}

type resolved struct {
	tag, verification, arch string
	runners                 []runnerOut
	builds                  []buildOut
}

// fixture makes a runners/ directory holding the named runners, each with a
// Dockerfile, plus one directory with no Dockerfile at all.
func fixture(t *testing.T, names ...string) string {
	t.Helper()
	dir := t.TempDir()
	for _, n := range names {
		if err := os.MkdirAll(filepath.Join(dir, n), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, n, "Dockerfile"), []byte("FROM scratch\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.MkdirAll(filepath.Join(dir, "not-a-runner"), 0o755); err != nil {
		t.Fatal(err)
	}
	return dir
}

// run executes the script with exactly env (plus PATH), and returns its parsed
// outputs, or the error text if it refused.
func run(t *testing.T, env map[string]string) (resolved, string, bool) {
	t.Helper()
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Skip("no bash on PATH")
	}
	out := filepath.Join(t.TempDir(), "github_output")
	cmd := exec.Command(bash, script)
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "GITHUB_OUTPUT=" + out}
	if _, ok := env["OWNER"]; !ok {
		cmd.Env = append(cmd.Env, "OWNER=baldwinSPC")
	}
	for k, v := range env {
		cmd.Env = append(cmd.Env, k+"="+v)
	}
	stdout, err := cmd.CombinedOutput()
	if err != nil {
		return resolved{}, string(stdout), false
	}
	data, rerr := os.ReadFile(out)
	if rerr != nil {
		t.Fatalf("script succeeded but wrote no outputs: %v\n%s", rerr, stdout)
	}
	var r resolved
	for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
		k, v, _ := strings.Cut(line, "=")
		switch k {
		case "tag":
			r.tag = v
		case "verification":
			r.verification = v
		case "arch":
			r.arch = v
		case "runners":
			if err := json.Unmarshal([]byte(v), &r.runners); err != nil {
				t.Fatalf("runners output is not JSON the workflow's fromJSON can read: %v\n%s", err, v)
			}
		case "builds":
			if err := json.Unmarshal([]byte(v), &r.builds); err != nil {
				t.Fatalf("builds output is not JSON the workflow's fromJSON can read: %v\n%s", err, v)
			}
		}
	}
	return r, string(stdout), true
}

func mustRun(t *testing.T, env map[string]string) resolved {
	t.Helper()
	r, msg, ok := run(t, env)
	if !ok {
		t.Fatalf("script refused %v:\n%s", env, msg)
	}
	return r
}

func mustRefuse(t *testing.T, env map[string]string, want string) {
	t.Helper()
	_, msg, ok := run(t, env)
	if ok {
		t.Fatalf("script accepted %v; it must refuse it (%s)", env, want)
	}
	if !strings.Contains(msg, "::error::") || !strings.Contains(msg, want) {
		t.Errorf("refusal of %v does not say %q:\n%s", env, want, msg)
	}
}

// A verified publish of one runner is exactly what the workflow did before it
// learned about modes and lists: tag <version>, both platforms.
func TestAVerifiedPublishIsUnchanged(t *testing.T) {
	dir := fixture(t, "compute-smoke")
	r := mustRun(t, map[string]string{"RUNNERS_DIR": dir, "RUNNER": "compute-smoke", "VERSION": "v0.11.0", "CUDA_ARCH": "default"})
	if r.tag != "v0.11.0" || r.verification != "hardware-verified" || r.arch != "" {
		t.Errorf("got tag=%q verification=%q arch=%q", r.tag, r.verification, r.arch)
	}
	if len(r.runners) != 1 || r.runners[0].Ref != "ghcr.io/baldwinspc/glimmer-burnin-compute-smoke:v0.11.0" {
		t.Fatalf("runners = %+v", r.runners)
	}
	if r.runners[0].Want != "linux/amd64 linux/arm64" || r.runners[0].Count != 2 || len(r.builds) != 2 {
		t.Errorf("a non-ROCm runner must build both platforms: %+v %+v", r.runners[0], r.builds)
	}
	// MODE unset means verified: a dispatch that predates the input, or a
	// caller that leaves it out, gets the old behaviour.
}

// The whole point of the mode: the tag says -unverified and the annotation
// value says unverified-on-hardware, from the same decision.
func TestAnUnverifiedPublishSuffixesTheTag(t *testing.T) {
	dir := fixture(t, "memory-retention")
	r := mustRun(t, map[string]string{"RUNNERS_DIR": dir, "RUNNER": "memory-retention", "VERSION": "v0.11.0", "MODE": "unverified"})
	if r.tag != "v0.11.0-unverified" {
		t.Errorf("tag = %q, want v0.11.0-unverified", r.tag)
	}
	if r.verification != "unverified-on-hardware" {
		t.Errorf("verification = %q, want unverified-on-hardware", r.verification)
	}
	if got := r.runners[0].Ref; got != "ghcr.io/baldwinspc/glimmer-burnin-memory-retention:v0.11.0-unverified" {
		t.Errorf("ref = %q", got)
	}
}

func TestRefusals(t *testing.T) {
	dir := fixture(t, "nccl", "gpu-burn")
	base := func(kv ...string) map[string]string {
		m := map[string]string{"RUNNERS_DIR": dir, "RUNNER": "nccl", "VERSION": "v0.11.0"}
		for i := 0; i+1 < len(kv); i += 2 {
			m[kv[i]] = kv[i+1]
		}
		return m
	}
	for _, tc := range []struct {
		name string
		env  map[string]string
		want string
	}{
		{"latest, verified", base("VERSION", "latest"), "latest"},
		{"latest, unverified", base("VERSION", "Latest", "MODE", "unverified"), "latest"},
		{"suffix typed by hand", base("VERSION", "v0.11.0-unverified", "MODE", "unverified"), "already says 'unverified'"},
		{"suffix on a verified publish", base("VERSION", "v0.11.0-unverified"), "already says 'unverified'"},
		{"unknown mode", base("MODE", "maybe"), "mode must be"},
		{"no version", base("VERSION", ""), "version is required"},
		{"no runner", base("RUNNER", ""), "no runner named"},
		{"not a directory", base("RUNNERS", "nccl,nope"), "nope"},
		{"directory without a Dockerfile", base("RUNNER", "not-a-runner"), "Dockerfile does not exist"},
		{"glob", base("RUNNER", "*"), "not a runner name"},
		{"path traversal", base("RUNNER", "../nccl"), "not a runner name"},
		{"double hyphen breaks the artifact pattern", base("RUNNER", "nccl--x"), "not a runner name"},
		{"all in verified mode", base("RUNNERS", "all"), "only accepted with mode=unverified"},
		{"all mixed with names", base("RUNNERS", "all nccl", "MODE", "unverified"), "cannot be combined"},
		{"explicit gencode, many runners", base("RUNNERS", "nccl gpu-burn", "CUDA_ARCH", "sm_121a"), "publish the runner that needs it on its own"},
	} {
		t.Run(tc.name, func(t *testing.T) { mustRefuse(t, tc.env, tc.want) })
	}
}

// An explicit gencode is still fine for the single runner it was meant for.
func TestAnExplicitGencodeIsAcceptedForOneRunner(t *testing.T) {
	dir := fixture(t, "compute-smoke")
	r := mustRun(t, map[string]string{"RUNNERS_DIR": dir, "RUNNERS": "compute-smoke", "VERSION": "v1.0.0", "CUDA_ARCH": "sm_121a"})
	if r.arch != "sm_121a" {
		t.Errorf("arch = %q, want sm_121a", r.arch)
	}
}

// A list publishes each runner once, with its OWN platform set, and the build
// matrix has exactly one leg per (runner, platform).
func TestAListRespectsEachRunnersPlatforms(t *testing.T) {
	dir := fixture(t, "nccl", "nccl-rocm", "xpu-diag")
	r := mustRun(t, map[string]string{
		"RUNNERS_DIR": dir, "RUNNERS": "nccl, nccl-rocm nccl,xpu-diag", "VERSION": "v0.11.0", "MODE": "unverified",
		// The single-runner choice has a default in the dispatch form, so it is
		// always set; a list must override it rather than add to it.
		"RUNNER": "gpu-burn",
	})
	byName := map[string]runnerOut{}
	for _, x := range r.runners {
		if _, dup := byName[x.Runner]; dup {
			t.Errorf("%s listed twice", x.Runner)
		}
		byName[x.Runner] = x
	}
	if len(byName) != 3 {
		t.Fatalf("want nccl, nccl-rocm and xpu-diag, got %+v", r.runners)
	}
	if got := byName["nccl"]; got.Want != "linux/amd64 linux/arm64" || got.Count != 2 {
		t.Errorf("nccl: %+v", got)
	}
	for _, amd := range []string{"nccl-rocm", "xpu-diag"} {
		if got := byName[amd]; got.Want != "linux/amd64" || got.Count != 1 {
			t.Errorf("%s must be amd64-only: %+v", amd, got)
		}
	}
	legs := map[string]int{}
	for _, b := range r.builds {
		legs[b.Runner]++
		if b.Image != byName[b.Runner].Image {
			t.Errorf("build leg %+v pushes to a different image than its merge leg %+v", b, byName[b.Runner])
		}
		if b.Runner != "nccl" && b.Platform == "linux/arm64" {
			t.Errorf("%s got an arm64 leg", b.Runner)
		}
	}
	for name, x := range byName {
		if legs[name] != x.Count {
			t.Errorf("%s: %d build legs, but the merge job will wait for %d digests", name, legs[name], x.Count)
		}
	}
}

// `all` is every runner directory in the REAL tree, except xpu-diag, and every
// ROCm runner in it is amd64-only.
func TestAllIsEveryRealRunnerButXPUDiag(t *testing.T) {
	r := mustRun(t, map[string]string{"RUNNERS_DIR": "../../runners", "RUNNERS": "all", "VERSION": "v0.11.0", "MODE": "unverified"})

	entries, err := os.ReadDir("../../runners")
	if err != nil {
		t.Fatal(err)
	}
	var want []string
	for _, e := range entries {
		if !e.IsDir() || e.Name() == "xpu-diag" {
			continue
		}
		if _, err := os.Stat(filepath.Join("../../runners", e.Name(), "Dockerfile")); err == nil {
			want = append(want, e.Name())
		}
	}
	var got []string
	for _, x := range r.runners {
		got = append(got, x.Runner)
		if !strings.HasSuffix(x.Ref, ":v0.11.0-unverified") {
			t.Errorf("%s: ref %q", x.Runner, x.Ref)
		}
		if strings.HasSuffix(x.Runner, "-rocm") && x.Want != "linux/amd64" {
			t.Errorf("%s is a ROCm runner and must be amd64-only, got %q", x.Runner, x.Want)
		}
	}
	sort.Strings(want)
	sort.Strings(got)
	if strings.Join(got, " ") != strings.Join(want, " ") {
		t.Errorf("all resolved to\n  %v\nwant\n  %v", got, want)
	}
	// 256 is GitHub's per-matrix job limit. Far off today, and worth knowing
	// about before a dispatch fails at schedule time rather than after.
	if len(r.builds) > 256 {
		t.Errorf("all needs %d build legs; a matrix allows 256", len(r.builds))
	}
}

// The script's amd64-only list and ci.yml's arm64 excludes are two hardcoded
// lists of the same fact (#319). They used to be kept in step by review alone.
func TestAmd64OnlyAgreesWithCI(t *testing.T) {
	ci, err := os.ReadFile(ciYAML)
	if err != nil {
		t.Fatal(err)
	}
	excl := regexp.MustCompile(`(?m)^\s*- runner: (\S+)\s*\n\s*platform: linux/arm64\s*$`)
	ciSet := map[string]bool{}
	for _, m := range excl.FindAllStringSubmatch(string(ci), -1) {
		ciSet[m[1]] = true
	}
	if len(ciSet) == 0 {
		t.Fatal("found no arm64 excludes in ci.yml; this parser no longer matches it")
	}

	entries, err := os.ReadDir("../../runners")
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range entries {
		if _, err := os.Stat(filepath.Join("../../runners", e.Name(), "Dockerfile")); err == nil {
			names = append(names, e.Name())
		}
	}
	r := mustRun(t, map[string]string{"RUNNERS_DIR": "../../runners", "RUNNERS": strings.Join(names, ","), "VERSION": "v0.11.0", "MODE": "unverified"})
	for _, x := range r.runners {
		amd := x.Want == "linux/amd64"
		// xpu-diag is amd64-only for publishing but ci.yml does not build it
		// on arm64 for a different reason; only check the runners ci.yml names.
		if ciSet[x.Runner] && !amd {
			t.Errorf("ci.yml excludes arm64 for %s but the publish workflow would build it", x.Runner)
		}
		if amd && !ciSet[x.Runner] && x.Runner != "xpu-diag" {
			t.Errorf("the publish workflow treats %s as amd64-only but ci.yml builds it on arm64", x.Runner)
		}
	}
}

// ── The workflow itself ────────────────────────────────────────────────────────

func readWorkflow(t *testing.T) string {
	t.Helper()
	b, err := os.ReadFile(workflow)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// step returns the body of the named step: from its `- name:` line to the next
// one at the same indentation.
func step(t *testing.T, wf, name string) string {
	t.Helper()
	start := strings.Index(wf, "- name: "+name)
	if start < 0 {
		t.Fatalf("publish-runner.yml has no step %q", name)
	}
	rest := wf[start+1:]
	if end := strings.Index(rest, "\n      - "); end >= 0 {
		rest = rest[:end]
	}
	return rest
}

func TestTheWorkflowRunsTheScript(t *testing.T) {
	wf := readWorkflow(t)
	if !strings.Contains(wf, "run: bash hack/publish/resolve-runners.sh") {
		t.Error("publish-runner.yml does not run hack/publish/resolve-runners.sh, so these tests test nothing it does")
	}
	for _, in := range []string{"MODE: ${{ inputs.mode }}", "RUNNERS: ${{ inputs.runners }}", "VERSION: ${{ inputs.version }}", "CUDA_ARCH: ${{ inputs.cuda_arch }}"} {
		if !strings.Contains(wf, in) {
			t.Errorf("the resolve step is not passed %q", in)
		}
	}
	if !strings.Contains(wf, "options: [verified, unverified]") {
		t.Error("the mode input does not offer exactly verified and unverified")
	}
}

// Signing and attestation are identical in both modes: nothing about them may
// be conditional.
func TestUnverifiedImagesAreSignedAndAttestedLikeAnyOther(t *testing.T) {
	wf := readWorkflow(t)
	sign := step(t, wf, "Sign the manifest list and every per-architecture image")
	if strings.Contains(sign, "\n        if:") {
		t.Error("the signing step is conditional. An unverified image must be signed exactly like a verified one, so a site can gate on the signature either way.")
	}
	if strings.Contains(wf, "provenance: false") || strings.Contains(wf, "sbom: false") || !strings.Contains(wf, "provenance: true") || !strings.Contains(wf, "sbom: true") {
		t.Error("provenance and SBOM attestations must be unconditionally on")
	}
	if strings.Contains(wf, "inputs.mode ==") || strings.Contains(wf, "inputs.mode !=") {
		t.Error("the workflow branches on inputs.mode directly. The mode's only effects are the tag and the annotation, both decided by resolve-runners.sh.")
	}
}

// The image says it is unverified: as a label, as a manifest annotation, as an
// index annotation, and the merge job reads the index annotation back.
func TestTheImageCarriesItsVerificationStatus(t *testing.T) {
	wf := readWorkflow(t)
	const key = "ai.glimmer.burnin.hardware-verification="
	for _, want := range []string{
		"            " + key + "${{ needs.prepare.outputs.verification }}",
		"manifest:" + key + "${{ needs.prepare.outputs.verification }}",
		`--annotation "index:` + key + `${VERIFICATION}"`,
	} {
		if !strings.Contains(wf, want) {
			t.Errorf("publish-runner.yml does not set %q", want)
		}
	}
	assert := step(t, wf, "Assert the tag says whether it was verified on hardware")
	if !strings.Contains(assert, `.annotations["ai.glimmer.burnin.hardware-verification"]`) {
		t.Error("the merge job does not read the index annotation back from the registry")
	}
}

// No `latest`, anywhere a tag is created.
func TestTheWorkflowNeverTagsLatest(t *testing.T) {
	wf := readWorkflow(t)
	for i, line := range strings.Split(wf, "\n") {
		l := strings.TrimSpace(line)
		if strings.HasPrefix(l, "#") {
			continue
		}
		// Anything that names a tag: buildx's -t, build-push-action's tags:,
		// or metadata-action's flavor/raw forms (whose defaults add latest).
		namesTag := strings.Contains(l, " -t ") || strings.HasPrefix(l, "tags:") ||
			strings.Contains(l, "type=raw") || strings.HasPrefix(l, "flavor:")
		if namesTag && (strings.Contains(l, "latest") || strings.HasPrefix(l, "flavor:") || strings.Contains(l, "type=raw")) {
			t.Errorf("publish-runner.yml:%d may create a latest tag: %s", i+1, l)
		}
	}
	if n := strings.Count(wf, "docker buildx imagetools create"); n != 1 {
		t.Errorf("%d `imagetools create` calls; the merge job's one call is the only place a tag is created", n)
	}
}

// A runner's merge leg must download only ITS digests. digest-<runner>-* would
// give nccl's leg nccl-rocm's digest too.
func TestDigestArtifactsCannotCrossRunners(t *testing.T) {
	wf := readWorkflow(t)
	if !strings.Contains(wf, "name: digest_${{ matrix.runner }}_${{ matrix.arch }}") ||
		!strings.Contains(wf, "pattern: digest_${{ matrix.runner }}_*") {
		t.Error("digest artifacts must be named digest_<runner>_<arch> and downloaded as digest_<runner>_*")
	}
}
