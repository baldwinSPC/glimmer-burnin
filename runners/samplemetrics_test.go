// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package runners

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"sigs.k8s.io/yaml"

	"github.com/baldwinSPC/glimmer-burnin/pkg/runner"
)

// A threshold on a name its kind's runner never prints is reported as "not
// reported" on every node, which reads as a hardware verdict. The metric
// registry cannot catch it: it is global, and a name registered for one kind
// (bandwidthGbps, for ib-write-bw) is perfectly valid on another.
//
// So the per-kind set of emittable names is DERIVED here, from the runner
// sources, rather than maintained by hand where it would drift. For every
// runner directory it collects the quoted strings in the source (Go, C++ and
// CUDA), takes every `key=` inside them as a candidate emitted key, and runs
// each through runner.Parse for that kind, so the kind's alias table and the
// generic key normalisation turn the runner's own spelling into the canonical
// name a threshold is written against.
//
// This over-approximates (a quoted word that is not printed still counts), so
// it cannot prove a gate is satisfiable. What it catches is the failure that
// actually happened: a name that appears nowhere in the kind's runner.

var (
	quotedRe = regexp.MustCompile("\"(?:[^\"\\\\\\n]|\\\\.)*\"|`[^`]*`")
	keyEqRe  = regexp.MustCompile(`(?:^|[\s"\\n])([A-Za-z_][A-Za-z0-9_]*)=`)
	identRe  = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
)

// emittableMetrics returns, per kind, the canonical metric names the kind's
// runner source can print.
func emittableMetrics(t *testing.T) map[string]map[string]bool {
	t.Helper()
	out := map[string]map[string]bool{}
	for _, dir := range runnerDirs(t) {
		kind, _ := kindForDir(dir)
		k := string(kind)
		if out[k] == nil {
			out[k] = map[string]bool{}
		}
		var files []string
		for _, ext := range []string{"go", "cc", "cu", "cpp", "h", "cuh"} {
			m, _ := filepath.Glob(filepath.Join(dir, "*."+ext))
			files = append(files, m...)
		}
		_ = filepath.WalkDir(dir, func(p string, d os.DirEntry, err error) error { // subdirectories, e.g. nccl/collective
			if err == nil && d.IsDir() && p != dir {
				for _, ext := range []string{"go", "cc", "cu", "cpp", "h", "cuh"} {
					m, _ := filepath.Glob(filepath.Join(p, "*."+ext))
					files = append(files, m...)
				}
			}
			return nil
		})
		for f := range commonFiles(dir) { // the shared sources it COPYs from runners/common
			files = append(files, filepath.Join(commonDir, f))
		}
		for _, f := range files {
			if strings.HasSuffix(f, "_test.go") || strings.HasSuffix(f, "_test.cc") {
				continue
			}
			body, err := os.ReadFile(f)
			if err != nil {
				t.Fatalf("read %s: %v", f, err)
			}
			for _, lit := range quotedRe.FindAllString(string(body), -1) {
				lit = lit[1 : len(lit)-1]
				cands := []string{}
				if identRe.MatchString(lit) {
					cands = append(cands, lit)
				}
				for _, m := range keyEqRe.FindAllStringSubmatch(lit, -1) {
					cands = append(cands, m[1])
				}
				for _, c := range cands {
					for name := range runner.Parse(k, c+"=1", 0).Metrics {
						out[k][name] = true
					}
				}
			}
		}
	}
	// Metrics the OPERATOR writes onto a kind's result, because the operator
	// and not the runner did the measuring: node-cycle's loop runs across
	// reboots, so cyclesCompleted, cycleFailures and cycleReadyMaxS come from
	// internal/controller/cycle.go (cycleMetrics), never from a runner pod.
	for kind, src := range operatorMetricSources {
		body, err := os.ReadFile(filepath.Join("..", src))
		if err != nil {
			t.Fatalf("read %s: %v", src, err)
		}
		if out[kind] == nil {
			out[kind] = map[string]bool{}
		}
		found := 0
		for _, m := range operatorMetricRe.FindAllStringSubmatch(string(body), -1) {
			out[kind][m[1]] = true
			found++
		}
		if found == 0 {
			t.Errorf("%s names no operator-written metric for %s; this exemption is checking nothing", src, kind)
		}
	}
	return out
}

// operatorMetricSources maps a kind to the controller file that writes metrics
// onto its results, and operatorMetricRe finds the keys it writes: a map entry
// `"name": strconv...` or an assignment `m["name"] = ...`. A thermal cycling
// soak's loop (spec.soak.thermalCycle) adds thermalCyclesCompleted,
// thermalEccGrowth and thermalSwingMinC to the soak's aggregate
// (internal/controller/thermalcycle.go, withThermalMetrics); a soak kind is
// listed here once a sample cycles it.
var (
	operatorMetricSources = map[string]string{
		"node-cycle":   "internal/controller/cycle.go",
		"thermal-soak": "internal/controller/thermalcycle.go",
	}
	operatorMetricRe = regexp.MustCompile(`"([A-Za-z][A-Za-z0-9]*)"(?:\s*:\s*strconv\.|\]\s*=)`)
)

type sampleDoc struct {
	Kind     string `json:"kind"`
	Metadata struct {
		Name string `json:"name"`
	} `json:"metadata"`
	Spec struct {
		Kind       string       `json:"kind"`
		Thresholds []sampleGate `json:"thresholds"`
		Tests      []struct {
			TestRef    string       `json:"testRef"`
			Thresholds []sampleGate `json:"thresholds"`
			Inline     *struct {
				Kind       string       `json:"kind"`
				Thresholds []sampleGate `json:"thresholds"`
			} `json:"inline"`
			Variants []struct {
				Name       string       `json:"name"`
				Thresholds []sampleGate `json:"thresholds"`
			} `json:"variants"`
		} `json:"tests"`
	} `json:"spec"`
}

type sampleGate struct {
	Metric string `json:"metric"`
}

// TestEverySampleThresholdNamesAMetricItsKindEmits is #714.
func TestEverySampleThresholdNamesAMetricItsKindEmits(t *testing.T) {
	emits := emittableMetrics(t)

	files, err := filepath.Glob(filepath.Join("..", "config", "samples", "*.yaml"))
	if err != nil || len(files) == 0 {
		t.Fatalf("no samples found: %v", err)
	}
	var docs []struct {
		file string
		d    sampleDoc
	}
	kindOf := map[string]string{} // BurnInTest name -> kind
	for _, f := range files {
		raw, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		for _, text := range strings.Split(string(raw), "\n---") {
			var d sampleDoc
			if yaml.Unmarshal([]byte(text), &d) != nil || d.Kind == "" {
				continue
			}
			if d.Kind == "BurnInTest" {
				kindOf[d.Metadata.Name] = d.Spec.Kind
			}
			docs = append(docs, struct {
				file string
				d    sampleDoc
			}{filepath.Base(f), d})
		}
	}

	checked := 0
	check := func(file, where, kind string, gates []sampleGate) {
		if kind == "custom" || kind == "" {
			return // no built-in runner to ask
		}
		set, known := emits[kind]
		if !known {
			t.Errorf("%s: %s is kind %q, which has no runner directory", file, where, kind)
			return
		}
		for _, g := range gates {
			checked++
			if !set[g.Metric] {
				t.Errorf("%s: %s gates %q, which no %s runner source can emit; "+
					"either the sample is wrong or the runner does not print it", file, where, g.Metric, kind)
			}
		}
	}
	for _, e := range docs {
		switch e.d.Kind {
		case "BurnInTest":
			check(e.file, "BurnInTest "+e.d.Metadata.Name, e.d.Spec.Kind, e.d.Spec.Thresholds)
		case "BurnInProfile":
			for i, pt := range e.d.Spec.Tests {
				kind := kindOf[pt.TestRef]
				where := "BurnInProfile " + e.d.Metadata.Name + fmt.Sprintf(" test[%d]", i)
				if pt.Inline != nil {
					kind = pt.Inline.Kind
					check(e.file, where+" inline", kind, pt.Inline.Thresholds)
				}
				for _, v := range pt.Variants {
					check(e.file, where+" variant "+v.Name, kind, v.Thresholds)
				}
			}
		}
	}
	if checked == 0 {
		t.Error("no sample threshold was checked; this guard is checking nothing")
	}
}
