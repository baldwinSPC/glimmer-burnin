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

	// printed are the canonical names the source writes as "key=" in a
	// format string, as opposed to naming the key in a bare literal.
	printed map[string]bool
	// spreads are device_fold.h SpreadSpec entries, {spreadKey, ofKey}; stored
	// are the raw keys the source stores into a device's values map. A spread
	// is printed only when its ofKey is stored: device_fold.h computes it from
	// each device's values and omits it when the key is missing from any.
	spreads [][2]string
	stored  map[string]bool
}

var (
	// spreadSpec is one {"spreadKey", "ofKey", absoluteFigure} initialiser,
	// read after comments are removed.
	spreadSpec = regexp.MustCompile(`\{\s*"([a-zA-Z][a-zA-Z0-9_]*)"\s*,\s*"([a-z][a-z0-9_]*)"\s*,\s*(?:true|false)\s*\}`)
	// storedValue is a device report's values["key"] assignment or read.
	storedValue = regexp.MustCompile(`\bvalues\[\s*"([a-z][a-z0-9_]*)"\s*\]`)
)

func scanRunner(root, dir string) (runnerScan, error) {
	kind := string(kindOfDir(dir))
	s, err := scanRunnerFiles(root, dir, kind)
	if err != nil {
		return s, err
	}
	s.dropUnfedSpreads(kind)
	return s, nil
}

// dropUnfedSpreads withdraws a spread named only in a SpreadSpec whose ofKey no
// device value carries. Naming the spread is not printing it: clockprobe's CUDA
// image named fmaThroughputSpreadPct for months while storing no per-device
// sustained_fma_throughput_tflops, so the spread was omitted on every node and
// a gate on it failed closed on healthy hardware.
func (s runnerScan) dropUnfedSpreads(kind string) {
	fed := map[string]bool{}
	named := map[string]bool{}
	for _, sp := range s.spreads {
		for name := range runner.Parse(kind, sp[0]+"=1\n", 0).Metrics {
			named[name] = true
			fed[name] = fed[name] || s.stored[sp[1]]
		}
	}
	for name := range named {
		if !fed[name] && !s.printed[name] {
			delete(s.metrics, name)
		}
	}
}

func scanRunnerFiles(root, dir, kind string) (runnerScan, error) {
	s := runnerScan{
		metrics: map[string]bool{}, families: map[string]bool{}, env: map[string]bool{},
		printed: map[string]bool{}, stored: map[string]bool{},
	}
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
		rel, err := filepath.Rel(base, path)
		if err != nil {
			return err
		}
		return s.scanFile(kind, fsRoot, rel)
	})
	if err != nil {
		return s, err
	}
	// Since #693 the headers several runners share live once in
	// runners/common, and a runner's image gets the ones its Dockerfile COPYs
	// --from=common. What they print is the runner's, as it was when each
	// runner carried its own copy.
	shared, err := commonFiles(fsRoot)
	if err != nil || len(shared) == 0 {
		return s, err
	}
	commonRoot, err := os.OpenRoot(filepath.Join(root, "runners", commonDir))
	if err != nil {
		return s, err
	}
	defer func() { _ = commonRoot.Close() }()
	for _, rel := range shared {
		if err := s.scanFile(kind, commonRoot, rel); err != nil {
			return s, err
		}
	}
	return s, nil
}

// commonDir is runners/common, the shared C++ tree (#693): not a runner.
const commonDir = "common"

// commonFiles lists the files a runner's Dockerfile COPYs --from=common.
func commonFiles(fsRoot *os.Root) ([]string, error) {
	df, err := fsRoot.ReadFile("Dockerfile")
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []string
	for _, line := range strings.Split(string(df), "\n") {
		f := strings.Fields(line)
		if len(f) < 4 || !strings.EqualFold(f[0], "COPY") {
			continue
		}
		var args []string
		fromCommon := false
		for _, a := range f[1:] {
			switch {
			case a == "--from="+commonDir:
				fromCommon = true
			case strings.HasPrefix(a, "--"):
			default:
				args = append(args, a)
			}
		}
		if fromCommon && len(args) >= 2 {
			out = append(out, args[:len(args)-1]...)
		}
	}
	return out, nil
}

// scanFile adds what one source file, rel under fsRoot, prints and reads.
func (s *runnerScan) scanFile(kind string, fsRoot *os.Root, rel string) error {
	name := filepath.Base(rel)
	switch filepath.Ext(name) {
	case ".go", ".cu", ".cuh", ".cc", ".h":
	default:
		return nil
	}
	if strings.Contains(name, "_test.") {
		return nil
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
		if name != se.file && se.call.MatchString(code) {
			for _, k := range se.keys() {
				s.addMetrics(kind, k)
			}
		}
	}
	for _, m := range spreadSpec.FindAllStringSubmatch(code, -1) {
		s.spreads = append(s.spreads, [2]string{m[1], m[2]})
	}
	for _, m := range storedValue.FindAllStringSubmatch(code, -1) {
		s.stored[m[1]] = true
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
	printed := map[string]bool{}
	for _, m := range keyEquals.FindAllStringSubmatch(lit, -1) {
		keys = append(keys, m[1])
		printed[m[1]] = true
	}
	for _, k := range keys {
		for name := range runner.Parse(kind, k+"=1\n", 0).Metrics {
			if isFixed(name) {
				s.metrics[name] = true
				if printed[k] {
					s.printed[name] = true
				}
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

// runnerDirs lists runners/ from the filesystem, less runners/common.
func runnerDirs(root string) ([]string, error) {
	entries, err := os.ReadDir(filepath.Join(root, "runners"))
	if err != nil {
		return nil, err
	}
	var out []string
	for _, e := range entries {
		if e.IsDir() && e.Name() != commonDir {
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
