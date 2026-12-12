package identity

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

// keyLiteral is a label, annotation or taint key written out under the
// default domain or any subdomain of it.
var keyLiteral = regexp.MustCompile(`(?:[a-z0-9-]+\.)*glimmer\.ai/`)

// fixedIdentifiers are names under the API group that do not follow the label
// domain, each with its reason. They are removed from a literal before it is
// checked, so a literal that holds one of these AND a key still fails.
var fixedIdentifiers = []string{
	APIGroup + "/v1alpha1",          // apiVersion of generated manifests; the API group is fixed
	APIGroup + "/v1beta1",           // same
	APIGroup + "/fixtures/v1",       // schema of a file the CLI writes, not a key on an object
	APIGroup + "/rma-bundle/v1",     // schema
	APIGroup + "/baseline/v1",       // schema
	APIGroup + "/model-baseline/v1", // schema
}

// deprecatedConstants are the default-domain key constants kept so Go
// importers keep compiling, each marked Deprecated beside its function. They
// are exempt by package directory and name, and nothing else is: tests pin
// each to its function's default output.
var deprecatedConstants = map[string]bool{
	"api/v1alpha1.AnnotationCordonOwner":        true,
	"api/v1alpha1.AnnotationFabricRails":        true,
	"api/v1alpha1.AnnotationFailureHold":        true,
	"api/v1alpha1.AnnotationHeatExpected":       true,
	"api/v1alpha1.AnnotationLoadedSince":        true,
	"api/v1alpha1.AnnotationLoadPercent":        true,
	"api/v1alpha1.AnnotationNodePowerWatts":     true,
	"api/v1alpha1.AnnotationPowerFeeds":         true,
	"api/v1alpha1.AnnotationPriorUnschedulable": true,
	"api/v1alpha1.AnnotationReleaseHold":        true,
	"api/v1alpha1.BMCCredentialLabel":           true,
	"api/v1alpha1.DefaultFailureTaintKey":       true,
	"api/v1alpha1.LabelRequalify":               true,
	"api/v1alpha1.LabelScaleUpDomain":           true,
	"api/v1alpha1.LabelTray":                    true,
	"pkg/localrun.LabelRun":                     true,
}

// bareDomainAllowed lists the files allowed a bare "glimmer.ai" or
// "burnin.glimmer.ai" literal, and why.
var bareDomainAllowed = map[string]string{
	"pkg/sanitize/rules.go": "a public host the sanitizer leaves in place, not a key domain",
}

// Every key is built through this package. A key written out as a literal
// anywhere else would keep the default domain when an installer sets another,
// and nothing but this test would notice. Comments and tests are not code that
// writes keys, so they are not checked; the API group's own names are listed
// in fixedIdentifiers.
func TestNoKeyLiteralsOutsideIdentity(t *testing.T) {
	root, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	checked := 0
	err = filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(root, path)
		rel = filepath.ToSlash(rel)
		if d.IsDir() {
			switch d.Name() {
			case ".git", "spikes", "testdata", "vendor", "node_modules", "bin":
				return filepath.SkipDir
			}
			if rel == "pkg/identity" {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		fset := token.NewFileSet()
		f, err := parser.ParseFile(fset, path, nil, parser.SkipObjectResolution)
		if err != nil {
			return err
		}
		checked++
		dir := filepath.ToSlash(filepath.Dir(rel))
		ast.Inspect(f, func(n ast.Node) bool {
			if vs, ok := n.(*ast.ValueSpec); ok && len(vs.Names) == 1 && deprecatedConstants[dir+"."+vs.Names[0].Name] {
				return false
			}
			lit, ok := n.(*ast.BasicLit)
			if !ok || lit.Kind != token.STRING {
				return true
			}
			s, err := strconv.Unquote(lit.Value)
			if err != nil {
				return true
			}
			if s == DefaultDomain || s == OwnDomain(DefaultDomain) {
				if _, ok := bareDomainAllowed[rel]; !ok {
					t.Errorf("%s: bare domain literal %q: use identity.Domain, IsOwnDomain or IsPlatformDomain", fset.Position(lit.Pos()), s)
				}
				return true
			}
			rest := s
			for _, f := range fixedIdentifiers {
				rest = strings.ReplaceAll(rest, f, "")
			}
			if keyLiteral.MatchString(rest) {
				t.Errorf("%s: key literal %q: build it with identity.Key or identity.NodeLabel", fset.Position(lit.Pos()), s)
			}
			return true
		})
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if checked < 200 {
		t.Fatalf("checked only %d files; this test is reading the wrong directory", checked)
	}
}

// The scan above is only as good as its pattern.
func TestKeyLiteralPatternCatchesKeys(t *testing.T) {
	for _, s := range []string{"burnin.glimmer.ai/run", "glimmer.ai/hw-class", "  burnin.glimmer.ai/provenance: x"} {
		if !keyLiteral.MatchString(s) {
			t.Errorf("pattern misses %q", s)
		}
	}
}
