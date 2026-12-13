package signing

import (
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// Outside verification (#179): a published image verifies with the documented
// commands, from a client with no credentials for this repository, and CI
// keeps proving it against one published digest.

const verifyScript = "hack/signing/verify-published-image.sh"

// jobBlock returns the body of one top-level job in a workflow, comments
// stripped, so a comment that mentions a key does not count as the key.
func jobBlock(t *testing.T, workflow, job string) string {
	t.Helper()
	var out []string
	in := false
	for _, line := range strings.Split(read(t, workflow), "\n") {
		if strings.HasPrefix(line, "  ") && !strings.HasPrefix(line, "   ") && strings.HasSuffix(line, ":") {
			in = strings.TrimSpace(line) == job+":"
			continue
		}
		if in && !strings.HasPrefix(strings.TrimSpace(line), "#") {
			out = append(out, line)
		}
	}
	if len(out) == 0 {
		t.Fatalf("%s has no job %q", workflow, job)
	}
	return strings.Join(out, "\n")
}

// CI runs the outsider's check against one image pinned by digest, with the
// same cosign the publish workflows sign with, and a failure is a failure.
func TestCIVerifiesAPublishedImageFromOutside(t *testing.T) {
	job := jobBlock(t, ".github/workflows/ci.yml", "verify-published-image")
	if !strings.Contains(job, "run: bash "+verifyScript+` "${IMAGE}"`) {
		t.Errorf("ci.yml verify-published-image does not run %s on ${IMAGE}", verifyScript)
	}
	if !regexp.MustCompile(`(?m)^\s+IMAGE: ghcr\.io/baldwinspc/\S+@sha256:[0-9a-f]{64}\s*$`).MatchString(job) {
		t.Error("ci.yml verify-published-image: IMAGE must be pinned by digest; a tag can move " +
			"and the check would then be about whatever it points at today")
	}
	for _, hide := range []string{"continue-on-error", "|| true", "if: always()"} {
		if strings.Contains(job, hide) {
			t.Errorf("ci.yml verify-published-image contains %q; a network failure must "+
				"fail the job, not hide a verification failure", hide)
		}
	}
	rel := regexp.MustCompile(`(?m)cosign-release:\s*(v\d+\.\d+\.\d+)\s*$`)
	got := rel.FindStringSubmatch(job)
	want := rel.FindStringSubmatch(read(t, ".github/workflows/publish-runner.yml"))
	if got == nil || want == nil || got[1] != want[1] {
		t.Errorf("ci.yml verify-published-image installs cosign %v; publish-runner.yml signs with %v",
			got, want)
	}
}

// The script refuses a tag, and anything that is not this project's image,
// before it touches the network.
func TestVerifyScriptRefusesWhatItCannotVouchFor(t *testing.T) {
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Skip("no bash on PATH")
	}
	digest := "@sha256:" + strings.Repeat("a", 64)
	for _, ref := range []string{
		"ghcr.io/baldwinspc/glimmer-burnin-compute-smoke:v0.7.0",
		"ghcr.io/baldwinspc/glimmer-burnin-compute-smoke",
		"docker.io/library/busybox" + digest,
		"ghcr.io/someone-else/glimmer-burnin" + digest,
		"ghcr.io/baldwinspc/unrelated" + digest,
	} {
		cmd := exec.Command(bash, filepath.Join("..", "..", verifyScript), ref)
		// No cosign, gh or network: a refusal must come before any of them.
		cmd.Env = []string{"PATH=" + filepath.Dir(bash)}
		out, err := cmd.CombinedOutput()
		if err == nil {
			t.Errorf("%s: script accepted it:\n%s", ref, out)
			continue
		}
		if !strings.Contains(string(out), "never a tag") && !strings.Contains(string(out), "not an image this project publishes") {
			t.Errorf("%s: refused for the wrong reason:\n%s", ref, out)
		}
	}
}

// The docs tell an outsider to run the script, and the identity the docs print
// is the one the script pins.
func TestDocsAndScriptPinTheSameIdentity(t *testing.T) {
	doc := read(t, "docs/verifying-images.md")
	if !strings.Contains(doc, verifyScript) {
		t.Errorf("docs/verifying-images.md does not point at %s", verifyScript)
	}
	script := read(t, verifyScript)
	for _, want := range []string{
		`^https://github\\.com/baldwinSPC/glimmer-burnin/\\.github/workflows/%s@refs/(heads/main|tags/v[0-9][^/]*)$`,
		"--certificate-oidc-issuer",
		"--new-bundle-format=false",
	} {
		if !strings.Contains(script, want) {
			t.Errorf("%s no longer contains %q", verifyScript, want)
		}
	}
	for _, wf := range []string{"publish-operator", "publish-runner", "publish-chart"} {
		id := `^https://github\.com/baldwinSPC/glimmer-burnin/\.github/workflows/` + wf +
			`\.yml@refs/(heads/main|tags/v[0-9][^/]*)$`
		if !strings.Contains(doc, id) {
			t.Errorf("docs/verifying-images.md does not print the identity the script pins for %s: %s", wf, id)
		}
	}
	if info, err := os.Stat(filepath.Join("..", "..", verifyScript)); err != nil || info.Mode()&0o111 == 0 {
		t.Errorf("%s is not executable", verifyScript)
	}
}
