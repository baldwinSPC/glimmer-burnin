# Intel

**Intel is parked: it is unsupported.** No Intel-specific runner image is
published, and none is planned until Intel Data Center GPU hardware is available
to verify one (#695; the verification work stays open as #474). The `xpu-diag`
source is kept in tree, unverified, and is not a supported path. This page is
deliberately short, and honest about that.

What an Intel node does today: a kind whose default image is vendor-neutral runs;
a kind whose default is NVIDIA-only resolves to an **Error** (unjudged, never a
Fail or a Skip) naming the vendor; and `xpu-diag` resolves to an Error stating it
is parked unless `spec.runner.image` is set.

## Coverage

| Kind | Measures | State |
|---|---|---|
| `memory-stress` | host DIMM stress | **shipped** (vendor-free) |
| `ib-write-bw` | RDMA write bandwidth over verbs | **shipped** (vendor-free) |
| `tcp-baseline` | plain TCP throughput and retransmits | **shipped** (vendor-free) |
| `disk-io` | storage throughput and latency | **shipped** (vendor-free) |
| `xpu-diag` | XPU Manager diagnostics | **parked** — source in tree, unverified, no image, unsupported |
| everything else | — | no image, none planned |

## What works today

The four vendor-neutral kinds, unmodified. On an Intel accelerator node that
covers host memory, the fabric, the TCP path and storage. It does not cover the
accelerators themselves.

## The fingerprint knows Intel already

Worth knowing, because it is the part people assume is missing: Intel nodes are
fingerprinted correctly with no work. The vendor derivation takes the
**registrable** domain — the last two labels — so `gpu.intel.com/i915` and
`gpu.intel.com/xe` both yield `intel`. Taking the first label of the whole
domain would have produced a vendor called `gpu`, which resolves against
nothing; there is a test pinning that behaviour.

So `imagesByVendor` with an `intel` entry works today. What is missing is an
image to put in it.

## Running Intel accelerators in the meantime

Point a kind at your own image:

```yaml
spec:
  kind: custom
  runner:
    image: registry.example.com/our-xpum:v1
```

XPU Manager is MIT-licensed and emits JSON (`xpumcli diag -l 1|2|3 -j`), which
makes it a good candidate for a wrapper — that is what the parked `xpu-diag`
source does. **`hl_qual` (Habana) is proprietary** and cannot be redistributed
here; a site that has licensed it wraps it the same way.

## Thresholds

As everywhere: measured, never ported. See the
[overview](README.md#thresholds-do-not-port).
