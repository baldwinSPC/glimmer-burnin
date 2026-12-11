# Accelerator modes: MIG, vGPU, confidential computing, AMD partitions

A burn-in verdict is a statement about a part. Five configurations change what
a runner measures without changing the part:

| Mode | What a runner sees instead of the whole device |
|---|---|
| NVIDIA **MIG** enabled | instances. Clock, temperature and power are shared by all of them, and the device-count budget counts instances (`nvidia.com/mig-*`), not parts |
| NVIDIA **vGPU** (guest or host) | a time slice or fraction of a card, shared with other VMs |
| NVIDIA **confidential computing** on | the whole device, but every host-device transfer bounced through encrypted buffers, so transfer bandwidth describes the encryption path |
| AMD **compute partition** other than SPX | several HIP devices behind one PCI address, each a slice of the part |
| AMD **memory partition** other than NPS1 | device memory split into NUMA domains; a bandwidth figure describes one |

Pass-through (a whole device handed to a VM) is not on this list: the guest
sees the whole part.

## The decision

**Acceptance is certified in the whole-device mode unless the profile declares
otherwise.** A node in an undeclared mode is refused, not passed and not
skipped.

- `host-health` reads every mode it can (`nvidia-smi` for MIG, vGPU and CC;
  amdgpu sysfs for partitions), records it, and exits 3 (`Error`) with a
  message naming the mode when the profile's `BURNIN_ACCELERATOR_MODES` does not
  accept it. The default accepts MIG disabled (or unsupported), CC off, no
  virtualisation or pass-through, SPX and NPS1. See the runner's
  [README](../../runners/host-health/README.md#accelerator-modes).
- It is `Error`, not `Fail`: the mode is configuration, not a fault in the part,
  and `Fail` is never retried. It is not `Skip`: a skip never stops a run from
  passing, which is the silent certification this exists to prevent.
- A mode that could not be read is omitted and refuses nothing. Only a mode the
  hardware positively reported is refused.
- `fingerprint-probe` records the sysfs half (AMD partitions per device, SR-IOV
  virtual functions) beside the PCI identity it qualifies.

A profile written for a partitioned fleet declares it, for example
`BURNIN_ACCELERATOR_MODES=mig=enabled`. What each kind then does in that mode:

| Kind | Under MIG | Under vGPU / CC / AMD partitions |
|---|---|---|
| `thermal-soak`, `gpu-burn`, `power-swing` | each MIG device is a declared per-device Skip; every device MIG is a declared `<PREFIX>_SKIP` (exit 2). Whole-device properties cannot be attributed to an instance | not detected by the runner |
| `clockprobe` | each MIG device is skipped with a reason; the SM clock is a whole-device property | not detected by the runner |
| `compute-smoke`, `gemm-sweep`, `memory-bw` (and `-rocm`) | tests each allocated instance; `deviceCount` counts instances; spreads are `n/a` | not detected by the runner. Under CC, host-device bandwidth is the encrypted path |
| `dcgm-diag`, `nccl`, `ib-write-bw`, `gpudirect-rdma` | not handled in the runner and not verified on hardware | not detected by the runner |
| `host-health` | records and refuses unless declared | records and refuses unless declared |
| `fingerprint-probe` | not visible in sysfs | records AMD partitions and SR-IOV VFs |

So the refusal holds only for a profile that includes `host-health`. A profile
that omits it gets no mode check.

## Not done yet

- **Run-level enforcement without host-health.** Refusing a mode for every
  profile, whatever kinds it runs, belongs in the run reconciler, read from the
  node's fingerprint.
- **The NodeFingerprint object.** MIG labels (`mig.*`) are already part of its
  digest. CC, vGPU and partition labels are not, and adding them changes the
  digest scheme.
- **Mode detection inside the CUDA and HIP runners**, so that `compute-smoke`
  or `memory-bw` can refuse CC or a vGPU slice itself. Those changes need
  hardware builds.
- **AMD partitions in the device fold** (#669): mapping HIP devices to
  partitions, correlating several HIP devices with one PCI address in sysfs,
  and accepting the device plugin's partition resource names alongside
  `amd.com/gpu`.
