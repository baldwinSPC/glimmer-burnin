# NVIDIA HGX B300: first-contact plan

**Status: written before the hardware arrives. Nothing on this page has been
measured by this project.** The checklist part of [#773]; the profile and
image work that issue also asks for are separate. Read
[the shared rules](README.md#rules-that-apply-on-every-platform) first.

## Platform facts

Each row is what the linked vendor page states, and nothing more.

| Fact | Value | Source |
|---|---|---|
| GPUs | 8 Blackwell Ultra SXM | [NVIDIA HGX][nv-hgx] |
| GPU memory, node total | 2.1 TB | [NVIDIA HGX][nv-hgx] |
| NVLink | fifth generation, through NVLink 5 Switch; 1.8 TB/s GPU-to-GPU, 14.4 TB/s total | [NVIDIA HGX][nv-hgx] |
| Networking bandwidth | 1.6 TB/s | [NVIDIA HGX][nv-hgx] |
| Compute capability | 10.3 | [CUDA GPU compute capability][nv-cc] |
| `a` targets | run only on the exact compute capability they name | [CUDA compute capabilities][nv-cc-guide] |
| NVLink 5 error counters | `nvidia-smi nvlink -e`: packets, bytes, malformed-packet and buffer-overrun errors, symbol and FEC errors, effective BER, link recovery events | [nvidia-smi reference][nv-smi] |
| Per GPU (Blackwell Ultra) | 288 GB HBM3E at 8 TB/s; NVLink 5, 18 links x 100 GB/s; host interface PCIe Gen6 x16 (256 GB/s); TGP "up to 1,400 W" (the architecture's maximum, not this SKU's) | [Inside Blackwell Ultra][nv-bwu], tables 1 and 2 |
| Legacy NVLink counters | NVML marks the replay, recovery and CRC data-link counters "unsupported for Blackwell+" and names the `NVML_FI_DEV_NVLINK_COUNT_*` field ids as the replacement; `p2p-link-soak` reads those here | `nvml.h`, NVML 13.5.37 ([NVML dev archive][nv-nvml]) |
| DCGM diagnostic levels | `dcgmi diag -r 1` to `4`; level 3 is under 35 minutes and level 4 under 2.25 hours on an 8-GPU Hopper system | [DCGM diagnostics][nv-dcgm] |

**Unconfirmed**, and used below with that label: per-GPU memory and power
envelope (the issue asks for both to be **read from the device**, which is
what step 3 does), the BMC's Redfish resource names (they vary by system
vendor), and whether DCGM's level 4 timings carry over from Hopper.

## Capture, in order

1. **Redfish tree, read-only**, from the node BMC: a `GET` crawl of
   `/redfish/v1`, split by subtree. Fixture: `FirmwareInventory` and one
   GPU `Processors` resource, sanitised. Resource names are vendor-specific
   and **unconfirmed**.
2. **Host inventory**: `nvidia-smi -q -x`, `nvidia-smi --query-gpu=index,uuid,pci.bus_id,compute_cap,memory.total,power.limit,power.default_limit,power.max_limit,clocks.max.sm --format=csv`,
   `lspci -nn`, and a `fingerprint-probe` run.
3. **Power and thermal envelope read from the device**:
   `nvidia-smi -q -d POWER,TEMPERATURE,PERFORMANCE` per GPU — enforced,
   default and maximum power limits, slowdown and shutdown temperatures, and
   the current clock event reasons. These are the inputs [#773] needs for a
   predicted profile; write them into it rather than any datasheet value.
4. **NVLink topology and counters at rest**: `nvidia-smi topo -m`,
   `nvidia-smi nvlink -s`, `nvidia-smi nvlink -e`, and
   `dcgmi nvlink --errors -g 0` where DCGM is installed.
5. **Kernel log baseline**: `dmesg` filtered for `NVRM: Xid`.
6. **Repeat step 4 after each load phase.**

## Run thresholdless first

Every run below uses a profile with no thresholds and `spec.baseline: true`.

1. `fingerprint-probe` (`acceleratorCount` should be 8), `host-health`.
2. `memory-stress`, `disk-io`, `tcp-baseline`, then `ib-write-bw` (Pair) to a
   second node if one exists.
3. `memory-bw`, including its peer cases: eight GPUs through NVLink switches
   is exactly what the per-GPU peer spread is for.
4. `clockprobe`, `thermal-soak`, `gpu-burn`, one GPU at a time before all
   eight, with step 3's readings logged throughout.
5. `nccl` at Node scope across all eight GPUs.
5a. `p2p-link-soak` (`config/samples/p2p-link-soak.yaml`, 1800 s) with the
    commented `p2pActiveLinksMin Equal 18` gate enabled: 56 directed links,
    `p2pMiscompares` 0, `p2pLinkErrors` a number (not `n/a`, which would mean
    the NVLink 5 fields did not answer), and 18 links up on every GPU.
6. `dcgm-diag` from a site-supplied image: level 1, 2, then 3.

Expected outcomes that are not faults:

- `compute-smoke` reports an **Error** (exit 3, hardware unjudged), not a
  skip: 10.3 is in scope for NVFP4, but the default build's kernel is `12.x`
  only. Use `compute-smoke-sm10x:v0.11.3-unverified` (or build
  `runners/compute-smoke-sm10x`) for this part.
- `gemm-sweep` and `nccl` default builds carry no device code for 10.3 on
  amd64 (`sm_120a` and `sm_90` respectively). `gemm-sweep`'s fp4/fp8 kernels
  are SM12x only, so use `gemm-sweep-sm10x:v0.11.3-unverified` (or build
  `runners/gemm-sweep-sm10x`, default `sm_100f`, #651) rather than a
  `CUDA_ARCH`; use `nccl:v0.11.3-unverified` (`nccl_gencode=sm_103`) or build
  `nccl` with an `NCCL_GENCODE` naming the part before first contact;
  `sm_100a` will not run on 10.3.
- `gpu-burn`, `thermal-soak` and `clockprobe` carry an `sm_100` cubin (their
  only PTX is `compute_121`, which cannot JIT onto 10.3); which code ran on
  10.3 is read from their output.

## Open questions

- **Which reduced-precision cells run on 10.3.** The CUDA guide's tensor-core
  table lists one fewer supported input type at 10.3 than at 10.0; which type
  is missing is not legible in the text consulted. `gemm-sweep`'s per-precision
  cells settle it on first contact.
- **Per-GPU memory and power**, read in step 3.
- **NVLink counters**: whether the NVLink 5 counter set reported by
  `nvidia-smi nvlink -e` is complete on HGX B300, and whether DCGM's NVLink
  error fields agree with it.
- **BMC Redfish resource names**, including whether GPU and NVSwitch
  telemetry is exposed there.
- **DCGM level 4 duration and support** on this SKU.

## Go/no-go

**Go** to pin thresholds when every line holds:

- [ ] 8 GPUs visible, compute capability 10.3 on each.
- [ ] Power limits, temperatures and clock event reasons recorded per GPU and
      written into the predicted profile.
- [ ] Every NVLink up; counters zero at rest and unchanged after load, or
      every change explained.
- [ ] No Xid; no uncorrectable ECC; no retired or pending-retirement pages.
- [ ] `dcgm-diag` level 3 passes, or every non-pass is explained.
- [ ] Five clean thresholdless runs promoted with `burnin baseline promote`.
- [ ] Every skip explained by the list above.
- [ ] Fixtures committed (sanitised), and every open question answered here
      or filed as an issue.

**No-go**: fewer than 8 GPUs; an NVLink that does not come up after a GPU
reset; any uncorrectable ECC on first contact; a power limit enforced below
the default with no administrative cap explaining it.

[#773]: https://github.com/baldwinSPC/glimmer-burnin/issues/773
[nv-hgx]: https://www.nvidia.com/en-us/data-center/hgx/
[nv-cc]: https://developer.nvidia.com/cuda/gpus
[nv-cc-guide]: https://docs.nvidia.com/cuda/cuda-programming-guide/05-appendices/compute-capabilities.html
[nv-smi]: https://docs.nvidia.com/deploy/nvidia-smi/
[nv-dcgm]: https://docs.nvidia.com/datacenter/dcgm/latest/user-guide/dcgm-diagnostics.html
[nv-bwu]: https://developer.nvidia.com/blog/inside-nvidia-blackwell-ultra-the-chip-powering-the-ai-factory-era
[nv-nvml]: https://developer.download.nvidia.com/compute/cuda/redist/cuda_nvml_dev/
