# NVIDIA HGX H100 and H200: first-contact plan

**Status: written before the hardware arrives. Nothing on this page has been
measured by this project.** The checklist part of [#772]; the profile, image
and DCGM work that issue also asks for are separate. Read
[the shared rules](README.md#rules-that-apply-on-every-platform) first.

H100 nodes rent by the hour, so this first contact may happen on a node this
project does not own. Plan for what a rented node withholds: there may be no
BMC access (so no Redfish), no root (so no `dmesg` and no host sysfs mounts),
and a hypervisor between the runner and the GPU. Each capture below says what
it needs, and a capture that cannot run is recorded as **not available on
this node**, never silently omitted.

## Platform facts

Each row is what the linked vendor page states, and nothing more.

| Fact | H100 SXM | H200 SXM | Source |
|---|---|---|---|
| GPU memory | 80 GB | 141 GB | [H100][nv-h100], [H200][nv-h200] |
| Memory bandwidth | 3.35 TB/s | 4.8 TB/s | [H100][nv-h100], [H200][nv-h200] |
| Max TDP | up to 700 W (configurable) | up to 700 W (configurable) | [H100][nv-h100], [H200][nv-h200] |
| NVLink | 900 GB/s, fourth generation | 900 GB/s | [H100][nv-h100], [H200][nv-h200] |
| NVLinks per GPU | 18 | 18 | [NVLink][nv-nvlink], fourth generation |
| MIG | up to 7 instances at 10 GB | up to 7 instances at 18 GB | [H100][nv-h100], [H200][nv-h200] |
| Compute capability | 9.0 | 9.0 | [CUDA GPU compute capability][nv-cc] |
| DCGM diagnostic levels | `-r 1` to `4`; on 8-GPU Hopper, level 3 under 35 min, level 4 under 2.25 h | same | [DCGM diagnostics][nv-dcgm] |
| NVLink error counters | `nvidia-smi nvlink -e` (replay, recovery and CRC counters on NVLink 4) | same | [nvidia-smi reference][nv-smi] |

The H200 figures are marked preliminary on NVIDIA's page. "Configurable" TDP
means the enforced limit on a given node is read, not assumed: a cloud node
may be capped below 700 W.

## Capture, in order

1. **Redfish tree, read-only**, where a BMC is reachable (owned hardware): a
   `GET` crawl of `/redfish/v1`, split by subtree. On a rented node, record
   "no BMC access".
2. **Host inventory**: `nvidia-smi -q -x`,
   `nvidia-smi --query-gpu=index,name,uuid,pci.bus_id,compute_cap,memory.total,power.limit,power.default_limit,power.max_limit,clocks.max.sm --format=csv`,
   `lspci -nn`, and a `fingerprint-probe` run. Record whether the node is
   virtualised (`nvidia-smi -q` reports the virtualisation mode).
3. **Power and thermal state**: `nvidia-smi -q -d POWER,TEMPERATURE,PERFORMANCE`
   per GPU, at rest.
4. **NVLink topology and counters at rest**: `nvidia-smi topo -m`,
   `nvidia-smi nvlink -s`, `nvidia-smi nvlink -e`, and, where DCGM is
   present, `dcgmi nvlink --errors -g 0`. Every GPU should show a link to
   every other GPU through the switches; record the matrix as the fixture.
5. **Retired pages and ECC**: `nvidia-smi -q -d PAGE_RETIREMENT,ECC` (on
   Hopper, row remapping: `-d ROW_REMAPPER`).
6. **Kernel log baseline** where root allows: `dmesg` filtered for
   `NVRM: Xid`.
7. **Repeat steps 4 and 5 after each load phase.**

## Run thresholdless first

Every run below uses a profile with no thresholds and `spec.baseline: true`.
On a rented node, `burnin run` on the bare host is usually the only
dispatcher available ([bare-metal](../bare-metal.md)).

1. `fingerprint-probe` (`acceleratorCount` should be 8), `host-health`.
2. `memory-stress`, `disk-io`, `tcp-baseline`.
3. `memory-bw` with its peer cases, for the per-GPU peer spread.
4. `clockprobe`, `thermal-soak`, `gpu-burn`.
5. `nccl` at Node scope across all eight GPUs. The amd64 default build
   targets `sm_90`, which is this part.
5a. `p2p-link-soak` (`config/samples/p2p-link-soak.yaml`, 1800 s) with the
    commented `p2pActiveLinksMin Equal 18` gate enabled: 56 directed links,
    `p2pMiscompares` 0, `p2pLinkErrors` a number (the legacy NVLink 4
    counters), and 18 links up on every GPU.
6. `dcgm-diag` from a site-supplied image: level 1, 2, 3, then 4 if the
   rental window allows (under 2.25 hours on 8 GPUs per NVIDIA).

Expected outcomes that are not faults:

- `compute-smoke` **skips** (its kernels exist for `12.x` only).
- `gemm-sweep`'s amd64 default is `sm_120a`, which does not run on 9.0;
  build a site image with `CUDA_ARCH=sm_90a` (or `sm_90`) first.
- On a rented node where `/dev/kmsg` cannot be mounted, `host-health` reports
  `xid_source=none` and omits `xidEvents` rather than printing a false zero.
  An omitted metric fails any gate on it, so the Xid gate stays out of every
  profile used on that node, and the Xid check is recorded as not done.

## Open questions

- **H100 or H200, and which memory size**: read in step 2, since rental
  listings are not always precise.
- **Enforced power limit** on a rented node, and whether it can be raised.
- **NVLink counters inside a VM**: whether `nvidia-smi nvlink -e` and DCGM
  NVLink fields are available to a guest on the rented node.
- **DCGM level 4 support** on the rented SKU and driver.
- **Redfish resource names** on owned hardware, which vary by system vendor.

## Go/no-go

**Go** to pin thresholds when every line holds:

- [ ] 8 GPUs visible, compute capability 9.0, memory size recorded.
- [ ] Every NVLink up; counters zero at rest and unchanged after load.
- [ ] No Xid (where readable); no uncorrectable ECC; no pending row remaps or
      retired pages.
- [ ] `dcgm-diag` level 3 passes, or every non-pass is explained.
- [ ] Five clean thresholdless runs promoted with `burnin baseline promote`.
      On rented hardware, all five on the same node: runs whose fingerprints
      differ are refused.
- [ ] Every skip, and every capture marked not available, explained.
- [ ] Fixtures committed (sanitised), and every open question answered here
      or filed as an issue.

**No-go**: fewer than 8 GPUs; an NVLink down; any uncorrectable ECC or
pending row remap on first contact; an enforced power limit below the
default with no explanation from the provider. On a rented node, a no-go
means return the node and record why; it is not a verdict on the SKU.

[#772]: https://github.com/baldwinSPC/glimmer-burnin/issues/772
[nv-h100]: https://www.nvidia.com/en-us/data-center/h100/
[nv-h200]: https://www.nvidia.com/en-us/data-center/h200/
[nv-cc]: https://developer.nvidia.com/cuda/gpus
[nv-smi]: https://docs.nvidia.com/deploy/nvidia-smi/
[nv-dcgm]: https://docs.nvidia.com/datacenter/dcgm/latest/user-guide/dcgm-diagnostics.html
[nv-nvlink]: https://www.nvidia.com/en-us/data-center/nvlink/
