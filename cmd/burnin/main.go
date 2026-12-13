// Command burnin is the user-facing tool for burn-in results.
//
// Today it renders reports. It is deliberately its own binary rather than a
// subcommand of the manager: the manager is a controller that runs in a cluster
// under a service account, and this is a thing a person runs on a laptop
// against files. Fusing them would put client-go's flags and the manager's
// leader-election machinery in front of someone who wants to turn a JSON file
// into an HTML page.
//
// It is also the binary the rest of the CLI grows into. The bare-metal
// dispatcher (plan, run, fingerprint) fills in the same command tree, which is
// why the dispatch below is a switch over subcommands rather than a single
// flag set.
//
// Installed as kubectl-burnin on PATH, `kubectl burnin report --run ns/name`
// works with no further plumbing — that is just how kubectl discovers plugins.
package main

import (
	"errors"
	"fmt"
	"os"

	"github.com/baldwinSPC/glimmer-burnin/pkg/contract"
	"github.com/baldwinSPC/glimmer-burnin/pkg/identity"
)

// version is stamped at build time with -ldflags "-X main.version=v0.6.0".
// Unset, it says so rather than claiming a version it does not have.
var version = "(devel)"

// commit may be stamped alongside version with -X main.commit=<sha>. Unset, the
// Go toolchain's own VCS stamping is used, which `go build` inside a git
// checkout provides.
var commit = ""

func cliProducer() *contract.Producer {
	return contract.ProducerFromBuild("burnin", version, commit)
}

const usage = `burnin — burn-in results

USAGE
  burnin <command> [flags]

COMMANDS
  plan       resolve a suite and print what would run
  plan estimate  wall-clock, node-hours and energy for a profile
  run        execute a profile on this machine
  resume     continue a run after a reboot, a crash or a stop
  status     say whether a journalled run is running, stopped, dead or finished
  merge      fold every rank's record into one collective verdict
  report     render a run's results as a document
  library    build the per-model baseline library from sealed runs
  outliers   judge each node against its peers of the same model
  baseline   promote replicate runs into a baseline
  compare    compare a run against a baseline, or two nodes
  calibrate  replace a predicted profile's thresholds with measured ones
  verify     check that a sealed results directory is unchanged
  attest     sign or verify results with an Ed25519 key (DSSE + in-toto)
  sanitize   write a copy of a result that can leave the site
  agent      run the per-host node agent (systemd unit or DaemonSet)
  integrate  write a verdict into NetBox, Nautobot, MAAS, Ironic, Kubernetes or Metal3
  gate       answer pass, fail or unknown for a hardware serial, from history
  history    keep envelopes in a local store; trends and a fleet dashboard
  rma        bundle the evidence for a failing node into a sealed archive
  release    return a node a failed run held out of service
  profile    generate a profile for a named platform
  predict    print predicted thresholds for a part nobody has measured
  version    print the version

Run "burnin <command> -h" for a command's flags.

ENVIRONMENT
  BURNIN_LABEL_DOMAIN  domain of the label and annotation keys read and written
                       (default glimmer.ai; keys are burnin.<domain>/...).
                       Set it to the operator's --label-domain.
`

func main() {
	if len(os.Args) < 2 {
		fmt.Fprint(os.Stderr, usage)
		os.Exit(2)
	}

	// Before any command builds a key: release, profile, predict and the local
	// runtime must agree with the operator they share objects with.
	if err := identity.SetDomain(os.Getenv("BURNIN_LABEL_DOMAIN")); err != nil {
		fmt.Fprintln(os.Stderr, "burnin: BURNIN_LABEL_DOMAIN:", err)
		os.Exit(2)
	}

	var err error
	switch os.Args[1] {
	case "run":
		err = runRun(os.Args[2:])
	case "plan":
		if len(os.Args) > 2 && os.Args[2] == "estimate" {
			err = runEstimate(os.Args[3:], os.Stdout)
			break
		}
		// A dry run under its own name, because "show me what this would do" is
		// a question people ask before they trust a tool with their hardware.
		err = runRun(append([]string{"--dry-run"}, os.Args[2:]...))
	case "resume":
		err = runResume(os.Args[2:])
	case "status":
		err = runStatusCmd(os.Args[2:])
	case "merge":
		err = runMerge(os.Args[2:])
	case "report":
		err = runReport(os.Args[2:])
	case "library":
		err = runLibrary(os.Args[2:])
	case "outliers":
		err = runOutliers(os.Args[2:])
	case "baseline":
		err = runBaseline(os.Args[2:])
	case "compare":
		err = runCompare(os.Args[2:])
	case "calibrate":
		err = runCalibrate(os.Args[2:])
	case "verify":
		err = runVerify(os.Args[2:])
	case "attest":
		err = runAttest(os.Args[2:])
	case "sanitize":
		err = runSanitize(os.Args[2:])
	case "agent":
		err = runAgent(os.Args[2:])
	case "hostpath-probe":
		err = runHostPathProbe(os.Args[2:], os.Stderr)
	case "integrate":
		err = runIntegrate(os.Args[2:])
	case "gate":
		err = runGate(os.Args[2:])
	case "history":
		err = runHistory(os.Args[2:])
	case "rma":
		err = runRMA(os.Args[2:])
	case "release":
		err = runRelease(os.Args[2:])
	case "profile":
		err = runProfile(os.Args[2:])
	case "predict":
		err = runPredict(os.Args[2:])
	case "version", "--version", "-v":
		fmt.Println("burnin", version)
	case "help", "--help", "-h":
		fmt.Print(usage)
	default:
		fmt.Fprintf(os.Stderr, "burnin: unknown command %q\n\n%s", os.Args[1], usage)
		os.Exit(2)
	}

	if err != nil {
		// A run reports its verdict through the exit code, and those codes are
		// load-bearing: a CI job has to be able to tell a hardware failure from
		// a run that never happened.
		var ex *exitErr
		if errors.As(err, &ex) {
			if msg := ex.Error(); msg != "" {
				fmt.Fprintln(os.Stderr, "burnin:", msg)
			}
			os.Exit(ex.code)
		}
		fmt.Fprintln(os.Stderr, "burnin:", err)
		os.Exit(1)
	}
}
