package v1beta1_test

import (
	"bytes"
	"encoding/json"
	"math/rand"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/api/apitesting/fuzzer"
	"k8s.io/apimachinery/pkg/api/resource"
	metafuzzer "k8s.io/apimachinery/pkg/apis/meta/fuzzer"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/runtime/serializer"
	"k8s.io/apimachinery/pkg/util/intstr"
	"sigs.k8s.io/randfill"

	sigsjson "sigs.k8s.io/json"

	"github.com/baldwinSPC/glimmer-burnin/api/v1alpha1"
	"github.com/baldwinSPC/glimmer-burnin/api/v1beta1"
)

// The apiserver converts between v1alpha1 and v1beta1 with strategy None: it
// rewrites apiVersion, then decodes into the target version and PRUNES every
// field that version's schema does not have. So "conversion is lossless" means
// exactly this: an object of either version, serialised, relabelled as the
// other version and decoded STRICTLY (an unknown field is an error, standing in
// for the pruning that would silently drop it), serialises back to the same
// bytes — and the same again on the way home.
//
// Today the types are aliases and this cannot fail field by field. It is here
// for the day they are not: the first change that makes the versions differ
// fails this test for every kind it touches, which is the moment a conversion
// strategy has to be decided (docs/api-versioning.md).

// pair is one kind in both versions.
type pair struct {
	kind        string
	alpha, beta func() runtime.Object
}

var kinds = []pair{
	{"BurnInTest", func() runtime.Object { return &v1alpha1.BurnInTest{} }, func() runtime.Object { return &v1beta1.BurnInTest{} }},
	{"BurnInProfile", func() runtime.Object { return &v1alpha1.BurnInProfile{} }, func() runtime.Object { return &v1beta1.BurnInProfile{} }},
	{"BurnInRun", func() runtime.Object { return &v1alpha1.BurnInRun{} }, func() runtime.Object { return &v1beta1.BurnInRun{} }},
	{"BurnInSchedule", func() runtime.Object { return &v1alpha1.BurnInSchedule{} }, func() runtime.Object { return &v1beta1.BurnInSchedule{} }},
	{"BurnInSink", func() runtime.Object { return &v1alpha1.BurnInSink{} }, func() runtime.Object { return &v1beta1.BurnInSink{} }},
	{"BurnInBaseline", func() runtime.Object { return &v1alpha1.BurnInBaseline{} }, func() runtime.Object { return &v1beta1.BurnInBaseline{} }},
	{"BurnInPolicy", func() runtime.Object { return &v1alpha1.BurnInPolicy{} }, func() runtime.Object { return &v1beta1.BurnInPolicy{} }},
	{"BurnInFacilityCeiling", func() runtime.Object { return &v1alpha1.BurnInFacilityCeiling{} }, func() runtime.Object { return &v1beta1.BurnInFacilityCeiling{} }},
	{"NodeFingerprint", func() runtime.Object { return &v1alpha1.NodeFingerprint{} }, func() runtime.Object { return &v1beta1.NodeFingerprint{} }},
	{"BurnInResult", func() runtime.Object { return &v1alpha1.BurnInResult{} }, func() runtime.Object { return &v1beta1.BurnInResult{} }},
}

// TestEveryKindIsCovered keeps the table above honest: a kind registered in
// either scheme but missing here would never be round-tripped.
// metaKinds are the option and event types every scheme.Builder registers
// alongside a group's own kinds.
var metaKinds = map[string]bool{
	"WatchEvent": true, "ListOptions": true, "GetOptions": true, "DeleteOptions": true,
	"CreateOptions": true, "UpdateOptions": true, "PatchOptions": true,
}

func TestEveryKindIsCovered(t *testing.T) {
	covered := map[string]bool{}
	for _, k := range kinds {
		covered[k.kind] = true
	}
	for _, v := range []struct {
		gv  schema.GroupVersion
		add func(*runtime.Scheme) error
	}{{v1alpha1.GroupVersion, v1alpha1.AddToScheme}, {v1beta1.GroupVersion, v1beta1.AddToScheme}} {
		s := runtime.NewScheme()
		if err := v.add(s); err != nil {
			t.Fatal(err)
		}
		for kind := range s.KnownTypes(v.gv) {
			if strings.HasSuffix(kind, "List") || metaKinds[kind] {
				continue
			}
			if !covered[kind] {
				t.Errorf("%s is registered in %s but has no round-trip case", kind, v.gv.Version)
			}
		}
	}
	if len(kinds) != 10 {
		t.Errorf("expected 10 kinds, have %d — update this count only together with the table", len(kinds))
	}
}

func filler(seed int64) *randfill.Filler {
	s := runtime.NewScheme()
	codecs := serializer.NewCodecFactory(s)
	return fuzzer.FuzzerFor(fuzzer.MergeFuzzerFuncs(metafuzzer.Funcs, func(serializer.CodecFactory) []interface{} {
		return []interface{}{
			// Quantity's internals are unexported; a randomly filled one is not
			// a value any client could have sent.
			func(q *resource.Quantity, c randfill.Continue) {
				*q = *resource.NewQuantity(c.Int63n(1<<40), resource.DecimalSI)
			},
			// A zero Time serialises as null, so a filler that produced one
			// would never exercise a timestamp. Whole seconds, because that
			// is all the wire format carries.
			func(tm *metav1.Time, c randfill.Continue) {
				*tm = metav1.Unix(1+c.Int63n(4e9), 0)
			},
			func(v *intstr.IntOrString, c randfill.Continue) {
				if c.Bool() {
					*v = intstr.FromInt32(c.Int31())
				} else {
					*v = intstr.FromString(c.String(0))
				}
			},
		}
	}), rand.NewSource(seed), codecs).NilChance(0.1)
}

// relabel serialises obj with the given apiVersion and kind, which is all
// strategy None changes.
func relabel(t *testing.T, obj runtime.Object, apiVersion, kind string) []byte {
	t.Helper()
	raw, err := json.Marshal(obj)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatalf("unmarshal to map: %v", err)
	}
	m["apiVersion"], m["kind"] = apiVersion, kind
	out, err := json.Marshal(m)
	if err != nil {
		t.Fatalf("marshal map: %v", err)
	}
	return out
}

// strictInto decodes into obj and fails on any field obj does not know — the
// field the apiserver would prune.
func strictInto(t *testing.T, raw []byte, obj runtime.Object, what string) {
	t.Helper()
	strict, err := sigsjson.UnmarshalStrict(raw, obj)
	if err != nil {
		t.Fatalf("%s: decode: %v", what, err)
	}
	if len(strict) > 0 {
		t.Fatalf("%s: the target version would PRUNE these fields: %v", what, strict)
	}
}

func TestRoundTripAlphaBetaAlpha(t *testing.T) {
	const iterations = 1000
	for _, k := range kinds {
		t.Run(k.kind, func(t *testing.T) {
			f := filler(int64(len(k.kind)) * 7919)
			schema := crdSchema(t, k.kind, "v1alpha1")
			seen := map[string]bool{}
			for i := 0; i < iterations; i++ {
				orig := k.alpha()
				f.Fill(orig)

				asAlpha := relabel(t, orig, "burnin.glimmer.ai/v1alpha1", k.kind)
				observe(t, schema, asAlpha, seen)
				beta := k.beta()
				strictInto(t, relabel(t, orig, "burnin.glimmer.ai/v1beta1", k.kind), beta, "alpha→beta")

				back := k.alpha()
				strictInto(t, relabel(t, beta, "burnin.glimmer.ai/v1alpha1", k.kind), back, "beta→alpha")

				if got := relabel(t, back, "burnin.glimmer.ai/v1alpha1", k.kind); !bytes.Equal(asAlpha, got) {
					t.Fatalf("iteration %d: alpha→beta→alpha changed the object\n before: %s\n after:  %s", i, asAlpha, got)
				}
			}
			// A filler that left fields empty would make the comparison
			// vacuous for them, so every field of the CRD schema must have
			// been populated by at least one iteration.
			requireCovered(t, schema, seen)
		})
	}
}

// The reverse direction is the one a v1beta1 client exercises against v1alpha1
// storage: every write it makes is stored as v1alpha1 and read back.
func TestRoundTripBetaAlphaBeta(t *testing.T) {
	const iterations = 1000
	for _, k := range kinds {
		t.Run(k.kind, func(t *testing.T) {
			f := filler(int64(len(k.kind)) * 104729)
			schema := crdSchema(t, k.kind, "v1beta1")
			seen := map[string]bool{}
			for i := 0; i < iterations; i++ {
				orig := k.beta()
				f.Fill(orig)

				asBeta := relabel(t, orig, "burnin.glimmer.ai/v1beta1", k.kind)
				observe(t, schema, asBeta, seen)
				alpha := k.alpha()
				strictInto(t, relabel(t, orig, "burnin.glimmer.ai/v1alpha1", k.kind), alpha, "beta→alpha")

				back := k.beta()
				strictInto(t, relabel(t, alpha, "burnin.glimmer.ai/v1beta1", k.kind), back, "alpha→beta")

				if got := relabel(t, back, "burnin.glimmer.ai/v1beta1", k.kind); !bytes.Equal(asBeta, got) {
					t.Fatalf("iteration %d: beta→alpha→beta changed the object\n before: %s\n after:  %s", i, asBeta, got)
				}
			}
			requireCovered(t, schema, seen)
		})
	}
}

// The harness itself: a field one version does not have must fail strictInto,
// or every passing round trip above proves nothing.
func TestStrictDecodeCatchesAPrunedField(t *testing.T) {
	raw := []byte(`{"apiVersion":"burnin.glimmer.ai/v1beta1","kind":"BurnInRun","spec":{"profileRef":"p","notAField":1}}`)
	strict, err := sigsjson.UnmarshalStrict(raw, &v1beta1.BurnInRun{})
	if err != nil {
		t.Fatal(err)
	}
	if len(strict) == 0 {
		t.Fatal("an unknown field decoded without a strict error; the round-trip tests cannot see pruning")
	}
}
