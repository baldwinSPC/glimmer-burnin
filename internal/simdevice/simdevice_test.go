//go:build unix

package simdevice

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/baldwinSPC/glimmer-burnin/pkg/hostinfo"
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

			lost := build(t, p, LostDevice)
			h = hostinfo.Probe(hostinfo.Options{SysfsRoot: lost.SysfsRoot()})
			if len(h.Accelerators) != p.GPUs-1 {
				t.Errorf("with a lost device hostinfo found %d accelerators, want %d", len(h.Accelerators), p.GPUs-1)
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

// captureFixture is the first-contact capture of thermal-soak on a GB10, which
// pkg/runner's own tests already hold.
const captureFixture = "../../pkg/runner/testdata/thermal-soak-gb10-telemetry.txt"

// rocmOnly are names the ROCm soak prints that a CUDA capture cannot hold.
// Each leaves this list when a ROCm first-contact capture becomes a fixture.
var rocmOnly = map[string]string{
	"gfxTarget": "thermal_soak_rocm.cc prints gfx_target where the CUDA soak prints compute_cap",
}

// The synthesised stdout speaks the runner's vocabulary, and that is held to a
// REAL capture rather than to this file's idea of it: every canonical name a
// simulated part produces is one the GB10 capture produced, or is named above
// with the reason it cannot be. A runner renaming a key breaks this test, not
// a fleet.
func TestSynthesisedSoakOutputSpeaksTheCapturedVocabulary(t *testing.T) {
	raw, err := os.ReadFile(captureFixture)
	if err != nil {
		t.Fatal(err)
	}
	captured := runner.Parse("thermal-soak", string(raw), 0)
	known := map[string]bool{}
	for k := range captured.Metrics {
		known[k] = true
	}
	for k := range captured.Unmeasurable {
		known[k] = true
	}

	for _, p := range Parts {
		for _, faults := range [][]Fault{nil, {Throttle}, {ECCUncorrected}} {
			stdout, code, err := build(t, p, faults...).Stdout("thermal-soak")
			if err != nil {
				t.Fatal(err)
			}
			res := runner.Parse("thermal-soak", stdout, code)
			if len(res.InvalidNames) > 0 {
				t.Errorf("%s %v: invalid metric names %v", p.Name, faults, res.InvalidNames)
			}
			var unknown []string
			for _, m := range []map[string]bool{keys(res.Metrics), res.Unmeasurable} {
				for k := range m {
					if !known[k] && rocmOnly[k] == "" {
						unknown = append(unknown, k)
					}
				}
			}
			sort.Strings(unknown)
			if len(unknown) > 0 {
				t.Errorf("%s %v: %v are not in the GB10 capture's vocabulary", p.Name, faults, unknown)
			}
			if got := res.Metrics["deviceCount"]; got != fmt.Sprint(p.GPUs) {
				t.Errorf("%s %v: deviceCount = %q, want %d", p.Name, faults, got, p.GPUs)
			}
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
		b, err := os.ReadFile(path)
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
