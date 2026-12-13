package localrun

import (
	"slices"

	api "github.com/baldwinSPC/glimmer-burnin/api/v1alpha1"
	"github.com/baldwinSPC/glimmer-burnin/pkg/runnerimages"
)

// nvidiaInjectedKinds are the built-in kinds whose NVIDIA image declares
// NVIDIA_VISIBLE_DEVICES=all and NVIDIA_DRIVER_CAPABILITIES in its Dockerfile.
// TestNVIDIAInjectedKindsMatchTheDockerfiles holds this set to runners/.
//
// In a cluster, a test of one of these kinds that requests no nvidia.com/gpu
// still sees every NVIDIA GPU on the node: the node's NVIDIA runtime injects
// the devices from the image's environment (runners/pins_test.go,
// TestDriverInjectionIsDeclaredWhereItIsNeeded), and with no
// BURNIN_RESOURCE_LIMITS the runner iterates every device it can see
// (device_fold.h, Budget::Absent). docker and podman do not act on an image's
// environment; only --gpus or the CDI device does. So `burnin run` gave the
// same request-free test no GPU at all, and the runner skipped ("libcuda.so.1
// is not present") or errored ("CUDA driver version is insufficient") on a
// healthy NVIDIA host. That happened to a predicted memory-bw test and to
// every gemm-sweep and thermal-soak cell of config/samples/variant-sweep.yaml
// on a 4x RTX PRO 6000 host.
//
// grantInjectedNVIDIA gives such a test what the cluster gives it, and nothing
// the cluster would not: the NVIDIA grant, only where the host's PCI inventory
// lists NVIDIA, only for these kinds, and only when the request granted
// nothing. An AMD image has no injection path in a cluster either (its devices
// come from the amd.com/gpu device plugin alone), so an AMD host gets nothing
// extra here: a test that measures AMD devices must request them, in both
// dispatchers. It does not loosen the fail-closed path: a runtime with no
// NVIDIA toolkit refuses to start the container, and a runner that reaches
// fewer GPUs than the bus lists is a Fail (expectedHardwareAbsent).
var nvidiaInjectedKinds = map[api.TestKind]bool{
	api.KindClockProbe:       true,
	api.KindComputeSmoke:     true,
	api.KindDCGMDiag:         true,
	api.KindGemmSweep:        true,
	api.KindGPUBurn:          true,
	api.KindGPUDirect:        true,
	api.KindGPUDirectStorage: true,
	api.KindHostHealth:       true,
	api.KindHPLMxP:           true,
	api.KindMemoryBW:         true,
	api.KindNCCL:             true,
	api.KindP2PLinkSoak:      true,
	api.KindPCIeLinkSoak:     true,
	api.KindPowerSwing:       true,
	api.KindThermalSoak:      true,
	api.KindVRAMPattern:      true,
}

// grantInjectedNVIDIA applies nvidiaInjectedKinds to a translated test.
func grantInjectedNVIDIA(spec *RunSpec, kind api.TestKind, vendors []string) {
	if spec.GPUAccess == GPUNone && nvidiaInjectedKinds[kind] && slices.Contains(vendors, runnerimages.VendorNVIDIA) {
		spec.GPUAccess = GPUNvidia
	}
}
