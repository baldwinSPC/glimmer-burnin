# Day one on new hardware

**Status: written before the hardware arrives; only the bare-metal RTX PRO 6000
Server Edition pass has been measured so far
([rtx-pro-6000.md](rtx-pro-6000.md)).** These pages are the procedure for the
first day with each platform: what must be on the node, which images to run,
which profiles in which order, what to capture and commit, how first runs
become measured thresholds, and which open needs-hardware ticket each step
validates.

The [first-contact plans](../first-contact/README.md) say *what* to look at and
which questions are open, with vendor sources. These pages say *how* and *in
what order*, using only commands, kinds and annotations that exist on `main`. `hack/hardwaredocs` checks every `burnin`
subcommand and flag, every kind, every `burnin.glimmer.ai/` key and every
sample named here against the tree, so these pages fail CI rather than drift.

| Order | Platform | Page | Why this order |
|---|---|---|---|
| 1 | NVIDIA RTX PRO 6000 Blackwell (one node, `sm_120`, amd64) | [rtx-pro-6000.md](rtx-pro-6000.md) | the published amd64 images already target `sm_120a`, so it proves the procedure itself |
| 2 | NVIDIA HGX B300 (one 8-GPU node, `sm_103`) | [b300.md](b300.md) | the first `sm_103` part; settles what the GB300 rack will need before 72 GPUs depend on it |
| 3 | AMD Instinct MI355X (8-GPU node, `gfx950`) | [mi355x.md](mi355x.md) | the first AMD data-centre part: every ROCm runner, RVS, rocHPL-MxP, the XGMI matrix, the RCCL soak and the amdgpu RAS and telemetry readers are validated here, before Helios |
| 4 | NVIDIA GB300 NVL72 (rack, arm64) | [gb300.md](gb300.md) | rack scope, topology verdicts and power pulses, after B300 has settled `sm_103` |
| 5 | AMD Helios (rack) | [helios.md](helios.md) | last: its GPU target is not built yet (#685) |

Whichever arrives first, run its page; the order only says what each page
assumes was learnt before it.

## Before the hardware arrives

Images publish only through the manual
[publish-runner workflow](../../.github/workflows/publish-runner.yml), and a
pin in `pkg/runnerimages/images.go` is a hardware-verification claim. No
default pin points ahead of hardware verification; where a runner has been
published as `<version>-unverified`, opt in explicitly by naming that tag in
`spec.runner.image`, or build locally from `runners/<kind>`.

| Needed for | What | State |
|---|---|---|
| every platform | `fingerprint-probe`, `power-swing`, `fabric-soak`, `fabric-bw`, `hpl-mxp`, `redfish-oob`, `node-cycle`, `vram-pattern`, `cpu-bench`, `cpu-soak`, `disk-soak`, `memory-retention`, `p2p-link-soak`, `pcie-link-soak`, `gpudirect-storage` | in tree, **no default pin**: use a published `-unverified` tag where available (see [verifying-images.md](../verifying-images.md#unverified-images)) or build from `runners/<kind>` and set `spec.runner.image` |
| every platform | the runner changes on main since the pins: exit codes that match the contract, fault counters gated, NVIDIA ECC/row-remap/PCIe/Xid around `vram-pattern`, `memory-bw`, `clockprobe` and `gemm-sweep`, amdgpu RAS deltas in every `-rocm` runner, `cpu-bench` under load, `clockprobe` erroring on an unreadable rated clock | in tree; the pinned images predate them. Use a published `-unverified` tag where available or build from `runners/<kind>` to get them |
| RTX PRO 6000, B300, GB300 | `nccl` with device code for the part | pinned `v0.9.1` has `sm_90` (amd64) and `sm_121` (arm64) only. `v0.11.1-unverified` was published with `nccl_gencode=catalog`, which covers every catalog target including `sm_120`, so RTX PRO 6000 needs no site build; `v0.11.3-unverified` was published with `nccl_gencode=sm_103` for B300/GB300; for another part, build with `NCCL_GENCODE` or publish with the workflow's `nccl_gencode` input (the build asserts the device code covers the targets asked for) |
| B300, GB300 | `compute-smoke` on `sm_10x` | published **unverified** as `compute-smoke-sm10x:v0.11.3-unverified` (default `sm_100f`, both platforms); not a default pin |
| B300, GB300 | `gemm-sweep` on `sm_10x` | published **unverified** as `gemm-sweep-sm10x:v0.11.3-unverified` (default `sm_100f`, #651, both platforms); not a default pin |
| MI355X | every `-rocm` runner for `gfx950` | in tree, **not published**: every `-rocm` runner is on ROCm 7.14.0 with `gfx950` in `rocm_targets`; build from `runners/<kind>-rocm` |
| MI355X | XGMI peer matrix, RCCL budget/soak/RDMA, RVS, rocHPL-MxP | in tree, **not published**: `memory-bw-rocm`, `nccl-rocm`, `rvs-diag`, `hpl-mxp-rocm` |
| Helios | a `gfx` target, a catalog entry | not built (#685) |
| every platform | baseline-free gates, `burnin profile generate`, `burnin predict`, `provenance: predicted`, a fault watch that spans the whole run (`spec.faultWatch`) | done: on main (for `spec.faultWatch`, name `host-health:v0.12.0-unverified` or newer — the pinned `host-health:v0.7.2` predates watch mode and is refused for a required watch) |

## Shared prerequisites

- **The CLI** on every host, from a release archive
  ([verifying-releases.md](../verifying-releases.md)) or `go build ./cmd/burnin`.
  `burnin version` names what you run; record it with every capture.
- **A signing key** made once per site: `burnin attest keygen --out site-signing`
  writes `site-signing.key` and `site-signing.pub`. Every bare-metal run takes
  `--sign-key site-signing.key`; the operator takes `--envelope-signing-key`
  (chart value `envelopeSigning.secretName`).
- **The operator** for anything at Pair, Group or Rack scope that should be
  held by admission, cordons and the failure policy: `helm install` as in
  [the quick start](../quickstart.md#install-the-operator), then
  `kubectl get crd | grep burnin.glimmer.ai`.
- **A container runtime** for `burnin run`: `--runtime auto|docker|podman|nerdctl`.

### Thresholdless runs

First runs measure; they do not certify. A run with `spec.baseline: true` is
**refused at start** if its profile carries any gate, so a first run uses a
copy of the profile with every `thresholds:` list removed (in each test and in
each variant). Keep the copy beside the results it produced.
`burnin calibrate --repeat N` makes that copy itself. The exception is a run
whose only gates are exact counts and zero-fault counters (`deviceCount`,
`miscompares`, `ncclTransportMatches`): run it as a normal gated run, without
`spec.baseline`, because a wrong answer there is a fault, not a calibration.

Every sample test requests `nvidia.com/gpu: "1"` or a fixed count. Set the
count to the GPUs the node has before running it on an 8-GPU node or a
4-GPU tray.

## The ladder

Every platform page follows the same rungs. Durations are
`burnin plan estimate` figures for the shipped samples on one node; they
exclude image pulls and cordon time, and a rack multiplies the per-tray rungs
by the number of waves.

| Rung | What | Samples | Duration |
|---|---|---|---|
| 1. at rest | capture before any load: inventory, topology, counters, kernel log | `custom` capture tests, `fingerprint-probe.yaml`, `host-fault-counters` in `node-acceptance.yaml`, `redfish-oob.yaml` | 15 min |
| 2. smoke | liveness on every device | `profile-smoke.yaml` | about 22 min |
| 3. single-node acceptance | each kind once, every device folded | `node-acceptance.yaml`, the platform's `predicted-*.yaml` | 13 to 44 min |
| 4. single-node soak | heat to steady state, then days | `profile-extended.yaml` tests (90 min), `profile-soak.yaml` (48 h), `segmented-soak.yaml` (a week) | 90 min, then 24 h or more |
| 5. pair and fabric | one link, then every link | `pair-network-acceptance.yaml` (3 min), `tcp-baseline.yaml`, `variant-sweep.yaml`, `fabric-soak.yaml` (4 h), [pair matrices](../pair-matrix.md) | minutes per pair |
| 6. group | one collective across nodes | [below](#a-group-scope-collective) | minutes |
| 7. rack | `scope: Rack` with `spec.target.rack`, a ramp, then synchronised power | `power-pulse.yaml` with the `burnin.glimmer.ai/power-sync` annotation, then `power-pulse-rack.yaml` | 5 min per stage |
| 8. repeats | five clean runs of the profile to be gated | `burnin calibrate --repeat 5` | 5 x the profile |

`burnin plan estimate -f FILE --nodes N --max-concurrent-nodes C` gives the
figure for any other combination, and `--node-watts W` adds an energy figure.

### A Group-scope collective

No sample on `main` is a Group-scope `nccl` test, so the pages use this one.
It needs a runner image with device code for the part (see the table above)
and `maxConcurrentNodes` at least the number of targets.

```yaml
apiVersion: burnin.glimmer.ai/v1alpha1
kind: BurnInTest
metadata:
  name: nccl-group
spec:
  kind: nccl
  scope: Group
  scaleUpDomain: Any
  durationSeconds: 120
  hostNetwork: true
  resources:
    limits:
      nvidia.com/gpu: "4"     # every allocated GPU is a rank (#677): a GB300 tray is 4, an HGX node 8; ask for the whole node
  runner:
    image: registry.example.com/glimmer-burnin-nccl:site-sm100   # built with NCCL_GENCODE for the part
    privileged: true
    hostPaths:
      - path: /dev/infiniband
        mountPath: /dev/infiniband
        type: Directory
---
apiVersion: burnin.glimmer.ai/v1alpha1
kind: BurnInProfile
metadata:
  name: nccl-group
spec:
  tests:
    - testRef: nccl-group
```

In a cluster, a `BurnInRun` names the targets. On bare metal each node runs
`burnin run -f nccl-group.yaml --rank R --nranks N --collective-id ID` (rank 0
first; the others add `--root <rank 0 address>`), then
`burnin merge --results-dir merged/ --nranks N` over the copied rank records
([bare-metal.md](../bare-metal.md#n-machines-group-scope)).

## Captures

### What to capture

- **Raw vendor tool output**: `nvidia-smi -q -x` and `nvidia-smi nvlink -e`
  (NVML), `dcgmi diag -r <level> -j` (DCGM), `amd-smi ... --json` and
  `rocminfo` (ROCm), RVS module output (`rvs-diag`), and the amdgpu sysfs files
  (`ras/*_err_count`, `gpu_vram_bad_pages`, `gpu_metrics`, hwmon `*_label`,
  `power1_cap`, `pp_dpm_*`).
- **Kernel log**: `dmesg` filtered for `NVRM: Xid` or `amdgpu`, at rest and
  after every load rung.
- **The results directories** themselves: envelopes, `per-device.json`, and
  every runner artifact. `burnin run` files each attempt's fenced artifacts
  under `artifacts/<test>/attempt-<N>/` with an `index.json`; the soak runners
  (`thermal-soak`, `gpu-burn`, `power-swing`, `clockprobe` and their ROCm
  forms) emit `telemetry.jsonl` there. In a cluster the same artifacts are in
  the run's artifact ConfigMap.
- **Signed results**: every directory sealed (`SHA256SUMS`) and attested
  (`ATTESTATION.dsse.json`).

Raw tool output goes through a `custom` test, so it lands in a sealed,
signed results directory like any measurement:

```yaml
apiVersion: burnin.glimmer.ai/v1alpha1
kind: BurnInTest
metadata:
  name: capture-nvml
spec:
  kind: custom
  scope: Node
  durationSeconds: 300
  resources:
    limits:
      nvidia.com/gpu: "8"
  runner:
    image: registry.example.com/site-capture:1   # any image with the vendor tools; this project publishes none
    env:
      - name: NVIDIA_DRIVER_CAPABILITIES
        value: utility
    command: ["/bin/sh", "-c"]
    args:
      - |
        echo "-----BEGIN BURNIN ARTIFACT nvidia-smi-q.xml application/xml-----"
        nvidia-smi -q -x
        echo "-----END BURNIN ARTIFACT-----"
        echo "-----BEGIN BURNIN ARTIFACT nvlink-errors.txt text/plain-----"
        nvidia-smi nvlink -e
        echo "-----END BURNIN ARTIFACT-----"
```

An artifact is capped at 256 KiB, so split large trees (a rack's Redfish
crawl) one subtree per artifact ([runner-contract.md](../runner-contract.md)).
On an AMD node, request `amd.com/gpu`, mount `/dev/kfd` and `/dev/dri` through
`hostPaths`, and run `amd-smi` and `cat` over the sysfs files instead.

### Sealing, signing, sanitising

```sh
burnin run -f capture.yaml --node NODE --results-dir results/capture --sign-key site-signing.key
burnin verify --key site-signing.pub results/capture
burnin sanitize --results-dir results/capture --out results/capture-sanitized
```

In a cluster, the signed ConfigMap sink is checked with
`burnin verify --key site-signing.pub --configmap cm.json`
([sinks.md](../sinks.md)). Raw output carries serials, MACs, GUIDs and host
names: commit only from the sanitised copy. `burnin sanitize` keeps every
measurement and fails closed if anything identifying survives.

### Where captures are committed

| What | Where | Name |
|---|---|---|
| raw output a runner parses | `runners/<runner>/testdata/`, beside its parser | `<platform>-<what>.<ext>`, as `runners/dcgm-diag/testdata/gb10-level1.json` |
| kernel-log lines | `pkg/kernsig/testdata/` | `<platform>-dmesg-<when>.txt` |
| envelopes, `per-device.json`, `telemetry.jsonl`, rank records, calibration inputs | `testdata/hardware/<platform>/` | as written by `burnin calibrate --fixtures-dir`, with its `MANIFEST.json` of digests |
| the measured profile | `config/samples/measured-<platform>.yaml` | `provenance: calibrated` |

`testdata/hardware/` and the per-runner `testdata/` directories that do not
exist yet are created by the first fixture committed to them. Each fixture
lands in the same pull request as the parser test that reads it and the answer
it gives to an open question on the platform's first-contact page.

## From predicted to measured thresholds

1. **Start from a prediction**, never a datasheet gate. On `main`:
   `config/samples/predicted-hgx-b300.yaml`, `predicted-gb300-nvl72-tray.yaml`
   and `predicted-mi355x-8.yaml` (#775 for the AMD family), each marked
   `burnin.glimmer.ai/provenance: predicted` with its `burnin.glimmer.ai/basis`.
   `burnin predict --device VENDOR:DEVICE` derives floors from `pkg/hwcatalog`
   and marks each threshold `provenance: predicted`, so a pass against them
   reports as provisional. `burnin profile generate --platform NAME` (`rtx-pro-6000`,
   `hgx-b300`, `gb300-nvl72`, `mi355x-8`; Helios is refused) gives the
   baseline-free gates, and `burnin profile platforms` lists the names.
2. **Run it thresholdless five times** and calibrate:
   `burnin calibrate -f PROFILE --repeat 5 --work-dir cal/ --node NODE --out OUT`,
   or `--results-dir` once per existing run. Each floor becomes the 5th
   percentile less a margin, each ceiling the 95th plus a margin; fault
   counters stay `Equal 0`, and a run where one was nonzero is refused. The
   stdout diff marks each prediction WRONG or OFF.
   Add `--shuffle SEED` to run each repeat's entries and variant cells in
   its own order, so heat or clock drift over the session does not always
   land on the same cell, and `--settle-seconds N` to wait between runs
   while the part cools back to idle. Run NN's order is a function of the
   seed and NN, so the same seed repeats it; each run's suite and an
   `order.txt` listing its cells as they ran are kept in `run-NN/`.
   Entries sharing a stage move together, and a profile with an inline
   entry is refused for `--shuffle`, because an inline test is named by
   its position.
3. **Keep the evidence**: `--fixtures-dir testdata/hardware/<platform>/`,
   `--report <platform>-first-contact.md`, and
   `--catalog-file pkg/hwcatalog/entries.go --catalog-patch FILE` to propose
   `measured` facts for the catalog entry (memory size, default power limit,
   GPUs per node). The patch is a proposal; apply it by hand with its source.
4. **Per node**: `burnin baseline promote --results-dir ... --as NAME --out NAME.json`
   (five clean runs), then `burnin compare --baseline NAME.json --results-dir DIR`
   for later runs and `burnin compare --drift --telemetry telemetry.jsonl` over
   a soak.
5. **Per model, across a fleet**: `burnin library build --results-dir ... --library DIR`,
   `burnin library crd --entry FILE` for the `BurnInBaseline` object, and
   `burnin outliers --results-dir ... --metric TEST/METRIC` (#699). Three or
   more nodes of one model are needed; a GB300 rack's 18 trays are the first.
6. **Commit** the calibrated profile with its `burnin.glimmer.ai/calibration`
   annotation, the fixtures, and the answered open questions in one pull
   request. Predicted gates are replaced, never tightened by hand.

## Before any rack-wide power test

A synchronised step puts the sum of every tray's step on one feed on purpose.
Confirm each line, in a cluster, before `power-pulse-rack.yaml` or a
`burnin.glimmer.ai/power-sync` run with `maxHighNodes` above 1:

- [ ] **Facility ceiling.** A `BurnInFacilityCeiling` whose `topologyKey` names
      the rack's power domain and whose `maxWatts`, `nodeWatts` and
      `maxLoadedNodes` come from the facility
      (`config/samples/facility-ceiling.yaml`). `kubectl get burninfacilityceilings`
      lists it. A node without the topology label is never admitted.
- [ ] **Operator rack limits.** `--rack-power-budget-watts`,
      `--max-concurrent-nodes-per-rack`, `--rack-ramp-nodes` and
      `--rack-ramp-interval` set through the chart's `extraArgs`. A run's
      `spec.racks` can tighten them, never loosen them.
- [ ] **Per-node draw.** Every target carries `burnin.glimmer.ai/power-watts`,
      taken from a measured single-tray load (rung 4), not a datasheet. An
      unparseable or missing value refuses the run.
- [ ] **Feeds and topology.** `burnin.glimmer.ai/power-feeds` and
      `burnin.glimmer.ai/fabric-rails` on every tray, so Rack-scope verdicts
      roll up per feed and per rail; `burnin.glimmer.ai/scale-up-domain` on
      every tray of the domain, which must be targeted whole.
- [ ] **Rack budget annotation.** The `power-pulse-rack` run carries
      `burnin.glimmer.ai/rack-power-budget-watts`, a figure the facility agreed
      for this step, and the targets' draws sum below it. Stage through the
      target list: two trays, then more, run by run.
- [ ] **Synchronised steps start at one.** A `burnin.glimmer.ai/power-sync`
      annotation starts with `maxHighNodes` 1 (the default), raised run by run.
- [ ] **Drain policy.** `spec.target.drain.mode` is `Refuse` (the default) or
      `Evict` with a `timeoutSeconds`; any other workload on a tray adds draw
      the budget did not count.
- [ ] **Failure hold.** `spec.onFailure.action` is `KeepCordoned` (the
      default). No target carries a `burnin.glimmer.ai/failure-hold`
      annotation from an earlier rung that has not been explained; clear each
      with `burnin release NODE` only after it is.
- [ ] **Preflight.** `spec.preflight: {}` on the run.
- [ ] **Coolant and leaks.** The rung-1 `redfish-oob` capture shows every leak
      detector OK, and the facility BMS shows the rack inside its envelope.
- [ ] **A way to stop it.** Someone watching the rack, and the stop command
      ready: `kubectl patch burninrun NAME --type merge -p '{"spec":{"cancel":true,"cancelPolicy":"Immediate"}}'`.

## needs-hardware checklist

Every open issue labelled `needs-hardware` on 2026-12-12 (57), plus #664,
which is not labelled but is validated on MI355X. Step IDs are on the platform
pages: R = RTX PRO 6000, B = B300, G = GB300, M = MI355X, H = Helios.

| Ticket | Subject | Validated at | Status |
|---|---|---|---|
| #10 | compute-smoke SM10x image | B3.3, G3.5 (`compute-smoke-sm10x`) | validates on 10.3; B200 itself is not on the list |
| #61 | thermal-soak on a power-wedged GB10 | none | **no step**: GB10 only |
| #166 | power-path transients | R3.9, B3.8, M3.9, G3.10, G3.11 | validates |
| #170 | nccl and memory-bw AMD images | M3.4, M3.7 | validates |
| #237 | tcp-baseline guard and measurement | B3.9, M3.11 | validates (needs a separate management NIC) |
| #242 | disk-io O_DIRECT | R3.6 | validates |
| #259 | host-health amdgpu RAS | M3.1, M4 | validates |
| #279 | memory-bw peer matrix | R3.3, B3.4, M3.4 (#886) | validates |
| #283 | fabric-soak on a real link | B3.11, G3.7 | validates |
| #320 | clockprobe-rocm on Strix Halo | none | **no step**: APU only |
| #330 | dcgm-diag verdict changes | R3.7, B3.6 | validates the DCGM paths; filed for GB10 |
| #345 | nccl-rocm RoCE multi-node | M3.12 | validates with three MI355X nodes |
| #370 | dcgm-diag level budget | R3.7, B3.6 | validates |
| #402 | multi-device verification pass | R3.3, B3.4, M3.4 | validates |
| #406 | nccl Node scope on 8 GPUs | B3.5, M3.7 | validates |
| #415 | bare-metal Group vs operator envelope | B3.12, G3.8 | validates; filed for two GB10s |
| #418 | kmsg Xid and amdgpu watch | R4, B4, G4, M4 | only if a real fault line occurs |
| #431 | memory-bw multi-device conversion | R3.3, B3.4, M3.4 | validates |
| #456 | memory-bw H2D gap on GB10 | none | **no step**: GB10 only |
| #474 | xpu-diag on Intel | none | **no step**: no Intel part |
| #534 | clockprobe-rocm on an APU | none | **no step**: APU only |
| #576 | RCCL socket-connected pair | M3.11 | validates the runner on CDNA, not the APU it was filed for |
| #597 | runner images on amd64 `sm_120` | R3.2, R3.3 | validates |
| #598 | Node-scope NCCL over PCIe/SHM | R3.5 | validates |
| #648 | RTX PRO 6000 8-GPU qualification | R3, R4, R5 | validates on a 4-GPU node: `config/samples/measured-rtx-pro-6000.yaml` and its evidence in `testdata/hardware/rtx-pro-6000/`; the operator half (`spec.faultWatch`) and `dcgm-diag` have not run there |
| #651 | SM10x FP4 for compute-smoke and gemm-sweep | B3.3, G3.5 | validates on 10.3 (`compute-smoke-sm10x`, `gemm-sweep-sm10x`); B200 itself is not on the list |
| #655 | enforced power limit and clocks | R4, B4, G4, `--catalog-patch` | validates the capture and the baseline-free `powerLimitRatioPct` gate |
| #656 | dma-buf GPUDirect | B3.9 | **capture only**: detection not built |
| #659 | dcgm-diag levels 3, 4, version matrix | R3.7, B3.6 | validates |
| #660 | HGX NVLink, all-pairs P2P, Node NCCL | B3.4, B3.5 | peer matrix and NCCL validate; NVLink error counters and the active-link count are read by `p2p-link-soak` (B3.14) |
| #661 | ROCm runners on an MI300X-class node | M3 | validates |
| #663 | amdgpu telemetry | M4 | validates the captures the reader is built from |
| #665 | amdgpu kernel-log signatures | M4 | validates the captures the table is built from |
| #672 | bare-metal AMD devices | M3.2 | validates |
| #675 | DRA, ComputeDomain, IMEX | G3.8b, G4 | validates: `spec.resourceClaims`, the claim budget (`BURNIN_RESOURCE_CLAIMS`) and the recorded IMEX channel (`claimAllocations`) are built; the ComputeDomain is referenced, not created |
| #677 | collectives with every GPU per rank | M3.12, G3.8 | validates: `nccl` Group with every GPU a rank, `BURNIN_NCCL_MODE=soak`, each collective |
| #679 | NVLink and scale-up link health | B4, G4, H3 | **capture only**: no reader built |
| #692 | hardware-in-the-loop CI | none | **no step**: needs self-hosted runners, not a day-one run |
| #699 | per-model baseline library and outliers | G5 | validates (18 trays) |
| #708 | message-size and precision sweeps | B3.10, R3.4, G3.6 | validates |
| #717 | run-scoped fault watcher | R3.3, M3.4 (`spec.faultWatch`, #884) | validates |
| #721 | cpu-bench on a high-core-count part | R3.6 | validates the per-core and per-channel figures (`fmaCoreSpreadPct`, `runners/cpu-bench/memory_population.h`) on the x86 host |
| #763 | cross-segment reference and drift | R3.8, B3.7, M3.8 | validates |
| #772 | H100 and H200 on HGX | none | **no step**: no Hopper part on the list |
| #773 | HGX B300 qualification | B3, B4, B5 | validates |
| #775 | predicted MI300X, MI325X, MI355X profiles | M5 | MI355X only; MI300X and MI325X not on the list |
| #941 | NVLink/XGMI peer soak | R3.11, B3.14 (`p2p-link-soak`) | R3.11 validates the PCIe P2P path; B3.14 the NVLink 5 counters and link count; XGMI needs an AMD part |
| #942 | PCIe link soak | R3.11 (`pcie-link-soak`) | validates the CUDA runner; the ROCm runner needs an AMD node |
| #943 | thermal and power cycling soak | R3.8 (`soak.thermalCycle`, operator only) | validates load and idle cycling; the power-cycle option needs a BMC and `node-cycle` |
| #944 | GPUDirect Storage soak | R3.11 (`gpudirect-storage`) | validates only on a host with GDS installed; without it the run Errors naming why |
| #948 | fabric error and congestion counters per window | B3.9, B3.11, G3.6, M3.11 | validates: `fabric-soak` files the per-window series; the pinned `ib-write-bw` predates the counters, so build it from source |
| #949 | one node telemetry sampler for every soak | every `burnin run` step | validates on bare metal; in a cluster the `node*` metrics need the node agent (`spec.nodeAgent`) |
| #951 | host CPU under load, Grace sensors | R3.6 | validates the x86 half; `config/samples/predicted-gb300-tray-host.yaml` runs `cpu-bench` on a GB300 tray for the Grace sensors |
| #952 | NVIDIA ECC and row remap around every runner, full-HBM soak | R3.3, B3.4, G3.3 | validates with the runners built from source; `config/samples/nvidia-memory-coverage.yaml` gates it |
| #953 | ROCm RAS deltas per block around every runner | M3, M4 | validates: every `-rocm` runner reports per-block RAS deltas and fails on a rising uncorrectable count |
| #954 | rack out-of-band telemetry under load | G3.1, H2.1 | validates the reads: shelf phase balance, supply input, fans and sensors against their own thresholds, tray cold-plate temperatures, CDU floors; a once-per-rack mode is not built, so a rack manager is read from every tray's pod |
| #955 | inventory gaps and conformance after a node cycle | R4, B4, G4, M4 | **capture only**: kernel, driver and firmware inventory recorded; not yet in the fingerprint |
| #664 | host-health AMD per-card RAS (not labelled) | M4 (with #881) | validates |

Of the 57 labelled tickets, 47 have a validating step on these five
platforms. Seven have **no step**: #61, #320, #456, #474, #534 and #772 need
hardware not on the list; #692 needs self-hosted CI runners. Three more, #656, #679 and #955, get **captures
only**: the inputs land, but nothing can
validate them until their code exists. New needs-hardware issues are added
here as they are filed; the test in `hack/hardwaredocs` keeps these counts
equal to the rows.
