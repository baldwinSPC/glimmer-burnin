# memory-bw-rocm — memory bandwidth for AMD accelerators

The AMD runner image for the **`memory-bw`** TestKind. It is not a kind of its
own: a profile selects it per node with `imagesByVendor`, so one profile serves
a mixed fleet and the metric names mean the same thing on every vendor. This is
the case the `imagesByVendor` field's own documentation uses as its example.

```yaml
apiVersion: burnin.glimmer.ai/v1alpha1
kind: BurnInTest
metadata:
  name: memory-bw
spec:
  kind: memory-bw
  scope: Node
  durationSeconds: 60          # the triad's sustained window
  resources:
    limits:
      amd.com/gpu: 1
```

## What it measures

| Figure | Metric | What it is |
|---|---|---|
| host→device copy | `hostToDeviceBandwidthGBs` | worst of N passes (acceptance) |
| device→host copy | `deviceToHostBandwidthGBs` | worst of N passes |
| device-local copy | `deviceToDeviceBandwidthGBs` | worst of N passes |
| **STREAM triad** | **`memoryBandwidthGBs`** | **sustained** over the duration window |

Each copy path also reports a `*MaxGBs` companion (device 0's best pass) and a
`*_spread_pct` (device 0's own pass-to-pass spread). **Min is the acceptance
figure and max is evidence**, following the NVIDIA runner for the same reason:
a path is as good as its worst pass, and a mean hides the one slow iteration a
thermal or power-management fault produces. Their distance is what makes an
intermittent fault visible as a spread rather than as a slightly lower
average.

## On a unified-memory APU, three of these are intra-pool copies

gfx1151 has no discrete VRAM. "Host" and "device" memory are the same LPDDR5X,
so **h2d does not cross a PCIe link** and its figure is not comparable to a
discrete GPU's.

That is not a reason to withhold it — DGX Spark is unified too, and the NVIDIA
runner reports the same three figures there, so the numbers stay comparable
across a fleet mixing both. It *is* a reason to say plainly what the figure is,
so nobody reads a healthy intra-pool copy rate as a degraded link.
Set fleet thresholds from measured baselines per hardware class, never from a
datasheet PCIe number.

## Why this runner emits `memoryBandwidthGBs` when the NVIDIA one does not

That metric is registered as *"sustained device memory bandwidth achieved over
the whole measurement window, not a peak sample"*. The NVIDIA runner withholds
it deliberately, because nvbandwidth reports the median of a handful of short
samples and emitting it would let a profile author write a sustained-bandwidth
gate and have it evaluated against a burst.

This runner holds a STREAM triad for the duration budget it was given and
reports what it achieved over that window — which is exactly the registered
quantity. Emitting it from a burst would be the trap; emitting it from a soak is
the metric working as intended.

**On this hardware it is the number that matters most.** Token generation on an
APU is memory-bound, so sustained bandwidth against the ~256 GB/s the part is
specified for predicts whether inference will be slow — and no copy benchmark
reports it.

## A measurement that did not happen produces no number

`bw_stats.h` holds the arithmetic, free of HIP so it is unit-tested without a
GPU, and it enforces one rule: **never divide by an interval that did not
elapse.** A copy that appears to take zero time is not infinitely fast — it is
one whose duration fell under the clock's resolution, and `+inf` satisfies every
floor a profile could write. Such a pass is refused, counted in
`passes_below_timer_resolution`, and the figure is declared `n/a` if no pass
survived.

The same rule covers the peer cases (`peer_read_bandwidth_gbs`,
`peer_write_bandwidth_gbs`): an allocation of fewer than two devices has no
peer, so they are declared **`n/a` — not omitted, and not a skip of the whole
test**. Omitting the keys would make a gate on them fail closed and condemn
every single-GPU node; exiting 2 would throw away the figures the run did
take. Pair such a gate with `applicability: RequiredIfMeasurable` and it is
reported NOT EVALUATED. Two or more allocated devices run the peer matrix
below; the same `n/a` declaration is made when no pair of them can enable peer
access.

The same "no number without a measurement" rule now also applies ACROSS
devices: `hostToDeviceBandwidthGBs`/`deviceToHostBandwidthGBs`/
`deviceToDeviceBandwidthGBs`/`memoryBandwidthGBs` are folded as the Min across
every device that measured that path (see Multi-device below); a path NO
device could time is still declared `n/a`, exactly the single-device
declaration this conversion must leave unchanged.

## The peer matrix (XGMI)

With two or more devices allocated, the runner measures every ordered pair
with `hipMemcpyPeerAsync`. It does this after every device's own copies and
triad have finished, so the two kinds of figure do not compete for the same
engines.

| Figure | Key | What it is |
|---|---|---|
| peer read | `peer_read_bandwidth_gbs` → `peerReadBandwidthGBs` | worst cell; the copy runs on the **destination**'s stream (dst pulls) |
| peer write | `peer_write_bandwidth_gbs` → `peerWriteBandwidthGBs` | worst cell; the copy runs on the **source**'s stream (src pushes) |
| best cells | `peerReadBandwidthMaxGBs`, `peerWriteBandwidthMaxGBs` | evidence: the spread is what makes one bad link visible |
| latency | `peerLatencyMaxUs` | worst cell's median issue-to-completion time of a 64-byte peer copy; evidence |
| floor | `peerLinkFloorGBs` | the predicted per-link floor applied, or `n/a` |
| floor misses | `peerLinksBelowFloor` | link directions under the floor (any is a Fail) |

The read/write naming follows nvbandwidth's `device_to_device_memcpy_read_ce`
and `_write_ce`, so both vendors fill the same metrics with the same meaning.
Each cell's figure is its **worst** pass (`MEMORY_BW_PEER_PASSES`, default 5,
of `MEMORY_BW_BUFFER_MIB`). Each direction copies into a zeroed destination,
and the result is read back and checked against the **source device's own
pattern**. A copy that delivered nothing, or another device's bytes, is a Fail
like any other corruption here.

Peer access is enabled explicitly in both directions before a pair is
measured. Without it `hipMemcpyPeer` stages through host memory, and that
would be measured as the link. Every cell also prints one evidence line. The
line has no `=`, so it never becomes a metric:

```
peer device 0 (0000:05:00.0): xgmi hive 1234605616436508552, xgmi device 2
peer cell 0->1 [hive 1234605616436508552, xgmi 2->3]: link xgmi, 1 hops, read 48.10-49.00 GB/s, write 47.90-48.80 GB/s, latency 9.8 us, floor 32.00 GB/s (predicted)
```

Link type and hop count come from `hipExtGetLinkTypeAndHopCount`. The
bracketed link identity comes from amdgpu's sysfs:
`/sys/bus/pci/devices/<address>/xgmi_hive_info/xgmi_hive_id` and
`.../xgmi_device_id`. HIP ordinals are an enumeration order that can change
between boots. The hive and XGMI device IDs name the same physical link every
time, so every cell line, floor violation and unreachable-pair reason carries
them when both ends expose them. One `peer device` line per device records
what was read. A node without XGMI, or a kernel that exposes neither file,
prints `xgmi topology not exposed` and the cell names carry only the ordinals.

### Per-link floors, and why they are predicted

A floor is applied only where every fact behind it is established:

- Both devices report the **same catalogued PCI device ID**, read from
  `/sys/bus/pci/devices/<address>/device`. An unreadable ID means no floor.
- The runtime reports the pair as **XGMI with one hop**. A PCIe path is never
  held to an XGMI floor.
- The XGMI topology agrees. When sysfs states a hive for both devices, they
  must be in the **same hive**; devices in different hives have no XGMI link
  and get no floor. When sysfs states the topology of only one device of a
  pair, the pair is **unjudged**, not unfloored: it is counted in
  `xgmiLinksUnjudged`, named on stderr, and the run settles **Error**. When
  no device exposes a topology, the runtime's link type and hop count decide
  alone, as before, a `peer topology: ... not exposed` line says so, and
  `xgmiLinksUnjudged` is `n/a`.
- The node is **not partitioned**. Two logical devices on one PCI function
  (CPX/DPX) share that part's links, and a whole-device floor would fail healthy
  hardware.

The floor is **half of one direction of one link**. That is the rule the
hardware catalog's predictor uses for `peerRead/WriteBandwidthGBs` on an
Infinity Fabric mesh: each GPU on a UBB links directly to each of the other
seven, so the worst pair gets one link.

| Part | PCI ID | gfx | One link (bidirectional) | Floor per direction | Source |
|---|---|---|---|---|---|
| MI300X | `1002:74a1` | gfx942 | 128 GB/s | 32 GB/s | [MI300X data sheet](https://www.amd.com/content/dam/amd/en/documents/instinct-tech-docs/data-sheets/amd-instinct-mi300x-data-sheet.pdf) |
| MI325X | `1002:74a5` | gfx942 | 128 GB/s | 32 GB/s | [MI325X data sheet](https://www.amd.com/content/dam/amd/en/documents/instinct-tech-docs/product-briefs/instinct-mi325x-datasheet.pdf) |
| MI350X | `1002:75a0` | gfx950 | 144 GB/s | 36 GB/s | [MI350X brochure](https://www.amd.com/content/dam/amd/en/documents/instinct-tech-docs/product-briefs/amd-instinct-mi350x-gpu-brochure.pdf) |
| MI355X | `1002:75a3` | gfx950 | 144 GB/s | 36 GB/s | [MI355X brochure](https://www.amd.com/content/dam/amd/en/documents/instinct-tech-docs/product-briefs/amd-instinct-mi355x-gpu-brochure.pdf) |

These are **predicted floors, not measured baselines**, and every place they
appear says so: `(predicted)` on the cell line and
`peer_link_floor_provenance=predicted`. Half of a direction's datasheet peak is
far below what a healthy link copies. The floor catches a link that trained at
a fraction of its width or fell back to a slower path, not a link that is
merely slow. A fleet with measured baselines should gate
`peerReadBandwidthGBs`/`peerWriteBandwidthGBs` in its profile, and can set
`MEMORY_BW_PEER_FLOOR=off` to leave the judgement there.

**The gfx950 rows (MI350X, MI355X) apply to an image built from this source**,
which compiles device code for every entry of the shared `rocm_targets` list,
gfx950 included. An image built before gfx950 joined that list has no code
for it and refuses a gfx950 device (exit 3) before anything runs.

### What the matrix decides

- A corrupted peer copy is a **Fail**.
- A link direction under its floor is a **Fail**. The reason names the pair,
  the direction, the measured figure and the floor.
- Some pairs have peer access and others do not: **Error**. From inside the
  container a dead link and a runtime that hides peer access look the same, and
  neither may pass as a smaller matrix.
- No pair has peer access: the peer keys are **`n/a`** and the matrix decides
  nothing.
- Any HIP failure in the matrix is an **Error**.

The matrix's outcome joins the per-device outcomes in the same
`Fail > Error > Skip > Pass` combination.

On eight devices the matrix is 56 cells. Each cell has two directions of five
512 MiB passes, two readbacks and 50 small copies, which is on the order of ten
seconds at XGMI rates. It runs after the triad window, so it adds to the run's
wall time beyond `BURNIN_DURATION_SECONDS`.

### Configuration

| Variable | Default | Effect |
|---|---|---|
| `MEMORY_BW_PEER_PASSES` | 5 | Timed passes per cell and direction (at least 2). |
| `MEMORY_BW_PEER_FLOOR` | `predicted` | `off` keeps the matrix but applies no floor. Any other value keeps the floor and records a warning. |

### Hardware still needed

Nothing here has run on more than one AMD device. To verify it needs:

1. An 8-GPU MI300X or MI325X UBB node: every cell should be `xgmi, 1 hops`,
   well above 32 GB/s per direction, and `peerLinksBelowFloor=0`.
2. The same node in CPX mode: no floor applied (`peerLinkFloorGBs=n/a`).
3. A two-GPU PCIe node (for example two gfx1100 cards): `link pcie` and no
   floor, or `n/a` throughout if the platform refuses peer access.

## Verdicts

Decided **per device**, then combined across the board
(`Fail > Error > Skip > Pass` — see Multi-device below).

**Pass (0)** — on that device, the copy paths ran, at least one figure was
measured, the triad completed at least one iteration, and every transfer's
data survived intact.

**Fail (1)** — **data corruption only, on that device.** Bytes that did not
survive a host→device→host round trip, or a triad result that does not match
the host reference, are a hardware verdict about that device. A corruption
fault on one device does not stop another device's own measurement. The other
paths to exit 1 are a peer link under its floor (below), and the two
whole-run memory-health checks that follow. Before anything is measured,
it is also a Fail when the node is known (`BURNIN_EXPECTED_ACCELERATORS`, from
its fingerprint) to carry more accelerators than this pod can see —
`ExpectedHardwareAbsent`, decided before anything launches.

**RAS and the kernel log (#953).** HIP surfaces an uncorrectable error only
when a call happens to return it, so two more readers bracket the run:

- `amd_ras.h` reads the amdgpu RAS counters per block, and
  `ras/gpu_vram_bad_pages`, before and after. It prints
  `amd_ras_<block>_{ue,ce,de}_window`, `amd_ras_worst_card` and
  `amd_bad_pages_window` (host-health's key). A rising ue or de, or a page
  retired during the run, is a Fail; ce is gated only by a profile. A block or
  page list that cannot be read is omitted, and `amd_bad_pages_window=n/a` only
  when no card keeps the list at all.
- The soak family's `kmsg/kmsg_watch.h` watches `/dev/kmsg` over the device
  windows and the peer matrix and prints the NVIDIA image's keys
  (`xid_source`, `xid_windows_watched`, `xid_count`, `xid_fatal_count`,
  `xid_fatal_other_devices`, `kernel_fatal_devices`). A fatal amdgpu line on a
  device under test, or one that names no device, is a Fail. The watch needs
  `/dev/kmsg` mounted with `privileged: true` and `runAsUser: 0`; without it
  `xid_source=none` and the counts are omitted, so a gate on them fails
  closed. On an Error or Skip only `xid_source` and the evidence keys are
  printed, never a count.

**Error (3)** — any HIP failure on that device, or a device where every
interval fell under the timer's resolution. Hardware unjudged, retry
available.

**Skip (2)** — fires once, for the whole pod, only when **no accelerator is
visible to the container at all** (`device_fold.h`'s shared iteration
mechanism — see Multi-device). A device that IS visible but whose allocation
cannot be established, or that HIP cannot otherwise use, is an Error: memory
bandwidth applies to every accelerator this pod was actually handed, so a
usable device reporting nothing is a fault, not an inapplicable test.

## Thresholds

**Ships thresholdless**, pending fleet baselines — the same posture as the
NVIDIA runner. Absolute bandwidth is SKU-, kernel- and BIOS-specific here: the
GTT split and `ttm.pages_limit` change what the pool even is. Collect figures
across the fleet first, then set floors per hardware class in a `BurnInProfile`.

`device_memory_total_bytes` is reported as evidence for exactly that reason —
effective GPU-visible memory on an APU is a node-configuration output, not a SKU
constant.

## Multi-device

This runner measures **every device the pod was allocated**, not device 0
(docs/dev/multi-device.md), mirroring clockprobe-rocm's structure and its
shared `device_fold.h` header. Sequential iteration is the default — this kind
isolates each device's OWN copy and triad paths, the same reasoning clockprobe
applies to its clock probe — dividing the per-device triad window
(`deviceWindowS`) so the whole board's measurement still fits inside
`BURNIN_DURATION_SECONDS`; `BURNIN_DEVICE_CONCURRENCY=all` overrides it,
running every device's full pipeline (copy passes and triad) at once in its
own thread rather than dividing the window. `hostToDeviceBandwidthGBs`,
`deviceToHostBandwidthGBs`, `deviceToDeviceBandwidthGBs` and
`memoryBandwidthGBs` are the fold across devices (worst of each path);
PASS/FAIL/ERROR is decided per device from its OWN copies and triad and then
combined `Fail > Error > Skip > Pass` — a measured corruption fault on one
device is a fact about that device that another device's own clean result does
not erase, which is the same precedence memory-bw's NVIDIA runner already uses
across nvbandwidth's peer matrix, generalised here to real per-device
iteration. New keys: `deviceCount`, `devicesVisible`, `deviceWindowS`,
`deviceConcurrency`, `worstDeviceIndex`/`worstDevicePciBusId`, and
`hostToDeviceBandwidthSpreadPct` (n/a on a single-device node). Unlike the
NVIDIA memory-bw runner, this one DOES claim `deviceCount` — it folds devices
itself, and only a runner that does may claim the gate
(docs/dev/multi-device.md). When more than one device reported, a
`per-device.json` artifact carries every device's own reading.

**NOT VERIFIED AGAINST REAL MULTI-GPU AMD HARDWARE**, same caveat as the rest
of this runner: no second AMD device was available to prove the per-device
iteration, the fold, or the artifact against.

## Status — read before pinning

The published Linux amd64 image at `v0.1.0` was built from the source qualified on a single gfx1151 GPU. [AMD coverage and qualification](../../docs/vendors/amd.md)

Builds for gfx1151, gfx1100, gfx90a, gfx942 and gfx950 (the shared `rocm_targets` list) — unlike compute-smoke-rocm this runner has
no matrix-instruction dependency, so one image genuinely serves CDNA too.
- **Runtime prerequisites**: `/dev/kfd` and `/dev/dri` from the device plugin
  (`amd.com/gpu: 1`). Runs as uid 65532.
