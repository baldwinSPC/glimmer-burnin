// Command redfish-oob is the entrypoint of the runner image for the
// "redfish-oob" TestKind: an OUT-OF-BAND read of a BMC or rack manager over
// Redfish, polled for the test's window.
//
// What it sees that no in-band runner can: power-supply and power-shelf health,
// PSU redundancy, load balance and input, shelf phase balance, fan failures and
// fans below their own thresholds, sensors past their own critical thresholds,
// inlet temperature, chassis power, CDU health, coolant flow and temperature,
// leak detectors, and the BMC's own event logs. See rack.go for the rack reads.
//
// Rules, each the project's general rule applied here:
//
//  1. It decides NOTHING. Every reading is reported and the profile's
//     thresholds decide. There is no built-in limit on a flow, a temperature or
//     an imbalance, because none of those numbers is the same on two racks.
//     The exit code is 0 whenever the BMC was read.
//
//  2. Exit 3 when the BMC could not be read at all — bad endpoint, TLS failure,
//     refused credentials, no sample succeeded. That is an unjudged node, never
//     a failed one. There is no skip: a configured BMC either answers or it
//     does not.
//
//  3. `n/a` for a class the service does not have (no leak detection, no
//     CDU); the key OMITTED when the service has it but every read of it
//     failed. A class read in some samples and not others reports the samples
//     that succeeded, and redfishSampleFailures says how many did not.
//
//  4. Credentials go to one host. See client.go.
//
// Dependencies: the standard library only (the image build is a throwaway
// module with GOPROXY=off).
package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"runtime/debug"
	"sort"
	"strconv"
	"strings"
	"time"
)

const (
	exitPass  = 0
	exitError = 3
)

const (
	defaultPollSeconds = 30
	minPollSeconds     = 5
	defaultDuration    = 300
)

type config struct {
	endpoint string
	username string
	password string
	caPEM    string
	duration time.Duration
	poll     time.Duration
	now      func() time.Time
	sleep    func(context.Context, time.Duration)
}

func configFromEnv() config {
	poll := envInt("BURNIN_REDFISH_POLL_SECONDS", defaultPollSeconds)
	if poll < minPollSeconds {
		logf("BURNIN_REDFISH_POLL_SECONDS=%d is below %d; using %d", poll, minPollSeconds, minPollSeconds)
		poll = minPollSeconds
	}
	return config{
		endpoint: os.Getenv("BURNIN_REDFISH_ENDPOINT"),
		username: os.Getenv("BURNIN_REDFISH_USERNAME"),
		password: os.Getenv("BURNIN_REDFISH_PASSWORD"),
		caPEM:    os.Getenv("BURNIN_REDFISH_CA_BUNDLE"),
		duration: time.Duration(envInt("BURNIN_DURATION_SECONDS", defaultDuration)) * time.Second,
		poll:     time.Duration(poll) * time.Second,
		now:      time.Now,
		sleep: func(ctx context.Context, d time.Duration) {
			select {
			case <-ctx.Done():
			case <-time.After(d):
			}
		},
	}
}

func main() {
	os.Exit(run(context.Background(), configFromEnv(), os.Stdout))
}

func errorOut(w io.Writer, format string, args ...any) int {
	fmt.Fprintf(w, "REDFISH_OOB_ERROR: %s\n", sanitize(fmt.Sprintf(format, args...)))
	return exitError
}

func run(ctx context.Context, cfg config, w io.Writer) (code int) {
	defer func() {
		if p := recover(); p != nil {
			logf("panic: %v\n%s", p, debug.Stack())
			code = errorOut(w, "runner panicked: %v", p)
		}
	}()

	base, err := parseEndpoint(cfg.endpoint)
	if err != nil {
		return errorOut(w, "%v", err)
	}
	if cfg.username == "" || cfg.password == "" {
		return errorOut(w, "BURNIN_REDFISH_USERNAME and BURNIN_REDFISH_PASSWORD are required")
	}
	client, err := newRedfishClient(base, cfg.username, cfg.password, cfg.caPEM)
	if err != nil {
		return errorOut(w, "%v", err)
	}
	cr := newCrawler(client)

	topo, discoverErrs, err := cr.discover(ctx)
	if err != nil {
		return errorOut(w, "could not read the Redfish service root at %s: %v", base.Host, err)
	}
	// A resource the service LINKS but would not serve leaves a hole in the
	// topology, and every class behind that hole would then read as "this BMC
	// has none" — n/a, which a RequiredIfMeasurable gate reports as not
	// evaluated. That is a fail-open, so an incomplete discovery is an Error:
	// the node is unjudged and the attempt is retried.
	if len(discoverErrs) > 0 {
		for _, e := range discoverErrs {
			logf("discovery: %v", e)
		}
		return errorOut(w, "discovery of %s was incomplete (%d resource(s) unreadable), first: %v",
			base.Host, len(discoverErrs), discoverErrs[0])
	}

	var fwFirst map[string]fwItem
	var fwErr error
	if topo.firmwareInv != "" {
		fwFirst, fwErr = cr.firmware(ctx, topo.firmwareInv)
	}
	logsBefore, logErrBefore := cr.logSnapshot(ctx, topo.logEntryColls)

	// The window. Sample at its start, every poll interval, and at its end.
	start := cfg.now()
	deadline := start.Add(cfg.duration)
	var samples []sample
	failures := 0
	for {
		at := cfg.now()
		s := cr.takeSample(ctx, topo)
		s.at = at
		if len(s.errs) > 0 {
			failures++
			for _, e := range s.errs {
				logf("sample %d: %v", len(samples)+1, e)
			}
		}
		samples = append(samples, s)
		remaining := deadline.Sub(cfg.now())
		if remaining <= 0 || ctx.Err() != nil {
			break
		}
		cfg.sleep(ctx, min(cfg.poll, remaining))
	}
	if failures == len(samples) && allEmpty(samples) {
		return errorOut(w, "no sample of %s succeeded", base.Host)
	}

	var fwSecond map[string]fwItem
	if topo.firmwareInv != "" && fwErr == nil {
		fwSecond, fwErr = cr.firmware(ctx, topo.firmwareInv)
	}
	logsAfter, logErrAfter := cr.logSnapshot(ctx, topo.logEntryColls)

	emit(w, topo, samples, failures)
	emitShelfPower(w, base.Host, len(topo.powerShelves) > 0, samples)
	emitRack(w, topo, samples)
	emitResourceFirmware(w, topo, samples)

	// Firmware inventory, read twice and kept as the union: some BMCs omit
	// endpoints from a single read. The count of components that appeared in
	// only one read says whether the repeat was needed.
	switch {
	case topo.firmwareInv == "":
		kv(w, "redfishFirmwareInventory", "n/a")
		kv(w, "redfishFirmwareComponents", "n/a")
		kv(w, "redfishFirmwareInventoryUnstable", "n/a")
	case fwErr != nil:
		logf("firmware inventory: %v", fwErr)
	default:
		union := map[string]fwItem{}
		unstable := 0
		for id, v := range fwFirst {
			union[id] = v
			if w, ok := fwSecond[id]; !ok || w.version != v.version {
				unstable++
			}
		}
		for id, v := range fwSecond {
			if _, ok := fwFirst[id]; !ok {
				union[id] = v
				unstable++
			}
		}
		kv(w, "redfishFirmwareInventory", inventoryString(union))
		kv(w, "redfishFirmwareComponents", strconv.Itoa(len(union)))
		kv(w, "redfishFirmwareInventoryUnstable", strconv.Itoa(unstable))
		emitInventoryComponents(w, true, true, union)
	}
	if topo.firmwareInv == "" {
		emitInventoryComponents(w, false, false, nil)
	}

	// Event logs: entries that were not there when the window opened. Set
	// difference rather than timestamps, because a BMC's clock is not ours.
	switch {
	case len(topo.logEntryColls) == 0:
		kv(w, "selCriticalNew", "n/a")
		kv(w, "selWarningNew", "n/a")
	case logErrBefore != nil || logErrAfter != nil:
		logf("event logs: before=%v after=%v", logErrBefore, logErrAfter)
	default:
		crit, warn := 0, 0
		for id, sev := range logsAfter {
			if _, old := logsBefore[id]; old {
				continue
			}
			switch sev {
			case "Critical":
				crit++
			case "Warning":
				warn++
			}
		}
		kv(w, "selCriticalNew", strconv.Itoa(crit))
		kv(w, "selWarningNew", strconv.Itoa(warn))
	}

	kv(w, "redfishOffHostLinks", strconv.Itoa(cr.offHost))
	kv(w, "redfishOemVendors", oemVendors(cr.oem))
	fmt.Fprintf(w, "REDFISH_OOB_OK: read %s over %d sample(s), %d with errors\n", sanitize(base.Host), len(samples), failures)
	return exitPass
}

func allEmpty(samples []sample) bool {
	for _, s := range samples {
		if s.psuSeen || s.fanSeen || s.sensorsSeen || s.leakSeen || s.cduSeen || s.shelfSeen || s.inletSeen || s.redundancySeen || s.rack.any() {
			return false
		}
	}
	return true
}

func oemVendors(m map[string]bool) string {
	if len(m) == 0 {
		return "none"
	}
	v := make([]string, 0, len(m))
	for k := range m {
		v = append(v, strings.NewReplacer(",", "", "=", "").Replace(k))
	}
	sort.Strings(v)
	return strings.Join(v, ",")
}

// emit folds the samples: the worst sample decides each reading.
func emit(w io.Writer, t *topology, samples []sample, failures int) {
	kv(w, "redfishVersion", orNA(t.redfishVersion))
	kv(w, "redfishSamples", strconv.Itoa(len(samples)))
	kv(w, "redfishSampleFailures", strconv.Itoa(failures))

	hasPower := len(t.powerSubsys)+len(t.legacyPower)+len(t.shelfPSUs) > 0
	foldInt(w, samples, hasPower, "psuCount", func(s sample) (int, bool) { return s.psuPresent, s.psuSeen }, true)
	foldInt(w, samples, hasPower, "psuUnhealthy", func(s sample) (int, bool) { return s.psuUnhealthy, s.psuSeen }, false)
	foldInt(w, samples, hasPower, "psuRedundancyDegraded", func(s sample) (int, bool) { return s.redundancyDegraded, s.redundancySeen }, false)
	foldFloat(w, samples, hasPower, "psuImbalancePct", func(s sample) (float64, bool) { return s.imbalancePct, s.imbalanceSeen }, false)
	foldInt(w, samples, len(t.powerShelves) > 0, "powerShelfUnhealthy", func(s sample) (int, bool) { return s.shelfUnhealthy, s.shelfSeen }, false)

	hasThermal := len(t.thermalSubsys)+len(t.legacyThermal) > 0
	foldInt(w, samples, hasThermal, "fanUnhealthy", func(s sample) (int, bool) { return s.fanUnhealthy, s.fanSeen }, false)
	foldFloat(w, samples, hasThermal || len(t.sensorColls) > 0, "inletTempMaxC", func(s sample) (float64, bool) { return s.inletMaxC, s.inletSeen }, false)
	foldInt(w, samples, len(t.sensorColls) > 0, "sensorsCritical", func(s sample) (int, bool) { return s.sensorsCritical, s.sensorsSeen }, false)

	hasLeak := len(t.leakDetections)+len(t.leakDetectorCs) > 0
	foldInt(w, samples, hasLeak, "leakDetectorCount", func(s sample) (int, bool) { return s.leakDetectors, s.leakSeen }, true)
	foldInt(w, samples, hasLeak, "leakDetectorsTriggered", func(s sample) (int, bool) { return s.leakTriggered, s.leakSeen }, false)
	foldInt(w, samples, hasLeak, "leakDetectorFaults", func(s sample) (int, bool) { return s.leakFaults, s.leakSeen }, false)

	foldInt(w, samples, len(t.cdus) > 0, "cduUnhealthy", func(s sample) (int, bool) { return s.cduUnhealthy, s.cduSeen }, false)
	hasCoolant := len(t.cdus) > 0 || len(t.thermalSubsys) > 0
	foldFloat(w, samples, hasCoolant, "coolantFlowMinLpm", func(s sample) (float64, bool) { return s.flowMinLpm, s.flowSeen }, true)
	foldFloat(w, samples, hasCoolant, "coolantDeltaTMaxC", func(s sample) (float64, bool) { return s.deltaTMaxC, s.deltaTSeen }, false)
	foldFloat(w, samples, hasCoolant, "coolantSupplyTempMaxC", func(s sample) (float64, bool) { return s.supplyTempMaxC, s.supplySeen }, false)
}

// foldInt emits the worst value across samples: the minimum when lowIsWorse,
// else the maximum. present says whether the service HAS the class at all;
// a class it lacks is n/a, a class it has that no sample read is omitted.
//
// A class the service links but whose readings never appear (a
// ThermalSubsystem with no coolant connectors, a sensor collection with no
// intake sensor) is n/a too: the BMC was asked and has nothing to report. That
// is told apart from "every read failed" by whether any sample of that class
// succeeded without error.
func foldInt(w io.Writer, samples []sample, present bool, key string, get func(sample) (int, bool), lowIsWorse bool) {
	if !present {
		kv(w, key, "n/a")
		return
	}
	best, seen, clean := 0, false, false
	for _, s := range samples {
		v, ok := get(s)
		if len(s.errs) == 0 {
			clean = true
		}
		if !ok {
			continue
		}
		if !seen || (lowIsWorse && v < best) || (!lowIsWorse && v > best) {
			best = v
		}
		seen = true
	}
	switch {
	case seen:
		kv(w, key, strconv.Itoa(best))
	case clean:
		kv(w, key, "n/a")
	}
}

func foldFloat(w io.Writer, samples []sample, present bool, key string, get func(sample) (float64, bool), lowIsWorse bool) {
	if !present {
		kv(w, key, "n/a")
		return
	}
	best, seen, clean := 0.0, false, false
	for _, s := range samples {
		v, ok := get(s)
		if len(s.errs) == 0 {
			clean = true
		}
		if !ok {
			continue
		}
		if !seen || (lowIsWorse && v < best) || (!lowIsWorse && v > best) {
			best = v
		}
		seen = true
	}
	switch {
	case seen:
		kv(w, key, strconv.FormatFloat(best, 'f', -1, 64))
	case clean:
		kv(w, key, "n/a")
	}
}

func orNA(s string) string {
	if s == "" {
		return "n/a"
	}
	return s
}

// kv prints one key=value line on w, sanitized like runnerlib's metric. The
// writer is a parameter so the tests can read what a run printed.
func kv(w io.Writer, key, value string) {
	fmt.Fprintf(w, "%s=%s\n", key, sanitize(value))
}
