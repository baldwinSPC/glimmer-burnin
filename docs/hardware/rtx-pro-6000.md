# NVIDIA RTX PRO 6000 Blackwell: day one

**Status: written before the hardware arrived, and since run on one node:
four Server Edition cards (`10de:2bb5`) behind one PCIe Gen5 switch, on the
images and host software below.** Its measured profile is
`config/samples/measured-rtx-pro-6000.yaml` and its sanitised evidence is in
`testdata/hardware/rtx-pro-6000/`. Read [day-one.md](day-one.md) first:
it holds the rules every platform shares (fixture layout, signing, the safety
guards). This page is the procedure for one workstation or server node with
one to eight RTX PRO 6000 Blackwell GPUs.

This is the best-prepared platform in the set. The published amd64 images
build for `sm_120`/`sm_120a` by default, so most kinds produce a measurement on
the first run instead of an Error.

## Platform facts the procedure depends on

| Fact | Value | Where it comes from |
|---|---|---|
| PCI IDs | `10de:2bb1` Workstation, `10de:2bb4` Max-Q Workstation, `10de:2bb5` Server | `pkg/hwcatalog`, [hardware-catalog.md](../hardware-catalog.md) |
| Compute capability | 12.0 (`sm_120`) | `pkg/hwcatalog` |
| Host architecture | amd64 | the published images' amd64 legs target `sm_120a` |
| NVLink | Server Edition: not supported (product brief SP-12355, table 2-1); Workstation editions: unknown in the catalog | `pkg/hwcatalog` |
| Host software measured on | driver 595.112.07 (CUDA 13.2), kernel 6.8.0-151-generic, Ubuntu 24.04.5, Docker 29.10.2, NVIDIA Container Toolkit 1.20.2, no DCGM; runner images `v0.11.1-unverified` | `testdata/hardware/rtx-pro-6000/host-versions.txt` and `images.lock` |
| Default power limit, max clocks | Server Edition (`10de:2bb5`): 600 W default (measured, and the brief's default with the 16-pin cable strapped for 600 W; 450 W when strapped for 450 W), 2430 MHz SM and 12481 MHz memory max (brief, and what the driver read on four cards). Workstation editions: unknown | `pkg/hwcatalog`; clockprobe fails a card below 95% of these (`CLOCKPROBE_MIN_SPEC_PCT`) |

## R0. Prerequisites

On the host:

- An NVIDIA driver that supports CUDA 13.0, the base of every sm-coded runner
  image except `nccl` and `gpudirect-rdma` (CUDA 12.9.1). This project has run
  the images on 580.82.09 (GB10) and 595.112.07 (this part). Record yours.
- The NVIDIA Container Toolkit, so `libcuda.so.1` is injected: the images ship
  no NVIDIA libraries ([vendors/nvidia.md](../vendors/nvidia.md#what-has-to-be-on-the-node)).
- Kernel modules: `nvidia`, `nvidia_uvm` and `nvidia_modeset` loaded. Record
  `lsmod | grep nvidia` in the capture.
- DCGM, only for `dcgm-diag`: DCGM is site-supplied, never redistributed here.
  Build a site image containing `dcgmi` and record its version; #659 is the
  version-matrix ticket.
- For `nccl` at Node scope across GPUs behind a PCIe switch: P2P allowed by the
  IOMMU/ACS settings, or the `p2p` cell of `config/samples/nccl-node-pcie.yaml`
  fails by design (it asserts which path NCCL took).

In a cluster, additionally: a device plugin advertising `nvidia.com/gpu`, and
Node Feature Discovery with `sources.pci.deviceLabelFields: [class, vendor, device]`
so the NodeFingerprint controller resolves the part from the catalog
([hardware-catalog.md](../hardware-catalog.md)).

## R1. Install

Bare metal (the default for a single workstation):

```sh
burnin version
burnin attest keygen --out site-signing          # writes site-signing.key and site-signing.pub
burnin plan -f config/samples/node-acceptance.yaml --node rtxpro-01
```

In a cluster, install the operator as [the quick start](../quickstart.md#install-the-operator)
does, then confirm `kubectl get node <node> -o jsonpath='{.status.allocatable.nvidia\.com/gpu}'`
reports the GPU count you expect.

## R2. Images

| Kind | Image | Runs on `sm_120`? |
|---|---|---|
| `compute-smoke` | pinned `glimmer-burnin-compute-smoke:v0.7.0` | yes: amd64 default is `sm_120a` |
| `gemm-sweep` | pinned `glimmer-burnin-gemm-sweep:v0.7.0` | yes: amd64 default is `sm_120a` |
| `clockprobe`, `thermal-soak`, `gpu-burn` | pinned defaults | `sm_120` is in their gencode list on main; read device coverage from the first run's output |
| `memory-bw` | pinned `glimmer-burnin-memory-bw:v0.8.0` | yes: copy-engine testcases launch no kernel |
| `host-health`, `memory-stress`, `disk-io`, `tcp-baseline` | pinned defaults | no device code |
| `nccl` | pinned `glimmer-burnin-nccl:v0.9.1` | **no**: the amd64 default is `sm_90` cubin only. Use `nccl:v0.11.1-unverified` (published with `nccl_gencode=catalog`, covering `sm_120`), or build a site image with `NCCL_GENCODE=-gencode=arch=compute_120,code=sm_120` ([runners/nccl/Dockerfile](../../runners/nccl/Dockerfile)) |
| `dcgm-diag` | pinned wrapper plus site DCGM | see R0 |
| `fingerprint-probe`, `power-swing`, `vram-pattern`, `cpu-bench`, `memory-retention` | **no default pin** | use a published `-unverified` tag where available (`testdata/hardware/rtx-pro-6000/images.lock`) or build from `runners/<kind>` and name `spec.runner.image` |

## R3. Profile sequence

Each step is thresholdless with `spec.baseline: true` unless it says
otherwise (a baseline run carrying a gate is refused at start). Durations are
`burnin plan estimate` figures for one node; they exclude image pulls.

| Step | Kind(s) | Source | Duration | Expected on a healthy node |
|---|---|---|---|---|
| R3.1 capture at rest | `fingerprint-probe`, `host-health` | `config/samples/fingerprint-probe.yaml`, `node-acceptance.yaml` (`host-fault-counters`) | about 11 min | `acceleratorCount` equals the GPUs fitted; zero Xid, zero uncorrectable ECC |
| R3.2 smoke | `clockprobe`, `memory-bw`, `compute-smoke` | `config/samples/profile-smoke.yaml` | about 22 min | `compute-smoke` passes on the `sm_120a` path |
| R3.3 acceptance | `clockprobe`, `compute-smoke`, `memory-bw`, `dcgm-diag`, `memory-stress`, `host-health` | `config/samples/node-acceptance.yaml` | about 44 min | every device folded; `deviceCount` equals the GPUs fitted |
| R3.4 precision sweep | `gemm-sweep` | `config/samples/variant-sweep.yaml` (`gemm-precision-sweep`) | five cells (fp4, fp8, bf16, tf32, fp64) | every precision the part supports measured; the rest declared `n/a` |
| R3.5 intra-node collective | `nccl` (`nccl:v0.11.1-unverified` or site `sm_120` image) | `config/samples/nccl-node-pcie.yaml` | about 2 min | gated run, not a baseline: `ncclTransportMatches` must be 1 in each cell |
| R3.6 storage, host | `disk-io`, `cpu-bench`, `memory-retention` | `config/samples/disk-io.yaml`, `cpu-bench.yaml` | about 1 h 10 min | `disk-io` writes only a file it creates on an NVMe mount, and skips when it finds none |
| R3.7 DCGM levels | `dcgm-diag` at levels 1 to 4 | `node-acceptance.yaml` `dcgm-diagnostics`, `BURNIN_DCGM_LEVEL` | per level; not yet measured on this part | record each level's wall clock for #659 and #370 |
| R3.8 single-node soak | `thermal-soak`, `gpu-burn` | `config/samples/profile-extended.yaml` tests, then `profile-soak.yaml` | 90 min, then 48 h (segmented) | `telemetry.jsonl` kept for every attempt |
| R3.9 transients | `power-swing` (site build) | `config/samples/power-pulse.yaml` | 5 min per run | Node scope only: one node has no rack to pulse |
| R3.10 repeats for thresholds | the predicted or generated profile | see [R5](#r5-measured-thresholds) | 5 x the profile | five clean runs |
| R3.11 link soaks | `pcie-link-soak`, `p2p-link-soak`, `gpudirect-storage` | in tree, unpublished: build from `runners/<kind>` | 30 min each | `pcieLinkDowngrades`, `pcieAerUncorrectable`, `pcieCopyMiscompares` and `p2pMiscompares` at 0; every directed PCIe P2P pair listed; `p2pLinkErrors` reads `n/a` (no NVLink); `gpudirect-storage` Errors naming why on a host without GDS |

Run each step on bare metal with:

```sh
burnin run -f config/samples/node-acceptance.yaml --node rtxpro-01 \
  --results-dir results/r3.3-run1 --sign-key site-signing.key
burnin verify --key site-signing.pub results/r3.3-run1
```

The same file applies unchanged to a cluster (`kubectl apply -f`), with a
`BurnInRun` naming the node; see [bare-metal.md](../bare-metal.md) for what
differs between the two dispatchers.

## R4. Captures

Commit every capture sanitised (`burnin sanitize --results-dir IN --out OUT`),
named `rtx-pro-6000-<what>.<ext>`, in the directory the table names.

| Capture | How | Commit to | Closes or feeds |
|---|---|---|---|
| `nvidia-smi -q -x`, `nvidia-smi -q -d POWER,CLOCK`, `lspci -nn`, `lsmod` | a `custom` test printing each in a `BURNIN ARTIFACT` fence | `runners/host-health/testdata/` | #648, #655 |
| `per-device.json` and stdout of every published kind at 4 to 8 devices | the R3.3 results directory | `testdata/hardware/rtx-pro-6000/` | #648, #402, #431 |
| `memory-bw` peer matrix stdout | R3.3 | `runners/memory-bw/testdata/` | #279, #431 |
| `nccl` Node-scope log with the transport line | R3.5 | `runners/nccl/testdata/` | #598, #406 |
| `dcgmi diag -j` JSON at each level, with the DCGM version | R3.7 artifacts | `runners/dcgm-diag/testdata/` | #659, #370, #330 |
| `disk-io` result on a real NVMe | R3.6 | `runners/disk-io/testdata/` | #242 |
| `telemetry.jsonl` from `thermal-soak` and `gpu-burn` | `artifacts/<test>/attempt-<N>/` of R3.8 | `testdata/hardware/rtx-pro-6000/` | #763 |
| `power-swing` stdout and `telemetry.jsonl` | R3.9 | `runners/power-swing/testdata/` | #166 |
| `dmesg` around any Xid seen | `host-health` artifact | `pkg/kernsig/testdata/` | #418, only if a real Xid occurs |
| sealed, signed calibration inputs | `burnin calibrate --fixtures-dir` (R5) | `testdata/hardware/rtx-pro-6000/` | #648, #655 |

## R5. Measured thresholds

One node shape has a measured profile: `config/samples/measured-rtx-pro-6000.yaml`
(4 Server Edition cards behind one Gen5 switch, calibrated from five runs, then
passed gated). Its floors belong to that shape. For any other, there is no
predicted RTX PRO 6000 sample on main. Either:

- generate one with `burnin profile generate --platform rtx-pro-6000` (it
  marks every object `provenance: generated`), or
- take `burnin predict --device 10de:2bb1 --gpus N` output for the `memory-bw` floors the catalog can bound, and
  `burnin predict --kind gemm-sweep --device 10de:2bb1 --gpus N` for the one gemm-sweep
  floor it predicts today (FP4, Workstation and Max-Q editions only; the
  Server edition's TFLOPS are unknown in the catalog). `--gpus N` is the
  node's GPU count, and the predicted test must request the GPUs it measures.
  The catalog states a count only for the Server Edition (4, measured on one
  node); pass `--gpus` whenever the node differs, and always for the
  Workstation editions.

Then run it five times on this node and calibrate in one command:

```sh
burnin calibrate -f rtx-pro-6000.yaml --repeat 5 --work-dir cal/ --node rtxpro-01 \
  --out rtx-pro-6000-calibrated.yaml --fixtures-dir testdata/hardware/rtx-pro-6000/ \
  --catalog-file pkg/hwcatalog/entries.go --catalog-patch rtx-pro-6000-catalog.diff \
  --report rtx-pro-6000-first-contact.md
burnin baseline promote --results-dir cal/run-01 --results-dir cal/run-02 \
  --results-dir cal/run-03 --results-dir cal/run-04 --results-dir cal/run-05 \
  --as rtx-pro-6000 --out rtx-pro-6000-baseline.json
```

`--catalog-patch` proposes `measured` facts (memory size, default power limit)
for the catalog entry; review and apply it by hand. The output profile carries
`provenance: calibrated` and a `burnin.glimmer.ai/calibration` annotation. Commit
it as `config/samples/measured-rtx-pro-6000.yaml` beside the evidence.

## Tickets this node validates

#648, #597, #598, #659, #370, #330, #655, #279, #402, #431, #242, #166, #763,
#952, #951 (x86 half), #721, #949, and #418 only if a real Xid occurs. The mapping is in
[day-one.md](day-one.md#needs-hardware-checklist).
