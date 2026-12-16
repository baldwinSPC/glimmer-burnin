package v1alpha1_test

import (
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/serializer/json"

	burninv1alpha1 "github.com/baldwinSPC/glimmer-burnin/api/v1alpha1"
	"github.com/baldwinSPC/glimmer-burnin/pkg/verdict"
)

// The annotations that mark a sample's thresholds as predicted from vendor
// specification figures rather than measured on the hardware.
const (
	provenanceAnnotation = "burnin.glimmer.ai/provenance"
	basisAnnotation      = "burnin.glimmer.ai/basis"
	provenancePredicted  = "predicted"
)

// predictedProfiles are the profiles written ahead of hardware. Listed rather
// than globbed alone, so a file that is renamed or deleted fails here instead
// of the sweep silently checking one fewer.
var predictedProfiles = map[string]string{
	"predicted-mi300x-8.yaml":         "mi300x-8",
	"predicted-mi325x-8.yaml":         "mi325x-8",
	"predicted-mi355x-8.yaml":         "mi355x-8",
	"predicted-hgx-h100.yaml":         "hgx-h100",
	"predicted-hgx-h200.yaml":         "hgx-h200",
	"predicted-hgx-b200.yaml":         "hgx-b200",
	"predicted-hgx-b300.yaml":         "hgx-b300",
	"predicted-gb300-nvl72-tray.yaml": "gb300-nvl72-tray",
	// One compute tray under `burnin run`, one profile per GB300 issue group.
	"predicted-gb300-tray-inventory.yaml": "gb300-tray-inventory",
	"predicted-gb300-tray-host.yaml":      "gb300-tray-host",
	"predicted-gb300-tray-nvlink.yaml":    "gb300-tray-nvlink",
	"predicted-gb300-tray-hbm.yaml":       "gb300-tray-hbm",
	"predicted-gb300-tray-fp4.yaml":       "gb300-tray-fp4",
}

// TestPredictedProfiles holds every config/samples/predicted-*.yaml file to
// the bar a profile written before first contact has to meet.
//
// A predicted threshold is a guess from a datasheet. The danger is not that it
// is a guess — it is that, once applied, a verdict from it reads exactly like
// one from a measured floor. So every object in these files must say, in a
// form a tool can read, that it is predicted and from what. And because these
// profiles will be applied for the first time on hardware nobody here has
// seen, each must be self-contained (no testRef into another sample) and lint
// clean against the kind that will run it.
func TestPredictedProfiles(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := burninv1alpha1.AddToScheme(scheme); err != nil {
		t.Fatalf("AddToScheme: %v", err)
	}
	decoder := json.NewSerializerWithOptions(
		json.DefaultMetaFactory, scheme, scheme,
		json.SerializerOptions{Yaml: true, Strict: true},
	)

	samples := filepath.Join("..", "..", "config", "samples")
	files, err := filepath.Glob(filepath.Join(samples, "predicted-*.yaml"))
	if err != nil {
		t.Fatalf("glob: %v", err)
	}
	found := map[string]bool{}
	for _, f := range files {
		found[filepath.Base(f)] = true
	}
	for name := range predictedProfiles {
		if !found[name] {
			t.Errorf("predicted profile %s is missing from config/samples", name)
		}
	}
	for name := range found {
		if _, ok := predictedProfiles[name]; !ok {
			t.Errorf("%s is not listed in predictedProfiles; add it so it is checked by name", name)
		}
	}

	// Names used by every other sample, so a predicted object cannot shadow one
	// when the whole directory is applied.
	otherNames := map[string]string{}
	all, err := filepath.Glob(filepath.Join(samples, "*.yaml"))
	if err != nil {
		t.Fatalf("glob: %v", err)
	}
	for _, f := range all {
		if strings.HasPrefix(filepath.Base(f), "predicted-") {
			continue
		}
		for _, obj := range decodeAll(t, decoder, f) {
			o, err := meta.Accessor(obj)
			if err != nil {
				continue
			}
			otherNames[kindOf(obj)+"/"+o.GetName()] = filepath.Base(f)
		}
	}

	names := make([]string, 0, len(predictedProfiles))
	for n := range predictedProfiles {
		names = append(names, n)
	}
	sort.Strings(names)

	for _, name := range names {
		t.Run(name, func(t *testing.T) {
			objs := decodeAll(t, decoder, filepath.Join(samples, name))
			tests := map[string]*burninv1alpha1.BurnInTest{}
			var profiles []*burninv1alpha1.BurnInProfile
			gates := 0

			for _, obj := range objs {
				o, err := meta.Accessor(obj)
				if err != nil {
					t.Errorf("decoded a %T, which carries no metadata: %v", obj, err)
					continue
				}
				where := kindOf(obj) + " " + o.GetName()
				ann := o.GetAnnotations()
				if got := ann[provenanceAnnotation]; got != provenancePredicted {
					t.Errorf("%s: annotation %s is %q, want %q — a predicted threshold must say it is one",
						where, provenanceAnnotation, got, provenancePredicted)
				}
				if strings.TrimSpace(ann[basisAnnotation]) == "" {
					t.Errorf("%s: annotation %s is empty — say which vendor figures the thresholds come from",
						where, basisAnnotation)
				}
				if prev, ok := otherNames[kindOf(obj)+"/"+o.GetName()]; ok {
					t.Errorf("%s: the same name is already used in %s", where, prev)
				}

				switch v := obj.(type) {
				case *burninv1alpha1.BurnInTest:
					tests[v.Name] = v
					gates += len(v.Spec.Thresholds)
					for _, p := range verdict.ValidateThresholdsForKind(v.Spec.Kind, v.Spec.Thresholds) {
						t.Errorf("%s (kind %s): %s", where, v.Spec.Kind, p.Error())
					}
				case *burninv1alpha1.BurnInProfile:
					profiles = append(profiles, v)
				default:
					t.Errorf("%s: a predicted profile file holds only BurnInTests and one BurnInProfile", where)
				}
			}

			if len(profiles) != 1 {
				t.Fatalf("found %d BurnInProfiles, want exactly 1", len(profiles))
			}
			p := profiles[0]
			if p.Name != predictedProfiles[name] {
				t.Errorf("BurnInProfile is named %q, want %q", p.Name, predictedProfiles[name])
			}
			for i, pt := range p.Spec.Tests {
				var kind burninv1alpha1.TestKind
				switch {
				case pt.Inline != nil:
					kind = pt.Inline.Kind
					gates += len(pt.Inline.Thresholds)
					for _, pr := range verdict.ValidateThresholdsForKind(kind, pt.Inline.Thresholds) {
						t.Errorf("profile test[%d] inline (kind %s): %s", i, kind, pr.Error())
					}
				case pt.TestRef != "":
					bt, ok := tests[pt.TestRef]
					if !ok {
						t.Errorf("profile test[%d] references %q, which is not declared in this file — "+
							"a predicted profile must apply on its own", i, pt.TestRef)
						continue
					}
					kind = bt.Spec.Kind
				default:
					t.Errorf("profile test[%d] has neither testRef nor inline", i)
					continue
				}
				for _, v := range pt.Variants {
					gates += len(v.Thresholds)
					for _, pr := range verdict.ValidateThresholdsForKind(kind, v.Thresholds) {
						t.Errorf("profile test[%d] variant %q (kind %s): %s", i, v.Name, kind, pr.Error())
					}
				}
			}
			if gates == 0 {
				t.Error("no threshold at all — a predicted profile with nothing gated predicts nothing")
			}
		})
	}
}

func decodeAll(t *testing.T, decoder runtime.Decoder, file string) []runtime.Object {
	t.Helper()
	raw, err := os.ReadFile(file)
	if err != nil {
		t.Fatalf("read %s: %v", file, err)
	}
	var out []runtime.Object
	for i, doc := range splitYAMLDocuments(string(raw)) {
		obj, _, err := decoder.Decode([]byte(doc), nil, nil)
		if err != nil {
			t.Errorf("%s document %d does not decode: %v", filepath.Base(file), i+1, err)
			continue
		}
		out = append(out, obj)
	}
	return out
}

func kindOf(obj runtime.Object) string {
	switch obj.(type) {
	case *burninv1alpha1.BurnInTest:
		return "BurnInTest"
	case *burninv1alpha1.BurnInProfile:
		return "BurnInProfile"
	default:
		return obj.GetObjectKind().GroupVersionKind().Kind
	}
}
