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
`gemm-sweep`, `power-swing`, `vram-pattern`, `p2p-link-soak`, `pcie-link-soak`
and `hpl-mxp` have AMD runners in tree (`runners/gemm-sweep-rocm`,
`runners/power-swing-rocm`, `runners/vram-pattern-rocm`,
`runners/p2p-link-soak-rocm`, `runners/pcie-link-soak-rocm`,
`runners/hpl-mxp-rocm`), with no published default image.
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
request into access to `/dev/kfd` and the host's AMD render nodes under
`/dev/dri`, and adds the groups that own them. In a cluster, check the
permissions of `/dev/kfd` and the render nodes on the target; for group-only
devices, add the owning GIDs under `spec.runner.supplementalGroups` for the
non-root runner.
When a test sets an `amd.com/gpu` limit below the board's GPU count,
`burnin run` isolates the container to the first N AMD render nodes and passes
`BURNIN_RESOURCE_LIMITS`; without a limit, all visible AMD GPUs are exposed.

For tests that span vendors, each image entry can declare its own resource
requirements. Start without a bandwidth threshold, then measure a baseline for
each SKU and topology. [Mixed-fleet sample](../../config/samples/mixed-fleet.yaml)

`rvs-diag`, a ROCm Validation Suite wrapper, is in tree. On a gfx1151 APU
`gpup`, `peqt`, `mem`, `pebb` and `gst` complete. Upstream RVS builds its own
kernels without gfx1151, so the image adds it to RVS's offload list; on any
other architecture outside that list the runner refuses `mem`. See its
[measured results](../../runners/rvs-diag/README.md#measured-on-gfx1151). It is
unverified on Instinct and discrete Radeon parts. RVS is built from source and bundled in the image; see its
[licensing](../../runners/rvs-diag/README.md#licensing).

**AGFHC is proprietary** and cannot be redistributed here. A site that has
licensed it wraps it in an image and points a kind at it, the same pattern
`dcgm-diag` uses for site-supplied DCGM. See [AGFHC: a site-built
image](#agfhc-a-site-built-image) below.

The upstreams behind the AMD images are permissively licensed:

| Tool | Licence | Becomes |
|---|---|---|
| ROCm Validation Suite (RVS) | MIT; its `mem` module NCSA; links the distro's GPL libpci; `babel` (BabelStream) left out — see [`rvs-diag`](../../runners/rvs-diag/README.md#licensing) | `rvs-diag` (RVS bundled) |
| RCCL | BSD-3-Clause | the `nccl` AMD image (its own harness, `runners/nccl-rocm`, links RCCL) |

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

Thresholds do not port to or from this suite either: start without them and
measure a baseline, as for any other AMD test.
