//go:build unix

package simdevice

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"

	"github.com/baldwinSPC/glimmer-burnin/pkg/contract"
	"github.com/baldwinSPC/glimmer-burnin/pkg/hostinfo"
	"github.com/baldwinSPC/glimmer-burnin/pkg/hwcatalog"
	"github.com/baldwinSPC/glimmer-burnin/pkg/runner"
)

func build(t *testing.T, p Part, faults ...Fault) *Node {
	t.Helper()
	n, err := Build(t.TempDir(), p, faults...)
	if err != nil {
		t.Fatal(err)
	}
	return n
}

// The bare-metal CLI's host probe reads every simulated node as the part it
// is: the right number of accelerators, the right vendor, the right PCI ID.
// This is what `burnin run` resolves a runner image from.
func TestHostinfoSeesEverySimulatedPart(t *testing.T) {
	for _, p := range Parts {
		t.Run(p.Name, func(t *testing.T) {
			n := build(t, p)
			h := hostinfo.Probe(hostinfo.Options{SysfsRoot: n.SysfsRoot(), ProcRoot: n.ProcRoot(), EtcRoot: n.EtcRoot()})
			if len(h.Accelerators) != p.GPUs {
				t.Fatalf("hostinfo found %d accelerators, want %d: %+v", len(h.Accelerators), p.GPUs, h.Accelerators)
			}
			for _, a := range h.Accelerators {
				if a.Vendor != p.Vendor() || a.DeviceID != fmt.Sprintf("0x%04x", p.DeviceID) {
					t.Errorf("accelerator %s = %s:%s, want %s:0x%04x", a.PCIAddress, a.Vendor, a.DeviceID, p.Vendor(), p.DeviceID)
				}
			}
			if h.Kernel == "" || h.MemoryBytes == 0 {
				t.Errorf("procfs was not read: kernel %q, memory %d", h.Kernel, h.MemoryBytes)
			}
			wantRDMA := p.IBPorts
			var rdma int
			for _, nic := range h.NICs {
				if nic.RDMADevice != "" {
					rdma++
				}
			}
			if rdma != wantRDMA || len(h.NICs) != max(p.IBPorts, 1) {
				t.Errorf("NICs = %+v, want %d with an RDMA device of %d", h.NICs, max(p.IBPorts, 1), wantRDMA)
			}

			// A device that fell off the bus is still on it: sysfs is the
			// kernel's enumeration, which is exactly the evidence that turns a
			// runner's "none here" into a Fail.
			lost := build(t, p, LostDevice)
			h = hostinfo.Probe(hostinfo.Options{SysfsRoot: lost.SysfsRoot()})
			if len(h.Accelerators) != p.GPUs || lost.Visible() != p.GPUs-1 {
				t.Errorf("with a lost device hostinfo found %d accelerators and a runner sees %d; want %d and %d",
					len(h.Accelerators), lost.Visible(), p.GPUs, p.GPUs-1)
			}
		})
	}
}

// smi runs the node's nvidia-smi stand-in.
func smi(t *testing.T, n *Node, query string) (string, int) {
	t.Helper()
	cmd := exec.Command(n.NvidiaSMI(), "--query-gpu="+query, "--format=csv,noheader,nounits")
	out, err := cmd.Output()
	var exit *exec.ExitError
	switch {
	case err == nil:
		return string(out), 0
	case errors.As(err, &exit):
		return string(out), exit.ExitCode()
	}
	t.Fatalf("nvidia-smi stand-in: %v", err)
	return "", 0
}

func TestTheNvidiaSMIStandInAnswersFromTheNVMLTree(t *testing.T) {
	h100, _ := PartNamed("h100-sxm")
	n := build(t, h100, ECCUncorrected)

	out, code := smi(t, n, "index,name,ecc.errors.uncorrected.aggregate.total")
	rows := strings.Split(strings.TrimSpace(out), "\n")
	if code != 0 || len(rows) != 8 {
		t.Fatalf("exit %d, %d rows; want 0 and 8:\n%s", code, len(rows), out)
	}
	if rows[0] != "0, NVIDIA H100 80GB HBM3, 2" || rows[7] != "7, NVIDIA H100 80GB HBM3, 0" {
		t.Errorf("rows = %q", rows)
	}

	// A field this "driver" does not know rejects the whole query, as
	// nvidia-smi does, which is what drives host-health's per-field fallback.
	if _, code := smi(t, n, "index,no.such.field"); code != 2 {
		t.Errorf("unknown field: exit %d, want 2", code)
	}

	lost := build(t, h100, LostDevice)
	out, code = smi(t, lost, "index")
	if code != 15 || strings.Count(out, "\n") != 7 {
		t.Errorf("lost device: exit %d with %q; want 15 and the seven GPUs it could reach", code, out)
	}

	gb10, _ := PartNamed("gb10")
	out, _ = smi(t, build(t, gb10), "ecc.mode.current,remapped_rows.correctable")
	if strings.TrimSpace(out) != "[N/A], [N/A]" {
		t.Errorf("GB10 has no ECC NVML can see and must say so: %q", out)
	}

	mi300x, _ := PartNamed("mi300x")
	if _, err := os.Stat(build(t, mi300x).NvidiaSMI()); !os.IsNotExist(err) {
		t.Errorf("an AMD node has no nvidia-smi: %v", err)
	}
}

func TestADegradedLinkGoesDownOnlyWhenTheWindowAdvances(t *testing.T) {
	for _, name := range []string{"h100-sxm", "gb10"} {
		p, _ := PartNamed(name)
		n := build(t, p, DegradedLink)
		ctr := filepath.Join(n.SysfsRoot(), "class", "infiniband", "mlx5_0", "ports", "1", "counters", "link_downed")
		if p.IBPorts == 0 {
			ctr = filepath.Join(n.SysfsRoot(), "class", "net", ethName, "carrier_down_count")
		}
		read := func() string { b, _ := os.ReadFile(ctr); return strings.TrimSpace(string(b)) }
		if got := read(); got != "0" {
			t.Fatalf("%s: before the window %s = %q, want 0", name, ctr, got)
		}
		if err := n.Advance(); err != nil {
			t.Fatal(err)
		}
		if got := read(); got != "1" {
			t.Errorf("%s: after the window %s = %q, want 1", name, ctr, got)
		}
	}
}

// captures are the first-contact captures pkg/runner's own tests hold, per
// kind. Each was taken on a GB10, so it anchors the CUDA image's vocabulary.
var captures = map[contract.TestKind]string{
	contract.KindThermalSoak: "../../pkg/runner/testdata/thermal-soak-gb10-telemetry.txt",
	contract.KindClockProbe:  "../../pkg/runner/testdata/clockprobe-gb10-telemetry.txt",
	contract.KindGemmSweep:   "../../pkg/runner/testdata/gemm-sweep-gb10-bf16-envelope.txt",
}

// notInCapture are names a runner prints only where the part answers for
// them, which GB10 did not; each leaves this list when a capture from a part
// that does becomes a fixture.
var notInCapture = map[string]string{
	"enforcedPowerLimitW":    "gemm_sweep.cu prints it only when NVML reports an enforced power limit; GB10's did not",
	"wallTflops":             "added to gemm_sweep.cu by #858, after the GB10 capture was taken",
	"kernelDutyPct":          "added to gemm_sweep.cu by #858, after the GB10 capture was taken",
	"samplesTaken":           "added to gemm_sweep.cu by #858, after the GB10 capture was taken",
	"throttledSamples":       "added to gemm_sweep.cu by #858, after the GB10 capture was taken",
	"throttleEvents":         "added to gemm_sweep.cu by #858, after the GB10 capture was taken",
	"powerCapSamples":        "added to gemm_sweep.cu by #858, after the GB10 capture was taken",
	"powerLimitCatalogPct":   "added to clockprobe.cu by #655 (catalog clock ratios), after the GB10 capture was taken",
	"smClockCatalogPct":      "added to clockprobe.cu by #655 (catalog clock ratios), after the GB10 capture was taken",
	"memClockCatalogPct":     "added to clockprobe.cu by #655 (catalog clock ratios), after the GB10 capture was taken",
	"smAppClockDefaultPct":   "added to clockprobe.cu by #655 (catalog clock ratios), after the GB10 capture was taken",
	"memAppClockDefaultPct":  "added to clockprobe.cu by #655 (catalog clock ratios), after the GB10 capture was taken",
	"memClockPct":            "printed for every part by #997 (memory clock floor), after the GB10 capture was taken",
	"eccCorrected":           "the soak family split eccErrors into its halves (#752) after the GB10 capture was taken",
	"eccUncorrected":         "the soak family split eccErrors into its halves (#752) after the GB10 capture was taken",
	"fmaThroughputSpreadPct": "clockprobe.cu stores the per-device figure it is a spread of since #1116, after the GB10 capture was taken",
}

// identityKeys are printed for a human and gate nothing.
var identityKeys = map[string]bool{"gpuName": true, "driverVersion": true, "computeCap": true,
	"gfxTarget": true, "pciBusId": true, "worstDevicePciBusId": true, "deviceConcurrency": true}

// The synthesised stdout speaks each runner's real vocabulary, and that is held
// to things outside this package: every fold key is in the runner's source
// (TestFoldTablesMatchTheRunnersSource), every canonical name it produces is
// REGISTERED in pkg/contract, and where a first-contact capture exists, every
// name the CUDA image produces is one the capture produced.
func TestSynthesisedOutputSpeaksEachRunnersVocabulary(t *testing.T) {
	for _, k := range DeviceKinds {
		t.Run(string(k.Kind), func(t *testing.T) {
			t.Parallel()
			known := map[string]bool{}
			if path, ok := captures[k.Kind]; ok {
				raw, err := os.ReadFile(path)
				if err != nil {
					t.Fatal(err)
				}
				res := runner.Parse(string(k.Kind), string(raw), 0)
				for n := range res.Metrics {
					known[n] = true
				}
				for n := range res.Unmeasurable {
					known[n] = true
				}
			}
			for _, p := range Parts {
				if k.RunnerFor(p) == nil {
					continue
				}
				for _, faults := range [][]Fault{nil, {Throttle}, {ECCUncorrected}} {
					stdout, code, err := build(t, p, faults...).Stdout(string(k.Kind))
					if err != nil {
						t.Fatal(err)
					}
					res := runner.Parse(string(k.Kind), stdout, code)
					if len(res.InvalidNames) > 0 {
						t.Errorf("%s on %s %v: invalid metric names %v", k.Kind, p.Name, faults, res.InvalidNames)
					}
					var bad []string
					for _, m := range []map[string]bool{keys(res.Metrics), res.Unmeasurable} {
						for name := range m {
							if identityKeys[name] {
								continue
							}
							if _, ok := contract.Lookup(name); !ok {
								bad = append(bad, name+" (not registered in pkg/contract)")
							}
							if len(known) > 0 && p.VendorID == VendorNVIDIA && !known[name] && notInCapture[name] == "" {
								bad = append(bad, name+" (not in the GB10 capture)")
							}
						}
					}
					sort.Strings(bad)
					if len(bad) > 0 {
						t.Errorf("%s on %s %v: %v", k.Kind, p.Name, faults, bad)
					}
					if _, _, runs := k.RunnerFor(p).gate(p); !runs {
						// The image's own arch gate stopped it: nothing was
						// measured, so nothing but identity may be reported.
						for name := range res.Metrics {
							if !identityKeys[name] {
								t.Errorf("%s on %s %v: the arch gate refused the part and yet it reported %s",
									k.Kind, p.Name, faults, name)
							}
						}
						continue
					}
					if k.PeersOnly && p.GPUs < 2 {
						// p2p_soak.h skips one device before measuring, and
						// prints no device bookkeeping.
						if code != 2 {
							t.Errorf("%s on %s %v: exit %d, want 2", k.Kind, p.Name, faults, code)
						}
						continue
					}
					if got := res.Metrics["deviceCount"]; got != fmt.Sprint(p.GPUs) {
						t.Errorf("%s on %s %v: deviceCount = %q, want %d", k.Kind, p.Name, faults, got, p.GPUs)
					}
				}
			}
		})
	}
}

var foldEntry = regexp.MustCompile(`\{"([a-z_0-9]+)",\s*devices::Fold::`)

// Fold is the runner's kDeviceFold table, key for key and in order — read
// from the runner's own source, so a runner that adds or renames a folded key
// fails here until the simulation speaks it too.
func TestFoldTablesMatchTheRunnersSource(t *testing.T) {
	for _, k := range DeviceKinds {
		for _, r := range k.Runners() {
			if r.Source == "" {
				continue
			}
			// A runner's own source, or the shared one it COPYs from
			// runners/common (p2p_soak.h, #693).
			src, err := os.ReadFile(filepath.Join("..", "..", "runners", r.Dir, r.Source))
			if os.IsNotExist(err) {
				src, err = os.ReadFile(filepath.Join("..", "..", "runners", "common", r.Source))
			}
			if err != nil {
				t.Fatal(err)
			}
			body := string(src)
			i := strings.Index(body, "kDeviceFold = {")
			if i < 0 {
				t.Fatalf("%s/%s: no kDeviceFold table", r.Dir, r.Source)
			}
			body = body[i:]
			body = body[:strings.Index(body, "};")]
			var want []string
			for _, m := range foldEntry.FindAllStringSubmatch(body, -1) {
				want = append(want, m[1])
			}
			if strings.Join(want, ",") != strings.Join(r.Fold, ",") {
				t.Errorf("%s: simulated fold %v, source folds %v", r.Dir, r.Fold, want)
			}
		}
	}
}

// Every device-runner directory the multi-device guard calls CONVERTED is
// simulated, so a new device runner cannot join without its simulation.
func TestEveryDeviceRunnerIsSimulated(t *testing.T) {
	have := map[string]bool{}
	for _, k := range DeviceKinds {
		for _, r := range k.Runners() {
			have[r.Dir] = true
		}
	}
	// The device-folding runners are the ones whose Dockerfile takes
	// device_fold.h from runners/common (#693).
	dockerfiles, err := filepath.Glob("../../runners/*/Dockerfile")
	if err != nil {
		t.Fatal(err)
	}
	takesFold := regexp.MustCompile(`(?m)^\s*COPY\s+--from=common\s.*\bdevice_fold\.h\b`)
	var matches []string
	for _, df := range dockerfiles {
		body, err := os.ReadFile(df) //nolint:gosec // a path under runners/
		if err != nil {
			t.Fatal(err)
		}
		if takesFold.Match(body) {
			matches = append(matches, df)
		}
	}
	if len(matches) == 0 {
		t.Fatal("no runner COPYs device_fold.h --from=common, which cannot be right")
	}
	// notYetSimulated are device-folding runners whose verdict this package's
	// one-process model cannot produce yet; each is named with why.
	notYetSimulated := map[string]string{
		"hpl-mxp": "a Group-scope MPI solve: device_fold.h folds only the watch's telemetry, and the " +
			"verdict (residual, GFLOPS, markers) comes from the Go wrapper around mpirun",
		"nccl-rocm": "a Pair/Group collective: device_fold.h is only its allocation budget check (no " +
			"kDeviceFold table), and the verdict is the bandwidth of a collective across pods",
		"nccl": "the NVIDIA mirror of nccl-rocm: device_fold.h is only Node scope's allocation budget " +
			"check (no kDeviceFold table), and the verdict is the bandwidth of one collective over every device",
	}
	for _, m := range matches {
		dir := filepath.Base(filepath.Dir(m))
		if !have[dir] && notYetSimulated[dir] == "" {
			t.Errorf("runners/%s folds devices and has no simulated output here", dir)
		}
	}
}

func keys(m map[string]string) map[string]bool {
	out := make(map[string]bool, len(m))
	for k := range m {
		out[k] = true
	}
	return out
}

func TestEveryPartIsDistinctAndComplete(t *testing.T) {
	seen := map[string]bool{}
	for _, p := range Parts {
		id := fmt.Sprintf("%04x:%04x", p.VendorID, p.DeviceID)
		if seen[p.Name] || seen[id] {
			t.Errorf("%s (%s) is listed twice", p.Name, id)
		}
		seen[p.Name], seen[id] = true, true
		if p.Model == "" || p.Arch == "" || p.GPUs < 1 || p.Class == "" {
			t.Errorf("%s is incomplete: %+v", p.Name, p)
		}
		if p.VendorID == VendorNVIDIA && p.ComputeCap() == "" {
			t.Errorf("%s: %q yields no compute capability", p.Name, p.Arch)
		}
	}
}

// #771's matrix: every part pkg/hwcatalog lists has a simulated profile, so
// the Go-side paths (hostinfo, fingerprint-probe, host-health, `burnin run`,
// the operator) run on it in CI. A part added to the catalog fails here until
// it is simulated; a simulated part the catalog does not list must say where
// its ID comes from instead; and where the catalog states the architecture or
// the reference node's GPU count, the simulation agrees with it.
func TestEveryCataloguedPartIsSimulated(t *testing.T) {
	byKey := map[hwcatalog.Key]Part{}
	for _, p := range Parts {
		byKey[hwcatalog.Key{Vendor: p.VendorID, Device: p.DeviceID}] = p
	}
	catalogued := map[string]bool{}
	for _, e := range hwcatalog.All() {
		p, ok := byKey[e.Key]
		if !ok {
			t.Errorf("hwcatalog lists %s (%s) and no simulated part has its PCI ID: add one to Parts", e.Key, e.Model)
			continue
		}
		catalogued[p.Name] = true
		if e.ArchTarget.Known() && e.ArchTarget.Value != p.Arch {
			t.Errorf("%s: simulated as %s, the catalog says %s", p.Name, p.Arch, e.ArchTarget.Value)
		}
		if g := e.Platform.GPUsPerNode; g.Known() && g.Value != p.GPUs {
			t.Errorf("%s: simulated with %d GPUs, the catalog's reference node has %d", p.Name, p.GPUs, g.Value)
		}
		if p.Vendor() != hwcatalog.VendorName(e.Vendor) {
			t.Errorf("%s: vendor %q, the catalog says %q", p.Name, p.Vendor(), hwcatalog.VendorName(e.Vendor))
		}
	}
	for _, p := range Parts {
		why, listed := Uncatalogued[p.Name]
		switch {
		case catalogued[p.Name] && listed:
			t.Errorf("%s is in the catalog; drop it from Uncatalogued", p.Name)
		case !catalogued[p.Name] && why == "":
			t.Errorf("%s (%04x:%04x) is not in pkg/hwcatalog: catalogue it, or say in Uncatalogued where its ID comes from",
				p.Name, p.VendorID, p.DeviceID)
		}
	}
	for name := range Uncatalogued {
		if _, ok := PartNamed(name); !ok {
			t.Errorf("Uncatalogued names %q, which is not a simulated part", name)
		}
	}
}

// An image with an arch gate (arch_match.h) is simulated with the gate its
// source has, so a simulated part outside an image's scope Skips and one the
// image's kernel does not implement is an UNJUDGED Error — never a synthesised
// pass for a part the real image would refuse. Every runner whose directory
// carries an arch_match.h must declare its gate here.
func TestArchGatesMatchTheRunnersSource(t *testing.T) {
	family := regexp.MustCompile(`(?m)^constexpr int kKernelFamilyMajor = (\d+);`)
	scope := regexp.MustCompile(`(?m)^\s*if \(devMajor == (\d+)\) return Scope::InScope;`)
	for _, k := range DeviceKinds {
		for _, r := range k.Runners() {
			src, err := os.ReadFile(filepath.Join("..", "..", "runners", r.Dir, "arch_match.h")) //nolint:gosec // a path under runners/
			if errors.Is(err, os.ErrNotExist) {
				if r.KernelMajor != 0 || r.ScopeMajors != nil {
					t.Errorf("%s declares an arch gate and has no arch_match.h", r.Dir)
				}
				continue
			}
			if err != nil {
				t.Fatal(err)
			}
			m := family.FindSubmatch(src)
			if m == nil {
				t.Fatalf("%s/arch_match.h: no kKernelFamilyMajor", r.Dir)
			}
			if got := string(m[1]); got != fmt.Sprint(r.KernelMajor) {
				t.Errorf("%s: KernelMajor %d, the source's kKernelFamilyMajor is %s", r.Dir, r.KernelMajor, got)
			}
			var majors []string
			for _, sm := range scope.FindAllSubmatch(src, -1) {
				majors = append(majors, string(sm[1]))
			}
			var ours []string
			for _, v := range r.ScopeMajors {
				ours = append(ours, fmt.Sprint(v))
			}
			if strings.Join(majors, ",") != strings.Join(ours, ",") {
				t.Errorf("%s: ScopeMajors %v, the source's scopeOf admits %v", r.Dir, ours, majors)
			}
		}
	}

	// What the gate does on parts, through the selection a profile makes.
	cs, _ := DeviceKindFor(contract.KindComputeSmoke)
	for name, want := range map[string]struct {
		dir     string
		verdict runner.Verdict
	}{
		"rtx-pro-6000-ws": {"compute-smoke", runner.VerdictPass},
		"gb10":            {"compute-smoke", runner.VerdictPass},
		"b200":            {"compute-smoke-sm10x", runner.VerdictPass},
		"gb300":           {"compute-smoke-sm10x", runner.VerdictPass},
		"h100-sxm":        {"compute-smoke", runner.VerdictSkip},
		"rtx-6000-ada":    {"compute-smoke", runner.VerdictSkip},
	} {
		p, _ := PartNamed(name)
		r := cs.RunnerFor(p)
		if r.Dir != want.dir {
			t.Errorf("%s: a profile names %s, want %s", name, r.Dir, want.dir)
		}
		stdout, code, err := build(t, p).Stdout(string(contract.KindComputeSmoke))
		if err != nil {
			t.Fatal(err)
		}
		if got := runner.Parse(string(contract.KindComputeSmoke), stdout, code).Verdict; got != want.verdict {
			t.Errorf("compute-smoke on %s: %s, want %s:\n%s", name, got, want.verdict, stdout)
		}
	}
	// The primary image on a part whose kernel it lacks: in scope, unjudged.
	b200, _ := PartNamed("b200")
	if line, code, ok := cs.NVIDIA.gate(b200); ok || code != 3 || !strings.HasPrefix(line, "FP4_GEMM_ERROR:") {
		t.Errorf("compute-smoke's SM12x image on a B200: %q exit %d, want FP4_GEMM_ERROR exit 3", line, code)
	}
}

// The package comment's promise, enforced: a simulated device anywhere outside
// a test would be a way for a shipped binary to certify hardware it never saw.
func TestOnlyTestsImportTheSimulator(t *testing.T) {
	const self = `"github.com/baldwinSPC/glimmer-burnin/internal/simdevice"`
	err := filepath.WalkDir("../..", func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() && (d.Name() == ".git" || d.Name() == "node_modules") {
			return filepath.SkipDir
		}
		if d.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		b, err := os.ReadFile(path) //nolint:gosec // reads this repository's own checked-out sources
		if err != nil {
			return err
		}
		if strings.Contains(string(b), self) {
			t.Errorf("%s imports internal/simdevice; only a _test.go file may", path)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}
