package releaseworkflow

import (
	"os"
	"path/filepath"
	"regexp"
	"testing"

	"gopkg.in/yaml.v3"
)

// The CLI release workflow holds the only token that can publish a release and
// the OIDC token that mints a signing certificate. These guards keep both
// scoped to the one job that uses them, keep the tests out of that job, and
// keep every action pinned by commit.

type workflow struct {
	Permissions map[string]string `yaml:"permissions"`
	Jobs        map[string]job    `yaml:"jobs"`
}

type job struct {
	Needs       yaml.Node         `yaml:"needs"`
	Permissions map[string]string `yaml:"permissions"`
	Steps       []step            `yaml:"steps"`
}

type step struct {
	Name string `yaml:"name"`
	Uses string `yaml:"uses"`
	Run  string `yaml:"run"`
}

func load(t *testing.T) workflow {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("..", "..", ".github", "workflows", "release-cli.yml"))
	if err != nil {
		t.Fatal(err)
	}
	var w workflow
	if err := yaml.Unmarshal(data, &w); err != nil {
		t.Fatal(err)
	}
	return w
}

func needs(j job) []string {
	var out []string
	switch j.Needs.Kind {
	case yaml.ScalarNode:
		out = append(out, j.Needs.Value)
	case yaml.SequenceNode:
		for _, n := range j.Needs.Content {
			out = append(out, n.Value)
		}
	}
	return out
}

func TestReleaseJobPermissionsAreExactlyWhatItUses(t *testing.T) {
	w := load(t)
	rel, ok := w.Jobs["release"]
	if !ok {
		t.Fatal("no release job")
	}
	want := map[string]string{"contents": "write", "id-token": "write", "attestations": "write"}
	if len(rel.Permissions) != len(want) {
		t.Errorf("release permissions = %v, want exactly %v", rel.Permissions, want)
	}
	for k, v := range want {
		if rel.Permissions[k] != v {
			t.Errorf("release permissions[%s] = %q, want %q", k, rel.Permissions[k], v)
		}
	}
}

func TestOnlyTheReleaseJobCanWriteOrMintTokens(t *testing.T) {
	w := load(t)
	if w.Permissions["contents"] != "read" || len(w.Permissions) != 1 {
		t.Errorf("workflow-level permissions = %v, want only contents: read", w.Permissions)
	}
	for name, j := range w.Jobs {
		if name == "release" {
			continue
		}
		for k, v := range j.Permissions {
			if v == "write" {
				t.Errorf("job %s has %s: write; only release may", name, k)
			}
		}
	}
}

func TestReleaseNeedsTestAndTestsDoNotRunInRelease(t *testing.T) {
	w := load(t)
	found := false
	for _, n := range needs(w.Jobs["release"]) {
		if n == "test" {
			found = true
		}
	}
	if !found {
		t.Error("release job does not declare needs: test")
	}
	if _, ok := w.Jobs["test"]; !ok {
		t.Fatal("no test job")
	}
	for _, s := range w.Jobs["release"].Steps {
		if regexp.MustCompile(`go test|govulncheck`).MatchString(s.Run) {
			t.Errorf("release job runs %q: tests belong in the read-only test job", s.Run)
		}
	}
}

var pinned = regexp.MustCompile(`@[0-9a-f]{40}$`)

func TestEveryActionIsPinnedBySHA(t *testing.T) {
	w := load(t)
	for name, j := range w.Jobs {
		for _, s := range j.Steps {
			if s.Uses == "" {
				continue
			}
			if !pinned.MatchString(s.Uses) {
				t.Errorf("job %s: %q is not pinned to a 40-character commit SHA", name, s.Uses)
			}
		}
	}
}

func TestProvenanceIsAttestedFromTheReleaseJob(t *testing.T) {
	w := load(t)
	has := func(j job) bool {
		for _, s := range j.Steps {
			if regexp.MustCompile(`^actions/attest-build-provenance@`).MatchString(s.Uses) {
				return true
			}
		}
		return false
	}
	if !has(w.Jobs["release"]) {
		t.Error("release job does not attest build provenance")
	}
	for name, j := range w.Jobs {
		if name != "release" && (has(j) || j.Permissions["attestations"] != "") {
			t.Errorf("job %s attests or holds attestations permission; only release may", name)
		}
	}
}

func TestSyftDownloadIsChecksumVerified(t *testing.T) {
	for _, s := range load(t).Jobs["release"].Steps {
		if regexp.MustCompile(`syft`).MatchString(s.Run) {
			if !regexp.MustCompile(`sha256sum --check`).MatchString(s.Run) {
				t.Error("syft is downloaded without a sha256 check")
			}
			return
		}
	}
	t.Error("no syft install step in the release job")
}
