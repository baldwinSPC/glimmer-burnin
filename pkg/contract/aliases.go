package contract

import "sort"

// Vendor-neutral aliases for the metric names that grew up on one vendor's
// tooling.
//
// The first runners in this project were written against NVML and DCGM, and
// their metric names say so: smClockMHz (a streaming multiprocessor is an
// NVIDIA unit), xidEvents (Xid is NVIDIA's fault-report format), gpuTempC,
// nvmlUnsupported. The ROCm variants already report under those names — an AMD
// "xidEvents" counts amdgpu resets and uncorrectable RAS events — so the names
// are not wrong, only shaped like one vendor. A profile written for a mixed or
// non-NVIDIA fleet should not have to spell its gates in that vendor's terms.
//
// An alias is a second name a THRESHOLD may use. It is not a second name in the
// data: runners keep reporting, and every stored status and envelope keeps
// carrying, the canonical name. Renaming the canonical names would invalidate
// every stored verdict and every dashboard built on them, and reporting both
// would put two keys on the wire for one measurement. So the aliases are
// resolved where a threshold meets the data — pkg/verdict, and the Pair and
// soak paths in the controller — and in the registry lookups below, so lint,
// aggregation and combination treat an alias exactly as its canonical name.
//
// The rules, held by TestMetricAliases*:
//
//   - every alias resolves to a REGISTERED canonical name, never to another
//     alias;
//   - no alias is itself a registered name, so resolution never changes what a
//     registered name means;
//   - an alias obeys the naming grammar and declares the same unit as its
//     canonical name, so UnitOf (which reads the suffix) agrees on both.
//
// Old names keep working: nothing here changes what a canonical name means.
var metricAliases = map[string]string{
	// Clocks. The "SM" is NVIDIA's compute unit; AMD's is a CU, and the ROCm
	// runners report the shader clock under the same canonical names.
	"coreClockMHz":                 "smClockMHz",
	"minCoreClockPct":              "minSmClockPct",
	"maxCoreClockPct":              "maxSmClockPct",
	"coreClockSteadyStateDeltaPct": "smClockSteadyStateDeltaPct",

	// The device, rather than one kind of device.
	"acceleratorTempC":          "gpuTempC",
	"acceleratorUtilizationPct": "gpuUtilizationPct",
	"acceleratorName":           "gpuName",

	// Driver-logged accelerator faults. Xid is NVIDIA's format; the soak family
	// counts amdgpu reset/RAS lines under the same canonical names.
	"acceleratorFaultEvents":         "xidEvents",
	"lastAcceleratorFaultCode":       "lastXidCode",
	"acceleratorFaultSource":         "xidSource",
	"acceleratorFaultSourceDetail":   "xidSourceDetail",
	"acceleratorFaultLogDropped":     "xidLogDropped",
	"acceleratorFaultWindowsWatched": "xidWindowsWatched",
	"acceleratorFaultsPreexisting":   "xidPreexisting",

	// The management library's refusals, whichever library it is.
	"driverRefusedReads": "nvmlUnsupported",

	// fingerprint-probe's link metrics (#725), named for InfiniBand (#685).
	// They read /sys/class/infiniband ports whose link layer is InfiniBand;
	// the alias names the place on the node, the scale-out fabric link, so a
	// profile for a fleet whose fabric is not InfiniBand-branded is not spelt
	// in that fabric's terms. What each counts is unchanged.
	"fabricLinkPortCount":          "ibPortCount",
	"fabricLinkPortsNotActive":     "ibPortsNotActive",
	"fabricLinkPortsNotLinkUp":     "ibPortsNotLinkUp",
	"fabricLinkRateMinGbps":        "ibPortRateMinGbps",
	"fabricLinkWidthMin":           "ibPortWidthMin",
	"fabricLinkSymbolErrorsDelta":  "ibSymbolErrorsDelta",
	"fabricLinkSymbolErrorsTotal":  "ibSymbolErrorsTotal",
	"fabricLinkErrorRecoveryDelta": "ibLinkErrorRecoveryDelta",
	"fabricLinkDownedDelta":        "ibLinkDownedDelta",
	"fabricLinkRcvErrorsDelta":     "ibPortRcvErrorsDelta",
}

// ResolveMetric returns the canonical name for a vendor-neutral alias, and any
// other name unchanged.
func ResolveMetric(name string) string {
	if canonical, ok := metricAliases[name]; ok {
		return canonical
	}
	return name
}

// IsMetricAlias reports whether name is a vendor-neutral alias rather than a
// canonical name.
func IsMetricAlias(name string) bool {
	_, ok := metricAliases[name]
	return ok
}

// AliasesOf returns the vendor-neutral aliases of a canonical name, sorted.
func AliasesOf(canonical string) []string {
	var out []string
	for alias, c := range metricAliases {
		if c == canonical {
			out = append(out, alias)
		}
	}
	sort.Strings(out)
	return out
}

// MetricAliases returns a copy of the alias table, alias to canonical name.
func MetricAliases() map[string]string {
	out := make(map[string]string, len(metricAliases))
	for a, c := range metricAliases {
		out[a] = c
	}
	return out
}

// MeasuredKey is the key a threshold on name reads from a result: the name as
// written when the result carries it, as a value or as an unmeasurable
// declaration, otherwise its canonical name. Either map may be nil.
func MeasuredKey(name string, metrics map[string]string, unmeasurable map[string]bool) string {
	if _, ok := metrics[name]; ok {
		return name
	}
	if unmeasurable[name] {
		return name
	}
	return ResolveMetric(name)
}
