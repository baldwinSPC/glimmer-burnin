# redfish-oob

Runner for the `redfish-oob` TestKind (#680): an **out-of-band** read of a BMC
or rack manager over Redfish, polled for the test's window. It sees what no
in-band runner can: power-supply and power-shelf health, PSU redundancy and
load balance, fans, inlet temperature, critical sensors, CDU health, coolant
flow and temperature, leak detectors, firmware inventory, and the BMC's own
event logs.

**Status: unverified on real hardware.** It has been run only against DMTF's
published mockups (`testdata/dmtf`). No image is published and
`pkg/runnerimages` has no default for the kind; a profile names
`spec.runner.image` until a BMC has been read and a tag cut.

## What a pass claims

Exit 0 means **the BMC was read** for the window, not that the hardware is
healthy. The runner decides nothing and holds no limits: every reading is a
metric, and the profile's thresholds decide. A coolant-flow floor, an inlet
ceiling or a PSU-imbalance ceiling is the facility's number, not this
project's. See `config/samples/redfish-oob.yaml` for the shape of the gates.

| exit | meaning |
|---|---|
| 0 | the BMC was read; thresholds decide |
| 3 | could not measure: bad or non-https endpoint, TLS verification failure, credentials refused, an incomplete discovery, or no sample succeeded |

There is no skip (exit 2) and no fail (exit 1). A configured BMC either answers
or it does not.

`n/a` means the service **has no such class** (no leak detection, no CDU). A
class the service has but whose every read failed is **omitted**, so a gate on
it fails closed. A class read in some samples and not others reports the
samples that succeeded, and `redfishSampleFailures` counts the others.
**Discovery must be complete**: a resource the service links but will not serve
is exit 3, because the classes behind it would otherwise read as n/a and pass a
`RequiredIfMeasurable` gate.

## Environment

The operator renders all of these from `spec.redfish`; they are
contract-owned (`pkg/contract.ReservedEnv`), so `spec.runner.env` cannot set
them.

| variable | from |
|---|---|
| `BURNIN_REDFISH_ENDPOINT` | `spec.redfish.endpoint`, `{node}` replaced by the node's name |
| `BURNIN_REDFISH_USERNAME`, `BURNIN_REDFISH_PASSWORD` | `secretKeyRef` to `spec.redfish.credentialsSecret` keys `username` / `password` |
| `BURNIN_REDFISH_CA_BUNDLE` | `configMapKeyRef` to `spec.redfish.caBundle` (key defaults to `ca.crt`) |
| `BURNIN_REDFISH_POLL_SECONDS` | `spec.redfish.pollIntervalSeconds` (default 30, minimum 5) |
| `BURNIN_DURATION_SECONDS` | the window |

## Credentials and egress

- **Opt-in Secret.** The operator refuses, at run start and before any node is
  touched, a credential Secret that does not carry
  `burnin.glimmer.ai/bmc-credential: "true"` or lacks either key. It never
  reads the values: the pod gets `secretKeyRef` references and the kubelet
  injects them. The pod also gets no ServiceAccount token.
- **https only, verification always on.** There is no switch to disable
  certificate verification. With `caBundle` set, those certificates are the
  ONLY trusted roots; without it, the image's system roots.
- **One host.** The dialer refuses every address but the endpoint's
  host:port, environment proxies are ignored, a redirect elsewhere is refused,
  and an `@odata.id` naming another host is refused and counted
  (`redfishOffHostLinks`). The runner only ever sends `GET`, with basic auth; it
  opens no session and invokes no action.
- **NetworkPolicy.** Before the pod exists the operator creates a
  NetworkPolicy selecting exactly that pod: egress to the BMC's address(es) on
  the endpoint's port, and DNS (53, UDP and TCP), nothing else. A BMC hostname
  is resolved by the operator at launch; a name that does not resolve fails the
  attempt with an Error rather than launching an unpinned pod. A cluster whose
  API serves no NetworkPolicy is skipped cleanly (logged), and the dialer above
  is then the only limit — as it is on a CNI that does not enforce policy.
  `hostNetwork` is refused, since a host-network pod escapes every policy.

## Placement and concurrency

- **Off the node under test.** The pod runs in the run's namespace on any node
  that is NOT a target of the run (required node anti-affinity on the
  hostname), with no cordon toleration. It is never cordon-bound, does not hold
  a node, and takes no `maxConcurrentNodes` slot: a passive network read is not
  load in the room. Its result is still keyed by the target node, the hardware
  it judges. It stays in the run's namespace rather than the operator's because
  a `secretKeyRef` can only name a Secret in the pod's own namespace (where the
  opt-in label is checked) and an owner reference cannot cross namespaces;
  moving it would mean copying a BMC credential between namespaces.
- **`redfish.concurrentWith: <test>`** names the in-band Node-scope test this
  one watches. Its pod on a node starts once that test's pod on the node has
  started, and its window is pinned to that test's duration at plan time, so
  the BMC is read while the load is on and the event-log delta covers the load
  window. The named test must be exactly one planned execution (not a variant
  parent, segmented soak or repeated test); anything else is refused at run
  start. If the anchor never starts on a node (it settled without a pod), the
  companion runs there on its own in profile order.

`burnin run` (bare metal) refuses this kind: its credential comes from a
Kubernetes Secret.

## What it reads

Resource names are the DMTF schema names, checked against the schema index at
redfish.dmtf.org/schemas/v1 (ThermalSubsystem v1_5_0, LeakDetection v1_2_0,
LeakDetector v1_6_1, PowerSubsystem v1_2_0, PowerSupply v1_8_0,
PowerSupplyMetrics v1_3_0, PowerEquipment v1_2_3, PowerDistribution v1_7_0,
ThermalEquipment v1_2_0, CoolingUnit v1_6_0, CoolantConnector v1_5_0, Sensor
v1_14_0, SoftwareInventory v1_15_0, LogEntry v1_22_0):

| class | path | metrics |
|---|---|---|
| power | `Chassis/*/PowerSubsystem` (`PowerSupplies`, `PowerSupplyRedundancy`, `PowerSupplies/*/Metrics.OutputPowerWatts` and `.InputVoltage`, `LineInputStatus`, `FirmwareVersion`); the shelves' own `PowerShelves/*/PowerSupplies` and `PowerSupplyRedundancy`; legacy `Chassis/*/Power` only where PowerSubsystem is absent. A supply reachable by two paths is counted once | `psuCount` (Min), `psuUnhealthy`, `psuRedundancyDegraded`, `psuImbalancePct`, `psuInputOutOfRange`; each supply's `FirmwareVersion` feeds `psuFirmwareVersions`, under component firmware |
| power shelves | `PowerEquipment/PowerShelves/*` (PowerDistribution, `EquipmentType: PowerShelf`), each shelf's `Metrics.PowerWatts`, and its input circuits `Mains/*` (Circuit) | `powerShelfUnhealthy`, `powerShelfPowerPeakW` (Evidence; the highest per-sample sum across shelves, `n/a` with no shelves), `powerShelfPhaseImbalancePct`, `powerShelfVoltageImbalancePct` |
| thermal | `Chassis/*/ThermalSubsystem/Fans` and the Sensor each fan's `SpeedPercent.DataSourceUri` names; `ThermalSubsystem/ThermalMetrics` (intake); legacy `Thermal.Fans` / `Thermal.Temperatures` | `fanUnhealthy`, `fanBelowLowerThreshold` |
| chassis power | `Chassis/*/EnvironmentMetrics.PowerWatts` | `chassisPowerMaxW` (Evidence; the highest single chassis, never a sum, since chassis nest) |
| sensors | `Chassis/*/Sensors/*` | `sensorsCritical`, `sensorsBeyondThreshold`, `inletTempMaxC` (PhysicalContext `Intake`, or ThermalMetrics `TemperatureSummaryCelsius.Intake`) |
| leaks | `ThermalSubsystem/LeakDetection` (2023.2), `CoolingUnit.LeakDetection`, `Chassis.LeakDetectors`, `LeakDetection.LeakDetectors`, de-duplicated | `leakDetectorCount` (Min), `leakDetectorsTriggered`, `leakDetectorFaults` |
| CDUs and coolant | `ThermalEquipment/CDUs/*` and their Primary/Secondary `CoolantConnectors`; `ThermalSubsystem/CoolantConnectors` | `cduUnhealthy`, `coolantFlowMinLpm` (Min), `coolantDeltaTMaxC`, `coolantSupplyTempMaxC`; the chassis (tray) connectors alone: `trayCoolantSupplyTempMaxC`, `trayCoolantReturnTempMaxC` (cold-plate inlet and outlet) |
| firmware | `UpdateService/FirmwareInventory/*` read at both ends of the window and unioned | `redfishFirmwareInventory`, `redfishFirmwareComponents`, `redfishFirmwareInventoryUnstable` (Evidence) |
| component firmware | `PowerSupply.FirmwareVersion` of each present supply, by every power path above and counted once; `PowerDistribution.FirmwareVersion` of each shelf; FirmwareInventory entries whose `RelatedItem` is a `Switch` or whose Id/Name names an `NVSwitch` (InfoROM entries excluded) or a `CPLD` | `psuFirmwareVersions`, `powerShelfFirmwareVersions`, `nvswitchFirmwareVersions`, `cpldFirmwareVersions` — distinct versions, sorted; labels a manifest gates (`<metric>Conformant`), `n/a` when any member of the class reports none |
| event logs | `{Managers,Systems,Chassis}/*/LogServices/*/Entries`, at both ends | `selCriticalNew`, `selWarningNew` — entries absent at the start, by identity rather than the BMC's clock |
| coverage | — | `redfishSamples`, `redfishSampleFailures`, `redfishOffHostLinks`, `redfishVersion`, `redfishOemVendors` |

Each shelf reading is also written, timestamped, to a `power-shelf.jsonl`
artifact (`{"t":unix ms,"shelf":host+@odata.id,"w":watts}`, at most 2000
lines). The operator lines it up with a pulse-mode power-swing's step window
in the same run (power-swing README, "Rack alignment").

A second artifact, `rack-oob.jsonl`, carries one line per sample on the same
pod clock: `t` and whichever of `phaseImbalancePct`, `psuInputMinV`,
`fanMinRpm`, `coolantFlowMinLpm`, `coolantSupplyMaxC` and `chassisPowerMaxW`
that sample read (at most 1000 lines). It is evidence for a person lining a
supply sag, a phase swing or a flow drop up with the load step that caused it;
nothing consumes it into a verdict.

## Rack readings (#954): whose limit each gate uses

| metric | limit | source |
|---|---|---|
| `psuInputOutOfRange` | the supply's own `LineInputStatus` (`LossOfInput`, `OutOfRange`); legacy `LineInputVoltage` against its declared `InputRanges` Min/MaxVoltage | [PowerSupply v1_8_0](https://redfish.dmtf.org/schemas/v1/PowerSupply.v1_8_0.json) (current `InputRanges` carry no voltage bounds), [Power v1_7_3](https://redfish.dmtf.org/schemas/v1/Power.v1_7_3.json) |
| `fanBelowLowerThreshold` | the fan Sensor's own `Thresholds.LowerCritical` / `LowerFatal` (strictly below; `Activation: Disabled` ignored); legacy `LowerThresholdCritical` / `LowerThresholdFatal` | [Fan v1_6_0](https://redfish.dmtf.org/schemas/v1/Fan.v1_6_0.json), [Sensor v1_14_0](https://redfish.dmtf.org/schemas/v1/Sensor.v1_14_0.json), [Thermal v1_7_3](https://redfish.dmtf.org/schemas/v1/Thermal.v1_7_3.json) |
| `sensorsBeyondThreshold` | each Sensor's own Lower/Upper Critical and Fatal thresholds, so a coolant-flow, temperature or voltage sensor that publishes one is judged by it | [Sensor v1_14_0](https://redfish.dmtf.org/schemas/v1/Sensor.v1_14_0.json) |
| `powerShelfPhaseImbalancePct`, `powerShelfVoltageImbalancePct` | site-set. The circuit's own `UnbalancedCurrentPercent` / `UnbalancedVoltagePercent` (Circuit v1_5_0) where reported, else (max-min)/mean of `PolyPhaseCurrentAmps` / `PolyPhaseVoltage` (never smaller than the max-deviation-from-mean definition) | [Circuit v1_10_0](https://redfish.dmtf.org/schemas/v1/Circuit.v1_10_0.json) (no formula given) |
| `coolantFlowMinLpm`, `coolantDeltaTMaxC`, `coolantSupplyTempMaxC`, `trayCoolant*` | site-set (the CDU or rack vendor's design figures) | [CoolantConnector v1_5_0](https://redfish.dmtf.org/schemas/v1/CoolantConnector.v1_5_0.json) |

**GB300 NVL72 figures.** NVIDIA's
[NVL72 AI factory reference architecture](https://docs.nvidia.com/enterprise-reference-architectures/nvl72-ai-factory/latest/components.html)
publishes the rack's power build: "8 power shelves of 33 kW, with each shelf
having six 5.5 kW PSUs", a "full rack requiring up to 142 kW", 18 compute
trays. So `psuCount` on a rack manager that publishes every shelf's supplies is
48, and a shelf's `PowerWatts` above 33000 or a rack total above 142000 is past
the rated build (evidence; `powerShelfPowerPeakW` is not a gate). It publishes
no power-shelf input window, phase imbalance limit, fan floor, or CDU flow or
temperature limit: all **unpublished**. The shelf vendors' datasheets (six 5.5 kW
supplies, 33 kW, 50 V out, in every case) disagree on the input window, so
none is built in; they are listed for whoever sets a site gate, and the
narrowest is the conservative one:

| source | three-phase wye (L-L unless noted) | three-phase delta | single phase |
|---|---|---|---|
| [Lenovo GB300 NVL72 technical specifications](https://pubs.lenovo.com/gb300-nvl72/server_specifications_technical) | 311-528 VAC, 60 A | 180-305 VAC | — |
| [Vertiv PowerDirect 3000 33 kW datasheet](https://www.vertiv.com/4a861a/globalassets/shared/vertiv-powerdirect-3000-33kw-nvidia-gb200-gb300-nvl72_datasheet_global_english.pdf) | 311-457 VAC (3P+N+PE), 45-65 Hz | 180-260 VAC (3P+PE) | 176-305 VAC |
| [Supermicro 33 kW power shelf datasheet](https://www.supermicro.com/datasheet/datasheet_33kW_Power_Shelf.pdf) | 346-480 V L-L (200-277 V L-N), 50/60 Hz | — | — |

Vertiv's and Supermicro's shelves both state a Redfish northbound interface;
which resources they publish (Mains, PowerSupplies, LineInputStatus) is
unconfirmed until one is read.

Counts of unhealthy parts are the worst sample (Max); present-part counts and
the flow are floors (Min). "Unhealthy" is `Status.Health` Warning or Critical;
an `Absent` part is not present and not a fault.

**OEM.** Anything under an `Oem` property is vendor-specific and is never
parsed into a gated reading. The vendor names found there are reported in
`redfishOemVendors` as evidence only.

### Vendor resource names that are not yet confirmed

The first-contact plans (docs/first-contact, #806) list these as unconfirmed,
and nothing here assumes an answer:

- **GB300 NVL72** tray leak detectors are documented at
  `Chassis/Chassis_0/ThermalSubsystem/LeakDetection/LeakDetectors`, the
  standard path this runner reads. The leak *response policy* is under `Oem`
  and is evidence only. Whether the in-rack CDU or manifold is reachable through
  any tray BMC, and what the power shelf controller exposes, are unconfirmed;
  if they appear only under `Oem` this runner reports those classes `n/a`.
- **Helios**: every Redfish resource name below the service root is
  unconfirmed. The runner reads the DMTF names; a rack manager that uses
  them is covered, one that does not is `n/a` plus `redfishOemVendors`.
- Redfish has no CPLD resource, and NVIDIA publishes NVSwitch firmware only
  through the firmware inventory (`HGX_FW_NVSwitch_<n>`, `HGX_InfoROM_NVSwitch_<n>`,
  `CPLDMB_0`, `CPLDMID_0` on an HGX H100 baseboard). Those two classes are read
  by name, a convention rather than a schema: an inventory that names them
  otherwise reads `n/a`, which a Required gate fails closed. Not yet checked
  against a live HGX baseboard or NVL72 switch tray.
- Some BMCs omit endpoints from a single `FirmwareInventory` read; the second
  read and `redfishFirmwareInventoryUnstable` exist for that.

## Not yet

- **Rack-manager mode** (#954): one read per RACK. Today a rack manager is
  read by pointing `spec.redfish.endpoint` at it without `{node}`, so every
  tray's pod reads the same service; the shelf artifact names shelves by host
  so the operator counts each once, but the reads repeat. A Rack-scope
  redfish-oob (one pod per rack, an endpoint templated by rack, companion to a
  Rack or Group load test) is operator work not done yet.

- Ending the companion early when its anchor fails early: it reads for the
  anchor's full planned window.
- Session authentication (it uses basic auth, so it never has to create or
  delete a session).
