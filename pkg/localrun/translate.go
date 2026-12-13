package localrun

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"

	api "github.com/baldwinSPC/glimmer-burnin/api/v1alpha1"
	"github.com/baldwinSPC/glimmer-burnin/pkg/contract"
	"github.com/baldwinSPC/glimmer-burnin/pkg/plan"
	"github.com/baldwinSPC/glimmer-burnin/pkg/runnerimages"
)

// RunSpec is one container invocation, described in terms a runtime adapter can
// turn into flags.
//
// Deliberately not a docker command line. Keeping it structured means the
// podman and nerdctl adapters differ only where the runtimes genuinely differ,
// and it makes the translation testable without running anything.
type RunSpec struct {
	// Name is the container's name, chosen by the caller so it can be recorded
	// before the container starts (a journal does). Empty means the runtime
	// picks one.
	Name  string
	Image string
	// Command and Args override the image's entrypoint, when the test says so.
	Command []string
	Args    []string
	Env     map[string]string
	Mounts  []Mount
	Devices []string
	// HostNetwork puts the container in the host's network namespace. Required
	// for anything reading /sys/class/net, and it removes port mapping from the
	// picture for a fabric test.
	HostNetwork bool
	Privileged  bool
	// GroupAdd are supplemental gids for the container's process, the
	// `--group-add` form of the pod's securityContext.supplementalGroups
	// (#535). Without it a group-only device such as /dev/kfd is visible and
	// unopenable, and an AMD runner reports that no accelerator is present.
	GroupAdd []int64
	// User is the uid to run as, the `--user` form of the container's
	// securityContext.runAsUser; nil keeps the image's own USER. CapAdd are
	// capabilities added with `--cap-add`. Both are read from the same
	// RunnerSpec fields the operator reads (#567): dropping them made the
	// kmsg recipe run as root in-cluster and as 65532 here, with no warning.
	User   *int64
	CapAdd []string
	// Group pairs with User as `--user uid:gid`; nil means uid alone. It is set
	// only by the non-root default below, which must not hand the container
	// gid 0 — `--user 65532` on an image with no passwd entry for that uid
	// runs in the ROOT group.
	Group *int64

	// The default confinement, mirroring the operator's pod SecurityContext
	// (internal/controller/podsecurity.go). Every grant the test does not name
	// is withheld:
	//
	//   - CapDropAll: `--cap-drop ALL` before the test's own --cap-add;
	//   - NoNewPrivileges: `--security-opt no-new-privileges`, except for a
	//     privileged container, the same exception the apiserver forces;
	//   - ReadOnlyRoot + Tmpfs: `--read-only` and a tmpfs at the scratch path,
	//     for the kinds runnerimages.PostureFor marks read-only.
	//
	// Seccomp needs no flag: docker, podman and nerdctl all apply their
	// default profile unless told `seccomp=unconfined`, which nothing here
	// ever says — the bare-metal form of the pod's RuntimeDefault.
	CapDropAll      bool
	NoNewPrivileges bool
	ReadOnlyRoot    bool
	Tmpfs           []string
	// GPUAccess says which accelerator the container needs, if any.
	GPUAccess GPUAccess
	// GPUCount is how many of those accelerators the container is handed,
	// when the test's limit asks for fewer than the PCI bus lists; zero means
	// the whole board. It is the bare-metal form of the pod's allocation: the
	// device plugin hands a pod limited to one GPU exactly one, and the test
	// here gets devices 0..GPUCount-1 and BURNIN_RESOURCE_LIMITS, so the
	// runner's own allocation check confirms it saw only those.
	GPUCount int
	// UnlimitedMemlock raises RLIMIT_MEMLOCK. RDMA registration needs it, and
	// unlike Kubernetes — where there is no PodSpec field for it at all — a
	// container runtime can simply be told.
	UnlimitedMemlock bool
	// ShmSize is the size of the container's /dev/shm in bytes, the
	// `--shm-size` form of the operator's memory-backed emptyDir there; 0
	// keeps the runtime's own 64 MB. From runnerimages.SharedMemorySize.
	ShmSize int64
	// Timeout kills the container. Mirrors activeDeadlineSeconds: the test's
	// duration plus a grace period, so a runner that hangs cannot hang the run.
	Timeout time.Duration
	// HeartbeatTimeout kills the container sooner when a runner that prints a
	// heartbeat stops advancing it for this long; 0 disables the watchdog.
	// Resolved by plan.HeartbeatTimeout, the bound the operator applies.
	HeartbeatTimeout time.Duration
	// Kind is the test's kind, for parsing the heartbeat out of stdout with
	// the kind's own aliases.
	Kind string

	// pulled says Pull already applied the policy and fetched the image, so
	// the container is created with --pull never and nothing is fetched while
	// the attempt is in flight.
	pulled bool
}

// GPUAccess is which accelerators to expose.
type GPUAccess string

const (
	// GPUNone requests no accelerator. A CPU-only test gets no device access at
	// all, which is the same posture as the operator's: nothing is granted that
	// was not asked for.
	GPUNone GPUAccess = ""
	// GPUNvidia requests NVIDIA devices, via the container toolkit or CDI.
	GPUNvidia GPUAccess = "nvidia"
	// GPUAMD requests AMD devices, which is a pair of device nodes rather than
	// a runtime integration.
	GPUAMD GPUAccess = "amd"
)

// Mount is a host path made visible to the container.
type Mount struct {
	Source   string
	Target   string
	ReadOnly bool
}

// memlockTriggers are host paths whose presence means the test does RDMA.
//
// Data-driven rather than a list of kinds: any test that reaches the verbs
// devices needs the limit raised, including one this package has never heard of.
// Keying on the declared mount is how that stays true for a third-party runner.
var memlockTriggers = []string{"/dev/infiniband"}

// nvmlReaders are the kinds that read every NVIDIA GPU on the node through NVML
// without being allocated one.
//
// host-health is a passive, node-wide probe: it reserves no device, because it
// runs beside the tests that do (and as the run-scoped fault watcher). In a
// cluster it still reads every GPU, because its image sets
// NVIDIA_VISIBLE_DEVICES=all and NVIDIA_DRIVER_CAPABILITIES=utility and the
// node's NVIDIA runtime injects the devices and nvidia-smi from that. Nothing
// in a profile asks for it, and a profile should not have to:
// `burnin profile generate` and config/samples/node-acceptance.yaml both write
// host-health with no resource request.
//
// docker and podman do not act on an image's environment; only --gpus or the
// CDI device does. Without this, every host-health step on an NVIDIA host run
// by `burnin run` reported "NVML could not read" and was an Error, on healthy
// hardware. The grant is NVIDIA's only, and only where the PCI inventory lists
// NVIDIA: host-health reads AMD parts from sysfs and needs no device node for
// them. It does not loosen the fail-closed path. A runtime with no NVIDIA
// toolkit refuses to start the container, and an NVML that still cannot read
// the GPUs the bus lists leaves host-health's verdict an Error.
var nvmlReaders = map[api.TestKind]bool{api.KindHostHealth: true}

// Translate turns a planned test into a container invocation.
//
// It mirrors podForTest, which is the one place the operator builds a runner
// pod, and the mirroring is the point: a test that gets /dev/kmsg read-only in
// a cluster must get /dev/kmsg read-only here, or the two dispatchers are
// measuring different things.
func Translate(p Plan, t PlannedTest) (RunSpec, error) {
	vendors := p.Vendors
	if len(vendors) == 0 && p.Vendor != "" {
		vendors = []string{p.Vendor}
	}
	selection, err := runnerimages.ResolveTest(&t.Spec, vendors)
	if err != nil {
		return RunSpec{}, err
	}
	if len(selection.GPUVendors) > 1 {
		return RunSpec{}, fmt.Errorf("one bare-metal runner cannot request both AMD and NVIDIA accelerator access")
	}

	duration := durationSeconds(t.Spec)
	spec := RunSpec{
		Image:       selection.Image,
		HostNetwork: t.Spec.HostNetwork,
		Env: map[string]string{
			"BURNIN_DURATION_SECONDS": fmt.Sprint(duration),
		},
		// The same grace the operator gives a pod beyond its declared duration,
		// so a runner that would have been killed in-cluster is killed here too.
		Timeout: time.Duration(duration+deadlineGraceSeconds) * time.Second,
		// The operator's bound, so the two dispatchers call the same stall a hang.
		HeartbeatTimeout: plan.HeartbeatTimeout(&t.Spec),
		Kind:             string(t.Spec.Kind),
	}

	// Variant axes, injected BEFORE the test's own env so an explicit setting
	// still wins — the same ordering the operator uses, where variantEnv is
	// appended before spec.Runner.Env and Kubernetes takes the last value.
	//
	// This is the half of variant support that reaches the RUNNER. A cell that
	// planned correctly but never received BURNIN_VARIANT_PRECISION would run
	// the default configuration and be reported as the fp4 cell — which is
	// exactly the failure plan.RefuseUnreachableAxes exists to prevent, arrived
	// at by forgetting to inject rather than by an unusable name.
	//
	// Which axes reach the runner, and under what name, is pkg/plan's decision,
	// not this file's. An axis whose name cannot become an environment variable
	// is skipped here as the backstop; cmd/burnin refuses such a plan outright.
	for _, e := range plan.VariantEnv(t.Axes) {
		spec.Env[e.Name] = e.Value
	}

	if t.Spec.Runner != nil {
		spec.Command = t.Spec.Runner.Command
		spec.Args = t.Spec.Runner.Args
		spec.Privileged = t.Spec.Runner.Privileged
		spec.GroupAdd = append([]int64(nil), t.Spec.Runner.SupplementalGroups...)
		if u := t.Spec.Runner.RunAsUser; u != nil {
			uid := *u
			spec.User = &uid
		}
		for _, c := range t.Spec.Runner.Capabilities {
			spec.CapAdd = append(spec.CapAdd, string(c))
		}

		for _, m := range t.Spec.Runner.HostPaths {
			mount := Mount{
				Source:   m.Path,
				Target:   m.MountPath,
				ReadOnly: m.ReadOnly == nil || *m.ReadOnly, // defaults to true
			}
			spec.Mounts = append(spec.Mounts, mount)

			// A character device has to be granted through the runtime's device
			// cgroup, not only bind-mounted, or the container sees the node and
			// cannot open it.
			if m.Type != nil && *m.Type == corev1.HostPathCharDev {
				spec.Devices = append(spec.Devices, m.Path)
			}
			// AND SO DOES EVERY CHARACTER DEVICE INSIDE A MOUNTED DIRECTORY.
			//
			// The rule above keys on the declared type, which is right as far as
			// it goes and covers /dev/kmsg. But the case this project actually
			// ships is a DIRECTORY of devices: pair-network-acceptance.yaml
			// declares /dev/infiniband as `type: Directory`, because uverbs
			// numbering is per-node and not even symmetric across a cable, so no
			// fixed list of nodes is right everywhere.
			//
			// Bind-mounting that directory makes uverbs0-3 visible and leaves
			// them unopenable — `Operation not permitted` — so perftest failed
			// with "Couldn't get context for the device" and no fabric test could
			// run on bare metal. In-cluster the same BurnInTest works, which is
			// how the documented, shipped configuration came to be broken on one
			// dispatcher only (#289).
			//
			// Only the immediate children are granted. Recursing would sweep in
			// by-ibdev/ and by-path/, which hold symlinks to the same nodes, and
			// granting a path twice is noise at best.
			spec.Devices = append(spec.Devices, charDevicesIn(m.Path)...)
			for _, trigger := range memlockTriggers {
				if strings.HasPrefix(m.Path, trigger) {
					spec.UnlimitedMemlock = true
				}
			}
		}

		// The test's own environment is applied LAST so it wins, matching the
		// operator's ordering — except that the operator's injected variables
		// win there. Kept identical here: a profile cannot override the
		// contract's own variables in either dispatcher.
		for _, e := range t.Spec.Runner.Env {
			if _, reserved := contract.ReservedEnv[e.Name]; reserved {
				continue
			}
			v, ok, err := ResolveEnv(p, e)
			if err != nil {
				return RunSpec{}, err
			}
			if !ok {
				// Not resolvable here, and therefore NOT SET — never set to "".
				// cmd/burnin warns about exactly these, from the same function,
				// so the omission is announced rather than discovered by a
				// runner. See ResolveEnv.
				continue
			}
			spec.Env[e.Name] = v
		}
	}

	// How many nodes this test spans, from what this host knows: itself alone,
	// unless a Pair or Group rendezvous says otherwise. The operator sends the
	// run's whole target list; a bare-metal host cannot know more than its own
	// rendezvous tells it, and a Group rank that was never told its size is
	// reported as one rather than guessed.
	spec.Env[contract.EnvRunNodeCount] = fmt.Sprint(runNodeCount(p, t))

	// Rendezvous, for a test whose scope actually has one.
	//
	// Gated on SCOPE, not merely on the flag being present: a Node-scope test in
	// a profile run with --role must not receive BURNIN_ROLE. A runner reading
	// that variable concludes it is one end of a link, and a single-machine test
	// told it is half of a pair will wait for a peer that does not exist.
	if p.Rendezvous != nil {
		switch t.Spec.Scope {
		case api.ScopePair:
			spec.Env["BURNIN_ROLE"] = p.Rendezvous.Role
			setIf(spec.Env, "BURNIN_PEER_HOST", p.Rendezvous.PeerHost)
			setIf(spec.Env, "BURNIN_PEER_NODE", p.Rendezvous.PeerNode)
		case api.ScopeGroup:
			if p.Rendezvous.Rank != nil {
				spec.Env["BURNIN_RANK"] = fmt.Sprint(*p.Rendezvous.Rank)
			}
			if p.Rendezvous.NRanks > 0 {
				spec.Env["BURNIN_NRANKS"] = fmt.Sprint(p.Rendezvous.NRanks)
			}
			setIf(spec.Env, "BURNIN_ROOT_HOST", p.Rendezvous.RootHost)
			setIf(spec.Env, "BURNIN_ROOT_NODE", p.Rendezvous.RootNode)
		}

		// hostNetwork for a fabric test on bare metal, unless the test already
		// asked for it. The RDMA runners want it, and it takes port mapping out
		// of the picture entirely — a NAT'd control channel is a connection
		// error that reads as a bad link.
		if t.Spec.Scope == api.ScopePair || t.Spec.Scope == api.ScopeGroup {
			spec.HostNetwork = true
		}
	}

	// Accelerator access from the resource request, so a profile written for the
	// cluster asks for a device the same way here.
	if len(selection.GPUVendors) == 1 {
		spec.GPUAccess = GPUAccess(selection.GPUVendors[0])
		isolateGPUs(&spec, p, selection.Resources)
	}
	// A node-wide reader of NVIDIA's management library requests no device
	// and still reads every one, as it does in a cluster. See nvmlReaders.
	if spec.GPUAccess == GPUNone && nvmlReaders[t.Spec.Kind] && slices.Contains(vendors, runnerimages.VendorNVIDIA) {
		spec.GPUAccess = GPUNvidia
	}

	confine(&spec, t.Spec)
	spec.ShmSize = shmSize(spec.Mounts, t.Spec)

	sort.Slice(spec.Mounts, func(i, j int) bool { return spec.Mounts[i].Target < spec.Mounts[j].Target })
	sort.Strings(spec.Devices)

	// A request-free NVIDIA runner sees every GPU in a cluster through its
	// image's NVIDIA_VISIBLE_DEVICES=all; here it gets the same. See
	// nvidiaInjectedKinds.
	grantInjectedNVIDIA(&spec, t.Spec.Kind, vendors)
	return spec, nil
}

// isolateGPUs hands a test the number of accelerators its limit asks for,
// as the operator's pod gets them, rather than the whole board.
//
// The test spec has always been the allocation in-cluster: nvidia.com/gpu: "1"
// is one device, and the runner, told BURNIN_RESOURCE_LIMITS, iterates exactly
// that one. Here every accelerator test got `--gpus all`, so the same profile
// that measured one GPU in a cluster measured and folded all of them on bare
// metal — the first 4-GPU run folded four devices into one row for a 1-GPU
// limit, and the per-device evidence the limit was written to produce never
// existed.
//
// A limit that meets or exceeds what the bus lists still means the board (the
// samples ask for "8", and a 4-GPU host has no fifth device to refuse). An
// unknown bus changes nothing: with no count to compare against, isolating
// could ask the runtime for devices that do not exist. When it does isolate,
// BURNIN_RESOURCE_LIMITS carries the limits verbatim, the operator's
// resourceLimitsEnv rendering, so a runtime that shows more than was asked
// (a privileged container sees every device node) is the runner's exit-3
// "allocated N, shows M" rather than a silent fold.
func isolateGPUs(spec *RunSpec, p Plan, res corev1.ResourceRequirements) {
	vendor := string(spec.GPUAccess)
	n := gpuCountFor(res, vendor)
	onBus := p.PCIAccelerators[vendor]
	if n <= 0 || onBus <= 0 || n >= onBus {
		return
	}
	spec.GPUCount = n
	spec.Env["BURNIN_RESOURCE_LIMITS"] = resourceLimitsEnv(res)
}

// gpuCountFor is the whole-device count the test asks of vendor: its
// "<domain>/gpu" limit, else request. A partitioned resource (MIG, AMD
// compute partitions) is not a count of boards' devices, so it isolates
// nothing and returns 0.
func gpuCountFor(res corev1.ResourceRequirements, vendor string) int {
	for domain, v := range contract.AcceleratorVendorDomains {
		if v != vendor {
			continue
		}
		name := corev1.ResourceName(domain + "/gpu")
		for _, list := range []corev1.ResourceList{res.Limits, res.Requests} {
			if q, ok := list[name]; ok {
				if v, ok := q.AsInt64(); ok && v > 0 {
					return int(v)
				}
				return 0
			}
		}
	}
	return 0
}

// resourceLimitsEnv renders limits as the operator does (internal/controller
// resourceLimitsEnv): name=quantity, sorted by name, comma-joined.
func resourceLimitsEnv(res corev1.ResourceRequirements) string {
	list := res.Limits
	if len(list) == 0 {
		list = res.Requests
	}
	names := make([]string, 0, len(list))
	for n := range list {
		names = append(names, string(n))
	}
	sort.Strings(names)
	parts := make([]string, 0, len(names))
	for _, n := range names {
		q := list[corev1.ResourceName(n)]
		parts = append(parts, n+"="+q.String())
	}
	return strings.Join(parts, ",")
}

// confine applies the default confinement, from the same per-kind table the
// operator reads. A runner that breaks under it must break on both
// dispatchers, or the two are measuring different things.
func confine(spec *RunSpec, test api.BurnInTestSpec) {
	posture := runnerimages.PostureFor(test.Kind)
	spec.CapDropAll = true
	spec.NoNewPrivileges = !spec.Privileged
	for _, c := range spec.CapAdd {
		if c == "SYS_ADMIN" || c == "CAP_SYS_ADMIN" {
			spec.NoNewPrivileges = false
		}
	}
	// An explicit runAsUser outranks the table, as it does in-cluster.
	if spec.User == nil && posture.NonRoot {
		uid, gid := runnerimages.NonRootUID, runnerimages.NonRootUID
		spec.User, spec.Group = &uid, &gid
	}
	if posture.ReadOnlyRoot {
		spec.ReadOnlyRoot = true
		for _, m := range spec.Mounts {
			if m.Target == runnerimages.ScratchPath {
				// The test's own mount at the scratch path is the one asked for.
				return
			}
		}
		spec.Tmpfs = []string{runnerimages.ScratchPath}
	}
}

// shmSize is the /dev/shm a test's container gets, from the table the operator
// reads too (podsecurity.go's sharedMemoryVolume). A test that mounts its own
// /dev/shm keeps it, as the operator keeps a declared mount there.
func shmSize(mounts []Mount, test api.BurnInTestSpec) int64 {
	for _, m := range mounts {
		if m.Target == runnerimages.SharedMemoryPath {
			return 0
		}
	}
	return runnerimages.SharedMemorySize(&test)
}

// Downward-API field paths this dispatcher can answer for itself.
//
// Deliberately the two that name the MACHINE, and no more. Everything else a
// fieldRef can select — metadata.name, metadata.namespace, status.podIP,
// spec.serviceAccountName — is a fact about a POD, and there is no pod here.
// Inventing values for them would be inventing a cluster.
const (
	fieldHostIP   = "status.hostIP"
	fieldNodeName = "spec.nodeName"
)

// ResolveEnv answers what one of a test's declared environment variables is
// worth on this machine.
//
// It returns (value, true, nil) for a variable this dispatcher can set,
// (_, false, nil) for one it cannot, and an error for one it SHOULD be able to
// set and could not.
//
// # The bug this exists to end
//
// A BurnInTest may set spec.runner.env with a valueFrom rather than a value —
// `status.hostIP` through the Downward API is the documented way for a runner
// to learn the address its peers reach it on, and it survives podForTest
// verbatim because Kubernetes resolves it. This dispatcher copied e.Value, and
// e.Value on a valueFrom entry is the EMPTY STRING. So the variable was set,
// and set to nothing: a runner that checked `if [ -n "$HOST_IP" ]` took the
// wrong branch, and one that used it built an address of ":9000". The same
// BurnInTest worked in a cluster, which is the shape of failure this project's
// parity ledger exists to catch.
//
// # Why absence rather than empty
//
// A variable this cannot resolve is NOT SET AT ALL, and cmd/burnin warns about
// it by name. That is the same rule the runners emit metrics under: absence is
// not a declaration, and a value nobody established must never be presented as
// one. A runner meeting an unset variable can fail loudly or skip honestly; a
// runner meeting an empty one cannot tell the difference between "the cluster
// says this is blank" and "nobody ever asked".
//
// # Why status.hostIP is an ERROR when unknown
//
// The two paths below are questions about the machine, and this dispatcher is
// standing on the machine. If it cannot answer status.hostIP, the host has no
// routable address at all, and a test that asked for it cannot do what it was
// written to do. That is refused at plan time, naming the variable — not
// silently omitted, which would leave the same hole this function closes.
func ResolveEnv(p Plan, e corev1.EnvVar) (string, bool, error) {
	if e.ValueFrom == nil {
		return e.Value, true, nil
	}
	ref := e.ValueFrom.FieldRef
	if ref == nil {
		// secretKeyRef, configMapKeyRef, resourceFieldRef: each names an object
		// in a namespace, and there is no apiserver here to hold one.
		return "", false, nil
	}

	switch ref.FieldPath {
	case fieldHostIP:
		if p.HostIP == "" {
			return "", false, fmt.Errorf(
				"env %q asks for %s and this machine has no routable address to answer with — "+
					"pkg/hostinfo found neither a default route nor a global unicast address. "+
					"Set one, or give the variable a literal value for this run",
				e.Name, fieldHostIP)
		}
		return p.HostIP, true, nil

	case fieldNodeName:
		if p.Node == "" {
			return "", false, fmt.Errorf(
				"env %q asks for %s and this run has no node name; pass --node", e.Name, fieldNodeName)
		}
		return p.Node, true, nil
	}
	return "", false, nil
}

// UnresolvableEnv names the variables a test declares that this dispatcher will
// not set, each with the reason, so cmd/burnin can warn before anything runs.
//
// It asks ResolveEnv rather than restating its rules, so a path that becomes
// resolvable stops being warned about in the same commit — a warning that
// outlived its cause would send someone looking for a problem that is fixed.
// An ERROR from ResolveEnv is not listed: that is a refusal, and Translate
// raises it as one.
func UnresolvableEnv(p Plan, spec api.BurnInTestSpec) []string {
	if spec.Runner == nil {
		return nil
	}
	var out []string
	for _, e := range spec.Runner.Env {
		if e.ValueFrom == nil {
			continue
		}
		if _, ok, err := ResolveEnv(p, e); ok || err != nil {
			continue
		}
		out = append(out, fmt.Sprintf("%s (%s)", e.Name, describeEnvSource(e.ValueFrom)))
	}
	return out
}

// describeEnvSource names what a valueFrom selects, in the words the profile
// used, so the warning points at the line the author wrote.
func describeEnvSource(src *corev1.EnvVarSource) string {
	switch {
	case src.FieldRef != nil:
		return "fieldRef " + src.FieldRef.FieldPath
	case src.SecretKeyRef != nil:
		return "secretKeyRef " + src.SecretKeyRef.Name + "/" + src.SecretKeyRef.Key
	case src.ConfigMapKeyRef != nil:
		return "configMapKeyRef " + src.ConfigMapKeyRef.Name + "/" + src.ConfigMapKeyRef.Key
	case src.ResourceFieldRef != nil:
		return "resourceFieldRef " + src.ResourceFieldRef.Resource
	}
	return "valueFrom"
}

// charDevicesIn lists the character devices directly inside a directory.
//
// Reads the host filesystem, which makes Translate environment-dependent — so it
// is a seam (statDir) that tests replace, and it returns nothing rather than an
// error for a path that is not a directory or cannot be read. A missing device
// is the runtime's to report: refusing to translate here would turn "this node
// has no RDMA" into a CLI error instead of the runner's own honest Skip.
var statDir = func(dir string) ([]os.DirEntry, error) { return os.ReadDir(dir) }

func charDevicesIn(dir string) []string {
	entries, err := statDir(dir)
	if err != nil {
		return nil
	}
	var out []string
	for _, e := range entries {
		info, err := e.Info()
		if err != nil || info.Mode()&os.ModeCharDevice == 0 {
			continue
		}
		out = append(out, filepath.Join(dir, e.Name()))
	}
	return out
}

// deadlineGraceSeconds matches the operator's own grace beyond the declared
// duration, so a hung runner is killed on the same schedule either way.
const deadlineGraceSeconds = 120

// defaultDurationSeconds is what a test that declares none gets, matching the
// operator's default.
const defaultDurationSeconds = 600

// durationSeconds is the WHOLE duration, and it deliberately ignores spec.soak.
//
// The operator divides a soak into segments so that an eviction, a drain or a
// kubelet restart costs one window instead of the week — and every one of those
// is a thing a cluster does. There is no cluster here, and without a journal
// nothing could keep what a window established, so segmenting would buy nothing.
// A journalled run (Options.Journal) does segment — a reboot or a dropped
// session is this path's eviction — and runTest overrides this per segment.
//
// The two dispatchers still reach the same verdict from the same evidence, which
// is the promise pkg/localrun exists under, and the aggregation rules are exactly
// what make that true: elapsedS SUMS, so 672 windows of 900 seconds is the same
// 604,800 as one; a floor takes the worst window and a ceiling the highest, which
// is what a single full-length runner reports anyway; and a lifetime total takes
// the last reading either way. A segmented soak and one long execution are the
// same measurement, which is the property that made segmenting safe in the first
// place.
func durationSeconds(spec api.BurnInTestSpec) int32 {
	if spec.DurationSeconds > 0 {
		return spec.DurationSeconds
	}
	return defaultDurationSeconds
}

// setIf sets a variable only when there is a value.
//
// An empty BURNIN_PEER_HOST is worse than none: a runner that checks presence
// rather than content would dial the empty string.
func setIf(env map[string]string, k, v string) {
	if v != "" {
		env[k] = v
	}
}

// VendorResourceNames lists the extended-resource names this package treats as
// an accelerator request, sorted. Exported for the guard that holds this table
// and the runners' own allow-sets (device_fold.h, nvidiaResources /
// amdResources) to the same names: a resource the CLI maps to a vendor that a
// runner then refuses as unrecognised — or the reverse — is one profile meaning
// two things across the two dispatchers.
func VendorResourceNames() []string {
	return runnerimages.ResourceNames()
}

// VendorResourcePrefixes lists the count-shaped resource families.
func VendorResourcePrefixes() []string { return runnerimages.ResourcePrefixes() }

// runNodeCount is BURNIN_RUN_NODE_COUNT for this host: one, except at Pair scope
// with a peer (two) and at Group scope with a declared size.
func runNodeCount(p Plan, t PlannedTest) int {
	if p.Rendezvous == nil {
		return 1
	}
	switch t.Spec.Scope {
	case api.ScopePair:
		if p.Rendezvous.PeerNode != "" || p.Rendezvous.PeerHost != "" {
			return 2
		}
	case api.ScopeGroup:
		if p.Rendezvous.NRanks > 0 {
			return int(p.Rendezvous.NRanks)
		}
	}
	return 1
}
