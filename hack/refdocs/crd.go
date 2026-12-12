// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package main

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

// The CRD reference is read from the Go types in api/ and the kubebuilder
// markers on them: the same input controller-gen compiles into config/crd. It
// is NOT read from config/crd, so it cannot silently describe a stale manifest;
// the CRD drift check holds the manifests to the same types.

const modulePath = "github.com/baldwinSPC/glimmer-burnin"

// apiVersions are the served versions, in the order the reference lists them.
var apiVersions = []string{"v1alpha1", "v1beta1"}

// goPkg is one parsed package of this module.
type goPkg struct {
	name    string
	types   map[string]*typeDecl
	markers []string // package-level markers, from the package doc comments
}

// typeDecl is one named type, with its doc comment and every marker above it.
type typeDecl struct {
	name    string
	pkg     *goPkg
	file    *ast.File
	spec    *ast.TypeSpec
	doc     string
	markers []string
}

// universe is the set of this module's packages the API reaches, by import path.
type universe map[string]*goPkg

func loadUniverse(root string) (universe, error) {
	u := universe{}
	for _, rel := range []string{"api/v1alpha1", "api/v1beta1", "pkg/contract"} {
		p, err := loadPkg(filepath.Join(root, rel))
		if err != nil {
			return nil, err
		}
		u[modulePath+"/"+rel] = p
	}
	return u, nil
}

func loadPkg(dir string) (*goPkg, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	fset := token.NewFileSet()
	p := &goPkg{types: map[string]*typeDecl{}}
	var names []string
	for _, e := range entries {
		n := e.Name()
		if e.IsDir() || !strings.HasSuffix(n, ".go") || strings.HasSuffix(n, "_test.go") || strings.HasPrefix(n, "zz_generated") {
			continue
		}
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		f, err := parser.ParseFile(fset, filepath.Join(dir, n), nil, parser.ParseComments)
		if err != nil {
			return nil, err
		}
		p.name = f.Name.Name
		if f.Doc != nil {
			_, m := splitDoc(f.Doc)
			p.markers = append(p.markers, m...)
		}
		prevEnd := f.Name.End()
		for _, d := range f.Decls {
			gd, ok := d.(*ast.GenDecl)
			if !ok || gd.Tok != token.TYPE {
				prevEnd = d.End()
				continue
			}
			// Markers may sit in a comment group of their own, separated from
			// the doc comment by a blank line — controller-gen reads both.
			outer := markersBetween(f, prevEnd, gd.Pos())
			for _, s := range gd.Specs {
				ts := s.(*ast.TypeSpec)
				group := ts.Doc
				if group == nil && len(gd.Specs) == 1 {
					group = gd.Doc
				}
				doc, m := splitDoc(group)
				if len(gd.Specs) == 1 {
					m = append(append([]string(nil), outer...), m...)
				}
				p.types[ts.Name.Name] = &typeDecl{name: ts.Name.Name, pkg: p, file: f, spec: ts, doc: doc, markers: dedupe(m)}
			}
			prevEnd = gd.End()
		}
	}
	return p, nil
}

// markersBetween collects every marker line in the comment groups of f lying
// wholly between lo and hi.
func markersBetween(f *ast.File, lo, hi token.Pos) []string {
	var out []string
	for _, g := range f.Comments {
		if g.Pos() > lo && g.End() < hi {
			_, m := splitDoc(g)
			out = append(out, m...)
		}
	}
	return out
}

// splitDoc separates a comment group into prose and marker lines.
func splitDoc(g *ast.CommentGroup) (string, []string) {
	if g == nil {
		return "", nil
	}
	var prose, markers []string
	for _, line := range strings.Split(g.Text(), "\n") {
		t := strings.TrimSpace(line)
		if strings.HasPrefix(t, "+") {
			markers = append(markers, t[1:])
			continue
		}
		prose = append(prose, line)
	}
	return strings.TrimSpace(strings.Join(prose, "\n")), markers
}

func dedupe(in []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, s := range in {
		if !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	return out
}

// marker returns the value of the first marker named key ("" and false if absent).
func marker(markers []string, key string) (string, bool) {
	for _, m := range markers {
		if m == key {
			return "", true
		}
		if v, ok := strings.CutPrefix(m, key+"="); ok {
			return v, true
		}
		if v, ok := strings.CutPrefix(m, key+":"); ok {
			return v, true
		}
	}
	return "", false
}

// typeRef is a resolved field type: either a link to a documented type, or
// text for a builtin or an external (Kubernetes) type.
type typeRef struct {
	prefix string    // "[]", "map[string]" ...
	decl   *typeDecl // the documented type, after following aliases
	name   string    // the name the API uses for it
	text   string    // builtin or external type, when decl is nil
}

// resolve follows a type expression, seen from file f of package p, to what a
// reader of the API needs: the named type it reaches, through any aliases.
func (u universe) resolve(p *goPkg, f *ast.File, e ast.Expr) typeRef {
	switch t := e.(type) {
	case *ast.StarExpr:
		return u.resolve(p, f, t.X)
	case *ast.ArrayType:
		if id, ok := t.Elt.(*ast.Ident); ok && id.Name == "byte" {
			return typeRef{text: "string (base64)"}
		}
		r := u.resolve(p, f, t.Elt)
		r.prefix = "[]" + r.prefix
		return r
	case *ast.MapType:
		r := u.resolve(p, f, t.Value)
		r.prefix = "map[" + exprString(t.Key) + "]" + r.prefix
		return r
	case *ast.Ident:
		if d, ok := p.types[t.Name]; ok {
			return u.follow(d, t.Name)
		}
		return typeRef{text: t.Name}
	case *ast.SelectorExpr:
		x, _ := t.X.(*ast.Ident)
		path := importPath(f, x.Name)
		if q, ok := u[path]; ok {
			if d, ok := q.types[t.Sel.Name]; ok {
				return u.follow(d, t.Sel.Name)
			}
		}
		return typeRef{text: x.Name + "." + t.Sel.Name}
	case *ast.StructType:
		return typeRef{text: "object"}
	case *ast.InterfaceType:
		return typeRef{text: "any"}
	}
	return typeRef{text: exprString(e)}
}

// follow resolves an alias declaration to the type it names, keeping the name
// the API uses.
func (u universe) follow(d *typeDecl, name string) typeRef {
	if d.spec.Assign.IsValid() {
		r := u.resolve(d.pkg, d.file, d.spec.Type)
		if r.decl != nil {
			r.name = name
		}
		return r
	}
	return typeRef{decl: d, name: name}
}

func importPath(f *ast.File, alias string) string {
	for _, imp := range f.Imports {
		path, _ := strconv.Unquote(imp.Path.Value)
		name := filepath.Base(path)
		if imp.Name != nil {
			name = imp.Name.Name
		}
		if name == alias {
			return path
		}
	}
	return ""
}

func exprString(e ast.Expr) string {
	switch t := e.(type) {
	case *ast.Ident:
		return t.Name
	case *ast.SelectorExpr:
		return exprString(t.X) + "." + t.Sel.Name
	case *ast.StarExpr:
		return exprString(t.X)
	case *ast.ArrayType:
		return "[]" + exprString(t.Elt)
	case *ast.MapType:
		return "map[" + exprString(t.Key) + "]" + exprString(t.Value)
	}
	return fmt.Sprintf("%T", e)
}

// field is one row of a type's field table.
type field struct {
	json     string
	ref      typeRef
	doc      string
	markers  []string
	required bool
}

// fields flattens a struct's fields as they appear in JSON, inlining embedded
// structs the way encoding/json and controller-gen do.
func (u universe) fields(d *typeDecl) []field {
	st, ok := d.spec.Type.(*ast.StructType)
	if !ok {
		return nil
	}
	pkgOptional := hasKey(d.pkg.markers, "kubebuilder:validation:Optional")
	var out []field
	prevEnd := st.Fields.Opening
	for _, fl := range st.Fields.List {
		tag := ""
		if fl.Tag != nil {
			raw, _ := strconv.Unquote(fl.Tag.Value)
			tag = reflect.StructTag(raw).Get("json")
		}
		doc, m := splitDoc(fl.Doc)
		if fl.Doc != nil {
			m = append(markersBetween(d.file, prevEnd, fl.Doc.Pos()), m...)
		}
		prevEnd = fl.End()
		name, opts, _ := strings.Cut(tag, ",")
		if name == "-" {
			continue
		}
		ref := u.resolve(d.pkg, d.file, fl.Type)
		if len(fl.Names) == 0 && (name == "" || strings.Contains(opts, "inline")) {
			if ref.decl != nil && ref.prefix == "" {
				out = append(out, u.fields(ref.decl)...)
				continue
			}
			if ref.text == "metav1.TypeMeta" {
				out = append(out,
					field{json: "apiVersion", ref: typeRef{text: "string"}, doc: "The API version of this object, `group/version`."},
					field{json: "kind", ref: typeRef{text: "string"}, doc: "The kind of this object."})
				continue
			}
		}
		if name == "" && len(fl.Names) > 0 {
			name = fl.Names[0].Name
		}
		optional := pkgOptional || strings.Contains(opts, "omitempty") || strings.Contains(opts, "omitzero") ||
			hasKey(m, "optional") || hasKey(m, "kubebuilder:validation:Optional")
		if hasKey(m, "kubebuilder:validation:Required") || hasKey(m, "required") {
			optional = false
		}
		if ref.text == "metav1.ObjectMeta" || ref.text == "metav1.ListMeta" {
			doc = "Standard object metadata."
		}
		out = append(out, field{json: name, ref: ref, doc: doc, markers: m, required: !optional})
	}
	return out
}

func hasKey(markers []string, key string) bool {
	_, ok := marker(markers, key)
	return ok
}

// rootKind is one CRD kind at one version.
type rootKind struct {
	version string
	decl    *typeDecl
}

func (u universe) roots(version string) []rootKind {
	p := u[modulePath+"/api/"+version]
	var out []rootKind
	for name, d := range p.types {
		if hasKey(d.markers, "kubebuilder:object:root=true") || hasMarkerValue(d.markers, "kubebuilder:object:root", "true") {
			if strings.HasSuffix(name, "List") {
				continue
			}
			out = append(out, rootKind{version: version, decl: d})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].decl.name < out[j].decl.name })
	return out
}

func hasMarkerValue(markers []string, key, value string) bool {
	v, ok := marker(markers, key)
	return ok && v == value
}

// anchor is the heading a documented type gets, which is also its link target.
func anchor(d *typeDecl, name string) string {
	return strings.ToLower(d.pkg.name + name)
}

func heading(d *typeDecl, name string) string {
	return d.pkg.name + "." + name
}

func (r typeRef) markdown() string {
	if r.decl != nil {
		return fmt.Sprintf("%s[%s](#%s)", code(r.prefix), r.name, anchor(r.decl, r.name))
	}
	return "`" + r.prefix + r.text + "`"
}

func code(s string) string {
	if s == "" {
		return ""
	}
	return "`" + s + "`"
}

// validation renders the markers a reader must satisfy, as one cell.
func validation(markers []string) []string {
	var out []string
	add := func(label, v string) { out = append(out, fmt.Sprintf("**%s:** %s", label, v)) }
	for _, m := range markers {
		key, val, _ := strings.Cut(m, "=")
		switch {
		case key == "kubebuilder:default":
			add("Default", codeSpan(val))
		case key == "kubebuilder:validation:Enum":
			var vals []string
			for _, v := range strings.Split(val, ";") {
				vals = append(vals, codeSpan(v))
			}
			add("One of", strings.Join(vals, ", "))
		case key == "kubebuilder:validation:XValidation":
			add("Rule", mdText(xvalidationMessage(val)))
		case strings.HasPrefix(key, "kubebuilder:validation:"):
			name := strings.TrimPrefix(key, "kubebuilder:validation:")
			switch name {
			case "Required", "Optional":
				continue
			}
			name = strings.ReplaceAll(name, "items:", "each item ")
			add(name, codeSpan(strings.Trim(val, "`")))
		}
	}
	return out
}

var (
	xvMessage = regexp.MustCompile(`message="((?:[^"\\]|\\.)*)"`)
	xvRule    = regexp.MustCompile(`rule="((?:[^"\\]|\\.)*)"`)
)

func xvalidationMessage(v string) string {
	if m := xvMessage.FindStringSubmatch(v); m != nil {
		return strings.ReplaceAll(m[1], `\"`, `"`)
	}
	if m := xvRule.FindStringSubmatch(v); m != nil {
		return "`" + strings.ReplaceAll(m[1], `\"`, `"`) + "`"
	}
	return v
}

// renderCRDs writes docs/reference/crds.md.
func renderCRDs(root string) ([]byte, error) {
	u, err := loadUniverse(root)
	if err != nil {
		return nil, err
	}
	var b strings.Builder
	b.WriteString(header("CRD reference", "the Go types in `api/` and their kubebuilder markers"))
	group, _ := marker(u[modulePath+"/api/v1alpha1"].markers, "groupName")
	fmt.Fprintf(&b, "Every kind in the `%s` API group, at every served version. The fields are the Go types in "+
		"[`api/`](../../api/) read with their kubebuilder markers, which are the same input controller-gen compiles "+
		"into [`config/crd`](../../config/crd/). [`api-versioning.md`](../api-versioning.md) says how the versions relate.\n\n", group)

	documented := map[string]*typeDecl{}
	var queue []typeRef
	for _, v := range apiVersions {
		for _, r := range u.roots(v) {
			for _, f := range u.fields(r.decl) {
				queue = append(queue, f.ref)
			}
		}
	}
	for len(queue) > 0 {
		r := queue[0]
		queue = queue[1:]
		if r.decl == nil || hasKey(r.decl.markers, "kubebuilder:object:root=true") {
			continue
		}
		key := anchor(r.decl, r.name)
		if prev, ok := documented[key]; ok {
			if prev != r.decl {
				return nil, fmt.Errorf("two different types would both be documented as %s", heading(r.decl, r.name))
			}
			continue
		}
		documented[key] = r.decl
		for _, f := range u.fields(r.decl) {
			queue = append(queue, f.ref)
		}
	}
	names := map[string]string{} // anchor -> API name
	for _, v := range apiVersions {
		for _, r := range u.roots(v) {
			for _, f := range u.fields(r.decl) {
				collectNames(u, f.ref, names, map[string]bool{})
			}
		}
	}

	b.WriteString("## Kinds\n\n| Kind | Scope | Short names | Versions |\n|---|---|---|---|\n")
	type kindRow struct{ scope, short string }
	kinds := map[string]kindRow{}
	versionsOf := map[string][]string{}
	for _, v := range apiVersions {
		for _, r := range u.roots(v) {
			res, _ := marker(r.decl.markers, "kubebuilder:resource")
			kinds[r.decl.name] = kindRow{scope: resourceOpt(res, "scope", "Namespaced"), short: resourceOpt(res, "shortName", "")}
			link := fmt.Sprintf("[%s](#%s)", v, strings.ToLower(v+r.decl.name))
			if hasKey(r.decl.markers, "kubebuilder:storageversion") {
				link += " (storage)"
			}
			versionsOf[r.decl.name] = append(versionsOf[r.decl.name], link)
		}
	}
	var kindNames []string
	for k := range kinds {
		kindNames = append(kindNames, k)
	}
	sort.Strings(kindNames)
	for _, k := range kindNames {
		short := kinds[k].short
		if short != "" {
			var s []string
			for _, n := range strings.Split(short, ";") {
				s = append(s, code(n))
			}
			short = strings.Join(s, ", ")
		}
		fmt.Fprintf(&b, "| %s | %s | %s | %s |\n", k, kinds[k].scope, short, strings.Join(versionsOf[k], ", "))
	}
	b.WriteString("\n")

	for _, v := range apiVersions {
		fmt.Fprintf(&b, "## %s/%s\n\n", group, v)
		for _, r := range u.roots(v) {
			d := r.decl
			fmt.Fprintf(&b, "### %s.%s\n\n", v, d.name)
			res, _ := marker(d.markers, "kubebuilder:resource")
			facts := []string{fmt.Sprintf("`apiVersion: %s/%s`", group, v), "scope " + resourceOpt(res, "scope", "Namespaced")}
			if hasKey(d.markers, "kubebuilder:subresource:status") {
				facts = append(facts, "status subresource")
			}
			if hasKey(d.markers, "kubebuilder:storageversion") {
				facts = append(facts, "**storage version**")
			}
			b.WriteString(strings.Join(facts, " · ") + "\n\n")
			writeDoc(&b, d.doc)
			writeRules(&b, d.markers)
			writeFields(&b, u.fields(d))
		}
	}

	b.WriteString("## Types\n\nEvery type the kinds above reach. A type shared by both versions is documented once, under " +
		"the package that declares it: every type below the root kinds in `v1beta1` is an alias of its `v1alpha1` type.\n\n")
	var keys []string
	for k := range documented {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool {
		return names[keys[i]] < names[keys[j]] || (names[keys[i]] == names[keys[j]] && keys[i] < keys[j])
	})
	for _, k := range keys {
		d := documented[k]
		name := names[k]
		fmt.Fprintf(&b, "### %s\n\n", heading(d, name))
		writeDoc(&b, d.doc)
		if _, isStruct := d.spec.Type.(*ast.StructType); isStruct {
			writeRules(&b, d.markers)
			writeFields(&b, u.fields(d))
			continue
		}
		under := u.resolve(d.pkg, d.file, d.spec.Type)
		line := "Underlying type: " + under.markdown() + "."
		if v := validation(d.markers); len(v) > 0 {
			line += " " + strings.Join(v, " · ")
		}
		b.WriteString(line + "\n\n")
	}
	return []byte(strings.TrimRight(b.String(), "\n") + "\n"), nil
}

// collectNames records the API name each documented type is reached under.
func collectNames(u universe, r typeRef, names map[string]string, seen map[string]bool) {
	if r.decl == nil {
		return
	}
	k := anchor(r.decl, r.name)
	if seen[k] {
		return
	}
	seen[k] = true
	names[k] = r.name
	for _, f := range u.fields(r.decl) {
		collectNames(u, f.ref, names, seen)
	}
}

func resourceOpt(res, key, def string) string {
	for _, kv := range strings.Split(res, ",") {
		if v, ok := strings.CutPrefix(kv, key+"="); ok {
			return v
		}
	}
	return def
}

func writeDoc(b *strings.Builder, doc string) {
	if doc == "" {
		return
	}
	for _, para := range paragraphs(doc) {
		b.WriteString(mdText(para) + "\n\n")
	}
}

func writeRules(b *strings.Builder, markers []string) {
	var rules []string
	for _, m := range markers {
		if v, ok := strings.CutPrefix(m, "kubebuilder:validation:XValidation:"); ok {
			rules = append(rules, mdText(xvalidationMessage(v)))
		}
	}
	if len(rules) == 0 {
		return
	}
	b.WriteString("Validation rules:\n\n")
	for _, r := range rules {
		b.WriteString("- " + r + "\n")
	}
	b.WriteString("\n")
}

func writeFields(b *strings.Builder, fields []field) {
	if len(fields) == 0 {
		return
	}
	b.WriteString("| Field | Type | Required | Description |\n|---|---|---|---|\n")
	for _, f := range fields {
		req := ""
		if f.required {
			req = "yes"
		}
		var cell []string
		for _, p := range paragraphs(f.doc) {
			cell = append(cell, mdText(p))
		}
		if v := validation(f.markers); len(v) > 0 {
			cell = append(cell, strings.Join(v, " · "))
		}
		fmt.Fprintf(b, "| `%s` | %s | %s | %s |\n", f.json, f.ref.markdown(), req, cellText(strings.Join(cell, "<br><br>")))
	}
	b.WriteString("\n")
}

// paragraphs splits a doc comment on blank lines and joins each paragraph's
// lines, so wrapped prose reads as prose.
func paragraphs(doc string) []string {
	var out []string
	for _, p := range strings.Split(strings.TrimSpace(doc), "\n\n") {
		var lines []string
		for _, l := range strings.Split(p, "\n") {
			if t := strings.TrimSpace(l); t != "" {
				lines = append(lines, t)
			}
		}
		if len(lines) > 0 {
			out = append(out, strings.Join(lines, " "))
		}
	}
	return out
}
