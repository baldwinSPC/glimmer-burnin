# AMD Helios: day one

**Status: written before the hardware arrives. Nothing on this page has been
measured by this project, and no runner image this project builds has device
code for the rack's GPUs.** Read [day-one.md](day-one.md) and
[mi355x.md](mi355x.md) first: the ROCm runners, RVS, the RCCL soak and the
amdgpu RAS and telemetry readers are validated on MI355X before Helios. The
[first-contact plan](../first-contact/helios.md) has the sourced facts (72
MI455X GPUs, 18 compute trays, 6 switch trays, UALink over Ethernet, Pensando
NICs) and the open questions; this page is the order of work.

## What is not built yet

Say this first, because it decides what day one can be:

- **The GPU's `gfx` target is unconfirmed, and no `-rocm` Dockerfile builds
  for it.** HIP has no JIT fallback, so every `-rocm` runner reports an Error
  (hardware unjudged) on this GPU until it is rebuilt with `GPU_TARGETS`
  naming the target. Enabling a new ROCm arch (build target, sysfs readers,
  signature tables) is #685, being worked now; `rocm_targets` has `gfx950`,
  not this part.
- **No catalog entry.** `pkg/hwcatalog` has no Helios GPU, so the
  NodeFingerprint controller reports its model as unknown, there is no
  predicted profile, and `burnin profile generate --platform helios` refuses
  it by design.
- **No UALoE link reader.** `p2p-link-soak` reads tray-side NVLink 5 / XGMI
  counters, but nothing reads UALink/UALoE or switch-tray scale-up link state
  yet (#679, #685); `fabric-bw` (#864) measures the scale-out NICs through
  libfabric, not the scale-up domain.

Day one on Helios is therefore **capture plus the vendor-neutral kinds**.

## H0. Prerequisites

- On every tray: the amdgpu kernel driver with RAS enabled, `/dev/kfd` and the
  render nodes, a device plugin advertising `amd.com/gpu` in a cluster, NFD
  with `sources.pci.deviceLabelFields: [class, vendor, device]`.
- The same node labels and annotations as a GB300 rack
  ([gb300.md](gb300.md#g0-prerequisites)): rack label, `burnin.glimmer.ai/tray`,
  `burnin.glimmer.ai/power-watts`, `burnin.glimmer.ai/power-feeds`,
  `burnin.glimmer.ai/fabric-rails`, and `burnin.glimmer.ai/scale-up-domain`
  written by the site (no AMD discovery label is known to name the domain).
- BMC credentials for `redfish-oob`, as on GB300.
- The operator installed with the facility-wide rack limits, as in
  [gb300.md](gb300.md#g2-install).

## H1. Images

| Kind | Image | Status |
|---|---|---|
| `memory-stress`, `ib-write-bw`, `tcp-baseline`, `disk-io` | pinned defaults | run today |
| `host-health` | the pinned image named for `vendor: amd` | runs; whether its amdgpu RAS paths exist on this GPU is a capture question |
| `fingerprint-probe`, `redfish-oob`, `fabric-bw` | build from `runners/<kind>` | unpublished; no device code |
| every `-rocm` runner (`hpl-mxp` included), `rvs-diag` | rebuild for the GPU's target once #685 lands | **blocked** |

## H2. Profile sequence

Thresholdless with `spec.baseline: true`; `spec.preflight: {}` on every run.

| Step | Kind(s) | Scope | Source | Duration | Expected |
|---|---|---|---|---|---|
| H2.1 rack at rest, out of band | `redfish-oob` (site build) | Node, off-node pod | `config/samples/redfish-oob.yaml` | 10 min | leak detectors and CDUs found and OK; `psuInputOutOfRange`, `fanBelowLowerThreshold`, `sensorsBeyondThreshold` 0 or n/a |
| H2.2 trays at rest | `fingerprint-probe`, `host-health` | Rack | `fingerprint-probe.yaml`, `node-acceptance.yaml` | about 15 min per wave | 72 GPUs; the per-tray count read, not assumed |
| H2.3 host and storage | `memory-stress`, `disk-io` | Rack | `node-acceptance.yaml`, `disk-io.yaml` | about 15 min per wave | |
| H2.4 scale-out fabric | `ib-write-bw` with `pairSchedule: {pattern: AllPairs}`; `tcp-baseline` | Pair | [pair-matrix.md](../pair-matrix.md) | 153 pairs | whether the Pensando NICs expose verbs is itself a finding |
| H2.5 scale-out fabric, any provider | `fabric-bw` | Pair | `config/samples/fabric-bw.yaml` | minutes | `fabricProvider` reports the provider used, catching a silent fall back to tcp |
| H2.6 GPU load | rebuilt `-rocm` runners | Node, then Rack | as [mi355x.md](mi355x.md#m3-profile-sequence) M3.3 onward | | **only after #685** |
| H2.7 rack power | `power-swing` (its ROCm runner, rebuilt) | Node with `burnin.glimmer.ai/power-sync`, then Group | `power-pulse.yaml`, `power-pulse-rack.yaml` | 5 min per stage | **only after #685**, and after [the guard list](day-one.md#before-any-rack-wide-power-test) |

## H3. Captures

Name each `helios-<what>.<ext>`.

| Capture | Commit to | Closes or feeds |
|---|---|---|
| Redfish crawl from the rack manager and each tray BMC, one artifact per subtree | `runners/redfish-oob/testdata/` | first-contact open questions |
| `amd-smi static --json`, `amd-smi list --json`, `rocminfo` (the `gfx` target), `lspci -nn` | `runners/fingerprint-probe/testdata/` | #685, a catalog entry |
| `amd-smi topology --json`; whether `xgmi_hive_info` exists; Fabric Manager's view of the UALoE domain | `testdata/hardware/helios/` | #679, #685 |
| amdgpu `ras/*_err_count`, `gpu_vram_bad_pages`, `gpu_metrics`, hwmon labels | `runners/host-health/testdata/` | #665, #663 for a second ASIC |
| `dmesg` filtered for `amdgpu` | `pkg/kernsig/testdata/` | #665 |
| `ib-write-bw` and `fabric-bw` results | `testdata/hardware/helios/` | #685 |

## H4. Thresholds

Nothing to calibrate on day one: there is no predicted profile. After H2.2,
propose a catalog entry from the captures (PCI ID, `gfx` target, memory) with
sources, the way [hardware-catalog.md](../hardware-catalog.md#adding-or-changing-an-entry)
requires. Then `burnin profile generate` can produce a profile and
`burnin calibrate` can measure it, as on MI355X. The vendor-neutral kinds can be
pinned from five clean runs per tray with `burnin baseline promote`.

## Tickets

Helios validates no needs-hardware ticket on day one. It captures for #679,
#663 and #665 on a second ASIC, and is the hardware #685 names. See
[day-one.md](day-one.md#needs-hardware-checklist).
