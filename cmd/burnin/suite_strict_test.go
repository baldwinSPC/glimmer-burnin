package main

import (
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"

	api "github.com/baldwinSPC/glimmer-burnin/api/v1alpha1"
)

// A misspelled field used to be dropped without a word: `durationSecnds: 30`
// passed --dry-run and the test ran its default duration. Each case here is a
// field the loader must now refuse, naming the field and the file.
func TestLoadSuiteRefusesUnknownFields(t *testing.T) {
	cases := []struct {
		name, body, field string
	}{
		{
			name: "misspelled test spec field",
			body: `
apiVersion: burnin.glimmer.ai/v1alpha1
kind: BurnInTest
metadata:
  name: smoke
spec:
  kind: compute-smoke
  durationSecnds: 30
---
apiVersion: burnin.glimmer.ai/v1alpha1
kind: BurnInProfile
metadata:
  name: acceptance
spec:
  tests:
    - testRef: smoke
`,
			field: `spec.durationSecnds`,
		},
		{
			name: "misspelled threshold field",
			body: `
apiVersion: burnin.glimmer.ai/v1alpha1
kind: BurnInTest
metadata:
  name: smoke
spec:
  kind: compute-smoke
  thresholds:
    - metric: nonfiniteCount
      comparision: Equal
      value: "0"
---
apiVersion: burnin.glimmer.ai/v1alpha1
kind: BurnInProfile
metadata:
  name: acceptance
spec:
  tests:
    - testRef: smoke
`,
			field: `comparision`,
		},
		{
			name: "misspelled profile field",
			body: `
apiVersion: burnin.glimmer.ai/v1alpha1
kind: BurnInTest
metadata:
  name: smoke
spec:
  kind: compute-smoke
---
apiVersion: burnin.glimmer.ai/v1alpha1
kind: BurnInProfile
metadata:
  name: acceptance
spec:
  failfast: true
  tests:
    - testRef: smoke
`,
			field: `spec.failfast`,
		},
		{
			name: "field placed at the wrong level",
			body: `
apiVersion: burnin.glimmer.ai/v1alpha1
kind: BurnInTest
metadata:
  name: smoke
durationSeconds: 30
spec:
  kind: compute-smoke
---
apiVersion: burnin.glimmer.ai/v1alpha1
kind: BurnInProfile
metadata:
  name: acceptance
spec:
  tests:
    - testRef: smoke
`,
			field: `durationSeconds`,
		},
		{
			name: "field given twice",
			body: `
apiVersion: burnin.glimmer.ai/v1alpha1
kind: BurnInTest
metadata:
  name: smoke
spec:
  kind: compute-smoke
  durationSeconds: 30
  durationSeconds: 1800
---
apiVersion: burnin.glimmer.ai/v1alpha1
kind: BurnInProfile
metadata:
  name: acceptance
spec:
  tests:
    - testRef: smoke
`,
			field: `durationSeconds`,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := writeSuite(t, tc.body)
			_, err := loadSuite([]string{p})
			if err == nil {
				t.Fatalf("loadSuite accepted a suite with %s", tc.field)
			}
			msg := err.Error()
			if !strings.Contains(msg, tc.field) {
				t.Errorf("error does not name the field %q: %v", tc.field, err)
			}
			if !strings.Contains(msg, p) {
				t.Errorf("error does not name the file %s: %v", p, err)
			}
		})
	}
}

// The CLI path, end to end: `burnin run --dry-run` exits non-zero on a typo
// rather than printing a plan with the default duration in it.
func TestRunDryRunRefusesUnknownField(t *testing.T) {
	p := writeSuite(t, `
apiVersion: burnin.glimmer.ai/v1alpha1
kind: BurnInTest
metadata:
  name: smoke
spec:
  kind: compute-smoke
  durationSecnds: 30
---
apiVersion: burnin.glimmer.ai/v1alpha1
kind: BurnInProfile
metadata:
  name: acceptance
spec:
  tests:
    - testRef: smoke
`)
	err := runRun([]string{"--dry-run", "-f", p, "--node", "n1", "--results-dir", t.TempDir()})
	if err == nil {
		t.Fatal("burnin run --dry-run accepted a misspelled field")
	}
	if !strings.Contains(err.Error(), `spec.durationSecnds`) || !strings.Contains(err.Error(), p) {
		t.Errorf("want the field and the file named, got: %v", err)
	}
}

// Documents the CLI does not use (sinks, schedules, runs) are skipped before
// any typed decode, so strictness must not reach them: one file serving both
// a cluster and a bare host is the reason the suite reuses the CRD schema.
func TestLoadSuiteStrictnessSkipsClusterOnlyKinds(t *testing.T) {
	p := writeSuite(t, oneProfile+`
---
apiVersion: burnin.glimmer.ai/v1alpha1
kind: BurnInSink
metadata:
  name: hook
spec:
  someFieldThisCLINeverReads: true
`)
	if _, err := loadSuite([]string{p}); err != nil {
		t.Fatalf("a cluster-only document should be skipped, not decoded: %v", err)
	}
}

// Every suite this repository ships or tests against must still load now the
// decode is strict, so nothing that worked before depended on the leniency.
// A sample with no profile is a test library, so each file is read alone and
// only the decode is asserted, not "has a profile".
func TestEveryRepoSuiteDecodesStrictly(t *testing.T) {
	roots := []string{
		"../../config/samples",
		"testdata",
		"../../testdata/hardware",
	}
	// Read each file through an os.Root scoped to its tree, so the walk and
	// the read cannot be pointed elsewhere between them (gosec G122).
	n := 0
	for _, root := range roots {
		r, err := os.OpenRoot(root)
		if err != nil {
			t.Fatalf("opening %s: %v", root, err)
		}
		err = fs.WalkDir(r.FS(), ".", func(rel string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() || !(strings.HasSuffix(rel, ".yaml") || strings.HasSuffix(rel, ".yml")) {
				return nil
			}
			b, err := r.ReadFile(rel)
			if err != nil {
				return err
			}
			if !strings.Contains(string(b), "kind: BurnInTest") && !strings.Contains(string(b), "kind: BurnInProfile") {
				return nil
			}
			name := filepath.Join(root, rel)
			s := &suite{Profiles: map[string]*api.BurnInProfile{}, Tests: map[string]*api.BurnInTest{}, ConfigMaps: map[string]*corev1.ConfigMap{}}
			if err := s.readAll(strings.NewReader(string(b)), name); err != nil {
				t.Errorf("%v", err)
			}
			n++
			return nil
		})
		_ = r.Close()
		if err != nil {
			t.Fatalf("walking %s: %v", root, err)
		}
	}
	if n < 40 {
		t.Fatalf("only %d suite files found; the walk is not seeing the samples", n)
	}
}

// A header of comments above the first `---` is a document with nothing in
// it. It used to be refused as "has no kind", so config/samples/variant-sweep
// and profile-post-maintenance could not be run with `burnin run -f` at all.
func TestLoadSuiteSkipsACommentOnlyDocument(t *testing.T) {
	p := writeSuite(t, "# header\n# more header\n---\n"+oneProfile)
	if _, err := loadSuite([]string{p}); err != nil {
		t.Fatalf("a comment-only leading document should be skipped: %v", err)
	}
	p = writeSuite(t, "notAKind: x\n---\n"+oneProfile)
	if _, err := loadSuite([]string{p}); err == nil || !strings.Contains(err.Error(), "has no kind") {
		t.Fatalf("a document with content and no kind must still be refused, got %v", err)
	}
}
