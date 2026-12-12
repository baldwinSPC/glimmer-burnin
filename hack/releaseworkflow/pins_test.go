package releaseworkflow

import (
	"os"
	"os/exec"
	"strings"
	"testing"
)

// publish-runner.yml's pins job opens a pull request that moves the default
// runner pins after a verified publish (#1014). These tests hold the shape
// that makes it safe: it runs only for a verified publish, it learns what
// published only from records the merge legs write as their last step, it
// rewrites through hack/runnerpins rather than inline text edits, and it can
// open or update a pull request but never merge one or start a workflow.

func TestPinsRunOnlyAfterAVerifiedPublish(t *testing.T) {
	w := loadFile(t, "publish-runner.yml")
	j, ok := w.Jobs["pins"]
	if !ok {
		t.Fatal("publish-runner.yml has no pins job")
	}
	n := strings.Join(needs(j), " ")
	for _, want := range []string{"guard", "prepare", "merge"} {
		if !strings.Contains(n, want) {
			t.Errorf("pins needs %v, want it to include %s", needs(j), want)
		}
	}
	for _, want := range []string{"!cancelled()", "needs.guard.result == 'success'", "needs.prepare.result == 'success'", "needs.prepare.outputs.verification == 'hardware-verified'"} {
		if !strings.Contains(j.If, want) {
			t.Errorf("pins if: %q does not contain %q", j.If, want)
		}
	}
	if strings.Contains(j.If, "always()") {
		t.Errorf("pins if: uses always(), which runs even a cancelled publish")
	}
}

func TestPinsCanOpenAPullRequestAndNothingMore(t *testing.T) {
	j := loadFile(t, "publish-runner.yml").Jobs["pins"]
	var script strings.Builder
	for _, s := range j.Steps {
		script.WriteString(s.Run)
		script.WriteString("\n")
	}
	s := script.String()
	if !strings.Contains(s, "go run ./hack/runnerpins") {
		t.Error("pins does not rewrite through hack/runnerpins")
	}
	for _, bad := range []string{"--admin", "gh pr merge", "gh workflow", "gh api", "secrets.", "sed -i", "auto-merge", "--auto"} {
		if strings.Contains(s, bad) {
			t.Errorf("pins script contains %q", bad)
		}
	}
	for _, step := range loadRunnerWorkflow(t).Jobs["pins"].Steps {
		if strings.HasPrefix(step.Uses, "actions/download-artifact@") && (step.With["pattern"] != "published_*" || step.With["name"] != "") {
			t.Errorf("pins downloads artifacts %q/%q; want only the published_* records", step.With["name"], step.With["pattern"])
		}
	}
}

// A pull request opened with GITHUB_TOKEN starts no CI, so the pins job pushes
// and opens its pull request with a GitHub App installation token scoped to
// this repository, and GITHUB_TOKEN keeps only read. Nothing in the job may
// fall back to GITHUB_TOKEN when the App is not configured.
func TestPinsUseTheAppTokenAndNeverGitHubToken(t *testing.T) {
	if p := loadFile(t, "publish-runner.yml").Jobs["pins"].Permissions; len(p) != 1 || p["contents"] != "read" {
		t.Errorf("pins permissions = %v, want exactly contents: read; writes go through the App token", p)
	}
	steps := loadRunnerWorkflow(t).Jobs["pins"].Steps
	const appToken = "${{ steps.app-token.outputs.token }}"
	check, mint := -1, -1
	for i, s := range steps {
		if s.Name == "Require the pins App secrets" {
			check = i
		}
		if strings.HasPrefix(s.Uses, "actions/create-github-app-token@") {
			mint = i
			if !pinned.MatchString(s.Uses) {
				t.Errorf("%q is not pinned to a commit SHA", s.Uses)
			}
			if s.If != "" {
				t.Errorf("the token step has if: %q; it must always run", s.If)
			}
			want := map[string]string{
				"app-id":                   "${{ secrets.PINS_APP_ID }}",
				"private-key":              "${{ secrets.PINS_APP_PRIVATE_KEY }}",
				"owner":                    "${{ github.repository_owner }}",
				"repositories":             "${{ github.event.repository.name }}",
				"permission-contents":      "write",
				"permission-pull-requests": "write",
			}
			if len(s.With) != len(want) {
				t.Errorf("token step with: %v, want exactly %v", s.With, want)
			}
			for k, v := range want {
				if s.With[k] != v {
					t.Errorf("token step with[%s] = %q, want %q", k, s.With[k], v)
				}
			}
		}
		for k, v := range s.Env {
			if strings.Contains(v, "github.token") || strings.Contains(v, "secrets.GITHUB_TOKEN") {
				t.Errorf("step %q env %s = %q falls back to GITHUB_TOKEN", s.Name, k, v)
			}
		}
		for k, v := range s.With {
			if strings.Contains(v, "github.token") || strings.Contains(v, "secrets.GITHUB_TOKEN") {
				t.Errorf("step %q with %s = %q falls back to GITHUB_TOKEN", s.Name, k, v)
			}
		}
		if strings.HasPrefix(s.Uses, "actions/checkout@") && s.With["token"] != appToken {
			t.Errorf("checkout token = %q, want %s so git push uses the App", s.With["token"], appToken)
		}
		if strings.Contains(s.Run, "gh pr") && s.Env["GH_TOKEN"] != appToken {
			t.Errorf("step %q runs gh with GH_TOKEN %q, want %s", s.Name, s.Env["GH_TOKEN"], appToken)
		}
	}
	if check != 0 {
		t.Errorf("the secrets check is step %d, want it first", check)
	}
	if mint != check+1 {
		t.Errorf("the token step is step %d, want it straight after the secrets check (%d)", mint, check)
	}
}

// A missing secret fails the job with an error that names both secrets and
// the docs section, whichever one is missing.
func TestPinsFailClearlyWithoutTheAppSecrets(t *testing.T) {
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Skip("bash not available")
	}
	var check matrixStep
	for _, s := range loadRunnerWorkflow(t).Jobs["pins"].Steps {
		if s.Name == "Require the pins App secrets" {
			check = s
		}
	}
	if check.Run == "" {
		t.Fatal("pins has no secrets check step")
	}
	if check.If != "" {
		t.Errorf("the secrets check has if: %q; it must always run", check.If)
	}
	if check.Env["PINS_APP_ID"] != "${{ secrets.PINS_APP_ID }}" || check.Env["PINS_APP_PRIVATE_KEY"] != "${{ secrets.PINS_APP_PRIVATE_KEY }}" {
		t.Errorf("secrets check env = %v, want both App secrets", check.Env)
	}
	run := func(env ...string) (string, error) {
		cmd := exec.Command(bash, "-c", check.Run)
		cmd.Env = append([]string{"PATH=" + os.Getenv("PATH")}, env...)
		out, err := cmd.CombinedOutput()
		return string(out), err
	}
	for name, env := range map[string][]string{
		"both missing":        {"PINS_APP_ID=", "PINS_APP_PRIVATE_KEY="},
		"id missing":          {"PINS_APP_ID=", "PINS_APP_PRIVATE_KEY=key"},
		"private key missing": {"PINS_APP_ID=1", "PINS_APP_PRIVATE_KEY="},
	} {
		out, err := run(env...)
		if err == nil {
			t.Errorf("%s: the check passed", name)
		}
		for _, want := range []string{"::error", "PINS_APP_ID", "PINS_APP_PRIVATE_KEY", "docs/verifying-images.md", "The pins GitHub App"} {
			if !strings.Contains(out, want) {
				t.Errorf("%s: output %q does not contain %q", name, out, want)
			}
		}
	}
	if out, err := run("PINS_APP_ID=1", "PINS_APP_PRIVATE_KEY=key"); err != nil {
		t.Errorf("both set: the check failed: %v\n%s", err, out)
	}
}

// The record is the merge leg's LAST step and upload, with no if:, so it
// exists only when every assertion about the tag passed.
func TestTheMergeRecordIsWrittenLast(t *testing.T) {
	steps := loadRunnerWorkflow(t).Jobs["merge"].Steps
	if len(steps) < 2 {
		t.Fatal("merge has fewer than two steps")
	}
	rec, up := steps[len(steps)-2], steps[len(steps)-1]
	if rec.Name != "Record what this runner published" || rec.If != "" {
		t.Errorf("second-to-last merge step is %q (if %q), want the unconditional record step", rec.Name, rec.If)
	}
	if !strings.HasPrefix(up.Uses, "actions/upload-artifact@") || up.With["name"] != "published_${{ matrix.runner }}" || up.If != "" {
		t.Errorf("last merge step is %q with name %q (if %q), want the unconditional published_<runner> upload", up.Uses, up.With["name"], up.If)
	}
	if rec.Env["DIGEST"] != "${{ steps.sign.outputs.list_digest }}" {
		t.Errorf("the record's digest is %q, want the signed manifest list digest", rec.Env["DIGEST"])
	}
}
