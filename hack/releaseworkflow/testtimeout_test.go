package releaseworkflow

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// ./runners runs every C++ runner through every conformance case on the host,
// and takes longer than go test's default 10m per package. v0.11.0's CLI assets
// were never published because release-cli's test step ran `go test ./...`
// without -timeout and hit that default. Every workflow step that tests ./...
// or ./runners must say how long it may run.

// goTestCommands returns each `go test` command in a step's script, with
// backslash continuations joined so flags on a later line still count.
func goTestCommands(script string) []string {
	joined := strings.ReplaceAll(script, "\\\n", " ")
	var out []string
	for _, line := range strings.Split(joined, "\n") {
		for _, part := range strings.FieldsFunc(line, func(r rune) bool { return r == ';' || r == '&' || r == '|' }) {
			fields := strings.Fields(part)
			for i := 0; i+1 < len(fields); i++ {
				if fields[i] == "go" && fields[i+1] == "test" {
					out = append(out, strings.Join(fields[i:], " "))
					break
				}
			}
		}
	}
	return out
}

// needsTimeout reports whether a `go test` command covers ./... or ./runners
// and so can outlast the default timeout.
func needsTimeout(cmd string) bool {
	for _, f := range strings.Fields(cmd) {
		f = strings.Trim(f, `"'`)
		if f == "./..." || f == "./runners" || f == "./runners/..." {
			return true
		}
	}
	return false
}

func hasTimeout(cmd string) bool {
	for _, f := range strings.Fields(cmd) {
		if f == "-timeout" || f == "--timeout" || strings.HasPrefix(f, "-timeout=") || strings.HasPrefix(f, "--timeout=") {
			return true
		}
	}
	return false
}

func TestGoTestTimeoutMatcher(t *testing.T) {
	cases := []struct {
		script string
		bad    int
	}{
		{"go test ./... -count=1", 1},
		{"go test ./... -count=1 -timeout 30m", 0},
		{"go test ./... -timeout=30m", 0},
		{"go test ./runners -run TestX -v", 1},
		{"go test ./runners/... \\\n  -timeout 30m", 0},
		{"set -e\ngo test ./hack/chart/...", 0},
		{"go vet ./... && go test ./... -race", 1},
		{"go test -tags e2e ./test/e2e/... -timeout 20m", 0},
	}
	for _, c := range cases {
		bad := 0
		for _, cmd := range goTestCommands(c.script) {
			if needsTimeout(cmd) && !hasTimeout(cmd) {
				bad++
			}
		}
		if bad != c.bad {
			t.Errorf("%q: %d commands flagged, want %d", c.script, bad, c.bad)
		}
	}
}

func TestEveryWorkflowGoTestOfTheRunnersSetsATimeout(t *testing.T) {
	files, err := filepath.Glob(filepath.Join("..", "..", ".github", "workflows", "*.y*ml"))
	if err != nil {
		t.Fatal(err)
	}
	if len(files) == 0 {
		t.Fatal("no workflows found")
	}
	checked := 0
	for _, f := range files {
		data, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		// Only the steps matter here; the shared workflow type is stricter
		// about other keys than every workflow file is.
		var w struct {
			Jobs map[string]struct {
				Steps []step `yaml:"steps"`
			} `yaml:"jobs"`
		}
		if err := yaml.Unmarshal(data, &w); err != nil {
			t.Fatalf("%s: %v", f, err)
		}
		for jobName, j := range w.Jobs {
			for _, s := range j.Steps {
				for _, cmd := range goTestCommands(s.Run) {
					if !needsTimeout(cmd) {
						continue
					}
					checked++
					if !hasTimeout(cmd) {
						t.Errorf("%s job %s step %q: %q has no -timeout; go test's default 10m per package cuts ./runners off part-way (use -timeout 30m, as ci.yml does)",
							filepath.Base(f), jobName, s.Name, cmd)
					}
				}
			}
		}
	}
	if checked == 0 {
		t.Fatal("found no go test of ./... or ./runners in any workflow; the scan is broken")
	}
}
