package runner

import (
	"regexp"
	"sort"
	"strings"

	"github.com/baldwinSPC/glimmer-burnin/pkg/contract"
)

// SkipMarkers is, for each built-in kind, the complete set of skip markers its
// runners in this repository can print. runners/pins_test.go derives the same
// sets from the runners' sources and fails on any difference, so an entry cannot
// go stale and a runner cannot gain a marker nobody registered.
//
// WHY IT EXISTS. DeclaresSkip accepts any upper-case token ending in _SKIP, which
// is the right shape test for a custom runner this project has never seen. For a
// kind whose runner we ship, though, it is far too loose: the set of things that
// runner can legitimately say is closed and known. A skip declared with some
// other marker — quoted from a tool's log, printed by a dependency, left over
// from copied code — is not that runner declaring that it skipped, and exit 2
// alongside it is as likely a crash as an honest skip. It is an Error.
//
// A kind with an EMPTY set (host-health, cpu-bench, xpu-diag, fingerprint-probe) has no skip at all,
// so every exit 2 from it is an Error. A kind that is not in this table —
// KindCustom or any string this project does not ship — may declare any marker.
//
// Several entries hold more than one marker because several images implement one
// kind: nccl-rocm prints NCCL_PAIR_SKIP where nccl prints NCCL_SKIP, and
// compute-smoke-rocm prints WMMA_GEMM_SKIP where compute-smoke prints
// FP4_GEMM_SKIP.
var SkipMarkers = map[contract.TestKind][]string{
	contract.KindGPUBurn:          {"GPU_BURN_SKIP"},
	contract.KindComputeSmoke:     {"FP4_GEMM_SKIP", "WMMA_GEMM_SKIP"},
	contract.KindDCGMDiag:         {"DCGM_DIAG_SKIP"},
	contract.KindXPUDiag:          {},
	contract.KindRVSDiag:          {}, // no skip marker: rvs-diag fails closed
	contract.KindCPUSoak:          {}, // no skip: every node has a CPU
	contract.KindDiskSoak:         {"DISK_SOAK_SKIP"},
	contract.KindHPLMxP:           {}, // no skip: a node with no accelerator is exit 3
	contract.KindFabricBW:         {"FABRIC_BW_SKIP"},
	contract.KindRedfishOOB:       {}, // no skip: a configured BMC answers or the run errors
	contract.KindNodeCycle:        {}, // no skip: a refusal is always exit 3
	contract.KindThermalSoak:      {"THERMAL_SOAK_SKIP"},
	contract.KindNCCL:             {"NCCL_SKIP", "NCCL_PAIR_SKIP"},
	contract.KindIBWriteBW:        {"IB_WRITE_BW_SKIP"},
	contract.KindGPUDirect:        {"GPUDIRECT_RDMA_SKIP"},
	contract.KindTCPBaseline:      {"TCP_BASELINE_SKIP"},
	contract.KindMemoryBW:         {"MEMORY_BW_SKIP"},
	contract.KindDiskIO:           {"DISK_IO_SKIP"},
	contract.KindFabricSoak:       {"FABRIC_SOAK_SKIP"},
	contract.KindFingerprintProbe: {}, // no skip: every node has a PCI bus; an unreadable mount is exit 3
	contract.KindHostHealth:       {},
	contract.KindClockProbe:       {"CLOCKPROBE_SKIP"},
	contract.KindMemoryStress:     {"STRESSAPPTEST_SKIP"},
	contract.KindMemoryRetention:  {"MEMORY_RETENTION_SKIP"},
	contract.KindVRAMPattern:      {"VRAM_PATTERN_SKIP"},
	contract.KindPCIeLinkSoak:     {"PCIE_LINK_SOAK_SKIP"},
	contract.KindGPUDirectStorage: {"GPUDIRECT_STORAGE_SKIP"},
	contract.KindGemmSweep:        {"GEMM_SWEEP_SKIP"},
	contract.KindPowerSwing:       {"POWER_SWING_SKIP"},
	contract.KindP2PLinkSoak:      {"P2P_LINK_SOAK_SKIP"},
	contract.KindCPUBench:         {},
}

// declaredSkipMarkers returns every skip marker on the runner's own lines.
func declaredSkipMarkers(lines []string) []string {
	return skipMarkerToken.FindAllString(strings.Join(lines, "\n"), -1)
}

// skipMarkerToken is skipMarker, returning the token alone.
var skipMarkerToken = regexp.MustCompile(`(?m)^[A-Z][A-Z0-9_]*_SKIP\b`)

// skipAllowedFor reports whether a skip declared with one of markers is one this
// kind's runners can print. Kinds outside SkipMarkers accept any marker.
func skipAllowedFor(kind string, markers []string) (allowed bool, want []string) {
	set, builtIn := SkipMarkers[contract.TestKind(kind)]
	if !builtIn {
		return true, nil
	}
	for _, m := range markers {
		for _, s := range set {
			if m == s {
				return true, nil
			}
		}
	}
	want = append(want, set...)
	sort.Strings(want)
	return false, want
}
