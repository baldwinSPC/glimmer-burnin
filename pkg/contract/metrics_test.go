package contract

import (
	"strings"
	"testing"
)

func TestUnitOf(t *testing.T) {
	cases := []struct {
		name string
		want Unit
	}{
		// The two that motivated the convention. They must stay distinguishable.
		{"bandwidthGbps", UnitGigabitsPerSecond},
		{"peerReadBandwidthGBs", UnitGigabytesPerSecond},
		{"minBandwidthGbps", UnitGigabitsPerSecond},
		{"p1BandwidthGbps", UnitGigabitsPerSecond},
		{"soakFailedIterations", UnitNone},
		{"soakConnectFailures", UnitNone},
		{"soakConnectRetries", UnitNone},
		{"linkErrorEvents", UnitNone},
		{"linkErrorCountersRead", UnitNone},
		{"peerWriteBandwidthGBs", UnitGigabytesPerSecond},
		{"tcpThroughputGbps", UnitGigabitsPerSecond},
		{"tcpRttUs", UnitMicroseconds},
		{"busBandwidthGBs", UnitGigabytesPerSecond},

		{"latencyUs", UnitMicroseconds},
		{"gpuTempC", UnitCelsius},
		{"powerDrawW", UnitWatts},
		// A coolant flow is a flow, not a count (#680).
		{"coolantFlowMinLpm", UnitLitersPerMinute},
		{"throughputTflops", UnitTeraflops},
		{"utilisationPct", UnitPercent},
		{"durationS", UnitSeconds},

		// The megahertz suffix must not be shadowed by the millisecond one:
		// both begin with "M", and a clock read as a duration is nonsense that
		// still charts.
		{"smClockMHz", UnitMegahertz},
		{"ratedBoostClockMHz", UnitMegahertz},
		{"elapsedMs", UnitMilliseconds},

		// "Us" must win over "S", or every latency becomes a duration in
		// seconds and reads six orders of magnitude too large.
		{"ioLatencyUs", UnitMicroseconds},
		{"elapsedS", UnitSeconds},

		// Megabytes and gigabytes per second are different suffixes on the
		// same shape of name; neither may fall through to Seconds.
		{"readBandwidthMBs", UnitMegabytesPerSecond},
		{"algBandwidthGBs", UnitGigabytesPerSecond},
		{"sustainedClockPct", UnitPercent},

		// Dimensionless counters must NOT pick up a unit. These are the
		// dangerous ones: a lowercase plural "s" must never be read as the
		// Seconds suffix "S", or every counter silently becomes a duration.
		{"eccErrors", UnitNone},
		{"throttleEvents", UnitNone},
		{"nonfiniteCount", UnitNone},
		{"maxAbsError", UnitNone},
		{"maxAbsRef", UnitNone},
		{"totalKernelMs", UnitMilliseconds},
		{"miscompares", UnitNone},
		{"xidEvents", UnitNone},
		{"testsWarned", UnitNone},
		{"lastXidCode", UnitNone},
		{"remappedRows", UnitNone},
		{"remappedRowsFailure", UnitNone},
		{"remappedRowsPending", UnitNone},
		{"pcieReplayErrors", UnitNone},
		{"nicLinkDownEvents", UnitNone},
		{"tcpRetransmits", UnitNone},
		{"ioErrors", UnitNone},
		{"acceleratorCount", UnitNone},
		{"memoryErrors", UnitNone},
		{"retentionBitFlips", UnitNone},
		{"retentionBytesFlipped", UnitNone},
		{"retentionPatternsCompleted", UnitNone},
		{"retentionFirstFlipOffset", UnitNone},
		{"retentionFirstFlipPattern", UnitNone},
		{"retentionMemoryLocked", UnitNone},
		{"diagTestsFailed", UnitNone},
		{"iterationsCompleted", UnitNone},
		{"sdcDetections", UnitNone},

		// A bare unit is not a name; it declares nothing about a measurand.
		{"tflops", UnitNone},
		// Nor is a lowercase one: "mhz" is not the MHz suffix, which is the
		// whole reason a runner's "sm_clock_mhz" needs an alias rather than
		// generic normalisation.
		{"smClockMhz", UnitNone},
		{"memoryBandwidthGbs", UnitNone},
	}
	for _, c := range cases {
		if got := UnitOf(c.name); got != c.want {
			t.Errorf("UnitOf(%q) = %q, want %q", c.name, got, c.want)
		}
	}
}

// Every registered metric must agree with the unit its own name declares,
// otherwise the registry is lying about data consumers will store and chart.
func TestRegistryIsSelfConsistent(t *testing.T) {
	for _, name := range Registered() {
		m, ok := Lookup(name)
		if !ok {
			t.Fatalf("Registered() returned %q but Lookup could not find it", name)
		}
		if m.Name != name {
			t.Errorf("registry key %q holds metric named %q", name, m.Name)
		}
		if got := UnitOf(name); got != m.Unit {
			t.Errorf("registered %q declares unit %q by name but registry says %q", name, got, m.Unit)
		}
		if m.Description == "" {
			t.Errorf("registered metric %q has no description; two bandwidth figures in different units are only safe side by side if a reader can tell them apart", name)
		}
		if err := ValidateMetricName(name); err != nil {
			t.Errorf("registered metric %q fails its own validation: %v", name, err)
		}
		// A registry entry that never states whether acceptance may be decided
		// on it is the failure this tri-state exists to catch: a bool would
		// have let the omission pass as a decision.
		// Same tri-state discipline, for the same reason: a new entry that
		// forgets the field must be caught here rather than silently inheriting
		// whichever answer the zero value happens to encode.
		switch m.Aggregation {
		case AggSum, AggMin, AggMax, AggLast, AggAttribution:
		case AggUnspecified:
			t.Errorf("registered metric %q does not declare an Aggregation; say how it combines when the same test runs twice", name)
		default:
			t.Errorf("registered metric %q declares unknown Aggregation %q", name, m.Aggregation)
		}
		switch m.ThresholdUse {
		case ThresholdUseAcceptance, ThresholdUseEvidence:
		case ThresholdUseUnspecified:
			t.Errorf("registered metric %q does not declare a ThresholdUse; say whether a profile may gate a fleet on it", name)
		default:
			t.Errorf("registered metric %q declares unknown ThresholdUse %q", name, m.ThresholdUse)
		}
	}
}

// The names below cross a repository boundary: a runner emits them, this
// operator thresholds on them, and an external consumer stores and charts them.
// A rename or a typo'd registry key is not a local refactor, so the expected
// set is written out here rather than derived from the registry it is checking.
func TestRegistryContainsTheNamesConsumersDependOn(t *testing.T) {
	want := map[string]struct {
		unit Unit
		use  ThresholdUse
	}{
		// Dimensional.
		"algBandwidthGBs":                    {UnitGigabytesPerSecond, ThresholdUseAcceptance},
		"busBandwidthGBs":                    {UnitGigabytesPerSecond, ThresholdUseAcceptance},
		"minBusBandwidthGBs":                 {UnitGigabytesPerSecond, ThresholdUseAcceptance},
		"busBandwidthPlateauGBs":             {UnitGigabytesPerSecond, ThresholdUseAcceptance},
		"busBandwidthKneeBytes":              {UnitNone, ThresholdUseAcceptance},
		"bandwidthPlateauGbps":               {UnitGigabitsPerSecond, ThresholdUseAcceptance},
		"bandwidthKneeBytes":                 {UnitNone, ThresholdUseAcceptance},
		"ranks":                              {UnitNone, ThresholdUseEvidence},
		"ncclTransport":                      {UnitNone, ThresholdUseEvidence},
		"ncclTransportMatches":               {UnitNone, ThresholdUseAcceptance},
		"hostToDeviceBandwidthGBs":           {UnitGigabytesPerSecond, ThresholdUseAcceptance},
		"deviceToHostBandwidthGBs":           {UnitGigabytesPerSecond, ThresholdUseAcceptance},
		"deviceToDeviceBandwidthGBs":         {UnitGigabytesPerSecond, ThresholdUseAcceptance},
		"memoryBandwidthGBs":                 {UnitGigabytesPerSecond, ThresholdUseAcceptance},
		"messageBytes":                       {UnitNone, ThresholdUseEvidence},
		"queuePairs":                         {UnitNone, ThresholdUseEvidence},
		"bandwidthWindowS":                   {UnitSeconds, ThresholdUseEvidence},
		"memlockReduced":                     {UnitNone, ThresholdUseEvidence},
		"bandwidthGbps":                      {UnitGigabitsPerSecond, ThresholdUseAcceptance},
		"peerReadBandwidthGBs":               {UnitGigabytesPerSecond, ThresholdUseAcceptance},
		"minBandwidthGbps":                   {UnitGigabitsPerSecond, ThresholdUseAcceptance},
		"p1BandwidthGbps":                    {UnitGigabitsPerSecond, ThresholdUseAcceptance},
		"forwardMinBandwidthGbps":            {UnitGigabitsPerSecond, ThresholdUseAcceptance},
		"reverseMinBandwidthGbps":            {UnitGigabitsPerSecond, ThresholdUseAcceptance},
		"directionImbalancePct":              {UnitPercent, ThresholdUseAcceptance},
		"railBandwidthSpreadPct":             {UnitPercent, ThresholdUseAcceptance},
		"meanBandwidthGbps":                  {UnitGigabitsPerSecond, ThresholdUseEvidence},
		"bandwidthStdDevGbps":                {UnitGigabitsPerSecond, ThresholdUseEvidence},
		"peerWriteBandwidthGBs":              {UnitGigabytesPerSecond, ThresholdUseAcceptance},
		"peerReadBandwidthMaxGBs":            {UnitGigabytesPerSecond, ThresholdUseEvidence},
		"peerWriteBandwidthMaxGBs":           {UnitGigabytesPerSecond, ThresholdUseEvidence},
		"hostToDeviceBandwidthGBsByDevice":   {UnitNone, ThresholdUseEvidence},
		"deviceToHostBandwidthGBsByDevice":   {UnitNone, ThresholdUseEvidence},
		"deviceToDeviceBandwidthGBsByDevice": {UnitNone, ThresholdUseEvidence},
		"peerReadBandwidthGBsByDevice":       {UnitNone, ThresholdUseEvidence},
		"peerWriteBandwidthGBsByDevice":      {UnitNone, ThresholdUseEvidence},
		"peerLatencyMaxUs":                   {UnitMicroseconds, ThresholdUseEvidence},
		"peerLinkFloorGBs":                   {UnitGigabytesPerSecond, ThresholdUseEvidence},
		"peerLinksBelowFloor":                {UnitNone, ThresholdUseEvidence},
		"xgmiLinksUnjudged":                  {UnitNone, ThresholdUseEvidence},
		"tcpThroughputGbps":                  {UnitGigabitsPerSecond, ThresholdUseAcceptance},
		"p2pLinkMinBandwidthGBs":             {UnitGigabytesPerSecond, ThresholdUseAcceptance},
		"p2pLinkBandwidthSpreadPct":          {UnitPercent, ThresholdUseAcceptance},
		"p2pLinkWindowSpreadPct":             {UnitPercent, ThresholdUseAcceptance},
		"p2pWindowS":                         {UnitSeconds, ThresholdUseEvidence},
		"tcpRttUs":                           {UnitMicroseconds, ThresholdUseAcceptance},
		"peakBandwidthGbps":                  {UnitGigabitsPerSecond, ThresholdUseAcceptance},
		"readBandwidthMBs":                   {UnitMegabytesPerSecond, ThresholdUseAcceptance},
		"writeBandwidthMBs":                  {UnitMegabytesPerSecond, ThresholdUseAcceptance},
		"ioLatencyUs":                        {UnitMicroseconds, ThresholdUseAcceptance},
		"minLatencyUs":                       {UnitMicroseconds, ThresholdUseEvidence},
		"maxLatencyUs":                       {UnitMicroseconds, ThresholdUseEvidence},
		"p99LatencyUs":                       {UnitMicroseconds, ThresholdUseAcceptance},
		"messageRateMpps":                    {UnitNone, ThresholdUseAcceptance},
		"latencyUs":                          {UnitMicroseconds, ThresholdUseAcceptance},
		"elapsedS":                           {UnitSeconds, ThresholdUseAcceptance},
		"maxLoadGapS":                        {UnitSeconds, ThresholdUseAcceptance},
		"loadDutyPct":                        {UnitPercent, ThresholdUseAcceptance},
		"durationRequestedS":                 {UnitSeconds, ThresholdUseEvidence},
		"warmupS":                            {UnitSeconds, ThresholdUseEvidence},
		"sampleWindowS":                      {UnitSeconds, ThresholdUseEvidence},
		"loadRampS":                          {UnitSeconds, ThresholdUseEvidence},
		"loadRampSteps":                      {UnitNone, ThresholdUseEvidence},
		"sustainedClockPct":                  {UnitPercent, ThresholdUseAcceptance},
		"minSmClockPct":                      {UnitPercent, ThresholdUseAcceptance},
		"maxSmClockPct":                      {UnitPercent, ThresholdUseEvidence},
		"memClockPct":                        {UnitPercent, ThresholdUseAcceptance},
		"powerLimitCatalogPct":               {UnitPercent, ThresholdUseAcceptance},
		"smClockCatalogPct":                  {UnitPercent, ThresholdUseAcceptance},
		"memClockCatalogPct":                 {UnitPercent, ThresholdUseAcceptance},
		"smAppClockDefaultPct":               {UnitPercent, ThresholdUseAcceptance},
		"memAppClockDefaultPct":              {UnitPercent, ThresholdUseAcceptance},
		"sampleIntervalMs":                   {UnitMilliseconds, ThresholdUseEvidence},
		"progressIntervalS":                  {UnitSeconds, ThresholdUseEvidence},
		"soakMemoryFraction":                 {UnitNone, ThresholdUseEvidence},
		"tempCeilingC":                       {UnitCelsius, ThresholdUseEvidence},
		"tempCeilingClass":                   {UnitNone, ThresholdUseEvidence},
		"tempCeilingSource":                  {UnitNone, ThresholdUseEvidence},
		"swingOnSeconds":                     {UnitNone, ThresholdUseEvidence},
		"swingOffSeconds":                    {UnitNone, ThresholdUseEvidence},
		"swingRampWindowS":                   {UnitSeconds, ThresholdUseEvidence},
		"bufferMib":                          {UnitNone, ThresholdUseEvidence},
		"copyPasses":                         {UnitNone, ThresholdUseEvidence},
		"transferSizeBytes":                  {UnitNone, ThresholdUseEvidence},
		"m":                                  {UnitNone, ThresholdUseEvidence},
		"n":                                  {UnitNone, ThresholdUseEvidence},
		"k":                                  {UnitNone, ThresholdUseEvidence},
		"builtGfxTargets":                    {UnitNone, ThresholdUseEvidence},
		"nvbandwidthRef":                     {UnitNone, ThresholdUseEvidence},
		"clockFloorPct":                      {UnitPercent, ThresholdUseEvidence},
		"thermalClockFloorPct":               {UnitPercent, ThresholdUseEvidence},
		"clockFloorAppliedPct":               {UnitPercent, ThresholdUseEvidence},
		"gpuUtilizationPct":                  {UnitPercent, ThresholdUseEvidence},
		"memUtilizationPct":                  {UnitPercent, ThresholdUseEvidence},
		"powerLimitRatioPct":                 {UnitPercent, ThresholdUseAcceptance},
		"thermalMarginC":                     {UnitCelsius, ThresholdUseAcceptance},
		"pcieLinkWidthDeficit":               {UnitNone, ThresholdUseAcceptance},
		"pcieLinkGenDeficit":                 {UnitNone, ThresholdUseEvidence},
		"throughputConsistencyPct":           {UnitPercent, ThresholdUseAcceptance},
		"smClockMHz":                         {UnitMegahertz, ThresholdUseAcceptance},
		"memClockMHz":                        {UnitMegahertz, ThresholdUseAcceptance},
		"ratedBoostClockMHz":                 {UnitMegahertz, ThresholdUseEvidence},
		"ratedMemClockMHz":                   {UnitMegahertz, ThresholdUseEvidence},
		"gpuTempC":                           {UnitCelsius, ThresholdUseAcceptance},
		"hplMxpGflops":                       {UnitGigaflops, ThresholdUseAcceptance},
		"hplMxpPeakGflops":                   {UnitGigaflops, ThresholdUseEvidence},
		"hplMxpScaledResidual":               {UnitNone, ThresholdUseAcceptance},
		"hplMxpResidualThreshold":            {UnitNone, ThresholdUseEvidence},
		"hplMxpResidualFailures":             {UnitNone, ThresholdUseAcceptance},
		"hplMxpSolves":                       {UnitNone, ThresholdUseEvidence},
		"hplMxpRefinementSteps":              {UnitNone, ThresholdUseEvidence},
		"hplMxpMatrixN":                      {UnitNone, ThresholdUseEvidence},
		"hplMxpGridRanks":                    {UnitNone, ThresholdUseEvidence},
		"meanTempUnderLoadC":                 {UnitCelsius, ThresholdUseAcceptance},
		"tempJunctionMaxC":                   {UnitCelsius, ThresholdUseAcceptance},
		"tempMemMaxC":                        {UnitCelsius, ThresholdUseAcceptance},
		"tempVrMaxC":                         {UnitCelsius, ThresholdUseEvidence},
		"socketPowerMaxW":                    {UnitWatts, ThresholdUseEvidence},
		"gfxPowerMaxW":                       {UnitWatts, ThresholdUseEvidence},
		"socPowerMaxW":                       {UnitWatts, ThresholdUseEvidence},
		"cpuPowerMaxW":                       {UnitWatts, ThresholdUseEvidence},
		"fclkMinMHz":                         {UnitMegahertz, ThresholdUseEvidence},
		"fclkRatedMHz":                       {UnitMegahertz, ThresholdUseEvidence},
		"socclkMinMHz":                       {UnitMegahertz, ThresholdUseEvidence},
		"socclkRatedMHz":                     {UnitMegahertz, ThresholdUseEvidence},
		"tempAtMinClockC":                    {UnitCelsius, ThresholdUseEvidence},
		"thermalTempThresholdC":              {UnitCelsius, ThresholdUseEvidence},
		"powerDrawW":                         {UnitWatts, ThresholdUseAcceptance},
		"meanPowerW":                         {UnitWatts, ThresholdUseAcceptance},
		"enforcedPowerLimitW":                {UnitWatts, ThresholdUseAcceptance},
		// Extended NVML telemetry from the soak kinds.
		"peakMemTempC":              {UnitCelsius, ThresholdUseAcceptance},
		"minThermalMarginC":         {UnitCelsius, ThresholdUseAcceptance},
		"peakFanSpeedPct":           {UnitPercent, ThresholdUseEvidence},
		"powerViolationS":           {UnitSeconds, ThresholdUseEvidence},
		"thermalViolationS":         {UnitSeconds, ThresholdUseAcceptance},
		"boardLimitViolationS":      {UnitSeconds, ThresholdUseAcceptance},
		"reliabilityViolationS":     {UnitSeconds, ThresholdUseAcceptance},
		"minPcieLinkGen":            {UnitNone, ThresholdUseAcceptance},
		"minPcieLinkWidth":          {UnitNone, ThresholdUseAcceptance},
		"maxPcieLinkGen":            {UnitNone, ThresholdUseEvidence},
		"maxPcieLinkWidth":          {UnitNone, ThresholdUseEvidence},
		"defaultPowerLimitW":        {UnitWatts, ThresholdUseEvidence},
		"throughputTflops":          {UnitTeraflops, ThresholdUseEvidence},
		"sustainedThroughputTflops": {UnitTeraflops, ThresholdUseAcceptance},

		"sustainedFmaThroughputTflops": {UnitTeraflops, ThresholdUseAcceptance},
		"peakFmaThroughputTflops":      {UnitTeraflops, ThresholdUseEvidence},

		// Dimensionless counters.
		"miscompares":                {UnitNone, ThresholdUseAcceptance},
		"p2pMiscompares":             {UnitNone, ThresholdUseAcceptance},
		"p2pLinkErrors":              {UnitNone, ThresholdUseAcceptance},
		"p2pLinkUncorrectedErrors":   {UnitNone, ThresholdUseAcceptance},
		"nvlinkLinksDown":            {UnitNone, ThresholdUseAcceptance},
		"nvlinkLinksSlowed":          {UnitNone, ThresholdUseAcceptance},
		"nvlinkLinkSpeedMinMBs":      {UnitMegabytesPerSecond, ThresholdUseAcceptance},
		"nvlinkSymbolErrors":         {UnitNone, ThresholdUseAcceptance},
		"nvlinkEffectiveErrors":      {UnitNone, ThresholdUseAcceptance},
		"p2pActiveLinksMin":          {UnitNone, ThresholdUseAcceptance},
		"p2pLinkCount":               {UnitNone, ThresholdUseEvidence},
		"p2pBufferBytes":             {UnitNone, ThresholdUseEvidence},
		"p2pWindows":                 {UnitNone, ThresholdUseEvidence},
		"p2pCycles":                  {UnitNone, ThresholdUseEvidence},
		"p2pWorstLink":               {UnitNone, ThresholdUseEvidence},
		"sdcDetections":              {UnitNone, ThresholdUseAcceptance},
		"nonfiniteCount":             {UnitNone, ThresholdUseAcceptance},
		"maxAbsError":                {UnitNone, ThresholdUseEvidence},
		"maxAbsRef":                  {UnitNone, ThresholdUseEvidence},
		"totalKernelMs":              {UnitMilliseconds, ThresholdUseEvidence},
		"eccErrors":                  {UnitNone, ThresholdUseAcceptance},
		"eccUncorrectedLifetime":     {UnitNone, ThresholdUseAcceptance},
		"eccCorrectedLifetime":       {UnitNone, ThresholdUseAcceptance},
		"eccCorrectedDram":           {UnitNone, ThresholdUseAcceptance},
		"eccUncorrectedDram":         {UnitNone, ThresholdUseAcceptance},
		"eccCorrectedSram":           {UnitNone, ThresholdUseAcceptance},
		"eccUncorrectedSram":         {UnitNone, ThresholdUseAcceptance},
		"eccCorrected":               {UnitNone, ThresholdUseAcceptance},
		"eccUncorrected":             {UnitNone, ThresholdUseAcceptance},
		"eccDbeTotal":                {UnitNone, ThresholdUseAcceptance},
		"memoryErrors":               {UnitNone, ThresholdUseAcceptance},
		"edacCeDelta":                {UnitNone, ThresholdUseAcceptance},
		"edacUeDelta":                {UnitNone, ThresholdUseAcceptance},
		"edacControllers":            {UnitNone, ThresholdUseEvidence},
		"memoryCoveredPct":           {UnitPercent, ThresholdUseEvidence},
		"memoryAvailableCoveredPct":  {UnitPercent, ThresholdUseAcceptance},
		"memoryNumaNodes":            {UnitNone, ThresholdUseEvidence},
		"memoryNodesCovered":         {UnitNone, ThresholdUseAcceptance},
		"memoryNodeMinCoveredPct":    {UnitPercent, ThresholdUseAcceptance},
		"retentionNumaNodes":         {UnitNone, ThresholdUseEvidence},
		"retentionNodesCovered":      {UnitNone, ThresholdUseAcceptance},
		"retentionNodeMinCoveredPct": {UnitPercent, ThresholdUseAcceptance},
		"retentionCoveredPct":        {UnitPercent, ThresholdUseAcceptance},
		"fmaCoreMinGflops":           {UnitGigaflops, ThresholdUseAcceptance},
		"fmaCoreMedianGflops":        {UnitGigaflops, ThresholdUseAcceptance},
		"fmaCoreSpreadPct":           {UnitPercent, ThresholdUseAcceptance},
		"fmaSlowestCore":             {UnitNone, ThresholdUseEvidence},
		"fmaCoreMismatches":          {UnitNone, ThresholdUseAcceptance},
		"memoryDimmsPopulated":       {UnitNone, ThresholdUseAcceptance},
		"memoryChannelsPopulated":    {UnitNone, ThresholdUseAcceptance},
		"memoryChannelSource":        {UnitNone, ThresholdUseEvidence},
		"hostStreamPerChannelGBs":    {UnitGigabytesPerSecond, ThresholdUseAcceptance},
		"dimmUncorrectedDelta":       {UnitNone, ThresholdUseAcceptance},
		"dimmCorrectedPerHour":       {UnitNone, ThresholdUseAcceptance},
		"edacDimms":                  {UnitNone, ThresholdUseEvidence},
		"retentionBitFlips":          {UnitNone, ThresholdUseAcceptance},
		"retentionBytesFlipped":      {UnitNone, ThresholdUseAcceptance},
		"retentionPatternsCompleted": {UnitNone, ThresholdUseEvidence},
		"retentionFirstFlipOffset":   {UnitNone, ThresholdUseEvidence},
		"retentionFirstFlipPattern":  {UnitNone, ThresholdUseEvidence},
		"retentionMemoryLocked":      {UnitNone, ThresholdUseEvidence},
		"vramMiscompares":            {UnitNone, ThresholdUseAcceptance},
		"vramBitFlips":               {UnitNone, ThresholdUseAcceptance},
		"vramCoveragePct":            {UnitPercent, ThresholdUseAcceptance},
		"soakMemoryCoveragePct":      {UnitPercent, ThresholdUseAcceptance},
		"vramTestedGB":               {UnitGigabytes, ThresholdUseEvidence},
		"vramPatternRounds":          {UnitNone, ThresholdUseEvidence},
		"vramFaultyRanges":           {UnitNone, ThresholdUseEvidence},
		"vramFirstFaultDevice":       {UnitNone, ThresholdUseEvidence},
		"vramFirstFaultOffset":       {UnitNone, ThresholdUseEvidence},
		"vramFirstFaultBit":          {UnitNone, ThresholdUseEvidence},
		"vramFirstFaultPattern":      {UnitNone, ThresholdUseEvidence},
		"pcieBandwidthMinGBs":        {UnitGigabytesPerSecond, ThresholdUseAcceptance},
		"pcieH2dMinGBs":              {UnitGigabytesPerSecond, ThresholdUseAcceptance},
		"pcieD2hMinGBs":              {UnitGigabytesPerSecond, ThresholdUseAcceptance},
		"pcieH2dMeanGBs":             {UnitGigabytesPerSecond, ThresholdUseEvidence},
		"pcieD2hMeanGBs":             {UnitGigabytesPerSecond, ThresholdUseEvidence},
		"pcieBandwidthDriftPct":      {UnitPercent, ThresholdUseEvidence},
		"pcieCopyMiscompares":        {UnitNone, ThresholdUseAcceptance},
		"pcieLinkDowngrades":         {UnitNone, ThresholdUseAcceptance},
		"pcieLinkDegradedSamples":    {UnitNone, ThresholdUseEvidence},
		"pcieLinkSamples":            {UnitNone, ThresholdUseEvidence},
		"pcieAerCorrectable":         {UnitNone, ThresholdUseAcceptance},
		"pcieAerCorrectablePerHour":  {UnitNone, ThresholdUseAcceptance},
		"pcieAerUncorrectable":       {UnitNone, ThresholdUseAcceptance},
		"pcieLinkExpected":           {UnitNone, ThresholdUseEvidence},
		"pcieLinkWorst":              {UnitNone, ThresholdUseEvidence},
		"pcieUpstreamPort":           {UnitNone, ThresholdUseEvidence},
		"xidEvents":                  {UnitNone, ThresholdUseAcceptance},
		"deviceLost":                 {UnitNone, ThresholdUseAcceptance},
		"xidFatalEvents":             {UnitNone, ThresholdUseAcceptance},
		"amdgpuFatalEvents":          {UnitNone, ThresholdUseAcceptance},
		"amdgpuPageFaultEvents":      {UnitNone, ThresholdUseAcceptance},
		"amdgpuFenceRingResets":      {UnitNone, ThresholdUseAcceptance},
		"amdgpuFenceRings":           {UnitNone, ThresholdUseEvidence},
		"amdgpuFenceResetRings":      {UnitNone, ThresholdUseEvidence},
		"xidUnmeasurableReason":      {UnitNone, ThresholdUseEvidence},
		"amdRasUnmeasurableReason":   {UnitNone, ThresholdUseEvidence},
		"pcieLinkUnmeasurableReason": {UnitNone, ThresholdUseEvidence},
		"sxidFatalEvents":            {UnitNone, ThresholdUseAcceptance},
		"xidFatalOtherDevices":       {UnitNone, ThresholdUseEvidence},
		"xidCodes":                   {UnitNone, ThresholdUseEvidence},
		"sxidCodes":                  {UnitNone, ThresholdUseEvidence},
		"amdgpuSignatures":           {UnitNone, ThresholdUseEvidence},
		"kernelFatalDevices":         {UnitNone, ThresholdUseEvidence},
		"testsWarned":                {UnitNone, ThresholdUseAcceptance},
		"diagPulseTestPassed":        {UnitNone, ThresholdUseAcceptance},
		"diagPulseTestResult":        {UnitNone, ThresholdUseEvidence},
		"diagMemtestPassed":          {UnitNone, ThresholdUseAcceptance},
		"diagMemtestResult":          {UnitNone, ThresholdUseEvidence},
		"lastXidCode":                {UnitNone, ThresholdUseEvidence},
		"remappedRows":               {UnitNone, ThresholdUseAcceptance},
		"remappedRowsFailure":        {UnitNone, ThresholdUseAcceptance},
		"remappedRowsPending":        {UnitNone, ThresholdUseAcceptance},
		"pcieReplayErrors":           {UnitNone, ThresholdUseAcceptance},
		"pcieAerFatal":               {UnitNone, ThresholdUseAcceptance},
		"nicLinkDownEvents":          {UnitNone, ThresholdUseAcceptance},
		"nicRxErrors":                {UnitNone, ThresholdUseAcceptance},
		"nicTxErrors":                {UnitNone, ThresholdUseAcceptance},
		"nicRxCrcErrors":             {UnitNone, ThresholdUseAcceptance},
		"nicRxMissedErrors":          {UnitNone, ThresholdUseAcceptance},
		"nicTempC":                   {UnitCelsius, ThresholdUseAcceptance},
		"tcpRetransmits":             {UnitNone, ThresholdUseAcceptance},
		"tcpRetransmitRate":          {UnitNone, ThresholdUseAcceptance},
		"tcpStreams":                 {UnitNone, ThresholdUseEvidence},
		"tcpStreamImbalancePct":      {UnitPercent, ThresholdUseEvidence},
		"serverLinkErrorEvents":      {UnitNone, ThresholdUseAcceptance},
		"serverFabricRailsRead":      {UnitNone, ThresholdUseEvidence},
		"fabricRailsRead":            {UnitNone, ThresholdUseEvidence},
		"railsSoaked":                {UnitNone, ThresholdUseEvidence},
		"railMinBandwidths":          {UnitNone, ThresholdUseEvidence},
		"worstRail":                  {UnitNone, ThresholdUseEvidence},
		"gpudirectPath":              {UnitNone, ThresholdUseEvidence},
		"gpuNicBandwidths":           {UnitNone, ThresholdUseEvidence},
		"ioErrors":                   {UnitNone, ThresholdUseAcceptance},
		"soakFailedIterations":       {UnitNone, ThresholdUseAcceptance},
		"soakConnectFailures":        {UnitNone, ThresholdUseAcceptance},
		"soakConnectRetries":         {UnitNone, ThresholdUseEvidence},
		"linkErrorEvents":            {UnitNone, ThresholdUseAcceptance},
		"linkErrorCountersRead":      {UnitNone, ThresholdUseEvidence},
		"soakIterations":             {UnitNone, ThresholdUseEvidence},
		"soakServerRestarts":         {UnitNone, ThresholdUseEvidence},
		"acceleratorCount":           {UnitNone, ThresholdUseAcceptance},
		// gpudirect-storage (#944)
		"gdsWriteBandwidthGBs": {UnitGigabytesPerSecond, ThresholdUseAcceptance},
		"gdsReadBandwidthGBs":  {UnitGigabytesPerSecond, ThresholdUseAcceptance},
		"gdsWriteLatencyUs":    {UnitMicroseconds, ThresholdUseAcceptance},
		"gdsWriteP99LatencyUs": {UnitMicroseconds, ThresholdUseAcceptance},
		"gdsReadLatencyUs":     {UnitMicroseconds, ThresholdUseAcceptance},
		"gdsReadP99LatencyUs":  {UnitMicroseconds, ThresholdUseAcceptance},
		"gdsMiscompares":       {UnitNone, ThresholdUseAcceptance},
		"gdsHostMiscompares":   {UnitNone, ThresholdUseAcceptance},
		"gdsIoErrors":          {UnitNone, ThresholdUseAcceptance},
		"gdsVerifiedGB":        {UnitGigabytes, ThresholdUseEvidence},
		"gdsPasses":            {UnitNone, ThresholdUseEvidence},
		"gdsBackends":          {UnitNone, ThresholdUseEvidence},
		"gdsNvfsVersion":       {UnitNone, ThresholdUseEvidence},
		"cufileVersion":        {UnitNone, ThresholdUseEvidence},
		"gdsFirstFaultDevice":  {UnitNone, ThresholdUseEvidence},
		"gdsFirstFaultOffset":  {UnitNone, ThresholdUseEvidence},
		"gdsFirstFaultSide":    {UnitNone, ThresholdUseEvidence},
		// Multi-device iteration (docs/dev/multi-device.md). deviceCount is
		// the one a fleet gates; the spreads are ceilings gated
		// RequiredIfMeasurable; the rest is attribution and context.
		"deviceCount":                    {UnitNone, ThresholdUseAcceptance},
		"devicesVisible":                 {UnitNone, ThresholdUseEvidence},
		"devicesUnjudged":                {UnitNone, ThresholdUseAcceptance},
		"deviceWindowS":                  {UnitSeconds, ThresholdUseEvidence},
		"worstDeviceIndex":               {UnitNone, ThresholdUseEvidence},
		"worstDevicePciBusId":            {UnitNone, ThresholdUseEvidence},
		"deviceHomogeneous":              {UnitNone, ThresholdUseEvidence},
		"deviceConcurrency":              {UnitNone, ThresholdUseEvidence},
		"sustainedClockSpreadPct":        {UnitPercent, ThresholdUseAcceptance},
		"gemmThroughputSpreadPct":        {UnitPercent, ThresholdUseAcceptance},
		"fmaThroughputSpreadPct":         {UnitPercent, ThresholdUseAcceptance},
		"hostToDeviceBandwidthSpreadPct": {UnitPercent, ThresholdUseAcceptance},
		"throttleEvents":                 {UnitNone, ThresholdUseAcceptance},
		"throttledSamples":               {UnitNone, ThresholdUseAcceptance},
		"throttleReasonsMask":            {UnitNone, ThresholdUseEvidence},
		"unsupportedReads":               {UnitNone, ThresholdUseEvidence},
		"diagTestsFailed":                {UnitNone, ThresholdUseAcceptance},
		"deviceMemoryErrors":             {UnitNone, ThresholdUseAcceptance},
		"iterationsCompleted":            {UnitNone, ThresholdUseAcceptance},
		"samplesTaken":                   {UnitNone, ThresholdUseEvidence},
		"loadLaunches":                   {UnitNone, ThresholdUseEvidence},
		"loadThreads":                    {UnitNone, ThresholdUseEvidence},
		"loadItersPerLaunch":             {UnitNone, ThresholdUseEvidence},

		// Label-valued. Every one of these MUST be Evidence: their values are
		// not numbers, so a threshold on one fails closed on every node forever
		// and reads as a hardware verdict. Evidence is what makes an
		// authoring-time linter refuse the gate. Flipping any of them to
		// Acceptance would re-open exactly that hole, which is why they are
		// asserted here by name rather than left to review.
		"gpuName":                {UnitNone, ThresholdUseEvidence},
		"tcpTestInterface":       {UnitNone, ThresholdUseEvidence},
		"diskIoPath":             {UnitNone, ThresholdUseEvidence},
		"pciAddresses":           {UnitNone, ThresholdUseEvidence},
		"pciVendorIds":           {UnitNone, ThresholdUseEvidence},
		"pciDeviceIds":           {UnitNone, ThresholdUseEvidence},
		"acceleratorVendors":     {UnitNone, ThresholdUseEvidence},
		"acceleratorDrivers":     {UnitNone, ThresholdUseEvidence},
		"acceleratorModels":      {UnitNone, ThresholdUseEvidence},
		"acceleratorArchTargets": {UnitNone, ThresholdUseEvidence},
		"tcpMgmtInterface":       {UnitNone, ThresholdUseEvidence},
		"computeCap":             {UnitNone, ThresholdUseEvidence},
		"pciBusId":               {UnitNone, ThresholdUseEvidence},
		"driverVersion":          {UnitNone, ThresholdUseEvidence},
		"builtCudaArch":          {UnitNone, ThresholdUseEvidence},
		"forcedComputeCap":       {UnitNone, ThresholdUseEvidence},
		"migMode":                {UnitNone, ThresholdUseEvidence},
		"nvmlUnsupported":        {UnitNone, ThresholdUseEvidence},
		"configWarnings":         {UnitNone, ThresholdUseEvidence},
		"throttleReasons":        {UnitNone, ThresholdUseEvidence},
		"throttleClassification": {UnitNone, ThresholdUseEvidence},
		"pdWedgeSuspected":       {UnitNone, ThresholdUseEvidence},
		"idleClockLockSuspected": {UnitNone, ThresholdUseEvidence},
		"gfxTarget":              {UnitNone, ThresholdUseEvidence},
		"clockFloorBasis":        {UnitNone, ThresholdUseEvidence},
		// power-swing pulse mode.
		"powerSwingMode":            {UnitNone, ThresholdUseEvidence},
		"pulseSync":                 {UnitNone, ThresholdUseEvidence},
		"pulsePeriodMs":             {UnitMilliseconds, ThresholdUseEvidence},
		"pulseDutyPct":              {UnitPercent, ThresholdUseEvidence},
		"pulseSteps":                {UnitNone, ThresholdUseEvidence},
		"pulseMissedSteps":          {UnitNone, ThresholdUseEvidence},
		"pulseEdgesPerSecond":       {UnitNone, ThresholdUseEvidence},
		"pulseStepLagMaxMs":         {UnitMilliseconds, ThresholdUseEvidence},
		"pulseStepLagMeanMs":        {UnitMilliseconds, ThresholdUseEvidence},
		"pulsePowerOnW":             {UnitWatts, ThresholdUseEvidence},
		"pulsePowerOffW":            {UnitWatts, ThresholdUseEvidence},
		"pulsePowerDeltaW":          {UnitWatts, ThresholdUseEvidence},
		"pulsePowerDeltaMinDeviceW": {UnitWatts, ThresholdUseEvidence},
		"pulsePowerStepW":           {UnitWatts, ThresholdUseAcceptance},
		"pulseMinClockPct":          {UnitPercent, ThresholdUseEvidence},
		"pulseLostDevices":          {UnitNone, ThresholdUseAcceptance},
		"pulseCudaErrors":           {UnitNone, ThresholdUseEvidence},
		"pulseXidEvents":            {UnitNone, ThresholdUseAcceptance},
		"pulseXidUnattributed":      {UnitNone, ThresholdUseEvidence},
		"pulseEccUncorrected":       {UnitNone, ThresholdUseAcceptance},
		"pulsePowerCapDrops":        {UnitNone, ThresholdUseAcceptance},
		"pulseHwSlowdownEvents":     {UnitNone, ThresholdUseAcceptance},
		// power-swing pulse mode, Group start barrier.
		"syncBarrierRanks":            {UnitNone, ThresholdUseEvidence},
		"syncBarrierSkewBoundMs":      {UnitMilliseconds, ThresholdUseEvidence},
		"syncBarrierClockOffsetMaxMs": {UnitMilliseconds, ThresholdUseEvidence},
		"syncBarrierWaitMs":           {UnitMilliseconds, ThresholdUseEvidence},
		"pulseOnsetLagMs":             {UnitMilliseconds, ThresholdUseEvidence},
		"pulseOnsetSpreadMs":          {UnitMilliseconds, ThresholdUseEvidence},
		"pulseWindowStartUnixMs":      {UnitMilliseconds, ThresholdUseEvidence},
		"pulseWindowEndUnixMs":        {UnitMilliseconds, ThresholdUseEvidence},
		"pulsePowerPeakW":             {UnitWatts, ThresholdUseEvidence},
		"rackPulseShelfPeakW":         {UnitWatts, ThresholdUseEvidence},
		"rackPulseShelfToNodePeakPct": {UnitPercent, ThresholdUseEvidence},
		"rackPulseShelfSamples":       {UnitNone, ThresholdUseEvidence},
		"rackPulseAlignment":          {UnitNone, ThresholdUseEvidence},
		// power-swing.
		"swingTransitions":           {UnitNone, ThresholdUseEvidence},
		"swingWorstPostRampClockPct": {UnitPercent, ThresholdUseEvidence},
		"swingPeakRampPowerW":        {UnitWatts, ThresholdUseEvidence},
		"swingNewThrottleEvents":     {UnitNone, ThresholdUseEvidence},
		"swingNewThrottleReasons":    {UnitNone, ThresholdUseEvidence},
		"syncSteps":                  {UnitNone, ThresholdUseEvidence},
		"syncStepLagMaxMs":           {UnitMilliseconds, ThresholdUseEvidence},
		"syncStepLagMeanMs":          {UnitMilliseconds, ThresholdUseEvidence},
		"syncClockEstErrorMs":        {UnitMilliseconds, ThresholdUseEvidence},
		"syncClockMaxErrorMs":        {UnitMilliseconds, ThresholdUseEvidence},
		"fabricCountersSaturated":    {UnitNone, ThresholdUseAcceptance},
		"fabricSaturatedCounters":    {UnitNone, ThresholdUseEvidence},
		"fabricCounterStatus":        {UnitNone, ThresholdUseEvidence},
		"nicDrivers":                 {UnitNone, ThresholdUseEvidence},
		"rdmaHwCounters":             {UnitNone, ThresholdUseEvidence},
		"devlinkStatus":              {UnitNone, ThresholdUseEvidence},
		"devlinkReporters":           {UnitNone, ThresholdUseEvidence},
		"devlinkReportersUnhealthy":  {UnitNone, ThresholdUseAcceptance},
		"devlinkUnhealthyReporters":  {UnitNone, ThresholdUseEvidence},
		"devlinkHealthErrors":        {UnitNone, ThresholdUseAcceptance},
		"devlinkHealthRecoveries":    {UnitNone, ThresholdUseEvidence},
		"eccMode":                    {UnitNone, ThresholdUseEvidence},
		"eccSource":                  {UnitNone, ThresholdUseEvidence},
		"eccVendorConflict":          {UnitNone, ThresholdUseEvidence},
		"amdRasUnreadableFiles":      {UnitNone, ThresholdUseEvidence},
		// Per-block amdgpu RAS window deltas (#953), written out rather than
		// derived from AMDRASBlocks so a renamed block is a visible change.
		"amdRasUmcUeWindow": {UnitNone, ThresholdUseAcceptance}, "amdRasUmcCeWindow": {UnitNone, ThresholdUseAcceptance}, "amdRasUmcDeWindow": {UnitNone, ThresholdUseAcceptance},
		"amdRasSdmaUeWindow": {UnitNone, ThresholdUseAcceptance}, "amdRasSdmaCeWindow": {UnitNone, ThresholdUseAcceptance}, "amdRasSdmaDeWindow": {UnitNone, ThresholdUseAcceptance},
		"amdRasGfxUeWindow": {UnitNone, ThresholdUseAcceptance}, "amdRasGfxCeWindow": {UnitNone, ThresholdUseAcceptance}, "amdRasGfxDeWindow": {UnitNone, ThresholdUseAcceptance},
		"amdRasMmhubUeWindow": {UnitNone, ThresholdUseAcceptance}, "amdRasMmhubCeWindow": {UnitNone, ThresholdUseAcceptance}, "amdRasMmhubDeWindow": {UnitNone, ThresholdUseAcceptance},
		"amdRasAthubUeWindow": {UnitNone, ThresholdUseAcceptance}, "amdRasAthubCeWindow": {UnitNone, ThresholdUseAcceptance}, "amdRasAthubDeWindow": {UnitNone, ThresholdUseAcceptance},
		"amdRasPcieBifUeWindow": {UnitNone, ThresholdUseAcceptance}, "amdRasPcieBifCeWindow": {UnitNone, ThresholdUseAcceptance}, "amdRasPcieBifDeWindow": {UnitNone, ThresholdUseAcceptance},
		"amdRasHdpUeWindow": {UnitNone, ThresholdUseAcceptance}, "amdRasHdpCeWindow": {UnitNone, ThresholdUseAcceptance}, "amdRasHdpDeWindow": {UnitNone, ThresholdUseAcceptance},
		"amdRasXgmiWaflUeWindow": {UnitNone, ThresholdUseAcceptance}, "amdRasXgmiWaflCeWindow": {UnitNone, ThresholdUseAcceptance}, "amdRasXgmiWaflDeWindow": {UnitNone, ThresholdUseAcceptance},
		"amdRasDfUeWindow": {UnitNone, ThresholdUseAcceptance}, "amdRasDfCeWindow": {UnitNone, ThresholdUseAcceptance}, "amdRasDfDeWindow": {UnitNone, ThresholdUseAcceptance},
		"amdRasSmnUeWindow": {UnitNone, ThresholdUseAcceptance}, "amdRasSmnCeWindow": {UnitNone, ThresholdUseAcceptance}, "amdRasSmnDeWindow": {UnitNone, ThresholdUseAcceptance},
		"amdRasSemUeWindow": {UnitNone, ThresholdUseAcceptance}, "amdRasSemCeWindow": {UnitNone, ThresholdUseAcceptance}, "amdRasSemDeWindow": {UnitNone, ThresholdUseAcceptance},
		"amdRasMp0UeWindow": {UnitNone, ThresholdUseAcceptance}, "amdRasMp0CeWindow": {UnitNone, ThresholdUseAcceptance}, "amdRasMp0DeWindow": {UnitNone, ThresholdUseAcceptance},
		"amdRasMp1UeWindow": {UnitNone, ThresholdUseAcceptance}, "amdRasMp1CeWindow": {UnitNone, ThresholdUseAcceptance}, "amdRasMp1DeWindow": {UnitNone, ThresholdUseAcceptance},
		"amdRasFuseUeWindow": {UnitNone, ThresholdUseAcceptance}, "amdRasFuseCeWindow": {UnitNone, ThresholdUseAcceptance}, "amdRasFuseDeWindow": {UnitNone, ThresholdUseAcceptance},
		"amdRasMcaUeWindow": {UnitNone, ThresholdUseAcceptance}, "amdRasMcaCeWindow": {UnitNone, ThresholdUseAcceptance}, "amdRasMcaDeWindow": {UnitNone, ThresholdUseAcceptance},
		"amdRasVcnUeWindow": {UnitNone, ThresholdUseAcceptance}, "amdRasVcnCeWindow": {UnitNone, ThresholdUseAcceptance}, "amdRasVcnDeWindow": {UnitNone, ThresholdUseAcceptance},
		"amdRasJpegUeWindow": {UnitNone, ThresholdUseAcceptance}, "amdRasJpegCeWindow": {UnitNone, ThresholdUseAcceptance}, "amdRasJpegDeWindow": {UnitNone, ThresholdUseAcceptance},
		"amdRasIhUeWindow": {UnitNone, ThresholdUseAcceptance}, "amdRasIhCeWindow": {UnitNone, ThresholdUseAcceptance}, "amdRasIhDeWindow": {UnitNone, ThresholdUseAcceptance},
		"amdRasMpioUeWindow": {UnitNone, ThresholdUseAcceptance}, "amdRasMpioCeWindow": {UnitNone, ThresholdUseAcceptance}, "amdRasMpioDeWindow": {UnitNone, ThresholdUseAcceptance},
		"amdRasWorstCard":               {UnitNone, ThresholdUseEvidence},
		"amdRasUncorrectedWindow":       {UnitNone, ThresholdUseAcceptance},
		"amdRasDeferredWindow":          {UnitNone, ThresholdUseAcceptance},
		"amdBadPagesWindow":             {UnitNone, ThresholdUseAcceptance},
		"amdBadPagesOverThreshold":      {UnitNone, ThresholdUseAcceptance},
		"amdBadPageThreshold":           {UnitNone, ThresholdUseEvidence},
		"amdBadPageThresholdSource":     {UnitNone, ThresholdUseEvidence},
		"amdRasDeferred":                {UnitNone, ThresholdUseEvidence},
		"amdBadPagesTotal":              {UnitNone, ThresholdUseEvidence},
		"amdRasNonzeroBlocks":           {UnitNone, ThresholdUseEvidence},
		"amdRasWindowBlocks":            {UnitNone, ThresholdUseEvidence},
		"amdPcieLinkBelowMax":           {UnitNone, ThresholdUseEvidence},
		"amdVbiosVersion":               {UnitNone, ThresholdUseEvidence},
		"amdFwVersions":                 {UnitNone, ThresholdUseEvidence},
		"xidSource":                     {UnitNone, ThresholdUseEvidence},
		"xidSourceDetail":               {UnitNone, ThresholdUseEvidence},
		"xidLogDropped":                 {UnitNone, ThresholdUseEvidence},
		"xidWindowsWatched":             {UnitNone, ThresholdUseAcceptance},
		"xidPreexisting":                {UnitNone, ThresholdUseAcceptance},
		"nvmeSerialDigests":             {UnitNone, ThresholdUseEvidence},
		"bandwidthSteadyStateDeltaPct":  {UnitPercent, ThresholdUseEvidence},
		"randReadIops":                  {UnitNone, ThresholdUseAcceptance},
		"randReadP99LatencyUs":          {UnitMicroseconds, ThresholdUseAcceptance},
		"randReadQueueDepth":            {UnitNone, ThresholdUseEvidence},
		"managedMemoryBandwidthGBs":     {UnitGigabytesPerSecond, ThresholdUseAcceptance},
		"managedTriadStatus":            {UnitNone, ThresholdUseEvidence},
		"fmaSingleCoreGflops":           {UnitGigaflops, ThresholdUseAcceptance},
		"fmaAllCoreGflops":              {UnitGigaflops, ThresholdUseAcceptance},
		"fmaAvx512SingleCoreGflops":     {UnitGigaflops, ThresholdUseAcceptance},
		"fmaAvx512AllCoreGflops":        {UnitGigaflops, ThresholdUseAcceptance},
		"cpuBenchIsa":                   {UnitNone, ThresholdUseEvidence},
		"numaNodes":                     {UnitNone, ThresholdUseEvidence},
		"fmaNodeMinGflops":              {UnitGigaflops, ThresholdUseAcceptance},
		"fmaNodeMaxGflops":              {UnitGigaflops, ThresholdUseEvidence},
		"fmaNodeSpreadPct":              {UnitPercent, ThresholdUseAcceptance},
		"hostStreamTriadNodeMinGBs":     {UnitGigabytesPerSecond, ThresholdUseAcceptance},
		"hostStreamTriadNodeMaxGBs":     {UnitGigabytesPerSecond, ThresholdUseEvidence},
		"hostStreamTriadNodeSpreadPct":  {UnitPercent, ThresholdUseAcceptance},
		"cpuPackagePowerW":              {UnitWatts, ThresholdUseEvidence},
		"cpuPackageTempPeakC":           {UnitCelsius, ThresholdUseAcceptance},
		"cpuPackagePowerSource":         {UnitNone, ThresholdUseEvidence},
		"cpuTempSource":                 {UnitNone, ThresholdUseEvidence},
		"cpuThrottleEventsDelta":        {UnitNone, ThresholdUseAcceptance},
		"cpuCoreThrottleEventsDelta":    {UnitNone, ThresholdUseAcceptance},
		"cpuPackageThrottleEventsDelta": {UnitNone, ThresholdUseAcceptance},
		"cpuFreqMinMHz":                 {UnitMegahertz, ThresholdUseAcceptance},
		"cpuFreqMedianMHz":              {UnitMegahertz, ThresholdUseAcceptance},
		"cpuFreqMedianOfMaxPct":         {UnitPercent, ThresholdUseAcceptance},
		"cpuFreqSamples":                {UnitNone, ThresholdUseEvidence},
		"cpuMceCorrected":               {UnitNone, ThresholdUseAcceptance},
		"cpuMceUncorrected":             {UnitNone, ThresholdUseAcceptance},
		"cpuMceSource":                  {UnitNone, ThresholdUseEvidence},
		"cpuMceCorrectedPerHour":        {UnitNone, ThresholdUseAcceptance},
		"cpuMceUnattributed":            {UnitNone, ThresholdUseEvidence},
		"hostStreamCopyGBs":             {UnitGigabytesPerSecond, ThresholdUseAcceptance},
		"hostStreamScaleGBs":            {UnitGigabytesPerSecond, ThresholdUseAcceptance},
		"hostStreamAddGBs":              {UnitGigabytesPerSecond, ThresholdUseAcceptance},
		"hostStreamTriadGBs":            {UnitGigabytesPerSecond, ThresholdUseAcceptance},
		"cpuBenchThreads":               {UnitNone, ThresholdUseEvidence},
		"cpuSoakThroughputFloorPct":     {UnitPercent, ThresholdUseAcceptance},
		"cpuSoakWorkers":                {UnitNone, ThresholdUseEvidence},
		"cpuSoakWindows":                {UnitNone, ThresholdUseAcceptance},
		"diskSoakWriteFloorMBs":         {UnitMegabytesPerSecond, ThresholdUseAcceptance},
		"diskSoakReadFloorMBs":          {UnitMegabytesPerSecond, ThresholdUseAcceptance},
		"diskSoakVerifyErrors":          {UnitNone, ThresholdUseAcceptance},
		"diskSoakPasses":                {UnitNone, ThresholdUseAcceptance},
		"cpuBenchPerfCore":              {UnitNone, ThresholdUseEvidence},
		"streamArrayBytes":              {UnitNone, ThresholdUseEvidence},
		"streamArrayBasis":              {UnitNone, ThresholdUseEvidence},
		"streamStatus":                  {UnitNone, ThresholdUseEvidence},
		"fabricBandwidthGbps":           {UnitGigabitsPerSecond, ThresholdUseAcceptance},
		"fabricLatencyUs":               {UnitMicroseconds, ThresholdUseAcceptance},
		"fabricProvider":                {UnitNone, ThresholdUseEvidence},
		"linkRateGbps":                  {UnitGigabitsPerSecond, ThresholdUseAcceptance},
		"linkWidth":                     {UnitNone, ThresholdUseAcceptance},
		"linkState":                     {UnitNone, ThresholdUseEvidence},
		"smClockSteadyStateDeltaPct":    {UnitPercent, ThresholdUseEvidence},
		"kernelFatalErrors":             {UnitNone, ThresholdUseAcceptance},
		"kernelFatalErrorsPreexisting":  {UnitNone, ThresholdUseAcceptance},
		"kmsgAerUncorrectedEvents":      {UnitNone, ThresholdUseAcceptance},
		"kmsgEdacUeEvents":              {UnitNone, ThresholdUseAcceptance},
		"kmsgAerCorrectedEvents":        {UnitNone, ThresholdUseEvidence},
		"kmsgEdacCeEvents":              {UnitNone, ThresholdUseEvidence},
		"kmsgMceEvents":                 {UnitNone, ThresholdUseEvidence},
		"kmsgSxidEvents":                {UnitNone, ThresholdUseEvidence},
		"kmsgNvmeTimeoutEvents":         {UnitNone, ThresholdUseEvidence},
		"kmsgEventDetail":               {UnitNone, ThresholdUseEvidence},
		"kmsgLastSeq":                   {UnitNone, ThresholdUseEvidence},
		"kmsgMceUncorrectedEvents":      {UnitNone, ThresholdUseAcceptance},
		"kmsgMlx5HealthEvents":          {UnitNone, ThresholdUseEvidence},
		"kmsgSoftLockupEvents":          {UnitNone, ThresholdUseEvidence},
		"kmsgHungTaskEvents":            {UnitNone, ThresholdUseEvidence},
		"kmsgRcuStallEvents":            {UnitNone, ThresholdUseEvidence},
		"kmsgOomKillEvents":             {UnitNone, ThresholdUseEvidence},
		"kmsgThermalTripEvents":         {UnitNone, ThresholdUseEvidence},
		"cpuCount":                      {UnitNone, ThresholdUseAcceptance},
		"performanceCoreCount":          {UnitNone, ThresholdUseAcceptance},
		"memoryTotalGB":                 {UnitGigabytes, ThresholdUseAcceptance},
		"hcaCount":                      {UnitNone, ThresholdUseAcceptance},
		"driverBoundDeviceCount":        {UnitNone, ThresholdUseEvidence},
		"nvmeCount":                     {UnitNone, ThresholdUseAcceptance},
		"writeSteadyStateMBs":           {UnitMegabytesPerSecond, ThresholdUseAcceptance},
		"writeSteadyStateCov":           {UnitNone, ThresholdUseEvidence},
		"nvmeSmartDrives":               {UnitNone, ThresholdUseEvidence},
		"nvmeCriticalWarning":           {UnitNone, ThresholdUseAcceptance},
		"nvmeMediaErrors":               {UnitNone, ThresholdUseEvidence},
		"nvmeMediaErrorsDelta":          {UnitNone, ThresholdUseAcceptance},
		"nvmeTempC":                     {UnitCelsius, ThresholdUseAcceptance},
		"nvmeWearPct":                   {UnitPercent, ThresholdUseAcceptance},
		"nvmeAvailableSparePct":         {UnitPercent, ThresholdUseAcceptance},
		"nvmeUnsafeShutdowns":           {UnitNone, ThresholdUseEvidence},
		"nvmeErrorLogEntries":           {UnitNone, ThresholdUseEvidence},
		"nvmeFirmwareRevisions":         {UnitNone, ThresholdUseEvidence},
		"nvmeTotalCapacityGB":           {UnitGigabytes, ThresholdUseAcceptance},
		"pcieGpuLinksDegraded":          {UnitNone, ThresholdUseAcceptance},
		"pcieGpuLinkSpeedBelowMax":      {UnitNone, ThresholdUseEvidence},
		"pcieNicLinksDegraded":          {UnitNone, ThresholdUseAcceptance},
		"pcieNicLinkSpeedBelowMax":      {UnitNone, ThresholdUseEvidence},
		"pcieNvmeLinksDegraded":         {UnitNone, ThresholdUseAcceptance},
		"pcieNvmeLinkSpeedBelowMax":     {UnitNone, ThresholdUseEvidence},
		"pcieLinksDegraded":             {UnitNone, ThresholdUseAcceptance},
		"pcieLinkDetail":                {UnitNone, ThresholdUseEvidence},
		"pcieOtherLinksDegraded":        {UnitNone, ThresholdUseAcceptance},
		"pcieOtherLinkSpeedBelowMax":    {UnitNone, ThresholdUseEvidence},
		"pcieGpuLinksUnknown":           {UnitNone, ThresholdUseAcceptance},
		"pcieNicLinksUnknown":           {UnitNone, ThresholdUseAcceptance},
		"pcieNvmeLinksUnknown":          {UnitNone, ThresholdUseAcceptance},
		"pcieOtherLinksUnknown":         {UnitNone, ThresholdUseAcceptance},
		"pcieLinksUnknown":              {UnitNone, ThresholdUseAcceptance},
		"pcieLinkUnknownDetail":         {UnitNone, ThresholdUseEvidence},
		"pcieGpuLinkSpeedBelowExpected": {UnitNone, ThresholdUseEvidence},
		"pcieGpuLinkSpeedDetail":        {UnitNone, ThresholdUseEvidence},
		"ethPortCount":                  {UnitNone, ThresholdUseAcceptance},
		"ethPortsDown":                  {UnitNone, ThresholdUseAcceptance},
		"ethPortSpeedMinGbps":           {UnitGigabitsPerSecond, ThresholdUseAcceptance},
		"fabricLinkPortCount":           {UnitNone, ThresholdUseAcceptance},
		"fabricLinkPortsNotActive":      {UnitNone, ThresholdUseAcceptance},
		"fabricLinkPortsNotLinkUp":      {UnitNone, ThresholdUseAcceptance},
		"fabricLinkRateMinGbps":         {UnitGigabitsPerSecond, ThresholdUseAcceptance},
		"fabricLinkWidthMin":            {UnitNone, ThresholdUseAcceptance},
		"portsBelowExpectedSpeed":       {UnitNone, ThresholdUseAcceptance},
		"portDetail":                    {UnitNone, ThresholdUseEvidence},
		"pcieUpstreamLinksDegraded":     {UnitNone, ThresholdUseAcceptance},
		"pcieDevicesAerFatal":           {UnitNone, ThresholdUseAcceptance},
		"pcieDevicesAerNonfatal":        {UnitNone, ThresholdUseAcceptance},
		"pcieAerCorrectableTotal":       {UnitNone, ThresholdUseAcceptance},
		"pcieLinksBelowExpectedWidth":   {UnitNone, ThresholdUseAcceptance},
		"pcieUpstreamDetail":            {UnitNone, ThresholdUseEvidence},
		"pcieAerDetail":                 {UnitNone, ThresholdUseEvidence},
		"pcieExpectedWidthDetail":       {UnitNone, ThresholdUseEvidence},
		"ethRxCrcErrorsDelta":           {UnitNone, ThresholdUseAcceptance},
		"ethRxErrorsDelta":              {UnitNone, ThresholdUseAcceptance},
		"ethTxErrorsDelta":              {UnitNone, ThresholdUseAcceptance},
		"fabricLinkSymbolErrorsDelta":   {UnitNone, ThresholdUseAcceptance},
		"fabricLinkErrorRecoveryDelta":  {UnitNone, ThresholdUseAcceptance},
		"fabricLinkDownedDelta":         {UnitNone, ThresholdUseAcceptance},
		"fabricLinkRcvErrorsDelta":      {UnitNone, ThresholdUseAcceptance},
		// #948: the shared fabric counter reader.
		"fabricErrorDelta":                  {UnitNone, ThresholdUseAcceptance},
		"serverFabricErrorDelta":            {UnitNone, ThresholdUseAcceptance},
		"fabricErrorDetail":                 {UnitNone, ThresholdUseEvidence},
		"fabricPortsRead":                   {UnitNone, ThresholdUseEvidence},
		"fabricPauseFramesDelta":            {UnitNone, ThresholdUseEvidence},
		"fabricEcnMarkedDelta":              {UnitNone, ThresholdUseEvidence},
		"fabricCnpSentDelta":                {UnitNone, ThresholdUseEvidence},
		"fabricCnpHandledDelta":             {UnitNone, ThresholdUseEvidence},
		"fabricOutOfSequenceDelta":          {UnitNone, ThresholdUseEvidence},
		"fabricFecCorrectedBitsDelta":       {UnitNone, ThresholdUseEvidence},
		"fabricFecUncorrectableBlocksDelta": {UnitNone, ThresholdUseAcceptance},
		"fabricPreFecBer":                   {UnitNone, ThresholdUseAcceptance},
		"fabricSymbolErrorRate":             {UnitNone, ThresholdUseAcceptance},
		"fabricOpticModulesRead":            {UnitNone, ThresholdUseEvidence},
		"fabricOpticTempMaxC":               {UnitCelsius, ThresholdUseAcceptance},
		"fabricOpticTempRiseC":              {UnitCelsius, ThresholdUseAcceptance},
		"fabricOpticRxPowerMinDbm":          {UnitNone, ThresholdUseAcceptance},
		"fabricOpticTxBiasMaxMa":            {UnitNone, ThresholdUseEvidence},
		"fabricOpticAlarms":                 {UnitNone, ThresholdUseAcceptance},
		"fabricOpticWarnings":               {UnitNone, ThresholdUseAcceptance},
		"ethRxCrcErrorsTotal":               {UnitNone, ThresholdUseEvidence},
		"fabricLinkSymbolErrorsTotal":       {UnitNone, ThresholdUseEvidence},
		"phyWindowS":                        {UnitSeconds, ThresholdUseEvidence},
		"phyErrorDetail":                    {UnitNone, ThresholdUseEvidence},
		"cablingMismatches":                 {UnitNone, ThresholdUseAcceptance},
		"cablingPortsChecked":               {UnitNone, ThresholdUseAcceptance},
		"cablingPortsUnverified":            {UnitNone, ThresholdUseAcceptance},
		"cablingDetail":                     {UnitNone, ThresholdUseEvidence},
		"fecCorrectedBitsDelta":             {UnitNone, ThresholdUseAcceptance},
		"fecPcsSymbolErrorsDelta":           {UnitNone, ThresholdUseAcceptance},
		"fecCorrectedBlocksDelta":           {UnitNone, ThresholdUseAcceptance},
		"fecUncorrectableBlocksDelta":       {UnitNone, ThresholdUseAcceptance},
		"preFecBer":                         {UnitNone, ThresholdUseAcceptance},
		"fecPortsRead":                      {UnitNone, ThresholdUseEvidence},
		"fecPortsSkipped":                   {UnitNone, ThresholdUseEvidence},
		"opticModulesRead":                  {UnitNone, ThresholdUseAcceptance},
		"opticTempMaxC":                     {UnitCelsius, ThresholdUseAcceptance},
		"opticVccMinV":                      {UnitNone, ThresholdUseAcceptance},
		"opticRxPowerMinDbm":                {UnitNone, ThresholdUseAcceptance},
		"opticTxPowerMinDbm":                {UnitNone, ThresholdUseAcceptance},
		"opticTxBiasMaxMa":                  {UnitNone, ThresholdUseAcceptance},
		"opticAlarms":                       {UnitNone, ThresholdUseAcceptance},
		"opticWarnings":                     {UnitNone, ThresholdUseAcceptance},
		"opticModulesWithoutLaneData":       {UnitNone, ThresholdUseEvidence},
		"opticDetail":                       {UnitNone, ThresholdUseEvidence},
		"clockSynchronized":                 {UnitNone, ThresholdUseAcceptance},
		"clockOffsetAbsUs":                  {UnitMicroseconds, ThresholdUseAcceptance},
		"cmdlineMitigationsOff":             {UnitNone, ThresholdUseAcceptance},
		"cmdlineIsolcpus":                   {UnitNone, ThresholdUseAcceptance},
		"cmdlineHugepagesSet":               {UnitNone, ThresholdUseAcceptance},
		"cmdlineIommuOn":                    {UnitNone, ThresholdUseAcceptance},
		"cmdline":                           {UnitNone, ThresholdUseEvidence},
		"cmdlineDigest":                     {UnitNone, ThresholdUseEvidence},
		"acceleratorsNumaUnbound":           {UnitNone, ThresholdUseAcceptance},
		"cpuBoostEnabled":                   {UnitNone, ThresholdUseAcceptance},
		"cpuGovernors":                      {UnitNone, ThresholdUseEvidence},
		"cpuGovernorsDistinct":              {UnitNone, ThresholdUseAcceptance},
		"cpuMicrocode":                      {UnitNone, ThresholdUseEvidence},
		"cpuMicrocodeDistinct":              {UnitNone, ThresholdUseAcceptance},
		"cpuMicrocodeMin":                   {UnitNone, ThresholdUseAcceptance},
		"cpuModel":                          {UnitNone, ThresholdUseEvidence},
		"cpuOfflineCount":                   {UnitNone, ThresholdUseAcceptance},
		"cpuOnlineCount":                    {UnitNone, ThresholdUseAcceptance},
		"cpuPerformanceGovernorCount":       {UnitNone, ThresholdUseAcceptance},
		"cpuSocketCount":                    {UnitNone, ThresholdUseAcceptance},
		"cpuStepping":                       {UnitNone, ThresholdUseEvidence},
		"dimmConfiguredSpeeds":              {UnitNone, ThresholdUseEvidence},
		"dimmCount":                         {UnitNone, ThresholdUseAcceptance},
		"dimmManufacturers":                 {UnitNone, ThresholdUseEvidence},
		"dimmPartNumbers":                   {UnitNone, ThresholdUseEvidence},
		"dimmSerialDigests":                 {UnitNone, ThresholdUseEvidence},
		"dimmSizesMB":                       {UnitNone, ThresholdUseEvidence},
		"dimmSlotCount":                     {UnitNone, ThresholdUseAcceptance},
		"dimmTotalGB":                       {UnitGigabytes, ThresholdUseAcceptance},
		"dimmsBelowRatedSpeed":              {UnitNone, ThresholdUseAcceptance},
		"hugepageSizeKiB":                   {UnitNone, ThresholdUseEvidence},
		"hugepagesFree":                     {UnitNone, ThresholdUseAcceptance},
		"hugepagesReservedGB":               {UnitGigabytes, ThresholdUseAcceptance},
		"hugepagesTotal":                    {UnitNone, ThresholdUseAcceptance},
		"kernelTaintFaultBits":              {UnitNone, ThresholdUseAcceptance},
		"kernelTaintFlags":                  {UnitNone, ThresholdUseEvidence},
		"kernelTaintMask":                   {UnitNone, ThresholdUseAcceptance},
		"numaNodeCount":                     {UnitNone, ThresholdUseAcceptance},
		"numaNodeCpusMin":                   {UnitNone, ThresholdUseAcceptance},
		"smtActive":                         {UnitNone, ThresholdUseAcceptance},
		"transparentHugepages":              {UnitNone, ThresholdUseEvidence},
		"nvmeModels":                        {UnitNone, ThresholdUseEvidence},
		"nvmePciAddresses":                  {UnitNone, ThresholdUseEvidence},
		// gemm-sweep. The two labels are Evidence because their values are
		// words and a shape — a threshold is compared as a float64, so a gate on
		// either fails closed on every node forever while reading as a hardware
		// verdict.
		"achievedTflops":    {UnitTeraflops, ThresholdUseAcceptance},
		"wallTflops":        {UnitTeraflops, ThresholdUseEvidence},
		"kernelDutyPct":     {UnitPercent, ThresholdUseEvidence},
		"powerCapSamples":   {UnitNone, ThresholdUseEvidence},
		"maxRelativeError":  {UnitNone, ThresholdUseAcceptance},
		"gemmPrecision":     {UnitNone, ThresholdUseEvidence},
		"gemmShape":         {UnitNone, ThresholdUseEvidence},
		"nodeReady":         {UnitNone, ThresholdUseEvidence},
		"hostHealthVersion": {UnitNone, ThresholdUseEvidence},
		"hostHealthStage":   {UnitNone, ThresholdUseEvidence},
		"hostHealthPanic":   {UnitNone, ThresholdUseEvidence},
		// redfish-oob (#680). The labels are Evidence; every count and reading
		// a profile gates on is Acceptance.
		"psuCount":                         {UnitNone, ThresholdUseAcceptance},
		"psuUnhealthy":                     {UnitNone, ThresholdUseAcceptance},
		"psuRedundancyDegraded":            {UnitNone, ThresholdUseAcceptance},
		"psuImbalancePct":                  {UnitPercent, ThresholdUseAcceptance},
		"powerShelfUnhealthy":              {UnitNone, ThresholdUseAcceptance},
		"powerShelfPowerPeakW":             {UnitWatts, ThresholdUseEvidence},
		"fanUnhealthy":                     {UnitNone, ThresholdUseAcceptance},
		"powerShelfPhaseImbalancePct":      {UnitPercent, ThresholdUseAcceptance},
		"powerShelfVoltageImbalancePct":    {UnitPercent, ThresholdUseAcceptance},
		"psuInputOutOfRange":               {UnitNone, ThresholdUseAcceptance},
		"psuFirmwareVersions":              {UnitNone, ThresholdUseEvidence},
		"fanBelowLowerThreshold":           {UnitNone, ThresholdUseAcceptance},
		"sensorsBeyondThreshold":           {UnitNone, ThresholdUseAcceptance},
		"chassisPowerMaxW":                 {UnitWatts, ThresholdUseEvidence},
		"trayCoolantSupplyTempMaxC":        {UnitCelsius, ThresholdUseAcceptance},
		"trayCoolantReturnTempMaxC":        {UnitCelsius, ThresholdUseAcceptance},
		"inletTempMaxC":                    {UnitCelsius, ThresholdUseAcceptance},
		"sensorsCritical":                  {UnitNone, ThresholdUseAcceptance},
		"leakDetectorCount":                {UnitNone, ThresholdUseAcceptance},
		"leakDetectorsTriggered":           {UnitNone, ThresholdUseAcceptance},
		"leakDetectorFaults":               {UnitNone, ThresholdUseAcceptance},
		"cduUnhealthy":                     {UnitNone, ThresholdUseAcceptance},
		"coolantFlowMinLpm":                {UnitLitersPerMinute, ThresholdUseAcceptance},
		"coolantDeltaTMaxC":                {UnitCelsius, ThresholdUseAcceptance},
		"coolantSupplyTempMaxC":            {UnitCelsius, ThresholdUseAcceptance},
		"selCriticalNew":                   {UnitNone, ThresholdUseAcceptance},
		"selWarningNew":                    {UnitNone, ThresholdUseAcceptance},
		"redfishSamples":                   {UnitNone, ThresholdUseAcceptance},
		"redfishSampleFailures":            {UnitNone, ThresholdUseAcceptance},
		"redfishOffHostLinks":              {UnitNone, ThresholdUseEvidence},
		"redfishVersion":                   {UnitNone, ThresholdUseEvidence},
		"redfishFirmwareInventory":         {UnitNone, ThresholdUseEvidence},
		"redfishFirmwareComponents":        {UnitNone, ThresholdUseEvidence},
		"redfishFirmwareInventoryUnstable": {UnitNone, ThresholdUseEvidence},
		"redfishOemVendors":                {UnitNone, ThresholdUseEvidence},
		// node-cycle (#764).
		"cyclesCompleted":    {UnitNone, ThresholdUseAcceptance},
		"cycleFailures":      {UnitNone, ThresholdUseAcceptance},
		"cycleReadyMaxS":     {UnitSeconds, ThresholdUseAcceptance},
		"linkFlapsCompleted": {UnitNone, ThresholdUseAcceptance},
		"linkFlapFailures":   {UnitNone, ThresholdUseAcceptance},
		"linkRetrainMaxS":    {UnitSeconds, ThresholdUseAcceptance},
		"linkRetrainMeanS":   {UnitSeconds, ThresholdUseAcceptance},
		"linkErrorsDelta":    {UnitNone, ThresholdUseAcceptance},
		// thermal cycling soak (#943), written by the operator.
		"thermalCyclesCompleted": {UnitNone, ThresholdUseAcceptance},
		"thermalSwingMinC":       {UnitCelsius, ThresholdUseAcceptance},
		"thermalEccGrowth":       {UnitNone, ThresholdUseAcceptance},
		// Accelerator modes: host-health judges them against
		// BURNIN_ACCELERATOR_MODES, fingerprint-probe records the sysfs half.
		// Labels and evidence counts, never gates.
		"ccMode":                       {UnitNone, ThresholdUseEvidence},
		"virtualizationMode":           {UnitNone, ThresholdUseEvidence},
		"computePartition":             {UnitNone, ThresholdUseEvidence},
		"memoryPartition":              {UnitNone, ThresholdUseEvidence},
		"acceleratorModesUndeclared":   {UnitNone, ThresholdUseEvidence},
		"acceleratorComputePartitions": {UnitNone, ThresholdUseEvidence},
		"acceleratorMemoryPartitions":  {UnitNone, ThresholdUseEvidence},
		"acceleratorVirtualFunctions":  {UnitNone, ThresholdUseEvidence},
		"acceleratorSriovVfsEnabled":   {UnitNone, ThresholdUseEvidence},
		"deviceParts":                  {UnitNone, ThresholdUseEvidence},
	}
	// Firmware inventory and manifest conformance (fingerprint-probe,
	// pkg/verdict.ApplyManifest). Assigned rather than listed above: the
	// literal is long-lived and widely edited, and nvmeFirmwareRevisions is
	// also listed there by the disk-io NVMe change, where a duplicate key in
	// a map literal would not compile. See metrics_shared.go.
	for _, name := range []string{
		"biosVersion",
		"biosVendor",
		"biosDate",
		"systemVendor",
		"systemProductName",
		"boardVendor",
		"boardName",
		"systemSerialDigest",
		"boardSerialDigest",
		"bmcFirmwareVersion",
		"gpuVbiosVersions",
		"gpuInforomVersions",
		"gpuSerialDigests",
		"gpuBoardPartNumbers",
		"cudaVersion",
		"nicFirmwareVersions",
		"nvmeFirmwareRevisions",
		"manifestDetail",
		"gpuUuidDigests",
		"biosSettingsNotReadable",
		"inventoryChangeDetail",
	} {
		want[name] = struct {
			unit Unit
			use  ThresholdUse
		}{UnitNone, ThresholdUseEvidence}
	}
	for _, name := range []string{
		"gpuVbiosMixed",
		"gpuInforomMixed",
		"nicFirmwareMixed",
		"nvmeFirmwareMixed",
		"manifestNonConformant",
		"biosVersionConformant",
		"bmcFirmwareVersionConformant",
		"gpuVbiosVersionsConformant",
		"gpuInforomVersionsConformant",
		"nicFirmwareVersionsConformant",
		"nvmeFirmwareRevisionsConformant",
		"uefiBoot",
		"inventoryChangedComponents",
		"fingerprintDrifted",
		"secureBootEnabled",
		"secureBootSetupMode",
		"iommuEnabled",
	} {
		want[name] = struct {
			unit Unit
			use  ThresholdUse
		}{UnitNone, ThresholdUseAcceptance}
	}
	// Firmware inventory and manifest conformance (fingerprint-probe,
	// pkg/verdict.ApplyManifest). Assigned rather than listed above: the
	// literal is long-lived and widely edited, and nvmeFirmwareRevisions is
	// also listed there by the disk-io NVMe change, where a duplicate key in
	// a map literal would not compile. See metrics_shared.go.
	for _, name := range []string{
		"biosVersion",
		"biosVendor",
		"biosDate",
		"systemVendor",
		"systemProductName",
		"boardVendor",
		"boardName",
		"systemSerialDigest",
		"boardSerialDigest",
		"bmcFirmwareVersion",
		"gpuVbiosVersions",
		"gpuInforomVersions",
		"gpuSerialDigests",
		"gpuBoardPartNumbers",
		"cudaVersion",
		"nicFirmwareVersions",
		"nvmeFirmwareRevisions",
		"manifestDetail",
	} {
		want[name] = struct {
			unit Unit
			use  ThresholdUse
		}{UnitNone, ThresholdUseEvidence}
	}
	for _, name := range []string{
		"gpuVbiosMixed",
		"gpuInforomMixed",
		"nicFirmwareMixed",
		"nvmeFirmwareMixed",
		"manifestNonConformant",
		"biosVersionConformant",
		"bmcFirmwareVersionConformant",
		"gpuVbiosVersionsConformant",
		"gpuInforomVersionsConformant",
		"nicFirmwareVersionsConformant",
		"nvmeFirmwareRevisionsConformant",
	} {
		want[name] = struct {
			unit Unit
			use  ThresholdUse
		}{UnitNone, ThresholdUseAcceptance}
	}

	// Kernel, amdgpu and ROCm versions (fingerprint-probe) and PSU, power-shelf,
	// CPLD and NVSwitch firmware (redfish-oob) as manifest keys (#955).
	for _, name := range []string{
		"kernelRelease", "amdgpuDriverVersion", "rocmVersion",
		"psuFirmwareVersions", "powerShelfFirmwareVersions", "cpldFirmwareVersions", "nvswitchFirmwareVersions",
	} {
		want[name] = struct {
			unit Unit
			use  ThresholdUse
		}{UnitNone, ThresholdUseEvidence}
		want[name+"Conformant"] = struct {
			unit Unit
			use  ThresholdUse
		}{UnitNone, ThresholdUseAcceptance}
	}

	// The cross-segment reference and trend metrics are asserted separately so
	// this table's column alignment is not widened by their long names.
	for name, w := range map[string]struct {
		unit Unit
		use  ThresholdUse
	}{
		"referenceDigest":                 {UnitNone, ThresholdUseAcceptance},
		"referenceChecked":                {UnitNone, ThresholdUseAcceptance},
		"referenceDrift":                  {UnitNone, ThresholdUseAcceptance},
		"referenceSeed":                   {UnitNone, ThresholdUseEvidence},
		"referenceDeviceDigests":          {UnitNone, ThresholdUseEvidence},
		"referenceDriftDevices":           {UnitNone, ThresholdUseEvidence},
		"referenceDriftWorstDeviceIndex":  {UnitNone, ThresholdUseEvidence},
		"throughputSlopePctPerHour":       {UnitNone, ThresholdUseAcceptance},
		"throughputSlopeWorstDeviceIndex": {UnitNone, ThresholdUseEvidence},
		"throughputSlopeState":            {UnitNone, ThresholdUseEvidence},
		"tempSlopePctPerHour":             {UnitNone, ThresholdUseAcceptance},
		"tempSlopeWorstDeviceIndex":       {UnitNone, ThresholdUseEvidence},
		"tempSlopeState":                  {UnitNone, ThresholdUseEvidence},
		"clockSlopePctPerHour":            {UnitNone, ThresholdUseAcceptance},
		"clockSlopeWorstDeviceIndex":      {UnitNone, ThresholdUseEvidence},
		"clockSlopeState":                 {UnitNone, ThresholdUseEvidence},
	} {
		want[name] = w
	}

	for name, w := range want {
		m, ok := Lookup(name)
		if !ok {
			t.Errorf("metric %q is not registered; a consumer expecting it would store nothing", name)
			continue
		}
		if m.Unit != w.unit {
			t.Errorf("metric %q has unit %q, want %q", name, m.Unit, w.unit)
		}
		if m.ThresholdUse != w.use {
			t.Errorf("metric %q has ThresholdUse %q, want %q", name, m.ThresholdUse, w.use)
		}
	}

	// Catches the reverse drift: a name added to the registry but never
	// declared here has not been reviewed as a cross-boundary commitment.
	for _, name := range Registered() {
		if nodeMetrics[name] {
			continue // promised by TestNodeMetricsConsumersDependOn
		}
		if _, ok := want[name]; !ok {
			t.Errorf("registry contains %q but this test does not; every canonical name is a promise to a consumer, so add it here deliberately", name)
		}
	}
}

func TestSafeToThresholdOn(t *testing.T) {
	// A liveness signal. Gating on a single unwarmed launch produces a verdict
	// that looks like a hardware judgement and is not one.
	if SafeToThresholdOn("throughputTflops") {
		t.Error("throughputTflops is documented as unsafe to threshold on but SafeToThresholdOn said yes")
	}
	// The sustained figure is a real benchmark. If these two shared a name,
	// one of them would be wrong, which is why they do not.
	if !SafeToThresholdOn("sustainedThroughputTflops") {
		t.Error("sustainedThroughputTflops is a benchmark figure and must remain thresholdable")
	}
	// A nameplate constant identifies the SKU, not its health.
	if SafeToThresholdOn("ratedBoostClockMHz") {
		t.Error("ratedBoostClockMHz is a nameplate constant; gating on it fails a heterogeneous fleet for no hardware reason")
	}
	if !SafeToThresholdOn("busBandwidthGBs") {
		t.Error("busBandwidthGBs is the metric NCCL acceptance exists to gate on")
	}
	// The registry is an open world: a third-party runner's own measurement is
	// its author's to threshold on, not ours to forbid.
	if !SafeToThresholdOn("someVendorSpecificGBs") {
		t.Error("an unregistered metric was refused; that would forbid every threshold on every third-party runner")
	}
}

// A registered metric that was never classified must not be reported as safe:
// the registry having no opinion is not the same as the metric being sound to
// gate a fleet on. The registry test forbids this state, so it is constructed
// directly here.
func TestSafeToThresholdOn_UnclassifiedRegisteredMetricFailsClosed(t *testing.T) {
	m := Metric{Name: "someUnclassifiedGBs", Unit: UnitGigabytesPerSecond}
	if m.SafeToThresholdOn() {
		t.Error("an unclassified registry entry reported itself safe to threshold on")
	}
}

func TestValidateMetricName(t *testing.T) {
	valid := []string{
		"bandwidthGbps", "busBandwidthGBs", "eccErrors", "nonfiniteCount",
		// Unregistered but well-formed: a runner must be able to report a new
		// measurement without a release of this package.
		"someNewThingGBs", "widgets",
	}
	for _, n := range valid {
		if err := ValidateMetricName(n); err != nil {
			t.Errorf("ValidateMetricName(%q) = %v, want nil", n, err)
		}
	}

	invalid := []string{
		"",               // empty
		"BandwidthGbps",  // not lowerCamelCase
		"bandwidth_gbps", // snake_case is the runner's wire format, not canonical
		"bandwidth-gbps", // punctuation
		"bandwidth gbps", // space
	}
	for _, n := range invalid {
		if err := ValidateMetricName(n); err == nil {
			t.Errorf("ValidateMetricName(%q) = nil, want an error", n)
		}
	}
}

func TestValidateMetricsReportsEveryOffender(t *testing.T) {
	err := ValidateMetrics(map[string]string{
		"bandwidthGbps": "180",
		"bad_one":       "1",
		"AnotherBadOne": "2",
	})
	if err == nil {
		t.Fatal("ValidateMetrics returned nil for a map containing two malformed names")
	}
	// A runner author fixing names should see all of them at once.
	for _, want := range []string{"bad_one", "AnotherBadOne"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q does not mention offending name %q", err, want)
		}
	}
}

// The combining rules that are wrong in a way nothing else would catch.
//
// Each of these is a metric where the obvious choice silently corrupts a verdict
// across repeated windows, so they are asserted by name rather than left to the
// self-consistency check.
func TestAggregationOfTheEasilyMistakenMetrics(t *testing.T) {
	cases := map[string]struct {
		want Aggregation
		why  string
	}{
		// LIFETIME totals. The runner reports these absolutely, not per window,
		// so Sum multiplies them by the number of windows — a node with 4
		// remapped rows reads as 12 after a three-segment soak and is condemned
		// for damage it does not have. runners/host-health/README.md is the
		// source: "Damage is lifetime, events are windowed."
		"eccUncorrectedLifetime": {AggLast, "NVML reports the aggregate since reset, not the window"},
		"eccCorrectedLifetime":   {AggLast, "NVML reports the aggregate since reset, not the window"},
		"remappedRows":           {AggLast, "likewise a lifetime total"},

		// The soak family's eccErrors is the OTHER measurand: the difference of
		// the volatile counters across its own load window (#628, #752). Last
		// would show a segmented soak only its final window's errors.
		"eccErrors":           {AggSum, "a per-window delta, so segments add"},
		"eccCorrected":        {AggSum, "its corrected half, a delta too"},
		"eccUncorrected":      {AggSum, "its uncorrected half, a delta too"},
		"remappedRowsFailure": {AggLast, "current state, not an event: summing windows would count one outstanding failure once per window"},
		"remappedRowsPending": {AggLast, "current state, not an event"},

		// WINDOWED events from the same runner, which DO sum.
		"xidEvents":                {AggSum, "counted from the kernel log over the window"},
		"testsWarned":              {AggSum, "a count of subtests, summed across the node"},
		"diagPulseTestPassed":      {AggMin, "a 0/1 pass flag: the worst window decides, so one failed segment is not averaged away"},
		"diagMemtestPassed":        {AggMin, "a 0/1 pass flag: the worst window decides, so one failed segment is not averaged away"},
		"lastXidCode":              {AggLast, "a state, not a count: the last code the device reports"},
		"pcieReplayErrors":         {AggSum, "differenced over the window"},
		"pcieAerFatal":             {AggSum, "differenced over the window"},
		"eccDbeTotal":              {AggSum, "dcgm-diag differences DCGM's aggregate over its window"},
		"nicLinkDownEvents":        {AggSum, "differenced over the window"},
		"tcpRetransmits":           {AggSum, "a per-window count of retransmitted segments"},
		"tcpRetransmitRate":        {AggMax, "a ceiling: the worst window's rate describes the path, and a mean would average a bad window away"},
		"tcpStreams":               {AggLast, "context for the last window's throughput; summing it multiplies the stream count"},
		"serverLinkErrorEvents":    {AggSum, "a per-window delta, so segments add"},
		"fabricRailsRead":          {AggLast, "how many rails the last window read; summing it multiplies the node's rails"},
		"serverFabricRailsRead":    {AggLast, "how many server rails were read; summing it multiplies the node's rails"},
		"ioErrors":                 {AggSum, "a per-window count of I/O errors"},
		"soakFailedIterations":     {AggSum, "windows that failed, summed across segments"},
		"soakConnectFailures":      {AggSum, "windows refused at the control port, summed across segments"},
		"soakConnectRetries":       {AggSum, "refused attempts a later try recovered, summed across segments"},
		"fabricErrorDelta":         {AggSum, "a delta over each segment's measurement, so segments add (#948)"},
		"serverFabricErrorDelta":   {AggSum, "likewise, from a Pair's server end"},
		"fabricPreFecBer":          {AggMax, "a ceiling: the worst segment's rate describes the link"},
		"fabricOpticRxPowerMinDbm": {AggMin, "a floor: the weakest segment's light describes the optic"},
		"fabricPortsRead":          {AggLast, "how many ports the last segment read; summing multiplies the node's ports"},
		"soakIterations":           {AggSum, "windows attempted, summed across segments"},
		"soakServerRestarts":       {AggSum, "likewise, from the server end"},
		"linkErrorEvents":          {AggSum, "a per-window DELTA, so segments add"},
		"minBandwidthGbps":         {AggMin, "the worst window across the whole soak"},
		"p1BandwidthGbps":          {AggMin, "likewise, one percentile up"},
		"meanBandwidthGbps":        {AggLast, "a mean of means is not a mean; the last segment's is the honest one"},
		"bandwidthStdDevGbps":      {AggMax, "the widest spread any segment saw"},
		"acceleratorCount":         {AggLast, "an inventory fact, not a per-window count"},
		"nicRxErrors":              {AggSum, "differenced over the window"},
		"nicTxErrors":              {AggSum, "differenced over the window"},
		"nicRxCrcErrors":           {AggSum, "differenced over the window"},
		"nicRxMissedErrors":        {AggSum, "differenced over the window"},
		"nicTempC":                 {AggMax, "the hottest window describes the part"},
		"forwardMinBandwidthGbps":  {AggMin, "the worst forward window across the whole soak"},
		"reverseMinBandwidthGbps":  {AggMin, "likewise, in the other direction"},
		"directionImbalancePct":    {AggMax, "a ceiling: the widest gap any segment saw between the directions"},
		"railBandwidthSpreadPct":   {AggMax, "a ceiling: the widest spread across rails any segment saw"},
		"railsSoaked":              {AggLast, "how many rail pairs the last segment rotated across; summing multiplies the node's rails"},
		"worstRail":                {AggLast, "names the LAST segment's worst rail"},
		"thermalViolationS":        {AggSum, "a driver counter differenced over the window, so segments add"},
		"minPcieLinkWidth":         {AggMin, "the narrowest the link trained in any window"},
		// The device fold happens INSIDE a window; across windows these are
		// facts about the last one, and the spreads are ceilings.
		"deviceCount":             {AggMin, "a device missing from ANY window was not burned in for the whole soak; Last would hide it unless it was the final window, Sum would multiply the board"},
		"worstDeviceIndex":        {AggAttribution, "names the device behind the aggregate's figure, from the same window"},
		"worstDevicePciBusId":     {AggAttribution, "travels with worstDeviceIndex, or the slot and the index disagree"},
		"deviceWindowS":           {AggLast, "one device's window, the same every segment"},
		"devicesUnjudged":         {AggMax, "a device set aside in ANY window was not judged for the whole soak"},
		"sustainedClockSpreadPct": {AggMax, "the worst window's spread describes the board"},
		"gemmThroughputSpreadPct": {AggMax, "likewise"},

		// A floor: the WORST window is the verdict. A soak holding 83% for
		// eleven hours and 40% for one hour is a part that dropped to 40%, and
		// Max or Last would certify the drop away.
		"sustainedClockPct":        {AggMin, "the worst window describes the part"},
		"bandwidthGbps":            {AggMin, "likewise — the slowest window is the link"},
		"peerReadBandwidthGBs":     {AggMin, "the worst cell of the matrix is the fabric"},
		"peerWriteBandwidthGBs":    {AggMin, "likewise, in the other direction"},
		"peerReadBandwidthMaxGBs":  {AggMax, "the best cell; its distance from the min is the signal"},
		"peerWriteBandwidthMaxGBs": {AggMax, "likewise"},
		"tcpThroughputGbps":        {AggMin, "the slowest window is the path"},
		"tcpRttUs":                 {AggMax, "the worst round-trip is the one that hurts a collective"},

		// A ceiling, the same reasoning inverted.
		"gpuTempC":  {AggMax, "peak across the whole soak, not the last segment"},
		"latencyUs": {AggMax, "the worst window's latency is the one a job feels"},

		// A nameplate constant. Summing it is nonsense; Min or Max merely hide
		// that it never varied.
		"ratedBoostClockMHz": {AggLast, "a per-SKU constant read back from the driver"},
		"gpuName":            {AggLast, "an identity, not a measurement"},
	}
	for name, c := range cases {
		m, ok := Lookup(name)
		if !ok {
			t.Errorf("%q is not registered", name)
			continue
		}
		if m.Aggregation != c.want {
			t.Errorf("%s aggregates %q, want %q — %s", name, m.Aggregation, c.want, c.why)
		}
	}
}

// An unregistered name aggregates Last: the registry is an open world, and
// inventing Sum or Min semantics for a name nothing has declared would be this
// operator deciding what somebody else's measurement means, silently.
func TestUnregisteredMetricAggregatesLast(t *testing.T) {
	if got := AggregationFor("someThirdPartyReading"); got != AggLast {
		t.Errorf("AggregationFor(unregistered) = %q, want %q", got, AggLast)
	}
	if got := AggregationFor("miscompares"); got != AggSum {
		t.Errorf("AggregationFor(registered) = %q, want %q", got, AggSum)
	}
}

// TestSpreadMetricsAreRegisteredCeilings holds SpreadMetrics to the registry.
//
// The set exists so verdict.ValidateThresholdsForKind can say, at authoring
// time, that a Required gate on a spread fails every single-device node
// forever. A member the registry does not know, or knows as something other
// than an Acceptance ceiling in Pct, would make that advice wrong in the
// direction that matters — and the two would drift silently, because nothing
// else reads the set.
func TestSpreadMetricsAreRegisteredCeilings(t *testing.T) {
	if len(SpreadMetrics) == 0 {
		t.Fatal("SpreadMetrics is empty; if the spreads were removed, remove this guard with them")
	}
	for _, name := range SpreadMetrics {
		m, ok := Lookup(name)
		if !ok {
			t.Errorf("SpreadMetrics names %q, which is not registered", name)
			continue
		}
		if m.Unit != UnitPercent {
			t.Errorf("spread %q has unit %q, want Pct — a spread is (best − worst) / best × 100", name, m.Unit)
		}
		if m.Aggregation != AggMax {
			t.Errorf("spread %q aggregates %q, want Max — the worst window's spread describes the board", name, m.Aggregation)
		}
		if m.ThresholdUse != ThresholdUseAcceptance {
			t.Errorf("spread %q is %q, want Acceptance — a fleet gates homogeneity with LessThanOrEqual", name, m.ThresholdUse)
		}
		if !IsSpreadMetric(name) {
			t.Errorf("IsSpreadMetric(%q) = false for a member of SpreadMetrics", name)
		}
		if !strings.Contains(m.Description, "n/a") || !strings.Contains(m.Description, "RequiredIfMeasurable") {
			t.Errorf("spread %q's description does not say it is n/a on a single-device node and must be gated RequiredIfMeasurable; that is the one thing an author reading it needs to know", name)
		}
	}
	// And the inverse: a registered name that looks like a spread must be in
	// the set, or the linter stops applying to it.
	for _, name := range Registered() {
		if strings.HasSuffix(name, "SpreadPct") && !IsSpreadMetric(name) {
			t.Errorf("%q is registered and named like a spread but is not in SpreadMetrics; the applicability lint would not see it", name)
		}
	}
}

// TestAttributionSubjectsAreOrderedRegisteredMetrics holds the attribution
// table to the registry. A subject that is unregistered, or that has no order
// (Last), would give the soak fold nothing to follow, and the attribution
// would silently fall back to naming the last window's device.
func TestAttributionSubjectsAreOrderedRegisteredMetrics(t *testing.T) {
	for kind, name := range attributionSubjects {
		m, ok := Lookup(name)
		if !ok {
			t.Errorf("AttributionSubject(%q) = %q, which is not registered", kind, name)
			continue
		}
		switch m.Aggregation {
		case AggMin, AggMax:
		case AggSum:
			// compute-smoke's subject is a count, and compute-smoke is
			// burst-only, so it is never folded across windows. A kind that can
			// be segmented must attribute an ordered figure.
			if !kind.BurstOnly() {
				t.Errorf("AttributionSubject(%q) = %q aggregates Sum; a segmentable kind needs a Min or Max subject for the attribution to follow", kind, name)
			}
		default:
			t.Errorf("AttributionSubject(%q) = %q aggregates %q; an attribution can only follow a Min or a Max", kind, name, m.Aggregation)
		}
	}
	for _, name := range Registered() {
		m, _ := Lookup(name)
		if m.Aggregation == AggAttribution && m.ThresholdUse != ThresholdUseEvidence {
			t.Errorf("%q aggregates Attribution but is %q; an identity is evidence, never a gate", name, m.ThresholdUse)
		}
	}
}

// TestRetiredNamesPointAtRegisteredReplacements: the linter tells an author to
// write the replacement instead, so the replacement must be a name the
// registry knows and the retired one must not be what the kind still emits.
func TestRetiredNamesPointAtRegisteredReplacements(t *testing.T) {
	for kind, names := range retiredNames {
		for old, repl := range names {
			if _, ok := Lookup(repl); !ok {
				t.Errorf("%s: retired %q points at %q, which is not registered", kind, old, repl)
			}
			if old == repl {
				t.Errorf("%s: %q is retired in favour of itself", kind, old)
			}
		}
	}
	if r, ok := ReplacementFor(KindHostHealth, "eccErrors"); !ok || r != "eccUncorrectedLifetime" {
		t.Errorf("ReplacementFor(host-health, eccErrors) = %q, %v; want eccUncorrectedLifetime", r, ok)
	}
	if _, ok := ReplacementFor(KindGPUBurn, "eccErrors"); ok {
		t.Error("eccErrors is retired for gpu-burn, which still emits it as its window delta")
	}
}

// The active-NVLink floor is reported once, as p2pActiveLinksMin: the per-link
// health reader feeds that metric rather than registering a second name for
// the same count.
func TestActiveNVLinkCountHasOneName(t *testing.T) {
	if _, ok := Lookup("p2pActiveLinksMin"); !ok {
		t.Fatal("p2pActiveLinksMin is not registered")
	}
	if _, ok := Lookup("nvlinkActiveLinksMin"); ok {
		t.Error("nvlinkActiveLinksMin duplicates p2pActiveLinksMin")
	}
}
