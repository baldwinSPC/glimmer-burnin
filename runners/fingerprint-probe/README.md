# fingerprint-probe

What the hardware says about itself: PCI vendor and device IDs, read from a
read-only sysfs mount.

Every other way this operator learns a node's identity depends on **something
else having described it**. `NodeFingerprint` derives a vendor from the DNS
domain of labels a device plugin wrote, and falls back to the domain of the
node's extended resources. Both are good, and both are silent on a node where
the plugin never came up, NFD was never installed, or the labels are wrong —
where the node simply looks like it has no accelerator at all.

PCI IDs are reported by the device, over a bus, with no software having chosen
to describe it. That is what this runner reads.

## It reports; it does not judge

There is no exit 1, and no skip. The runner passes when it could look and errors
when it could not — a missing mount is not evidence that the probe does not
apply, since every node has a PCI bus — and a verdict — if a profile wants one — comes from a threshold.

That distinction decides what may be gated:

- **`acceleratorCount` may be.** A node that should hold eight cards and reports
  seven has lost one, and that is a hardware fault.
- **The identity strings may not.** `acceleratorVendors Equal nvidia` fails an
  AMD node for being AMD and reads as a hardware verdict.
  `pkg/verdict.ValidateThresholds` reports it at authoring time, because
  `pkg/contract` marks them `ThresholdUse: Evidence`. Fleet-composition rules
  belong in `spec.target.nodeSelector`, where they are targeting rather than
  accusation.

## Contract

```
exit 0                                     the hardware was read
exit 3  FINGERPRINT_PROBE_ERROR: <reason>  the sysfs mount, or the PCI bus under it, is unreadable
```

**Burst-only.** It reads sysfs once; it ignores `BURNIN_DURATION_SECONDS`
because there is nothing to hold a node for. Pair it with a soak kind in a
profile when you want both.

### Metrics

| Metric | Meaning |
|---|---|
| `acceleratorCount` | how many accelerators the PCI bus reports — **always emitted, including zero** |
| `hcaCount` | RDMA adapters on the PCI bus (class `0x0207`, or `0x0200` from Mellanox/NVIDIA), counted whether or not a driver bound — **always emitted, including zero** |
| `driverBoundDeviceCount` | devices bound to the nvidia/amdgpu drivers, from the driver's own list — **evidence**: NVSwitches bind too, so it may exceed `acceleratorCount` |
| `pciAddresses` | slots, in slot order — what an engineer walking to the rack needs |
| `pciVendorIds`, `pciDeviceIds` | as the devices report them |
| `acceleratorVendors` | distinct vendors, resolved where a name is known |
| `acceleratorModels`, `acceleratorArchTargets` | what the [hardware catalog](../../docs/hardware-catalog.md) says each device is, in slot order; `unknown` for an ID the catalog does not hold, never a guess. Read from `zz_hwcatalog.go`, a generated copy (`go run ./hack/hwcatalogstamp`) |
| `acceleratorDrivers` | bound kernel modules — **omitted when nothing is bound** |
| `cpuCount` | CPUs the host lists as present |
| `performanceCoreCount` | CPUs in the highest `cpu_capacity` class; `n/a` on a part with no capacity classes |
| `memoryTotalGB` | memory the kernel manages, summed over NUMA nodes, decimal GB |
| `nvmeCount`, `nvmeTotalCapacityGB` | NVMe controllers and the total size of their namespaces |
| `nvmeModels`, `nvmePciAddresses` | model strings and slot addresses, in controller order |
| `acceleratorComputePartitions`, `acceleratorMemoryPartitions` | each accelerator's AMD compute (`spx`…`cpx`) and memory (`nps1`…`nps8`) partition mode from `current_*_partition`, aligned with `pciAddresses`; `none` for a part with no such file, `unknown` if unreadable — **omitted when no part has one** |
| `acceleratorVirtualFunctions` | accelerators that are SR-IOV virtual functions (a `physfn` link) |
| `acceleratorSriovVfsEnabled` | total `sriov_numvfs` across the accelerators — non-zero on a vGPU or MxGPU host |

The mode fields record; they do not judge. NVIDIA's MIG, CC and vGPU modes are
not visible in sysfs and are read by `host-health`, which also refuses a mode
the profile did not declare — see
[`docs/dev/accelerator-modes.md`](../../docs/dev/accelerator-modes.md).

Platform conformance (#728, #729) adds the settings a fleet is meant to share.
The runner holds **no expectation**: it reports, and the value that is right for
a platform is a profile threshold. Anything it could not read is `n/a` (so a
default-`Required` gate fails closed), never `0`.

| Metric | Meaning |
|---|---|
| `cpuOnlineCount`, `cpuOfflineCount` | CPUs online, and present minus online |
| `cpuSocketCount` | distinct `physical_package_id` |
| `smtActive` | 1 or 0 (`cpu/smt/active`) |
| `cpuMicrocodeMin`, `cpuMicrocodeDistinct` | lowest microcode revision (decimal; the hex is `cpuMicrocode`) and how many differ; x86 only |
| `cpuGovernorsDistinct`, `cpuPerformanceGovernorCount` | cpufreq governors across CPUs |
| `cpuBoostEnabled` | turbo/boost on (1) or off (0) |
| `numaNodeCount`, `numaNodeCpusMin`, `acceleratorsNumaUnbound` | NUMA layout; accelerators with `numa_node -1` on a multi-node host |
| `kernelTaintMask`, `kernelTaintFaultBits` | `/proc/sys/kernel/tainted`; the second keeps only machine check, bad page, oops and soft lockup, so `Equal 0` is a sound gate on a GPU host that is tainted by design |
| `hugepagesTotal`, `hugepagesFree`, `hugepagesReservedGB` | default-size hugepages from `/proc/meminfo` |
| `clockSynchronized`, `clockOffsetAbsUs` | adjtimex (read-only) sync state and absolute offset; `n/a` off Linux |
| `cmdlineMitigationsOff`, `cmdlineIsolcpus`, `cmdlineHugepagesSet`, `cmdlineIommuOn` | 1/0 for those `/proc/cmdline` parameters (the issue names none; these are a choice); the line and its digest are `cmdline`, `cmdlineDigest` (Evidence) |
| `dimmCount`, `dimmSlotCount`, `dimmTotalGB`, `dimmsBelowRatedSpeed` | SMBIOS type 17: modules installed, sockets, their summed size, modules whose configured speed is below rated |

Strings (`cpuModel`, `cpuStepping`, `cpuGovernors`, `kernelTaintFlags`,
`transparentHugepages`, `dimmManufacturers`, `dimmPartNumbers`,
`dimmConfiguredSpeeds`, `dimmSerialDigests`) are Evidence and omitted when
unknown. DIMM serials are emitted only as a 16-hex SHA-256 digest.

`/proc` is read from the container's own `/proc` (it shows the host's CPU,
memory and taint); override with `FINGERPRINT_PROBE_PROCFS`. The SMBIOS table
`/sys/firmware/dmi/tables/DMI` is mode 0400 root: run as an unprivileged user
and every `dimm*` figure is `n/a`, which is correct, not an error. There is no
per-channel DIMM count, because SMBIOS locators are vendor free text; cpu-bench
reads channels from EDAC (#821).

Platform conformance (#728, #729) adds the settings a fleet is meant to share.
The runner holds **no expectation**: it reports, and the value that is right for
a platform is a profile threshold. Anything it could not read is `n/a` (so a
default-`Required` gate fails closed), never `0`.

| Metric | Meaning |
|---|---|
| `cpuOnlineCount`, `cpuOfflineCount` | CPUs online, and present minus online |
| `cpuSocketCount` | distinct `physical_package_id` |
| `smtActive` | 1 or 0 (`cpu/smt/active`) |
| `cpuMicrocodeMin`, `cpuMicrocodeDistinct` | lowest microcode revision (decimal; the hex is `cpuMicrocode`) and how many differ; x86 only |
| `cpuGovernorsDistinct`, `cpuPerformanceGovernorCount` | cpufreq governors across CPUs |
| `cpuBoostEnabled` | turbo/boost on (1) or off (0) |
| `numaNodeCount`, `numaNodeCpusMin`, `acceleratorsNumaUnbound` | NUMA layout; accelerators with `numa_node -1` on a multi-node host |
| `kernelTaintMask`, `kernelTaintFaultBits` | `/proc/sys/kernel/tainted`; the second keeps only machine check, bad page, oops and soft lockup, so `Equal 0` is a sound gate on a GPU host that is tainted by design |
| `hugepagesTotal`, `hugepagesFree`, `hugepagesReservedGB` | default-size hugepages from `/proc/meminfo` |
| `clockSynchronized`, `clockOffsetAbsUs` | adjtimex (read-only) sync state and absolute offset; `n/a` off Linux |
| `cmdlineMitigationsOff`, `cmdlineIsolcpus`, `cmdlineHugepagesSet`, `cmdlineIommuOn` | 1/0 for those `/proc/cmdline` parameters (the issue names none; these are a choice); the line and its digest are `cmdline`, `cmdlineDigest` (Evidence) |
| `dimmCount`, `dimmSlotCount`, `dimmTotalGB`, `dimmsBelowRatedSpeed` | SMBIOS type 17: modules installed, sockets, their summed size, modules whose configured speed is below rated |

Strings (`cpuModel`, `cpuStepping`, `cpuGovernors`, `kernelTaintFlags`,
`transparentHugepages`, `dimmManufacturers`, `dimmPartNumbers`,
`dimmConfiguredSpeeds`, `dimmSerialDigests`) are Evidence and omitted when
unknown. DIMM serials are emitted only as a 16-hex SHA-256 digest.

`/proc` is read from the container's own `/proc` (it shows the host's CPU,
memory and taint); override with `FINGERPRINT_PROBE_PROCFS`. The SMBIOS table
`/sys/firmware/dmi/tables/DMI` is mode 0400 root: run as an unprivileged user
and every `dimm*` figure is `n/a`, which is correct, not an error. There is no
per-channel DIMM count, because SMBIOS locators are vendor free text; cpu-bench
reads channels from EDAC (#821).

The host fields (#541) come from the same read-only sysfs mount and answer "is
this the machine we bought". On a DGX Spark they read `cpuCount=20`,
`performanceCoreCount=10` (the Cortex-X925 cluster; **cpu0 is an efficiency
core**), `memoryTotalGB=128.5`, and one drive at `0004:01:00.0`. A lost
performance cluster, a memory channel that did not train, or a drive in the
wrong slot passes every load test and shows up here. Anything the runner could
not read is omitted, never reported as zero.

Two deliberate asymmetries:

`acceleratorCount=0` is a real measurement: the runner reached sysfs and found
no accelerator, which is true and useful about a CPU-only node. "I could not
look" is the **skip** path instead, so the two are never confused.

`acceleratorDrivers` is omitted rather than empty when the kernel has bound
nothing. A card the kernel sees that no driver claims is exactly the shape of a
node whose plugin never came up — one of the cases this runner exists to make
visible — and an empty value would read as absent information rather than an
absent driver.

VGA adapters (PCI class `0x0300`) are **not** counted. On a node with onboard
graphics, counting one would report hardware the fleet does not have, and
`acceleratorCount` is gateable.

An AMD integrated GPU is **not** counted beside NVIDIA GPUs. An amdgpu device
of display class (`0x0300` or `0x0380`) with no `ras/` directory is the GPU on
a Ryzen or EPYC package when the PCI bus also lists an NVIDIA GPU, and the
node's accelerator (an APU such as gfx1151 Strix Halo) when the node
positively has no NVIDIA hardware (no NVIDIA PCI function, no `nvidia` or
`nvgpu` module). Where neither is established, `acceleratorCount` is `n/a`.
host-health applies the same rule (`zz_runnerlib.go`), so its `amd_gpus` and
this count agree; a set-aside device is named in the log.

An unknown vendor ID keeps its raw hex. The ID is true; "unknown" is not, and
the hex is what lets someone look the part up.

## Link width, link speed and port state

Read from `/sys/bus/pci/devices`, `/sys/class/net` and `/sys/class/infiniband`
(`links.go`). The runner holds no expectation of what a platform's links should
be; unreadable reads `n/a`, never 0, except the per-class PCIe link counts,
which count an unreadable link as unknown (below).

- **PCIe, per class, fail closed.** Four classes: `Gpu` (display `0x03xx`
  and processing accelerators `0x12xx`), `Nic` (`0x02xx`), `Nvme`
  (`0x010802`) and `Other` (everything else except bridges and ports,
  `0x06xx`). For each device, the current width and speed are compared with
  the EXPECTED width and speed: the lower of the device's own maximum
  (`max_link_width`, `max_link_speed`) and the maximum of the port it hangs off
  (the slot). A Gen5 x16 card in a Gen4 x8 slot at Gen4 x8 is not degraded; at
  x4 it is.
  - `pcie<Class>LinksDegraded` counts links below the expected width or speed,
    except for `Gpu`, which judges WIDTH only (below).
  - `pcie<Class>LinksUnknown` counts links that could not be judged: any of
    the four device figures or the slot's two maxima missing, unreadable, `0`
    lanes or an unknown speed (for `Gpu`, the width figures only). These are
    never folded into an `n/a`; the sample gates both counts `Equal 0`,
    `Required`, for `Gpu`, `Nic` and `Nvme`, so an unreadable link fails the
    node.
  - `pcieLinksDegraded` and `pcieLinksUnknown` are the sums over the classes.
  - `pcieLinkDetail` names each degraded device as
    `<BDF> <class> x<cur>/x<expected> <cur>/<expected> GT/s`, and
    `pcieLinkUnknownDetail` each unknown one with what could not be read; the
    labels hold the first six, and the runner's log names every one.
  - Not counted, because the kernel establishes there is no link of the
    device's own to judge: a virtual function (`physfn`), a display or
    other-class function the kernel shows no link files for (conventional PCI,
    like a BMC's VGA), an integrated endpoint on a root bus whose
    capability reads zero, and a device whose upstream port reports no trained
    link (0 lanes, no speed) while the device's own link figures still read.
    Config requests cannot cross a link that is down, so that device is reached
    some other way: GB10's GPU is on NVLink-C2C, reads x1 of x16 at 2.5 GT/s
    behind a root port with no link, and was counted degraded on every healthy
    DGX Spark before this rule. The log names each such device, and its port is
    left out of `pcieUpstreamLinksDegraded`. A device that cannot be read behind
    such a port is still unknown. A 3D controller, accelerator, NIC or NVMe
    device with no link files is unknown.
  - Both counts are `0` on a node with no device of a class, and are omitted
    when `/sys/bus/pci/devices` cannot be listed.
  - **GPU speed is not judged here.** GPUs lower their link speed when idle
    (the `nvidia-smi` documentation says the current PCIe generation and width
    "may be reduced when the GPU is not in use"; the PCIe Base Specification
    lets any component change speed autonomously, which Link Control 2's
    Hardware Autonomous Speed Disable bit exists to turn off). This probe reads
    the link once, at idle, so `pcieGpuLinksDegraded` is width only, and the
    idle speed is reported as `pcieGpuLinkSpeedBelowExpected` and
    `pcieGpuLinkSpeedDetail` (`<BDF> gpu <cur>/<expected> GT/s`). GPU link
    speed is gated under load by `pcie-link-soak` (`pcieLinkDowngrades`); the
    two samples are meant to run together.
  - **NIC and NVMe are judged on width and speed.** ASPM's low-power states
    (L0s, L1; PCIe Base Specification, Active State Power Management) save
    power without changing the trained speed, and no NIC or NVMe
    documentation found describes retraining slower at idle the way GPUs do.
    The specification still permits it, so a part that does would read
    degraded here; override that class's gate for the platform and say why.
  - **Other is reported, not gated** by default: chipset and SoC functions
    report odd or unreadable link figures on healthy hosts. The sample shows
    the opt-in gates.
  - `pcie<Class>LinkSpeedBelowMax` is speed below the device's own maximum,
    ignoring the slot. It is evidence only.
- **Upstream port.** The bridge a device hangs off is found from its sysfs
  path. `pcieUpstreamLinksDegraded` counts devices whose bridge link is
  narrower than the bridge's maximum or than the device's own width.
- **AER, per device.** `aer_dev_{correctable,nonfatal,fatal}` totals are read
  per device: `pcieDevicesAerFatal` and `pcieDevicesAerNonfatal` count devices
  (gate `Equal 0`), `pcieAerCorrectableTotal` is the sum, and `pcieAerDetail`
  names the cards. A device without AER counters makes a zero `n/a`.
- **Per-device expectation.** `FINGERPRINT_PROBE_EXPECTED_PCIE_WIDTH` gives
  `pcieLinksBelowExpectedWidth`.
- **Ethernet.** Physical interfaces only (a backing device): `ethPortCount`,
  `ethPortsDown`, `ethPortSpeedMinGbps` (up ports). Management NICs are
  included.
- **InfiniBand.** `fabricLinkPortCount`, `fabricLinkPortsNotActive`,
  `fabricLinkPortsNotLinkUp`, `fabricLinkRateMinGbps`, `fabricLinkWidthMin`
  (ACTIVE ports; width is the `4` of `4X`). RoCE ports are counted as Ethernet,
  not twice. On a node with an InfiniBand port the deprecated `ib*` names
  (`ibPortCount`, `ibPortsNotActive`, ...) are reported too, with the same
  values; on a node with none (an Ultra Ethernet or RoCE-only fabric) only the
  `fabricLink*` names are. A threshold on either name reads the same value
  (`docs/thresholds.md`).
- **Against an expectation.** Gate the minimums against the rate the profile
  wants, or set `FINGERPRINT_PROBE_EXPECTED_PORT_GBPS` in `spec.runner.env` and
  gate `portsBelowExpectedSpeed Equal 0` (a down port counts as below).

Relation to host-health: its `pcieLinkWidthDeficit` and `pcieLinkGenDeficit`
are driver-reported, GPU only. These names are distinct on purpose, so a profile
that runs both gets two independent readings.

## PHY errors and cabling

`phy.go` and `lldp.go` (#725, #727). The runner holds no topology and no
tolerance; every gate is the profile's. Unreadable is `n/a`, never 0.

- **Error counters, as deltas.** `/sys/class/net/<if>/statistics/{rx_crc_errors,
  rx_errors,tx_errors}` for physical Ethernet interfaces and
  `/sys/class/infiniband/<dev>/ports/<n>/counters/{symbol_error,
  link_error_recovery,link_downed,port_rcv_errors}` for InfiniBand ports (RoCE
  is counted as Ethernet). The runner reads them, waits
  `FINGERPRINT_PROBE_PHY_WINDOW_SECONDS` (default 0, at most 600), reads again
  and reports `ethRxCrcErrorsDelta`, `ethRxErrorsDelta`, `ethTxErrorsDelta`,
  `fabricLinkSymbolErrorsDelta`, `fabricLinkErrorRecoveryDelta`,
  `fabricLinkDownedDelta`, `fabricLinkRcvErrorsDelta` (gate `Equal 0`; the
  deprecated `ib*` names ride along on a node with InfiniBand ports). With no window the deltas are `n/a`,
  not 0; a counter that went backwards (driver reload) or a port missing a
  counter also makes the delta `n/a`. `ethRxCrcErrorsTotal` and
  `fabricLinkSymbolErrorsTotal` are since-reset totals (Evidence), `phyWindowS` the
  window actually waited and `phyErrorDetail` names the ports that moved.
  To bracket a soak, set the window to the soak's length, or read the totals
  before and after it in your own tooling.
- **Cabling.** Set `FINGERPRINT_PROBE_EXPECTED_LLDP` in `spec.runner.env` to
  `<interface>=<chassis>|<port>` entries, comma-separated
  (`eth2=leaf1|Ethernet1/3,eth3=leaf2|Ethernet1/3`). The chassis matches the
  neighbour's chassis ID or system name, the port its port ID or port
  description, case-insensitively. The runner listens for one LLDP frame per
  named interface for `FINGERPRINT_PROBE_LLDP_TIMEOUT_SECONDS` (default 35, at
  most 120) and reports `cablingMismatches` (gate `Equal 0`),
  `cablingPortsChecked`, `cablingPortsUnverified` and `cablingDetail`. Without
  the variable nothing is listened for and nothing is emitted.
  **Listening needs an AF_PACKET socket**, so `CAP_NET_RAW` and the host's
  network namespace (`hostNetwork`), neither of which the runner requests. Without
  them every cabling figure is `n/a` and the ports are unverified. A silent port
  is unverified, never a pass; NIC firmware that answers or consumes LLDP itself
  produces exactly that. InfiniBand topology (subnet manager) and lldpd's
  neighbour table are not read.
- **FEC and BER (ethtool.go).** Through the `SIOCETHTOOL` ioctl from the standard
  library's `syscall` package (no dependency): `ETHTOOL_GSSET_INFO`, `GSTRINGS`
  and `GSTATS`, which the kernel allows to any caller. Counters are matched by
  the driver's own statistics names, from a table keyed by the driver under
  `/sys/class/net/<if>/device/driver`:

  | driver | names used | source |
  |---|---|---|
  | `mlx5_core` | `rx_corrected_bits_phy`, `rx_pcs_symbol_err_phy`, `rx_bytes_phy` (bits = 8x) | `drivers/net/ethernet/mellanox/mlx5/core/en_stats.c` |
  | `bnxt_en` | `rx_corrected_bits`, `rx_pcs_symbol_err`, `rx_fec_corrected_blocks`, `rx_fec_uncorrectable_blocks`, `rx_bits` | `drivers/net/ethernet/broadcom/bnxt/bnxt_ethtool.c` |
  | `ice` | none: FEC is reported only through `get_fec_stats` (ethtool netlink) | `drivers/net/ethernet/intel/ice/ice_ethtool.c` |
  | `ionic` | none: no FEC entry in the statistics set | `drivers/net/ethernet/pensando/ionic/ionic_stats.c` |

  Metrics: `fecCorrectedBitsDelta`, `fecPcsSymbolErrorsDelta`,
  `fecCorrectedBlocksDelta`, `fecUncorrectableBlocksDelta`, `preFecBer` (corrected
  bits over received bits in the window), `fecPortsRead`, `fecPortsSkipped`. The
  post-FEC figure is `fecUncorrectableBlocksDelta` (gate `Equal 0`); on `mlx5`
  and `ice` it is only in ethtool netlink, which the runner does not speak, so it
  is `n/a` there. A driver not in the table is skipped, never guessed. Names were
  checked against upstream Linux source, not against running hardware; mlx5 only
  exposes its physical-layer statistical counters on devices that support them.
- **Optics (ethtool.go).** `ETHTOOL_GMODULEINFO`/`GMODULEEEPROM`, decoded as
  SFF-8636 (QSFP, QSFP+, QSFP28) or CMIS: temperature, Vcc, and for SFF-8636 each
  lane's Rx power, Tx power and Tx bias, compared with the alarm and warning
  thresholds the module itself carries (page 03h; CMIS page 02h): `opticAlarms`,
  `opticWarnings`, `opticDetail`, and the extremes `opticTempMaxC`, `opticVccMinV`,
  `opticRxPowerMinDbm`, `opticTxPowerMinDbm`, `opticTxBiasMaxMa`. **The kernel
  requires CAP_NET_ADMIN for the module ioctls**, which the runner does not
  request: without it every optic metric is `n/a`. CMIS lane data is on page 11h,
  which the ioctl's flat window cannot address, so CMIS modules report
  module-level figures only (`opticModulesWithoutLaneData`). SFP (SFF-8472)
  modules are not decoded. Parsers are tested against EEPROM dumps laid out from
  the SFF-8636 and CMIS offsets in `testdata/optics`.
- **Not read.** lldpd's neighbour table (needs `lldpcli`, not in the image: the
  cabling metrics are `n/a` from that source), InfiniBand topology (needs
  subnet-manager data; a separate ticket), FEC block counts and CMIS lane data
  that exist only over ethtool netlink.
## Firmware inventory

Read in-band (`firmware.go`), with no expectation in the runner:

| Metric | Source |
|---|---|
| `biosVersion` (+ `biosVendor`, `biosDate`, `systemVendor`, `systemProductName`, `boardVendor`, `boardName`) | `/sys/class/dmi/id` |
| `systemSerialDigest`, `boardSerialDigest` | the SMBIOS serials (root-only), as a 16-hex SHA-256 digest; omitted when unreadable or an unprogrammed placeholder |
| `bmcFirmwareVersion` | `/sys/bus/platform/devices/ipmi_bmc.*/firmware_revision` (the IPMI driver's Get Device ID); `n/a` without an IPMI driver |
| `gpuVbiosVersions`, `gpuVbiosMixed` | NVIDIA: `nvidia-smi -q -x` when present, else `/proc/driver/nvidia/gpus/<bus>/information`; AMD: sysfs `vbios_version` |
| `gpuInforomVersions`, `gpuInforomMixed` | NVIDIA InfoROM image version, from `nvidia-smi -q -x` only; `n/a` without it |
| `gpuSerialDigests`, `gpuBoardPartNumbers`, `driverVersion`, `cudaVersion` | `nvidia-smi -q -x` (NVIDIA), sysfs `serial_number` (AMD) |
| `nicFirmwareVersions`, `nicFirmwareMixed` | per NIC PCI function: `/sys/class/infiniband/*/fw_ver` (InfiniBand, RoCE), else the `ETHTOOL_GDRVINFO` ioctl (`ethtool -i`) |
| `nvmeFirmwareRevisions`, `nvmeFirmwareMixed` | `/sys/class/nvme/*/firmware_rev`, as `nvme0=REV,...` (the same name and format disk-io emits) |
| `kernelRelease` | `/proc/sys/kernel/osrelease` (what `uname -r` prints); `n/a` when unreadable |
| `amdgpuDriverVersion` | `/sys/module/amdgpu/version`, the file `amd-smi version` and `rocminfo` read. AMD's out-of-tree (DKMS) Instinct driver sets it; the in-tree driver has none, so `n/a` (amd-smi prints `N/A`). Omitted when amdgpu is not loaded |
| `rocmVersion` | `<root>/.info/version` from the `rocm-core` package, where `<root>` is `FINGERPRINT_PROBE_ROCM_ROOT`: mount the host's `/opt/rocm` read-only through `spec.runner.hostPaths` and point the variable at it. Unset or unreadable is `n/a` (the image's own `/opt/rocm` would describe the image, not the node). Emitted only with an AMD accelerator or the amdgpu module |

Version lists are the distinct versions, sorted and comma-joined. A version
that could not be read is `n/a`; if any device of a class is unreadable, that
class's list and its `*Mixed` count are `n/a`. `*Mixed` counts models running
more than one version on the node (gate `Equal 0`).

What each source needs from the test:

- **nvidia-smi** is not in the image. The NVIDIA container toolkit injects it
  when the pod's environment has `NVIDIA_VISIBLE_DEVICES=all` and
  `NVIDIA_DRIVER_CAPABILITIES` including `utility` (set through
  `spec.runner.env`). Without it, VBIOS still comes from `/proc/driver/nvidia`
  and InfoROM is `n/a`.
- **The ethtool ioctl** names the interface in the pod's own network namespace,
  so it reaches the host's NICs only with `spec.runner.hostNetwork: true`.
  Without it, a node with any Ethernet NIC that is not also an RDMA device
  reads `nicFirmwareVersions=n/a`.

NVSwitch, CPLD, PSU and power-shelf firmware are not readable in-band: NVIDIA
publishes NVSwitch firmware only in the baseboard's Redfish firmware inventory
(`HGX_FW_NVSwitch_<n>`). `redfish-oob` reports them as
`nvswitchFirmwareVersions`, `cpldFirmwareVersions`, `psuFirmwareVersions` and
`powerShelfFirmwareVersions`, which a manifest gates the same way.

**Versions are labels and are never gated directly.** The expected versions
are a manifest: JSON in a ConfigMap named by the profile's
`spec.manifestRef` (in a cluster, or as a ConfigMap document in a `burnin run`
suite), or a file passed to `burnin run --manifest`:

```json
{"components": [
  {"metric": "biosVersion",           "allowed": ["2.3.4", "2.3.5"]},
  {"metric": "gpuVbiosVersions",      "allowed": ["96.00.89.00.01"]},
  {"metric": "nvmeFirmwareRevisions", "allowed": ["GDC7102Q"]},
  {"metric": "kernelRelease",         "allowed": ["6.8.0-60-generic"]}
]}
```

`manifestNonConformant` is withheld when any component is not reported by the
result being judged, so one manifest that mixes in-band components (this
runner) with out-of-band ones (`redfish-oob`'s `psuFirmwareVersions` and the
like) never yields a node-wide count on either test. Gate the per-component
`<metric>Conformant` figures on the test that reports them, or keep one
manifest per runner.

Both dispatchers compare every result with it at verdict time
(`pkg/verdict.ApplyManifest`), deriving `biosVersionConformant` and so on (1/0;
`n/a` when the runner said `n/a`, absent when it said nothing),
`manifestNonConformant` (gate `Equal 0`), and `manifestDetail` naming what is
off-manifest. The derived figures are recorded and delivered with the result.

Across nodes, `burnin compare --firmware --results-dir DIR...` lists every
component whose version differs between nodes of one model (for example, a
rack with mixed BIOS versions).

**One manifest per model.** With `spec.manifestRef.perModel: true` every key
of the ConfigMap is one model's manifest, keyed by the catalog model name with
characters outside `[-._a-zA-Z0-9]` turned into `-`
(`NVIDIA-H100-SXM5-80GB`). A result is compared with the manifest of the model
in its own `acceleratorModels`; the key `default` covers a model with no key
and a node with no accelerator. A node with two models derives nothing, so its
conformance gates fail closed and `manifestDetail` says why.

**BIOS settings of record.** Read-only from sysfs and efivarfs: `uefiBoot`,
`secureBootEnabled`, `secureBootSetupMode`, `iommuEnabled` (1/0, `n/a` when the
source is not there). Vendor setup options (power profile, C-states, NUMA per
socket, ASPM, interleave, SR-IOV, Above-4G) are not exposed that way; they are
not guessed, and `biosSettingsNotReadable` states so. They need a vendor tool
or Redfish (#680).

**Between runs.** The NodeFingerprint controller ingests the latest
fingerprint-probe result for each node into `status.inventory` (firmware,
BIOS settings, and GPU UUIDs and serials as digests only). A component whose
known value changes between two results sets `Drifted=True` with reason
`InventoryChanged` and raises the `HardwareDrift` Event; a first sighting or an
`n/a` is not drift. The inventory is kept outside the fingerprint digest, so
digest scheme v2 is unchanged and the first ingestion does not alarm the fleet.
The operator also adds `inventoryChangedComponents` (gate `Equal 0`),
`inventoryChangeDetail` and `fingerprintDrifted` (gate `Equal 0`) to each
fingerprint-probe result it harvests, so a profile can refuse a node whose
firmware changed since its previous run.

## Environment

| Variable | Default | Meaning |
|---|---|---|
| `FINGERPRINT_PROBE_SYSFS` | `/host/sys` | where the host's sysfs is mounted |
| `FINGERPRINT_PROBE_EXPECTED_PORT_GBPS` | unset | the rate every Ethernet and InfiniBand port should run at, set by the profile through `spec.runner.env`; unset means `portsBelowExpectedSpeed` is not emitted |
| `FINGERPRINT_PROBE_EXPECTED_PCIE_WIDTH` | unset | per-device lane expectation from the profile: comma-separated `<PCI address prefix>=<lanes>`, longest prefix wins (`0000:3b=16,0000:5e=16`); unset or malformed means `pcieLinksBelowExpectedWidth` is not emitted |
| `FINGERPRINT_PROBE_PHY_WINDOW_SECONDS` | `0` | seconds between the two error-counter reads; 0 means the Delta metrics are `n/a`; capped at 600 |
| `FINGERPRINT_PROBE_EXPECTED_LLDP` | unset | `<interface>=<chassis>\|<port>` list the cabling is compared with; unset means no listening and no cabling metrics |
| `FINGERPRINT_PROBE_LLDP_TIMEOUT_SECONDS` | `35` | how long to wait for a frame per interface; capped at 120 |
| `FINGERPRINT_PROBE_ROCM_ROOT` | unset | where the host's `/opt/rocm` is mounted (read-only, through `spec.runner.hostPaths`); unset means `rocmVersion=n/a` on an AMD node |
| `FINGERPRINT_PROBE_PORT_EXCLUDE` | unset | comma-separated globs on interface and InfiniBand device names (`eno*,mlx5_bond*`) left out of every port metric, so management NICs are not fabric ports |

Host access is through `spec.runner.hostPaths` and nothing else, read-only. The
runner requests **no accelerator** and sets no `NVIDIA_*` environment — it has
to work on a node whose device plugin never came up, and an image needing driver
injection could not.

## Two implementations, on purpose

`pci.go` duplicates `pkg/hostinfo.accelerators`. That is forced by the image
build, not chosen: every runner image builds a throwaway module (`COPY *.go`,
`go mod init`, `GOPROXY=off`) from a context of its own directory, so a runner's
non-test sources cannot import a repo package. See issue #250 for the three
options and why this one was taken — the alternative was making one runner build
differently from the other thirteen.

`probe_conformance_test.go` is the price and the justification: both
implementations run over the same fixture tree and must agree on every field. A
test file *may* import the repo, because the image build deletes `*_test.go`
first, so the guard costs the shipped image nothing. If it fails, the two have
drifted, and the fix is to bring `pci.go` back in line rather than relax the
comparison.

## Status

**Not published.** No `pkg/runnerimages` entry, so a BurnInTest naming this kind
fails at plan time asking for an explicit `spec.runner.image` rather than
pull-failing on every targeted node.
