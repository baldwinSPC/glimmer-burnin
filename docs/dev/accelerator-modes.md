# Accelerator modes: MIG, vGPU, confidential computing, AMD partitions

A burn-in verdict is a statement about a part. Five configurations change what
a runner measures without changing the part:

| Mode | What a runner sees instead of the whole device |
|---|---|
| NVIDIA **MIG** enabled | instances. Clock, temperature and power are shared by all of them, and the device-count budget counts instances (`nvidia.com/mig-*`), not parts |
| NVIDIA **vGPU** (guest or host) | a time slice or fraction of a card, shared with other VMs |
| NVIDIA **confidential computing** on | the whole device, but every host-device transfer bounced through encrypted buffers, so transfer bandwidth describes the encryption path |
| AMD **compute partition** other than SPX | several HIP devices on one part, each a slice of it |
| AMD **memory partition** other than NPS1 | device memory split into NUMA domains; a bandwidth figure describes one |

Pass-through (a whole device handed to a VM) is not on this list: the guest
sees the whole part.

## The decision

**Acceptance is certified in the whole-device mode unless the profile declares
otherwise.** A node in an undeclared mode is refused, not passed and not
skipped.

The declaration is the profile's `spec.acceleratorModes`. Each field lists the
values the profile accepts; an unset field keeps the whole-device default; `any`
accepts every value:

```yaml
spec:
  acceleratorModes:
    mig: [enabled]
    computePartition: [cpx, spx]
```

| Dimension | Values | Default |
|---|---|---|
| `mig` | `enabled`, `disabled` (a part with no MIG is judged `disabled`) | `disabled` |
| `cc` | `on`, `off`, `devtools` | `off` |
| `virtualization` | `none`, `passthrough`, `vgpu`, `hostvgpu`, `hostvsga` | `none`, `passthrough` |
| `computePartition` | `spx`, `dpx`, `tpx`, `qpx`, `cpx` | `spx` |
| `memoryPartition` | `nps1`, `nps2`, `nps3`, `nps4`, `nps6`, `nps8` | `nps1` |

The vocabulary is `pkg/contract`'s `AcceleratorModeDimensions`. The partition
values are the strings amdgpu prints in `current_compute_partition` and
`current_memory_partition` (`drivers/gpu/drm/amd/amdgpu/amdgpu_gfx.c`,
`amdgpu_gmc.c`), lower-cased.

It is enforced in two places, against the same declaration:

1. **At start, for every profile that touches an accelerator** (any test that
   requests a vendor accelerator resource, or host-health). Before the plan is
   pinned and before anything is cordoned, the run reads each target's
   `NodeFingerprint.status.acceleratorModes`. A target recorded in a mode the
   profile does not accept refuses the whole run: phase `Error`, `Admitted`
   condition `False` with reason `AcceleratorModeUndeclared`, and a message
   naming every such node and mode. `spec.force` does not override it.
   (`internal/controller/plan.go`, `admitAcceleratorModes`.)
2. **In the runner.** The operator passes the declaration to every host-health
   test as `BURNIN_ACCELERATOR_MODES`. host-health reads the modes live and
   exits 3 on an undeclared one. A test that sets that variable itself must say
   exactly what the profile says, or the plan is refused.

Why these outcomes:

- It is `Error`, not `Fail`. The mode is configuration, not a fault in the part,
  and `Fail` is never retried. It is not `Skip`, because a skip never stops a
  run from passing.
- A mode that could not be read is not refused. A target whose fingerprint
  records no mode is admitted, and the run's `AcceleratorModesVerified`
  condition is `False` with reason `ModesNotRecorded`, naming the target. Absence
  is not a declaration in either direction.
- A profile with no accelerator test (TCP, disk) is not checked: a disk test on
  a MIG node measures what it always measures.

## Where the recorded mode comes from

The runners measure it, and the NodeFingerprint controller copies the newest
reading of each dimension from finished, single-node results onto
`status.acceleratorModes` (`internal/controller/acceleratormodes.go`):

| Dimension | Read by |
|---|---|
| `mig`, `cc`, `virtualization` | host-health (`nvidia-smi`) |
| `computePartition`, `memoryPartition` | host-health (amdgpu sysfs) and fingerprint-probe (per PCI device) |

A node whose devices disagree records every value joined by `+`
(`disabled+enabled`). A dimension that no remaining run reports keeps its last
recorded value, because deleting a run does not change the node's mode.

**The modes are not part of the fingerprint digest.** If a node changes mode,
the next run sees it, but the fingerprint does not report drift. Adding the
modes to the digest changes the digest scheme. That should be done once, on
purpose, together with the scheme change already planned. It should not happen
as a side effect of adding a field.

## AMD partitions in the device budget and fold

AMD's device plugin names a partitioned part according to
`-resource_naming_strategy` (from the ROCm `k8s-device-plugin` configuration
guide, `docs/user-guide/configuration.md`, and `internal/pkg/naming/naming.go`):

| Strategy | Resource name | Example |
|---|---|---|
| `single` (default) | `amd.com/gpu` for every device, partitioned or not; not supported on a node mixing partition styles | 8 × MI300X in CPX/NPS4 → `amd.com/gpu: 64` |
| `mixed` | `amd.com/<compute>_<memory>`, lower case | → `amd.com/cpx_nps4: 64`; 5 SPX + 3 CPX parts → `amd.com/spx_nps1: 5`, `amd.com/cpx_nps1: 24` |
| `product` | `amd.com/gpu-<product>-<compute>-<memory>` | → `amd.com/gpu-mi300x-cpx-nps4: 32`; an unpartitionable MI210 → `amd.com/gpu-mi210` |

Each of these is a count of the devices the pod sees, which are partitions
under CPX. So `device_fold.h`'s `amdResources()` and `pkg/localrun` both
recognise the prefixes `amd.com/gpu-` and `amd.com/{spx,dpx,tpx,qpx,cpx}_`,
and sum them into the budget just like `amd.com/gpu`.

How HIP devices map to partitions: in amdgpu, the first partition of a part is
the PCI device itself. The others are `amdgpu_xcp_<n>` platform devices
(`amdgpu_xcp.c`, `amdxcp/amdgpu_xcp_drv.c`), not PCI functions, so they have
no bus id of their own. The fold assumes the runtime reports the parent part's
bus id for each partition; this has not been checked on hardware.
`device_fold.h`'s `mapPartitions` groups the folded devices by bus id into
physical parts. NVIDIA MIG instances group the same way.
When a part backs more than one device:

- `deviceCount` counts partitions,
- `device_parts` (`deviceParts`) is printed with the number of physical parts,
- every spread is `n/a`, because partitions share one clock, power and thermal
  domain.

The header is unit-tested by plain C++ under `make test`. The HIP and CUDA
runners that include it have not been rebuilt.

## What each kind does in a declared mode

| Kind | Under MIG | Under AMD partitions | Under vGPU / CC |
|---|---|---|---|
| `thermal-soak`, `gpu-burn`, `power-swing` | each MIG device is a declared per-device Skip; when every device is MIG, the test is a declared `<PREFIX>_SKIP` (exit 2) | the fold groups partitions by part; spreads are `n/a` | not detected by the runner |
| `clockprobe` | each MIG device is skipped with a reason | as above | not detected by the runner |
| `compute-smoke`, `gemm-sweep` (and `-rocm`), `memory-bw-rocm` | tests each allocated instance; `deviceCount` counts instances; spreads are `n/a` | tests each partition; `deviceParts` names the parts | not detected by the runner; under CC, host-device bandwidth is the encrypted path |
| `memory-bw`, `dcgm-diag`, `nccl`, `ib-write-bw`, `gpudirect-rdma` | not handled in the runner and not verified on hardware | not verified | not detected by the runner |
| `host-health` | records and refuses unless declared | records and refuses unless declared | records and refuses unless declared |
| `fingerprint-probe` | not visible in sysfs | records per PCI device | records SR-IOV VFs |

None of this has been run on a MIG, vGPU, CC or partitioned node. The runner
output formats come from driver source and AMD documentation, not from captured
output.
