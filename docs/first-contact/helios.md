# AMD Helios: first-contact plan

**Status: written before the hardware arrives. Nothing on this page has been
measured by this project, and no runner image this project builds has device
code for the rack's GPUs.** Tracked in [#776]. Read
[the shared rules](README.md#rules-that-apply-on-every-platform) first.

This is the plan with the least behind it. The rack's GPU, scale-up fabric and
management stack are all new, and the [AMD vendor page](../vendors/amd.md)
already records that the published ROCm runner images were tested only on a
Strix Halo APU (gfx1151). First
contact is therefore mostly **capture**: the vendor-neutral kinds give
verdicts, everything else gives fixtures that the GPU runners will later be
built and tested against.

## Platform facts

Each row is what the linked AMD page states, and nothing more.

| Fact | Value | Source |
|---|---|---|
| GPUs per rack | 72 AMD Instinct MI455X | [Introducing CDNA 5 and Helios][amd-helios-blog] |
| HBM per GPU, rack total | 432 GB HBM4 per GPU, 31 TB per rack | [Introducing CDNA 5 and Helios][amd-helios-blog] |
| CPUs | 18 EPYC "Venice" | [Introducing CDNA 5 and Helios][amd-helios-blog] |
| Trays | 18 compute trays, 6 switch trays | [Introducing CDNA 5 and Helios][amd-helios-blog] |
| Scale-up fabric | UALink over Ethernet (UALoE), single-hop, 12 UALoE switches on the 6 switch trays, up to 260 TB/s | [Introducing CDNA 5 and Helios][amd-helios-blog], [AMD Helios][amd-helios] |
| Scale-out | Ethernet with AMD Pensando AI NICs | [Introducing CDNA 5 and Helios][amd-helios-blog] |
| Cooling | direct liquid cooling | [Introducing CDNA 5 and Helios][amd-helios-blog] |
| Rack form factor | OCP Open Rack Wide | [Introducing CDNA 5 and Helios][amd-helios-blog] |
| Management | AMD Rack Infrastructure Manager, Redfish-based power, thermal and health telemetry; AMD Fabric Manager for the fabric | [Introducing CDNA 5 and Helios][amd-helios-blog] |
| LLVM `gfx` target | `gfx1250` (CDNA 5), which AMD's ROCm build system names "AMD Instinct MI450/MI450X/MI455X CDNA" | [TheRock `therock_amdgpu_targets.cmake`][therock-targets], [ROCm/llvm-project#4823][rocm-llvm-4823] |
| ROCm support status | `gfx1250`: build passing and sanity tested on ROCm's development branch, **not** release-ready; absent from the ROCm 10.2.0 compatibility matrix (Instinct rows: gfx950, gfx942, gfx90a, gfx908) | [TheRock `SUPPORTED_GPUS.md`][therock-gpus], [ROCm compatibility matrix][rocm-matrix] |

AMD's own pages name the GPU MI455X; one AMD brochure says MI450X. Record the
name the device reports (`product_name` in sysfs, `amd-smi static`) and use
that.

**Unconfirmed**, and used below with that label: GPUs per compute tray (72
over 18 trays suggests four, but no AMD page consulted says so), **the first
ROCm release that supports `gfx1250`** (ROCm 10.2.0's release notes mention
`gfx1250` in hipBLASLt, Composable Kernel and the profilers, but its
compatibility matrix does not list it, and LLVM's processor table lists its
example products as TBA), what `gfx1251` is, the per-GPU power envelope, and
every Redfish resource name below the service root. Confirm the target on the
device with `amd-smi static` or `rocminfo` all the same.

## Capture, in order

1. **Rack inventory from Redfish, read-only**, from AMD Rack Infrastructure
   Manager and from each tray's BMC: a `GET` crawl of `/redfish/v1`, with
   `Chassis`, `Systems`, `Managers`, `UpdateService/FirmwareInventory` and
   any `ThermalEquipment` subtree split into separate artifacts. Resource
   names are **unconfirmed**; the crawl is what confirms them.
2. **Leak and coolant state.** Whatever leak-detection and cooling-unit
   resources the crawl found, against the DMTF schema names
   (`ThermalEquipment/CDUs`, `CoolingUnit`, `LeakDetection`,
   `LeakDetectors` — [DMTF DSP2046][dmtf-guide]); plus rack coolant
   temperature, flow and pressure from the facility BMS at the same timestamp.
3. **Power**: rack power shelf and PSU state from Redfish, then per-GPU power
   cap and current draw from `amd-smi metric` and from sysfs `hwmon`.
4. **Per-tray host inventory**, in-band: `amd-smi static --json`,
   `amd-smi list --json`, `lspci -nn`, and from
   `/sys/class/drm/card*/device/` the `product_name`, `unique_id` and
   `serial_number` files ([amdgpu misc driver documentation][k-misc]). Then
   a `fingerprint-probe` run.
5. **Scale-up topology**: AMD Fabric Manager's view of the UALoE domain, and
   `amd-smi topology --json` from every tray. **Unconfirmed**: what command or
   API exposes per-link UALoE state and errors, and whether the in-band
   `xgmi_hive_info` sysfs directory ([amdgpu XGMI][k-xgmi]) is populated on a
   UALoE fabric at all.
6. **RAS at rest**: `/sys/class/drm/card*/device/ras/` per-block
   `*_err_count` files and `gpu_vram_bad_pages` ([amdgpu RAS][k-ras]), and
   `amd-smi bad-pages`. This is the zero-load record every later read is
   compared against.
7. **Kernel log baseline**: `dmesg` filtered for `amdgpu` resets and RAS
   events.
8. **Repeat steps 5 and 6 after each load phase.**

## Run thresholdless first

Every run below uses a profile with no thresholds and `spec.baseline: true`.

1. `fingerprint-probe`, then `host-health`. Its AMD path reads the same
   `ras/*_err_count` files as step 6, so the two should agree.
2. `memory-stress`, `disk-io`, `tcp-baseline`.
3. `ib-write-bw` (Pair) between trays over the scale-out NICs. It uses verbs
   and opens no GPU context, so it is the one fabric test that runs on day
   one. Whether the Pensando NICs expose RDMA verbs to it is **unconfirmed**.
4. A site-supplied diagnostic image (RVS, or a licensed AGFHC) pointed at a
   kind through `spec.runner.image`, as [the vendor page](../vendors/amd.md)
   describes. For RVS that kind is `rvs-diag`, whose image is built from
   `runners/rvs-diag` (none is published).
5. The `-rocm` runners **only after** they are rebuilt with `GPU_TARGETS`
   naming the device's own `gfx` target. The shared default list
   (`runners/common/rocm_targets`, taken by every `-rocm` runner) does not include
   `gfx1250`; a part whose target is not in the list gets no device code (HIP
   has no JIT fallback), and the runner reports an error (hardware unjudged),
   never a measurement. `runners/common/gfx_offload_test.cc` holds
   that refusal for `gfx1250`. Adding `gfx1250` to the defaults waits for a
   ROCm release whose compatibility matrix lists it, and on the base image
   moving to that release. Until then, a site build is
   `--build-arg GPU_TARGETS="gfx1250"` on a base image whose `hipcc` accepts
   it. The kernel-selection tables also need a `gfx1250` row before the
   matrix runners can measure it: `compute-smoke-rocm/gfx_gate.h` (no matrix
   path, so an Error today), `gemm-sweep-rocm/gfx_precision.h` and
   `thermal-soak-rocm/thermal_ceiling.h` (no row).
6. `power-swing` at Group scope across trays, once a budget is agreed (see
   [the runner](../../runners/power-swing/README.md#across-a-rack-group-scope)):
   `power-swing-rocm` meets at the same start barrier as the CUDA image, in
   its soak swing, so every tray's ramps land together.

## Open questions

- **ROCm release for `gfx1250`.** The target is known (above); the first
  ROCm release that supports it is not. Read the target from `amd-smi static`
  or `rocminfo` on first contact to confirm it.
- **GPUs per compute tray**, and tray-to-switch cabling, from the inventory.
- **UALoE link telemetry**: per-link state and error counters, and where they
  live (Fabric Manager, switch tray BMC, in-band sysfs, or `amd-smi`).
- **Redfish resource names** for the rack manager, CDUs, leak detection and
  power shelves.
- **amdgpu RAS on this GPU**: whether the `ras/` directory, its per-block
  counters and `gpu_vram_bad_pages` exist with the documented format.
- **Throttle status**: the amdgpu `gpu_metrics` file carries throttler status
  ([amdgpu thermal documentation][k-thermal]), but its field layout for this
  GPU, and whether `amd-smi metric` reports it by name, are not documented.
- **RDMA verbs on the scale-out NICs**, for `ib-write-bw`.

## Go/no-go

**Go** to pin thresholds when every line holds:

- [ ] Redfish crawl complete, resource names recorded on this page.
- [ ] Every leak detector reports no leak; rack coolant inside the facility's
      envelope throughout load.
- [ ] 72 GPUs visible; per-tray count matches the inventory.
- [ ] Every scale-up link up in Fabric Manager's view, with error counters
      unchanged across load.
- [ ] Every `ras/*_err_count` uncorrectable count zero, and
      `gpu_vram_bad_pages` empty or explained.
- [ ] The `-rocm` runners rebuilt for the device's `gfx` target and producing
      measurements, not errors or skips.
- [ ] Five clean thresholdless runs per tray, promoted with
      `burnin baseline promote`.
- [ ] Fixtures committed (sanitised), and every open question answered here
      or filed as an issue.

**No-go**, stop and escalate to the vendor:

- any leak detector in a non-OK state, or coolant outside the envelope;
- a GPU missing from inventory or from the fabric's view;
- any uncorrectable RAS count, or a bad page with the `F` (could not be
  reserved) flag, on first contact.

[#776]: https://github.com/baldwinSPC/glimmer-burnin/issues/776
[therock-targets]: https://github.com/ROCm/TheRock/blob/main/cmake/therock_amdgpu_targets.cmake
[therock-gpus]: https://github.com/ROCm/TheRock/blob/main/SUPPORTED_GPUS.md
[rocm-llvm-4823]: https://github.com/ROCm/llvm-project/pull/4823
[rocm-matrix]: https://rocm.docs.amd.com/en/latest/compatibility/compatibility-matrix.html
[amd-helios]: https://www.amd.com/en/products/rackscale-solutions/helios.html
[amd-helios-blog]: https://rocm.blogs.amd.com/ecosystems-and-partners/cdna5-helios/README.html
[dmtf-guide]: https://redfish.dmtf.org/schemas/v1/DSP2046_2025.3.html
[k-misc]: https://docs.kernel.org/gpu/amdgpu/driver-misc.html
[k-xgmi]: https://docs.kernel.org/gpu/amdgpu/xgmi.html
[k-ras]: https://docs.kernel.org/gpu/amdgpu/ras.html
[k-thermal]: https://docs.kernel.org/gpu/amdgpu/thermal.html
