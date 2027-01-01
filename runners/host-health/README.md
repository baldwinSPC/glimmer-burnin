# `host-health` runner — host and driver fault counters

Runner image for the `host-health` [`TestKind`](../../api/v1alpha1/burnintest_types.go):
a **passive** read of the host- and driver-side fault counters that move while
every performance test still passes.

It applies no load, measures no throughput, finishes in well under a minute, and
**never skips**. That is what makes it cheap enough to attach to every profile.

Its value is timing. A row being remapped, a PCIe link quietly retrying, an
uncorrected ECC error recorded last week, a single Xid during a job — each of
those is a part on its way out, and each of them is invisible to `compute-smoke`,
`gpu-burn`, `thermal-soak` and `nccl`, all of which will happily pass on the
same node. This runner turns that history into an acceptance signal instead of
something discovered in production.

## What it reads

| Source | Counters | Needs |
|--------|----------|-------|
| NVML (via injected `nvidia-smi`) | aggregate ECC totals, retired pages, row remapper, PCIe replay counter, temperature, power | NVIDIA driver + Container Toolkit (`utility` capability) |
| amdgpu sysfs RAS (`/sys/class/drm/card*/device/ras`) | uncorrectable / correctable / deferred error counts per block, bad-page list | the amdgpu driver on the host (AMD notes under the gated metrics below) |
| Kernel log (the node agent's socket when mounted, else `/dev/kmsg`, else a text kernel log) | Xid events, generic hardware-error lines | the node agent's socket, or a readable kernel log — see [What the pod needs](#what-the-pod-needs) |
| sysfs PCIe AER (`/sys/bus/pci/devices/*/aer_dev_*`) | correctable / non-fatal / fatal AER counts, replay timer + rollover | nothing (sysfs is already mounted) |
| sysfs NIC link state (`/sys/class/net`, `/sys/class/infiniband`) | link-down transitions, operstate, IB port state | `hostNetwork: true` |
| sysfs EDAC (`/sys/devices/system/edac/mc/mc*`) | host memory controller corrected / uncorrected counts, per controller and per `dimm*` / `csrow*` slot | nothing (an EDAC driver on the host: `amd64_edac`, `skx_edac`, `i10nm_edac`, …) |
| NVMe SMART log (admin Get Log Page `02h` on `/dev/nvmeN`) | critical-warning bitmask, media errors, composite temperature, wear, spare | the node agent's socket, or `CAP_SYS_ADMIN` and the device nodes — the privileged, uid 0 recipe below supplies both; see [What the pod needs](#what-the-pod-needs) |

Every probe is independent and optional. A node with no NVIDIA driver reports
`nvml_status=absent` and is still judged on the other sources — that is the
vendor-neutral path, not an error.

## Output contract

| Result | Last stdout line | Exit |
|--------|------------------|------|
| Pass — every counter that could be read is zero | `HOST_HEALTH_OK` | 0 |
| Fail — a fault counter is non-zero | `HOST_HEALTH_FAULT: <key>=<value> …` | 1 |
| Fail — the node is known (`BURNIN_EXPECTED_ACCELERATORS`) to carry more accelerators than this pod can see | `HOST_HEALTH_FAULT: ExpectedHardwareAbsent: …` | 1 |
| *(never emitted)* | — | 2 |
| Error — nothing could be read; the node is **unjudged** | `HOST_HEALTH_ERROR: …` | 3 |
| Error — the pod was given no accelerator, sees none, and the PCI bus shows every GPU the node carries: the runtime did not expose them (#1233); **unjudged, not missing hardware** | `HOST_HEALTH_ERROR: … NotAllocated: …` | 3 |
| Error — the node is in an accelerator mode the profile did not declare; **refused, not certified** | `HOST_HEALTH_ERROR: accelerator mode not declared by the profile: …` | 3 |

**Exit 2 is unreachable, deliberately.** Every node has host health, so "not
applicable" is never the right answer. A node whose counters cannot be read has
not passed and has not failed: it is unjudged, which is exit 3 (Error) — a state
the operator keeps distinct from Fail so an infrastructure problem never gets
recorded as a hardware verdict.

Metrics are printed **before** the verdict line, so a failing run still yields
its evidence.

## Metrics

Runner keys are normalised to canonical names by
[`pkg/runner`](../../pkg/runner/parse.go); thresholds are written against the
canonical name.

### Gated — the runner's own exit code depends on these

| Runner key | Canonical | Window or lifetime | Source |
|------------|-----------|--------------------|--------|
| `xid_count` | `xidEvents` | window | kernel log |
| `ecc_errors` | `eccUncorrectedLifetime` | lifetime (aggregate, **uncorrected only**) | NVML |
| `remapped_rows_failure` | `remappedRowsFailure` | current state (a remap that failed) | NVML |
| `remapped_rows_pending` | `remappedRowsPending` | current state (a remap awaiting reset) | NVML |
| `pcie_replay_count` | `pcieReplayErrors` | window | NVML, else sysfs AER |
| `nic_link_down` | `nicLinkDownEvents` | window | sysfs (ethernet + IB summed) |
| `edac_ue_delta` | `edacUeDelta` | window | sysfs EDAC (summed over controllers) |
| `nvmeCriticalWarning` | `nvmeCriticalWarning` | both ends of the window (bits ORed across controllers and readings) | NVMe SMART log; `n/a` on a node with no NVMe controller |
| `nvmeMediaErrorsDelta` | `nvmeMediaErrorsDelta` | window (summed over controllers) | NVMe SMART log; `n/a` on a node with no NVMe controller |
| `thermal_margin_c` | `thermalMarginC` | snapshot | degrees below the device's own slowdown threshold (nvidia-smi `temperature.gpu.tlimit`; amdgpu hwmon `tempN_crit`); smallest across devices; `n/a` where not exposed |
| `pcie_link_width_deficit` | `pcieLinkWidthDeficit` | snapshot | lanes below the device's reported maximum width (nvidia-smi; sysfs `current_link_width`/`max_link_width`); `n/a` when every GPU reports `c2c.mode` Enabled at x1 (see below) |
| `pcie_link_gen_deficit` | `pcieLinkGenDeficit` | snapshot | evidence only: an idle link retrains to a lower generation; `n/a` on the same terms as the width |
| `power_limit_ratio_pct` | `powerLimitRatioPct` | snapshot | enforced power limit as a percentage of the default (NVIDIA only); `n/a` where the driver hides the limits |

A DGX Spark's (GB10's) GPU is attached over NVLink-C2C, not a PCIe slot, yet
NVML and sysfs report a nominal link of x1 of x16, gen 1 of 1, at idle and under
load. When **every** GPU on the node reports `c2c.mode` Enabled **and** an x1
link, both link figures are `n/a` and `pcie_link_unmeasurable_reason` says why.
The rule is that narrow on purpose: a C2C part at any other width (GB200 and
GH200 have not been measured) is still checked, and an x1 link on a GPU that
does not report C2C, or whose driver cannot say, is still a deficit.
`c2c.mode` is queried only when every GPU reads x1.

`ecc_errors` used to be published as `eccErrors`. That name now means only the
soak family's per-window delta (corrected + uncorrected ECC errors during the
load window), which a segmented soak sums, while this runner's figure is a
lifetime total that must never be summed. A profile still gating host-health on
`eccErrors` gets an authoring-time warning naming `eccUncorrectedLifetime`.

Each is gated at `Equal 0`, so the runner's exit code agrees with the profile it
is written for. The row remapper is gated on its two *actionable* states, a
failed remap and a pending one, and not on the lifetime count: one correctable
remap is the repair mechanism working, and gating on it failed a node forever
under periodic re-verification. `rows_remapped` (`remappedRows`, correctable +
uncorrectable, lifetime) is still reported as evidence, and a profile can bound
it with a `LessThanOrEqual` threshold suited to its part model.

On AMD, `ecc_errors` is the sum of the `ue:` lines in
`ras/<block>_err_count`. amdgpu keeps those counts in memory from driver load
(`amdgpu_ras.c`, `amdgpu_ras_query_error_status`), so they are lifetime only
since the last boot or module reload, unlike NVML's aggregate, which persists.
The record that survives a reboot is the retired-page list below. The files are
created world-readable (`S_IRUGO`), so the unprivileged runner can read them.

AMD parts have no row remapper. The AMD path declares `rows_remapped`,
`remapped_rows_pending` and `remapped_rows_failure` as `n/a`, so those gates are
reported as not evaluated instead of failing every AMD node; the bad-page list
is reported separately as `amdBadPagesReserved`, `amdBadPagesPending` and
`amdBadPagesFailed`.

**Unjudged nodes.** If NVIDIA GPUs are present on the PCI bus
(`nvidia_pci_gpus`) but NVML cannot read them, or the closing NVML sample fails
after the opening one succeeded, the runner exits 3 (Error): the node is unknown,
not healthy. An integrated AMD display GPU (PCI class 0x0300 or 0x0380 with no
RAS block; the same rule fingerprint-probe's `acceleratorCount` uses, from
`zz_runnerlib.go`) is set aside (`amd_integrated_gpus_ignored`) and never stands in for the node's
accelerator, except on a node positively established to have **no NVIDIA
hardware**: every PCI function's vendor read and none is `0x10de`, no `nvidia`
or `nvgpu` module in `/sys/module`, and nvidia-smi absent or seeing no devices.
There the display-class device is the accelerator (an APU such as gfx1151), and
when amdgpu's `ras_enable` parameter is readable and not `0`, its missing `ras/`
is the part having no RAS interface: `eccUncorrectedLifetime` and the row-remap
gates are `n/a`, with `amdRasUnmeasurableReason`. With `ras_enable=0` RAS was
switched off, not absent, so nothing is declared.

**No NVIDIA, no Xid.** On a node established as above, a completed kernel-log
scan with no Xid line reports `xidEvents`, `xidFatalEvents` and `xidPreexisting`
as `n/a` with `xidUnmeasurableReason`, because an Xid is NVIDIA's report and
cannot occur there; the amdgpu counters from the same scan are measured. If any
leg is not established the old measured `0` stands, and a scan that did not run
still omits them.

`edac_ue_delta` is a new **uncorrected host memory** error, the host-RAM twin
of `eccUncorrectedLifetime`'s device-memory judgement. The reading and the keys
come from `edac.go`, shared byte for byte with memory-stress and
memory-retention, so one threshold means the same on all three runners.

EDAC follows the three emission rules strictly. No controller at all (no EDAC
driver, a VM, non-ECC RAM) prints `edacStatus=absent` and **omits** both totals:
an empty EDAC directory cannot tell non-ECC RAM from a driver that is not
loaded, so it is not the `n/a` claim about the hardware, and a profile gating
`edacUeDelta` fails closed there (the runner's own gate neither passes nor fails
the node on it). A controller that cannot be read (`unreadable`), or whose
counters went backwards or changed shape between the two reads (`reset`:
`reset_counters` written, driver reloaded), also leaves both totals **out**.
Controllers that stayed coherent still print their own `edacMc<N>CeDelta` /
`edacMc<N>UeDelta`; slots (`edacMc<N>Dimm<M>…`, `edacMc<N>Csrow<M>…`) are
printed only when they moved. With coherent totals and per-DIMM (`dimm<M>`)
counters, the worst single DIMM is printed too: `dimmUncorrectedDelta`,
`dimmCorrectedPerHour` (over the observation window) and `edacDimms`. Those are
`n/a` only when a readable driver publishes controller totals only, the one
place this runner's EDAC output uses `n/a`, and omitted when the per-DIMM
counters changed shape. They are evidence here; `edacUeDelta` is the gate.

### Gateable, not gated by the runner

**Classified signatures.** `pkg/kernsig` holds the one table of kernel-log
signatures (pattern, class, severity, device), stamped into `zz_kernsig.go`
with the matcher that applies it. Every line gets ONE class: an Xid, else the
first amdgpu row, else the first host row. `xidFatalEvents` counts Xids whose code the
vendor catalog classes as hardware damage (48, 64, 74, 79, 94, 95, 119, 120, 140)
and `amdgpuFatalEvents` counts amdgpu ring timeouts, GPU resets, RAS poison
consumption and uncorrectable errors, bad-page threshold, and SMU failures.
`amdgpuFatalEvents` is gated; `xid_count` already gates every Xid.
`xidCodes`, `amdgpuSignatures` and `kernelFatalDevices` (fatal events by PCI
address, `unattributed` when the line names none) are evidence labels. The amdgpu
strings come from upstream kernel source; a gfx1151 boot and a forced gfx1151 GPU
reset captured from hardware (`testdata/kmsg/gfx1151-*.log`) are checked against
them, and the reset counts as one `gpu_reset` event.

**AMD window.** `amdgpuPageFaultEvents` counts amdgpu VM page-fault lines
(`pkg/kernsig` class `gpu_page_fault`) in the window, zero included. One fault is
an application bug; gate a storm with `LessThanOrEqual`. `amdgpuFenceRingResets`
counts rings whose debugfs `amdgpu_fence_info` `Last reset` fence changed during
the window (`amdgpuFenceRings`, `amdgpuFenceResetRings` are evidence). It needs
debugfs mounted at `<sysfs root>/kernel/debug` and root, and is omitted
otherwise. There is no eviction delta: `amdgpu_evict_vram` and
`amdgpu_evict_gtt` evict memory when read and return a status, not a count, so
this runner never opens them.

`kernelFatalErrors` and `kernelFatalErrorsPreexisting` count kernel log lines
whose class is **fatal**: a fatal Xid or amdgpu class, a GHES record whose
`event severity` is `fatal` or `recoverable`, `Uncorrected error`, an
uncorrected machine check, a fatal AER or SXid report, a critical Xid, or
`Kernel panic`. A corrected event is never counted. They are safe to gate (`kernelFatalErrors Equal 0`), but the runner's
own exit code does not read them, so adding them changed no existing verdict.

They exist because `kernelHwErrors` cannot be gated. It keys on the
`[Hardware Error]` prefix, and on a DGX Spark the GHES driver prints that
prefix on every line of every record, corrected ones included (#538).

### Evidence — reported, not gated

`xidPreexisting`, `kernelHwErrors`, `kernelHwErrorsPreexisting`, `xidLogDropped`,
`eccCorrectedAggregate`, `eccUncorrectedVolatile`, `eccUncorrectedWindow`,
`remappedRowsCorrectable`, `remappedRowsUncorrectable`, `remappedRowsPending`,
`remappedRowsFailure`, `eccMode`,
`retiredPagesSbe`, `retiredPagesDbe`, `retiredPagesTotal`,
`retiredPagesPending`, `pcieReplayTotal`, `pcieAerCorrectable`, `pcieAerNonfatal`,
`pcieAerFatal` (and their `…Total` lifetime forms), `nicCount`, `nicUp`,
`nicLinkDownTotal`, `ethLinkDownTotal`, `ibLinkDownTotal`, `ibPorts`,
`ibPortsActive`, `edacCeDelta` (corrected host memory errors in the window — the
early warning for a DIMM, worth gating in a strict profile), `edacControllers`,
the per-controller and per-slot `edacMc…` deltas, `gpuTempC`, `powerDrawW`, `gpuName`, `devicesVisible` (how many GPUs NVML showed; `gpu_count` before v0.7), `driverVersion`,
`observationWindowS`, `elapsedS`, `nodeReady`, and the probe statuses
`nvmlStatus`, `xidSource`, `aerStatus`, `nicStatus`, `edacStatus`, `pcieReplaySource`.

### NIC and DPU health from the host

All read with the standard library only; anything unreadable is omitted, never
zeroed.

- `nicRxErrors`, `nicTxErrors`, `nicRxCrcErrors`, `nicRxMissedErrors`: window
  deltas of the kernel's generic netdev counters
  (`/sys/class/net/<if>/statistics/`), so mlx5, ionic and any other driver.
- `nicTempC`: hottest `temp*_input` under `/sys/class/net/<if>/device/hwmon/`;
  absent when the driver or firmware registers no hwmon device. `nicDrivers` is
  a label.
- `devlinkReportersUnhealthy`, `devlinkHealthErrors` (window delta),
  `devlinkHealthRecoveries`, `devlinkReporters`, `devlinkUnhealthyReporters`,
  `devlinkStatus`: devlink health reporters over generic netlink
  (`DEVLINK_CMD_HEALTH_REPORTER_GET` dump). `devlinkStatus` is `ok`,
  `unsupported` (refused, no devlink, or another network namespace: use
  `hostNetwork`) or `error`; when it is not `ok` the rest are omitted.
- RDMA `hw_counters`: the mlx5 error counters confirmed in
  `drivers/infiniband/hw/mlx5/counters.c` (`req_cqe_error`, `resp_cqe_error`,
  the remote-access, invalid-request, length, retry-exceeded and
  `implied_nak_seq_err` ones) are gateable `roce_*` deltas. Every OTHER file in
  any `hw_counters` directory, including ionic's whose names the device
  firmware supplies, is reported as the evidence label `rdmaHwCounters`
  (`name=delta` for those that moved), never gated.

Not here: firmware inventory (#834), FEC counters and module DOM (#833), PCIe
link width and port speed (#826). BlueField Arm-side OS, firmware and health
are out of scope: they are visible only from the DPU's own cores or through
vendor tooling, not from a host-side runner.

Evidence metrics are real measurements and are all thresholdable — a stricter
profile can and probably should gate on some of them (see below). They are not
gated *by the image* because where that line falls is policy, and policy belongs
in the `BurnInTest`, not baked into a tag a whole fleet pins.

`nodeReady` is a human-readable `true`/`false` summary of the verdict. It is not
numeric, so do not write a threshold against it.

### Two rules that decide what gets emitted

**1. Never a zero that was not measured.** A counter this runner could not read
is *omitted*, never reported as `0`. `pkg/verdict` fails a threshold whose metric
is missing, so an omission fails closed. A fabricated zero would silently satisfy
acceptance, which is the exact false-negative this project forbids. Concretely:

- a GPU with ECC **disabled** reports `N/A`, so `eccUncorrectedLifetime` is omitted and a
  threshold on it fails — the part has not proven it is error-free, it has
  proven nothing;
- a node-level total is only emitted if **every** GPU answered, because the GPU
  that did not answer is the one most likely to be broken;
- a pod without `hostNetwork` sees only its own veth, so no physical NIC is
  visible and `nicLinkDownEvents`, **`nicCount` and `nicUp`** are omitted rather
  than reported as a confident zero measured from an interface that could never
  fail. `nic_absent_reason` says why and names the fix. This bites hardest on a
  node with InfiniBand: `/sys/class/infiniband` is **not** network-namespaced
  while `/sys/class/net` is, so such a pod discovers every IB port and no
  ethernet at all — measured on a GB10 Spark as `nicCount=0` alongside
  `ibPorts=4` on a node with four RoCE ports up (#277);
- an unresponsive driver (`nvml_status=timeout` — itself a real symptom) leaves
  every NVML counter omitted rather than guessed.

**1b. …but "this part has no such counter" is a third thing, and it is stated.**
Where the driver was *asked* and answered `N/A` **for the counter and for
`ecc.mode.current` itself**, the part has no ECC subsystem at all, and the runner
emits the reserved value `n/a` (`ecc_errors=n/a`, `rows_remapped=n/a`) instead of
staying silent. This is NVIDIA GB10 / DGX Spark: its unified LPDDR5X has on-die
ECC that NVML cannot see, so every ECC and row-remap field reads `[N/A]` on a
perfectly healthy part, and a plain `eccUncorrectedLifetime Equal 0` gate fails the whole
fleet.

A threshold marked `applicability: RequiredIfMeasurable` is then reported as
**not evaluated** — visibly, in the result message and the delivered envelope —
rather than failed. Nothing else relaxes:

- `eccMode` is emitted alongside as the evidence for the claim (`enabled`,
  `disabled`, `unsupported`, or `mixed`);
- ECC **switched off** on a part that has ECC still reports a mode, so its
  counters are *omitted* and the gate still fails. Disabling ECC is not a way to
  skip an ECC gate;
- a missing column, a mix of numbers and `N/A` across the node's GPUs, an absent
  driver or a timeout are all "we could not look", and are still *omitted*;
- omission is still a failure under every applicability. Only an explicit `n/a`
  from the runner can relax anything.

**2. Damage is lifetime, events are windowed.** `eccUncorrectedLifetime` and `remappedRows`
are cumulative properties of the part: a node that took an uncorrected ECC error
last week is not a node that passes acceptance today, so the lifetime figure is
what gates. `xidEvents`, `pcieReplayErrors` and `nicLinkDownEvents` are events,
whose since-boot totals are dominated by history that is not this node's fault (a
switch reboot last month is not a bad NIC) — so the window delta gates and the
lifetime total is emitted beside it as `…Total` / `xidPreexisting` for a profile
that wants to be stricter.

Being explicit about the consequence: on a short passive window, `xidEvents` is
usually 0 even on a node with a damning boot history. **If you want the boot
history held against the node, threshold `xidPreexisting` as well** — the
recommended profile below does.

## Recommended `BurnInTest`

`host-health` has a published default image in `pkg/runnerimages/images.go`, so
`spec.runner.image` is optional for ordinary runs (for `spec.faultWatch`, name
an image with watch mode such as `host-health:v0.12.0-unverified`).

```yaml
apiVersion: burnin.glimmer.ai/v1alpha1
kind: BurnInTest
metadata:
  name: host-health
spec:
  kind: host-health
  scope: Node
  # The observation window. Passive, so a short window is the point.
  durationSeconds: 30
  # /sys/class/net is per-netns: without this the NIC probe sees only the pod's
  # veth and nicLinkDownEvents is omitted (and any threshold on it fails).
  hostNetwork: true
  runner:
    # No image: the operator's default for this kind is the right one, and it
    # moves with each release. Pinning v0.2.0 here — as this example used to —
    # gave a reader a config whose PROSE describes the omit-instead-of-fabricate
    # behaviour while the IMAGE still published a fabricated zero, so the
    # `xidEvents Equal 0` gate below failed OPEN rather than closed.
    # Both of these are for the /dev/kmsg Xid scan and nothing else; see
    # "What the pod needs". Drop them and xidEvents is omitted, not zeroed.
    # On a node running the node agent, mount its socket instead and drop
    # both: see "The kernel log through the node agent".
    privileged: true
    hostPaths:
      - path: /dev/kmsg
        mountPath: /dev/kmsg
        type: CharDevice # readOnly defaults to true
  thresholds:
    - { metric: xidEvents,         comparison: Equal, value: "0" }
    # RequiredIfMeasurable: passes on a GB10, which has no ECC for NVML to read
    # and says so, while still failing an ECC-capable GPU whose counters have
    # moved OR whose ECC has been switched off. Drop the applicability (it
    # defaults to Required) on a fleet where every part has real ECC.
    - metric: eccUncorrectedLifetime
      comparison: Equal
      value: "0"
      applicability: RequiredIfMeasurable
    - metric: remappedRowsFailure
      comparison: Equal
      value: "0"
      applicability: RequiredIfMeasurable
    - metric: remappedRowsPending
      comparison: Equal
      value: "0"
      applicability: RequiredIfMeasurable
    - { metric: pcieReplayErrors,  comparison: Equal, value: "0" }
    - { metric: nicLinkDownEvents, comparison: Equal, value: "0" }
    # Recommended additions. Each one is a real fault that the five above do
    # not cover, and each fails closed if its probe could not run.
    - { metric: xidPreexisting,    comparison: Equal, value: "0" }  # Xids earlier this boot
    - { metric: pcieAerFatal,      comparison: Equal, value: "0" }
    - { metric: pcieAerNonfatal,   comparison: Equal, value: "0" }
    - { metric: retiredPagesTotal, comparison: Equal, value: "0" }  # pre-Ampere parts
```

Run it **last** in a profile, after the load tests: the window then covers the
period in which `gpu-burn` or `thermal-soak` has just stressed the part, and a
Xid or ECC error provoked by that load is still in the log.

## What the pod needs

| Probe | Requirement | If missing |
|-------|-------------|------------|
| PCIe AER | nothing — `/sys` is already mounted read-only in any container | `aer_status=absent` |
| NIC link state | `hostNetwork: true` | `nic_status=absent` + `nic_absent_reason`; `nicCount`, `nicUp` and `nicLinkDownEvents` omitted |
| NVML | NVIDIA Container Toolkit; the image requests `NVIDIA_DRIVER_CAPABILITIES=utility` | `nvml_status=absent`, all NVML counters omitted |
| Xid scan | the node agent's socket ([below](#the-kernel-log-through-the-node-agent), no privilege), or a readable `/dev/kmsg` mounted with `spec.runner.hostPaths` | `xid_source=none`, `xidEvents` omitted (never a false zero); with the agent's socket mounted and its answer unusable, Error |
| NVMe SMART log | the node agent's socket ([below](#the-nvme-smart-log-through-the-node-agent), no privilege), or `CAP_SYS_ADMIN` and `/dev/nvmeN` in the container: `privileged: true` + `runAsUser: 0` (no narrower grant exists; `capabilities` admits only `SYSLOG`) | `nvmeSmartDrives` below the controller count, and `nvmeCriticalWarning`, `nvmeMediaErrorsDelta` and `nvmeMediaErrors` omitted; `nvmeTempC` falls back to the unprivileged hwmon reading; with the agent's socket mounted and its answer unusable, Error |

### The kernel log through the node agent

When the [node agent](../../docs/node-agent.md) runs on the node, the runner
does not need `privileged: true` or `runAsUser: 0` for the kernel log. It asks
the agent, which holds the `/dev/kmsg` grant, over the agent's socket. Mount
the socket's directory and give the runner the socket's group (the agent's
`--socket-gid`, `2001` by default):

```yaml
  runner:
    hostPaths:
      - path: /run/glimmer-burnin
        mountPath: /run/glimmer-burnin
        type: Directory # readOnly defaults to true
    supplementalGroups: [2001]
```

The agent drains `/dev/kmsg` afresh for each request (`GET /v1/kmsg`) and
returns every record verbatim, at every level. The runner makes the same two
reads it makes of `/dev/kmsg` itself: the first is pre-existing, the second,
for records after the first, is the window. The same matcher classifies them,
so every kernel-log counter (Xid, MCE, EDAC, AER, amdgpu, GHES) means what it
means on the direct path. `xid_source` is `agent`.

**The socket decides, and there is no fallback.** With anything at
`BURNIN_NODE_AGENT_SOCKET` (default `/run/glimmer-burnin/agent.sock`), the
agent is the only kernel-log source. If the agent cannot be reached, answers
with an error or in another schema, or answers with a gap (the kernel
overwrote records before they were read, or the log went backwards across a
reboot), the kernel-log counters are omitted, `xid_source_detail` says why,
and the run is **Error**: the node is unjudged. It is not re-read through a
narrower source the container happens to see. A measured fault elsewhere
still fails the node. With nothing at that path, the direct sources below are
tried as before.

### The NVMe SMART log through the node agent

The same socket serves each NVMe controller's SMART log, so a runner given the
socket needs neither `privileged: true` nor `runAsUser: 0` for it either.
Controllers are still found in `/sys/class/nvme`, which needs no privilege. For
each one the runner asks the agent (`GET /v1/nvme/smart?controller=nvmeN`),
which issues the admin ioctl with its own `CAP_SYS_ADMIN` and returns the raw
512-byte page. The runner decodes it with the decoder below, so every NVMe key
means what it means on the direct path.

**The same rule: the socket decides, and there is no fallback.** With anything
at `BURNIN_NODE_AGENT_SOCKET`, the agent is the only SMART source. If it cannot
be reached, answers with an error (an agent that lacks the grant itself, or
one too old to serve the endpoint, answers this way), answers in another
schema, or answers with a page that is not 512 bytes, that controller is
unread: the node-wide NVMe keys are omitted, never zero, and the run is
**Error**. The runner's own ioctl is not tried. A node with no NVMe controller
asks the agent nothing and declares `n/a` as before.

**NVMe.** The reader (`nvme.go`, `nvme_linux.go`) is disk-io's, copied byte for
byte and held identical by `runners/sharedsource_test.go`, so the names mean
the same on both runners. The log is read at both ends of the observation
window with the admin passthrough ioctl — no nvme-cli, which is GPL — and the
composite temperature is converted from the Kelvin the log carries. A
controller that cannot be read makes the node-wide keys **absent**, never
zero, so one dead drive cannot hide behind a clean one. Only a node that
positively has no NVMe controller — none in `/sys/class/nvme` and no PCI
function of class `0x0108xx` — declares the two gated keys `n/a`, and nothing
privileged is attempted there. `nvmeMediaErrors` (lifetime) and `nvmeTempC`
are evidence; `nvmeTempC` is not gated by the runner.

A source that is readable at start and then fails **mid-run** is treated the same
way. `xidEvents` is a difference between two samples, so it is emitted only when
**both** were taken: if the opening scan failed the source was never positioned
and the "window" would be the node's whole log, and if the closing scan failed
the window was never read at all. Either way the counter is **omitted** and
`xid_log_dropped=1` records that something went wrong. Omission fails closed
upstream — a profile gating `xidEvents` fails the node rather than certifying it.

It is deliberately not the `n/a` sentinel: `n/a` declares that the *hardware*
cannot produce the value, and this is a statement about the *probe*.

**The Xid scan is the awkward one.** `/dev/kmsg` is not in a container's default
`/dev`, and reading it needs `CAP_SYSLOG` (or root) on any host with
`kernel.dmesg_restrict=1`, which is the default on most distributions. The image
runs as `USER 65532:65532` — least privilege by default, and it degrades cleanly
rather than demanding root of every node.

**Mount it.** `spec.runner.hostPaths` is the supported way, and it is what
`config/samples/node-acceptance.yaml` does:

```yaml
  runner:
    # The mount supplies the device node; privileged supplies CAP_SYSLOG to the
    # PROCESS; and runAsUser: 0 is what lets that capability survive into the
    # effective set — privileged alone does NOT supply CAP_SYSLOG to a non-root
    # process (Linux drops the effective capability set on switching away from
    # root), and this image declares USER 65532:65532. Both fields are needed
    # together; see "xid_source=none with the mount correct" below for the
    # measurement. On a host with dmesg_restrict=0 and a world-readable
    # /dev/kmsg the mount alone is enough, even as uid 65532.
    privileged: true
    runAsUser: 0
    hostPaths:
      - path: /dev/kmsg
        mountPath: /dev/kmsg
        # readOnly defaults to true, which is right here: this runner only ever
        # reads the ring buffer.
        type: CharDevice
```

Do not rely on `privileged: true` alone to supply the device node. It is
documented as giving the container the host's `/dev`, but that was measured to be
unreliable on this project's own nodes — a privileged pod on these hosts is
missing device nodes the host has (see the `uverbs*` case in
[`../ib-write-bw/README.md`](../ib-write-bw/README.md#pod-requirements)). Name
the path and the kubelet mounts the path.

A text kernel log works too: mount it with `hostPaths` and point the runner at it
with `BURNIN_KERN_LOG_PATHS` — but note the mode. Debian ships
`/var/log/kern.log` as `-rw-r----- syslog:adm`, which **this image's uid cannot
read either**, so mounting it changes nothing on its own.

### `xid_source=none` with the mount correct

This image runs as uid **65532** by design (least privilege: the sysfs probes
need nothing more). Reading `/dev/kmsg` needs **`CAP_SYSLOG`** on any host with
`kernel.dmesg_restrict=1`, which is the default on Ubuntu and Debian — that is
issue #134. `runAsUser: 0` alone does not supply it: an unprivileged
container's default capability set excludes `CAP_SYSLOG` regardless of which
uid the process runs as (root inside a container is not the same as root on
the host), so `spec.runner` needs to say so explicitly. `privileged: true`
alone does not supply it either — Linux drops a process's effective capability
set when it switches away from root, so a privileged container running as a
non-root uid holds no `CAP_SYSLOG` at all. The combination that LOOKS
sufficient rarely is; the two configurations below are the ones actually
measured to work, on real GB10 hardware.

The runner now says so rather than leaving you to guess — `xid_source=none` is
accompanied by `xid_source_detail` naming each path it tried, whether the path
was absent or unreadable, and the remedy.

Two configurations work:

```yaml
# 1. Run as root: `privileged` supplies the capability to the process, and
# `runAsUser: 0` is what lets it survive into the effective set — dropping
# either one silently loses it. Measured on GB10: `runAsUser: 0` alone (no
# `privileged`) still reads EPERM, because the operator's own hostPath mount
# grants no device-cgroup rule either (#302) — this is the one combination
# that clears BOTH gates at once.
spec:
  runner:
    privileged: true
    runAsUser: 0
    hostPaths:
      - path: /dev/kmsg
        mountPath: /dev/kmsg
        type: CharDevice
```

```yaml
# 2. No privilege at all: mount a log this uid can read, and name it.
spec:
  runner:
    env:
      - name: BURNIN_KERN_LOG_PATHS
        value: /var/log/burnin/kern.log
    hostPaths:
      - path: /var/log/burnin/kern.log   # world-readable copy, e.g. via logrotate
        mountPath: /var/log/burnin/kern.log
        type: File
```

Prefer the second where a site can arrange it: it needs no capability, no root,
and no privileged container, and it is the configuration a hardened node will
still permit.

**The least-privilege `/dev/kmsg` recipe, and where it works.**
`spec.runner.capabilities` adds Linux capabilities to the runner container
without making it privileged. `SYSLOG` is the only value it accepts — by
decision (#302), not as a first entry in a list to grow: the CRD refuses any
other value at apply time, and `burnin run` refuses it before starting a
container. It must be paired with `runAsUser: 0`; both dispatchers refuse it
otherwise.

```yaml
# 3. Least privilege: uid 0 + CAP_SYSLOG + the device node, no privileged.
#    Works under `burnin run` on a bare host. NOT in-cluster today — see below.
spec:
  runner:
    runAsUser: 0
    capabilities: [SYSLOG]
    hostPaths:
      - path: /dev/kmsg
        mountPath: /dev/kmsg
        type: CharDevice
```

Under `burnin run`, `type: CharDevice` becomes `docker run --device`, which
grants the device cgroup, and this is the three-part combination #134's truth
table measured as sufficient under `docker run`. **In-cluster it is not
enough**, measured on GB10 in #302: the pod's securityContext does carry
`CAP_SYSLOG` (CapEff bit 34 set, `klogctl` works), but a Kubernetes hostPath
volume adds no device-cgroup rule, runc's default allowlist does not include
`/dev/kmsg` (`1:11`), and the open still fails `EPERM`. In-cluster, use
configuration 1 or 2 until the operator has a way to grant a single device.

**Without the mount the runner degrades honestly, and that is the whole point.**
It reports `xid_source=none` and **omits** `xidEvents` rather than printing a
`0` it never measured. `pkg/verdict` fails a threshold whose metric is missing,
so a profile that gates `xidEvents Equal 0` on an unmounted node **fails the
node** — it does not pass it. The cost of forgetting the mount is a node
condemned for a measurement nobody took; the cost of the alternative would be a
fleet certified clean by a fabricated zero, and only one of those two is
recoverable.

## Duration

`BURNIN_DURATION_SECONDS` (set by the reconciler) is honoured as the
**observation window** — the interval over which the event counters are
differenced. It is treated as an upper bound the caller asked for, never a floor,
and is clamped to **30 s**: the reconciler defaults an unset duration to 600 s,
and a passive counter read has no business occupying ten minutes of a node's
burn-in. Unset or zero gives a 15 s window.

The runner also enforces its own 55 s deadline and an 8 s timeout per external
probe, so a wedged `nvidia-smi` (a GPU that has fallen off the bus does exactly
that) cannot let the pod be killed at its `activeDeadlineSeconds` — which would
destroy the evidence and be reported as an infrastructure Error.

`BURNIN_ATTEMPT` is ignored; nothing in this runner is seeded or stateful.

## Environment

| Variable | Default | Purpose |
|----------|---------|---------|
| `BURNIN_DURATION_SECONDS` | 15 (max 30) | observation window |
| `BURNIN_NODE_AGENT_SOCKET` | `/run/glimmer-burnin/agent.sock` | the node agent's socket; when anything is there, the kernel log is read through the agent only ([details](#the-kernel-log-through-the-node-agent)) |
| `BURNIN_KMSG_PATH` | `/dev/kmsg` | kernel log device, or a captured log to scan |
| `BURNIN_KERN_LOG_PATHS` | `/var/log/kern.log:/var/log/messages:/var/log/syslog` | text kernel-log fallback, first readable wins |
| `BURNIN_SYSFS_ROOT` | `/sys` | sysfs root (relocatable for testing) |
| `BURNIN_CMDLINE_PATH` | `/proc/cmdline` | kernel command line; `pci=noaer` makes `pcieAerFatal` `n/a` |
| `BURNIN_NVIDIA_SMI` | `nvidia-smi` | path to `nvidia-smi` |
| `BURNIN_ACCELERATOR_MODES` | *(whole-device defaults)* | accelerator modes accepted — set by the operator from the profile's `spec.acceleratorModes`; see [Accelerator modes](#accelerator-modes) |

## Accelerator modes

MIG, vGPU, confidential computing (CC) and AMD compute/memory partitions change
what every other runner measures without changing the hardware. This runner
records the mode and **refuses to certify** a node in a mode the profile did not
declare: the run becomes an `Error` (exit 3), never a pass and never a skip. A
measured fault still wins — a node with an uncorrected ECC error is `Fail` in
any mode.

| Dimension | Runner key → canonical | Read from | Values | Accepted by default |
|---|---|---|---|---|
| `mig` | `mig_mode` → `migMode` | `nvidia-smi --query-gpu=mig.mode.current` | `enabled`, `disabled` (`unsupported` is judged as `disabled`) | `disabled` |
| `cc` | `cc_mode` → `ccMode` | `nvidia-smi conf-compute -f` | `on`, `off`, `devtools` | `off` |
| `virtualization` | `virtualization_mode` → `virtualizationMode` | `nvidia-smi --query-gpu=virtualization_mode` | `none`, `passthrough`, `vgpu`, `hostvgpu`, `hostvsga` | `none`, `passthrough` |
| `computePartition` | `compute_partition` → `computePartition` | `/sys/class/drm/card*/device/current_compute_partition` | `spx`, `dpx`, `tpx`, `qpx`, `cpx` | `spx` |
| `memoryPartition` | `memory_partition` → `memoryPartition` | `/sys/class/drm/card*/device/current_memory_partition` | `nps1`, `nps2`, `nps3`, `nps4`, `nps6`, `nps8` | `nps1` |

A node whose devices disagree prints every value joined by `+`
(`disabled+enabled`); every one of them must be declared. On a refusal `accelerator_modes_undeclared` (→
`acceleratorModesUndeclared`) lists them as `dimension:value`.

Declare a partitioned fleet in the **profile**. The operator renders the
declaration into this variable for every host-health test, and it refuses
the same nodes at start from their NodeFingerprint, before anything is
cordoned:

```yaml
spec:
  acceleratorModes:
    mig: [enabled]
    computePartition: [cpx, spx]
```

On bare metal, or when running the image by hand, set the variable directly.
The syntax is `mig=enabled,computePartition=cpx|spx`. Each listed dimension
**replaces** its default, `any` accepts every value, and a typo is an `Error`.
A test that sets the variable in-cluster must say exactly what the profile
says, or the plan is refused.

A mode that could not be read (an older driver, a part with no partition files)
is **omitted and refuses nothing** — absence is not a declaration either way.
All five are labels registered as `Evidence`: gate on them through
`BURNIN_ACCELERATOR_MODES`, not a threshold. Which kinds can measure in which
mode is in [`docs/dev/accelerator-modes.md`](../../docs/dev/accelerator-modes.md).

## Example output

A healthy GB10 / DGX Spark. Note `ecc_errors=n/a` and `rows_remapped=n/a`: this
part has no ECC subsystem for NVML to read (`ecc_mode=unsupported`), so the
runner declares those counters unmeasurable rather than inventing a zero — and
the ECC family of evidence metrics is absent for the same reason. On an
ECC-capable GPU those lines carry real numbers, and `ecc_corrected_aggregate`,
`remapped_rows_correctable`, `retired_pages_total` and friends appear alongside.

```
host_health_stage=start
host_health_version=1
observation_window_s=30
host_health_stage=kernlog-baseline
host_health_stage=probe-first
host_health_stage=observation-window
host_health_stage=probe-second
host_health_stage=kernlog-collect
host_health_stage=emit
host_health_stage=done
xid_source=kmsg
xid_count=0
xid_preexisting=0
kernel_hw_errors=0
kernel_hw_errors_preexisting=0
nvml_status=ok
gpu_name=NVIDIA GB10
driver_version=580.82.09
gpu_count=1   # captured before v0.7; the runner now prints devices_visible
ecc_mode=unsupported
ecc_errors=n/a
rows_remapped=n/a
pcie_replay_total=0
gpu_temp_c=41
power_draw_w=38.2
aer_status=ok
pcie_aer_devices=1
pcie_aer_correctable_total=0
pcie_aer_fatal_total=0
pcie_aer_correctable=0
pcie_aer_fatal=0
nic_status=ok
nic_count=1
nic_up=1
ib_ports=1
ib_ports_active=1
eth_link_down_total=0
ib_link_down_total=0
nic_link_down_total=0
nic_link_down=0
pcie_replay_count=0
pcie_replay_source=nvml
elapsed_s=30.2
node_ready=true
HOST_HEALTH_OK
```

`host_health_stage` appears once per stage and is the only line written as the
run proceeds; everything else is buffered and printed in one block at the end.
The parser is last-occurrence-wins, so the value the operator stores is the
**furthest stage reached** — always `done` on a run that finished, and something
else only when the runner did not finish. See *When the runner dies* below.

## When the runner dies

A crashed runner used to leave nothing at all. Every metric was buffered until
the end, so a process brought down mid-run printed no metrics, no verdict line,
and nothing naming the probe it was inside — which is why issue #112 (a
`host-health` test that settled `Skipped` on a real node) could never be
diagnosed. Two mechanisms cover the two ways it can die:

| How it died | What you get |
|---|---|
| **panic** | exit **3**, the evidence gathered so far, `host_health_panic=<one-line summary>`, the stack, and a final `HOST_HEALTH_ERROR:` line naming the stage |
| **runtime fatal error** (out of memory, concurrent map write, stack exhaustion) — unrecoverable, exits **2** | every `host_health_stage=` line up to the stage it died in |
| **SIGKILL** (kernel OOM killer, eviction) — exit **137** | the same breadcrumbs |

A panic is recovered so the runner can report it in its own contract: exit 3 is
`Error`, the node is **unjudged**, and the operator retries it under
`retryOnErrorLimit`. The other two cannot be intercepted by any Go program, so
the only thing that survives them is output already on the wire — which is the
whole reason the stage marker is streamed rather than buffered.

Note the second row is the shape that caused #112. A runtime fatal error exits
2, the skip code, and a runner that skips normally prints no metrics either — so
the crash was perfectly camouflaged as "this test does not apply to this node".
`pkg/runner` now refuses to read an exit 2 as a skip unless the runner also
prints a `_SKIP` declaration, and this runner deliberately prints none.

The other half of #112 was the mechanism. Both kernel-log sources used to read
their whole scan into a slice before counting it, so peak memory tracked the
size of the host's log — on the text path, the entire unread tail of
`/var/log/syslog`, bounded by nothing. Both stream now, and
`TestFileSourceScanRetainsNothing` holds them to it.

## Source layout

The Go source lives in the repository's **root module** (`package main` in this
directory), so `make lint`, `go build ./...`, `go vet ./...` and `go test ./...`
cover it like any other package. `metricnames_test.go` runs the real runner's
real output through `pkg/runner` and `pkg/contract` and asserts that every key
it prints normalises to a legal, non-colliding canonical metric name — the seam
between runner and operator is checked by CI rather than by hope.

The non-test sources import **only the standard library**. The publish workflow
builds with `context: runners/<name>`, which cannot see the repository's
`go.mod`, so the image build synthesises a throwaway module; `GOPROXY=off`
turns any future non-stdlib import into a loud build failure rather than a
silent dependency.

## Build

```sh
docker build -t glimmer-burnin-host-health:dev runners/host-health
```

Build args: `GO_IMAGE` (default `golang:1.26.12`, digest-pinned), `BASE_IMAGE`
(default `gcr.io/distroless/cc-debian13`, digest-pinned).

The binary is pure Go with `CGO_ENABLED=0`, cross-compiled from
`$BUILDPLATFORM`, so **both** `linux/amd64` and `linux/arm64` build natively on
whichever runner CI is on — no QEMU on either platform, unlike the compute-smoke
runner. The image is published as a manifest list covering both. This runner
compiles no device code, so it has no GPU-architecture axis at all.

The build **fails** unless the binary is statically linked and neither its `ldd`
output nor its own bytes mention `libcuda*`, `libcudart*` or `libnv*`. Scanning
the binary itself is what would catch a `dlopen()` added later: a runtime
`dlopen` leaves the soname in the binary as a string while leaving `ldd` clean.

Local run against a fake node (no container needed):

```sh
go build -o /tmp/host-health ./runners/host-health
BURNIN_SYSFS_ROOT=/tmp/fake-sys BURNIN_KMSG_PATH=/tmp/fake-kmsg \
BURNIN_NVIDIA_SMI=/tmp/fake-nvidia-smi BURNIN_DURATION_SECONDS=1 /tmp/host-health
```

## Publishing

Published, with a `defaults` entry in `pkg/runnerimages/images.go`, so
`spec.runner.image` is optional. Per the project's rules an entry is added only
once the image has been built, verified on real hardware, and published by the
manual `publish-runner` workflow — a speculative entry would turn into an
`ImagePullBackOff` reported per node as an infrastructure Error.

## Licensing

Every component is on the project's permissive allowlist.

| Component | License | How it is consumed |
|-----------|---------|--------------------|
| This runner's source | Apache-2.0 | compiled into the image |
| Go standard library / toolchain | BSD-3-Clause | compiled into the binary; it is the **only** dependency |
| `gcr.io/distroless/cc-debian13` | Apache-2.0 (the distroless project) | unmodified base image |
| `nvidia-smi`, `libnvidia-ml.so.1` | NVIDIA proprietary | **never in the image** — injected at runtime from the host driver by the NVIDIA Container Toolkit, and executed as a subprocess, never linked |

No GPL/AGPL/LGPL/SSPL/MPL component is added by this runner. The binary is
statically linked with CGO disabled, so it links **nothing** from the base image
— the Debian packages the base carries (glibc and friends) are present only so
that the injected, dynamically linked `nvidia-smi` has a loader and a libc to
run against. A deployment that does not want the NVML probe can build with
`BASE_IMAGE=gcr.io/distroless/static-debian13` and carry none of them.

Deliberately **not** used here: `dmidecode`, `edac-utils`, `ipmitool`,
`smartmontools`, `lshw` and `hwinfo` are all GPL and would make the image
unpublishable. Everything above is read straight from sysfs, `/dev/kmsg` and
`nvidia-smi` instead, which is why this runner ships no third-party binary at
all.

## Still unverified

- **Watch mode on hardware.** The pinned `v0.7.2` image is built, published,
  and GB10-verified for ordinary runs, while the run-scoped `faultWatch` mode
  (`v0.12.0-unverified`) has not yet completed a watched run on hardware.
- **`nvidia-smi` field names across driver generations.** The per-field
  fallback exists because `--query-gpu` field support varies across driver
  generations (one rejected name costs one metric, not the whole probe), and
  only GB10 and RTX PRO 6000 drivers have been observed so far.
- **`/dev/kmsg` against real hardware faults.** The read path is unit-tested
  and exercised in privileged pods, but real Xid and amdgpu fault lines on live
  hardware are tracked in #418 and #665.

## Fabric error counters, and the one that lies

`/sys/class/infiniband/*/ports/*/counters/` and `hw_counters/` carry the error
counters that predict a link failure long before bandwidth moves. This runner
reads fourteen of them and emits the **delta over the observation window** —
the since-boot total counts errors from a cable somebody already replaced, so
gating on it condemns a node for its history rather than its present.

### A saturated counter reads as a clean link

The IB-spec PMA counters **do not wrap**. They pin at their maximum and stay
there until something resets them:

| counter | width | pegs at |
|---|---|---|
| `local_link_integrity_errors` | 4-bit | **15** |
| `excessive_buffer_overrun_errors` | 4-bit | **15** |
| `link_error_recovery` | 8-bit | 255 |
| `symbol_error`, `port_rcv_errors`, … | 16-bit | 65535 |

A port that has been throwing symbol errors for a month therefore sits at 65535
forever, the delta across a burn-in window is **zero**, and the link reads as
clean. The 4-bit ones peg almost immediately.

So a counter observed at its ceiling is **not a measurement**. It is omitted —
the same rule the ECC probe applies — and reported instead through
`fabricCountersSaturated`, which is the gate:

```yaml
- { metric: fabricCountersSaturated, comparison: Equal, value: "0" }
```

`fabricSaturatedCounters` names them, so a reader knows whether the link is
throwing symbol errors or dropping subnet-management packets.

### Absent is not clean

`/sys/class/infiniband` may be invisible inside the pod depending on the RDMA
namespace mode. That reports `fabricCounterStatus=absent` and emits **no**
counter at all, so a threshold on one fails closed rather than certifying a
fabric nobody looked at.

## Shared kernel-log matcher

The `/dev/kmsg` reader, the window and resume mechanics and the classifier live
in `internal/kernsigstamp/matcher.go.src`; the signatures (NVIDIA Xid and SXid,
amdgpu, PCIe AER, GHES, MCE, EDAC, NIC and NVMe health, kernel distress) are
`pkg/kernsig`. `go run ./hack/kernsigstamp` writes both into `zz_kernsig.go` of
every Go runner that watches the kernel log, and the table into the soak
family's `kmsg/kernsig_table.h`. This probe adds the host table's per-class
windowed counters `kmsg_*_events` and `kmsg_event_detail` to what it already
emitted. The fixtures in `testdata/kmsg`, with `classes.tsv` (one class per
record) and `expected.tsv` (the counters that follow), are the contract both
the Go matcher and the C++ soak watch are asserted against.

## Run-scoped watch (`BURNIN_FAULT_WATCH=1`)

The ordinary run samples twice, 15 to 30 seconds apart, usually first in a
profile and on an idle node, so a fault during a LATER test only ever shows up
as `*_preexisting` on the next run. A profile's `spec.faultWatch` asks the
operator to run this same image in watch mode on every target node for the
whole run instead. It names a BurnInTest of kind `host-health`, and only that:
there is no inline form, because a second copy of the BurnInTest schema inside
the profile CRD would push it past the client-side-apply size limit, and the
watcher's spec is then one reviewed, pinned object like every other test.

```yaml
apiVersion: burnin.glimmer.ai/v1alpha1
kind: BurnInTest
metadata:
  name: fault-watch
spec:
  kind: host-health
  runner:
    # The default image has no watch mode, and a required watch on it is refused.
    image: ghcr.io/baldwinspc/glimmer-burnin-host-health:v0.12.0-unverified@sha256:7bd94843984068d2214c3a668a65461df2e0574822215400e59e87f3a12f2fdf
    privileged: true
    runAsUser: 0
    hostPaths: [{path: /dev/kmsg, mountPath: /dev/kmsg, type: CharDevice}]
  hostNetwork: true
  thresholds:
    - {metric: xidEvents, comparison: Equal, value: "0"}
    - {metric: kernelFatalErrors, comparison: Equal, value: "0"}
---
# in the BurnInProfile
spec:
  faultWatch:
    testRef: fault-watch
    # required: true (the default) lets a fault, or a watch that could not
    # cover the run, decide the run's verdict like any required test.
```

In watch mode the runner opens the kernel log once, takes its first counter
sample, and then keeps going until it is stopped: it drains the log every two
seconds and re-reads the AER, NIC/InfiniBand, AMD RAS, EDAC and NVML counters every
`BURNIN_FAULT_WATCH_INTERVAL_SECONDS` (15). Every counter keeps its ordinary
name and meaning, windowed over the whole watch, and the gate is the same.

Two things are new:

- **Events with times.** Every kernel-log match, and every movement of an AER,
  NIC link-down, AMD RAS or EDAC controller counter between two reads, is kept
  as an event (an EDAC one names the controller and the slots that moved, with
  their labels) with
  the time it happened: the kernel's own timestamp mapped onto the wall clock
  through `/proc/uptime` for a `/dev/kmsg` record, the read time otherwise (the
  event's `source` says which). The operator attributes each to the test that
  was running on the node at that moment and stores the list as the
  `fault-events.json` artifact of the node's `fault-watch` result.

  Every event's `severity` is one of `pkg/kernsig`'s three words, `info`,
  `warn` or `fatal`, whether it came from the kernel log or a counter. A
  counter takes the severity of the kernsig row for the same fault, so the two
  sightings of one fault read alike:

  | counter | severity | same fault in the kernel log |
  |---|---|---|
  | `pcie_aer_correctable` | `info` | `aer_corrected` |
  | `pcie_aer_nonfatal` | `warn` | `aer_uncorrected` |
  | `pcie_aer_fatal` | `fatal` | `aer_uncorrected_fatal` |
  | `amdgpu_ras_corrected` | `info` | (a repair that worked) |
  | `amdgpu_ras_uncorrected` | `fatal` | `ras_uncorrectable` |
  | `edac_mc<N>_ce` | `info` | `edac_ce` |
  | `edac_mc<N>_ue` | `warn` | `edac_ue` |
  | `nic_link_down` | `warn` | (no row; a flap is worth a look) |

  Corrected, uncorrected and link-down are what the counter names already say,
  so they are not a second severity scale. Severity is a label for the timeline
  and never gates; the counters are what thresholds judge.
- **`BURNIN_FAULT_WATCH_SINCE`.** The run starts before this pod does. A kernel
  record stamped at or after this time is counted in the window rather than as
  pre-existing, so the first test's faults are not lost in the gap. Without a
  readable `/proc/uptime` the ring cannot be split, and the block says so by
  omitting `fault_watch_since_unix`.

The report format — self-contained blocks, read from the last one, with
heartbeats between — is specified in `pkg/runner/faultwatch.go`. An image built
before this mode ignores `BURNIN_FAULT_WATCH`, runs its ordinary sample and
exits; the operator records that node as **not watched** (Error), never as
clean. The published pin does not include this mode until host-health is
republished and re-verified from this source.
