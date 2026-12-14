# DMTF Redfish mockups

Unmodified subsets of three mockups from
[DMTF/Redfish-Publications](https://github.com/DMTF/Redfish-Publications)
(`mockups/`), at commit `fa6d23d9709aef0aba4340ef6136d332a5c9f144`:

- `public-liquid-cooled-server` — Chassis (ThermalSubsystem, PowerSubsystem, Sensors,
  EnvironmentMetrics),
  UpdateService/FirmwareInventory, Manager and System LogServices
- `public-cooling-unit` — ThermalEquipment/CDUs (CoolingUnit, coolant connectors,
  LeakDetection), the CDU chassis and its LeakDetectors, Manager LogServices
- `public-power-shelf` — PowerEquipment/PowerShelves (with the shelf's Mains
  circuits), the shelf chassis's PowerSubsystem and Sensors, Manager LogServices

Licensed BSD-3-Clause by DMTF; see `LICENSE.md` here. Only the resources the
runner reads were taken; every file is byte-identical to upstream. They are
test fixtures only and are not copied into the runner image. This project's
own rack fixtures, served in front of these, are in `../rack` (see its README).
