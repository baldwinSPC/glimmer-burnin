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
// The C++ scan is coarser, because it is textual, but it judges each argument:
// it pairs every printf verb with its argument, and any %s in value position
// (after "key=", after a marker's ": ", or quoted mid-sentence) whose argument
// is not fixed text and does not pass through a sanitiser makes the runner a
// violator. The C++ sanitiser is device_fold.h's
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
	found, vetted := map[string]bool{}, map[string]bool{}
	for _, dir := range runnerDirs(t) {
		if dirHasGoSources(t, dir) {
			continue
		}
		lines := unsanitisedCxxPrints(t, dir, vetted)
		if len(lines) > 0 {
			found[dir] = true
			t.Logf("runners/%s prints %d unsanitised string value(s):\n    %s", dir, len(lines),
				strings.Join(lines, "\n    "))
		}
	}
	for key := range cxxVettedFormats {
		if !vetted[key] {
			t.Errorf("cxxVettedFormats lists %q, which no longer occurs: remove it", key)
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

var cxxPrintCall = regexp.MustCompile(`\b(?:std::)?f?printf\s*\(`)

// unsanitisedCxxPrints lists every printf/fprintf to stdout that prints a
// string value which is neither fixed text nor sanitised.
//
// It works per argument: the format is decoded, each verb is paired with its
// argument, and every %s that is not in key or marker-name position must be
// fixed text (a literal, a kConstant or MACRO, a ternary between literals, the
// runner's own `marker`) or pass through a sanitiser. That covers the reason
// after a marker ("GEMM_SWEEP_SKIP: %s") and a value quoted mid-sentence
// (`config_warnings=X="%s" is neither ...`), not only `key=%s`. A statement is
// not excused because some other argument in it is sanitised.
func unsanitisedCxxPrints(t *testing.T, dir string, vetted map[string]bool) []string {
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
				if lineIsComment(text, loc[0]) {
					continue
				}
				args, ok := cxxCallArgs(text[loc[1]:])
				if !ok {
					continue
				}
				if strings.Contains(text[loc[0]:loc[1]], "fprintf") {
					if len(args) == 0 || args[0] != "stdout" && args[0] != "out" {
						continue // stderr, or a buffer: not the runner's stdout
					}
					args = args[1:]
				}
				line := strings.Count(text[:loc[0]], "\n") + 1
				if len(args) > 0 {
					if key := dir + "/" + filepath.Base(p) + ": " + args[0]; cxxVettedFormats[key] {
						vetted[key] = true
						continue
					}
				}
				for _, bad := range unsafeCxxArgs(args) {
					out = append(out, fmt.Sprintf("%s:%d: %s", filepath.Base(p), line, bad))
				}
			}
		}
	}
	return out
}

// lineIsComment is true when the match sits after a // on its own line.
func lineIsComment(text string, at int) bool {
	start := strings.LastIndexByte(text[:at], '\n') + 1
	return strings.Contains(text[start:at], "//")
}

// cxxCallArgs splits a call's argument list at top-level commas. rest starts
// just after the opening parenthesis.
func cxxCallArgs(rest string) ([]string, bool) {
	var args []string
	depth := 0
	start := 0
	for i := 0; i < len(rest); i++ {
		switch c := rest[i]; c {
		case '"', '\'':
			for i++; i < len(rest) && rest[i] != c; i++ {
				if rest[i] == '\\' {
					i++
				}
			}
		case '(', '[', '{':
			depth++
		case ')', ']', '}':
			if depth == 0 {
				args = append(args, strings.TrimSpace(rest[start:i]))
				return args, true
			}
			depth--
		case ',':
			if depth == 0 {
				args = append(args, strings.TrimSpace(rest[start:i]))
				start = i + 1
			}
		}
	}
	return nil, false
}

// A fixed argument cannot carry a newline the source did not put there: a
// kConstant or MACRO, the runner's own marker name, or a ternary (or a chain of
// them) choosing between literals, whatever its conditions name. String
// literals are stripped before the match.
var (
	cxxStringLiteral = regexp.MustCompile(`"(?:[^"\\]|\\.)*"`)
	cxxOnlyLiterals  = regexp.MustCompile(`^(?:\s*"(?:[^"\\]|\\.)*"\s*)+$`)
	cxxFixedArg      = regexp.MustCompile(`^(?:k[A-Z]\w*|[A-Z][A-Z0-9_]+|marker|\w*Marker|(?:[\w.\->()! &|=:]*\?\s*:\s*)+)$`)
	cxxVerb          = regexp.MustCompile(`%[-+ #0]*(\*|\d+)?(?:\.(\*|\d+))?(?:hh|h|ll|l|z|j|t|L)?([a-zA-Z%])`)
	cxxSanitised     = regexp.MustCompile(`(?i)sanitiz`)
	cxxLiteralChoice = regexp.MustCompile(`^[^?"]*\?\s*("(?:[^"\\]|\\.)*")\s*:\s*("(?:[^"\\]|\\.)*")$`)
)

// cxxVettedFormats are computed formats checked by hand, as "runner/file: the
// format argument". Each is a fold printer's lambda whose every call passes a
// literal "%s=%.Nf\n" with a literal key and a double, which the textual scan
// cannot follow through the lambda. An entry that no longer occurs fails, so
// the list cannot outlive the code it vouches for.
var cxxVettedFormats = map[string]bool{
	"gpudirect-storage/gpudirect_storage.cu: fmt": true,
	"vram-pattern/vram_pattern.cu: fmt":           true,
	"vram-pattern-rocm/vram_pattern_rocm.cc: fmt": true,
}

// cxxFixed reports whether one printf argument is fixed text.
func cxxFixed(arg string) bool {
	if cxxOnlyLiterals.MatchString(arg) {
		return true
	}
	return cxxFixedArg.MatchString(strings.TrimSpace(cxxStringLiteral.ReplaceAllString(arg, "")))
}

// unsafeCxxArgs pairs a printf's format with its arguments and returns each
// string argument printed in value position that is not provably safe.
func unsafeCxxArgs(args []string) []string {
	if len(args) == 0 {
		return nil
	}
	if m := cxxLiteralChoice.FindStringSubmatch(args[0]); m != nil {
		// A format chosen between two literals: each must be safe on its own.
		var bad []string
		for _, alt := range m[1:] {
			bad = append(bad, unsafeCxxArgs(append([]string{alt}, args[1:]...))...)
		}
		return bad
	}
	if !cxxOnlyLiterals.MatchString(args[0]) {
		// A computed format: nothing can be said about what it prints.
		if len(args) > 1 && !cxxSanitised.MatchString(strings.Join(args[1:], ",")) {
			return []string{"a non-literal format " + args[0]}
		}
		return nil
	}
	var format strings.Builder
	for _, lit := range cxxStringLiteral.FindAllString(args[0], -1) {
		format.WriteString(lit[1 : len(lit)-1])
	}
	f := format.String()
	var bad []string
	next := 1
	labelEnd := -1 // where the last key-position verb ended
	for _, m := range cxxVerb.FindAllStringSubmatchIndex(f, -1) {
		verb := f[m[6]:m[7]]
		if verb == "%" {
			continue
		}
		// A '*' width or precision consumes an argument of its own.
		for _, g := range [][2]int{{m[2], m[3]}, {m[4], m[5]}} {
			if g[0] >= 0 && f[g[0]:g[1]] == "*" {
				next++
			}
		}
		arg := ""
		if next < len(args) {
			arg = args[next]
		}
		next++
		if verb != "s" {
			continue
		}
		// Key or marker-name position: a label the runner chose. That is a %s
		// followed by "=", ":", "_", another verb or the n/a sentinel (a key
		// prefix such as "elapsed_s=" composed with its value), or one that
		// continues a label directly (markerPrefix then "_SKIP").
		end := m[1]
		if end < len(f) && strings.IndexByte("=:_%", f[end]) >= 0 ||
			strings.HasPrefix(f[end:], "n/a") || m[0] == labelEnd {
			labelEnd = m[1]
			continue
		}
		if cxxFixed(arg) || cxxSanitised.MatchString(arg) {
			continue
		}
		bad = append(bad, fmt.Sprintf("%%s printed from %s (format %q)", arg, f))
	}
	return bad
}

// The scan itself, on statements written to exercise each rule. A rule that
// stops recognising an unsafe print would otherwise pass every runner.
func TestCxxSanitiserScanJudgesEachArgument(t *testing.T) {
	cases := []struct {
		call   string // the text after "printf("
		unsafe int
	}{
		{`"gpu_name=%s\n", d0.name.c_str());`, 1},
		{`"gpu_name=%s\ngfx_target=%s\n", props.name, props.gcnArchName);`, 2},
		{`"MEMORY_BW_SKIP: %s\n", why.c_str());`, 1},
		{`"MEMORY_BW_SKIP: %s\n", burnin::devices::sanitizeValue(why).c_str());`, 0},
		{`"%s: %s\n", marker, reasons.c_str());`, 1},
		{`"%s: %s\n", marker, sanitizeValue(reasons).c_str());`, 0},
		{`"%s\n", marker);`, 0},
		{`"%s%s: %s\n", k.markerPrefix, suffix, sanitizeValue(reason).c_str());`, 0},
		{`"POWER_SWING_%s: %s\n", suffix, reason.c_str());`, 1},
		{`"fault: device %d: %s; the soak stops\n", d, what.c_str());`, 1},
		{`"%s%.2f\n", k.elapsed, s);`, 0},
		{`"%sn/a\n", k.throttle);`, 0},
		{`"mig_mode=%s\n", current == nvmlrt::kMigEnable ? "enabled" : "disabled");`, 0},
		{`"pulse_sync=%s\n", barrier.enabled ? "group-barrier" : shared ? "shared-clock" : "node");`, 0},
		{`"throttle_reasons=%s\n", labels.empty() ? "none" : labels.c_str());`, 1},
		{`"x=%s\n", ok ? "a" : ns::other);`, 1},
		{`"x=%s\n", ok ? "a" : flag ? name : "b");`, 1},
		{`"built_cuda_arch=%s\n", kBuiltArch);`, 0},
		{`"nvbandwidth_ref=%s\n", NVBANDWIDTH_REF);`, 0},
		{`"concurrency=%s\n", devices::concurrencyName(conc.mode));`, 1},
		{`"device_count=%zu\nname=%.*s\n", n, len, buf);`, 1},
		{"\n    \"config_warnings=X=\\\"%s\\\" is neither\"\n    \" all\\n\",\n    concEnv);", 1},
		{`"%s=%s\n", key, sanitizeValue(value).c_str());`, 0},
		// One sanitised argument does not excuse another in the same call.
		{`"a=%s\nb=%s\n", sanitizeValue(x).c_str(), y.c_str());`, 1},
		{`fmt, value);`, 1},
		{`fmt, sanitizeValue(value).c_str());`, 0},
	}
	for _, c := range cases {
		args, ok := cxxCallArgs(c.call)
		if !ok {
			t.Errorf("could not split %q", c.call)
			continue
		}
		if got := unsafeCxxArgs(args); len(got) != c.unsafe {
			t.Errorf("printf(%s: %d unsafe argument(s) %v, want %d", c.call, len(got), got, c.unsafe)
		}
	}
}
