# AMD Instinct MI300X, MI325X and MI355X: first-contact plan

**Status: written before the hardware arrives. Nothing on this page has been
measured by this project, and no `-rocm` runner has run on Instinct
hardware here.** The checklist part of [#775]; the catalog entries, profiles
and CI build targets that issue also asks for are separate. Read
[the shared rules](README.md#rules-that-apply-on-every-platform) first.

One plan covers three parts because they share a node shape: eight OAM GPUs,
fully connected over Infinity Fabric, on one baseboard. MI300X nodes rent by
the hour, so the first contact is likely an MI300X on a node this project
does not own; the same captures then repeat on MI325X and MI355X.

## Platform facts

Each row is what the linked AMD or kernel page states, and nothing more.

| Fact | MI300X | MI325X | MI355X | Source |
|---|---|---|---|---|
| LLVM target | `gfx942` | `gfx942` | `gfx950` | [ROCm GPU specs][rocm-specs] |
| VRAM | 192 GB HBM3 | 256 GB HBM3E | 288 GB HBM3E | [MI300X][ds-mi300x], [MI325X][ds-mi325x], [MI355X][ds-mi355x] data sheets |
| Peak memory bandwidth | 5.3 TB/s | 6 TB/s | 8 TB/s | same |
| Memory clock | up to 5.2 GT/s | up to 6.0 GT/s | 8 Gbps | data sheets; MI355X from [MI350 microarchitecture][rocm-mi350] |
| Compute units | 304 | 304 | 256 | data sheets, [ROCm GPU specs][rocm-specs] |
| Peak engine clock | 2100 MHz | 2100 MHz | 2.4 GHz (MI350X 2.2 GHz) | data sheets |
| Maximum TBP | 750 W | 1000 W | 1400 W, direct liquid cooled (MI350X 1000 W, air cooled) | data sheets, [MI350 microarchitecture][rocm-mi350] |
| Host link | PCIe Gen 5 x16 | PCIe Gen 5 x16 | PCIe Gen 5 x16 | data sheets |
| Infinity Fabric | 7 links x 128 GB/s | 7 links x 128 GB/s | 7 links x 144 GB/s | data sheets ("bidirectional bandwidth between each GPU") |
| Node topology | 8 OAM on UBB 2.0, fully connected | same | same | data sheets, [MI300 microarchitecture][rocm-mi300], [MI350 microarchitecture][rocm-mi350] |
| RAS | full-chip ECC memory, page retirement, page avoidance | same | same | data sheets |
| Compute partitions | SPX, DPX, QPX, CPX | SPX, DPX, QPX, CPX | up to 8 (SPX, DPX, QPX, CPX) | [AMD SMI partitions][amdsmi-part], MI355X data sheet ("up to 8 @ 36 GB") |
| Memory partitions | by compute mode: SPX NPS1; DPX NPS1/NPS2; QPX and CPX NPS1/NPS4; NPS8 not supported on MI300X | same as MI300X (8 XCDs) | **sources disagree**: data sheet "1 or 4", [MI350 microarchitecture][rocm-mi350] NPS1 or NPS2 | as named |

These are vendor peaks, not thresholds. The peak engine clock is **not**
confirmed to be the top `pp_dpm_sclk` level the driver reports, and no source
gives the default power cap (`power1_cap_default`), so the hardware catalog
leaves both unknown and step 3 reads them. The MI355X memory-partition
conflict is settled by `amd-smi partition --memory` on the device; until then
a run uses NPS1, which both sources list.

Documented sysfs paths, all under `/sys/class/drm/card*/device/`:

| Path | What | Source |
|---|---|---|
| `ras/features`, `ras/<block>_err_count` | RAS enable state, per-block correctable and uncorrectable counts | [amdgpu RAS][k-ras] |
| `ras/gpu_vram_bad_pages` | one line per bad page: `pfn : size : flags`, flags `R` reserved, `P` pending, `F` could not be reserved | [amdgpu RAS][k-ras] |
| `xgmi_hive_info/xgmi_hive_id`, `xgmi_hive_info/node<N>/xgmi_device_id` | the hive and its members | [amdgpu XGMI][k-xgmi] |
| `gpu_metrics` | current GPU metrics, including throttler status | [amdgpu thermal][k-thermal] |
| `product_name`, `serial_number`, `unique_id`, `pcie_replay_count` | identity and PCIe replays | [amdgpu misc][k-misc] |

`host-health` reads `ras/*_err_count` and `gpu_vram_bad_pages`,
`memory-bw-rocm` reads `xgmi_hive_info/` for its peer matrix, the `-rocm`
soak runners read `gpu_metrics`, and `fingerprint-probe` reads `unique_id`.

## Capture, in order

1. **Redfish tree, read-only**, where a BMC is reachable (owned hardware): a
   `GET` crawl of `/redfish/v1`, split by subtree. On a rented node, record
   "no BMC access". Resource names vary by system vendor.
2. **Host inventory**: `amd-smi static --json`, `amd-smi list --json`,
   `rocminfo`, `lspci -nn`, the identity files above, and a
   `fingerprint-probe` run. Confirm the `gfx` target from the device, not the
   order.
3. **Power and throttle**: `amd-smi metric --json` per GPU (power cap and
   draw, clocks, temperatures), and a raw copy of each `gpu_metrics` file as
   a fixture. The fixture is the input a future parser is tested
   against; decoding it is not first-contact work.
4. **Infinity Fabric topology at rest**: `amd-smi topology --json`,
   `amd-smi xgmi` (link metrics; flags vary by version, so record
   `amd-smi version` beside it), and the whole `xgmi_hive_info/` tree. All
   eight GPUs should share one hive ID.
5. **RAS and bad pages at rest**: every `ras/` file above, and
   `amd-smi bad-pages`. This is the zero-load record.
6. **Kernel log baseline** where root allows: `dmesg` filtered for `amdgpu`.
7. **Repeat steps 3 to 5 after each load phase.**

## Run thresholdless first

Every run below uses a profile with no thresholds and `spec.baseline: true`.
The `-rocm` images are built by the site from this repository: their default
targets (`runners/common/rocm_targets`) include `gfx942` and `gfx950`, which
cover all three parts. A part missing from a build's `GPU_TARGETS` reports an
error (hardware unjudged) instead of a measurement: HIP has no JIT fallback.

1. `fingerprint-probe` (`acceleratorCount` should be 8), `host-health`
   (compare its `amd_ras_*` metrics against step 5's raw files).
2. `memory-stress`, `disk-io`, `tcp-baseline`, then `ib-write-bw` (Pair) to a
   second node if one exists.
3. `memory-bw` with the `-rocm` image, including peer cases across the
   Infinity Fabric.
4. `clockprobe`, `thermal-soak`, `gpu-burn` with their `-rocm` images, one GPU
   before all eight, step 3's readings logged throughout.
5. `nccl` with the `nccl-rocm` (RCCL) image at Node scope.
6. `rvs-diag` (the ROCm Validation Suite), with an image the site builds
   from `runners/rvs-diag` and names in `spec.runner.image` (none is
   published), or a licensed AGFHC image through `spec.runner.image`.

Expected outcomes that are not faults: `dcgm-diag` and `gpudirect-rdma` do
not apply to AMD.

## Open questions

- **Bad-page semantics on these parts**: whether `gpu_vram_bad_pages` exists
  on all three and uses the documented format, and whether `amd-smi bad-pages`
  agrees with it.
- **XGMI link health**: the kernel documents hive membership only. Per-link
  state and error counts are available through `amd-smi` (an XGMI error flag
  appears in its documented `metric` options in some versions); whether any
  per-link error counter exists in sysfs is **unconfirmed**.
- **Throttle status**: `gpu_metrics` carries throttler status, but its layout
  differs by metrics-table version, and which version each part reports is
  **unconfirmed**. Whether `amd-smi metric` names throttle reasons is also
  unconfirmed.
- **Clock and power as the driver reports them**: the top `pp_dpm_sclk`
  level against the data sheet's peak engine clock, and `power1_cap` /
  `power1_cap_default` against the maximum TBP, read in step 3.
- **MI355X memory partitions**: the data sheet says 1 or 4, the ROCm
  MI350 page NPS1 or NPS2.
- **ROCm runners on `gfx950`**: the build asserts each code object carries
  `gfx950` (`runners/common/check_offload.sh`); whether each `-rocm` runner
  runs correctly on the part is settled only on the device.

## Go/no-go

**Go** to pin thresholds when every line holds:

- [ ] 8 GPUs visible, `gfx` target and VRAM recorded, one XGMI hive across
      all eight.
- [ ] All Infinity Fabric links up, error counts unchanged across load.
- [ ] Every RAS uncorrectable count zero; `gpu_vram_bad_pages` empty, or every
      entry `R` and explained.
- [ ] The `-rocm` runners produce measurements on this part, not errors or
      skips.
- [ ] Five clean thresholdless runs promoted with `burnin baseline promote`,
      all on the same node.
- [ ] Fixtures committed (sanitised), including the raw `gpu_metrics` files
      and the `ras/` tree, and every open question answered here or filed as
      an issue.

**No-go**: fewer than 8 GPUs or more than one hive; any uncorrectable RAS
count; any bad page flagged `P` or `F` on first contact; an MI355X without
liquid cooling confirmed. On a rented node, a no-go means return the node and
record why; it is not a verdict on the SKU.

[#775]: https://github.com/baldwinSPC/glimmer-burnin/issues/775
[rocm-specs]: https://rocm.docs.amd.com/en/latest/reference/gpu-arch-specs.html
[ds-mi300x]: https://www.amd.com/content/dam/amd/en/documents/instinct-tech-docs/data-sheets/amd-instinct-mi300x-data-sheet.pdf
[ds-mi325x]: https://www.amd.com/content/dam/amd/en/documents/instinct-tech-docs/product-briefs/instinct-mi325x-datasheet.pdf
[ds-mi355x]: https://www.amd.com/content/dam/amd/en/documents/instinct-tech-docs/product-briefs/amd-instinct-mi355x-gpu-brochure.pdf
[amdsmi-part]: https://rocm.docs.amd.com/projects/amdsmi/en/latest/conceptual/partition.html
[rocm-mi300]: https://rocm.docs.amd.com/en/latest/reference/gpu-arch/mi300.html
[rocm-mi350]: https://rocm.docs.amd.com/en/latest/reference/gpu-arch/mi350.html
[k-ras]: https://docs.kernel.org/gpu/amdgpu/ras.html
[k-xgmi]: https://docs.kernel.org/gpu/amdgpu/xgmi.html
[k-thermal]: https://docs.kernel.org/gpu/amdgpu/thermal.html
[k-misc]: https://docs.kernel.org/gpu/amdgpu/driver-misc.html
