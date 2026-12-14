package signing

import (
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"sigs.k8s.io/yaml"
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
}

// Every sigstore/cosign-installer step, in every workflow, pins the cosign it
// installs. Without `cosign-release` the action installs its own default, so a
// cosign-installer bump (v4 defaults to cosign v3) silently changes the signer.
func TestCosignReleasePinned(t *testing.T) {
	cosignRelease := regexp.MustCompile(`^\s*cosign-release:\s*v\d+\.\d+\.\d+\s*$`)
	seen := 0
	for _, f := range workflowFiles(t) {
		lines := strings.Split(read(t, strings.TrimPrefix(filepath.ToSlash(f), "../../")), "\n")
		for i, line := range lines {
			if !strings.Contains(line, "sigstore/cosign-installer@") || strings.HasPrefix(strings.TrimSpace(line), "#") {
				continue
			}
			seen++
			if !stepHas(lines, i, cosignRelease) {
				t.Errorf("%s:%d cosign-installer step has no exact `cosign-release: vX.Y.Z`", filepath.Base(f), i+1)
			}
		}
	}
	if seen == 0 {
		t.Fatal("no cosign-installer steps found; the scan is broken")
	}
}

// stepHas reports whether the workflow step starting at lines[start] (a
// `- uses:` line) contains a line matching re before the next step or the end
// of the steps list.
func stepHas(lines []string, start int, re *regexp.Regexp) bool {
	dash := len(lines[start]) - len(strings.TrimLeft(lines[start], " "))
	for _, l := range lines[start+1:] {
		trimmed := strings.TrimSpace(l)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		if indent := len(l) - len(strings.TrimLeft(l, " ")); indent <= dash {
			return false
		}
		if re.MatchString(l) {
			return true
		}
	}
	return false
}

// Ubuntu interim releases that runner bases must never move to.
var nonLTSUbuntu = []string{"24.10", "25.04", "25.10"}

// Dependabot must not propose a base-distro major or a Go major/minor from a
// FROM line: those need go.mod, every runner GO_IMAGE, the docs and the lint
// GOTOOLCHAIN to move together, and a distro major is a hardware verification.
func TestDependabotDockerIgnores(t *testing.T) {
	var cfg struct {
		Updates []struct {
			Ecosystem string `json:"package-ecosystem"`
			Ignore    []struct {
				Name     string   `json:"dependency-name"`
				Types    []string `json:"update-types"`
				Versions []string `json:"versions"`
			} `json:"ignore"`
		} `json:"updates"`
	}
	if err := yaml.Unmarshal([]byte(read(t, ".github/dependabot.yml")), &cfg); err != nil {
		t.Fatalf("parse dependabot.yml: %v", err)
	}
	want := map[string][]string{
		"ubuntu":         {"version-update:semver-major"},
		"library/ubuntu": {"version-update:semver-major"},
		"golang":         {"version-update:semver-major", "version-update:semver-minor"},
	}
	docker := 0
	for i, u := range cfg.Updates {
		if u.Ecosystem != "docker" {
			continue
		}
		docker++
		got := map[string]map[string]bool{}
		for _, ig := range u.Ignore {
			if got[ig.Name] == nil {
				got[ig.Name] = map[string]bool{}
			}
			for _, ty := range ig.Types {
				got[ig.Name][ty] = true
			}
			for _, v := range ig.Versions {
				got[ig.Name]["version:"+v] = true
			}
		}
		for name, types := range want {
			for _, ty := range types {
				if !got[name][ty] {
					t.Errorf("dependabot.yml updates[%d] (docker): missing ignore %s on %s", i, name, ty)
				}
			}
		}
		// Interim (non-LTS) Ubuntu releases: 24.04 -> 24.10 is a semver minor, so
		// the major ignore above does not catch it. LTS tags must stay visible.
		for _, name := range []string{"ubuntu", "library/ubuntu"} {
			for _, v := range nonLTSUbuntu {
				if !got[name]["version:"+v] {
					t.Errorf("dependabot.yml updates[%d] (docker): %s does not ignore non-LTS %s", i, name, v)
				}
			}
			for _, v := range []string{"24.04", "26.04"} {
				if got[name]["version:"+v] {
					t.Errorf("dependabot.yml updates[%d] (docker): %s ignores LTS %s", i, name, v)
				}
			}
		}
	}
	if docker == 0 {
		t.Fatal("dependabot.yml has no docker entry; the scan is broken")
	}
}
