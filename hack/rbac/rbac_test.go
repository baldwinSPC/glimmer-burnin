// Package rbac derives the operator's API calls from its source and holds the
// generated ClusterRole to exactly that set.
package rbac

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"go/ast"
	"go/importer"
	"go/parser"
	"go/token"
	"go/types"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	rbacv1 "k8s.io/api/rbac/v1"
	utilyaml "k8s.io/apimachinery/pkg/util/yaml"
)

// The ClusterRole grants exactly what the operator's code calls — no verb
// nobody uses, and nothing the code needs left out.
//
// The kubebuilder markers are hand-written, and a marker is a claim. Before this
// test the role granted `patch` on six resources the operator never patches,
// and get/list/watch/delete on Services it only ever creates, because a
// marker is easy to copy and nothing ever asked whether a verb was still used.
// Unused reach is the cheap part of an RBAC grant to remove and the expensive
// part to have: it is what a stolen token gets to use.
//
// So the set is DERIVED, not transcribed. Every package linked into the
// operator binary is type-checked, and each call through the controller-runtime
// client, the builder, the owner-reference helpers, the event recorder and the
// pod-log clientset is turned into the (group, resource, verb) the apiserver
// will authorise it as. The rules:
//
//   - Get/List through the manager's CACHED client also need list+watch, which
//     is what the informer behind the cache issues. A type in the manager's
//     Cache.DisableFor, or a read through a client.Reader (the uncached
//     APIReader), needs only the verb it issues.
//   - For/Owns/Watches start an informer: list+watch.
//   - Status().Update is `update` on <resource>/status.
//   - SetControllerReference and NewControllerRef set blockOwnerDeletion,
//     which the OwnerReferencesPermissionEnforcement admission plugin
//     authorises as `update` on the OWNER's /finalizers.
//   - The legacy event recorder creates and patches core/v1 events.
//
// The envtest RBAC suite is the runtime half: it drives real reconciles through
// the shipped service account, so a verb this derivation misses fails there.

const module = "github.com/baldwinSPC/glimmer-burnin"

// operatorMain is the binary whose RBAC config/rbac describes. cmd/burnin is
// the CLI, which runs as its user and is not bound by this role.
const operatorMain = module + "/cmd"

func TestTheClusterRoleGrantsExactlyWhatTheCodeCalls(t *testing.T) {
	derived, problems := derive(t)
	for _, p := range problems {
		t.Errorf("cannot derive a verb: %s", p)
	}
	if len(derived) < 10 {
		t.Fatalf("derived only %d permissions; this audit is not reading the operator", len(derived))
	}

	granted := grantedByRole(t, filepath.Join(repoRoot(t), "config", "rbac", "role.yaml"))

	// Permissions the code uses only behind an install-time opt-in. The
	// generated role must NOT grant them; the chart file named grants them
	// when the opt-in is set, and the operator refuses the feature without it.
	optional := map[string]string{
		perm("", "pods/eviction", "create"): "deploy/charts/glimmer-burnin/rbac/eviction-rules.yaml",
	}
	for p, file := range optional {
		if _, used := derived[p]; !used {
			t.Errorf("%s is listed as an opt-in permission, but no operator code issues it; remove it and %s", p, file)
		}
		if granted[p] {
			t.Errorf("config/rbac/role.yaml grants %s, which is opt-in (granted by %s only); remove its kubebuilder marker", p, file)
		}
		inFile := grantedByRules(t, filepath.Join(repoRoot(t), file))
		if !inFile[p] {
			t.Errorf("%s does not grant %s", file, p)
		}
		for q := range inFile {
			if _, isOptional := optional[q]; !isOptional {
				t.Errorf("%s grants %s, which is not an opt-in permission", file, q)
			}
		}
		delete(derived, p)
	}

	var unused, missing []string
	for p := range granted {
		if _, ok := derived[p]; !ok {
			unused = append(unused, p)
		}
	}
	for p, why := range derived {
		if !granted[p] {
			missing = append(missing, fmt.Sprintf("%s (%v)", p, why))
		}
	}
	sort.Strings(unused)
	sort.Strings(missing)
	if len(unused) > 0 {
		t.Errorf("config/rbac/role.yaml grants verbs no operator code issues — remove them from the "+
			"kubebuilder markers and run `make manifests`:\n  %s", strings.Join(unused, "\n  "))
	}
	if len(missing) > 0 {
		t.Errorf("operator code issues calls config/rbac/role.yaml does not grant — add a kubebuilder "+
			"marker beside the call and run `make manifests`:\n  %s", strings.Join(missing, "\n  "))
	}
}

// perm is "group/resource:verb", with the core group written as "core".
func perm(group, resource, verb string) string {
	if group == "" {
		group = "core"
	}
	return group + "/" + resource + ":" + verb
}

func grantedByRole(t *testing.T, path string) map[string]bool {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var role rbacv1.ClusterRole
	if err := utilyaml.NewYAMLOrJSONDecoder(bytes.NewReader(data), 4096).Decode(&role); err != nil {
		t.Fatalf("decode %s: %v", path, err)
	}
	return permsOf(t, role.Rules)
}

// grantedByRules reads a bare list of rules, the form the chart's rbac/*.yaml
// files take.
func grantedByRules(t *testing.T, path string) map[string]bool {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var rules []rbacv1.PolicyRule
	if err := utilyaml.NewYAMLOrJSONDecoder(bytes.NewReader(data), 4096).Decode(&rules); err != nil {
		t.Fatalf("decode %s: %v", path, err)
	}
	return permsOf(t, rules)
}

func permsOf(t *testing.T, rules []rbacv1.PolicyRule) map[string]bool {
	t.Helper()
	out := map[string]bool{}
	for _, r := range rules {
		if len(r.ResourceNames) > 0 || len(r.NonResourceURLs) > 0 {
			t.Fatalf("rule %+v uses resourceNames or nonResourceURLs, which this audit does not model", r)
		}
		for _, g := range r.APIGroups {
			for _, res := range r.Resources {
				for _, v := range r.Verbs {
					if g == "*" || res == "*" || v == "*" {
						t.Errorf("wildcard rule %+v — the operator's grant is enumerated, never a wildcard", r)
					}
					out[perm(g, res, v)] = true
				}
			}
		}
	}
	return out
}

func repoRoot(t *testing.T) string {
	t.Helper()
	root, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	return root
}

type listedPackage struct {
	ImportPath string
	Dir        string
	GoFiles    []string
	CgoFiles   []string
	Export     string
	Standard   bool
}

// loadExports lists the operator's dependency graph with compiled export data,
// so its own packages can be type-checked against the real types of
// controller-runtime and client-go with nothing beyond the standard library.
func loadExports(t *testing.T) (map[string]string, []listedPackage) {
	t.Helper()
	cmd := exec.Command("go", "list", "-export", "-deps", "-json", operatorMain)
	cmd.Dir = repoRoot(t)
	// The manager is built CGO_ENABLED=0 (Dockerfile), so this lists the graph
	// that binary links. With cgo on, pkg/nvml's dlopen loader (the node
	// agent's, #647) would be listed instead of its stub, and this audit cannot
	// type-check cgo from source.
	cmd.Env = append(os.Environ(), "CGO_ENABLED=0")
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("go list -export -deps %s: %v\n%s", operatorMain, err, stderr.String())
	}
	exports := map[string]string{}
	var own []listedPackage
	dec := json.NewDecoder(bytes.NewReader(out))
	for {
		var p listedPackage
		if err := dec.Decode(&p); errors.Is(err, io.EOF) {
			break
		} else if err != nil {
			t.Fatalf("decode go list output: %v", err)
		}
		exports[p.ImportPath] = p.Export
		if p.ImportPath == module || strings.HasPrefix(p.ImportPath, module+"/") {
			own = append(own, p)
		}
	}
	return exports, own
}

// call sites this audit understands. Anything else that reaches the apiserver
// would be a new kind of call, and the envtest RBAC suite is what catches it.
const (
	clientPkg     = "sigs.k8s.io/controller-runtime/pkg/client"
	builderPkg    = "sigs.k8s.io/controller-runtime/pkg/builder"
	ctrlutilPkg   = "sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	metav1Pkg     = "k8s.io/apimachinery/pkg/apis/meta/v1"
	typedCorePkg  = "k8s.io/client-go/kubernetes/typed/core/v1"
	ownAPIPkg     = module + "/api/v1alpha1"
	ownAPIGroup   = "burnin.glimmer.ai"
	coreAPIPkg    = "k8s.io/api/core/v1"
	k8sAPIPrefix  = "k8s.io/api/"
	readerType    = clientPkg + ".Reader"
	cacheOptsType = clientPkg + ".CacheOptions"
)

type site struct {
	pkg  *types.Package
	info *types.Info
	fset *token.FileSet
}

func derive(t *testing.T) (map[string][]string, []string) {
	t.Helper()
	exports, own := loadExports(t)
	fset := token.NewFileSet()
	imp := importer.ForCompiler(fset, "gc", func(path string) (io.ReadCloser, error) {
		f, ok := exports[path]
		if !ok || f == "" {
			return nil, fmt.Errorf("no export data for %q", path)
		}
		return os.Open(f)
	})

	var sites []site
	var files [][]*ast.File
	for _, p := range own {
		if len(p.CgoFiles) > 0 {
			t.Fatalf("%s uses cgo, which this audit cannot type-check from source", p.ImportPath)
		}
		var parsed []*ast.File
		for _, name := range p.GoFiles {
			f, err := parser.ParseFile(fset, filepath.Join(p.Dir, name), nil, parser.SkipObjectResolution)
			if err != nil {
				t.Fatal(err)
			}
			parsed = append(parsed, f)
		}
		info := &types.Info{
			Types:      map[ast.Expr]types.TypeAndValue{},
			Uses:       map[*ast.Ident]types.Object{},
			Selections: map[*ast.SelectorExpr]*types.Selection{},
		}
		conf := types.Config{Importer: imp.(types.ImporterFrom)}
		pkg, err := conf.Check(p.ImportPath, fset, parsed, info)
		if err != nil {
			t.Fatalf("type-check %s: %v", p.ImportPath, err)
		}
		sites = append(sites, site{pkg: pkg, info: info, fset: fset})
		files = append(files, parsed)
	}

	// Pass 1: which types bypass the cache. A read of one of these through the
	// cached client is a plain GET, not an informer.
	uncachedTypes := map[string]bool{}
	for i, s := range sites {
		for _, f := range files[i] {
			ast.Inspect(f, func(n ast.Node) bool {
				lit, ok := n.(*ast.CompositeLit)
				if !ok || typeString(s.info.TypeOf(lit)) != cacheOptsType {
					return true
				}
				for _, el := range lit.Elts {
					kv, ok := el.(*ast.KeyValueExpr)
					if !ok {
						continue
					}
					if id, ok := kv.Key.(*ast.Ident); !ok || id.Name != "DisableFor" {
						continue
					}
					list, ok := kv.Value.(*ast.CompositeLit)
					if id, isIdent := kv.Value.(*ast.Ident); isIdent {
						// DisableFor: uncached, where `uncached := []client.Object{...}`.
						// Only the declaring literal counts: an append is
						// conditional (--cache-owned-only), and a type that is
						// SOMETIMES cached needs list+watch.
						list, ok = declaringLiteral(f, s.info, id), declaringLiteral(f, s.info, id) != nil
					}
					if ok {
						for _, o := range list.Elts {
							uncachedTypes[typeString(deref(s.info.TypeOf(o)))] = true
						}
					}
				}
				return true
			})
		}
	}

	derived := map[string][]string{}
	var problems []string
	add := func(pos token.Position, group, resource string, verbs ...string) {
		where := fmt.Sprintf("%s:%d", filepath.Base(pos.Filename), pos.Line)
		for _, v := range verbs {
			k := perm(group, resource, v)
			derived[k] = append(derived[k], where)
		}
	}

	for i, s := range sites {
		for _, f := range files[i] {
			ast.Inspect(f, func(n ast.Node) bool {
				call, ok := n.(*ast.CallExpr)
				if !ok {
					return true
				}
				sel, ok := call.Fun.(*ast.SelectorExpr)
				if !ok {
					return true
				}
				fn, ok := s.info.Uses[sel.Sel].(*types.Func)
				if !ok || fn.Pkg() == nil {
					return true
				}
				pos := s.fset.Position(call.Pos())
				resourceOf := func(arg int) (string, string, bool) {
					if arg >= len(call.Args) {
						problems = append(problems, fmt.Sprintf("%s: %s has no argument %d", pos, fn.FullName(), arg))
						return "", "", false
					}
					g, r, err := resourceFor(deref(s.info.TypeOf(call.Args[arg])))
					if err != nil {
						if mg, mr, found := metadataResource(f, s.info, call.Args[arg]); found {
							return mg, mr, true
						}
						problems = append(problems, fmt.Sprintf("%s: %s: %v", pos, fn.FullName(), err))
						return "", "", false
					}
					return g, r, true
				}

				recvName := ""
				if sig, ok := fn.Type().(*types.Signature); ok && sig.Recv() != nil {
					recvName = typeString(deref(sig.Recv().Type()))
				}

				switch {
				// ── the controller-runtime client ──
				case fn.Pkg().Path() == clientPkg && recvName == clientPkg+".Reader" && (fn.Name() == "Get" || fn.Name() == "List"):
					arg := 1
					if fn.Name() == "Get" {
						arg = 2
					}
					g, r, ok := resourceOf(arg)
					if !ok {
						return true
					}
					verb := strings.ToLower(fn.Name())
					add(pos, g, r, verb)
					objType := typeString(deref(s.info.TypeOf(call.Args[arg])))
					cached := typeString(s.info.TypeOf(sel.X)) != readerType &&
						!uncachedTypes[strings.TrimSuffix(objType, "List")]
					if cached {
						add(pos, g, r, "list", "watch")
					}
				case fn.Pkg().Path() == clientPkg && recvName == clientPkg+".Writer":
					g, r, ok := resourceOf(1)
					if !ok {
						return true
					}
					verb := map[string]string{
						"Create": "create", "Update": "update", "Patch": "patch",
						"Delete": "delete", "DeleteAllOf": "deletecollection", "Apply": "patch",
					}[fn.Name()]
					if verb == "" {
						problems = append(problems, fmt.Sprintf("%s: unmodelled client.Writer method %s", pos, fn.Name()))
						return true
					}
					add(pos, g, r, verb)
				case fn.Pkg().Path() == clientPkg && recvName == clientPkg+".SubResourceWriter":
					if inner, ok := sel.X.(*ast.SelectorExpr); ok && inner.Sel.Name == "SubResourceWriter" {
						// A decorator passing a write through to the writer it
						// embeds (summary.go). The write is attributed where the
						// decorator is called, as r.Status().<Verb>.
						return true
					}
					sub := subresourceOf(sel.X)
					if sub == "" {
						problems = append(problems, fmt.Sprintf("%s: cannot tell which subresource %s writes", pos, fn.Name()))
						return true
					}
					g, r, ok := resourceOf(1)
					if !ok {
						return true
					}
					add(pos, g, r+"/"+sub, strings.ToLower(fn.Name()))

				// ── informers ──
				case fn.Pkg().Path() == builderPkg && (fn.Name() == "For" || fn.Name() == "Owns" || fn.Name() == "Watches"):
					if g, r, ok := resourceOf(0); ok {
						add(pos, g, r, "list", "watch")
					}

				// ── blockOwnerDeletion ──
				case fn.Pkg().Path() == ctrlutilPkg && fn.Name() == "SetControllerReference",
					fn.Pkg().Path() == ctrlutilPkg && fn.Name() == "SetOwnerReference",
					fn.Pkg().Path() == metav1Pkg && fn.Name() == "NewControllerRef":
					if g, r, ok := resourceOf(0); ok {
						add(pos, g, r+"/finalizers", "update")
					}

				// ── events ──
				case fn.Name() == "GetEventRecorderFor" && strings.HasPrefix(fn.Pkg().Path(), "sigs.k8s.io/controller-runtime/"):
					add(pos, "", "events", "create", "patch")

				// ── pod logs ──
				case fn.Pkg().Path() == typedCorePkg && fn.Name() == "GetLogs":
					add(pos, "", "pods/log", "get")
				}
				return true
			})
		}
	}
	return derived, problems
}

func subresourceOf(x ast.Expr) string {
	call, ok := x.(*ast.CallExpr)
	if !ok {
		return ""
	}
	sel, ok := call.Fun.(*ast.SelectorExpr)
	if !ok {
		return ""
	}
	if sel.Sel.Name == "Status" {
		return "status"
	}
	if sel.Sel.Name == "SubResource" && len(call.Args) == 1 {
		if lit, ok := call.Args[0].(*ast.BasicLit); ok && lit.Kind == token.STRING {
			return strings.Trim(lit.Value, "`\"")
		}
	}
	return ""
}

// declaringLiteral finds the composite literal that declares id in file f
// (`id := []T{...}` or `var id = []T{...}`), or nil.
func declaringLiteral(f *ast.File, info *types.Info, id *ast.Ident) *ast.CompositeLit {
	target := info.Uses[id]
	var found *ast.CompositeLit
	ast.Inspect(f, func(n ast.Node) bool {
		as, ok := n.(*ast.AssignStmt)
		if !ok || as.Tok != token.DEFINE || len(as.Lhs) != len(as.Rhs) {
			return found == nil
		}
		for i, l := range as.Lhs {
			lid, ok := l.(*ast.Ident)
			if !ok || lid.Name != id.Name || (target != nil && info.Defs[lid] != nil && info.Defs[lid] != target) {
				continue
			}
			if lit, ok := as.Rhs[i].(*ast.CompositeLit); ok {
				found = lit
			}
		}
		return found == nil
	})
	return found
}

// metadataResource resolves a metav1.PartialObjectMetadata(List) argument to
// the resource its SetGroupVersionKind names in the same file:
// `x.SetGroupVersionKind(corev1.SchemeGroupVersion.WithKind("NodeList"))`.
func metadataResource(f *ast.File, info *types.Info, arg ast.Expr) (string, string, bool) {
	if u, ok := arg.(*ast.UnaryExpr); ok {
		arg = u.X
	}
	id, ok := arg.(*ast.Ident)
	if !ok || !strings.HasPrefix(typeString(deref(info.TypeOf(id))), metav1Pkg+".PartialObjectMetadata") {
		return "", "", false
	}
	var g, r string
	var found bool
	ast.Inspect(f, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok || found {
			return !found
		}
		sel, ok := call.Fun.(*ast.SelectorExpr)
		if !ok || sel.Sel.Name != "SetGroupVersionKind" || len(call.Args) != 1 {
			return true
		}
		if x, ok := sel.X.(*ast.Ident); !ok || x.Name != id.Name {
			return true
		}
		withKind, ok := call.Args[0].(*ast.CallExpr)
		if !ok || len(withKind.Args) != 1 {
			return true
		}
		kindLit, ok := withKind.Args[0].(*ast.BasicLit)
		wsel, ok2 := withKind.Fun.(*ast.SelectorExpr)
		if !ok || !ok2 {
			return true
		}
		gvSel, ok := wsel.X.(*ast.SelectorExpr)
		if !ok {
			return true
		}
		pkgID, ok := gvSel.X.(*ast.Ident)
		if !ok {
			return true
		}
		pkgName, ok := info.Uses[pkgID].(*types.PkgName)
		if !ok {
			return true
		}
		kind := strings.TrimSuffix(strings.Trim(kindLit.Value, "\""), "List")
		obj := pkgName.Imported().Scope().Lookup(kind)
		if obj == nil {
			return true
		}
		var err error
		g, r, err = resourceFor(obj.Type())
		found = err == nil
		return !found
	})
	return g, r, found
}

func deref(t types.Type) types.Type {
	if p, ok := t.(*types.Pointer); ok {
		return p.Elem()
	}
	return t
}

func typeString(t types.Type) string {
	if t == nil {
		return ""
	}
	if a, ok := t.(*types.Alias); ok {
		t = types.Unalias(a)
	}
	if n, ok := t.(*types.Named); ok && n.Obj().Pkg() != nil {
		return n.Obj().Pkg().Path() + "." + n.Obj().Name()
	}
	return t.String()
}

// resourceFor maps a Go API type to its (group, resource). Only concrete
// types are accepted: a call through client.Object could touch anything, and
// the audit must not guess.
// irregularPlurals are the kinds whose resource is not lower(kind)+"s".
var irregularPlurals = map[string]string{
	"BurnInPolicy":  "burninpolicies",
	"NetworkPolicy": "networkpolicies",
}

func resourceFor(t types.Type) (string, string, error) {
	n, ok := types.Unalias(t).(*types.Named)
	if !ok || n.Obj().Pkg() == nil {
		return "", "", fmt.Errorf("argument of type %s is not a concrete API type", t)
	}
	if _, isIface := n.Underlying().(*types.Interface); isIface {
		return "", "", fmt.Errorf("argument of interface type %s could be any resource", typeString(n))
	}
	path, name := n.Obj().Pkg().Path(), strings.TrimSuffix(n.Obj().Name(), "List")
	var group string
	switch {
	case path == ownAPIPkg:
		group = ownAPIGroup
	case path == coreAPIPkg:
		group = ""
	case strings.HasPrefix(path, k8sAPIPrefix):
		// k8s.io/api/<group>/<version>; only the short groups are used here.
		group = strings.Split(strings.TrimPrefix(path, k8sAPIPrefix), "/")[0] + ".k8s.io"
	default:
		return "", "", fmt.Errorf("%s is not a type from an API package this audit knows", typeString(n))
	}
	lower := strings.ToLower(name)
	if plural, ok := irregularPlurals[name]; ok {
		return group, plural, nil
	}
	if strings.HasSuffix(lower, "s") || strings.HasSuffix(lower, "y") {
		return "", "", fmt.Errorf("%s has an irregular plural; add it to resourceFor", name)
	}
	return group, lower + "s", nil
}
