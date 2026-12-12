# AMD

The Kubernetes operator and bare-metal CLI select the following ROCm images
for AMD nodes. All five are published for Linux amd64 at `v0.1.0`. Their OCI
revision labels point to the source tested on one Strix Halo GPU (gfx1151).
The measurements and driver details are in [the qualification commit](https://github.com/baldwinSPC/glimmer-burnin/commit/368e98649b377b49de61404fc4b02a7e46414533).

| Kind | Measurement | GPU targets in the image |
|---|---|---|
| `compute-smoke` | Matrix-core GEMM with a host reference | gfx1151, gfx1100 |
| `memory-bw` | Host/device copies and device memory bandwidth | gfx1151, gfx1100, gfx942 |
| `clockprobe` | Sustained GPU clock under load | gfx1151, gfx1100, gfx942 |
| `gpu-burn` | Sustained compute and result checks | gfx1151, gfx1100, gfx942 |
| `thermal-soak` | Thermal, clock and power behaviour under load | gfx1151, gfx1100, gfx942 |

The published name is `ghcr.io/baldwinspc/glimmer-burnin-<kind>-rocm:v0.1.0`.
These pins predate the runner change that reports an Error when a positive
GPU allocation yields zero visible devices. That change needs a new runner
image release. Qualification on gfx1100, gfx942 and multi-GPU machines is still open. AMD
`compute-smoke` exercises a different instruction path from NVIDIA FP4 smoke.
`gemm-sweep` and `power-swing` have AMD runners in tree (`runners/gemm-sweep-rocm`,
`runners/power-swing-rocm`), unverified on hardware and unpublished.
The RCCL implementation for `nccl` is in `runners/nccl-rocm` and requires a
site-supplied image. AMD has no built-in `dcgm-diag` or GPU `host-health` image.
Host memory, storage and fabric tests can also be used on AMD nodes.

## Running a bandwidth test

```yaml
spec:
  kind: memory-bw
  resources:
    limits:
      amd.com/gpu: 1
```

In Kubernetes the AMD device plugin advertises the resource and makes the
allocated devices available to the pod. On bare metal the CLI translates the
request into access to `/dev/kfd` and `/dev/dri`. Check the permissions of
`/dev/kfd` and the render nodes on the target. For group-only devices, add the
owning GIDs under `spec.runner.supplementalGroups` for the non-root runner.
Bare-metal GPU access covers all visible GPUs of the requested vendor.

For tests that span vendors, each image entry can declare its own resource
requirements. Start without a bandwidth threshold, then measure a baseline for
each SKU and topology. [Mixed-fleet sample](../../config/samples/mixed-fleet.yaml)
