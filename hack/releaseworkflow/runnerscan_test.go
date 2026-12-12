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
