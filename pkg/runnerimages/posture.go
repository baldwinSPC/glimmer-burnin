package runnerimages

import (
	api "github.com/baldwinSPC/glimmer-burnin/api/v1alpha1"
	"github.com/baldwinSPC/glimmer-burnin/pkg/contract"
)

// Posture is what this project knows about one kind's runner image that
// decides how tightly a dispatcher may confine it. Both dispatchers read it —
// the operator as a pod SecurityContext, `burnin run` as container-runtime
// flags — so a runner confined in-cluster is confined the same way on bare
// metal, and one that breaks under confinement breaks in both places.
type Posture struct {
	// ReadOnlyRoot: the runner writes nothing outside ScratchPath, which it
	// gets as an emptyDir (or a tmpfs). False means "not shown to be safe",
	// never "shown to be unsafe".
	ReadOnlyRoot bool
	// NonRoot: every image this project publishes for the kind runs as
	// NonRootUID, so a dispatcher may insist on a non-root uid.
	NonRoot bool
	// Why is the reason for a false ReadOnlyRoot, for the reader of the table.
	Why string
	// SharedMemory: the runner passes data between ranks through /dev/shm,
	// so a dispatcher gives it DefaultSharedMemorySize there instead of the
	// runtime's own. Docker, podman and nerdctl give a container 64 MB, and a
	// pod gets the same from its sandbox. NCCL and RCCL put each intra-node
	// SHM connection's buffers in a /dev/shm file of about 9.6 MB, so a
	// four-GPU node fills 64 MB during communicator setup ("failed to extend
	// /dev/shm/nccl-... No space left on device") and the collective never
	// runs. Open MPI's sm BTL, which hpl-mxp's ranks on one node talk over,
	// keeps its segments there too.
	SharedMemory bool
}

// NonRootUID is the uid (and gid) every runner Dockerfile in runners/ ends on.
const NonRootUID int64 = 65532

// ScratchPath is the one writable path a read-only-root runner gets.
const ScratchPath = "/tmp"

// SharedMemoryPath is where a SharedMemory runner's shared memory is mounted.
const SharedMemoryPath = "/dev/shm"

// DefaultSharedMemorySize is the /dev/shm a SharedMemory kind gets when its
// test does not set spec.runner.sharedMemorySize: 8 GiB.
//
// It is a ceiling, not a reservation. tmpfs pages exist only once written,
// and they are charged to the container's memory as they are written, on
// either dispatcher. The figure covers an eight-GPU node: NCCL's ring and tree
// set up to 32 channels, each rank holds about two SHM connections per
// channel, and each connection's file is about 9.6 MB, so 8 ranks x 32 x 2 x
// 9.6 MB is about 4.9 GB. A node that needs more sets the field.
const DefaultSharedMemorySize int64 = 8 << 30

// SharedMemoryRunnerHeadroom is what a memory limit must leave above
// /dev/shm for the runner itself (CUDA/HIP context, host buffers, the Go
// wrapper). A Memory emptyDir counts against the pod's memory limit, so a
// limit below the shm size plus this is refused at plan time
// (pkg/plan.RefuseMemoryLimitBelowSharedMemory).
const SharedMemoryRunnerHeadroom int64 = 1 << 30

// gpuRuntime is the reason shared by every kind whose runner loads a vendor GPU
// runtime or drives a vendor tool this project does not build.
//
// Those write caches and scratch files under $HOME or next to themselves, and
// the failure mode of a write that is refused is the expensive one: dcgm-diag's
// nv-hostengine, refused a working file, reported a FAILED subtest about a
// healthy GPU (#304). Until a kind has run read-only on real hardware it keeps
// a writable root. Flip an entry only with that run in hand.
const gpuRuntime = "loads a vendor GPU runtime or tool that may write outside /tmp; not yet run read-only on hardware"

// postures is the per-kind table, one row per TestKind this project ships a
// runner for.
//
// A kind not listed here — KindCustom, or any unknown kind, which the API
// admits for custom runners — gets the zero Posture: its image is the
// author's, and this project cannot know what it needs.
//
// NonRoot is true on every row because every runner Dockerfile in runners/
// ends on `USER 65532:65532` (TestNonRootKindsShipNonRootImages). An image
// OVERRIDE for a built-in kind must run as a non-root uid as well, or say
// spec.runner.runAsUser explicitly, which takes precedence over this table.
//
// ReadOnlyRoot is true only for the runners whose whole process tree this
// project builds and that were read for file writes: a Go or C++ binary, plus
// iperf3 (which makes its buffer file under /tmp) and stressapptest. disk-io
// and disk-soak write test files, but only under the directory named in their
// *_PATH variable, a volume mounted through spec.runner.hostPaths that a
// read-only root leaves writable; unset, they discover a mount or skip rather
// than default to the root filesystem.
var postures = map[contract.TestKind]Posture{
	contract.KindCPUBench:         {ReadOnlyRoot: true, NonRoot: true},
	contract.KindCPUSoak:          {ReadOnlyRoot: true, NonRoot: true},
	contract.KindDiskIO:           {ReadOnlyRoot: true, NonRoot: true},
	contract.KindDiskSoak:         {ReadOnlyRoot: true, NonRoot: true},
	contract.KindFingerprintProbe: {ReadOnlyRoot: true, NonRoot: true},
	contract.KindMemoryRetention:  {ReadOnlyRoot: true, NonRoot: true},
	contract.KindMemoryStress:     {ReadOnlyRoot: true, NonRoot: true},
	contract.KindTCPBaseline:      {ReadOnlyRoot: true, NonRoot: true},
	// One static Go binary each, no exec and no file writes (#680, #764).
	// node-cycle's reboot and link-flap pods are raised to root by the
	// operator through spec.runner.runAsUser, which takes precedence here.
	contract.KindRedfishOOB: {ReadOnlyRoot: true, NonRoot: true},
	contract.KindNodeCycle:  {ReadOnlyRoot: true, NonRoot: true},

	contract.KindHostHealth: {NonRoot: true, Why: "execs the node's own vendor SMI tool, which this project does not ship"},
	contract.KindIBWriteBW:  {NonRoot: true, Why: "perftest and rdma-core not yet run read-only on hardware"},
	contract.KindFabricSoak: {NonRoot: true, Why: "perftest and rdma-core not yet run read-only on hardware"},
	contract.KindFabricBW:   {NonRoot: true, Why: "libfabric and fabtests not yet run read-only on hardware"},

	contract.KindGPUBurn:      {NonRoot: true, Why: gpuRuntime},
	contract.KindComputeSmoke: {NonRoot: true, Why: gpuRuntime},
	contract.KindDCGMDiag:     {NonRoot: true, Why: gpuRuntime},
	contract.KindXPUDiag:      {NonRoot: true, Why: gpuRuntime},
	contract.KindThermalSoak:  {NonRoot: true, Why: gpuRuntime},
	contract.KindPowerSwing:   {NonRoot: true, Why: gpuRuntime},
	contract.KindNCCL:         {NonRoot: true, Why: gpuRuntime, SharedMemory: true},
	contract.KindGPUDirect:    {NonRoot: true, Why: gpuRuntime},
	contract.KindMemoryBW:     {NonRoot: true, Why: gpuRuntime},
	contract.KindClockProbe:   {NonRoot: true, Why: gpuRuntime},
	contract.KindGemmSweep:    {NonRoot: true, Why: gpuRuntime},
	contract.KindVRAMPattern:  {NonRoot: true, Why: gpuRuntime},
	contract.KindRVSDiag:      {NonRoot: true, Why: gpuRuntime},
	contract.KindHPLMxP:       {NonRoot: true, Why: gpuRuntime, SharedMemory: true},
	contract.KindPCIeLinkSoak: {NonRoot: true, Why: gpuRuntime},
	// Also loads the HOST's libcufile, whose logging and config paths are the
	// host's, not this project's.
	contract.KindGPUDirectStorage: {NonRoot: true, Why: gpuRuntime},
	contract.KindP2PLinkSoak:      {NonRoot: true, Why: gpuRuntime},
}

// PostureFor returns a kind's row, and the zero Posture for a kind with none.
func PostureFor(kind contract.TestKind) Posture { return postures[kind] }

// SharedMemorySize is the size, in bytes, of the /dev/shm a test's runner gets
// from either dispatcher, and 0 when the runtime's own default stands.
//
// spec.runner.sharedMemorySize wins on any kind, a custom one included, so a
// third-party NCCL runner can ask for it. Otherwise a SharedMemory kind gets
// DefaultSharedMemorySize. A size that is not positive is refused at plan
// time (pkg/plan.RefuseInvalidSharedMemorySize), so it never reaches here.
func SharedMemorySize(spec *api.BurnInTestSpec) int64 {
	if spec == nil {
		return 0
	}
	if r := spec.Runner; r != nil && r.SharedMemorySize != nil && r.SharedMemorySize.Value() > 0 {
		return r.SharedMemorySize.Value()
	}
	if PostureFor(spec.Kind).SharedMemory {
		return DefaultSharedMemorySize
	}
	return 0
}

// Postures returns a copy of the whole table.
func Postures() map[contract.TestKind]Posture {
	out := make(map[contract.TestKind]Posture, len(postures))
	for k, v := range postures {
		out[k] = v
	}
	return out
}
