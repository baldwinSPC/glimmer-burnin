package main

import (
	"bytes"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/yaml"

	burninv1alpha1 "github.com/baldwinSPC/glimmer-burnin/api/v1alpha1"
	"github.com/baldwinSPC/glimmer-burnin/pkg/contract"
	"github.com/baldwinSPC/glimmer-burnin/pkg/hwcatalog"
	"github.com/baldwinSPC/glimmer-burnin/pkg/identity"
	"github.com/baldwinSPC/glimmer-burnin/pkg/runnerimages"
	"github.com/baldwinSPC/glimmer-burnin/pkg/verdict"
)

const profileUsage = `burnin profile — generate a profile for a named platform

USAGE
  burnin profile generate --platform NAME [--profile acceptance|extended|soak] [--gpus N] [--no-host-ecc] [--guide]
  burnin profile platforms

  Renders BurnInProfile objects (inline tests) from the hardware catalog:
  device count, the vendor's GPU resource request, and thresholds that need no
  baseline (peer spread across the node's devices, and limits the devices
  report about themselves). Every object is annotated
  burnin.<domain>/provenance: generated, and no threshold is a datasheet
  number: a datasheet value is a peak, not an acceptance bar.

  Without --profile, all three are written as one multi-document stream.
  --guide writes the platform's markdown quick-start instead (docs/platforms/).
  --gpus overrides the device count for a platform whose catalog entry does not
  state one (workstation cards default to 1).
  --no-host-ecc drops the host-memory test's DIMM ECC gate (dimmUncorrectedDelta)
  for hosts with no ECC memory or no EDAC driver, where it fails closed by
  design. The profile records that it was dropped in the annotation
  burnin.<domain>/host-ecc.
`

// Annotations every generated profile carries, naming where it came from.
func annPlatform() string { return identity.Key("platform") }
func annCatalog() string  { return identity.Key("catalog-part") }
func annDevices() string  { return identity.Key("device-count-source") }
func annHostECC() string  { return identity.Key("host-ecc") }

// hostECCNotJudged is annHostECC's value on a profile generated with
// --no-host-ecc: the verdict then says nothing about DIMM ECC, and the profile
// says so where a reader of the result can find it.
const hostECCNotJudged = "not judged: generated with --no-host-ecc, so memory-stress does not gate " + verdict.HostECCMetric

// genOptions are generator choices that change what a profile judges.
type genOptions struct {
	// noHostECC drops memory-stress's DIMM ECC gate (#1148).
	noHostECC bool
}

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
	var guide, noHostECC bool
	fs.StringVar(&name, "platform", "", "platform name")
	fs.StringVar(&which, "profile", "", "acceptance, extended or soak (default: all)")
	fs.BoolVar(&guide, "guide", false, "write the platform's quick-start guide (markdown) instead of the profiles")
	fs.IntVar(&gpus, "gpus", 0, "device count override")
	fs.BoolVar(&noHostECC, "no-host-ecc", false, "drop the host-memory DIMM ECC gate, for hosts with no ECC/EDAC")
	if err := fs.Parse(args); err != nil {
		return &exitErr{code: 2}
	}
	var out []byte
	var err error
	if guide {
		out, err = generateGuide(name, which, gpus)
	} else {
		out, err = generateProfilesWith(name, which, gpus, genOptions{noHostECC: noHostECC})
	}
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
	return generateProfilesWith(name, which, gpusOverride, genOptions{})
}

// generateProfilesWith is generateProfiles with the generator's options.
func generateProfilesWith(name, which string, gpusOverride int, opts genOptions) ([]byte, error) {
	r, err := resolvePlatform(name, which, gpusOverride)
	if err != nil {
		return nil, err
	}
	var buf bytes.Buffer
	for _, pk := range profileKinds {
		if which != "" && which != pk {
			continue
		}
		prof := buildProfile(name, pk, r.entry, r.count, r.countSrc, r.res, opts)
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

type resolved struct {
	entry    hwcatalog.Entry
	count    int
	countSrc string
	res      corev1.ResourceName
}

func resolvePlatform(name, which string, gpusOverride int) (resolved, error) {
	var pl *platform
	for i := range platforms {
		if platforms[i].name == name {
			pl = &platforms[i]
		}
	}
	if pl == nil {
		if name == "" {
			return resolved{}, errors.New("--platform is required; try: " + strings.Join(platformNames(), ", "))
		}
		hint := ""
		if name == "helios" {
			hint = " (helios has no entry in the hardware catalog, so its device count and resources cannot be stated without guessing)"
		}
		return resolved{}, fmt.Errorf("unknown platform %q%s; known: %s", name, hint, strings.Join(platformNames(), ", "))
	}
	if which != "" {
		found := false
		for _, k := range profileKinds {
			found = found || k == which
		}
		if !found {
			return resolved{}, fmt.Errorf("unknown --profile %q; one of %s", which, strings.Join(profileKinds, ", "))
		}
	}

	entry, ok := hwcatalog.Lookup(pl.vendor, pl.device)
	if !ok {
		return resolved{}, fmt.Errorf("platform %q names %s, which is not in the hardware catalog", name, hwcatalog.Key{Vendor: pl.vendor, Device: pl.device})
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
		return resolved{}, fmt.Errorf("the catalog does not state a device count for %q; pass --gpus", name)
	}
	resName := corev1.ResourceName("nvidia.com/gpu")
	if pl.vendor == hwcatalog.VendorAMD {
		resName = "amd.com/gpu"
	}

	return resolved{entry, count, countSrc, resName}, nil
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
		// Host RAM, which the catalog does not describe (it holds DEVICE memory),
		// so no size is set: the runner sizes its own region to 70 percent of
		// the smaller of the cgroup limit and MemAvailable, leaving headroom
		// against an OOM kill. There is no device-memory fill runner yet.
		{"host-memory", contract.KindMemoryStress, 900, false},
	},
	"soak": {
		{"host-health", contract.KindHostHealth, 30, false},
		{"thermal", contract.KindThermalSoak, 14400, true},
	},
}

// pcieLinkPlan is the degraded-PCIe-link check every generated profile
// carries: fingerprint-probe, gated per device class by verdict.PCIeLinkGates.
var pcieLinkPlan = testPlan{"pcie-links", contract.KindFingerprintProbe, 0, false}

// pcieLinkProbeAvailable reports whether fingerprint-probe has a default image.
// Until it does, a generated test of that kind would stop the run at plan time
// asking for spec.runner.image, so the plan is left out; the day a verified
// tag joins runnerimages' defaults, every generated profile carries the PCIe
// link gates with no further change here (hack/refdocs holds the goldens to
// that). A variable so a test can generate as if the image were published.
var pcieLinkProbeAvailable = func() bool {
	_, ok := runnerimages.Default(contract.KindFingerprintProbe)
	return ok
}

func buildProfile(platformName, pk string, e hwcatalog.Entry, count int, countSrc string, res corev1.ResourceName, opts genOptions) *burninv1alpha1.BurnInProfile {
	var tests []burninv1alpha1.ProfileTest
	droppedECC := false
	plans := profilePlans[pk]
	if pcieLinkProbeAvailable() {
		plans = append(slices.Clone(plans), pcieLinkPlan)
	}
	for _, tp := range plans {
		th := verdict.BaselineFreeGates(tp.kind)
		if opts.noHostECC && tp.kind == contract.KindMemoryStress {
			th = slices.DeleteFunc(th, func(t contract.Threshold) bool { return t.Metric == verdict.HostECCMetric })
			droppedECC = true
		}
		if tp.devices {
			th = append(th, contract.Threshold{Metric: "deviceCount", Comparison: contract.EQ, Value: fmt.Sprint(count)})
		}
		spec := burninv1alpha1.BurnInTestSpec{
			Kind:            tp.kind,
			Scope:           burninv1alpha1.ScopeNode,
			DurationSeconds: tp.duration,
			Thresholds:      th,
		}
		if tp.kind != contract.KindHostHealth && tp.kind != contract.KindMemoryStress && tp.kind != contract.KindFingerprintProbe {
			q := resource.MustParse(fmt.Sprint(count))
			spec.Resources = corev1.ResourceRequirements{Limits: corev1.ResourceList{res: q}}
		}
		if tp.kind == contract.KindHostHealth {
			spec.Runner = kernelLogGrant()
		}
		if tp.kind == contract.KindFingerprintProbe {
			spec.Runner = hostSysfsGrant()
		}
		tests = append(tests, burninv1alpha1.ProfileTest{Inline: &spec})
	}
	ann := map[string]string{
		annProvenance(): "generated",
		annPlatform():   platformName,
		annCatalog():    fmt.Sprintf("%s (%s)", e.Model, e.Key),
		annDevices():    countSrc,
	}
	if droppedECC {
		ann[annHostECC()] = hostECCNotJudged
	}
	return &burninv1alpha1.BurnInProfile{
		TypeMeta:   metav1.TypeMeta{APIVersion: burninv1alpha1.GroupVersion.String(), Kind: "BurnInProfile"},
		ObjectMeta: metav1.ObjectMeta{Name: platformName + "-" + pk, Annotations: ann},
		Spec:       burninv1alpha1.BurnInProfileSpec{Tests: tests},
	}
}

// kernelLogGrant is the three-part /dev/kmsg grant node-acceptance.yaml's
// host-fault-counters test carries: privileged, uid 0 and the character
// device mounted. host-health's xidEvents gate is Required, and without a
// readable kernel log the runner omits the metric (xid_source=none) rather
// than report a false zero, so a generated host-health test without the grant
// failed closed on every node that runs no node agent, healthy or not.
func kernelLogGrant() *burninv1alpha1.RunnerSpec {
	root := int64(0)
	charDev := corev1.HostPathCharDev
	return &burninv1alpha1.RunnerSpec{
		Privileged: true,
		RunAsUser:  &root,
		HostPaths: []burninv1alpha1.HostPathMount{
			{Path: "/dev/kmsg", MountPath: "/dev/kmsg", Type: &charDev},
		},
	}
}

// hostSysfsGrant is the read-only /sys mount config/samples/fingerprint-probe.yaml
// carries. Without it the probe reads no PCI tree and ends in an Error.
func hostSysfsGrant() *burninv1alpha1.RunnerSpec {
	dir := corev1.HostPathDirectory
	readOnly := true
	return &burninv1alpha1.RunnerSpec{
		HostPaths: []burninv1alpha1.HostPathMount{
			{Path: "/sys", MountPath: "/host/sys", ReadOnly: &readOnly, Type: &dir},
		},
	}
}

// generateGuide renders the platform's quick-start from the same data as the
// profiles, so the two cannot drift: the device count, resource name and every
// gate the guide lists are read out of the generated objects.
func generateGuide(name, _ string, gpusOverride int) ([]byte, error) {
	r, err := resolvePlatform(name, "", gpusOverride)
	if err != nil {
		return nil, err
	}
	e := r.entry
	var b bytes.Buffer
	fmt.Fprintf(&b, "<!-- GENERATED by `burnin profile generate --platform %s --guide`. Do not edit; regenerate. -->\n\n", name)
	fmt.Fprintf(&b, "# Acceptance in 30 minutes: %s\n\n", name)
	fmt.Fprintf(&b, "Part: %s (PCI `%s`). Devices per node: **%d** (%s).\n", e.Model, e.Key, r.count, r.countSrc)
	fmt.Fprintf(&b, "GPU resource requested: `%s`.\n\n", r.res)
	b.WriteString("These profiles carry no baseline. Their gates compare a node with itself (peer spread across its\n")
	b.WriteString("devices) and with limits its own devices report. The numbers are loose defaults, not measurements;\n")
	b.WriteString("after the first fleet runs, pin your own with `burnin baseline`.\n\n")
	b.WriteString("## Steps\n\n")
	fmt.Fprintf(&b, "1. Generate and apply: `burnin profile generate --platform %s | kubectl apply -f -`\n", name)
	fmt.Fprintf(&b, "2. Start the acceptance run (about 15 minutes of test time): create a `BurnInRun` with `profileRef: %s-acceptance` and `target.nodeNames: [<node>]`.\n", name)
	b.WriteString("3. Read the result: `kubectl burnin report --run <namespace>/<name>`. Every violation is classified as hardware, not measured, or profile error.\n")
	fmt.Fprintf(&b, "4. For a longer look run `%s-extended` (about 90 minutes) or `%s-soak` (4 hours).\n\n", name, name)
	b.WriteString("## What the acceptance profile checks\n\n")
	b.WriteString("| kind | seconds | gate | applicability |\n|---|---|---|---|\n")
	prof := buildProfile(name, "acceptance", e, r.count, r.countSrc, r.res, genOptions{})
	for _, pt := range prof.Spec.Tests {
		for _, th := range pt.Inline.Thresholds {
			app := string(th.Applicability)
			if app == "" {
				app = "Required"
			}
			fmt.Fprintf(&b, "| `%s` | %d | `%s %s %s` | %s |\n", pt.Inline.Kind, pt.Inline.DurationSeconds, th.Metric, th.Comparison, th.Value, app)
		}
	}
	b.WriteString("\n`RequiredIfMeasurable` gates are skipped, and reported as not evaluated, where the driver does not expose the figure. ")
	b.WriteString("`extended` adds a thermal soak and a host-memory stress run; host memory is sized by the runner itself (70 percent of what is available), because the catalog describes device memory.\n")
	b.WriteString("Its DIMM ECC gate (`" + verdict.HostECCMetric + "`) fails closed on a host with no EDAC memory controller, which includes any host without ECC memory: such a host has not shown that its DIMMs are healthy. ")
	b.WriteString("For those hosts, generate with `--no-host-ecc`, which drops the gate and records that in the profile's annotations.\n")
	return b.Bytes(), nil
}
