package main

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

// ─── --repeat ────────────────────────────────────────────────────────────────

// repeatRuns runs the profile f.repeat times through `burnin run`, every
// threshold removed, and returns the results directories. The runs are the
// same code path an operator uses by hand; nothing here knows how a container
// is started.
func repeatRuns(s *suite, profile string, f *calibFlags) ([]string, error) {
	suiteFile := filepath.Join(f.workDir, "thresholdless.yaml")
	if err := writeThresholdless(s, profile, suiteFile); err != nil {
		return nil, err
	}
	var dirs []string
	for i := 1; i <= f.repeat; i++ {
		dir := filepath.Join(f.workDir, fmt.Sprintf("run-%02d", i))
		if _, err := os.Stat(dir); err == nil {
			return nil, fmt.Errorf("%s exists; --repeat writes fresh runs", dir)
		}
		args := []string{"-f", suiteFile, "--profile", profile, "--results-dir", dir, "--runtime", f.runtime}
		if f.node != "" {
			args = append(args, "--node", f.node)
		}
		fmt.Fprintf(os.Stderr, "burnin calibrate: run %d of %d\n", i, f.repeat)
		// With no thresholds a run cannot fail on a measurement, so a failure
		// or an error here is a runner or machinery problem, and a calibration
		// built around it would be built on nothing.
		if err := runRun(args); err != nil {
			return nil, fmt.Errorf("run %d of %d did not finish cleanly, so nothing was calibrated: %w", i, f.repeat, err)
		}
		dirs = append(dirs, dir)
	}
	return dirs, nil
}

// writeThresholdless writes the profile and its tests with every threshold
// removed: what a calibration run measures with.
func writeThresholdless(s *suite, profile, path string) error {
	p, err := s.profile(profile)
	if err != nil {
		return err
	}
	p = p.DeepCopy()
	p.TypeMeta = metaOf("BurnInProfile")
	var docs []any
	need := map[string]bool{}
	for i := range p.Spec.Tests {
		pt := &p.Spec.Tests[i]
		if pt.Inline != nil {
			pt.Inline.Thresholds = nil
		}
		for j := range pt.Variants {
			pt.Variants[j].Thresholds = nil
		}
		if pt.TestRef != "" {
			need[pt.TestRef] = true
		}
	}
	docs = append(docs, p)
	var names []string
	for n := range need {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		t, ok := s.Tests[n]
		if !ok {
			return fmt.Errorf("profile %s references the test %q, which is not in this suite", p.Name, n)
		}
		t = t.DeepCopy()
		t.TypeMeta = metaOf("BurnInTest")
		t.Spec.Thresholds = nil
		docs = append(docs, t)
	}
	var b strings.Builder
	for i, d := range docs {
		y, err := marshalObject(d)
		if err != nil {
			return err
		}
		if i > 0 {
			b.WriteString("---\n")
		}
		b.Write(y)
	}
	return writeNew(path, []byte(b.String()))
}

// ─── fixtures ────────────────────────────────────────────────────────────────

// fixtureManifest lists the captures a calibration was made from.
type fixtureManifest struct {
	Schema       string        `json:"schema"`
	InputsDigest string        `json:"inputsDigest"`
	Files        []fixtureFile `json:"files"`
}

type fixtureFile struct {
	Path   string `json:"path"`
	SHA256 string `json:"sha256"`
}

// writeFixtures copies every envelope the calibration read, and any raw/ files
// beside them, under dir/run-NN, and records each file's SHA-256 in
// MANIFEST.json, so what a calibrated profile was measured from can be
// committed with it and checked later.
func writeFixtures(dir string, inputs []string, set *envelopeSet) error {
	m := fixtureManifest{Schema: "burnin.glimmer.ai/fixtures/v1", InputsDigest: set.Digest}
	put := func(dest string, data []byte) error {
		if err := writeNew(filepath.Join(dir, dest), data); err != nil {
			return err
		}
		sum := sha256.Sum256(data)
		m.Files = append(m.Files, fixtureFile{Path: dest, SHA256: hex.EncodeToString(sum[:])})
		return nil
	}
	for _, f := range set.Files {
		data, err := os.ReadFile(f.Path)
		if err != nil {
			return err
		}
		if err := put(fmt.Sprintf("run-%02d/%s", f.Input+1, f.Rel), data); err != nil {
			return err
		}
	}
	for i, in := range inputs {
		// Read through an os.Root on raw/, so a symlink in the tree is refused
		// rather than followed out of the results directory.
		r, err := os.OpenRoot(filepath.Join(in, "raw"))
		if err != nil {
			if os.IsNotExist(err) || strings.Contains(err.Error(), "not a directory") {
				continue
			}
			return err
		}
		err = fs.WalkDir(r.FS(), ".", func(rel string, e fs.DirEntry, err error) error {
			if err != nil || e.IsDir() {
				return err
			}
			data, err := r.ReadFile(filepath.FromSlash(rel))
			if err != nil {
				return err
			}
			return put(fmt.Sprintf("run-%02d/raw/%s", i+1, rel), data)
		})
		_ = r.Close()
		if err != nil {
			return err
		}
	}
	sort.Slice(m.Files, func(i, j int) bool { return m.Files[i].Path < m.Files[j].Path })
	return writeJSON(filepath.Join(dir, "MANIFEST.json"), m)
}

// ─── catalog patch ───────────────────────────────────────────────────────────

// catalogFact is one measured fact the hardware catalog could take.
type catalogFact struct {
	Field    string // the Entry field, or "Platform.GPUsPerNode"
	Metric   string
	Value    int
	Platform bool
	Source   string
}

// catalogMetrics are the measured numbers that are catalog facts. A metric is
// proposed only when every run on every node agrees on it to the unit.
var catalogMetrics = []struct {
	metric, field string
	platform      bool
}{
	{"memoryTotalGB", "MemoryGB", false},
	{"defaultPowerLimitW", "DefaultPowerW", false},
	{"deviceCount", "GPUsPerNode", true},
}

func catalogProposals(data *calibData, o calibrateOptions) []catalogFact {
	var out []catalogFact
	for _, cm := range catalogMetrics {
		var vals []float64
		for _, k := range data.keys() {
			name, _, _ := strings.Cut(k[strings.Index(k, "/")+1:], "[")
			if name != cm.metric {
				continue
			}
			_, all, _ := data.observe(k, 0, 0)
			vals = append(vals, all...)
		}
		if len(vals) == 0 {
			continue
		}
		v := math.Round(vals[0])
		agree := true
		for _, x := range vals {
			if math.Round(x) != v || v <= 0 {
				agree = false
			}
		}
		if !agree {
			continue
		}
		out = append(out, catalogFact{
			Field: cm.field, Metric: cm.metric, Value: int(v), Platform: cm.platform,
			Source: fmt.Sprintf("burnin calibrate %s: %s reported %d on %d run(s) of %s; inputs %s",
				o.Date.Format("2006-01-02"), cm.metric, int(v), len(vals), strings.Join(data.nodeNames(), ", "), o.InputsDigest),
		})
	}
	return out
}

var catalogKeyRe = regexp.MustCompile(`Key\{\s*(VendorNVIDIA|VendorAMD|0x[0-9a-fA-F]{4})\s*,\s*0x([0-9a-fA-F]{4})\s*\}`)

// catalogID reads VENDOR:DEVICE as lower-case 4-digit hex from the flag, or
// from the model (the fingerprint's accelerator field, "vendor:device").
func catalogID(flagVal, model string) (vendor, device string, err error) {
	src := flagVal
	if src == "" {
		src = model
	}
	i := strings.LastIndex(src, ":")
	ok := i >= 0
	var v, d string
	if ok {
		v, d = strings.ToLower(src[:i]), strings.ToLower(src[i+1:])
	}
	switch v {
	case "nvidia":
		v = "10de"
	case "amd":
		v = "1002"
	}
	v, d = strings.TrimPrefix(v, "0x"), strings.TrimPrefix(d, "0x")
	hex4 := regexp.MustCompile(`^[0-9a-f]{4}$`)
	if !ok || !hex4.MatchString(v) || !hex4.MatchString(d) {
		return "", "", fmt.Errorf("cannot read a PCI vendor:device from %q; pass --catalog-key 10de:2330", src)
	}
	return v, d, nil
}

// catalogDiff proposes the facts as a unified diff against the catalog source.
// It only inserts: a field the entry already states is never touched, and a
// field the entry omits is, by that package's rule, unknown.
func catalogDiff(file, keyFlag string, data *calibData, facts []catalogFact) (string, error) {
	vendor, device, err := catalogID(keyFlag, data.Model)
	if err != nil {
		return "", err
	}
	raw, err := os.ReadFile(file)
	if err != nil {
		return "", err
	}
	lines := strings.Split(strings.TrimSuffix(string(raw), "\n"), "\n")

	start := -1
	for i, l := range lines {
		m := catalogKeyRe.FindStringSubmatch(l)
		if m == nil || strings.ToLower(m[2]) != device {
			continue
		}
		v := strings.ToLower(m[1])
		switch v {
		case "vendornvidia":
			v = "0x10de"
		case "vendoramd":
			v = "0x1002"
		}
		if strings.TrimPrefix(v, "0x") == vendor {
			start = i
			break
		}
	}
	if start < 0 {
		return "", fmt.Errorf("%s has no entry for %s:%s; a part the catalog does not list is added by hand, with its ID sources", file, vendor, device)
	}
	end := start
	for end < len(lines) && lines[end] != "\t}," {
		end++
	}
	has := func(re string) bool {
		r := regexp.MustCompile(re)
		for _, l := range lines[start:end] {
			if r.MatchString(l) {
				return true
			}
		}
		return false
	}
	find := func(re string, from, to int) int {
		r := regexp.MustCompile(re)
		for i := from; i < to; i++ {
			if r.MatchString(lines[i]) {
				return i
			}
		}
		return -1
	}
	lit := func(f catalogFact, indent string) string {
		return fmt.Sprintf("%s%s: Fact[int]{Value: %d, Provenance: Measured, Source: %s},", indent, f.Field, f.Value, strconv.Quote(f.Source))
	}

	ins := map[int][]string{}
	var platform []catalogFact
	for _, f := range facts {
		switch {
		case f.Platform:
			platform = append(platform, f)
		case !has(`^\t\t` + f.Field + `:`):
			at := find(`^\t\tPlatform:`, start, end)
			if at < 0 {
				at = find(`^\t\tNotes:`, start, end)
			}
			if at < 0 {
				at = end
			}
			ins[at] = append(ins[at], lit(f, "\t\t"))
		}
	}
	if len(platform) > 0 {
		if pi := find(`^\t\tPlatform:\s*Platform\{`, start, end); pi >= 0 {
			pe := find(`^\t\t\},`, pi, end)
			for _, f := range platform {
				if pe >= 0 && find(`^\t\t\t`+f.Field+`:`, pi, pe) < 0 {
					ins[pe] = append(ins[pe], lit(f, "\t\t\t"))
				}
			}
		} else {
			at := find(`^\t\tNotes:`, start, end)
			if at < 0 {
				at = end
			}
			ins[at] = append(ins[at], "\t\tPlatform: Platform{")
			for _, f := range platform {
				ins[at] = append(ins[at], lit(f, "\t\t\t"))
			}
			ins[at] = append(ins[at], "\t\t},")
		}
	}
	var b strings.Builder
	fmt.Fprintf(&b, "# Proposed measured facts for catalog entry %s:%s. A proposal, never applied by burnin.\n", vendor, device)
	fmt.Fprintf(&b, "# Review the sources, apply from the repository root with `git apply`, then run gofmt.\n")
	if len(ins) == 0 {
		b.WriteString("# Nothing to propose: this run established no fact the entry leaves unknown.\n")
		return b.String(), nil
	}
	b.WriteString(unifiedInsertions(file, lines, ins))
	return b.String(), nil
}

// unifiedInsertions renders insert-only edits (before line index at) as a
// unified diff with three lines of context, merging hunks that touch.
func unifiedInsertions(path string, lines []string, ins map[int][]string) string {
	const ctx = 3
	var ats []int
	for at := range ins {
		ats = append(ats, at)
	}
	sort.Ints(ats)

	var b strings.Builder
	fmt.Fprintf(&b, "--- a/%s\n+++ b/%s\n", path, path)
	added := 0
	for i := 0; i < len(ats); {
		j := i
		for j+1 < len(ats) && ats[j+1]-ats[j] <= 2*ctx {
			j++
		}
		from, to := max(0, ats[i]-ctx), min(len(lines), ats[j]+ctx)
		var body strings.Builder
		oldN, newN := 0, 0
		for ln := from; ln < to; ln++ {
			for _, l := range ins[ln] {
				body.WriteString("+" + l + "\n")
				newN++
			}
			body.WriteString(" " + lines[ln] + "\n")
			oldN++
			newN++
		}
		for _, l := range ins[to] { // an insertion at the very end of the window
			body.WriteString("+" + l + "\n")
			newN++
		}
		fmt.Fprintf(&b, "@@ -%d,%d +%d,%d @@\n%s", from+1, oldN, from+1+added, newN, body.String())
		added += newN - oldN
		i = j + 1
	}
	return b.String()
}

// ─── first-contact report ────────────────────────────────────────────────────

func firstContactReport(res *calibrated, data *calibData, o calibrateOptions, facts []catalogFact, f *calibFlags) string {
	var b strings.Builder
	date := o.Date.Format("2006-01-02")
	fmt.Fprintf(&b, "# First-contact calibration report, %s\n\n", date)
	fmt.Fprintf(&b, "- Model: `%s`\n- Nodes (%d): %s\n- Runs: %d\n- Calibrated from a `%s` profile\n- Inputs digest: `%s`\n",
		data.Model, len(data.Nodes), strings.Join(data.nodeNames(), ", "), data.Runs, res.From, o.InputsDigest)
	fmt.Fprintf(&b, "- Rule: `%s` (k=%g, margin=%g)\n", calibrationRuleDoc, o.K, o.Margin)
	if f.fixturesDir != "" {
		fmt.Fprintf(&b, "- Fixtures: `%s` (`MANIFEST.json` holds each file's SHA-256)\n", f.fixturesDir)
	}
	fmt.Fprintf(&b, "\n## Summary\n\n%d gate(s) calibrated; %d prediction(s) flagged.\n", countGates(res), res.flagged())
	wrong := rowsWith(res, "WRONG")
	if len(wrong) > 0 {
		fmt.Fprintf(&b, "\n**%d predicted gate(s) would have failed healthy runs** and must not be used: %s.\n", len(wrong), strings.Join(wrong, ", "))
	}

	b.WriteString("\n## Predictions against measurements\n\n")
	b.WriteString("| Test | Metric | Gate | Predicted | P5 | Median | P95 | Proposed | N | Flag |\n|---|---|---|---|---|---|---|---|---|---|\n")
	for _, r := range res.Rows {
		fmt.Fprintf(&b, "| %s | %s | %s | %s | %s | %s | %s | %s | %d | %s |\n", r.Test, r.Metric, dash(shortCmp(r.Comparison)),
			dash(r.Predicted), dash(r.P5), dash(r.Median), dash(r.P95), dash(r.Proposed), r.N, r.Flag)
	}
	b.WriteString("\nWRONG: the predicted gate fails a healthy run. OFF: the proposal differs from the prediction by more than the tolerance (")
	fmt.Fprintf(&b, "%g). UNSTABLE: runs disagree on an exact gate. UNMEASURED: no run measured it, so the predicted value was kept. UNGATED: measured, but the profile has no gate for it.\n", o.Tolerance)

	if len(res.Outliers) > 0 {
		b.WriteString("\n## Outlier nodes\n\nLeft out of the band for the metric named, so they do not widen it. Each will fail the gate that was set; look at the node.\n\n| Node | Metric | Node median | Pool median |\n|---|---|---|---|\n")
		for _, ou := range res.Outliers {
			fmt.Fprintf(&b, "| %s | %s | %s | %s |\n", ou.Node, ou.Key, fmtNum(ou.Median), fmtNum(ou.PoolMedian))
		}
	}
	if len(res.Unmeasured) > 0 {
		b.WriteString("\n## Unmeasured gates\n\nThese keep their predicted values; a calibration that did not measure them has not verified them.\n\n")
		for _, u := range res.Unmeasured {
			fmt.Fprintf(&b, "- `%s`\n", u)
		}
	}
	if len(facts) > 0 {
		b.WriteString("\n## Catalog facts this run established\n\n")
		for _, c := range facts {
			fmt.Fprintf(&b, "- `%s` = %d (from `%s`)\n", c.Field, c.Value, c.Metric)
		}
		if f.catalogPatch != "" {
			fmt.Fprintf(&b, "\nProposed as a diff in `%s`; not applied.\n", f.catalogPatch)
		} else {
			b.WriteString("\nPass `--catalog-file` and `--catalog-patch` for a diff against the catalog source.\n")
		}
	}
	return b.String()
}

func countGates(res *calibrated) int {
	n := 0
	for _, r := range res.Rows {
		if r.Flag != "UNGATED" {
			n++
		}
	}
	return n
}

func rowsWith(res *calibrated, flag string) []string {
	var out []string
	for _, r := range res.Rows {
		if r.Flag == flag {
			out = append(out, "`"+r.Test+"/"+r.Metric+"`")
		}
	}
	return out
}
