# p2p-link-soak (NVIDIA)

Runner image for the `p2p-link-soak` TestKind (#941): sustained GPU-to-GPU
traffic over every peer link of a node — NVLink, or P2P over a PCIe switch —
for the whole duration budget, with every word verified on the receiver and
every **directed** link judged on its own. The AMD image is
[`p2p-link-soak-rocm`](../p2p-link-soak-rocm/README.md); both share
`p2p_soak.h` byte for byte.

**Status: in tree, not hardware-verified.** The engine is covered by
simulated-device tests; neither image has run on NVLink or XGMI hardware, so
there is no published tag and no default image. A profile must name
`spec.runner.image` (or `imagesByVendor`).

## What it does

For the `n` devices the pod was allocated (`BURNIN_RESOURCE_LIMITS`, through
`device_fold.h`), every ordered pair `(src, dst)` is one directed link —
`n × (n − 1)` of them. Before anything is measured, every pair must have a
peer access path (`cudaDeviceCanAccessPeer`); peer access is then enabled both
ways. The soak round-robins over the links until the duration is spent, and at
least one full pass however short the budget:

1. zero `dst`'s receive buffer;
2. `cudaMemcpyPeerAsync` `src`'s patterned buffer into it, `reps` times, timed
   with device events (the copy engines drive the link; no kernel, no NCCL);
3. on `dst`, count the 32-bit words that differ from the pattern `src` wrote.

One link is driven at a time, so a link's bandwidth is its own and a slow one
is attributed to the right pair. A batch lasts about 50 ms (sized from one
warm-up copy per link). The duration is cut into windows (one per 5 s, at most
32, few enough that every link's series fits the telemetry artifact); a link's
**floor** is its worst window.

## What a pass claims

Every directed link among every allocated device was exercised for the whole
budget, every word that crossed arrived as written, and the kernel logged no
fatal event against a device under test. It does **not** claim a bandwidth: a
floor depends on the part and the NVLink generation and is a profile
threshold on `p2pLinkMinBandwidthGBs`.

## Exit codes

| exit | marker | when |
|---|---|---|
| 0 | `P2P_LINK_SOAK_PASS` | as above |
| 1 | `P2P_LINK_SOAK_FAIL:` | a word arrived corrupted (names the link and count), a fatal kernel event (e.g. Xid 74, NVLink error) hit a device under test, or `ExpectedHardwareAbsent`: the node is known (`BURNIN_EXPECTED_ACCELERATORS`) to carry more accelerators than this pod can see |
| 2 | `P2P_LINK_SOAK_SKIP:` | fewer than two devices allocated, or none visible |
| 3 | `P2P_LINK_SOAK_ERROR:` | a pair has **no peer access path** (every such pair is named), the allocation does not match what is visible, or the CUDA runtime failed (including a driver older than the image's CUDA runtime) — unjudged |

A node whose GPUs cannot all reach each other is an Error, not a pass over the
pairs that worked: do not schedule this kind on a node without a full peer
mesh.

## Metrics

| key | canonical | meaning |
|---|---|---|
| `p2p_link_min_bandwidth_gbs` | `p2pLinkMinBandwidthGBs` | the worst link's floor (gate a minimum) |
| `p2p_worst_link` | `p2pWorstLink` | that link, `src->dst` |
| `p2p_link_bandwidth_spread_pct` | `p2pLinkBandwidthSpreadPct` | (best − worst) / best of the link floors |
| `p2p_link_window_spread_pct` | `p2pLinkWindowSpreadPct` | the most any one link wandered over the soak; n/a with one window |
| `p2p_miscompares` | `p2pMiscompares` | corrupted words, all links |
| `p2p_link_errors` | `p2pLinkErrors` | NVLink replay + recovery + CRC flit + CRC data + ECC data, over every active link, delta over the soak, summed over devices; on Blackwell, where NVML marks those counters unsupported, the NVLink 5 error fields instead (malformed packet, buffer overrun, receive, remote and general receive errors, local link integrity, transmit discards, link recovery events; `nvlink_counters.h`); n/a with no NVLink |
| `p2p_active_links_min` | `p2pActiveLinksMin` | the fewest NVLinks any one GPU had up at the end of the soak (`nvmlDeviceGetNvLinkState`); 18 on every NVLink 4 and 5 data-centre part in `pkg/hwcatalog`; n/a with no NVLink |
| `p2p_link_uncorrected_errors` | `p2pLinkUncorrectedErrors` | always n/a here: NVML has no such counter (an uncorrectable NVLink fault is Xid 74, in `xidFatalEvents`) |
| `p2p_link_count`, `p2p_windows`, `p2p_window_s`, `p2p_cycles`, `p2p_buffer_bytes`, `elapsed_s` | | the shape of the run |
| `xid_*`, `kernel_fatal_devices` | `xidEvents`, `xidFatalEvents`, … | the soak family's kernel-log watch (`kmsg/`) |
| `device_count`, `worst_device_index`, … | | `device_fold.h`; the worst device is an end of the slowest link |

Artifacts: `telemetry.jsonl` (one line per link and window, `bwGBs`; read it
with `burnin compare --drift --telemetry`) and `per-device.json`.

## Configuration

| variable | default | |
|---|---|---|
| `BURNIN_DURATION_SECONDS` | 300 | the soak length |
| `BURNIN_P2P_BUFFER_MB` | 64 | bytes per copy, at most 4096 |

## What the pod needs

The GPUs (`nvidia.com/gpu: <all of them>`), with NVML injected
(`NVIDIA_DRIVER_CAPABILITIES=compute,utility`, set by the image) for the NVLink
counters. `/dev/kmsg` through `spec.runner.hostPaths` for the kernel-log watch;
without it `xid_source=none` and the fatal-event check cannot run.

## Not covered yet

- Hardware validation on B300, GB300 and other NVLink parts (needs-hardware).
- NVLink counters on parts that moved them out of
  `nvmlDeviceGetNvLinkErrorCounter` report n/a.
- Links within a multi-node NVLink domain (GB200/GB300 NVL72 across trays):
  this is a Node-scope kind and soaks the links between the GPUs of one node.

## Build

```sh
docker build --build-context common=runners/common -t p2p-link-soak runners/p2p-link-soak
```

The build fails if `ldd` finds `libcudart`, `libcuda`, `libcublas`, `libnccl`
or any `libnv*` in the binary. Unit tests (no GPU): `go test ./runners/ -run Cxx`.
