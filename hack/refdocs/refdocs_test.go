// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package main

import (
	"bytes"
	"go/ast"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"sigs.k8s.io/yaml"

	"github.com/baldwinSPC/glimmer-burnin/pkg/contract"
	"github.com/baldwinSPC/glimmer-burnin/pkg/runner"
)

const repoRoot = "../.."

// TestReferenceIsCurrent is the staleness gate: the committed pages under
// docs/reference must be exactly what the generator writes now. A change to an
// API type, a registered metric or a runner that forgot `make docs` fails here.
func TestReferenceIsCurrent(t *testing.T) {
	pages, err := render(repoRoot)
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(repoRoot, outDir)
	for name, want := range pages {
		got, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			t.Errorf("%s/%s is missing: run `make docs` and commit the result", outDir, name)
			continue
		}
		if !bytes.Equal(got, want) {
			t.Errorf("%s/%s is stale: run `make docs` and commit the result", outDir, name)
		}
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if _, ok := pages[e.Name()]; !ok {
			t.Errorf("%s/%s is not generated; the directory holds generated pages only (run `make docs`)", outDir, e.Name())
		}
	}
}

// TestCRDReferenceAgreesWithTheManifests holds the reference's reading of the
// markers to controller-gen's: at every level of every served version, the
// fields it documents, and which of them it calls required, must be exactly the
// properties and the required list of the generated CRD schema. A marker the
// reference misreads fails here rather than misleading a reader.
func TestCRDReferenceAgreesWithTheManifests(t *testing.T) {
	u, err := loadUniverse(repoRoot)
	if err != nil {
		t.Fatal(err)
	}
	files, _ := filepath.Glob(filepath.Join(repoRoot, "config", "crd", "*.yaml"))
	if len(files) == 0 {
		t.Fatal("no CRDs under config/crd")
	}
	checked := 0
	for _, f := range files {
		raw, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		var crd apiextensionsv1.CustomResourceDefinition
		if err := yaml.Unmarshal(raw, &crd); err != nil {
			t.Fatalf("%s: %v", f, err)
		}
		for _, v := range crd.Spec.Versions {
			var root *typeDecl
			for _, r := range u.roots(v.Name) {
				if r.decl.name == crd.Spec.Names.Kind {
					root = r.decl
				}
			}
			if root == nil {
				t.Errorf("%s %s: no root type in api/%s", crd.Spec.Names.Kind, v.Name, v.Name)
				continue
			}
			compareSchema(t, u, crd.Spec.Names.Kind+"."+v.Name, root, *v.Schema.OpenAPIV3Schema)
			checked++
		}
	}
	if checked < 2*len(files) {
		t.Errorf("checked %d versions across %d CRDs; expected every CRD at both versions", checked, len(files))
	}
}

func compareSchema(t *testing.T, u universe, path string, d *typeDecl, s apiextensionsv1.JSONSchemaProps) {
	t.Helper()
	if _, ok := d.spec.Type.(*ast.StructType); !ok {
		return
	}
	fields := u.fields(d)
	var gotNames, gotReq, wantNames []string
	for _, f := range fields {
		gotNames = append(gotNames, f.json)
		if f.required {
			gotReq = append(gotReq, f.json)
		}
	}
	for n := range s.Properties {
		wantNames = append(wantNames, n)
	}
	wantReq := append([]string(nil), s.Required...)
	sort.Strings(gotNames)
	sort.Strings(gotReq)
	sort.Strings(wantNames)
	sort.Strings(wantReq)
	if strings.Join(gotNames, ",") != strings.Join(wantNames, ",") {
		t.Errorf("%s: reference documents fields %v, the CRD has %v", path, gotNames, wantNames)
	}
	if strings.Join(gotReq, ",") != strings.Join(wantReq, ",") {
		t.Errorf("%s: reference marks %v required, the CRD requires %v", path, gotReq, wantReq)
	}
	for _, f := range fields {
		p, ok := s.Properties[f.json]
		if !ok || f.ref.decl == nil {
			continue
		}
		// Step through the containers the prefix describes.
		prefix := f.ref.prefix
		for prefix != "" {
			switch {
			case strings.HasPrefix(prefix, "[]"):
				if p.Items == nil || p.Items.Schema == nil {
					t.Errorf("%s.%s: the CRD has no item schema", path, f.json)
					prefix = "stop"
					continue
				}
				p = *p.Items.Schema
				prefix = prefix[2:]
			case strings.HasPrefix(prefix, "map["):
				if p.AdditionalProperties == nil || p.AdditionalProperties.Schema == nil {
					t.Errorf("%s.%s: the CRD has no map value schema", path, f.json)
					prefix = "stop"
					continue
				}
				p = *p.AdditionalProperties.Schema
				prefix = prefix[strings.Index(prefix, "]")+1:]
			default:
				prefix = "stop"
			}
		}
		if prefix == "stop" {
			continue
		}
		compareSchema(t, u, path+"."+f.json, f.ref.decl, p)
	}
}

// TestEveryRunnerHasMetadata: a runner directory added without its verdict
// entry, or an entry left behind by a removed runner, fails here.
func TestEveryRunnerHasMetadata(t *testing.T) {
	dirs, err := runnerDirs(repoRoot)
	if err != nil {
		t.Fatal(err)
	}
	have := map[string]bool{}
	for _, d := range dirs {
		have[d] = true
		m, ok := runners[d]
		if !ok {
			t.Errorf("runners/%s has no entry in hack/refdocs/runnermeta.go: add its Summary and the conditions under which it exits 1, 2 and 3", d)
			continue
		}
		if strings.TrimSpace(m.Summary) == "" {
			t.Errorf("runners/%s: empty Summary", d)
		}
	}
	for d := range runners {
		if !have[d] {
			t.Errorf("hack/refdocs/runnermeta.go describes runners/%s, which does not exist", d)
		}
	}
}

// A runner whose kind has no skip marker cannot skip: every exit 2 from it is
// an Error (pkg/runner.SkipMarkers). Metadata claiming a skip for it is wrong.
func TestSkipsOnlyWhereTheKindCanSkip(t *testing.T) {
	for d, m := range runners {
		markers, builtIn := runner.SkipMarkers[kindOfDir(d)]
		if builtIn && len(markers) == 0 && len(m.Skips) > 0 {
			t.Errorf("runners/%s lists Skips, but its kind has no skip marker, so an exit 2 from it is an Error", d)
		}
	}
}

// Composes is for names the scan cannot see. One it CAN see is a stale entry,
// and one that is not registered is a typo.
func TestComposedNamesAreRegisteredAndInvisibleToTheScan(t *testing.T) {
	for d, m := range runners {
		if len(m.Composes) == 0 {
			continue
		}
		s, err := scanRunner(repoRoot, d)
		if err != nil {
			t.Fatal(err)
		}
		for _, n := range m.Composes {
			if !isFixed(n) {
				t.Errorf("runners/%s Composes %q, which is not a registered metric", d, n)
			}
			if s.metrics[n] {
				t.Errorf("runners/%s Composes %q, but its source already names it; delete the entry", d, n)
			}
		}
	}
}

// Every registered name is accounted for: printed by some runner, composed by
// one, or derived by the operator. A metric registered with no producer is
// either a scan this generator cannot see (declare it) or a dead entry.
func TestEveryRegisteredMetricHasAProducer(t *testing.T) {
	dirs, err := runnerDirs(repoRoot)
	if err != nil {
		t.Fatal(err)
	}
	scans := map[string]runnerScan{}
	for _, d := range dirs {
		if scans[d], err = scanRunner(repoRoot, d); err != nil {
			t.Fatal(err)
		}
	}
	by := emitters(scans)
	for _, n := range contract.Registered() {
		_, derived := operatorDerived[n]
		_, gone := retired[n]
		if len(by[n]) > 0 && gone {
			t.Errorf("%q is in retired, but runners %v print it; delete the retired entry", n, by[n])
		}
		if derived && gone {
			t.Errorf("%q is both operatorDerived and retired", n)
		}
		if len(by[n]) == 0 && !derived && !gone {
			t.Errorf("%q is registered, but no runner source names it and it is not in operatorDerived; "+
				"declare it in runnermeta.go (Composes, operatorDerived or retired) so the metric reference can say who produces it", n)
		}
		if len(by[n]) > 0 && derived {
			t.Errorf("%q is in operatorDerived, but runners %v print it; delete the operatorDerived entry", n, by[n])
		}
	}
	for _, f := range contract.Families() {
		if len(by[f.Template.Name]) == 0 {
			t.Errorf("no runner source prints the %q family", f.Template.Name)
		}
	}
}

// The scan reads literals, so it is held to facts a reader can check in the
// READMEs: what it must find, and what it must NOT credit a runner with.
func TestScanFindsKnownFacts(t *testing.T) {
	cases := []struct {
		dir           string
		metrics, envs []string
		notMetrics    []string
	}{
		{dir: "nccl", metrics: []string{"busBandwidthGBs", "algBandwidthGBs", "miscompares"}, envs: []string{"BURNIN_DURATION_SECONDS", "BURNIN_PEER_HOST"}},
		{dir: "memory-stress", metrics: []string{"memoryErrors"}, envs: []string{"BURNIN_MEMORY_MB"}},
		// memory-bw's README: "Why memoryBandwidthGBs is not emitted". The
		// name appears in its source only as a JSON key of an artifact.
		{dir: "memory-bw", metrics: []string{"hostToDeviceBandwidthGBs"}, notMetrics: []string{"memoryBandwidthGBs", "pciBusId"}},
		{dir: "memory-bw-rocm", metrics: []string{"memoryBandwidthGBs"}},
		{dir: "gpu-burn", metrics: []string{"miscompares", "sustainedThroughputTflops", "xidEvents"}, envs: []string{"BURNIN_SOAK_MATRIX_N"}},
		// A key after a "\n" inside one format string.
		{dir: "memory-bw-rocm", metrics: []string{"peerLinksBelowFloor"}},
		// Shared emitters: the runner's own code calls them.
		{dir: "gpu-burn", metrics: []string{"kmsgSxidEvents", "kmsgOomKillEvents"}},
		{dir: "host-health", metrics: []string{"kmsgAerCorrectedEvents"}},
		{dir: "gpu-burn-rocm", metrics: []string{"amdRasUmcUeWindow", "amdRasXgmiWaflCeWindow"}},
		{dir: "clockprobe-rocm", metrics: []string{"amdRasGfxDeWindow"}},
		// It carries kmsg_watch.h for its own Xid watch, but never prints
		// the per-class counters.
		{dir: "clockprobe", notMetrics: []string{"kmsgSxidEvents"}},
	}
	for _, c := range cases {
		s, err := scanRunner(repoRoot, c.dir)
		if err != nil {
			t.Fatal(err)
		}
		for _, m := range c.metrics {
			if !s.metrics[m] {
				t.Errorf("runners/%s: the scan did not find %q", c.dir, m)
			}
		}
		for _, m := range c.notMetrics {
			if s.metrics[m] {
				t.Errorf("runners/%s: the scan credits it with %q, which it does not print", c.dir, m)
			}
		}
		for _, e := range c.envs {
			if !s.env[e] {
				t.Errorf("runners/%s: the scan did not find the variable %q", c.dir, e)
			}
		}
	}
}
