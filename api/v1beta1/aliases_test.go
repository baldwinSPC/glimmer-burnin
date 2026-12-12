package v1beta1_test

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"strings"
	"testing"
)

// exported lists a package directory's exported type and constant names,
// ignoring tests and generated code.
func exported(t *testing.T, dir string) (types, consts map[string]bool) {
	t.Helper()
	fset := token.NewFileSet()
	pkgs, err := parser.ParseDir(fset, dir, func(fi os.FileInfo) bool {
		return !strings.HasSuffix(fi.Name(), "_test.go") && !strings.HasPrefix(fi.Name(), "zz_")
	}, 0)
	if err != nil {
		t.Fatal(err)
	}
	types, consts = map[string]bool{}, map[string]bool{}
	for _, p := range pkgs {
		for _, f := range p.Files {
			for _, d := range f.Decls {
				g, ok := d.(*ast.GenDecl)
				if !ok {
					continue
				}
				for _, s := range g.Specs {
					switch s := s.(type) {
					case *ast.TypeSpec:
						if s.Name.IsExported() {
							types[s.Name.Name] = true
						}
					case *ast.ValueSpec:
						if g.Tok != token.CONST {
							continue
						}
						for _, n := range s.Names {
							if n.IsExported() {
								consts[n.Name] = true
							}
						}
					}
				}
			}
		}
	}
	return types, consts
}

// A v1beta1 client should never need to import v1alpha1 to spell a field's
// type or an enum value. Every exported type and constant of v1alpha1 must
// therefore exist in v1beta1 too — as an alias, or as a root kind.
func TestEveryV1alpha1NameExistsInV1beta1(t *testing.T) {
	alphaTypes, alphaConsts := exported(t, "../v1alpha1")
	betaTypes, betaConsts := exported(t, ".")
	if len(alphaTypes) < 30 {
		t.Fatalf("found only %d exported types in v1alpha1; this test is reading the wrong directory", len(alphaTypes))
	}
	for name := range alphaTypes {
		if !betaTypes[name] {
			t.Errorf("type %s is in v1alpha1 but not v1beta1: add `%s = v1alpha1.%s` to aliases.go", name, name, name)
		}
	}
	for name := range alphaConsts {
		if !betaConsts[name] {
			t.Errorf("constant %s is in v1alpha1 but not v1beta1: add `%s = v1alpha1.%s` to aliases.go", name, name, name)
		}
	}
}
