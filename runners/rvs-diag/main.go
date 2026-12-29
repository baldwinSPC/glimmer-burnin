// Command rvs-diag is the runner for the "rvs-diag" TestKind.
//
// It wraps AMD's ROCm Validation Suite (`rvs -c <config> -j <file>`) and
// reports the result in the burn-in runner contract: key=value metrics on
// stdout, then one marker line, then an exit code.
//
//	0  every module the run asked for produced a result, and every result passed
//	1  a module ran and reported a failure — a verdict about the hardware
//	3  anything else: RVS is absent, crashed, timed out, wrote no result for a
//	   module, or wrote one this runner cannot read — the hardware is UNJUDGED
//
// There is no exit 2. A skip must be a positively established fact about the
// part, and nothing RVS prints establishes one: its only "unsupported GPU"
// message belongs to the `-r` platform-level path this runner cannot use, and
// an empty device list is exactly what a pod missing /dev/kfd also produces.
// Calling that "not applicable" would certify a node nobody measured.
//
// RVS's process exit code is NOT the verdict. It is documented only as "0 if OK,
// non-zero otherwise", and in the default mode the executor returns 0 even when
// an action's run reports an error (rvsexec_do_yaml.cpp), so a failed module and
// a passed one can both exit 0. Verdicts come from the result document alone;
// the exit code is consulted only to refuse a pass the tool itself contradicts.
//
// Every metric is printed BEFORE the marker on every path. Prose goes to
// stderr; stdout carries only key=value lines and the final marker.
package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

const (
	exitPass  = 0
	exitFail  = 1
	exitError = 3
)

const (
	markerPass  = "RVS_DIAG_PASS"
	markerFail  = "RVS_DIAG_FAIL"
	markerError = "RVS_DIAG_ERROR"
)

func main() {
	// The Dockerfile runs this and checks every key the reader depends on
	// against RVS's own result schemas at the pinned commit.
	if len(os.Args) > 1 && os.Args[1] == "--print-modules" {
		printModules(os.Stdout)
		return
	}
	// The Dockerfile checks this list against upstream's offload targets.
	if len(os.Args) > 1 && os.Args[1] == "--print-offload-archs" {
		for _, a := range memOffloadArchs {
			fmt.Println(sanitize(a))
		}
		return
	}
	os.Exit(run(os.Stdout))
}

// printModules prints "<module> <key> <key>..." for every module the reader
// understands.
func printModules(w io.Writer) {
	for _, m := range moduleOrder {
		fmt.Fprintf(w, "%s %s\n", sanitize(m), sanitize(strings.Join(moduleSpecs[m].readKeys, " ")))
	}
}

type config struct {
	rvsBin     string
	kfdPath    string
	duration   time.Duration
	level      string
	modules    string
	siteConfig string
	targets    targets
	topology   string
}

func envFloat(name string) (float64, error) {
	v := strings.TrimSpace(os.Getenv(name))
	if v == "" {
		return 0, nil
	}
	f, err := strconv.ParseFloat(v, 64)
	if err != nil || f <= 0 {
		return 0, fmt.Errorf("%s=%q is not a positive number", name, v)
	}
	return f, nil
}

func loadConfig() (config, error) {
	c := config{
		rvsBin:     envOr("BURNIN_RVS_BIN", "rvs"),
		kfdPath:    envOr("BURNIN_RVS_KFD_PATH", "/dev/kfd"),
		level:      os.Getenv("BURNIN_RVS_LEVEL"),
		modules:    os.Getenv("BURNIN_RVS_MODULES"),
		siteConfig: strings.TrimSpace(os.Getenv("BURNIN_RVS_CONFIG")),
		topology:   envOr("BURNIN_RVS_KFD_TOPOLOGY", "/sys/class/kfd/kfd/topology/nodes"),
	}
	if v := os.Getenv("BURNIN_DURATION_SECONDS"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 0 {
			return c, fmt.Errorf("BURNIN_DURATION_SECONDS=%q is not a non-negative integer", v)
		}
		c.duration = time.Duration(n) * time.Second
	}
	c.targets.stress = 120 * time.Second
	if v := os.Getenv("BURNIN_RVS_STRESS_SECONDS"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 10 {
			return c, fmt.Errorf("BURNIN_RVS_STRESS_SECONDS=%q is not an integer of at least 10", v)
		}
		c.targets.stress = time.Duration(n) * time.Second
	}
	var err error
	if c.targets.gstGflops, err = envFloat("BURNIN_RVS_GST_TARGET_GFLOPS"); err != nil {
		return c, err
	}
	if c.targets.ietPowerW, err = envFloat("BURNIN_RVS_IET_TARGET_POWER_W"); err != nil {
		return c, err
	}
	if c.targets.tstTargetC, err = envFloat("BURNIN_RVS_TST_TARGET_TEMP_C"); err != nil {
		return c, err
	}
	if c.targets.tstThrottleC, err = envFloat("BURNIN_RVS_TST_THROTTLE_TEMP_C"); err != nil {
		return c, err
	}
	return c, nil
}

func run(out io.Writer) int {
	rep := newReport()

	cfg, err := loadConfig()
	if err != nil {
		return finish(out, rep, exitError, markerError, err.Error())
	}
	p, err := resolvePlan(cfg.level, cfg.modules, cfg.duration)
	if err != nil {
		return finish(out, rep, exitError, markerError, err.Error())
	}
	// A site config says what to run; this runner then cannot know which
	// modules it contains unless told, and a result it has no expectation for
	// is a result it could silently not read.
	if cfg.siteConfig != "" && p.source != "modules" {
		return finish(out, rep, exitError, markerError,
			"BURNIN_RVS_CONFIG needs BURNIN_RVS_MODULES naming the modules the config runs "+
				"(and no BURNIN_RVS_LEVEL): without it the runner has no list to hold the "+
				"results against, and a module that wrote nothing would go unnoticed")
	}
	if p.level > 0 {
		rep.setInt(keyDiagLevel, int64(p.level))
	}
	rep.set(keyDiagLevelSource, p.source)
	rep.set(keyDiagTests, strings.Join(p.modules, ","))
	if cfg.siteConfig != "" {
		rep.set(keyDiagConfig, "site")
	} else {
		rep.set(keyDiagConfig, "generated")
		if err := requireTargets(p, cfg.targets); err != nil {
			return finish(out, rep, exitError, markerError, err.Error())
		}
	}

	// The runner bounds itself at the duration it was given. The pod's
	// deadline sits further out, so this timer fires first and the run exits
	// through finish() with its evidence instead of being SIGKILLed.
	budget := cfg.duration
	if budget <= 0 {
		budget = 2 * planBudget(p, cfg.targets.stress)
		logf("BURNIN_DURATION_SECONDS is unset; bounding the diagnostic at %s", budget)
	}
	rep.setInt(keyDiagTimeout, int64(budget.Seconds()))
	ctx, cancel := context.WithTimeout(context.Background(), budget)
	defer cancel()

	// Absence of the tool or of the device node is an Error, never a Skip: it
	// says nothing about the hardware, and it has a fix.
	bin, err := exec.LookPath(cfg.rvsBin)
	if err != nil {
		msg := "ROCm Validation Suite was not found: " + cfg.rvsBin + " is not on PATH. " +
			"This image bundles it at /opt/rocm/bin/rvs; a BURNIN_RVS_BIN override must be mounted " +
			"(README, \"Using a site-supplied RVS\")"
		rep.set(keyReason, msg)
		return finish(out, rep, exitError, markerError, msg)
	}
	if _, err := os.Stat(cfg.kfdPath); err != nil {
		msg := cfg.kfdPath + " is not visible to this pod, so RVS cannot see any GPU; declare " +
			"/dev/kfd and /dev/dri under spec.runner.hostPaths. This is not a statement about the part"
		rep.set(keyReason, msg)
		return finish(out, rep, exitError, markerError, msg)
	}

	// The architecture gate holds only for the bundled RVS, whose offload
	// targets are known; a site-supplied binary may be built for more.
	if cfg.rvsBin == "rvs" {
		if archs, err := gpuArchs(cfg.topology); err != nil {
			logf("could not read the GPU architectures (%v); not gating by architecture", err)
		} else if err := archGate(p, archs); err != nil {
			return finish(out, rep, exitError, markerError, err.Error())
		}
	}

	if v := rvsVersion(ctx, bin); v != "" {
		rep.set(keyRVSVersion, v)
	}

	work, err := os.MkdirTemp("", "rvs-diag-")
	if err != nil {
		return finish(out, rep, exitError, markerError, "could not create a scratch directory: "+err.Error())
	}
	defer func() { _ = os.RemoveAll(work) }()
	confPath := cfg.siteConfig
	var confText string
	if confPath == "" {
		confPath = filepath.Join(work, "rvs.conf")
		confText = generateConfig(p, cfg.targets)
		if err := os.WriteFile(confPath, []byte(confText), 0o600); err != nil {
			return finish(out, rep, exitError, markerError, "could not write the RVS config: "+err.Error())
		}
	} else {
		b, err := os.ReadFile(confPath)
		if err != nil {
			return finish(out, rep, exitError, markerError, "BURNIN_RVS_CONFIG: "+err.Error())
		}
		confText = string(b)
	}
	jsonPath := filepath.Join(work, "result.json")

	start := time.Now()
	stdout, stderr, code, runErr := runRVS(ctx, bin, confPath, jsonPath)
	rep.setNumber(keyElapsedS, round1(time.Since(start).Seconds()))
	rep.setInt(keyRVSExitCode, int64(code))

	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return finish(out, rep, exitError, markerError, fmt.Sprintf(
			"RVS did not finish within %s, so the hardware is unjudged; give the test more time "+
				"or ask for a lower level", budget))
	}
	if runErr != nil {
		return finish(out, rep, exitError, markerError, "could not execute "+bin+": "+runErr.Error())
	}
	raw, err := os.ReadFile(jsonPath)
	if err != nil {
		return finish(out, rep, exitError, markerError, fmt.Sprintf(
			"RVS exited %d and wrote no result file: %s", code, firstLine(stderr+"\n"+stdout)))
	}
	d, err := parseDocActions(raw, actionModules(confText))
	if err != nil {
		return finish(out, rep, exitError, markerError, fmt.Sprintf(
			"RVS exited %d and its result file is not a readable document (%v): %s",
			code, err, firstLine(stderr+"\n"+stdout)))
	}
	ev := evaluate(d, p)
	reportEvaluation(rep, ev)
	return decide(out, rep, ev, code)
}

func reportEvaluation(rep *report, ev evaluation) {
	var run, failed, errored, notRun int
	var parts []string
	for _, r := range ev.results {
		parts = append(parts, r.name+"="+r.status.String())
		switch {
		case r.records == 0:
			notRun++
			errored++
		case r.status == stFail:
			run++
			failed++
		case r.status == stError:
			run++
			errored++
		default:
			run++
		}
	}
	rep.set(keyDiagModules, strings.Join(parts, ","))
	rep.setInt(keyTestsRun, int64(run))
	rep.setInt(keyTestsFailed, int64(failed))
	rep.setInt(keyTestsErrors, int64(errored))
	rep.setInt(keyTestsNotRun, int64(notRun))
	if len(ev.roster) > 0 {
		rep.setInt(keyGPUCount, int64(len(ev.roster)))
	}
	if r, ok := ev.byName(modMem); ok && r.hasMemErrors && r.status != stError {
		rep.setInt(keyDeviceMemoryErrors, r.memErrors)
	}
}

// decide turns an evaluation into the exit code. The order is the policy:
//
//  1. any module failed        → Fail. An observed fault is never erased by
//     another module's missing evidence, so this outranks 2.
//  2. any module is unjudged   → Error. A module that did not run, or whose
//     output could not be read, has not passed.
//  3. RVS exited non-zero over an all-pass document → Error. A contradiction
//     is not evidence of health.
//  4. otherwise                → Pass.
func decide(w io.Writer, rep *report, ev evaluation, code int) int {
	var failed, errored []string
	for _, r := range ev.results {
		switch r.status {
		case stFail:
			failed = append(failed, r.name+": "+r.reason)
		case stError:
			errored = append(errored, r.name+": "+r.reason)
		}
	}
	switch {
	case len(failed) > 0:
		return finish(w, rep, exitFail, markerFail, strings.Join(failed, "; "))
	case len(errored) > 0:
		return finish(w, rep, exitError, markerError, strings.Join(errored, "; "))
	case code != 0:
		return finish(w, rep, exitError, markerError, fmt.Sprintf(
			"RVS exited %d although every module's result reads as a pass; "+
				"a contradiction is not evidence of health", code))
	}
	return finish(w, rep, exitPass, markerPass, "")
}

var (
	versionRe     = regexp.MustCompile(`(?i)version\s+([0-9][0-9A-Za-z._+-]*)`)
	bareVersionRe = regexp.MustCompile(`^([0-9]+(?:\.[0-9]+)+)$`)
)

// rvsVersion asks the tool for its version, for the record. It is provenance
// only: a failure here is not a verdict, and the run proceeds without it.
func rvsVersion(ctx context.Context, bin string) string {
	c, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	b, err := exec.CommandContext(c, bin, "--version").CombinedOutput()
	if err != nil {
		return ""
	}
	if m := versionRe.FindSubmatch(b); m != nil {
		return string(m[1])
	}
	// rocm-7.2.4's rvs prints the bare number ("1.3.0"), measured on a part.
	if m := bareVersionRe.FindSubmatch(bytes.TrimSpace(b)); m != nil {
		return string(m[1])
	}
	return ""
}

// capped keeps a chatty tool from filling memory; only the head matters for a
// diagnostic message.
type capped struct {
	buf bytes.Buffer
}

func (c *capped) Write(p []byte) (int, error) {
	const max = 1 << 20
	if c.buf.Len() < max {
		c.buf.Write(p)
	}
	return len(p), nil
}

func runRVS(ctx context.Context, bin, conf, jsonPath string) (stdout, stderr string, code int, err error) {
	cmd := exec.CommandContext(ctx, bin, "-c", conf, "-j", jsonPath)
	var so, se capped
	cmd.Stdout, cmd.Stderr = &so, &se
	err = cmd.Run()
	code = 0
	if err != nil {
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			// A non-zero exit is data, not a failure to run.
			code = ee.ExitCode()
			err = nil
		} else {
			code = -1
		}
	}
	return so.buf.String(), se.buf.String(), code, err
}

func firstLine(s string) string {
	for _, line := range strings.Split(s, "\n") {
		if line = strings.TrimSpace(line); line != "" {
			return line
		}
	}
	return ""
}

func round1(v float64) float64 {
	return float64(int64(v*10+0.5)) / 10
}
