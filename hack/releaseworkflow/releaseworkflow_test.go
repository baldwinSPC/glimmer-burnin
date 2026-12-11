package releaseworkflow

import (
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// The CLI release workflow holds the only token that can publish a release and
// the OIDC token that mints a signing certificate. These guards keep both
// scoped to the one job that uses them, keep the tests out of that job, and
// keep every action pinned by commit.

type workflow struct {
	On          yaml.Node         `yaml:"on"`
	Permissions map[string]string `yaml:"permissions"`
	Concurrency struct {
		Group            string `yaml:"group"`
		CancelInProgress bool   `yaml:"cancel-in-progress"`
	} `yaml:"concurrency"`
	Jobs map[string]job `yaml:"jobs"`
}

type job struct {
	Needs       yaml.Node         `yaml:"needs"`
	Permissions map[string]string `yaml:"permissions"`
	Environment string            `yaml:"environment"`
	Steps       []step            `yaml:"steps"`
}

type step struct {
	Name string `yaml:"name"`
	Uses string `yaml:"uses"`
	Run  string `yaml:"run"`
}

func load(t *testing.T) workflow { return loadFile(t, "release-cli.yml") }

func loadFile(t *testing.T, name string) workflow {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("..", "..", ".github", "workflows", name))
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

// ---- Every publish workflow ------------------------------------------------
//
// The CLI release is guarded above in more detail. The three below hold the
// credentials that can push an image or a release and mint a signing identity:
// whatever any of them gets wrong is signed with the project's name on it.

var publishWorkflows = []string{"publish-operator.yml", "publish-runner.yml", "release-cli.yml"}

// wantPermissions is the exact permission set each publishing job may hold, and
// the only place a write scope or an OIDC token may appear. A job missing from
// this table must hold no permissions at all.
var wantPermissions = map[string]map[string]map[string]string{
	"publish-operator.yml": {
		"guard":   {},
		"pins":    {"contents": "read"},
		"scan":    {"contents": "read"},
		"publish": {"contents": "read", "packages": "write", "id-token": "write", "attestations": "write"},
	},
	"publish-runner.yml": {
		"guard":   {},
		"prepare": {"packages": "read"},
		"build":   {"contents": "read", "packages": "write"},
		"scan":    {"packages": "read"},
		"merge":   {"packages": "write", "id-token": "write", "attestations": "write"},
	},
	"release-cli.yml": {
		"guard":   {},
		"test":    {"contents": "read"},
		"release": {"contents": "write", "id-token": "write", "attestations": "write"},
	},
}

func TestPublishJobsHoldExactlyTheirPermissions(t *testing.T) {
	for _, f := range publishWorkflows {
		w := loadFile(t, f)
		if !reflect.DeepEqual(w.Permissions, map[string]string{"contents": "read"}) {
			t.Errorf("%s: workflow-level permissions = %v, want only contents: read", f, w.Permissions)
		}
		want := wantPermissions[f]
		for name, j := range w.Jobs {
			exp, ok := want[name]
			if !ok {
				t.Errorf("%s: job %q has no entry in wantPermissions; decide what it may hold", f, name)
				continue
			}
			if j.Permissions == nil {
				t.Errorf("%s: job %q has no permissions block and would inherit the workflow's", f, name)
			}
			if len(j.Permissions) == 0 && len(exp) == 0 {
				continue
			}
			if !reflect.DeepEqual(j.Permissions, exp) {
				t.Errorf("%s: job %q permissions = %v, want exactly %v", f, name, j.Permissions, exp)
			}
		}
		for name := range want {
			if _, ok := w.Jobs[name]; !ok {
				t.Errorf("%s: expected job %q is gone", f, name)
			}
		}
	}
}

func TestPublishTriggersAreNarrow(t *testing.T) {
	for _, f := range publishWorkflows {
		w := loadFile(t, f)
		if w.On.Kind != yaml.MappingNode {
			t.Fatalf("%s: on: is not a mapping", f)
		}
		for i := 0; i < len(w.On.Content); i += 2 {
			key, val := w.On.Content[i].Value, w.On.Content[i+1]
			switch key {
			case "workflow_dispatch":
			case "push":
				// Only a tag filter, and only for release tags: no branches.
				var push struct {
					Tags     []string `yaml:"tags"`
					Branches []string `yaml:"branches"`
				}
				if err := val.Decode(&push); err != nil {
					t.Fatal(err)
				}
				if f != "release-cli.yml" {
					t.Errorf("%s: only the CLI release may trigger on push", f)
				}
				if len(push.Branches) != 0 || len(push.Tags) == 0 {
					t.Errorf("%s: push trigger must filter on tags only, got %+v", f, push)
				}
				for _, tag := range push.Tags {
					if !strings.HasPrefix(tag, "v[0-9]") {
						t.Errorf("%s: tag filter %q must start v[0-9]", f, tag)
					}
				}
			default:
				t.Errorf("%s: trigger %q is not allowed on a publish workflow (pull_request and workflow_run run attacker-influenced refs next to these credentials)", f, key)
			}
		}
	}
}

// guardScript is the ref check every publish workflow runs first.
func guardScript(t *testing.T, f string) string {
	t.Helper()
	j, ok := loadFile(t, f).Jobs["guard"]
	if !ok {
		t.Fatalf("%s: no guard job", f)
	}
	for _, s := range j.Steps {
		if strings.Contains(s.Run, "refs/heads/main") {
			return s.Run
		}
	}
	t.Fatalf("%s: guard job does not check refs/heads/main", f)
	return ""
}

func TestEveryJobIsBehindTheGuard(t *testing.T) {
	for _, f := range publishWorkflows {
		w := loadFile(t, f)
		guardScript(t, f)
		var reaches func(string, map[string]bool) bool
		reaches = func(name string, seen map[string]bool) bool {
			if seen[name] {
				return false
			}
			seen[name] = true
			for _, n := range needs(w.Jobs[name]) {
				if n == "guard" || reaches(n, seen) {
					return true
				}
			}
			return false
		}
		for name := range w.Jobs {
			if name != "guard" && !reaches(name, map[string]bool{}) {
				t.Errorf("%s: job %q does not (transitively) need the guard job", f, name)
			}
		}
	}
}

func TestGuardRefusesEverythingButMainAndReleaseTags(t *testing.T) {
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Skip("bash not available")
	}
	cases := map[string]bool{
		"refs/heads/main":             true,
		"refs/tags/v0.10.4":           true,
		"refs/tags/v1.0.0-rc1":        true,
		"refs/heads/feature":          false,
		"refs/heads/main-evil":        false,
		"refs/heads/release/v1.0.0":   false,
		"refs/tags/nightly":           false,
		"refs/pull/12/merge":          false,
		"refs/heads/x;touch /tmp/pwn": false,
		"":                            false,
	}
	for _, f := range publishWorkflows {
		script := guardScript(t, f)
		for ref, ok := range cases {
			cmd := exec.Command(bash, "-c", script)
			cmd.Env = []string{"REF=" + ref, "PATH=" + os.Getenv("PATH")}
			err := cmd.Run()
			if ok && err != nil {
				t.Errorf("%s: guard refused %q: %v", f, ref, err)
			}
			if !ok && err == nil {
				t.Errorf("%s: guard accepted %q", f, ref)
			}
		}
	}
}

func TestPrivilegedJobsAreGatedByAnEnvironmentAndGuardsComeFirst(t *testing.T) {
	want := map[string]string{"publish-operator.yml": "publish", "publish-runner.yml": "publish", "release-cli.yml": "release"}
	for _, f := range publishWorkflows {
		w := loadFile(t, f)
		for name, j := range w.Jobs {
			p := j.Permissions
			privileged := p["packages"] == "write" || p["id-token"] == "write" || p["contents"] == "write" || p["attestations"] == "write"
			switch {
			case privileged && j.Environment != want[f]:
				t.Errorf("%s: job %q holds a write or OIDC permission but environment = %q, want %q", f, name, j.Environment, want[f])
			case !privileged && j.Environment != "":
				t.Errorf("%s: job %q holds no write permission but waits on environment %q; reviewers should be asked once per privileged job", f, name, j.Environment)
			}
		}
	}
}

func TestConcurrencyQueuesAndNeverCancels(t *testing.T) {
	for _, f := range publishWorkflows {
		c := loadFile(t, f).Concurrency
		if c.Group == "" {
			t.Errorf("%s: no concurrency group", f)
		}
		if c.CancelInProgress {
			t.Errorf("%s: cancel-in-progress would stop a publish midway", f)
		}
	}
	for f, in := range map[string]string{"publish-operator.yml": "inputs.version", "publish-runner.yml": "inputs.version"} {
		if g := loadFile(t, f).Concurrency.Group; !strings.Contains(g, in) {
			t.Errorf("%s: concurrency group %q must include %s so one version publishes at a time", f, g, in)
		}
	}
}

func TestNoExpressionIsInterpolatedIntoAScript(t *testing.T) {
	for _, f := range publishWorkflows {
		for name, j := range loadFile(t, f).Jobs {
			for _, s := range j.Steps {
				if strings.Contains(s.Run, "${{") {
					t.Errorf("%s: job %q step %q interpolates an expression into run:; pass it through env: so it is data, not code", f, name, s.Name)
				}
			}
		}
	}
}

func TestPublishActionsArePinned(t *testing.T) {
	for _, f := range publishWorkflows {
		for name, j := range loadFile(t, f).Jobs {
			for _, s := range j.Steps {
				if s.Uses != "" && !pinned.MatchString(s.Uses) {
					t.Errorf("%s: job %q: %q is not pinned to a 40-character commit SHA", f, name, s.Uses)
				}
			}
		}
	}
}

func TestImagesAreSignedByDigestAndAttested(t *testing.T) {
	for f, signer := range map[string]string{"publish-operator.yml": "publish", "publish-runner.yml": "merge"} {
		w := loadFile(t, f)
		attested := false
		for name, j := range w.Jobs {
			for _, s := range j.Steps {
				for _, line := range strings.Split(s.Run, "\n") {
					if strings.Contains(line, "cosign sign") && !strings.Contains(line, "@") {
						t.Errorf("%s: job %q signs by tag, not digest: %q", f, name, strings.TrimSpace(line))
					}
				}
				if strings.HasPrefix(s.Uses, "actions/attest-build-provenance@") {
					if name != signer {
						t.Errorf("%s: provenance is attested from %q, want %q", f, name, signer)
					}
					attested = true
				}
				if strings.Contains(s.Run, "cosign sign") && name != signer {
					t.Errorf("%s: cosign sign runs in %q, want only %q", f, name, signer)
				}
			}
		}
		if !attested {
			t.Errorf("%s: no attest-build-provenance step", f)
		}
	}
}

func TestImmutabilityCheckFailsClosedAgainstTheRegistry(t *testing.T) {
	for _, f := range []string{"publish-operator.yml", "publish-runner.yml"} {
		found := false
		for _, j := range loadFile(t, f).Jobs {
			for _, s := range j.Steps {
				if strings.Contains(s.Run, "user/packages") {
					t.Errorf("%s: step %q queries the user-scoped packages API, which a repository token cannot read", f, s.Name)
				}
				if strings.Contains(s.Run, "imagetools inspect") && strings.Contains(s.Run, "already exists") ||
					strings.Contains(s.Run, "imagetools inspect") && strings.Contains(s.Run, "appeared while") {
					found = true
					if !strings.Contains(s.Run, "could not tell whether") {
						t.Errorf("%s: step %q treats an unreadable registry as free", f, s.Name)
					}
					if regexp.MustCompile(`::warning::.*[Pp]roceeding`).MatchString(s.Run) {
						t.Errorf("%s: step %q proceeds with a warning", f, s.Name)
					}
				}
			}
		}
		if !found {
			t.Errorf("%s: no registry manifest check for an existing tag", f)
		}
	}
}

func TestOperatorIsScannedBeforeAnythingIsPushed(t *testing.T) {
	w := loadFile(t, "publish-operator.yml")
	pub := w.Jobs["publish"]
	scan := false
	for _, n := range needs(pub) {
		if n == "scan" {
			scan = true
		}
	}
	if !scan {
		t.Error("publish does not need the scan job")
	}
	hasGovulncheck := false
	for _, s := range w.Jobs["scan"].Steps {
		if strings.Contains(s.Run, "govulncheck") {
			hasGovulncheck = true
		}
		if strings.HasPrefix(s.Uses, "docker/login-action@") {
			t.Error("scan job logs in to the registry; it must not hold registry credentials")
		}
	}
	if !hasGovulncheck {
		t.Error("scan job does not run govulncheck")
	}
}

// A runner tag must not exist until every pushed digest has been scanned: the
// build jobs push by digest only, scan needs build, and merge (the only job that
// creates the tag and signs) needs scan.
func TestRunnerIsScannedBeforeAnyTagIsCreated(t *testing.T) {
	w := loadFile(t, "publish-runner.yml")
	has := func(j job, n string) bool {
		for _, x := range needs(j) {
			if x == n {
				return true
			}
		}
		return false
	}
	if !has(w.Jobs["scan"], "build") {
		t.Error("scan does not need build")
	}
	if !has(w.Jobs["merge"], "scan") {
		t.Error("merge (which creates the tag) does not need scan")
	}
	govuln := false
	for _, s := range w.Jobs["scan"].Steps {
		if strings.Contains(s.Run, "govulncheck") {
			govuln = true
		}
	}
	if !govuln {
		t.Error("scan job does not run govulncheck")
	}
	for name, j := range w.Jobs {
		for _, s := range j.Steps {
			creates := strings.Contains(s.Run, "imagetools create")
			if creates && name != "merge" {
				t.Errorf("job %q creates a tag; only merge may, after scan", name)
			}
			if name == "build" && strings.Contains(s.Run, "-t ") && strings.Contains(s.Run, "imagetools") {
				t.Errorf("build job tags an image")
			}
		}
	}
	for _, s := range w.Jobs["merge"].Steps {
		if strings.Contains(s.Run, "govulncheck") {
			t.Error("merge still scans after creating the tag; the scan belongs before it")
		}
	}
}
