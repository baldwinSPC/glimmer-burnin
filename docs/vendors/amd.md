# AMD

**No ROCm runner image is published by this project, and none is registered as
a built-in default.** Six exist in the tree and build in CI, but each is
unpublished and not hardware-verified (the "Status" section of each runner's
README says exactly what has and has not run). This page says what is in the
tree, how to point a profile at it, and what an AMD node needs to run it.

## Coverage

| Kind | Measures | AMD state |
|---|---|---|
| `memory-stress` | host DIMM stress | **shipped**, default image (vendor-free) |
| `ib-write-bw` | RDMA write bandwidth over verbs | **shipped**, default image (vendor-free) |
| `tcp-baseline` | plain TCP throughput and retransmits | default image (vendor-free) |
| `disk-io` | storage throughput and latency | default image (vendor-free) |
| `fabric-soak`, `cpu-bench`, `memory-retention` | RDMA soak, host CPU, host memory retention | in tree, vendor-free, no default image (set `spec.runner.image`) |
| `fingerprint-probe` | PCI IDs, accelerator count | in tree, reads AMD parts (PCI vendor `0x1002`), no default image |
| `host-health` | amdgpu RAS counters (`eccErrors`) from sysfs | runner reads them; default image is NVIDIA-tagged, so an `amd` entry is required |
| `memory-bw` | device bandwidth | `memory-bw-rocm`, unpublished |
| `nccl` | collective bandwidth (RCCL) | `nccl-rocm`, unpublished |
| `compute-smoke` | matrix-core GEMM | `compute-smoke-rocm`, unpublished |
| `clockprobe` | sustained clock under load | `clockprobe-rocm`, unpublished |
| `gpu-burn`, `thermal-soak` | compute and thermal soak | `gpu-burn-rocm`, `thermal-soak-rocm`, unpublished |
| `gemm-sweep`, `power-swing` | precision sweep, load transients | NVIDIA only |
| `dcgm-diag`, `gpudirect-rdma` | — | not applicable; NVIDIA-specific |
| `xpu-diag` | — | not applicable; Intel |

The ROCm images have no registered default, so an AMD node whose test sets no
`imagesByVendor` entry for `amd` (and no `spec.runner.image`) is a plan-time
**Error**, not a silent pull of an NVIDIA image. Pin the `-rocm` image
explicitly once you have built or published it.

## What works today without any image of your own

The default-image vendor-free kinds (`memory-stress`, `ib-write-bw`,
`tcp-baseline`, `disk-io`) run on AMD nodes unmodified. That covers host
memory, the RDMA fabric, the TCP path and storage — and a node failing any of
those is worth pulling from service regardless of what its accelerators are.

`ib-write-bw` is the one worth emphasising: it measures the wire through verbs
and never opens a vendor context, so an AMD node's fabric is as measurable as an
NVIDIA node's.

## Running AMD accelerators

Select the `-rocm` image per vendor, so one profile serves a mixed fleet:

```yaml
spec:
  kind: memory-bw
  runner:
    imagesByVendor:
      - vendor: nvidia
        image: ghcr.io/baldwinspc/glimmer-burnin-memory-bw:v0.8.0
      - vendor: amd
        image: <registry>/glimmer-burnin-memory-bw-rocm:<version>
  resources:
    limits:
      amd.com/gpu: 1
```

`memory-bw-rocm` is a project-written HIP loop (copy paths plus a STREAM triad),
not a TransferBench wrapper. TransferBench stays a usable site-supplied
alternative: build your own image around it, obey the runner contract (four
exit codes and `key=value` lines on stdout) and point `imagesByVendor` at it.

**AGFHC is proprietary** and cannot be redistributed here. A site that has
licensed it wraps it in an image and points a kind at it — the same pattern
`dcgm-diag` uses for site-supplied DCGM.

Upstreams, all permissively licensed:

| Tool | Licence | Role |
|---|---|---|
| RCCL | BSD-3-Clause | what `nccl-rocm` links (with its own driver, `rccl_pair.cc`) |
| HIP runtime | MIT | what every `-rocm` image runs on |
| ROCm Validation Suite (RVS) | MIT | usable site-supplied; no wrapper kind in the tree |
| TransferBench | MIT | usable site-supplied; not used by `memory-bw-rocm` |

## Which parts each image covers

Each image carries device code only for the targets in its `GPU_TARGETS`. HIP
has no JIT or minor-version fallback, so a part outside the list is an
**Error** (exit 3, hardware unjudged) with the rebuild named, never a Skip.

| Image | gfx1151 (Strix Halo) | gfx1100 (RDNA3) | gfx942 (MI300) | ROCm base |
|---|---|---|---|---|
| `memory-bw-rocm`, `gpu-burn-rocm`, `thermal-soak-rocm`, `clockprobe-rocm` | yes | yes | yes | 7.2.3 |
| `compute-smoke-rocm` | yes | yes | **no** — CDNA is an Error | 7.2.3 |
| `nccl-rocm` | yes | yes | yes | 7.14.0 (needs 7.12+ for gfx1151 RCCL) |

All six are linux/amd64 only. `compute-smoke-rocm` calls the gfx11 WMMA builtins
directly, so it covers gfx11 and not CDNA; only a part with no matrix cores
(RDNA1/2, pre-CDNA GCN) is a Skip.

## Node requirements

- A device plugin advertising `amd.com/gpu`. The fingerprint derives the vendor
  from that resource's DNS domain even on a node with no labels at all.
- `/dev/kfd` and `/dev/dri` come from the device plugin along with the resource;
  you do not declare them in `spec.runner.hostPaths`.
- The runner images run as uid 65532. `/dev/kfd` is typically `0660 root:render`
  with nothing for "other", so that uid cannot open it and the runner reports
  `no accelerator visible` and skips. Grant the device's own group, not root:

  ```sh
  stat -c %g /dev/kfd      # the gid on this node, e.g. 992
  ```

  ```yaml
  spec:
    runner:
      supplementalGroups: [992]
  ```

  The gid is host-specific, so write the number rather than a group name; gid 0
  is refused. `burnin run` passes the same list as `--group-add` and warns when a
  device it is handing over is group-only and the group is missing.

## Thresholds

Do not port NVIDIA numbers. A bandwidth floor that is right for one vendor's
part is meaningless for the other's, and the failure mode is a healthy node
condemned by a threshold nobody measured. Run thresholdless, look at the fleet,
then gate.

Counters are the exception and are safe from day one: `ioErrors`,
`tcpRetransmits` and `eccErrors` are zero on a healthy part regardless of who
made it.
