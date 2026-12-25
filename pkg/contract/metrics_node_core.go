package contract

// The first node-telemetry sources (#949): CPU, EDAC, NVMe, NIC, thermal
// zones and the amdgpu hwmon readings. Further sources add their own
// metrics_node_<source>.go.
func init() {
	registerNodeMetrics(
		Metric{
			Name: "nodeCpuPackageTempC", Unit: UnitCelsius,
			Description:  "the hottest CPU package temperature (coretemp 'Package id N', or k10temp Tctl/Tdie) sampled during the window." + nodeAggregateNote,
			Aggregation:  AggMax,
			Combination:  CombineMax,
			ThresholdUse: ThresholdUseAcceptance,
		},
		Metric{
			Name: "nodeCpuCoreThrottleEvents", Unit: UnitNone,
			Description:  "how many times any core's thermal throttle engaged during the window: the increase of every cpuN/thermal_throttle/core_throttle_count, summed." + nodeAggregateNote,
			Aggregation:  AggSum,
			Combination:  CombineSum,
			ThresholdUse: ThresholdUseAcceptance,
			FaultCounter: true,
		},
		Metric{
			Name: "nodeCpuPackageThrottleEvents", Unit: UnitNone,
			Description:  "how many times a CPU package's thermal throttle engaged during the window: the increase of package_throttle_count, once per package, summed." + nodeAggregateNote,
			Aggregation:  AggSum,
			Combination:  CombineSum,
			ThresholdUse: ThresholdUseAcceptance,
			FaultCounter: true,
		},
		Metric{
			Name: "nodeCpuFreqMinMHz", Unit: UnitMegahertz,
			Description:  "the lowest scaling_cur_freq of any online CPU in any sample during the window. A governor parks idle cores low, so this is a floor only while the CPU is loaded." + nodeAggregateNote,
			Aggregation:  AggMin,
			Combination:  CombineMin,
			ThresholdUse: ThresholdUseEvidence,
		},
		Metric{
			Name: "nodeCpuPackagePowerW", Unit: UnitWatts,
			Description:  "the highest RAPL package power during the window, from the increase of intel-rapl energy_uj between samples (wrap-corrected by max_energy_range_uj)." + nodeAggregateNote,
			Aggregation:  AggMax,
			Combination:  CombineMax,
			ThresholdUse: ThresholdUseEvidence,
		},
		Metric{
			Name: "nodeEdacCorrectedErrors", Unit: UnitNone,
			Description:  "corrected DRAM errors during the window: the increase of every EDAC memory controller's ce_count, summed." + nodeAggregateNote,
			Aggregation:  AggSum,
			Combination:  CombineSum,
			ThresholdUse: ThresholdUseAcceptance,
			FaultCounter: true,
		},
		Metric{
			Name: "nodeEdacUncorrectedErrors", Unit: UnitNone,
			Description:  "uncorrected DRAM errors during the window: the increase of every EDAC memory controller's ue_count, summed." + nodeAggregateNote,
			Aggregation:  AggSum,
			Combination:  CombineSum,
			ThresholdUse: ThresholdUseAcceptance,
			FaultCounter: true,
		},
		Metric{
			Name: "nodeNvmeTempC", Unit: UnitCelsius,
			Description:  "the hottest NVMe composite temperature during the window, read from the nvme hwmon device (no CAP_SYS_ADMIN)." + nodeAggregateNote,
			Aggregation:  AggMax,
			Combination:  CombineMax,
			ThresholdUse: ThresholdUseAcceptance,
		},
		Metric{
			Name: "nodeNvmeTempAlarm", Unit: UnitNone,
			Description:  "1 if any NVMe controller's composite temperature alarm (hwmon temp1_alarm, the SMART critical-warning temperature bit) was raised in any sample during the window, else 0." + nodeAggregateNote,
			Aggregation:  AggMax,
			Combination:  CombineMax,
			ThresholdUse: ThresholdUseAcceptance,
		},
		Metric{
			Name: "nodeNicTempC", Unit: UnitCelsius,
			Description:  "the hottest NIC ASIC temperature during the window, from hwmon under each network device's PCI function." + nodeAggregateNote,
			Aggregation:  AggMax,
			Combination:  CombineMax,
			ThresholdUse: ThresholdUseAcceptance,
		},
		Metric{
			Name: "nodeThermalZoneTempC", Unit: UnitCelsius,
			Description:  "the hottest ACPI/platform thermal zone during the window (/sys/class/thermal/thermal_zone*/temp)." + nodeAggregateNote,
			Aggregation:  AggMax,
			Combination:  CombineMax,
			ThresholdUse: ThresholdUseEvidence,
		},
		Metric{
			Name: "nodeGpuJunctionTempC", Unit: UnitCelsius,
			Description:  "the hottest accelerator junction (hotspot) temperature during the window, sampled by the node, not by the runner. amdgpu hwmon 'junction'; NVIDIA: NVML_TEMPERATURE_GPU_MAX, the hottest part of the die (NVML v615 and later), read through NVML only and n/a where the driver or part lacks it. NVIDIA's die temperature (NVML_TEMPERATURE_GPU) is never folded here." + nodeAggregateNote,
			Aggregation:  AggMax,
			Combination:  CombineMax,
			ThresholdUse: ThresholdUseAcceptance,
		},
		Metric{
			Name: "nodeGpuMemTempC", Unit: UnitCelsius,
			Description:  "the hottest accelerator memory (HBM) temperature during the window, sampled by the node. amdgpu hwmon 'mem' today." + nodeAggregateNote,
			Aggregation:  AggMax,
			Combination:  CombineMax,
			ThresholdUse: ThresholdUseAcceptance,
		},
		Metric{
			Name: "nodeGpuPowerW", Unit: UnitWatts,
			Description:  "the highest accelerator power during the window, sampled by the node. amdgpu hwmon power1_average/power1_input, and NVIDIA NVML power usage (else nvidia-smi power.draw)." + nodeAggregateNote,
			Aggregation:  AggMax,
			Combination:  CombineMax,
			ThresholdUse: ThresholdUseEvidence,
		},
		Metric{
			Name: "nodeTelemetrySamples", Unit: UnitNone,
			Description:  "how many node-telemetry samples were taken during the window: the heartbeat. Fewer than the window's length over the interval means the sampler stalled." + nodeAggregateNote,
			Aggregation:  AggSum,
			Combination:  CombineMin,
			ThresholdUse: ThresholdUseEvidence,
		},
		Metric{
			Name: "nodeTelemetryUnreadable", Unit: UnitNone,
			Description:  "how many field reads FAILED during the window, summed over samples: a source this node has that did not answer (permission denied, a parse error, a driver that stopped responding). Never zero-filled: a failed field is left out of its record and counted here. A source the node does not have is not a failed read and is counted in nodeTelemetryAbsent instead; 0 means every source the node has answered on every sample." + nodeAggregateNote,
			Aggregation:  AggSum,
			Combination:  CombineSum,
			ThresholdUse: ThresholdUseEvidence,
		},
		Metric{
			Name: "nodeTelemetryAbsent", Unit: UnitNone,
			Description:  "how many distinct fields (per instance) were absent by design during the window: sources this node does not have, such as no NVMe drive, no EDAC driver or no RDMA port, each with its reason in the series summary. Counted once per window, not per sample, and never as a failed read." + nodeAggregateNote,
			Aggregation:  AggMax,
			Combination:  CombineMax,
			ThresholdUse: ThresholdUseEvidence,
		},
	)
}
