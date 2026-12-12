# AMD

**No ROCm runner image is published by this project yet.** This page says what
works today, what is planned, and how to run AMD hardware in the meantime — which
is more than nothing, and considerably more than the coverage table alone
suggests.

## Coverage

| Kind | Measures | State |
|---|---|---|
| `memory-stress` | host DIMM stress | **shipped** (vendor-free) |
| `ib-write-bw` | RDMA write bandwidth over verbs | **shipped** (vendor-free) |
| `tcp-baseline` | plain TCP throughput and retransmits | in tree (vendor-free) |
| `disk-io` | storage throughput and latency | in tree (vendor-free) |
| `memory-bw` | device bandwidth | planned — TransferBench image |
| `nccl` | collective bandwidth | planned — rccl-tests image |
| `host-health` | amdgpu RAS counters | planned |
| `rvs-diag` | ROCm Validation Suite wrapper | **in tree, unverified** — RVS built from source and bundled ([licensing](../../runners/rvs-diag/README.md#licensing)) |
| `gpu-burn`, `thermal-soak`, `clockprobe` | compute and thermal soak | later — RVS `gst`/`iet` wrappers |
| `gemm-sweep`, `power-swing` | per-precision matrix-core GEMM; load transients | in tree, unverified on hardware — `runners/gemm-sweep-rocm`, `runners/power-swing-rocm` |
| `compute-smoke`, `gpudirect-rdma`, `dcgm-diag` | — | not applicable; NVIDIA-specific |

## What works today

The four vendor-neutral kinds run on AMD nodes **now**, unmodified. That covers
host memory, the RDMA fabric, the TCP path and storage — and a node failing any
of those is worth pulling from service regardless of what its accelerators are.

`ib-write-bw` is the one worth emphasising: it measures the wire through verbs
and never opens a vendor context, so an AMD node's fabric is as measurable today
as an NVIDIA node's.

## Running AMD accelerators in the meantime

Point a kind at your own image. The runner contract is four exit codes and
`key=value` lines on stdout; anything obeying it works, and nothing about this
operator is NVIDIA-specific.

```yaml
spec:
  kind: memory-bw
  runner:
    imagesByVendor:
      - vendor: nvidia
        image: ghcr.io/baldwinspc/glimmer-burnin-memory-bw:v0.7.1
      - vendor: amd
        image: registry.example.com/our-transferbench:v1
  resources:
    limits:
      amd.com/gpu: 1
```

**AGFHC is proprietary** and cannot be redistributed here. A site that has
licensed it wraps it in an image and points a kind at it — the same pattern
`dcgm-diag` uses for site-supplied DCGM. See [AGFHC: a site-built
image](#agfhc-a-site-built-image) below.

The upstreams the planned images will be built from are all permissively
licensed, and a site can use them directly today:

| Tool | Licence | Becomes |
|---|---|---|
| ROCm Validation Suite (RVS) | MIT; its `mem` module NCSA; links the distro's GPL libpci; `babel` (BabelStream) left out — see [`rvs-diag`](../../runners/rvs-diag/README.md#licensing) | `rvs-diag` (RVS bundled) |
| rccl-tests | BSD-3-Clause | the `nccl` AMD image |
| TransferBench | MIT | the `memory-bw` AMD image |

## AGFHC: a site-built image

AMD's AGFHC is the vendor's qualification suite for Instinct parts. It is
proprietary: this project neither bundles nor redistributes it, no image here
contains it, and none ever will (the licence policy is permissive-only). What
follows is the shape a **site** builds for itself, once it holds the licence. It
is a recipe for the wrapper, not a wrapper: this repository holds no AGFHC
binary, documentation or output sample, so it cannot say how AGFHC is invoked or
what it prints, and **the mapping below is the site's to write and verify**.

1. **Base the image on the site's own AGFHC install**, in a registry the site
   controls, and keep it private. Nothing about it may reach a public registry.
2. **Add an entrypoint that speaks the runner contract**, and nothing else is
   required of the image:

   | exit | meaning |
   |---|---|
   | `0` | AGFHC ran and every test it was asked for passed |
   | `1` | AGFHC ran and a test failed — a verdict about the part |
   | `2` | the suite does not apply to this part, **and** stdout carries a line starting `AGFHC_SKIP:` |
   | `3` | anything else: AGFHC absent, crashed, timed out, no results, results unreadable |

   Metrics are `key=value` lines on stdout before one final marker line
   (`AGFHC_PASS`, `AGFHC_FAIL: <reason>`, `AGFHC_ERROR: <reason>`). The rules that
   matter are the ones [`dcgm-diag`](../../runners/dcgm-diag/README.md) and
   [`rvs-diag`](../../runners/rvs-diag/README.md) learned:
   - **Never trust the process exit code alone.** Decide from the suite's own
     result records, and treat "exit 0, no records for a requested test" as `3`.
   - **Never pass on missing output.** A test that wrote nothing, a truncated
     result file, or a device with no result is `3`, not `0`.
   - **Exit 1 is only for something measured about the part.** A missing
     licence file, no device node, a driver error or a timeout is `3`: the
     operator never retries a `Fail`, so a wrong `1` indicts a healthy node.
   - **Declare a skip, do not just exit it.** Exit 2 without an `AGFHC_SKIP:`
     line is an Error.
   - Bound the run at `BURNIN_DURATION_SECONDS` yourself, so the pod's deadline
     never `SIGKILL`s it with its results unwritten.
3. **Point a kind at it**, per vendor:

   ```yaml
   spec:
     kind: custom            # or a profile entry that selects the image by vendor
     runner:
       image: registry.example.com/site-agfhc-wrapper:1.0
       hostPaths:
         - {path: /dev/kfd, mountPath: /dev/kfd, readOnly: false, type: CharDevice}
         - {path: /dev/dri, mountPath: /dev/dri, readOnly: false, type: Directory}
     resources:
       limits:
         amd.com/gpu: 8
   ```

4. **Prove the wrapper before trusting it**: run it against a healthy node, a
   node with a deliberately broken input (no `/dev/kfd`, an unreadable result
   file) and a kill mid-run, and check each lands on the exit code above. A
   wrapper that has only ever seen a healthy node has not been tested.

Thresholds do not port to or from this suite either; see
[Thresholds](#thresholds).

## Node requirements

- A device plugin advertising `amd.com/gpu`. The fingerprint derives the vendor
  from that resource's DNS domain even on a node with no labels at all.
- `/dev/kfd` and `/dev/dri` reachable by the pod. Declare them through
  `spec.runner.hostPaths` — that is the only way a runner pod reaches the node's
  filesystem, and a test that declares nothing gets no volumes.

## Thresholds

Do not port NVIDIA numbers. A bandwidth floor that is right for one vendor's
part is meaningless for the other's, and the failure mode is a healthy node
condemned by a threshold nobody measured. Run thresholdless, look at the fleet,
then gate.

Counters are the exception and are safe from day one: `ioErrors`,
`tcpRetransmits` and `eccErrors` are zero on a healthy part regardless of who
made it.
