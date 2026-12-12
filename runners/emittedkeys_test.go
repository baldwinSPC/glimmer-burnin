// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package runners

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"testing"

	"github.com/baldwinSPC/glimmer-burnin/pkg/contract"
	"github.com/baldwinSPC/glimmer-burnin/pkg/runner"
)

// The metric-name half of the runner conformance suite (#629): EVERY runner's
// printed keys, read from its sources, must reach a name pkg/contract
// registers — or be listed below, by name, with the reason it stays out.
//
// The registry is an open world on purpose (see contract.ValidateMetricName),
// so pkg/runner cannot reject an unregistered name at runtime. That is right
// for a third-party runner and wrong for one of ours: an unregistered
// first-party name answers SafeToThresholdOn=true, so a gate on a label-valued
// key passes every authoring-time check and then fails closed on every node.
// Several runners already guard this for themselves (*/metricnames_test.go,
// memorybw_metricnames_test.go, the clockprobe capture in pkg/runner), but
// only some of them, and only for the keys their author thought to list. This
// sweep covers every directory from the filesystem, so a new runner, or a new
// key in an old one, is checked the day it lands.
//
// It is STATIC, because no CI host can run the C++/CUDA/HIP runners and the
// Go runners only reach their measurement paths on real hardware. Keys are
// read from:
//
//   - Go: the key argument of the emitter calls the runners use
//     (ekGoEmitterFuncs) when it is a string literal, and string constants
//     named key* (dcgm-diag's report vocabulary);
//   - C/C++/CUDA/HIP: the format string of every printf / fprintf(stdout, …)
//     and every literal streamed into std::cout.
//
// A key assembled at runtime ("%s_bandwidth_gbs") is invisible to this, so a
// runner whose sources yield NO key at all fails: the extractor has been
// blinded and must be taught that runner's emitter rather than waved through.

// ekGoEmitterFuncs are the Go call names that print a key, mapped to the
// index of the argument holding it: the stamped metric() helper, a
// kv(w, key, value) writer, host-health's report setters and the
// memory-stress / memory-retention emitter methods.
var ekGoEmitterFuncs = map[string]int{
	"metric": 0, "kv": 1, "set": 0, "setInt": 0, "setIntIf": 0,
	"int": 0, "float": 0, "text": 0,
}

// unregisteredBaseline is a RATCHET: per runner directory, the canonical names
// the runner already printed, unregistered, when this sweep landed. Most are
// run configuration or evidence (versions, sizes, labels, per-test counts)
// that nobody has classified yet; none of them was looked at one by one here.
//
// The list must only shrink. An entry that is no longer printed, or is now
// registered, is logged for deletion. A name NOT on it must be registered — so a new key, in a new runner or an old one, cannot
// reach main unregistered. Shrinking it means registering a name in
// pkg/contract/metrics.go (with its unit, aggregation and threshold use), or
// moving it to a runner's own documented exception list, as
// pkg/runner's clockprobeDiagnosticNames does.
var unregisteredBaseline = map[string][]string{
	"clockprobe-rocm": {
		"apuDetected", "computeUnitCount", "contendedClockPct", "cpuUtilizationPct",
		"dpmLevelCount", "hipCountUnit", "hipMultiprocessorCount", "powerSharedSuspected",
		"sampleIntervalMs",
	},
	"compute-smoke": {
		"elapsedMs", "forcedComputeCap", "k", "m", "maxRelError", "n",
	},
	"compute-smoke-rocm": {
		"builtGfxTargets", "elapsedMs", "k", "m", "n", "tolerance", "warpSize",
	},
	"compute-smoke-sm10x": {
		"elapsedMs", "forcedComputeCap", "k", "m", "maxRelError", "n",
	},
	"cpu-soak": {
		"heartbeatSeq",
	},
	"dcgm-diag": {
		"counterBaselineReset", "dcgmVersion", "dcgmiExitCode", "diagConfigFindings",
		"diagExcusedSubtests", "diagLevel", "diagLevelSource", "diagParams", "diagSkipReason",
		"diagSkippedSubtests", "diagTests", "diagTimeoutS", "diagUnreadableFields",
		"diagWarnFindings", "eccSbeTotal", "heartbeatSeq", "prunedObjects", "reason",
		"sampleCount", "testsNotRun", "testsRun", "testsSkipped",
	},
	"disk-io": {
		"heartbeatSeq", "kernelHwErrors",
	},
	"disk-soak": {
		"heartbeatSeq",
	},
	"fabric-bw": {
		"heartbeatSeq",
	},
	"fabric-soak": {
		"debugNeverExit", "heartbeatSeq", "kernelHwErrors",
	},
	"fingerprint-probe": {
		"acceleratorCountDetail", "heartbeatSeq",
	},
	"gemm-sweep": {
		"forcedComputeCap",
	},
	"gemm-sweep-rocm": {
		"builtGfxTargets",
	},
	"gpu-burn": {
		"faultsInjected", "firstMiscompareIndex", "gemmActiveS", "kernelHangDevice", "matrixN",
		"meanTempC", "powerCapEvents", "progressIntervalS", "sampleIntervalMs", "snapshotSeq",
		"soakMemoryFraction", "soakOperandSets", "soakWorkingSetGB", "thermalThrottleLatched",
	},
	"gpu-burn-rocm": {
		"kernelHangDevice", "matrixN", "ratedBoostClockMhz", "smClockMhz", "soakMemoryFraction",
		"soakOperandSets", "soakWorkingSetGB",
	},
	"gpudirect-rdma": {
		"heartbeatSeq",
	},
	"gpudirect-storage": {
		"faultsInjected", "gdsIoKib", "gdsSeed", "gdsSizeMib",
	},
	"host-health": {
		"aerStatus", "amdBadPagesFailed", "amdBadPagesPending", "amdBadPagesReserved",
		"amdFwMismatched", "amdGpus", "amdGpusWithRas", "amdIntegratedGpusIgnored", "amdRasBlocks",
		"amdRasCorrectedWindow", "amdRasUnreadable", "eccCorrectedAggregate",
		"eccUncorrectedVolatile", "eccUncorrectedWindow", "ethLinkDownTotal", "faultWatchEvents",
		"faultWatchEventsUnlisted", "faultWatchExit", "faultWatchSinceUnix",
		"faultWatchStartedUnix", "faultWatchThroughUnix", "heartbeatSeq", "hostHealthMode",
		"ibLinkDownTotal", "ibPorts", "ibPortsActive", "kernelHwErrors",
		"kernelHwErrorsPreexisting", "nicAbsentReason", "nicCount", "nicLinkDownTotal",
		"nicStatus", "nicUp", "nvidiaPciGpus", "nvmlFirstStatus", "nvmlStatus",
		"observationWindowS", "pcieAerDevices", "pcieAerFatalTotal", "pcieAerNonfatal",
		"pcieAerNonfatalTotal", "pcieReplaySource", "pcieReplayTotal", "remappedRowsCorrectable",
		"remappedRowsUncorrectable", "retiredPagesDbe", "retiredPagesPending", "retiredPagesSbe",
		"retiredPagesTotal",
	},
	"hpl-mxp": {
		"heartbeatSeq", "probeDevice", "probeError", "probeFail", "probeMinMemBytes",
		"probeNokernel", "probeVisible",
	},
	"hpl-mxp-rocm": {
		"heartbeatSeq",
	},
	"ib-write-bw": {
		"heartbeatSeq",
	},
	"memory-bw": {
		"cudaDriverVersion", "managedTriadDevice", "managedTriadError", "managedTriadGbs",
		"managedTriadMiscompare", "managedTriadUnsupported", "nvbandwidthRef", "testSamples",
		"transferSizeBytes",
	},
	"memory-bw-rocm": {
		"bufferMib", "copyPasses", "deviceMemoryTotalBytes", "passesBelowTimerResolution",
		"peerLinkFloorProvenance", "peerLinksFloored", "peerMatrixElapsedS", "peerPairs",
		"peerPairsReachable", "peerPasses", "transferSizeBytes", "triadElapsedS",
		"triadIterations",
	},
	"memory-retention": {
		"heartbeatSeq", "holdSeconds", "kernelHwErrors", "patternsPlanned", "regionMb",
	},
	"memory-stress": {
		"heartbeatSeq", "kernelHwErrors", "satRunS", "satStatus", "threads", "tool", "toolVersion",
	},
	"nccl": {
		"heartbeatSeq",
	},
	"nccl-rocm": {
		"bootstrapPort", "nranks", "peakSizeBytes", "rank", "rcclVersion", "readinessPort",
	},
	"node-cycle": {
		"heartbeatSeq",
	},
	"pcie-link-soak": {
		"pcieAerCorMaxPerHour", "pcieChunkMib", "pcieDowngradeSamples", "pcieSampleS",
	},
	"pcie-link-soak-rocm": {
		"pcieAerCorMaxPerHour", "pcieChunkMib", "pcieDowngradeSamples", "pcieSampleS",
	},
	"power-swing": {
		"faultsInjected", "firstMiscompareIndex", "gemmActiveS", "kernelHangDevice", "matrixN",
		"meanTempC", "powerCapEvents", "progressIntervalS", "sampleIntervalMs", "snapshotSeq",
		"soakMemoryFraction", "soakOperandSets", "soakWorkingSetGB", "swingOffSeconds",
		"swingOnSeconds", "swingRampWindowS", "syncOnMs", "syncPeriodMs", "syncPhaseOffsetMs",
		"syncWaitS", "thermalThrottleLatched",
	},
	"power-swing-rocm": {
		"kernelHangDevice", "matrixN", "ratedBoostClockMhz", "smClockMhz", "soakMemoryFraction",
		"soakOperandSets", "soakWorkingSetGB", "swingOffSeconds", "swingOnSeconds",
		"swingRampWindowS",
	},
	"redfish-oob": {
		"heartbeatSeq",
	},
	"rvs-diag": {
		"diagConfig", "diagLevel", "diagLevelSource", "diagModules", "diagTests", "diagTimeoutS",
		"heartbeatSeq", "reason", "rvsExitCode", "rvsVersion", "testsErrored", "testsNotRun",
		"testsRun",
	},
	"tcp-baseline": {
		"heartbeatSeq", "tcpNetNamespace",
	},
	"thermal-soak": {
		"faultsInjected", "firstMiscompareIndex", "gemmActiveS", "kernelHangDevice", "matrixN",
		"meanTempC", "powerCapEvents", "progressIntervalS", "sampleIntervalMs", "snapshotSeq",
		"soakMemoryFraction", "soakOperandSets", "soakWorkingSetGB", "tempCeilingC",
		"thermalThrottleLatched",
	},
	"thermal-soak-rocm": {
		"kernelHangDevice", "matrixN", "ratedBoostClockMhz", "smClockMhz", "soakMemoryFraction",
		"soakOperandSets", "soakWorkingSetGB", "tempCeilingC", "tempCeilingClass",
		"tempCeilingSource", "tempJunctionCeilingC", "tempMemCeilingC",
	},
	"vram-pattern": {
		"faultsInjected", "retentionS", "vramFraction", "vramHeadroomMib", "vramSeed",
	},
	"vram-pattern-rocm": {
		"faultsInjected", "retentionS", "vramFraction", "vramHeadroomMib", "vramSeed",
	},
	"xpu-diag": {
		"attempt", "deviceId", "diagLevel", "heartbeatSeq", "testsFailed", "testsIncomplete",
		"testsPassed", "testsRun",
	},
}

// ekPrintedKey matches a key=value key inside a format string: a lower-case
// token at the start of a line, followed by '='. Only the start of a line
// counts because pkg/runner splits each line on its FIRST '=': in
// "managed_triad_device=%d gbs=%.2f" the second pair is part of a value.
var ekPrintedKey = regexp.MustCompile(`(?:^|\n)[ \t]*([a-z][a-zA-Z0-9_]*)=`)

func TestEveryRunnersPrintedKeysAreRegistered(t *testing.T) {
	for _, dir := range runnerDirs(t) {
		keys, err := ekPrintedKeys(dir)
		if err != nil {
			t.Errorf("runners/%s: %v", dir, err)
			continue
		}
		if len(keys) == 0 {
			t.Errorf("runners/%s: no printed key found in its sources. The extractor in "+
				"runners/emittedkeys_test.go cannot see this runner's emitter; teach it, rather than "+
				"leaving the runner's metric names unchecked", dir)
			continue
		}
		kind, _ := kindForDir(dir)
		exempt := map[string]bool{}
		for _, name := range unregisteredBaseline[dir] {
			exempt[name] = true
		}
		seen := map[string]bool{}
		for _, k := range keys {
			res := runner.Parse(string(kind), k+"=1", 0)
			if len(res.InvalidNames) > 0 {
				t.Errorf("runners/%s prints %q, which normalises to a name the contract rejects: %v",
					dir, k, res.InvalidNames)
				continue
			}
			for name := range res.Metrics {
				seen[name] = true
				if _, ok := contract.Lookup(name); ok {
					continue
				}
				if exempt[name] {
					continue
				}
				t.Errorf("runners/%s prints %q (canonical %q), which pkg/contract does not register. "+
					"Register it in pkg/contract/metrics.go: an unregistered first-party name is assumed "+
					"safe to threshold on, so a gate on a label-valued key passes authoring and then fails "+
					"closed on every node. (unregisteredBaseline only records names that predate this "+
					"check; do not add to it.)",
					dir, k, name)
			}
		}
		// A stale entry is logged, not failed: it only loosens this check for
		// a name nobody prints, and failing would punish the very change that
		// registered or removed it. Deleting it is still the right follow-up.
		for name := range exempt {
			if !seen[name] {
				t.Logf("unregisteredBaseline lists %q for runners/%s, which no longer prints it; delete "+
					"the entry", name, dir)
			} else if _, ok := contract.Lookup(name); ok {
				t.Logf("unregisteredBaseline lists %q for runners/%s, but it is now registered; delete "+
					"the entry", name, dir)
			}
		}
	}
	for dir := range unregisteredBaseline {
		if _, err := os.Stat(dir); err != nil {
			t.Errorf("unregisteredBaseline has an entry for runners/%s, which does not exist", dir)
		}
	}
}

// ekPrintedKeys returns the sorted, de-duplicated keys a runner directory's
// non-test sources print.
func ekPrintedKeys(dir string) ([]string, error) {
	set := map[string]bool{}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, err
	}
	defer func() { _ = root.Close() }()
	err = filepath.WalkDir(dir, func(path string, e os.DirEntry, err error) error {
		if err != nil || e.IsDir() {
			return err
		}
		name := e.Name()
		if strings.HasSuffix(name, "_test.go") || strings.HasSuffix(name, "_test.cc") {
			return nil
		}
		switch filepath.Ext(name) {
		case ".go":
			return ekGoPrintedKeys(path, set)
		case ".cc", ".cu", ".cuh", ".h", ".cpp", ".hip":
			rel, err := filepath.Rel(dir, path)
			if err != nil {
				return err
			}
			src, err := root.ReadFile(rel)
			if err != nil {
				return err
			}
			for _, f := range ekCxxStdoutFormats(string(src)) {
				ekAddKeys(f, set)
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	// The shared headers it COPYs from runners/common print keys too: the
	// soak engines' whole vocabulary is in soak_core.cuh / soak_core_rocm.h.
	shared, err := readCommonFiles(dir)
	for path, src := range shared {
		if strings.HasSuffix(path, "_test.cc") {
			continue
		}
		switch filepath.Ext(path) {
		case ".cc", ".cu", ".cuh", ".h", ".cpp", ".hip":
			for _, f := range ekCxxStdoutFormats(string(src)) {
				ekAddKeys(f, set)
			}
		}
	}
	out := make([]string, 0, len(set))
	for k := range set {
		out = append(out, k)
	}
	sort.Strings(out)
	return out, err
}

func ekAddKeys(format string, set map[string]bool) {
	for _, m := range ekPrintedKey.FindAllStringSubmatch(format, -1) {
		set[m[1]] = true
	}
}

func ekGoPrintedKeys(path string, set map[string]bool) error {
	f, err := parser.ParseFile(token.NewFileSet(), path, nil, parser.SkipObjectResolution)
	if err != nil {
		return err
	}
	lit := func(e ast.Expr) (string, bool) {
		b, ok := e.(*ast.BasicLit)
		if !ok || b.Kind != token.STRING {
			return "", false
		}
		s, err := strconv.Unquote(b.Value)
		return s, err == nil
	}
	ast.Inspect(f, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.CallExpr:
			var name string
			switch fn := n.Fun.(type) {
			case *ast.Ident:
				name = fn.Name
			case *ast.SelectorExpr:
				name = fn.Sel.Name
			}
			at, ok := ekGoEmitterFuncs[name]
			if !ok || len(n.Args) <= at {
				break
			}
			if s, ok := lit(n.Args[at]); ok && ekPrintedKey.MatchString(s+"=") {
				set[s] = true
			}
		case *ast.ValueSpec:
			for i, id := range n.Names {
				if !strings.HasPrefix(id.Name, "key") || i >= len(n.Values) {
					continue
				}
				if s, ok := lit(n.Values[i]); ok && ekPrintedKey.MatchString(s+"=") {
					set[s] = true
				}
			}
		}
		return true
	})
	return nil
}

var (
	// ekCxxPrintCall finds the opening of a call that writes to stdout; the
	// format string is the run of adjacent literals that follows.
	// fprintf(out, ...) is the testable form: the emitter takes its FILE* as a
	// parameter (p2p_soak.h, device_fold.h), and main passes stdout.
	ekCxxPrintCall = regexp.MustCompile(`(?:\bstd::)?\b(?:printf|fprintf\s*\(\s*(?:stdout|out)\s*,)\s*\(?`)
	ekCxxCout      = regexp.MustCompile(`std::cout\b`)
	ekCxxLiteral   = regexp.MustCompile(`^\s*"((?:[^"\\\n]|\\.)*)"`)
)

// ekCxxStdoutFormats returns the stdout format strings in one C/C++ source:
// each printf / fprintf(stdout, …) format (adjacent literals joined), and each
// literal in a std::cout statement.
func ekCxxStdoutFormats(src string) []string {
	var out []string
	for _, loc := range ekCxxPrintCall.FindAllStringIndex(src, -1) {
		rest := src[loc[1]:]
		var b strings.Builder
		for {
			m := ekCxxLiteral.FindStringSubmatchIndex(rest)
			if m == nil {
				break
			}
			b.WriteString(strings.ReplaceAll(rest[m[2]:m[3]], `\n`, "\n"))
			rest = rest[m[1]:]
		}
		if b.Len() > 0 {
			out = append(out, b.String())
		}
	}
	for _, loc := range ekCxxCout.FindAllStringIndex(src, -1) {
		stmt := src[loc[1]:]
		if end := strings.IndexByte(stmt, ';'); end >= 0 {
			stmt = stmt[:end]
		}
		for _, q := range quotedLiteral.FindAllString(stmt, -1) {
			out = append(out, strings.ReplaceAll(strings.Trim(q, `"`), `\n`, "\n"))
		}
	}
	return out
}
