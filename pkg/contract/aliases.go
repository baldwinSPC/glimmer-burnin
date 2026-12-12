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
//
// deprecatedMetricNames below is the one exception to "not a second name in
// the data", and it is temporary by design.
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
}

// deprecatedMetricNames maps a metric name the project used to make canonical
// to the vendor-neutral name that replaced it (#685).
//
// fingerprint-probe's link metrics (#718, #724, #725) were first registered
// under InfiniBand names (ibPortCount, ibSymbolErrorsDelta, ...). They read
// /sys/class/infiniband ports whose link layer is InfiniBand, and the
// measurand is the node's scale-out fabric link; a profile for a fleet whose
// fabric is Ultra Ethernet should not be spelt in InfiniBand's terms, and a
// node with no InfiniBand port should not report InfiniBand-named keys at all.
// So the neutral fabricLink* names are now the registered, canonical ones and
// the ib* names are deprecated aliases of them. What each counts is unchanged.
//
// Unlike a vendor-neutral alias, a deprecated name IS still in the data for a
// while, and from two sources: runner images published before the rename,
// which report only the ib* names, and the current probe, which reports the
// ib* names alongside the neutral ones on a node that has InfiniBand ports (and
// only the neutral ones on an Ethernet fabric). MeasuredKey therefore resolves
// in both directions: a threshold on a deprecated name reads it when the result
// carries it and the neutral name otherwise, and a threshold on the neutral
// name falls back to the deprecated one on a result from an older image. Either
// spelling judges the same value on every result shape.
//
// The rules, held by TestDeprecatedMetricNames*: every deprecated name resolves
// to a registered canonical name, is not itself registered, is not also a
// vendor-neutral alias, and declares its canonical name's unit.
var deprecatedMetricNames = map[string]string{
	"ibPortCount":              "fabricLinkPortCount",
	"ibPortsNotActive":         "fabricLinkPortsNotActive",
	"ibPortsNotLinkUp":         "fabricLinkPortsNotLinkUp",
	"ibPortRateMinGbps":        "fabricLinkRateMinGbps",
	"ibPortWidthMin":           "fabricLinkWidthMin",
	"ibSymbolErrorsDelta":      "fabricLinkSymbolErrorsDelta",
	"ibSymbolErrorsTotal":      "fabricLinkSymbolErrorsTotal",
	"ibLinkErrorRecoveryDelta": "fabricLinkErrorRecoveryDelta",
	"ibLinkDownedDelta":        "fabricLinkDownedDelta",
	"ibPortRcvErrorsDelta":     "fabricLinkRcvErrorsDelta",
}

// ResolveMetric returns the canonical name for a vendor-neutral alias or a
// deprecated name, and any other name unchanged.
func ResolveMetric(name string) string {
	if canonical, ok := metricAliases[name]; ok {
		return canonical
	}
	if canonical, ok := deprecatedMetricNames[name]; ok {
		return canonical
	}
	return name
}

// IsMetricAlias reports whether name is an alias — vendor-neutral or
// deprecated — rather than a canonical name.
func IsMetricAlias(name string) bool {
	_, neutral := metricAliases[name]
	_, deprecated := deprecatedMetricNames[name]
	return neutral || deprecated
}

// DeprecatedMetricReplacement returns the canonical name that replaced a
// deprecated metric name, and whether name is deprecated.
func DeprecatedMetricReplacement(name string) (string, bool) {
	c, ok := deprecatedMetricNames[name]
	return c, ok
}

// AliasesOf returns every alias of a canonical name, vendor-neutral and
// deprecated, sorted.
func AliasesOf(canonical string) []string {
	var out []string
	for _, table := range []map[string]string{metricAliases, deprecatedMetricNames} {
		for alias, c := range table {
			if c == canonical {
				out = append(out, alias)
			}
		}
	}
	sort.Strings(out)
	return out
}

// deprecatedNamesOf returns the deprecated names of a canonical name, sorted.
func deprecatedNamesOf(canonical string) []string {
	var out []string
	for old, c := range deprecatedMetricNames {
		if c == canonical {
			out = append(out, old)
		}
	}
	sort.Strings(out)
	return out
}

// MetricAliases returns a copy of the alias table, vendor-neutral and
// deprecated, alias to canonical name.
func MetricAliases() map[string]string {
	out := make(map[string]string, len(metricAliases)+len(deprecatedMetricNames))
	for a, c := range metricAliases {
		out[a] = c
	}
	for a, c := range deprecatedMetricNames {
		out[a] = c
	}
	return out
}

// MeasuredKey is the key a threshold on name reads from a result: the name as
// written when the result carries it, as a value or as an unmeasurable
// declaration; otherwise its canonical name when the result carries that;
// otherwise a deprecated name of the canonical one that the result carries (a
// result from a runner image published before the rename); otherwise the
// canonical name, which the result does not carry, so the gate fails closed as
// not reported. Either map may be nil.
func MeasuredKey(name string, metrics map[string]string, unmeasurable map[string]bool) string {
	carries := func(k string) bool {
		_, ok := metrics[k]
		return ok || unmeasurable[k]
	}
	if carries(name) {
		return name
	}
	canonical := ResolveMetric(name)
	if carries(canonical) {
		return canonical
	}
	for _, old := range deprecatedNamesOf(canonical) {
		if carries(old) {
			return old
		}
	}
	return canonical
}
