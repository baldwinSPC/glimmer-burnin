package contract

func init() {
	promiseNodeMetrics(map[string]struct {
		unit Unit
		use  ThresholdUse
		agg  Aggregation
	}{
		"nodeCpuPackageTempC":          {UnitCelsius, ThresholdUseAcceptance, AggMax},
		"nodeCpuCoreThrottleEvents":    {UnitNone, ThresholdUseAcceptance, AggSum},
		"nodeCpuPackageThrottleEvents": {UnitNone, ThresholdUseAcceptance, AggSum},
		"nodeCpuFreqMinMHz":            {UnitMegahertz, ThresholdUseEvidence, AggMin},
		"nodeCpuPackagePowerW":         {UnitWatts, ThresholdUseEvidence, AggMax},
		"nodeEdacCorrectedErrors":      {UnitNone, ThresholdUseAcceptance, AggSum},
		"nodeEdacUncorrectedErrors":    {UnitNone, ThresholdUseAcceptance, AggSum},
		"nodeNvmeTempC":                {UnitCelsius, ThresholdUseAcceptance, AggMax},
		"nodeNvmeTempAlarm":            {UnitNone, ThresholdUseAcceptance, AggMax},
		"nodeNicTempC":                 {UnitCelsius, ThresholdUseAcceptance, AggMax},
		"nodeThermalZoneTempC":         {UnitCelsius, ThresholdUseEvidence, AggMax},
		"nodeGpuJunctionTempC":         {UnitCelsius, ThresholdUseAcceptance, AggMax},
		"nodeGpuMemTempC":              {UnitCelsius, ThresholdUseAcceptance, AggMax},
		"nodeGpuPowerW":                {UnitWatts, ThresholdUseEvidence, AggMax},
		"nodeTelemetrySamples":         {UnitNone, ThresholdUseEvidence, AggSum},
		"nodeTelemetryUnreadable":      {UnitNone, ThresholdUseEvidence, AggSum},
		"nodeTelemetryAbsent":          {UnitNone, ThresholdUseEvidence, AggMax},
	})
}
