package releaseworkflow

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// The tag-driven release fails closed on every artifact it is meant to produce.
// These tests run the real steps of release.yml, release-cli.yml and
// publish-operator.yml under bash, with fake git, go (crane) and gh on PATH, so
// what is checked is the script that ships, not a description of it.

const (
	tagCommit   = "1111111111111111111111111111111111111111"
	otherCommit = "2222222222222222222222222222222222222222"
	tagObject   = "3333333333333333333333333333333333333333"
	imgDigest   = "sha256:aaaa"
	chartDigest = "sha256:cccc"
	testTag     = "v1.2.3"
)

func stepRun(t *testing.T, file, jobName, nameContains string) string {
	t.Helper()
	for _, s := range loadFile(t, file).Jobs[jobName].Steps {
		if strings.Contains(s.Name, nameContains) {
			return s.Run
		}
	}
	t.Fatalf("%s: no step containing %q in job %q", file, nameContains, jobName)
	return ""
}

func needBash(t *testing.T) string {
	t.Helper()
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Skip("bash not available")
	}
	if _, err := exec.LookPath("jq"); err != nil {
		t.Skip("jq not available")
	}
	return bash
}

// fakeBin writes executables named by the map into a fresh directory.
func fakeBin(t *testing.T, tools map[string]string) string {
	t.Helper()
	bin := t.TempDir()
	for name, body := range tools {
		if err := os.WriteFile(filepath.Join(bin, name), []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	return bin
}

// runStep runs a workflow step's script with bin first on PATH and env added,
// under `bash -e`, which is how GitHub runs a step that names no shell:. Without
// -e here a step that captured a failing command's status on the next line
// passed this suite and exited at that command on a runner.
func runStep(t *testing.T, bash, script, bin string, env ...string) (string, error) {
	t.Helper()
	cmd := exec.Command(bash, "-e", "-c", script)
	cmd.Dir = t.TempDir()
	out := filepath.Join(t.TempDir(), "out")
	summary := filepath.Join(t.TempDir(), "summary")
	cmd.Env = append([]string{
		"PATH=" + bin + string(os.PathListSeparator) + os.Getenv("PATH"),
		"GITHUB_OUTPUT=" + out,
		"GITHUB_STEP_SUMMARY=" + summary,
		"RUNNER_TEMP=" + t.TempDir(),
		"HOME=" + t.TempDir(),
	}, env...)
	b, err := cmd.CombinedOutput()
	o, _ := os.ReadFile(out)
	return string(b) + "\n--- GITHUB_OUTPUT\n" + string(o), err
}

// ---- the tag names the commit being built ---------------------------------

// fakeGit answers `git ls-remote` from $FAKE/ls-remote, or fails like an
// unreachable remote when $FAKE/ls-remote is absent.
const fakeGit = `#!/usr/bin/env bash
[ "$1" = ls-remote ] || { echo "fake git: unexpected $*" >&2; exit 2; }
[ -f "$FAKE/ls-remote" ] || { echo "fatal: unable to access remote" >&2; exit 128; }
cat "$FAKE/ls-remote"
`

func TestTheTagCheckIsTheSameBeforeAndAfter(t *testing.T) {
	before := stepRun(t, "release.yml", "tag", "names the commit")
	after := stepRun(t, "release.yml", "verify", "still names the commit")
	if before != after {
		t.Error("the tag check in the tag job and the verify job differ; they must ask the same question")
	}
}

func TestTheTagMustStillNameTheCommitBeingBuilt(t *testing.T) {
	bash := needBash(t)
	script := stepRun(t, "release.yml", "tag", "names the commit")
	bin := fakeBin(t, map[string]string{"git": fakeGit})
	cases := []struct {
		name, lsRemote string // "" means the remote cannot be read
		ok             bool
	}{
		{"lightweight tag on the commit", tagCommit + "\trefs/tags/" + testTag + "\n", true},
		{"annotated tag peeling to the commit",
			tagObject + "\trefs/tags/" + testTag + "\n" + tagCommit + "\trefs/tags/" + testTag + "^{}\n", true},
		{"tag moved", otherCommit + "\trefs/tags/" + testTag + "\n", false},
		{"annotated tag peeling elsewhere",
			tagObject + "\trefs/tags/" + testTag + "\n" + otherCommit + "\trefs/tags/" + testTag + "^{}\n", false},
		{"annotated tag object equal to the sha does not count without its peel",
			tagCommit + "\trefs/tags/" + testTag + "\n" + otherCommit + "\trefs/tags/" + testTag + "^{}\n", false},
		{"tag deleted", "\n", false},
		{"remote unreadable", "", false},
		{"only a different tag", tagCommit + "\trefs/tags/v9.9.9\n", false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			fake := t.TempDir()
			if c.lsRemote != "" {
				if err := os.WriteFile(filepath.Join(fake, "ls-remote"), []byte(c.lsRemote), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			out, err := runStep(t, bash, script, bin, "FAKE="+fake, "TAG="+testTag, "SHA="+tagCommit)
			if c.ok && err != nil {
				t.Errorf("refused: %v\n%s", err, out)
			}
			if !c.ok && err == nil {
				t.Errorf("accepted\n%s", out)
			}
			if c.ok && !strings.Contains(out, "commit="+tagCommit) {
				t.Errorf("no commit output\n%s", out)
			}
		})
	}
}

// ---- every artifact exists, is signed and names the tag's commit -----------

// fakeGo stands in for `go run …crane@… <cmd>`: digests come from
// $FAKE/digest/<ref with / : @ as _>, configs from $FAKE/config/<same>; an
// absent file is the registry's "manifest unknown". Each real `go run` first
// prints module downloads on stderr, which the fake imitates so a step that
// mixes stderr into a digest is caught.
const fakeCraneGo = `#!/usr/bin/env bash
[ "$1" = run ] || { echo "fake go: unexpected $*" >&2; exit 2; }
case "$2" in *crane@*) ;; *) echo "fake go: unexpected go run $2" >&2; exit 2 ;; esac
shift 2
echo "go: downloading github.com/google/go-containerregistry v0.21.9" >&2
key() { printf '%s' "$1" | tr '/:@' '___'; }
case "$1" in
  auth)
    cat >/dev/null
    [ -e "$FAKE/login_fails" ] && { echo "denied" >&2; exit 1; }
    exit 0 ;;
  digest|config)
    f="$FAKE/$1/$(key "$2")"
    [ -f "$f" ] || { echo "MANIFEST_UNKNOWN: manifest unknown" >&2; exit 1; }
    cat "$f" ;;
  *) echo "fake go: unexpected crane $1" >&2; exit 2 ;;
esac
`

type registryState struct {
	image, imageSig, chart, chartSig bool
	revision                         string // "" means no label
	loginFails                       bool
}

func (r registryState) write(t *testing.T, owner string) string {
	t.Helper()
	fake := t.TempDir()
	put := func(kind, ref, body string) {
		dir := filepath.Join(fake, kind)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		k := strings.NewReplacer("/", "_", ":", "_", "@", "_").Replace(ref)
		if err := os.WriteFile(filepath.Join(dir, k), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	image := "ghcr.io/" + owner + "/glimmer-burnin"
	chart := "ghcr.io/" + owner + "/charts/glimmer-burnin"
	if r.image {
		put("digest", image+":"+testTag, imgDigest)
		labels := "{}"
		if r.revision != "" {
			labels = fmt.Sprintf(`{"org.opencontainers.image.revision":%q}`, r.revision)
		}
		put("config", image+"@"+imgDigest, `{"config":{"Labels":`+labels+`}}`)
	}
	if r.imageSig {
		put("digest", image+":sha256-aaaa.sig", "sha256:5151")
	}
	if r.chart {
		put("digest", chart+":"+strings.TrimPrefix(testTag, "v"), chartDigest)
	}
	if r.chartSig {
		put("digest", chart+":sha256-cccc.sig", "sha256:5252")
	}
	if r.loginFails {
		put("", "login_fails", "")
	}
	return fake
}

func TestTheOperatorImageAndChartMustExistBeSignedAndNameTheTagsCommit(t *testing.T) {
	bash := needBash(t)
	script := stepRun(t, "release.yml", "verify", "operator image and chart")
	bin := fakeBin(t, map[string]string{"go": fakeCraneGo})
	whole := registryState{image: true, imageSig: true, chart: true, chartSig: true, revision: tagCommit}
	cases := []struct {
		name  string
		state func(registryState) registryState
		ok    bool
	}{
		{"whole release", func(r registryState) registryState { return r }, true},
		{"no operator image", func(r registryState) registryState { r.image = false; return r }, false},
		{"operator built from another commit", func(r registryState) registryState { r.revision = otherCommit; return r }, false},
		{"operator records no commit", func(r registryState) registryState { r.revision = ""; return r }, false},
		{"operator unsigned", func(r registryState) registryState { r.imageSig = false; return r }, false},
		{"no chart", func(r registryState) registryState { r.chart = false; return r }, false},
		{"chart unsigned", func(r registryState) registryState { r.chartSig = false; return r }, false},
		{"registry login refused", func(r registryState) registryState { r.loginFails = true; return r }, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			// The owner arrives mixed-case and must be lowercased for the registry.
			fake := c.state(whole).write(t, "someowner")
			out, err := runStep(t, bash, script, bin,
				"FAKE="+fake, "OWNER=SomeOwner", "ACTOR=a", "TOKEN=t", "TAG="+testTag, "SHA="+tagCommit)
			if c.ok && err != nil {
				t.Errorf("refused: %v\n%s", err, out)
			}
			if !c.ok && err == nil {
				t.Errorf("accepted\n%s", out)
			}
		})
	}
}

// fakeGh answers `gh release view` from $FAKE/release.json, or fails with
// $FAKE/gh_err (default "release not found").
const fakeGh = `#!/usr/bin/env bash
[ "$1 $2" = "release view" ] || { echo "fake gh: unexpected $*" >&2; exit 2; }
if [ -f "$FAKE/release.json" ]; then cat "$FAKE/release.json"; exit 0; fi
if [ -f "$FAKE/gh_err" ]; then cat "$FAKE/gh_err" >&2; else echo "release not found" >&2; fi
exit 1
`

func cliAssets(version string) []string {
	names := []string{"checksums.txt", "checksums.txt.sig", "checksums.txt.pem"}
	for _, os := range []string{"linux", "darwin"} {
		for _, arch := range []string{"amd64", "arm64"} {
			a := fmt.Sprintf("burnin_%s_%s_%s.tar.gz", version, os, arch)
			names = append(names, a, a+".sig", a+".pem", a+".spdx.sbom.json")
		}
	}
	return names
}

func releaseJSON(draft bool, names []string) string {
	var assets []string
	for _, n := range names {
		assets = append(assets, fmt.Sprintf(`{"name":%q}`, n))
	}
	return fmt.Sprintf(`{"isDraft":%v,"assets":[%s]}`, draft, strings.Join(assets, ","))
}

func TestTheCLIReleaseMustBePublishedWithEveryAsset(t *testing.T) {
	bash := needBash(t)
	script := stepRun(t, "release.yml", "verify", "CLI release")
	bin := fakeBin(t, map[string]string{"gh": fakeGh})
	all := cliAssets(strings.TrimPrefix(testTag, "v"))
	type tc struct {
		name, release string // "" means gh fails
		ok            bool
	}
	cases := []tc{
		{"complete", releaseJSON(false, all), true},
		{"draft", releaseJSON(true, all), false},
		{"no release", "", false},
		{"unreadable answer", "not json", false},
		{"no assets", releaseJSON(false, nil), false},
		{"assets of another version", releaseJSON(false, cliAssets("9.9.9")), false},
	}
	// Every single asset is load-bearing.
	for i, n := range all {
		rest := append(append([]string{}, all[:i]...), all[i+1:]...)
		cases = append(cases, tc{"missing " + n, releaseJSON(false, rest), false})
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			fake := t.TempDir()
			if c.release != "" {
				if err := os.WriteFile(filepath.Join(fake, "release.json"), []byte(c.release), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			out, err := runStep(t, bash, script, bin, "FAKE="+fake, "TAG="+testTag)
			if c.ok && err != nil {
				t.Errorf("refused: %v\n%s", err, out)
			}
			if !c.ok && err == nil {
				t.Errorf("accepted\n%s", out)
			}
		})
	}
}

// The checks surround the publishing stages: the tag is read before the
// operator stage may start, and verify waits for every stage.
func TestReleaseChecksTheTagFirstAndEveryArtifactLast(t *testing.T) {
	w := loadFile(t, "release.yml")
	for name, deps := range map[string][]string{
		"tag":      {"guard"},
		"operator": {"tag"},
		"verify":   {"tag", "operator", "chart", "cli"},
	} {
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
	if w.Jobs["verify"].If != "" {
		t.Errorf("verify has condition %q; it must run exactly when every stage succeeded", w.Jobs["verify"].If)
	}
}

// ---- a release that already exists is never added to ----------------------

func TestTheCLIRefusesToPublishOverAnExistingRelease(t *testing.T) {
	bash := needBash(t)
	script := stepRun(t, "release-cli.yml", "release", "Refuse to publish over an existing release")
	bin := fakeBin(t, map[string]string{"gh": fakeGh})
	cases := []struct {
		name, release, ghErr string
		ok                   bool
	}{
		{"no release yet", "", "release not found", true},
		{"release exists", releaseJSON(false, nil), "", false},
		{"draft release exists", releaseJSON(true, nil), "", false},
		{"permission denied", "", "HTTP 403: Resource not accessible by integration", false},
		{"network error", "", "error connecting to api.github.com", false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			fake := t.TempDir()
			if c.release != "" {
				if err := os.WriteFile(filepath.Join(fake, "release.json"), []byte(c.release), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			if c.ghErr != "" {
				if err := os.WriteFile(filepath.Join(fake, "gh_err"), []byte(c.ghErr), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			out, err := runStep(t, bash, script, bin, "FAKE="+fake, "TAG="+testTag)
			if c.ok && err != nil {
				t.Errorf("refused: %v\n%s", err, out)
			}
			if !c.ok && err == nil {
				t.Errorf("accepted\n%s", out)
			}
		})
	}
	// And it runs before goreleaser, which is what it protects.
	steps := loadFile(t, "release-cli.yml").Jobs["release"].Steps
	guard, gorel := -1, -1
	for i, s := range steps {
		if strings.Contains(s.Name, "Refuse to publish over an existing release") {
			guard = i
		}
		if strings.HasPrefix(s.Uses, "goreleaser/goreleaser-action@") {
			gorel = i
		}
	}
	if guard < 0 || gorel < 0 || guard > gorel {
		t.Errorf("existing-release check at step %d, goreleaser at step %d; the check must come first", guard, gorel)
	}
}

// ---- a tag acknowledges stale pins only by naming them in its notes ---------

// fakeNotesGo stands in for `go run ./hack/releasenotes ... -acknowledged-stale-pins`,
// printing $FAKE_ACKED, and for `go build -o OUT ./hack/checkpins`, whose OUT
// prints $FAKE_STALE as checkpins' stale lines and exits $FAKE_RC.
const fakeNotesGo = `#!/usr/bin/env bash
case "$1" in
run)
  [ "$2" = ./hack/releasenotes ] || { echo "fake go: unexpected $*" >&2; exit 2; }
  [ -n "${FAKE_NOTES_FAIL:-}" ] && { echo "releasenotes: bad acknowledgement" >&2; exit 1; }
  [ -n "${FAKE_ACKED:-}" ] && printf '%s\n' ${FAKE_ACKED}
  exit 0 ;;
build)
  [ "$2" = -o ] && [ "$4" = ./hack/checkpins ] || { echo "fake go: unexpected $*" >&2; exit 2; }
  {
    echo '#!/usr/bin/env bash'
    echo 'echo "The following pinned images were built from a commit older than their runner'"'"'s current source:"'
    for n in ${FAKE_STALE:-}; do
      echo "echo '  - ${n}: pinned ghcr.io/x/${n}:v0@sha256:00 was built from abc, but runners/${n} has changed since'"
    done
    echo "exit ${FAKE_RC}"
  } > "$3"
  chmod +x "$3" ;;
*) echo "fake go: unexpected $*" >&2; exit 2 ;;
esac
`

func TestTheReleaseNotesAcknowledgeStalePinsByName(t *testing.T) {
	bash := needBash(t)
	script := stepRun(t, "release.yml", "notes", "acknowledged only by name")
	bin := fakeBin(t, map[string]string{"go": fakeNotesGo})
	cases := []struct {
		name, acked, stale string
		rc                 int
		notesFail          bool
		ok                 bool
		ack                string
	}{
		{"no acknowledgement leaves the gate strict", "", "nccl", 1, false, true, "false"},
		{"exactly the stale runners", "gpu-burn nccl", "nccl gpu-burn", 1, false, true, "true"},
		{"a stale runner the notes do not name", "nccl", "nccl gpu-burn", 1, false, false, ""},
		{"a named runner that is not stale", "gpu-burn nccl", "nccl", 1, false, false, ""},
		{"nothing is stale", "nccl", "", 0, false, false, ""},
		{"a pin could not be checked", "nccl", "nccl", 2, false, false, ""},
		{"an unreadable acknowledgement", "", "", 1, true, false, ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			env := []string{"VERSION=v9.9.9", "FAKE_ACKED=" + c.acked, "FAKE_STALE=" + c.stale, fmt.Sprintf("FAKE_RC=%d", c.rc)}
			if c.notesFail {
				env = append(env, "FAKE_NOTES_FAIL=1")
			}
			out, err := runStep(t, bash, script, bin, env...)
			if c.ok != (err == nil) {
				t.Fatalf("ok = %v, want %v\n%s", err == nil, c.ok, out)
			}
			if c.ok && !strings.Contains(out, "acknowledge_stale_pins="+c.ack+"\n") {
				t.Errorf("want acknowledge_stale_pins=%s in the step output\n%s", c.ack, out)
			}
			if !c.ok && strings.Contains(out, "acknowledge_stale_pins=true") {
				t.Errorf("refused, but still wrote acknowledge_stale_pins=true\n%s", out)
			}
		})
	}
}

// ---- the stale-pin acknowledgement covers stale pins and nothing else -------

// fakeBuildGo stands in for `go build -o OUT ./hack/checkpins`: OUT becomes a
// program that exits $FAKE_RC, the status checkpins would have returned.
const fakeBuildGo = `#!/usr/bin/env bash
[ "$1" = build ] && [ "$2" = -o ] && [ "$4" = ./hack/checkpins ] || { echo "fake go: unexpected $*" >&2; exit 2; }
[ -n "${FAKE_BUILD_FAILS:-}" ] && { echo "build failed" >&2; exit 1; }
printf '#!/usr/bin/env bash\nexit %s\n' "$FAKE_RC" > "$3"
chmod +x "$3"
`

func TestThePinsGateAcknowledgesStalePinsOnly(t *testing.T) {
	bash := needBash(t)
	script := stepRun(t, "publish-operator.yml", "pins", "matches its source")
	bin := fakeBin(t, map[string]string{"go": fakeBuildGo})
	cases := []struct {
		rc         int
		ack        string
		buildFails bool
		ok         bool
	}{
		{0, "false", false, true},
		{0, "true", false, true},
		{1, "false", false, false}, // stale, not acknowledged
		{1, "true", false, true},   // stale, acknowledged out loud
		{2, "false", false, false}, // a pin could not be checked
		{2, "true", false, false},  // ...and no acknowledgement covers that
		{3, "true", false, false},  // anything unrecognised is a stop
		{0, "true", true, false},   // the checker did not even build
	}
	for _, c := range cases {
		t.Run(fmt.Sprintf("rc=%d ack=%s build_fails=%v", c.rc, c.ack, c.buildFails), func(t *testing.T) {
			env := []string{fmt.Sprintf("FAKE_RC=%d", c.rc), "ACK=" + c.ack}
			if c.buildFails {
				env = append(env, "FAKE_BUILD_FAILS=1")
			}
			out, err := runStep(t, bash, script, bin, env...)
			if c.ok && err != nil {
				t.Errorf("refused: %v\n%s", err, out)
			}
			if !c.ok && err == nil {
				t.Errorf("accepted\n%s", out)
			}
		})
	}
	if strings.Contains(script, "go run ./hack/checkpins") {
		t.Error("the pins gate uses `go run`, which reports every failure as status 1, so a missing pin reads as a stale one")
	}
}
