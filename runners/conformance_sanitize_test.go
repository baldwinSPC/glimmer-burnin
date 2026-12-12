// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package runners

import (
	"fmt"
	"go/ast"
	"go/build"
	"go/constant"
	"go/importer"
	"go/parser"
	"go/token"
	"go/types"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"
)

// EVERY VALUE A RUNNER PRINTS GOES THROUGH A SANITISER (#748, enforced here).
//
// stdout is the runner contract, one key=value per line. A value carrying a
// newline — an error string, a driver's device name, a line of tool output —
// splits its line, and the tail becomes either the run's Message or, worse, a
// key nobody emitted. The stamped runnerlib gives every Go runner sanitize()
// and a sanitising metric(); this scan proves each print to stdout uses them.
//
// The Go scan is type-checked, not textual. An argument is safe when it is a
// constant, a number or bool, a call to sanitize(), a read from a map every
// write to which is sanitize()d (an emitter that sanitises on set), or a
// parameter that every caller in the runner fills with one of those. Anything
// else printed to a writer that is not stderr is reported.
//
// The C++ scan is coarser, because it is textual: any `key=%s` printf whose
// argument is not fixed text and does not pass through a sanitiser makes the
// runner a violator. The C++ sanitiser is device_fold.h's
// burnin::devices::sanitizeValue (byte-identical in every runner); the
// narrower amd_ras.h and mem_health.h printers apply the same rule.
//
// Both lists below are RATCHETS, and both are now empty: a new violation fails,
// and so would an entry that no longer occurs.

// knownUnsanitisedGo is "runner/file.go: func: argument" for every print that
// reaches stdout without a sanitiser today.
var knownUnsanitisedGo = map[string]bool{}

// knownUnsanitisedCxx lists the C++/CUDA/HIP runners that print a non-literal
// string value with no sanitiser.
var knownUnsanitisedCxx = map[string]bool{}

func TestEveryGoRunnerPrintsValuesThroughASanitiser(t *testing.T) {
	found := map[string]bool{}
	for _, dir := range runnerDirs(t) {
		if !dirHasGoSources(t, dir) {
			continue
		}
		for _, v := range unsanitisedGoPrints(t, dir) {
			found[v] = true
		}
	}
	ratchet(t, "Go", found, knownUnsanitisedGo,
		"print it through metric() or wrap the value in sanitize() — a newline in it splits the line, "+
			"and the tail becomes the run's Message or a key nobody emitted")
}

func TestEveryCxxRunnerPrintsValuesThroughASanitiser(t *testing.T) {
	found := map[string]bool{}
	for _, dir := range runnerDirs(t) {
		if dirHasGoSources(t, dir) {
			continue
		}
		lines := unsanitisedCxxPrints(t, dir)
		if len(lines) > 0 {
			found[dir] = true
			t.Logf("runners/%s prints %d unsanitised string value(s), e.g.\n    %s", dir, len(lines),
				strings.Join(lines[:min(3, len(lines))], "\n    "))
		}
	}
	ratchet(t, "C++", found, knownUnsanitisedCxx,
		"route the value through a sanitising emit helper (#748)")
}

func ratchet(t *testing.T, lang string, found, known map[string]bool, fix string) {
	t.Helper()
	var added, gone []string
	for v := range found {
		if !known[v] {
			added = append(added, v)
		}
	}
	for v := range known {
		if !found[v] {
			gone = append(gone, v)
		}
	}
	sort.Strings(added)
	sort.Strings(gone)
	for _, v := range added {
		t.Errorf("%s runner prints an unsanitised value to stdout: %s — %s", lang, v, fix)
	}
	for _, v := range gone {
		t.Errorf("%s: %s no longer prints an unsanitised value; remove it from the known list so it cannot "+
			"regress unnoticed", lang, v)
	}
	if len(known) > 0 {
		keys := make([]string, 0, len(known))
		for k := range known {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		t.Logf("%d known %s violation(s) of the sanitiser rule (#748):\n  %s", len(keys), lang, strings.Join(keys, "\n  "))
	}
}

// ------------------------------------------------------------------- Go ---

// sanitisers are the stamped helpers that keep a value on one line.
var sanitisers = map[string]bool{"sanitize": true, "flatten": true}

var printFuncs = map[string]bool{
	"Print": true, "Printf": true, "Println": true,
	"Fprint": true, "Fprintf": true, "Fprintln": true,
}

// stderrish names writers that are not stdout: prose, logs and sockets.
var stderrish = regexp.MustCompile(`(?i)^(stderr|logto|errout|log|conn)$`)

func unsanitisedGoPrints(t *testing.T, dir string) []string {
	t.Helper()
	fset := token.NewFileSet()
	paths, err := filepath.Glob(filepath.Join(dir, "*.go"))
	if err != nil {
		t.Fatal(err)
	}
	var files []*ast.File
	for _, p := range paths {
		if strings.HasSuffix(p, "_test.go") {
			continue
		}
		// Only the files this platform would compile, as `go build` chooses
		// them: a runner with per-OS files declares the same name in each.
		if ok, err := build.Default.MatchFile(dir, filepath.Base(p)); err != nil || !ok {
			continue
		}
		f, err := parser.ParseFile(fset, p, nil, 0)
		if err != nil {
			t.Fatalf("parsing %s: %v", p, err)
		}
		files = append(files, f)
	}
	info := &types.Info{
		Types: map[ast.Expr]types.TypeAndValue{},
		Defs:  map[*ast.Ident]types.Object{},
		Uses:  map[*ast.Ident]types.Object{},
	}
	conf := types.Config{Importer: importer.Default()}
	if _, err := conf.Check(dir, fset, files, info); err != nil {
		t.Fatalf("type-checking runners/%s: %v", dir, err)
	}

	s := &goScan{fset: fset, info: info, files: files}
	s.findSanitisedStores()
	s.indexFuncs()

	var out []string
	for _, f := range files {
		file := filepath.Base(fset.Position(f.Pos()).Filename)
		if file == "zz_runnerlib.go" {
			continue // the helpers themselves
		}
		for _, decl := range f.Decls {
			fd, ok := decl.(*ast.FuncDecl)
			if !ok || fd.Body == nil {
				continue
			}
			ast.Inspect(fd.Body, func(n ast.Node) bool {
				call, ok := n.(*ast.CallExpr)
				if !ok {
					return true
				}
				for _, arg := range s.unsafePrintArgs(call) {
					out = append(out, fmt.Sprintf("%s/%s: %s: %s", dir, file, fd.Name.Name, types.ExprString(arg)))
				}
				return true
			})
		}
	}
	return out
}

type goScan struct {
	fset  *token.FileSet
	info  *types.Info
	files []*ast.File

	sanitisedStores map[string]bool                // field name → every map write sanitised
	funcs           map[types.Object]*ast.FuncDecl // declared functions and methods
}

// unsafePrintArgs returns the arguments of a stdout print that are not
// provably sanitised. A call that is not such a print returns nothing.
func (s *goScan) unsafePrintArgs(call *ast.CallExpr) []ast.Expr {
	sel, ok := call.Fun.(*ast.SelectorExpr)
	if !ok || !printFuncs[sel.Sel.Name] {
		return nil
	}
	if pkg, ok := sel.X.(*ast.Ident); !ok || pkg.Name != "fmt" {
		return nil
	}
	args := call.Args
	if strings.HasPrefix(sel.Sel.Name, "F") {
		if len(args) == 0 || !s.mayBeStdout(args[0]) {
			return nil
		}
		args = args[1:]
	}
	verbs := map[int]byte{}
	if strings.HasSuffix(sel.Sel.Name, "f") {
		if len(args) == 0 {
			return nil
		}
		if tv := s.info.Types[args[0]]; tv.Value != nil && tv.Value.Kind() == constant.String {
			verbs = formatVerbs(constant.StringVal(tv.Value))
		}
		args = args[1:]
	}
	var bad []ast.Expr
	for i, a := range args {
		switch verbs[i] {
		case 'd', 'f', 'g', 'e', 'x', 'X', 'o', 'b', 'c', 't', 'q', 'U':
			continue // cannot carry a raw newline
		case labelVerb:
			continue // a key or marker, chosen by the code; values are what #748 is about
		}
		if !s.safe(a, true) {
			bad = append(bad, a)
		}
	}
	return bad
}

func (s *goScan) mayBeStdout(w ast.Expr) bool {
	switch e := w.(type) {
	case *ast.SelectorExpr:
		if x, ok := e.X.(*ast.Ident); ok && x.Name == "os" {
			return e.Sel.Name == "Stdout"
		}
		if stderrish.MatchString(e.Sel.Name) {
			return false
		}
	case *ast.Ident:
		if stderrish.MatchString(e.Name) {
			return false
		}
	}
	if t := s.info.Types[w].Type; t != nil {
		switch t.String() {
		case "net.Conn", "*strings.Builder", "*bytes.Buffer":
			return false
		}
	}
	return true
}

// safe reports whether e cannot carry an unsanitised newline into stdout.
func (s *goScan) safe(e ast.Expr, followParams bool) bool {
	e = ast.Unparen(e)
	tv := s.info.Types[e]
	if tv.Value != nil {
		return true
	}
	if b, ok := tv.Type.Underlying().(*types.Basic); ok && b.Info()&(types.IsNumeric|types.IsBoolean) != 0 {
		return true
	}
	switch x := e.(type) {
	case *ast.CallExpr:
		if id, ok := x.Fun.(*ast.Ident); ok && sanitisers[id.Name] {
			return true
		}
	case *ast.IndexExpr:
		if sel, ok := x.X.(*ast.SelectorExpr); ok && s.sanitisedStores[sel.Sel.Name] {
			return true
		}
	case *ast.Ident:
		if followParams {
			return s.paramAlwaysSafe(x)
		}
	}
	return false
}

// paramAlwaysSafe follows a parameter one level out: safe when every call to
// its function, anywhere in the runner, passes a safe value in that position.
func (s *goScan) paramAlwaysSafe(id *ast.Ident) bool {
	obj, ok := s.info.Uses[id].(*types.Var)
	if !ok {
		return false
	}
	for fnObj, fd := range s.funcs {
		idx := paramIndex(s.info, fd, obj)
		if idx < 0 {
			continue
		}
		calls := 0
		allSafe := true
		for _, f := range s.files {
			ast.Inspect(f, func(n ast.Node) bool {
				call, ok := n.(*ast.CallExpr)
				if !ok || s.callee(call) != fnObj {
					return true
				}
				calls++
				if idx >= len(call.Args) || !s.safe(call.Args[idx], false) {
					allSafe = false
				}
				return true
			})
		}
		return calls > 0 && allSafe
	}
	return false
}

func paramIndex(info *types.Info, fd *ast.FuncDecl, v *types.Var) int {
	i := 0
	for _, field := range fd.Type.Params.List {
		for _, name := range field.Names {
			if info.Defs[name] == v {
				return i
			}
			i++
		}
		if len(field.Names) == 0 {
			i++
		}
	}
	return -1
}

func (s *goScan) callee(call *ast.CallExpr) types.Object {
	switch f := call.Fun.(type) {
	case *ast.Ident:
		return s.info.Uses[f]
	case *ast.SelectorExpr:
		return s.info.Uses[f.Sel]
	}
	return nil
}

func (s *goScan) indexFuncs() {
	s.funcs = map[types.Object]*ast.FuncDecl{}
	for _, f := range s.files {
		for _, d := range f.Decls {
			if fd, ok := d.(*ast.FuncDecl); ok {
				s.funcs[s.info.Defs[fd.Name]] = fd
			}
		}
	}
}

// findSanitisedStores finds map fields written only with sanitize(...), the
// shape of an emitter that sanitises on set and prints its map later.
func (s *goScan) findSanitisedStores() {
	clean := map[string]bool{}
	dirty := map[string]bool{}
	for _, f := range s.files {
		ast.Inspect(f, func(n ast.Node) bool {
			as, ok := n.(*ast.AssignStmt)
			if !ok {
				return true
			}
			for i, lhs := range as.Lhs {
				ix, ok := lhs.(*ast.IndexExpr)
				if !ok {
					continue
				}
				sel, ok := ix.X.(*ast.SelectorExpr)
				if !ok || i >= len(as.Rhs) {
					continue
				}
				if c, ok := as.Rhs[i].(*ast.CallExpr); ok {
					if id, ok := c.Fun.(*ast.Ident); ok && sanitisers[id.Name] {
						clean[sel.Sel.Name] = true
						continue
					}
				}
				dirty[sel.Sel.Name] = true
			}
			return true
		})
	}
	s.sanitisedStores = map[string]bool{}
	for k := range clean {
		if !dirty[k] {
			s.sanitisedStores[k] = true
		}
	}
}

// labelVerb marks an argument printed in key or marker position.
const labelVerb = 'L'

// formatVerbs maps argument index to verb for a Printf format.
func formatVerbs(format string) map[int]byte {
	out := map[int]byte{}
	arg := 0
	for i := 0; i < len(format); i++ {
		if format[i] != '%' {
			continue
		}
		i++
		for i < len(format) && strings.IndexByte("+-# 0123456789.*", format[i]) >= 0 {
			i++
		}
		if i >= len(format) || format[i] == '%' {
			continue
		}
		verb := format[i]
		// A verb immediately followed by "=" or ":" prints a KEY or a
		// MARKER — a label the runner's code chose — not a value.
		if i+1 < len(format) && (format[i+1] == '=' || format[i+1] == ':') {
			verb = labelVerb
		}
		out[arg] = verb
		arg++
	}
	return out
}

// ------------------------------------------------------------------ C++ ---

var (
	cxxPrintCall = regexp.MustCompile(`\b(?:std::)?f?printf\s*\(`)
	cxxStringVal = regexp.MustCompile(`=%(?:-?\d*)s`)
)

func unsanitisedCxxPrints(t *testing.T, dir string) []string {
	t.Helper()
	var out []string
	for _, pat := range []string{"*.cc", "*.cu", "*.h", "*.cuh"} {
		paths, err := filepath.Glob(filepath.Join(dir, pat))
		if err != nil {
			t.Fatal(err)
		}
		for _, p := range paths {
			if strings.HasSuffix(p, "_test.cc") {
				continue
			}
			src, err := os.ReadFile(p)
			if err != nil {
				t.Fatal(err)
			}
			text := string(src)
			for _, loc := range cxxPrintCall.FindAllStringIndex(text, -1) {
				end := strings.Index(text[loc[1]:], ";")
				if end < 0 {
					continue
				}
				stmt := text[loc[0] : loc[1]+end]
				if strings.HasPrefix(strings.TrimSpace(text[loc[1]:]), "stderr") {
					continue
				}
				if !cxxStringVal.MatchString(stmt) || onlyLiteralArgs(stmt) {
					continue
				}
				if strings.Contains(strings.ToLower(stmt), "sanitiz") {
					continue
				}
				line := strings.Count(text[:loc[0]], "\n") + 1
				out = append(out, fmt.Sprintf("%s:%d: %s", filepath.Base(p), line,
					strings.Join(strings.Fields(stmt), " ")))
			}
		}
	}
	return out
}

// onlyLiteralArgs is true when everything after the format is fixed text: a
// string literal, a kConstant or MACRO, or a ternary (or a chain of them)
// choosing between literals, whatever its conditions name — `x == ns::kOn ?
// "on" : "off"` included. Those cannot carry a newline the source did not put
// there.
var (
	cxxStringLiteral = regexp.MustCompile(`"(?:[^"\\]|\\.)*"`)
	cxxFixedArg      = regexp.MustCompile(`^(?:k[A-Z]\w*|[A-Z][A-Z0-9_]+|(?:[\w.\->()! &|=:]*\?\s*:\s*)+)$`)
)

func onlyLiteralArgs(stmt string) bool {
	open := strings.Index(stmt, "(")
	body := strings.TrimSpace(stmt[open+1:])
	body = strings.TrimSuffix(strings.TrimSpace(body), ")")
	// Drop the leading writer (stdout / out) of an fprintf.
	if i := strings.Index(body, `"`); i > 0 {
		body = body[i:]
	}
	stripped := cxxStringLiteral.ReplaceAllString(body, "")
	for _, arg := range strings.Split(stripped, ",") {
		arg = strings.TrimSpace(arg)
		if arg == "" {
			continue
		}
		if !cxxFixedArg.MatchString(arg) {
			return false
		}
	}
	return true
}

// TestOnlyLiteralArgs pins what the C++ scan treats as fixed text, so that
// widening it to qualified names cannot also let a runtime string through.
func TestOnlyLiteralArgs(t *testing.T) {
	for stmt, want := range map[string]bool{
		`std::printf("mig_mode=%s\n", current == nvmlrt::kMigEnable ? "enabled" : "disabled")`:                 true,
		`std::printf("pulse_sync=%s\n", barrier.enabled ? "group-barrier" : shared ? "shared-clock" : "node")`: true,
		`std::printf("source=%s\n", kSourceName)`:                                                              true,
		`std::printf("throttle_reasons=%s\n", labels.empty() ? "none" : labels.c_str())`:                       false,
		`std::printf("gpu_name=%s\n", d0.name.c_str())`:                                                        false,
		`std::printf("concurrency=%s\n", devices::concurrencyName(conc.mode))`:                                 false,
		`std::printf("x=%s\n", ok ? "a" : ns::other)`:                                                          false,
		`std::printf("x=%s\n", ok ? "a" : flag ? name : "b")`:                                                  false,
	} {
		if got := onlyLiteralArgs(stmt); got != want {
			t.Errorf("onlyLiteralArgs(%s) = %v, want %v", stmt, got, want)
		}
	}
}
