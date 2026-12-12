// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package main

import (
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"github.com/baldwinSPC/glimmer-burnin/pkg/contract"
	"github.com/baldwinSPC/glimmer-burnin/pkg/kernsig"
	"github.com/baldwinSPC/glimmer-burnin/pkg/runner"
)

// What a runner prints and what it reads are read from its SOURCE, the way
// runners/skipregistry_test.go reads its skip markers: string literals in the
// code, comments removed. A hand-kept list of either would be one more copy to
// drift, and the runners change faster than anyone would keep it.
//
// The scan is deliberately literal. A metric key is a quoted literal that is
// exactly a key ("ecc_errors", as a map key or a constant) or a "key=" inside a
// format string; it counts when the runner's own parser maps it to a REGISTERED
// name. A name a runner composes at run time is invisible to it and is declared
// in runnerMeta.Composes instead, unless it comes from one of the shared
// emitters in sharedEmitters, whose call the scan recognises.

var (
	lineComment  = regexp.MustCompile(`(^|\s)//.*`)
	blockComment = regexp.MustCompile(`(?s)/\*.*?\*/`)
	quoted       = regexp.MustCompile(`"([^"\\\n]|\\.)*"`)
	keyToken     = regexp.MustCompile(`^[a-z][a-zA-Z0-9_]*$`)
	keyEquals    = regexp.MustCompile(`(?:^|[^a-zA-Z0-9_])([a-z][a-zA-Z0-9_]*)=`)
	envName      = regexp.MustCompile(`^[A-Z][A-Z0-9]*(_[A-Z0-9]+)+_?$`)
	// envRead is what, earlier on the same line, makes an upper-case literal an
	// environment variable: getenv("X"), os.LookupEnv("X"), intVar(getenv, "X",
	// …), or a constant named for one (expectedTransportEnv = "X").
	envRead = regexp.MustCompile(`(?i)env`)
	// escapes are the C and Go escapes that separate keys inside one format
	// string ("a=%d\nb=%d\n"): read as the characters they stand for, so the
	// key after one is not glued to the escape's letter.
	escapes = strings.NewReplacer(`\n`, "\n", `\t`, "\t")
)

// sharedEmitter is a header or file copied byte-identical into several runner
// directories that prints a whole set of keys composed at run time from a
// table (kmsg_<counter>_events, amd_ras_<block>_<counter>_window). A runner
// prints them only if its OWN code calls the emitter, so the scan looks for
// that call outside the shared file, and then credits the runner with every
// key the table can produce.
type sharedEmitter struct {
	file string         // the shared file's base name, whose own text is not a call
	call *regexp.Regexp // a call to the emitter in the runner's code
	keys func() []string
}

var sharedEmitters = []sharedEmitter{
	{
		// kmsg/kmsg_watch.h EvidenceLines, and zz_kernsig.go's kmwEmit and
		// kmwEmitTally: one counter per host row of pkg/kernsig.
		file: "kmsg_watch.h",
		call: regexp.MustCompile(`\bkmsg::EvidenceLines\(`),
		keys: kmsgCounterKeys,
	},
	{
		file: "zz_kernsig.go",
		call: regexp.MustCompile(`\bkmwEmit(?:Tally)?\(`),
		keys: kmsgCounterKeys,
	},
	{
		// amd_ras.h: Emit, directly or through the process Window's Close.
		file: "amd_ras.h",
		call: regexp.MustCompile(`\bamdras::(?:Emit|process\(\)\.Close)\(`),
		keys: func() []string {
			var out []string
			for _, b := range contract.AMDRASBlocks {
				for _, c := range []string{"ue", "ce", "de"} {
					out = append(out, "amd_ras_"+b+"_"+c+"_window")
				}
			}
			return out
		},
	},
}

func kmsgCounterKeys() []string {
	var out []string
	for _, c := range kernsig.HostCounters() {
		out = append(out, "kmsg_"+c+"_events")
	}
	return out
}

// runnerScan is what one runner directory's source says it prints and reads.
type runnerScan struct {
	metrics  map[string]bool // registered canonical names
	families map[string]bool // MetricFamily.Template.Name
	env      map[string]bool
}

func scanRunner(root, dir string) (runnerScan, error) {
	s := runnerScan{metrics: map[string]bool{}, families: map[string]bool{}, env: map[string]bool{}}
	kind := string(kindOfDir(dir))
	base := filepath.Join(root, "runners", dir)
	fsRoot, err := os.OpenRoot(base)
	if err != nil {
		return s, err
	}
	defer func() { _ = fsRoot.Close() }()
	err = filepath.WalkDir(base, func(path string, e os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if e.IsDir() {
			if e.Name() == "testdata" {
				return filepath.SkipDir
			}
			return nil
		}
		switch filepath.Ext(path) {
		case ".go", ".cu", ".cuh", ".cc", ".h":
		default:
			return nil
		}
		if strings.Contains(e.Name(), "_test.") {
			return nil
		}
		rel, err := filepath.Rel(base, path)
		if err != nil {
			return err
		}
		raw, err := fsRoot.ReadFile(rel)
		if err != nil {
			return err
		}
		var lines []string
		for _, l := range strings.Split(string(raw), "\n") {
			lines = append(lines, lineComment.ReplaceAllString(l, ""))
		}
		code := blockComment.ReplaceAllString(strings.Join(lines, "\n"), "")
		for _, se := range sharedEmitters {
			if e.Name() != se.file && se.call.MatchString(code) {
				for _, k := range se.keys() {
					s.addMetrics(kind, k)
				}
			}
		}
		for _, loc := range quoted.FindAllStringIndex(code, -1) {
			lit := code[loc[0]+1 : loc[1]-1]
			s.addMetrics(kind, lit)
			lineStart := strings.LastIndexByte(code[:loc[0]], '\n') + 1
			if envName.MatchString(lit) && envRead.MatchString(code[lineStart:loc[0]]) {
				s.env[lit] = true
			}
		}
		return nil
	})
	return s, err
}

func (s runnerScan) addMetrics(kind, lit string) {
	lit = escapes.Replace(lit)
	for _, f := range contract.Families() {
		if lit == f.Prefix || strings.Contains(lit, f.Prefix+"%") {
			s.families[f.Template.Name] = true
		}
	}
	var keys []string
	if keyToken.MatchString(lit) {
		keys = append(keys, lit)
	}
	for _, m := range keyEquals.FindAllStringSubmatch(lit, -1) {
		keys = append(keys, m[1])
	}
	for _, k := range keys {
		for name := range runner.Parse(kind, k+"=1\n", 0).Metrics {
			if isFixed(name) {
				s.metrics[name] = true
			}
		}
	}
}

// isFixed reports whether name is a registered name outside the families.
func isFixed(name string) bool {
	i := sort.SearchStrings(fixedNames, name)
	return i < len(fixedNames) && fixedNames[i] == name
}

var fixedNames = contract.Registered()

// kindOfDir maps a runner directory to the kind it implements: a vendor
// variant directory carries a suffix (runners/pins_test.go keeps the table).
func kindOfDir(dir string) contract.TestKind {
	k, _ := splitVariant(dir)
	return k
}

func splitVariant(dir string) (contract.TestKind, string) {
	for _, v := range []struct{ suffix, vendor string }{{"-rocm", "amd"}, {"-gaudi", "habana"}} {
		if k, ok := strings.CutSuffix(dir, v.suffix); ok {
			return contract.TestKind(k), v.vendor
		}
	}
	return contract.TestKind(dir), ""
}

// runnerDirs lists runners/ from the filesystem.
func runnerDirs(root string) ([]string, error) {
	entries, err := os.ReadDir(filepath.Join(root, "runners"))
	if err != nil {
		return nil, err
	}
	var out []string
	for _, e := range entries {
		if e.IsDir() {
			out = append(out, e.Name())
		}
	}
	sort.Strings(out)
	return out, nil
}

func sortedKeys(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
