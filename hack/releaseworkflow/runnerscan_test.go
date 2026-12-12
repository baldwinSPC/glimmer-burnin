package releaseworkflow

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// publish-runner.yml publishes several runners per dispatch, and every runner
// keeps its own all-or-nothing tag: one runner's failed build or failed scan
// must leave THAT runner untagged and nobody else. A matrix job's result is the
// aggregate of every leg, so a merge leg cannot read "my runner's scan passed"
// from needs.scan.result. Each scan leg therefore uploads scan_<runner> only
// when it passed, and each merge leg refuses to tag unless that result exists,
// passed, names its runner and covers exactly the digests it is about to tag.
// These tests hold that shape and run the gate's own script.

type matrixWorkflow struct {
	Jobs map[string]matrixJob `yaml:"jobs"`
}

type matrixJob struct {
	If       string `yaml:"if"`
	Strategy struct {
		FailFast *bool `yaml:"fail-fast"`
		Matrix   struct {
			Include string `yaml:"include"`
		} `yaml:"matrix"`
	} `yaml:"strategy"`
	Steps []matrixStep `yaml:"steps"`
}

type matrixStep struct {
	Name string            `yaml:"name"`
	If   string            `yaml:"if"`
	Uses string            `yaml:"uses"`
	With map[string]string `yaml:"with"`
	Env  map[string]string `yaml:"env"`
	Run  string            `yaml:"run"`
}

func loadRunnerWorkflow(t *testing.T) matrixWorkflow {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("..", "..", ".github", "workflows", "publish-runner.yml"))
	if err != nil {
		t.Fatal(err)
	}
	var w matrixWorkflow
	if err := yaml.Unmarshal(data, &w); err != nil {
		t.Fatal(err)
	}
	return w
}

const perRunner = "${{ fromJSON(needs.prepare.outputs.runners) }}"

func TestScanAndMergeAreOneLegPerRunner(t *testing.T) {
	w := loadRunnerWorkflow(t)
	for _, name := range []string{"scan", "merge"} {
		j, ok := w.Jobs[name]
		if !ok {
			t.Fatalf("no %s job", name)
		}
		if j.Strategy.Matrix.Include != perRunner {
			t.Errorf("%s matrix.include = %q, want %q: one leg per runner, so a runner's result is its own", name, j.Strategy.Matrix.Include, perRunner)
		}
		if j.Strategy.FailFast == nil || *j.Strategy.FailFast {
			t.Errorf("%s must set fail-fast: false, or one runner's failure cancels the others", name)
		}
		// Runs past another runner's failure, but never when cancelled and
		// never when guard or prepare did not succeed.
		for _, want := range []string{"!cancelled()", "needs.guard.result == 'success'", "needs.prepare.result == 'success'"} {
			if !strings.Contains(j.If, want) {
				t.Errorf("%s if: %q does not contain %q", name, j.If, want)
			}
		}
		if strings.Contains(j.If, "always()") {
			t.Errorf("%s if: uses always(), which runs even a cancelled publish", name)
		}
	}
}

// The scan leg uploads its result only on success, under its own runner's name.
func TestTheScanResultIsUploadedOnlyWhenTheScanPassed(t *testing.T) {
	steps := loadRunnerWorkflow(t).Jobs["scan"].Steps
	scanned, recorded, uploaded := -1, -1, -1
	for i, s := range steps {
		if strings.Contains(s.Run, "govulncheck") {
			scanned = i
		}
		if strings.Contains(s.Run, "result=pass") {
			recorded = i
			if s.If != "" {
				t.Errorf("scan step %q has if: %q; recording a pass must run only when everything before it passed", s.Name, s.If)
			}
		}
		if strings.HasPrefix(s.Uses, "actions/upload-artifact@") && s.With["name"] == "scan_${{ matrix.runner }}" {
			uploaded = i
			if s.If != "" {
				t.Errorf("the scan result upload has if: %q; it must run only on success", s.If)
			}
		}
	}
	if scanned < 0 || recorded < 0 || uploaded < 0 {
		t.Fatalf("scan job: govulncheck step %d, record step %d, scan_<runner> upload %d; all three are required", scanned, recorded, uploaded)
	}
	if !(scanned < recorded && recorded < uploaded) {
		t.Errorf("scan job order is govulncheck %d, record %d, upload %d; want that order", scanned, recorded, uploaded)
	}
}

// The merge leg downloads its own runner's scan result by exact name and checks
// it before anything creates a tag.
func TestEachMergeLegChecksOnlyItsOwnScanBeforeTagging(t *testing.T) {
	steps := loadRunnerWorkflow(t).Jobs["merge"].Steps
	download, gate, create := -1, -1, -1
	for i, s := range steps {
		if strings.HasPrefix(s.Uses, "actions/download-artifact@") && strings.HasPrefix(s.With["name"]+s.With["pattern"], "scan_") {
			if s.With["name"] != "scan_${{ matrix.runner }}" || s.With["pattern"] != "" {
				t.Errorf("merge downloads scan results with name %q pattern %q; want exactly name: scan_${{ matrix.runner }}", s.With["name"], s.With["pattern"])
			}
			download = i
		}
		if strings.Contains(s.Run, "result=pass") {
			gate = i
			if s.If != "" {
				t.Errorf("the scan gate has if: %q; it must always run", s.If)
			}
		}
		if strings.Contains(s.Run, "imagetools create") {
			create = i
		}
	}
	if download < 0 || gate < 0 || create < 0 {
		t.Fatalf("merge job: scan download %d, scan gate %d, imagetools create %d; all three are required", download, gate, create)
	}
	if !(download < gate && gate < create) {
		t.Errorf("merge job order is download %d, gate %d, create %d; the gate must run before the tag exists", download, gate, create)
	}
}

func stepByName(t *testing.T, job, name string) matrixStep {
	t.Helper()
	for _, s := range loadRunnerWorkflow(t).Jobs[job].Steps {
		if s.Name == name {
			return s
		}
	}
	t.Fatalf("publish-runner.yml: no step %q in job %q", name, job)
	return matrixStep{}
}

// The scan's record step and merge's gate, run against each other: the gate
// accepts exactly what a passing scan of the same digests wrote, and refuses
// every other shape, including no result at all.
func TestTheMergeGateFailsClosed(t *testing.T) {
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Skip("bash not available")
	}
	record := stepByName(t, "scan", "Record that this runner's scan passed").Run
	gate := stepByName(t, "merge", "This runner's scan passed, over exactly these digests").Run

	const a = "1111111111111111111111111111111111111111111111111111111111111111"
	const b = "2222222222222222222222222222222222222222222222222222222222222222"
	const c = "3333333333333333333333333333333333333333333333333333333333333333"

	digests := func(t *testing.T, names ...string) string {
		d := t.TempDir()
		for _, n := range names {
			if err := os.WriteFile(filepath.Join(d, n), nil, 0o644); err != nil {
				t.Fatal(err)
			}
		}
		return d
	}
	runScript := func(script string, env ...string) ([]byte, error) {
		cmd := exec.Command(bash, "-c", script)
		cmd.Env = append([]string{"PATH=" + os.Getenv("PATH")}, env...)
		return cmd.CombinedOutput()
	}
	// recordFor writes what a passing scan leg for kind over names would.
	recordFor := func(t *testing.T, kind string, names ...string) string {
		out := filepath.Join(t.TempDir(), "scan", "result")
		if msg, err := runScript(record, "KIND="+kind, "DIGESTS="+digests(t, names...), "OUT="+out); err != nil {
			t.Fatalf("record step failed: %v\n%s", err, msg)
		}
		return out
	}
	write := func(t *testing.T, body string) string {
		p := filepath.Join(t.TempDir(), "result")
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
		return p
	}

	cases := []struct {
		name   string
		result func(t *testing.T) string
		toTag  []string
		accept bool
	}{
		{"a passing scan of the same digests", func(t *testing.T) string { return recordFor(t, "nccl", a, b) }, []string{a, b}, true},
		{"one platform, amd64-only", func(t *testing.T) string { return recordFor(t, "nccl", a) }, []string{a}, true},
		{"no result: the scan failed or never ran", func(t *testing.T) string { return filepath.Join(t.TempDir(), "absent") }, []string{a, b}, false},
		{"another runner's result", func(t *testing.T) string { return recordFor(t, "nccl-rocm", a, b) }, []string{a, b}, false},
		{"a result that is not pass", func(t *testing.T) string {
			return write(t, "runner=nccl\nresult=fail\ndigest=sha256:"+a+"\ndigest=sha256:"+b+"\n")
		}, []string{a, b}, false},
		{"scan covered fewer digests than will be tagged", func(t *testing.T) string { return recordFor(t, "nccl", a) }, []string{a, b}, false},
		{"scan covered different digests", func(t *testing.T) string { return recordFor(t, "nccl", a, c) }, []string{a, b}, false},
		{"nothing to tag", func(t *testing.T) string { return recordFor(t, "nccl", a) }, nil, false},
		{"an empty result file", func(t *testing.T) string { return write(t, "") }, []string{a}, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			res := c.result(t)
			msg, err := runScript(gate, "KIND=nccl", "DIGESTS="+digests(t, c.toTag...), "RESULT="+res)
			if c.accept && err != nil {
				t.Errorf("gate refused: %v\n%s", err, msg)
			}
			if !c.accept && err == nil {
				t.Errorf("gate accepted; it must refuse\n%s", msg)
			}
		})
	}
}

// The scan legs run a scanner fetched from the module proxy, so they must not
// hold the signing identity or a registry write token, and only merge may sign.
func TestTheScanLegsHoldNoSigningIdentity(t *testing.T) {
	w := loadFile(t, "publish-runner.yml")
	for k, v := range w.Jobs["scan"].Permissions {
		if v == "write" {
			t.Errorf("scan holds %s: write; it must hold only packages: read", k)
		}
	}
	if w.Jobs["scan"].Environment != "" {
		t.Errorf("scan waits on environment %q; it is not privileged", w.Jobs["scan"].Environment)
	}
	if w.Jobs["merge"].Permissions["id-token"] != "write" {
		t.Error("merge lost id-token: write; keyless signing happens there")
	}
}

// fakeGo stands in for `go` in the scan step: `go run …crane@… <cmd>` answers
// from files in $FAKE the way crane answers from a registry, including
// resolving an index to linux/amd64 when no --platform is given, and
// `go version -m` reports "not a Go binary" so the step ends without
// govulncheck. Nothing is fetched.
const fakeGo = `#!/usr/bin/env bash
set -euo pipefail
if [ "$1" = version ]; then exit 1; fi
[ "$1" = run ] || { echo "fake go: unexpected $*" >&2; exit 2; }
case "$2" in *crane@*) ;; *) echo "fake go: unexpected go run $2" >&2; exit 2 ;; esac
shift 2
cmd="$1"; shift
plat=""
if [ "${1:-}" = --platform ]; then plat="$2"; shift 2; fi
ref="$1"
resolve() {
  case "$(jq -r '.mediaType // empty' "$FAKE/manifest.json")" in
    *index*|*list*)
      want="${plat:-linux/amd64}"
      if ! jq -e --arg w "$want" '[.manifests[] | select("\(.platform.os)/\(.platform.architecture)" == $w)] | length > 0' "$FAKE/manifest.json" >/dev/null; then
        echo "Error: no child with platform $want in index $ref" >&2; echo "exit status 1" >&2; exit 1
      fi ;;
  esac
}
case "$cmd" in
  manifest) [ -f "$FAKE/manifest.json" ] || { echo "Error: MANIFEST_UNKNOWN" >&2; exit 1; }; cat "$FAKE/manifest.json" ;;
  config) resolve; cat "$FAKE/config.json" ;;
  export) resolve; [ ! -f "$FAKE/export_fails" ] || { echo "Error: unexpected EOF" >&2; exit 1; }; cat "$FAKE/rootfs.tar" ;;
  *) echo "fake go: unexpected crane $cmd" >&2; exit 2 ;;
esac
`

// The scan step reads each pushed digest on an amd64 runner. buildx pushes
// each platform's digest as an index (the image plus its attestation
// manifest), and crane resolves an index to linux/amd64 unless given a
// platform, so an arm64 digest could not be exported and every two-platform
// runner went untagged. The step must read each digest's own platform, and
// must still fail on anything it cannot read.
func TestTheScanReadsEachDigestAtItsOwnPlatform(t *testing.T) {
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Skip("bash not available")
	}
	if _, err := exec.LookPath("jq"); err != nil {
		t.Skip("jq not available")
	}
	scan := stepByName(t, "scan", "Every pushed digest carries a patched standard library")
	if scan.Env["DIGESTS"] != "/tmp/digests" {
		t.Fatalf("scan step DIGESTS = %q; it must read the downloaded digests", scan.Env["DIGESTS"])
	}

	const digest = "4444444444444444444444444444444444444444444444444444444444444444"
	index := func(children ...string) string {
		return `{"schemaVersion":2,"mediaType":"application/vnd.oci.image.index.v1+json","manifests":[` + strings.Join(children, ",") + `]}`
	}
	child := func(os, arch string) string {
		return `{"mediaType":"application/vnd.oci.image.manifest.v1+json","digest":"sha256:aa","size":1,"platform":{"os":"` + os + `","architecture":"` + arch + `"}}`
	}
	const attestation = `{"mediaType":"application/vnd.oci.image.manifest.v1+json","digest":"sha256:bb","size":1,` +
		`"annotations":{"vnd.docker.reference.type":"attestation-manifest"},"platform":{"os":"unknown","architecture":"unknown"}}`
	const plain = `{"schemaVersion":2,"mediaType":"application/vnd.oci.image.manifest.v1+json"}`

	cases := []struct {
		name        string
		manifest    string // "" means the registry has no such manifest
		arch        string
		exportFails bool
		accept      bool
	}{
		{"arm64 digest pushed as an index with its attestation", index(child("linux", "arm64"), attestation), "arm64", false, true},
		{"amd64 digest pushed as an index with its attestation", index(child("linux", "amd64"), attestation), "amd64", false, true},
		{"arm64 digest pushed as a plain image manifest", plain, "arm64", false, true},
		{"an index naming two platforms", index(child("linux", "amd64"), child("linux", "arm64"), attestation), "amd64", false, false},
		{"an index holding only an attestation", index(attestation), "amd64", false, false},
		{"a digest whose export fails", index(child("linux", "arm64"), attestation), "arm64", true, false},
		{"a digest the registry does not have", "", "arm64", false, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			fake := t.TempDir()
			bin := t.TempDir()
			digests := t.TempDir()
			write := func(p string, b []byte, mode os.FileMode) {
				if err := os.WriteFile(p, b, mode); err != nil {
					t.Fatal(err)
				}
			}
			write(filepath.Join(bin, "go"), []byte(fakeGo), 0o755)
			write(filepath.Join(digests, digest), nil, 0o644)
			if c.manifest != "" {
				write(filepath.Join(fake, "manifest.json"), []byte(c.manifest), 0o644)
			}
			write(filepath.Join(fake, "config.json"),
				[]byte(`{"os":"linux","architecture":"`+c.arch+`","config":{"Entrypoint":["/usr/local/bin/runner"]}}`), 0o644)
			if c.exportFails {
				write(filepath.Join(fake, "export_fails"), nil, 0o644)
			}
			root := t.TempDir()
			binDir := filepath.Join(root, "usr", "local", "bin")
			if err := os.MkdirAll(binDir, 0o755); err != nil {
				t.Fatal(err)
			}
			write(filepath.Join(binDir, "runner"), []byte("not a Go binary"), 0o755)
			if out, err := exec.Command("tar", "cf", filepath.Join(fake, "rootfs.tar"), "-C", root, "usr").CombinedOutput(); err != nil {
				t.Fatalf("tar: %v\n%s", err, out)
			}

			cmd := exec.Command(bash, "-c", scan.Run)
			cmd.Env = []string{
				"PATH=" + bin + string(os.PathListSeparator) + os.Getenv("PATH"),
				"FAKE=" + fake,
				"DIGESTS=" + digests,
				"IMAGE=ghcr.io/example/runner",
				"TMPDIR=" + t.TempDir(),
			}
			out, err := cmd.CombinedOutput()
			if c.accept {
				if err != nil {
					t.Fatalf("scan refused a readable digest: %v\n%s", err, out)
				}
				if !strings.Contains(string(out), "not a Go binary") {
					t.Errorf("scan passed without reaching the binary check\n%s", out)
				}
				return
			}
			if err == nil {
				t.Errorf("scan passed a digest it could not read; it must fail\n%s", out)
			}
		})
	}
}
