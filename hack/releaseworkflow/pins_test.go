package releaseworkflow

import (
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
