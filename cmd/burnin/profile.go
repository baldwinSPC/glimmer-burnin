package main

import (
	"bytes"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/yaml"

	burninv1alpha1 "github.com/baldwinSPC/glimmer-burnin/api/v1alpha1"
	"github.com/baldwinSPC/glimmer-burnin/pkg/contract"
	"github.com/baldwinSPC/glimmer-burnin/pkg/hwcatalog"
	"github.com/baldwinSPC/glimmer-burnin/pkg/verdict"
)

const profileUsage = `burnin profile — generate a profile for a named platform

USAGE
  burnin profile generate --platform NAME [--profile acceptance|extended|soak] [--gpus N]
  burnin profile platforms

  Renders BurnInProfile objects (inline tests) from the hardware catalog:
  device count, the vendor's GPU resource request, and thresholds that need no
  baseline (peer spread across the node's devices, and limits the devices
  report about themselves). Every object is annotated
  burnin.glimmer.ai/provenance: generated, and no threshold is a datasheet
  number: a datasheet value is a peak, not an acceptance bar.

  Without --profile, all three are written as one multi-document stream.
  --gpus overrides the device count for a platform whose catalog entry does not
  state one (workstation cards default to 1).
`

// profileDefaults are the generator's own choices, as opposed to catalog facts.
const (
	annProvenance = "burnin.glimmer.ai/provenance"
	annPlatform   = "burnin.glimmer.ai/platform"
	annCatalog    = "burnin.glimmer.ai/catalog-part"
	annDevices    = "burnin.glimmer.ai/device-count-source"
)

// platform names a catalog part and the device count the generator assumes when
// the catalog does not state one.
type platform struct {
	name       string
	vendor     uint16
	device     uint16
	defaultGPU int
}

// platforms is every name #770 lists that the catalog can back. helios is
// deliberately absent: it has no catalog entry, and a profile for a part nobody
// has written down would invent its device count and resources.
var platforms = []platform{
	{"rtx-6000-ada", hwcatalog.VendorNVIDIA, 0x26b1, 1},
	{"rtx-pro-6000", hwcatalog.VendorNVIDIA, 0x2bb5, 1},
	{"hgx-h100", hwcatalog.VendorNVIDIA, 0x2330, 0},
	{"hgx-h200", hwcatalog.VendorNVIDIA, 0x2335, 0},
	{"hgx-b200", hwcatalog.VendorNVIDIA, 0x2901, 0},
	{"hgx-b300", hwcatalog.VendorNVIDIA, 0x3182, 0},
	{"gb200-nvl72", hwcatalog.VendorNVIDIA, 0x2941, 0},
	{"gb300-nvl72", hwcatalog.VendorNVIDIA, 0x31c2, 0},
	{"mi300x-8", hwcatalog.VendorAMD, 0x74a1, 8},
	{"mi325x-8", hwcatalog.VendorAMD, 0x74a5, 8},
	{"mi355x-8", hwcatalog.VendorAMD, 0x75a3, 8},
}

func platformNames() []string {
	var n []string
	for _, p := range platforms {
		n = append(n, p.name)
	}
	return n
}

func runProfile(args []string) error {
	if len(args) == 0 {
		fmt.Fprint(os.Stderr, profileUsage)
		return &exitErr{code: 2}
	}
	switch args[0] {
	case "platforms":
		fmt.Println(strings.Join(platformNames(), "\n"))
		return nil
	case "generate":
		return runProfileGenerate(args[1:], os.Stdout)
	case "-h", "--help", "help":
		fmt.Print(profileUsage)
		return nil
	}
	fmt.Fprint(os.Stderr, profileUsage)
	return &exitErr{code: 2}
}

func runProfileGenerate(args []string, w io.Writer) error {
	fs := flag.NewFlagSet("profile generate", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	fs.Usage = func() { fmt.Fprint(os.Stderr, profileUsage) }
	var name, which string
	var gpus int
	fs.StringVar(&name, "platform", "", "platform name")
	fs.StringVar(&which, "profile", "", "acceptance, extended or soak (default: all)")
	fs.IntVar(&gpus, "gpus", 0, "device count override")
	if err := fs.Parse(args); err != nil {
		return &exitErr{code: 2}
	}
	out, err := generateProfiles(name, which, gpus)
	if err != nil {
		return err
	}
	_, err = w.Write(out)
	return err
}

var profileKinds = []string{"acceptance", "extended", "soak"}

// generateProfiles renders the requested profiles for a platform as a
// multi-document YAML stream. It is pure, so a golden test can pin its output.
func generateProfiles(name, which string, gpusOverride int) ([]byte, error) {
	var pl *platform
	for i := range platforms {
		if platforms[i].name == name {
			pl = &platforms[i]
		}
	}
	if pl == nil {
		if name == "" {
			return nil, errors.New("--platform is required; try: " + strings.Join(platformNames(), ", "))
		}
		hint := ""
		if name == "helios" {
			hint = " (helios has no entry in the hardware catalog, so its device count and resources cannot be stated without guessing)"
		}
		return nil, fmt.Errorf("unknown platform %q%s; known: %s", name, hint, strings.Join(platformNames(), ", "))
	}
	if which != "" {
		found := false
		for _, k := range profileKinds {
			found = found || k == which
		}
		if !found {
			return nil, fmt.Errorf("unknown --profile %q; one of %s", which, strings.Join(profileKinds, ", "))
		}
	}

	entry, ok := hwcatalog.Lookup(pl.vendor, pl.device)
	if !ok {
		return nil, fmt.Errorf("platform %q names %s, which is not in the hardware catalog", name, hwcatalog.Key{Vendor: pl.vendor, Device: pl.device})
	}
	count, countSrc := pl.defaultGPU, "generator default for a single-device platform"
	if pl.defaultGPU != 0 && pl.vendor == hwcatalog.VendorAMD {
		countSrc = "generator default: eight OAM modules per node, as in the platform name"
	}
	if g := entry.Platform.GPUsPerNode; g.Known() && g.Value > 0 {
		count, countSrc = g.Value, "hwcatalog "+g.Provenance.String()+": "+g.Source
	}
	if gpusOverride > 0 {
		count, countSrc = gpusOverride, "--gpus"
	}
	if count == 0 {
		return nil, fmt.Errorf("the catalog does not state a device count for %q; pass --gpus", name)
	}
	resName := corev1.ResourceName("nvidia.com/gpu")
	if pl.vendor == hwcatalog.VendorAMD {
		resName = "amd.com/gpu"
	}

	var buf bytes.Buffer
	for _, pk := range profileKinds {
		if which != "" && which != pk {
			continue
		}
		prof := buildProfile(name, pk, entry, count, countSrc, resName)
		b, err := yaml.Marshal(prof)
		if err != nil {
			return nil, err
		}
		if buf.Len() > 0 {
			buf.WriteString("---\n")
		}
		fmt.Fprintf(&buf, "# GENERATED by `burnin profile generate --platform %s`. Do not edit; regenerate.\n", name)
		buf.WriteString("# Thresholds are baseline-free (peer spread, device-reported limits) and are\n")
		buf.WriteString("# loose defaults, not measurements. Pin site numbers with `burnin baseline`.\n")
		buf.Write(b)
	}
	return buf.Bytes(), nil
}

type testPlan struct {
	name     string
	kind     contract.TestKind
	duration int32
	// devices says whether the kind prints deviceCount, so the count can be gated.
	devices bool
}

var profilePlans = map[string][]testPlan{
	"acceptance": {
		{"host-health", contract.KindHostHealth, 30, false},
		{"clock", contract.KindClockProbe, 300, true},
		{"burn", contract.KindGPUBurn, 600, true},
	},
	"extended": {
		{"host-health", contract.KindHostHealth, 30, false},
		{"clock", contract.KindClockProbe, 600, true},
		{"burn", contract.KindGPUBurn, 1800, true},
		{"thermal", contract.KindThermalSoak, 1800, true},
	},
	"soak": {
		{"host-health", contract.KindHostHealth, 30, false},
		{"thermal", contract.KindThermalSoak, 14400, true},
	},
}

func buildProfile(platformName, pk string, e hwcatalog.Entry, count int, countSrc string, res corev1.ResourceName) *burninv1alpha1.BurnInProfile {
	var tests []burninv1alpha1.ProfileTest
	for _, tp := range profilePlans[pk] {
		th := verdict.BaselineFreeGates(tp.kind)
		if tp.devices {
			th = append(th, contract.Threshold{Metric: "deviceCount", Comparison: contract.EQ, Value: fmt.Sprint(count)})
		}
		spec := burninv1alpha1.BurnInTestSpec{
			Kind:            tp.kind,
			Scope:           burninv1alpha1.ScopeNode,
			DurationSeconds: tp.duration,
			Thresholds:      th,
		}
		if tp.kind != contract.KindHostHealth {
			q := resource.MustParse(fmt.Sprint(count))
			spec.Resources = corev1.ResourceRequirements{Limits: corev1.ResourceList{res: q}}
		}
		tests = append(tests, burninv1alpha1.ProfileTest{Inline: &spec})
	}
	return &burninv1alpha1.BurnInProfile{
		TypeMeta: metav1.TypeMeta{APIVersion: burninv1alpha1.GroupVersion.String(), Kind: "BurnInProfile"},
		ObjectMeta: metav1.ObjectMeta{
			Name: platformName + "-" + pk,
			Annotations: map[string]string{
				annProvenance: "generated",
				annPlatform:   platformName,
				annCatalog:    fmt.Sprintf("%s (%s)", e.Model, e.Key),
				annDevices:    countSrc,
			},
		},
		Spec: burninv1alpha1.BurnInProfileSpec{Tests: tests},
	}
}
