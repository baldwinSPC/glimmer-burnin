# `gpudirect-rdma` runner — RDMA straight into accelerator memory

Runner image for the `gpudirect-rdma` [`TestKind`](../../api/v1alpha1/burnintest_types.go):
`ib_write_bw` with a CUDA buffer between **two nodes**, so the HCA DMAs to and
from device memory without bouncing through host RAM. **Every GPU** on each node
is measured, each paired with a NUMA-local RDMA port, and the weakest pair is
the result.

[`ib-write-bw`](../ib-write-bw) measures the wire with a host buffer. This
measures the same link with a **device** buffer. The difference between the two
numbers is the cost of the bounce, and on a node where GPUDirect is
*misconfigured* rather than *absent* it is large.

Pair scope only. A point-to-point measurement is a property of a link.

## Two paths, and which one is used

An HCA can be handed accelerator memory in two ways:

| Path | How | Needs | `gpudirectPath` |
|---|---|---|---|
| **dma-buf** (preferred) | the GPU exports the buffer as a dma-buf; `ibv_reg_dmabuf_mr` registers it (`ib_write_bw --use_cuda_dmabuf`) | NVIDIA open kernel modules 515 or later, CUDA 11.7 or later ([perftest README](https://github.com/linux-rdma/perftest)); the driver reports `CU_DEVICE_ATTRIBUTE_DMA_BUF_SUPPORTED` | `dmabuf` |
| **peer-memory provider** | `nvidia_peermem` (or any provider under `/sys/kernel/mm/memory_peers`) lets `ibv_reg_mr` pin device memory | the module loaded; the driver reports `CU_DEVICE_ATTRIBUTE_GPU_DIRECT_RDMA_SUPPORTED` | `peermem` |

dma-buf is preferred because it needs no out-of-tree kernel module. The device
attributes are from the [GPUDirect RDMA guide](https://docs.nvidia.com/cuda/gpudirect-rdma/index.html);
the minimum Linux kernel for dma-buf registration is not published by either
source (unpublished — calibrate).

The attributes are read per GPU by `gpudirect-probe` (`probe/`), a small C
program against the CUDA driver API (no CUDA runtime) that ships in the image.
It is the one question sysfs cannot answer: whether the driver says this GPU
can be a GPUDirect target at all, and over which path.

`BURNIN_GPUDIRECT_PATH=dmabuf` or `=peermem` forces one path (to compare them on
one node, or to step around a dma-buf stack that fails in a way the driver does
not report). A forced path a GPU cannot use is an **Error**, never a quiet
fallback to the other.

## Skip, Error, or measure

With a GPU and an RDMA device both present, each GPU lands in one of three places:

| What the node shows | Outcome |
|---|---|
| the driver attests dma-buf | measured over dma-buf |
| no dma-buf, the driver attests GPUDirect RDMA, a provider is registered | measured over the provider |
| the driver attests **neither** (both attributes 0) | not a GPUDirect target by design; **Skip** when every GPU says so |
| anything else: GPUDirect RDMA attested but no provider and no dma-buf; the driver not answering; CUDA seeing no GPU the driver bound; the probe failing | **Error (exit 3)**: the node can do GPUDirect RDMA and is not set up to |

**A GPU and an RDMA NIC with no working peer path is an Error, not a Skip.** It
used to be a Skip, keyed on `nvidia_peermem` alone, so a dma-buf-only stack, or a
misconfigured one, read as "not applicable" and certified nothing while looking
like an answer (#656).

No GPU at all, or no RDMA device at all, is still a Skip: there is nothing here
to judge. One GPU with no working path among GPUs that have one is an Error for
the node (a pass would certify the board); a GPU the driver declares no target,
among GPUs that are, is set aside and counted in `devicesUnjudged`.

### GB10 (DGX Spark)

On NVIDIA GB10 the CPU and GPU share one physical LPDDR5x pool over NVLink-C2C:
there is no separate device memory for an HCA to be pointed at, and NVIDIA
documents GPUDirect RDMA as not supported there. The expected outcome is a
**Skip**, reached because the **driver** reports both attributes as 0, not
because of the part number. That expectation is not yet verified on real
hardware with this version: see *Verified on*. If the driver on a Spark reports
either attribute as supported, the runner will try that path, and an Error
there is a real finding about the driver's report.

### Why the decision lives here and not in the reconciler

The controller used to carry an `allTargetsGB10` vendor branch that skipped this
test on Sparks. It was deleted, and this runner owns the decision instead. The
branch was wrong twice over:

- it put a vendor's part number in a **vendor-neutral** controller, which is the
  thing `CLAUDE.md` says belongs in runner images; and
- it made the answer a property of the node's **labels** rather than of the
  node's **drivers**.

Only a process on the node can look at the node's drivers. So it looks, and
every path it consulted is in the pod log:

```
applicability: /proc/driver/nvidia/gpus: 1 GPU(s) — 000f:01:00.0 (model Unknown)
applicability: /sys/kernel/mm/memory_peers: absent (no provider has ever registered)
applicability: nvidia_peermem: not loaded
| probe | devices=1
| probe | device index=0 bus=000f:01:00.0 dmabuf=0 gdr=0
```

(`model Unknown` is the driver's own answer on GB10, not a parse failure.)

## Every GPU, each with a NUMA-local NIC

Each end pairs every measurable GPU with an ACTIVE RDMA port (`pairs.go`),
choosing, in order: a port on the GPU's NUMA node; the nearest in the PCI tree
(most shared `/sys/devices` path components, so a NIC behind the GPU's own PCIe
switch wins); the least used so far; the port the route to the peer uses; sysfs
order. A GPU whose NUMA node is unreported may use any port; one with no
NUMA-local ACTIVE port uses a remote one, and the log says so.

The server runs `max(pairs on the server, pairs on the client)` rounds; round
*r* uses the server's pair *r mod n* and the client's pair *r mod n*, so every
GPU on **both** nodes is measured, and two identical nodes pair GPU *i* with GPU
*i* over the same rail. The run's budget is split across rounds (each gets a
bandwidth window and a 20 s latency slice, and no window is shorter than 10 s).
The client refuses to pass a run in which any of its GPUs was not measured.

GPUs are named to perftest by PCI address (`--use_cuda_bus_id`), never by CUDA
ordinal. The ordinal is CUDA's own 0-based order; this runner used to pass
ordinal+1, which named the second GPU on a multi-GPU node and a missing one on
a one-GPU node.

## Output contract

| Result | stdout | Exit |
|--------|--------|------|
| Pass | `GPUDIRECT_RDMA_PASS: <detail>` | 0 |
| Fail | `GPUDIRECT_RDMA_FAIL: <reason>` | 1 |
| Not applicable to this node | `GPUDIRECT_RDMA_SKIP: <reason>` | 2 |
| Unjudged (runner or configuration fault) | `GPUDIRECT_RDMA_ERROR: <reason>` | 3 |

| Runner key | Canonical metric | Meaning |
|---|---|---|
| `bw_average` | `bandwidthGbps` | average RDMA write throughput into device memory, of the **weakest** GPU and NIC pair |
| `t_avg_usec` | `latencyUs` | `ib_send_lat` `t_avg` of the **slowest** pair; omitted unless every round measured it |
| `device_count` | `deviceCount` | GPUs measured on the client node |
| `devices_visible` | `devicesVisible` | GPUs CUDA shows the client pod |
| `devices_unjudged` | `devicesUnjudged` | GPUs the driver declared not to be GPUDirect targets, set aside |
| `gpudirect_path` | `gpudirectPath` | label: `dmabuf`, `peermem` or `dmabuf+peermem` |
| `gpu_nic_bandwidths` | `gpuNicBandwidths` | label: each round's `<gpu>@<device>/<port>=<Gb/s>` |

Latency is `ib_send_lat`, not `ib_write_lat`: write latency detects arrivals by
the CPU polling the receive buffer, which it cannot see in device memory, and
perftest v4.5 refuses `--use_cuda` with `ib_write_lat` outright. Send latency is
the same half-round-trip ping-pong, completed through the CQ.

`bandwidthGbps` is deliberately the **same** canonical name `ib-write-bw`
reports: same measurand, same link. Minting a second name would split a link's
history in two the day a fleet changed which test it gates on. The two are told
apart by the `TestKind`, which the delivery envelope carries.

`peakBandwidthGbps` is never emitted, for the same reason as in `ib-write-bw`:
duration mode does not measure a peak, and perftest prints `0.00` there.

`--report_gbits` is forced and the table header is asserted — see
[`../ib-write-bw/README.md`](../ib-write-bw/README.md#--report_gbits-is-not-optional)
for the 8x bug that guard exists to prevent.

## How a Skip or an Error settles the pair

The applicability gate runs **before** the rendezvous, deliberately: a node that
cannot do this test must not hold its peer's node hostage waiting for a handshake
it will refuse anyway.

So on a GB10 pair the server pod exits 2 before the client is ever created, and
on a misconfigured node it exits 3.
[`internal/controller/pair.go`](../../internal/controller/pair.go) settles that
correctly: with no client result, a server verdict of Pass would become an Error
(no traffic crossed the link), but a server **Skip** propagates as a Skip. The
pair reports one result naming both nodes, and neither node is blamed.

## Pod requirements

Everything [`ib-write-bw`](../ib-write-bw/README.md#pod-requirements) needs —
`hostNetwork`, the `/dev/infiniband` mount, unlimited `memlock`, non-root —
**plus** the node's GPUs. Request all of them: the runner measures every GPU the
pod is given, and `deviceCount` says how many that was.

```yaml
spec:
  hostNetwork: true
  resources:
    limits:
      nvidia.com/gpu: 8   # every GPU on the node
  runner:
    readinessProbe:
      tcpSocket: { port: 18520 }
    hostPaths:
      - path: /dev/infiniband
        mountPath: /dev/infiniband
        readOnly: false
        type: Directory
```

The `hostPaths` entry is not optional and `privileged` will not stand in for it:
a privileged `hostNetwork` pod on these nodes was measured to be missing every
`uverbs*` device, which is what `ibv_create_cq` opens. See
[`../ib-write-bw/README.md`](../ib-write-bw/README.md#pod-requirements) for the
observed pod-versus-host listing.

The control/readiness port defaults to **18520** (perftest uses 18525/18526), so
this runner and `ib-write-bw` can be scheduled without colliding under
`hostNetwork`. As there, **do not** probe perftest's own port: it listens with a
backlog of one and would accept the probe as its peer.

## RLIMIT_MEMLOCK

Identical to [`ib-write-bw`](../ib-write-bw/README.md#rlimit_memlock--the-limit-that-decides-whether-this-runs-at-all):
the runner reads the limit, budgets half of it, and reduces message size before
queue pairs so it fits — needing nothing from the cluster. The two ends negotiate
through the control channel and plan for the smaller of the two limits.

On GB10 the applicability gate fires first, so this path is not reached there.
Message size and queue pairs are planned once and used for every round.

## Tuning

| Variable | Default | Meaning |
|---|---|---|
| `BURNIN_DURATION_SECONDS` | 60 | total budget, split across rounds: each round's bandwidth window is (this − 20 s × rounds) ÷ rounds, at least 10 s |
| `BURNIN_HEALTH_PORT` | 18520 | control/readiness port |
| `BURNIN_PERFTEST_PORT` | 18525 | perftest's bandwidth port; latency uses +1 |
| `BURNIN_MESSAGE_BYTES` | 1048576 | message size |
| `BURNIN_QPS` | 4 | queue pairs |
| `BURNIN_GPUDIRECT_PATH` | `auto` | `auto` (dma-buf preferred), `dmabuf` or `peermem` |
| `BURNIN_LATENCY_ITERATIONS` | 5000 | `ib_send_lat` iterations |

`BURNIN_CUDA_DEVICE` is no longer read: every GPU is measured. A run that sets
it is an Error rather than one that silently ignores it.

## Licences

perftest is dual-licensed **GPL-2.0-only OR BSD-2-Clause** and is consumed here
**under the BSD-2-Clause option only**, as in
[`ib-write-bw`](../ib-write-bw/README.md#licences).

Unlike `ib-write-bw`, this image builds perftest **v4.5** (`v4.5-0.20`), because
dma-buf (`--use_cuda_dmabuf`, `HAVE_CUDA_DMABUF`) first exists in that series,
and v4.5's configure hard-requires **libpci (GPL-2.0-or-later)**. That is
shipped by a maintainer licensing exception for this image alone (CLAUDE.md,
"Licensing rules"; #656), on the terms RVS's libpci is:

- it is the Ubuntu archive's **unmodified** `libpci3` (and the `pci.ids` package
  it depends on), **dynamically linked**, never compiled or vendored in;
- the image records the exact binary and source package versions in
  `/licenses/libpci-SOURCE.txt`, names the Ubuntu archive (`apt-get source
  pciutils=<version>`) as the complete corresponding source, and carries the
  packages' copyright files and the GPL-2 text in `/licenses`;
- our own code never links it: the wrapper runs perftest as a separate process,
  and the build refuses a `gpudirect-probe` that links libpci;
- the build asserts each fact `NOTICE` states (perftest still requires libpci,
  links it dynamically, has dma-buf compiled in) and fails if one changes, and
  [`licence_test.go`](licence_test.go) holds the Dockerfile to those assertions.

`runners/common/assert-no-copyleft.sh`, which refuses libpci, is therefore not
run here; it still guards every other perftest image.

| Component | Licence |
|---|---|
| this runner's wrapper (`*.go`) and `gpudirect-probe` (`probe/`) | Apache-2.0 |
| linux-rdma/perftest | BSD-2-Clause (option taken) |
| libpci (`libpci3`, pciutils) | GPL-2.0-or-later, dynamically linked, by the exception above |
| `pci.ids` | GPL-2.0-or-later OR BSD-3-Clause, unmodified data package |
| rdma-core — `libibverbs`, `librdmacm`, `libibumad`, `ibverbs-providers` | dual GPL-2.0 OR BSD, taken under the BSD option |
| `libnl-3`, `libnl-route-3`, `libudev1` | LGPL-2.1-or-later, dynamically linked |
| `zlib`, `libcap2` | Zlib, BSD-3-Clause |
| Go standard library | BSD-3-Clause |
| glibc (base image) | LGPL-2.1-or-later, dynamically linked |

### The NVIDIA rule, and the distinction this image turns on

No **NVIDIA-licensed redistributable library** ships here. `libcuda.so.1` is not
one: it is the **driver**, it belongs to the host, and the NVIDIA Container
Toolkit injects it at runtime — the same arrangement
[`runners/compute-smoke`](../compute-smoke) already relies on. So this image
**links** against `libcuda.so.1` while **containing** no NVIDIA library at all.

That is why the build has two different guards rather than one:

- an `ldd` check on the binary, which forbids `libcudart` (a redistributable that
  nothing injects) and *requires* `libcuda.so` (proof the CUDA path was
  compiled in); and
- a `find` over the finished filesystem, which forbids any NVIDIA `.so` from
  actually being present.

`ldd` alone cannot tell "links a library the host will provide" from "ships one",
and for this runner those two questions have different answers.

The build also asserts that the compiled `ib_write_bw` and `ib_send_lat` really
have `--use_cuda_bus_id` and `--use_cuda_dmabuf`, and that `config.h` has
`HAVE_CUDA` and `HAVE_CUDA_DMABUF`. A perftest that silently configured without
CUDA would run, measure **host** memory, and report it under a metric name
claiming device memory — a wrong answer that looks exactly like a right one.

## Pinned versions

| Thing | Pin |
|---|---|
| perftest | `v4.5-0.20` (`9411e12…`, a lightweight tag) |
| CUDA toolchain (build only) | `nvcr.io/nvidia/cuda:12.9.1-devel-ubuntu24.04` |
| runtime base | `ubuntu:24.04` |

The v4.5 series used to be recorded as not compiling against stock rdma-core
(50.0 on Ubuntu 24.04) for want of the mlx5dv AES-XTS crypto API. `v4.5-0.20`
does compile against it, on amd64 and arm64, with no patch and no other
rdma-core: that code is behind a configure probe (`HAVE_AES_XTS`). Nothing is
downloaded beyond the pinned perftest commit and the Ubuntu archive's packages.

CUDA 12.9 is kept: it builds perftest, supports `sm_121`, and perftest uses only
the CUDA driver API and launches no kernel, so no gencode is involved and a
binary built against 12.9 headers runs on the 580.x driver.

**Host architecture.** The image is published as a manifest list for
`linux/amd64` and `linux/arm64`. Because no gencode is involved, this runner has
**no GPU-architecture axis at all** — one image works against any NVIDIA
accelerator whose driver supports the peer-memory path, on either host
architecture. The `publish-runner` workflow's `cuda_arch` input is ignored here.
Only the perftest stage is emulated when cross-building; the Go wrapper is
`--platform=$BUILDPLATFORM`.

## Verified on

**This version (perftest v4.5, dma-buf, every GPU) has not run on hardware.** Its
decisions, pairing, arguments and parsing are covered by unit tests and by the
runner conformance suite with a fake probe and fake perftest; the image build
asserts what was compiled in. Left to do on hardware:

1. A pair of multi-GPU nodes with ConnectX, NVIDIA open kernel modules 515 or
   later, and `nvidia_peermem` **unloaded**: run
   `config/samples/pair-network-acceptance.yaml`'s `gpudirect-rdma`. Pass when
   it measures (`gpudirectPath=dmabuf`, `deviceCount` equal to the node's GPUs),
   not skips.
2. The same pair with `BURNIN_GPUDIRECT_PATH=peermem` and `nvidia_peermem`
   loaded, then with it unloaded (expect an Error naming the missing provider).
3. GB10 (DGX Spark) again, to confirm the driver reports both attributes as 0
   and the outcome stays a Skip.

The previous version (perftest v4.4, peer-memory provider only, one GPU) ran on
two DGX Sparks (NVIDIA GB10, aarch64, driver 580.82.09) with ConnectX-7 over RoCE
v2 and exited 2 there. Its measuring path was never exercised on hardware.
