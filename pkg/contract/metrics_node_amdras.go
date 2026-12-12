package contract

// The amdgpu RAS source (#953): per block, the increase of each card's ue, ce
// and de counters during the window, summed over cards. The block list is the
// kernel's ras_block_string (amdgpu_ras.c) and is bounded, because every
// registered name is a Prometheus series; pkg/nodetelemetry's amdras.go
// carries the same list and TestFieldMetricsAreRegistered holds the two in step.
var nodeAMDRASBlocks = []string{
	"umc", "sdma", "gfx", "mmhub", "athub", "pcie_bif", "hdp", "xgmi_wafl", "df", "smn",
	"sem", "mp0", "mp1", "fuse", "mca", "vcn", "jpeg", "ih", "mpio",
}

func init() {
	counters := []struct{ camel, what string }{
		{"Ue", "UNCORRECTABLE (ue) errors; any rise is data the part could not protect"},
		{"Ce", "CORRECTED (ce) errors; ECC doing its job, so gate it only with a ceiling from your fleet's own baseline"},
		{"De", "DEFERRED (de) errors, uncorrectable errors that were poisoned rather than consumed; the kernel prints de for UMC only, so other blocks are n/a"},
	}
	for _, b := range nodeAMDRASBlocks {
		camel := ""
		for _, p := range splitUnderscore(b) {
			camel += string(p[0]-'a'+'A') + p[1:]
		}
		for _, c := range counters {
			registerNodeMetrics(Metric{
				Name: "nodeAmdRas" + camel + c.camel, Unit: UnitNone,
				Description: "amdgpu RAS block " + b + ": " + c.what + ". The increase of every card's ras/" + b +
					"_err_count during the window, summed over cards." + nodeAggregateNote,
				Aggregation:  AggSum,
				Combination:  CombineSum,
				ThresholdUse: ThresholdUseAcceptance,
				FaultCounter: c.camel != "Ce",
			})
		}
	}
}

func splitUnderscore(s string) []string {
	var out []string
	start := 0
	for i := 0; i <= len(s); i++ {
		if i == len(s) || s[i] == '_' {
			if i > start {
				out = append(out, s[start:i])
			}
			start = i + 1
		}
	}
	return out
}
