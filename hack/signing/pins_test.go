package signing

import (
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// A third-party action is code that runs with this repository's token — and, in
// the publish workflows, with `id-token: write` and `packages: write`. A tag
// such as `@v4` is a pointer its owner can move; a full commit SHA is not.

var usesLine = regexp.MustCompile(`^\s*(?:-\s+)?uses:\s*(\S+)(.*)$`)
var pinned = regexp.MustCompile(`^[^@\s]+@[0-9a-f]{40}$`)

func workflowFiles(t *testing.T) []string {
	t.Helper()
	files, err := filepath.Glob(filepath.Join("..", "..", ".github", "workflows", "*.yml"))
	if err != nil || len(files) == 0 {
		t.Fatalf("no workflows found: %v", err)
	}
	return files
}

// Every `uses:` is a full commit SHA, with the tag it was resolved from in a
// trailing comment so a reviewer (and Dependabot) can see what it means.
func TestActionsPinnedBySHA(t *testing.T) {
	for _, f := range workflowFiles(t) {
		body := read(t, strings.TrimPrefix(filepath.ToSlash(f), "../../"))
		for i, line := range strings.Split(body, "\n") {
			m := usesLine.FindStringSubmatch(line)
			if m == nil || strings.HasPrefix(strings.TrimSpace(line), "#") {
				continue
			}
			if strings.HasPrefix(m[1], "./") {
				continue
			}
			if !pinned.MatchString(m[1]) {
				t.Errorf("%s:%d uses %s: pin to a full commit SHA", filepath.Base(f), i+1, m[1])
			} else if !strings.Contains(m[2], "# v") {
				t.Errorf("%s:%d %s has no trailing `# vX.Y.Z` comment naming its tag", filepath.Base(f), i+1, m[1])
			}
		}
	}
}

// Tools installed by the workflows are exact versions, and nothing is piped
// from a branch into a shell.
func TestWorkflowToolsPinned(t *testing.T) {
	ci := read(t, ".github/workflows/ci.yml")
	if strings.Contains(ci, "get-helm-3") {
		t.Error("ci.yml pipes the helm install script from a branch into a shell; " +
			"download a pinned release and verify its sha256")
	}
	if !strings.Contains(ci, "sha256sum -c") {
		t.Error("ci.yml does not verify the helm download against a checksum")
	}
	if rel := read(t, ".github/workflows/release-cli.yml"); strings.Contains(rel, "~>") {
		t.Error("release-cli.yml floats goreleaser with a range; pin an exact version")
	}
	cosign := regexp.MustCompile(`(?m)cosign-release:\s*v\d+\.\d+\.\d+\s*$`)
	for _, wf := range []string{
		".github/workflows/ci.yml",
		".github/workflows/release-cli.yml",
		".github/workflows/publish-operator.yml",
		".github/workflows/publish-runner.yml",
	} {
		body := read(t, wf)
		if n := strings.Count(body, "sigstore/cosign-installer@"); n != len(cosign.FindAllString(body, -1)) {
			t.Errorf("%s: every cosign-installer step needs an exact cosign-release", wf)
		}
	}
}
