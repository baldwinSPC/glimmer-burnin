# `pcie-link-soak` runner — the host link under sustained load

Runner image for the `pcie-link-soak` [`TestKind`](../../pkg/contract/vocabulary.go) (#942).
The AMD image is [`pcie-link-soak-rocm`](../pcie-link-soak-rocm/), selected per
node with `spec.runner.imagesByVendor`.

PCIe faults — a link that retrains to a lower speed or width, a storm of
correctable AER errors, an uncorrectable one — often appear only after
sustained traffic and heat. `memory-bw` measures the link once and briefly, and
`host-health` reads the counters once. This runner holds every allocated
device's link under host-to-device and device-to-host copies for the whole
window and watches it while it is loaded.

**UNVERIFIED.** Neither image has been built or run on real hardware. No tag
may be published before both have happened
(`docs/dev/new-testkind-playbook.md` §9).

## What a pass claims

Per device the pod was allocated:

- the link ran at the speed and width **both of its ends** are capable of, in
  every sample (a reading below that must persist for
  `BURNIN_PCIE_DOWNGRADE_SAMPLES` consecutive samples to count, see below);
- no uncorrectable AER error (non-fatal or fatal) accrued at either end;
- the correctable AER rate stayed at or under
  `BURNIN_PCIE_AER_COR_MAX_PER_HOUR`, when that is set;
- every byte copied to the device came back unchanged;
- no kernel-log line the signature table classes fatal named the device
  (`kmsg/kernsig_table.h`, generated from `pkg/kernsig`; an Xid 79 "fell off
  the bus" is the PCIe-shaped one). When any device's bus ID cannot be read,
  the run cannot tell devices apart in the log, so every fatal line counts.

The **minimum bandwidth is reported, never judged by the runner**: what a
healthy link carries depends on the platform (generation, width, root complex,
how many devices share it), so the floor is the profile's threshold on
`pcieBandwidthMinGBs`. Calibrate it per platform.

## How it measures

Each device gets a pinned host buffer pair and a device buffer
(`BURNIN_PCIE_CHUNK_MIB`, default 256), and copies H2D then D2H in a loop,
timing each copy with events. Every `BURNIN_PCIE_SAMPLE_S` (default 5) it
closes a sample: the interval's H2D and D2H bandwidth, a check that the last
round trip returned what was sent, and a sysfs reading of both ends of the link.

**Every sysfs reading is taken while a copy is in flight.** A GPU drops its
link to a lower speed at idle on purpose; a reading taken between copies would
report that power-saving step as a fault. For the same reason a single degraded
sample is counted (`pcieLinkDegradedSamples`) but is not a downgrade: one
sample can land on a power-state transition, and exit 1 is never retried.

The first `BURNIN_PCIE_WARMUP_S` (default 5, at most a quarter of the window)
is not recorded, except that the AER window starts before it. Devices run concurrently by default
(`BURNIN_DEVICE_CONCURRENCY=sequential` divides the window instead), which is
the shared root-complex and switch load a real workload applies — and why the
per-device bandwidth on a full board is lower than one device alone. Calibrate
the floor on the board the profile targets.

### What is read from sysfs

`<root>/bus/pci/devices/<bdf>` resolves into `<root>/devices/…/<port>/<bdf>`;
its parent, when that is a PCI function, is the upstream port (a root port or
a switch downstream port). `<root>` is `/sys`, or `BURNIN_SYSFS_ROOT`.

| file | at | used for |
|---|---|---|
| `current_link_speed`, `max_link_speed` | both ends | expected speed is the lower of the two maxima; the device's current speed is judged against it |
| `current_link_width`, `max_link_width` | both ends | the same, for width |
| `aer_dev_correctable` | both ends | `pcieAerCorrectable`, windowed delta |
| `aer_dev_nonfatal`, `aer_dev_fatal` | both ends | `pcieAerUncorrectable`, windowed delta |

The expected link is the **lower end's** capability so a Gen5 part in a Gen4
slot is not a downgrade. Without a readable upstream port the device's own
maximum is used, which is the fail-closed direction. An AER counter that goes
down between two readings was reset; the new reading is added, never
subtracted.

sysfs is readable by an unprivileged container, so no `hostPaths` are needed
for the link and AER watch. The kernel-log watch needs `/dev/kmsg`, as the soak
family does (see `runners/thermal-soak/README.md`, "What the pod needs");
without it `xid_source=none` and the kernel-log keys are omitted.

## Metrics

| key | canonical | fold across devices | meaning |
|---|---|---|---|
| `pcie_bandwidth_min_gbs` | `pcieBandwidthMinGBs` | Min | the lowest sample in either direction — **gate a floor** |
| `pcie_h2d_min_gbs`, `pcie_d2h_min_gbs` | `pcieH2dMinGBs`, `pcieD2hMinGBs` | Min | the lowest sample per direction |
| `pcie_h2d_mean_gbs`, `pcie_d2h_mean_gbs` | `pcieH2dMeanGBs`, `pcieD2hMeanGBs` | Min | context |
| `pcie_bandwidth_drift_pct` | `pcieBandwidthDriftPct` | Min | split-half drift of total bandwidth; negative is a link still slowing |
| `pcie_copy_miscompares` | `pcieCopyMiscompares` | Sum | 8-byte words that came back different — gate `Equal 0` |
| `pcie_link_downgrades` | `pcieLinkDowngrades` | Sum | confirmed episodes below the expected link — gate `Equal 0` |
| `pcie_link_degraded_samples` | `pcieLinkDegradedSamples` | Sum | samples below it, confirmed or not |
| `pcie_link_samples` | `pcieLinkSamples` | Min | samples that read the link |
| `elapsed_s` | `elapsedS` | (see below) | the window the run can claim |
| `pcie_aer_correctable` | `pcieAerCorrectable` | Sum | correctable AER errors at both ends over the window |
| `pcie_aer_correctable_per_hour` | `pcieAerCorrectablePerHour` | Max | the same as a rate — **gate a ceiling** |
| `pcie_aer_uncorrectable` | `pcieAerUncorrectable` | Sum | non-fatal + fatal at both ends — gate `Equal 0` |
| `xid_count`, `xid_fatal_count` | `xidEvents`, `xidFatalEvents` | — | the soak family's kernel-log keys |

Labels, never gated: `pcie_link_expected`, `pcie_link_worst`
(`32.0GT/s-x16`), `pcie_upstream_port`, all for device 0; the per-device table
is the `per-device.json` artifact.

A link or AER key is **omitted**, never zero, when it could not be read — on
any device, because a sum over the devices that could be read would present an
undercount as the board's total. A gate on an omitted key fails closed.

The drift series is the `pcie-series.jsonl` artifact: one line per sample per
device (`t`, `h2dGBs`, `d2hGBs`, `linkGTs`, `linkWidth`), thinned evenly to
stay inside the artifact budget, with a header line saying so.

## Segmented soaks (`spec.soak`)

The kind may be segmented. Each segment is a fresh process with its own window,
so every figure above is that segment's: the AER counts are deltas from a
baseline read at the segment's first copy, before the warm-up (the link
training up from idle at the start of each segment is inside the window), the
link-state counts are that segment's samples, and the bandwidth figures are
that segment's. The operator folds them by each metric's registered rule:
the counts `Sum`, the bandwidth floors `Min`, the correctable rate `Max`.

- `elapsed_s` is the window the run can claim: the shortest measured device's
  loaded time when devices run concurrently, their sum when sequential. A
  segment that exits 0 below 95% of its window is interrupted, not passed, and
  a run that measured no device prints no `elapsed_s`.
- `BURNIN_SOAK_SEGMENT_SEED` varies the copy pattern between segments, so the
  soak does not send the same buffer for a week. Unset (an unsegmented run) is
  the original pattern; a value that does not parse is exit 3.
- Not covered: AER errors that accrue in the gap between two segments' pods,
  when the link is idle. A segment's baseline is read when it starts.
- A downgrade episode is confirmed within one segment; one that straddles a
  boundary is still counted in `pcieLinkDegradedSamples`, and is confirmed
  again by the next segment if it persists.

## Exit codes

| code | when |
|---|---|
| 0 | every device clean (`PCIE_LINK_SOAK_PASS`) |
| 1 | a confirmed downgrade, an uncorrectable AER error, a correctable rate over the gate, a corrupted copy, a fatal kernel-log line on a device under test, or `ExpectedHardwareAbsent`: the node is known (`BURNIN_EXPECTED_ACCELERATORS`) to carry more accelerators than this pod can see |
| 2 | `PCIE_LINK_SOAK_SKIP`: no device, or an integrated part (GB10, an APU) with no PCIe link between host and device memory |
| 3 | the measurement could not be taken (allocation, a copy error, a bad setting) |

## Environment

| variable | default | |
|---|---|---|
| `BURNIN_DURATION_SECONDS` | 600 | the window |
| `BURNIN_PCIE_SAMPLE_S` | 5 | sample interval; reduced to a quarter of the window if larger |
| `BURNIN_PCIE_CHUNK_MIB` | 256 | bytes per copy, 1–4096 |
| `BURNIN_PCIE_DOWNGRADE_SAMPLES` | 2 | consecutive degraded samples that make a downgrade |
| `BURNIN_PCIE_WARMUP_S` | 5 | unrecorded warm-up |
| `BURNIN_PCIE_AER_COR_MAX_PER_HOUR` | unset | runner-level ceiling on the correctable rate; the profile may gate `pcieAerCorrectablePerHour` instead |
| `BURNIN_SOAK_SEGMENT_SEED` | unset | set by the operator on a segmented soak; varies the copy pattern |
| `BURNIN_SYSFS_ROOT` | `/sys` | where sysfs is read |
| `BURNIN_KMSG_PATH` | `/dev/kmsg` | where the kernel log is read |

## Tests

`pcie_link.h` holds every decision that can produce a verdict and is
byte-identical in both runners. `pcie_link_test.cc` drives it against a fake
sysfs tree under `make test` (`runners/cxxtests_test.go`): parsing, the upstream
port behind a root port and behind a switch, the expected-link rule, the
confirmation rule, AER deltas across a reset, the verdict, and the series
artifact.
