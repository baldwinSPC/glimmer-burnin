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
	If          string            `yaml:"if"`
	Uses        string            `yaml:"uses"`
	With        map[string]any    `yaml:"with"`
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

var publishWorkflows = []string{"publish-operator.yml", "publish-runner.yml", "publish-chart.yml", "release-cli.yml", "release.yml"}

// calledPermissions is what a job that calls a publish workflow must grant: the
// union of the scopes that workflow's own jobs hold, since a caller that grants
// less does not start and a caller that grants more hands a called job nothing
// extra but misstates what the stage can do.
var publishPerms = map[string]string{"contents": "read", "packages": "write", "id-token": "write", "attestations": "write"}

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
	"publish-chart.yml": {
		"guard":   {},
		"check":   {"contents": "read"},
		"publish": {"contents": "read", "packages": "write", "id-token": "write", "attestations": "write"},
	},
	"release-cli.yml": {
		"guard":   {},
		"test":    {"contents": "read"},
		"release": {"contents": "write", "id-token": "write", "attestations": "write"},
	},
	// release.yml's own jobs. The calling jobs hold what the called workflow's
	// jobs hold (TestReleaseCallersGrantExactlyWhatTheCalleesHold); the only
	// job that writes is pins-pr, and it runs no code from the tag.
	"release.yml": {
		"guard":        {},
		"plan":         {"contents": "read"},
		"notes":        {"contents": "read"},
		"operator":     publishPerms,
		"runners":      publishPerms,
		"chart":        publishPerms,
		"cli":          {"contents": "write", "id-token": "write", "attestations": "write"},
		"pins-prepare": {"contents": "read"},
		"pins-pr":      {"contents": "write", "pull-requests": "write"},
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
			case "workflow_call":
			case "push":
				// Only a tag filter, and only for release tags: no branches.
				var push struct {
					Tags     []string `yaml:"tags"`
					Branches []string `yaml:"branches"`
				}
				if err := val.Decode(&push); err != nil {
					t.Fatal(err)
				}
				if f != "release.yml" {
					t.Errorf("%s: only release.yml may trigger on a tag push; the others are called by it or dispatched", f)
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
		if strings.Contains(s.Run, "refs/tags/v[0-9]") {
			return s.Run
		}
	}
	t.Fatalf("%s: guard job does not check the release-tag ref", f)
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
		if f == "release.yml" {
			cases["refs/tags/v1"] = false // a tag, but not a version
			cases["refs/tags/v1.2.3-rc.1"] = true
		}
		for ref, ok := range cases {
			if f == "release.yml" {
				// The tag-driven release runs on a SemVer tag and nothing else:
				// not main, and not a tag that is not a version.
				ok = ok && strings.HasPrefix(ref, "refs/tags/v")
			}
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
	want := map[string]string{"publish-operator.yml": "publish", "publish-runner.yml": "publish", "publish-chart.yml": "publish", "release-cli.yml": "release", "release.yml": "release"}
	for _, f := range publishWorkflows {
		w := loadFile(t, f)
		for name, j := range w.Jobs {
			if j.Uses != "" {
				// A job that calls a workflow cannot name an environment; the
				// called workflow's own jobs do, and this test covers them.
				if j.Environment != "" {
					t.Errorf("%s: calling job %q names an environment, which a workflow call does not allow", f, name)
				}
				continue
			}
			p := j.Permissions
			privileged := p["packages"] == "write" || p["id-token"] == "write" || p["contents"] == "write" || p["attestations"] == "write" || p["pull-requests"] == "write"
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
	for f, in := range map[string]string{"publish-operator.yml": "inputs.version", "publish-runner.yml": "inputs.version", "publish-chart.yml": "inputs.version"} {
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
	for f, signer := range map[string]string{"publish-operator.yml": "publish", "publish-runner.yml": "merge", "publish-chart.yml": "publish"} {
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
	for _, f := range []string{"publish-operator.yml", "publish-runner.yml", "publish-chart.yml"} {
		found := false
		for _, j := range loadFile(t, f).Jobs {
			for _, s := range j.Steps {
				if strings.Contains(s.Run, "user/packages") {
					t.Errorf("%s: step %q queries the user-scoped packages API, which a repository token cannot read", f, s.Name)
				}
				if strings.Contains(s.Run, "crane@") && strings.Contains(s.Run, "already exists") ||
					strings.Contains(s.Run, "imagetools inspect") && strings.Contains(s.Run, "already exists") ||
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

// ---- The chart workflow -----------------------------------------------------

func chartStepRun(t *testing.T, jobName, nameContains string) string {
	t.Helper()
	for _, s := range loadFile(t, "publish-chart.yml").Jobs[jobName].Steps {
		if strings.Contains(s.Name, nameContains) {
			return s.Run
		}
	}
	t.Fatalf("publish-chart.yml: no step containing %q in job %q", nameContains, jobName)
	return ""
}

// The chart version must equal the tag. The guard refuses anything that is not
// a release tag, and a tag dispatch whose ref differs from the requested version.
func TestChartVersionMustBeTheTag(t *testing.T) {
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Skip("bash not available")
	}
	script := chartStepRun(t, "guard", "The version is a release tag")
	cases := []struct {
		ref, version string
		ok           bool
	}{
		{"refs/heads/main", "v0.10.5", true},
		{"refs/tags/v0.10.5", "v0.10.5", true},
		{"refs/tags/v1.0.0-rc.1", "v1.0.0-rc.1", true},
		{"refs/tags/v0.10.4", "v0.10.5", false},
		{"refs/heads/main", "0.10.5", false},
		{"refs/heads/main", "v0.10", false},
		{"refs/heads/main", "latest", false},
		{"refs/heads/main", "v0.10.5;touch /tmp/pwn", false},
		{"refs/heads/main", "", false},
	}
	for _, c := range cases {
		cmd := exec.Command(bash, "-c", script)
		cmd.Env = []string{"REF=" + c.ref, "VERSION=" + c.version, "PATH=" + os.Getenv("PATH")}
		err := cmd.Run()
		if c.ok && err != nil {
			t.Errorf("ref %q version %q refused: %v", c.ref, c.version, err)
		}
		if !c.ok && err == nil {
			t.Errorf("ref %q version %q accepted", c.ref, c.version)
		}
	}
}

// The check job fails when Chart.yaml's version or appVersion, or the operator
// image the manifest pins, differs from the tag.
func TestChartCheckFailsWhenTheTreeDisagreesWithTheTag(t *testing.T) {
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Skip("bash not available")
	}
	script := chartStepRun(t, "check", "equal the tag")
	root := filepath.Join("..", "..")
	chart, err := os.ReadFile(filepath.Join(root, "deploy/charts/glimmer-burnin/Chart.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	ver := regexp.MustCompile(`(?m)^version:\s*(\S+)`).FindSubmatch(chart)
	if ver == nil {
		t.Fatal("Chart.yaml has no version")
	}
	tag := "v" + string(ver[1])

	run := func(dir, version string) error {
		cmd := exec.Command(bash, "-c", script)
		cmd.Dir = dir
		cmd.Env = []string{"VERSION=" + version, "PATH=" + os.Getenv("PATH")}
		return cmd.Run()
	}
	// Work in a scratch copy so a mismatch can be built without touching the tree.
	dir := t.TempDir()
	for _, f := range []string{"deploy/charts/glimmer-burnin/Chart.yaml", "config/manager/manager.yaml"} {
		b, err := os.ReadFile(filepath.Join(root, f))
		if err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Dir(filepath.Join(dir, f)), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, f), b, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := run(dir, tag); err != nil {
		t.Errorf("tree at its own tag %s was refused: %v", tag, err)
	}
	if err := run(dir, "v99.0.0"); err == nil {
		t.Error("a tag the chart and manifest do not carry was accepted")
	}
}

// The chart is only published once its pieces are all gated: helm is
// checksum-verified, the operator image it pulls must exist, and the registry
// is only written by the one privileged job.
func TestChartPublishIsVerifiedAndConfined(t *testing.T) {
	w := loadFile(t, "publish-chart.yml")
	helmChecked := 0
	for name, j := range w.Jobs {
		for _, s := range j.Steps {
			if strings.Contains(s.Run, "get.helm.sh") {
				helmChecked++
				if !strings.Contains(s.Run, "sha256sum -c") {
					t.Errorf("job %q downloads helm without a sha256 check", name)
				}
			}
			if strings.Contains(s.Run, "helm push") && name != "publish" {
				t.Errorf("job %q pushes the chart; only publish may", name)
			}
			if strings.HasPrefix(s.Uses, "docker/login-action@") && name != "publish" {
				t.Errorf("job %q logs in to the registry; only publish may", name)
			}
		}
	}
	if helmChecked == 0 {
		t.Error("no step installs helm")
	}
	if !strings.Contains(chartStepRun(t, "publish", "operator image this chart pulls exists"), "could not confirm") {
		t.Error("publish does not fail closed when the operator image cannot be confirmed")
	}
	needsCheck := false
	for _, n := range needs(w.Jobs["publish"]) {
		if n == "check" {
			needsCheck = true
		}
	}
	if !needsCheck {
		t.Error("publish does not need check")
	}
	if !strings.Contains(chartStepRun(t, "publish", "Sign the chart"), `cosign sign --yes "${CHART}@${DIGEST}"`) {
		t.Error("the chart is not signed by digest")
	}
}

// ---- The tag-driven release -------------------------------------------------

type callInput struct {
	Required bool `yaml:"required"`
	Type     string
	Default  any `yaml:"default"`
}

// triggers returns a workflow's on: block as trigger name -> node.
func triggers(t *testing.T, f string) map[string]*yaml.Node {
	t.Helper()
	w := loadFile(t, f)
	if w.On.Kind != yaml.MappingNode {
		t.Fatalf("%s: on: is not a mapping", f)
	}
	out := map[string]*yaml.Node{}
	for i := 0; i < len(w.On.Content); i += 2 {
		out[w.On.Content[i].Value] = w.On.Content[i+1]
	}
	return out
}

// calledInputs is the inputs a workflow accepts when called.
func calledInputs(t *testing.T, f string) map[string]callInput {
	t.Helper()
	n, ok := triggers(t, f)["workflow_call"]
	if !ok {
		t.Fatalf("%s: no workflow_call trigger, so release.yml cannot call it", f)
	}
	var v struct {
		Inputs map[string]callInput `yaml:"inputs"`
	}
	if err := n.Decode(&v); err != nil {
		t.Fatal(err)
	}
	return v.Inputs
}

func calledFile(j job) string { return strings.TrimPrefix(j.Uses, "./.github/workflows/") }

// Every stage is a call to the existing publish workflow in this repository at
// the tag's own commit (a local path, never another repository or a moving
// ref), and each of those workflows can still be dispatched by hand.
func TestReleaseCallsTheExistingPublishWorkflowsAndTheyStayDispatchable(t *testing.T) {
	w := loadFile(t, "release.yml")
	want := map[string]string{
		"operator": "publish-operator.yml",
		"runners":  "publish-runner.yml",
		"chart":    "publish-chart.yml",
		"cli":      "release-cli.yml",
	}
	for name, file := range want {
		j, ok := w.Jobs[name]
		if !ok {
			t.Errorf("release.yml has no %q job", name)
			continue
		}
		if j.Uses != "./.github/workflows/"+file {
			t.Errorf("release.yml job %q uses %q, want the local ./.github/workflows/%s", name, j.Uses, file)
		}
		if _, ok := triggers(t, file)["workflow_dispatch"]; !ok {
			t.Errorf("%s lost its workflow_dispatch trigger; manual publishing must keep working", file)
		}
		if _, ok := triggers(t, file)["push"]; ok {
			t.Errorf("%s still triggers on push, so a tag would run it twice: once directly and once through release.yml", file)
		}
	}
	for name, j := range w.Jobs {
		if j.Uses != "" && !strings.HasPrefix(j.Uses, "./.github/workflows/") {
			t.Errorf("release.yml job %q calls %q; only this repository's workflows at this commit may be called", name, j.Uses)
		}
	}
}

// What release.yml passes is exactly what the callee accepts: no unknown input,
// and every required one present.
func TestReleasePassesExactlyTheInputsTheCalleesAccept(t *testing.T) {
	for name, j := range loadFile(t, "release.yml").Jobs {
		if j.Uses == "" {
			continue
		}
		in := calledInputs(t, calledFile(j))
		for k := range j.With {
			if _, ok := in[k]; !ok {
				t.Errorf("release.yml job %q passes %q, which %s does not accept", name, k, calledFile(j))
			}
		}
		for k, v := range in {
			if _, ok := j.With[k]; v.Required && !ok {
				t.Errorf("release.yml job %q does not pass required input %q of %s", name, k, calledFile(j))
			}
		}
	}
}

// A calling job's permissions are exactly the union of the scopes the called
// workflow's jobs hold.
func TestReleaseCallersGrantExactlyWhatTheCalleesHold(t *testing.T) {
	rank := map[string]int{"read": 1, "write": 2}
	for name, j := range loadFile(t, "release.yml").Jobs {
		if j.Uses == "" {
			continue
		}
		union := map[string]string{}
		for _, cj := range loadFile(t, calledFile(j)).Jobs {
			for k, v := range cj.Permissions {
				if rank[v] > rank[union[k]] {
					union[k] = v
				}
			}
		}
		if !reflect.DeepEqual(j.Permissions, union) {
			t.Errorf("release.yml job %q grants %v, but the jobs of %s hold %v", name, j.Permissions, calledFile(j), union)
		}
	}
}

func TestReleaseRunsTheStagesInOrder(t *testing.T) {
	w := loadFile(t, "release.yml")
	edges := map[string][]string{
		"plan":         {"guard"},
		"notes":        {"guard"},
		"operator":     {"plan", "notes"},
		"runners":      {"operator", "plan"},
		"chart":        {"operator", "runners"},
		"cli":          {"chart", "notes"},
		"pins-prepare": {"runners", "cli"},
		"pins-pr":      {"pins-prepare"},
	}
	for name, deps := range edges {
		got := map[string]bool{}
		for _, n := range needs(w.Jobs[name]) {
			got[n] = true
		}
		for _, d := range deps {
			if !got[d] {
				t.Errorf("release.yml job %q does not need %q", name, d)
			}
		}
	}
	// Nothing is published before the changelog section and the plan exist.
	for _, n := range []string{"notes", "plan"} {
		found := false
		for _, d := range needs(w.Jobs["operator"]) {
			found = found || d == n
		}
		if !found {
			t.Errorf("operator can start before %q has succeeded", n)
		}
	}
}

// The chart stage runs after a skipped runner stage (nothing changed), and only
// then or after a successful one. A failed or cancelled runner stage must stop it.
func TestChartRunsAfterRunnersOnlyWhenTheyDidNotFail(t *testing.T) {
	c := loadFile(t, "release.yml").Jobs["chart"].If
	for _, frag := range []string{"!cancelled()", "needs.operator.result == 'success'", "needs.runners.result == 'success'", "needs.runners.result == 'skipped'"} {
		if !strings.Contains(c, frag) {
			t.Errorf("chart condition %q is missing %q", c, frag)
		}
	}
	if strings.Contains(c, "always()") || strings.Contains(c, "failure()") {
		t.Errorf("chart condition %q would run after a failure", c)
	}
}

// Only the runners the plan found changed are published, one call each.
func TestOnlyChangedRunnersArePublished(t *testing.T) {
	w := loadFile(t, "release.yml")
	r := w.Jobs["runners"]
	if !strings.Contains(r.If, "needs.plan.outputs.has_runners == 'true'") {
		t.Errorf("runners condition %q does not depend on the plan", r.If)
	}
	if got := r.With["runner"]; got != "${{ matrix.runner }}" {
		t.Errorf("runners passes runner = %v, want the matrix value", got)
	}
	found := false
	for _, s := range w.Jobs["plan"].Steps {
		if strings.Contains(s.Run, "go run ./hack/checkpins -list") {
			found = true
			if !strings.Contains(s.Run, "set -euo pipefail") {
				t.Error("the plan step does not fail on a checkpins error, so an unreadable pin would read as no change")
			}
		}
	}
	if !found {
		t.Error("the plan job does not ask hack/checkpins which runners changed")
	}
}

// The stale-pin affirmation is derived from the plan, never a literal true.
func TestStalePinsAreAcknowledgedOnlyForRunnersThePlanRepublishes(t *testing.T) {
	got := loadFile(t, "release.yml").Jobs["operator"].With["acknowledge_stale_pins"]
	if got != "${{ needs.plan.outputs.has_runners == 'true' }}" {
		t.Errorf("acknowledge_stale_pins = %v; it must be true only when the plan republishes runners", got)
	}
}

// The notes come from CHANGELOG.md, in a job that holds no write token, and
// reach the release as an artifact.
func TestReleaseNotesComeFromTheChangelogBeforeAnythingIsPublished(t *testing.T) {
	w := loadFile(t, "release.yml")
	n := w.Jobs["notes"]
	if len(n.Permissions) != 1 || n.Permissions["contents"] != "read" {
		t.Errorf("notes permissions = %v, want only contents: read", n.Permissions)
	}
	ran, uploaded := false, false
	for _, s := range n.Steps {
		ran = ran || strings.Contains(s.Run, "go run ./hack/releasenotes")
		uploaded = uploaded || strings.HasPrefix(s.Uses, "actions/upload-artifact@")
	}
	if !ran || !uploaded {
		t.Errorf("notes job: releasenotes run = %v, artifact uploaded = %v", ran, uploaded)
	}
	if got := w.Jobs["cli"].With["release_notes_artifact"]; got != "release-notes" {
		t.Errorf("cli release_notes_artifact = %v, want release-notes", got)
	}
}

// release.yml never pushes to main. Its one write is a new branch from a job
// that executes nothing out of the tagged commit.
func TestReleaseNeverPushesToMainAndTheWritingJobRunsNoRepoCode(t *testing.T) {
	w := loadFile(t, "release.yml")
	for name, j := range w.Jobs {
		for _, s := range j.Steps {
			for _, line := range strings.Split(s.Run, "\n") {
				l := strings.TrimSpace(line)
				if strings.Contains(l, "git push") {
					if name != "pins-pr" || !strings.Contains(l, `"HEAD:refs/heads/${branch}"`) {
						t.Errorf("job %q: %q is not the one allowed push (a new branch, spelled out)", name, l)
					}
					if strings.Contains(l, "--force") || strings.Contains(l, " -f ") || strings.Contains(l, "main") {
						t.Errorf("job %q: %q forces or names main", name, l)
					}
				}
				if strings.Contains(l, "gh pr merge") || strings.Contains(l, "--auto") {
					t.Errorf("job %q merges a pull request: %q", name, l)
				}
			}
		}
	}
	for name, j := range w.Jobs {
		if j.Permissions["contents"] != "write" || j.Uses != "" {
			continue
		}
		if name != "pins-pr" {
			t.Errorf("job %q holds contents: write; only pins-pr may", name)
		}
		for _, s := range j.Steps {
			if strings.HasPrefix(s.Uses, "actions/setup-go@") || regexp.MustCompile(`(?m)^\s*(go (run|test|build)|make)\b`).MatchString(s.Run) {
				t.Errorf("job %q holds a write token and runs code from the tagged commit: %q", name, s.Run+s.Uses)
			}
		}
	}
	// The pin pull request is the bump of pkg/runnerimages and nothing else, and
	// it is verified before anything is proposed.
	prep := ""
	for _, s := range w.Jobs["pins-prepare"].Steps {
		prep += s.Run
	}
	for _, frag := range []string{"./hack/bumppins", "./hack/checkpins", "pkg/runnerimages/images.go"} {
		if !strings.Contains(prep, frag) {
			t.Errorf("pins-prepare does not run %q", frag)
		}
	}
	if strings.Index(prep, "./hack/checkpins") < strings.Index(prep, "./hack/bumppins") {
		t.Error("pins are verified before they are bumped")
	}
}
