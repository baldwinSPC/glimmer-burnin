package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"time"

	api "github.com/baldwinSPC/glimmer-burnin/api/v1alpha1"
	"github.com/baldwinSPC/glimmer-burnin/internal/sink"
	"github.com/baldwinSPC/glimmer-burnin/pkg/attest"
	"github.com/baldwinSPC/glimmer-burnin/pkg/localrun"
	"github.com/baldwinSPC/glimmer-burnin/pkg/nodetelemetry"
	"github.com/baldwinSPC/glimmer-burnin/pkg/plan"
	"github.com/baldwinSPC/glimmer-burnin/pkg/verdict"
)

// Exit codes.
//
// The shape mirrors the runner contract and preserves Error != Fail at the
// process boundary, so a CI job can tell "this hardware is bad" from "this run
// never happened" — which are the two things that must not be collapsed, and
// the two a single non-zero exit would collapse.
const (
	exitPass = 0
	// exitFail is a required test that FAILED. The hardware was measured and
	// fell short.
	exitFail = 1
	// exitNothingJudged is every test skipping. Not a pass: nothing was
	// measured, and a pipeline that treats it as one certifies hardware the
	// suite never looked at.
	exitNothingJudged = 2
	// exitError is machinery — a config error, an unreachable runtime, a
	// runner that never reported. Retryable; not a verdict about hardware.
	exitError = 3
)

const runUsage = `burnin run — execute a profile on this machine

USAGE
  burnin run -f suite.yaml [--profile NAME] [flags]

FLAGS
  -f, --file        suite YAML (repeatable). BurnInProfile and BurnInTest
                    documents, exactly as a cluster would take them
  --profile         which profile, when the suite declares more than one
  --node            this machine's name in the results (default: hostname)
  --results-dir     where to write envelopes and raw runner output; sealed
                    with SHA256SUMS last (check with "burnin verify")
  --baseline-library  the per-model baseline library (burnin library build) a
                    fromBaseline threshold reads; its baseline is an entry key,
                    and the newest revision is resolved and recorded in the plan
  --runtime         auto|docker|podman|nerdctl (default auto); auto runs podman
                    when docker is podman-docker's shim
  --retry-on-error  how many times an Error may be retried, per test (default 0)
  --dry-run         resolve and print what would run, then stop
  --allow-host-path extra host directory a test may mount from (repeatable).
                    Defaults: /dev /sys /opt /mnt. /, /etc, /root, /boot, /proc,
                    /run, /var/run, container-runtime state and *.sock files
                    are refused whatever is allowed
  --pull            always|missing|never (default missing). never is refused
                    for an image not pinned by digest
  --allow-image     a tag-pinned image reference to accept as written
                    (repeatable). Any other image must be name@sha256:<digest>
  --cosign-key      verify every image's signature with this cosign public key
  --cosign-identity, --cosign-identity-regexp, --cosign-issuer
                    verify keyless signatures instead. Verification shells out
                    to cosign and refuses to run without it; the image that
                    runs is the verified digest, not the tag
  --nodes a,b,c     with plan / --dry-run: preview each pairSchedule test's
                    pairs and waves over these nodes, as a cluster would plan
                    them (Bipartite sides are chosen by node label in-cluster
                    and cannot be previewed here)
  --manifest        expected-inventory manifest (JSON: {"components": [{"metric":
                    "biosVersion", "allowed": ["2.3.4"]}]}). Every result is compared
                    with it, deriving <metric>Conformant and manifestNonConformant for
                    thresholds. Without it, a profile's spec.manifestRef is read from
                    a ConfigMap in the suite, exactly as in a cluster
  --sink-url        POST the envelope to this URL when the run finishes
  --sink-token-file file holding the bearer token — a file, never a flag, so the
                    credential is not in every process listing on the box
  --sink-hmac-key-file
                    file holding a shared key of 32+ bytes, used byte for byte:
                    each --sink-url delivery then carries Burnin-Signature-256:
                    sha256=<hex HMAC-SHA256 of the body>, for a receiver that
                    cannot verify the DSSE attestation
  --sign-key        PKCS#8 PEM private key (Ed25519 or ECDSA P-256). Signs the
                    sealed --results-dir into ATTESTATION.dsse.json and every
                    --sink-url delivery into its Burnin-Attestation header
                    (check with "burnin verify --key PUB.pem DIR")
  --detach          run in the background, so neither a dropped SSH connection
                    nor the end of the login, tmux or SSH session that started
                    it ends it (needs --results-dir). Where systemd is PID 1 the
                    run is a transient unit, burnin-<run-uid>.service: a system
                    unit for root, else a unit in your user manager, which
                    systemd stops at logout unless linger is enabled
                    (loginctl enable-linger). Without systemd it is setsid: free
                    of the terminal, not of whatever kills the session's
                    processes
  --log FILE        where a detached run writes its output
                    (default: <results-dir>.log)
  --max-interruptions N
                    a soak's interruption budget: segments lost to a reboot, a
                    crash or a stop, paid for before --retry-on-error (default 0)
  --node-telemetry-interval D
                    how often the node sampler reads CPU, EDAC, NVMe, NIC,
                    thermal-zone and GPU hwmon fields during every test
                    (default 1s; 0 disables it). Each attempt's slice is
                    raw/<test>/node-telemetry.jsonl and its node* aggregates
                    join the test's metrics (docs/node-telemetry.md)

SOAKS THAT OUTLIVE THE SESSION

  With --results-dir (and no --role or --rank) the run keeps a journal in the
  results directory, fsync'd and replaced atomically, and a test with
  spec.soak runs as the operator runs it: one container per segment, each
  folded into the aggregate and sealed before the next starts. After a
  reboot, a crash or a stop:

    burnin resume DIR

  continues at the next segment. The lost segment is charged as a
  HostInterrupted interruption, the time the host sat idle is recorded as a gap
  (continuity: maxLoadGapSeconds, loadDutyPct), and a host whose accelerators
  or architecture changed is refused. A hangup (SIGHUP) does not stop a run.

    burnin status DIR

  says whether the run is running, stopped, finished or DEAD: the journal
  still has its session open, but no process holds the lock every session
  keeps on DIR (the kernel drops it however a session ends). A dead run is
  resumed.

VARIANTS

  A profile entry's variants: block expands here exactly as it does in a cluster —
  one execution per cell, each with the cell's own name, thresholds and
  BURNIN_VARIANT_<AXIS> variables. --dry-run lists the cells and their axes.

ACCELERATOR VISIBILITY

  The test's own resource limit is the allocation, as it is in a cluster. A
  limit that meets or exceeds what the PCI bus lists (the samples ask for
  "8") gets the board: --gpus all / --device nvidia.com/gpu=all, whichever
  the detected runtime prefers. A smaller nvidia.com/gpu limit gets that many
  devices, 0..N-1 (--gpus device=0 / --device nvidia.com/gpu=0 ...), and
  BURNIN_RESOURCE_LIMITS, so the runner's budget check confirms it saw only
  those; a privileged container, which sees every device node, then errors
  (exit 3) rather than folding the board. On an AMD host the container gets
  /dev/kfd plus the render node of every AMD GPU (not other vendors' nodes)
  and joins the host's numeric render/video/device-owner groups; an amd.com/gpu
  limit below the board is not isolated, and its budget makes the runner
  error rather than fold devices it was not handed. A multi-device runner
  (gpu-burn, thermal-soak, clockprobe, compute-smoke, gemm-sweep —
  docs/dev/multi-device.md) measures every device it was handed and gates on
  the worst.

  host-health requests no device, and on a host whose PCI bus lists an NVIDIA
  GPU it gets the same NVIDIA flag anyway: it reads every GPU through NVML, as
  it does in a cluster, where its image's NVIDIA_VISIBLE_DEVICES=all does it.

  A runner that reaches fewer devices than it was handed (the board, or the
  limit's count) or none, and skips, is a FAIL with the reason
  ExpectedHardwareAbsent: a device the bus lists and the runtime cannot reach
  has fallen off the bus or lost its driver.

  A test that requests no device gets the NVIDIA flag anyway when its kind's
  NVIDIA image declares NVIDIA_VISIBLE_DEVICES=all (every GPU runner does) and
  the PCI bus lists an NVIDIA GPU: in a cluster that image sees every GPU on
  the node through the NVIDIA runtime, and here it sees the same. AMD has no
  such path in a cluster or here, so an AMD test must request amd.com/gpu.

PROGRESS

  A test that sets checkpointIntervalSeconds publishes the metrics it has
  emitted so far, every interval, to the terminal and to --sink-url. A soak
  killed at minute 200 otherwise reports nothing at all.

  A checkpoint is EVIDENCE, never a verdict: thresholds are evaluated once, at
  the end, against the completed execution.

TWO MACHINES (Pair-scope tests)

  A link test needs both ends. Neither has to be in a cluster.

    hostA$ burnin run -f suite.yaml --role server --node spark-a --results-dir r/
    hostB$ burnin run -f suite.yaml --role client --peer 10.0.0.11 \
                      --peer-node spark-a --node spark-b --results-dir r/

  --role server     no --peer: the server learns the client's address when the
                    client connects
  --role client     --peer <ip|host> is the server's address
  --peer-node       the peer's name, for messages only — never for addressing

  Start ordering is yours. Start the server first if you can; a client that
  starts first retries into success rather than reporting a fabric fault. If the
  test declares a tcpSocket readinessProbe, the server end prints a line when
  its listener opens.

  THE CLIENT DECIDES. The client's results directory holds the one envelope for
  the link, naming both nodes; the server writes sidecar/server-record.json,
  which is a record of that end and not a second verdict.

N MACHINES (Group-scope tests)

  A collective needs N machines. There is no --role: Group scope has no roles,
  and BURNIN_ROLE is deliberately never set, so a runner cannot mistake rank 4
  for a client.

    spark-a$ burnin run -f suite.yaml --rank 0 --nranks 3 --collective-id "$ID" --node spark-a --results-dir r/
    spark-b$ burnin run -f suite.yaml --rank 1 --nranks 3 --collective-id "$ID" --root 10.0.0.11 \
                        --node spark-b --results-dir r/

  --collective-id s one string, identical on every rank of this run and new for
                    each run (for example from uuidgen). Required with --rank.
                    burnin merge refuses records whose ids are missing or
                    differ, and derives the merged run's identity from it
  --rank i          this machine's 0-based rank
  --nranks n        how many ranks the collective has
  --root <ip|host>  rank 0's address; required on every rank but 0

  START RANK 0 FIRST, wait for its listener, then start the rest. There is no
  scheduler here to gate on readiness, so the ordering is yours.

  NO RANK WRITES THE VERDICT. Each writes ranks/rank-NN.json; burnin merge
  folds them, because "did every rank take part" is a fact no rank can see.
  A partial collective is refused, naming the ranks that never reported.

EXIT CODES
  0  every required test passed
  1  a required test FAILED — measured, and fell short
  2  nothing was judged (everything skipped)
  3  machinery: configuration, runtime, or a runner that never reported
`

type runFlags struct {
	files      multiFlag
	profile    string
	node       string
	resultsDir string
	library    string
	runtime    string
	retries    int
	dryRun     bool
	nodes      string
	manifest   string
	pair       pairFlags
	group      groupFlags
	sink       sinkFlags
	policy     policyFlags

	detach           bool
	logPath          string
	maxInterruptions int
	signKey          string
	nodeTelemetry    time.Duration
}

type multiFlag []string

func (m *multiFlag) String() string     { return strings.Join(*m, ",") }
func (m *multiFlag) Set(v string) error { *m = append(*m, v); return nil }

func runRun(args []string) error { return runRunWith(args, nil) }

// runRunWith is `burnin run`, or a `burnin resume` of one: res is the journal
// an earlier session left, re-opened and checked, or nil for a fresh run.
func runRunWith(args []string, res *resumeRun) error {
	var f runFlags
	fs := flag.NewFlagSet("run", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	fs.Usage = func() { fmt.Fprint(os.Stderr, runUsage) }

	fs.Var(&f.files, "f", "suite YAML (repeatable)")
	fs.Var(&f.files, "file", "suite YAML (repeatable)")
	fs.StringVar(&f.profile, "profile", "", "which profile to run")
	fs.StringVar(&f.node, "node", "", "this machine's name in the results")
	fs.StringVar(&f.resultsDir, "results-dir", "", "where to write envelopes and raw output")
	fs.StringVar(&f.library, "baseline-library", "", "baseline library for fromBaseline thresholds")
	fs.StringVar(&f.runtime, "runtime", "auto", "auto|docker|podman|nerdctl")
	fs.IntVar(&f.retries, "retry-on-error", 0, "retries per test, Error only")
	fs.BoolVar(&f.dryRun, "dry-run", false, "print the resolved plan and stop")
	fs.StringVar(&f.nodes, "nodes", "", "comma-separated nodes to preview a pairSchedule over (plan / --dry-run)")
	fs.StringVar(&f.manifest, "manifest", "", "expected-inventory manifest JSON (overrides the profile's manifestRef)")
	fs.StringVar(&f.pair.role, "role", "", "server|client, for a link test across two machines")
	fs.StringVar(&f.pair.peer, "peer", "", "the server's address (client only)")
	fs.StringVar(&f.pair.peerNode, "peer-node", "", "the peer's name, for messages only")
	fs.IntVar(&f.group.rank, "rank", 0, "this machine's 0-based rank, for a Group-scope collective")
	fs.IntVar(&f.group.nranks, "nranks", 0, "how many ranks the collective has")
	fs.StringVar(&f.group.collective, "collective-id", "", "with --rank: an id every rank of this run shares; `burnin merge` refuses records whose ids are missing or differ")
	fs.StringVar(&f.group.root, "root", "", "rank 0's address, which every other rank dials")
	fs.StringVar(&f.sink.url, "sink-url", "", "POST the envelope here when the run finishes")
	fs.StringVar(&f.sink.tokenFile, "sink-token-file", "", "file holding the bearer token")
	fs.StringVar(&f.sink.hmacKeyFile, "sink-hmac-key-file", "", "file holding a shared key (32+ bytes) for the Burnin-Signature-256 header")
	fs.BoolVar(&f.sink.insecure, "sink-insecure-skip-tls-verify", false, "development only")
	fs.DurationVar(&f.sink.timeout, "sink-timeout", 30*time.Second, "per-attempt timeout")
	fs.BoolVar(&f.detach, "detach", false, "run in the background, surviving the session")
	fs.StringVar(&f.logPath, "log", "", "where a detached run writes its output")
	fs.IntVar(&f.maxInterruptions, "max-interruptions", 0, "a soak's interruption budget")
	fs.StringVar(&f.signKey, "sign-key", "", "private key that signs the results and deliveries")
	fs.DurationVar(&f.nodeTelemetry, "node-telemetry-interval", nodetelemetry.DefaultInterval, "node sampler period; 0 disables it")

	f.policy.register(fs)

	if err := fs.Parse(args); err != nil {
		return err
	}
	if res != nil {
		// The directory the person named is the one being resumed, wherever
		// the first session was told to write.
		f.resultsDir = res.dir
	}
	if f.maxInterruptions < 0 {
		return exitWith(exitError, fmt.Errorf("--max-interruptions must not be negative"))
	}
	if f.detach && os.Getenv(detachedEnv) == "" {
		if f.resultsDir == "" {
			return exitWith(exitError, fmt.Errorf("--detach needs --results-dir: a run nobody is watching must file its results somewhere"))
		}
		return startDetached(append([]string{"run"}, withoutDetach(args)...), f.resultsDir, f.logPath)
	}
	if len(f.files) == 0 {
		fs.Usage()
		return exitWith(exitError, fmt.Errorf("no suite: pass -f suite.yaml"))
	}

	node := f.node
	if node == "" {
		h, err := os.Hostname()
		if err != nil {
			return exitWith(exitError, fmt.Errorf("no --node and the hostname could not be read: %w", err))
		}
		node = h
	}

	// --rank is only "given" if it appears; rank 0 is a legal value and its
	// zero value is indistinguishable from absence, which would make every
	// machine that forgot the flag believe it was the root.
	fs.Visit(func(fl *flag.Flag) {
		if fl.Name == "rank" {
			f.group.rankSet = true
		}
	})

	rz, err := f.rendezvous(node)
	if err != nil {
		return exitWith(exitError, err)
	}
	if f.group.isGroup() {
		if err := checkCollectiveID(f.group.collective); err != nil {
			return exitWith(exitError, err)
		}
	} else if f.group.collective != "" {
		return exitWith(exitError, fmt.Errorf("--collective-id is for --rank runs; nothing else records one"))
	}

	// The sink is built BEFORE anything runs. A missing token file or a
	// malformed URL is a mistake worth catching in the first second, not after
	// a multi-hour soak has produced the result it would have carried.
	sender, err := f.sink.deliverer()
	if err != nil {
		return exitWith(exitError, err)
	}
	// The signing key too: an unreadable key found after the soak would leave
	// results that cannot be signed by anyone but whoever holds it now.
	var signer attest.Signer
	if f.signKey != "" {
		if f.resultsDir == "" && sender == nil {
			return exitWith(exitError, fmt.Errorf("--sign-key signs --results-dir and --sink-url deliveries; neither was given"))
		}
		if signer, err = attest.LoadSigner(f.signKey); err != nil {
			return exitWith(exitError, err)
		}
		if sender != nil {
			if wh, ok := sender.Deliverer.(*sink.Webhook); ok {
				wh.Signer = signer
			}
		}
	}

	s, err := loadSuite(f.files)
	if err != nil {
		return exitWith(exitError, err)
	}
	s.library = f.library
	resolved, warnings, err := s.buildPlan(f.profile, node, int32(f.retries), rz)
	if err != nil {
		return exitWith(exitError, err)
	}
	if err := s.pinManifest(&resolved, f.profile, f.manifest); err != nil {
		return exitWith(exitError, err)
	}

	// A rendezvous with nothing to rendezvous is refused, not ignored. Someone
	// who passed --role believes a link is about to be measured, and running a
	// profile of Node-scope tests instead would answer a question they did not
	// ask while looking exactly like it answered theirs.
	if rz != nil && !pairScoped(resolved) {
		flag := "--role"
		if f.group.isGroup() {
			flag = "--rank"
		}
		return exitWith(exitError, fmt.Errorf(
			"%s was given but no test in this profile is Pair- or Group-scope; nothing here measures a "+
				"link or a collective", flag))
	}
	for _, w := range warnings {
		warn("%s", w)
	}
	// #535: a group-only device the container is not in is visible and
	// unopenable, and an AMD runner then skips as if no accelerator existed.
	// Named here, against this host's own device modes, before anything runs.
	for _, t := range resolved.Tests {
		if spec, err := localrun.Translate(resolved, t); err == nil {
			for _, gap := range localrun.DeviceGroupGaps(spec) {
				warn("%s: %s", t.Name, gap)
			}
		}
	}

	// Threshold linting before anything runs, so an unsatisfiable gate is
	// reported while its author is still here rather than as a verdict on
	// hardware hours later.
	lintPlan(resolved)

	policy, err := f.policy.build()
	if err != nil {
		return exitWith(exitError, err)
	}

	if f.dryRun {
		if err := checkPolicy(resolved, policy); err != nil {
			return exitWith(exitError, err)
		}
		if err := checkScratchWritable(context.Background(), resolved, f.runtime); err != nil {
			return exitWith(exitError, err)
		}
		printPlan(resolved)
		printPairSchedules(os.Stdout, resolved, splitNodes(f.nodes))
		return nil
	}
	if f.nodes != "" {
		return exitWith(exitError, fmt.Errorf("--nodes only previews a pair schedule; use it with burnin plan or --dry-run"))
	}

	for _, t := range resolved.Tests {
		if spec, err := localrun.Translate(resolved, t); err == nil && spec.GPUAccess == localrun.GPUAMD {
			if err := amdPreflight(); err != nil {
				return exitWith(exitError, fmt.Errorf("%s: %w", t.Name, err))
			}
			break
		}
	}

	rt, err := resolveRuntime(f.runtime)
	if err != nil {
		return exitWith(exitError, err)
	}

	// Every image and mount is checked, and every image verified, before the
	// first container starts: a refusal in the first second, not after the
	// first test of a long suite has run.
	if err := verifyPolicy(context.Background(), resolved, policy); err != nil {
		return exitWith(exitError, err)
	}
	rt.Policy = policy

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	// A hangup is not a request to stop. An SSH session that drops sends one,
	// and before #759 it ended the CLI while the container ran on with nobody
	// to harvest it. A write to a terminal that is gone must not end it either.
	survivesHangup()

	fmt.Fprintf(os.Stderr, "burnin: %d test(s) on %s via %s\n", len(resolved.Tests), node, rt.Name())
	// Exited containers that a session killed outright, or a crashed host,
	// never removed, before this run adds its own.
	sweepExitedContainers(ctx, rt)
	if rz != nil && rz.Role == localrun.RoleServer {
		announceServerReady(ctx, os.Stderr, resolved)
	}

	// ONE identity for the whole run, minted before anything executes. Every
	// checkpoint and the final verdict carry it, so a consumer can join a
	// soak's progress to its outcome — which is the entire point of publishing
	// progress at all.
	var id *RunIdentity
	var journal *fileJournal
	journalled := f.resultsDir != "" && rz == nil
	if res != nil {
		journal = res.j
		if digest, err := planDigest(resolved); err != nil || digest != journal.st.PlanDigest {
			return exitWith(exitError, fmt.Errorf("the suite no longer resolves to the plan this run started with "+
				"(it was edited, or a variant or image changed); a soak cannot be continued under a different test"))
		}
		id = runIdentityOf(journal.st.Node, journal.st.RunUID, journal.st.Fingerprint)
		sweepRunContainers(ctx, rt, journal, res.note)
		if f := journal.st.InFlight; f != nil && f.Container != "" {
			// A session that was killed outright never stopped its container;
			// it must not burn alongside the segment that replaces it.
			report, _ := rt.StopContainer(f.Container)
			res.note.StoppedContainer = report
		}
		// And every member of a mixed-load stage it had running together.
		for _, f := range journal.st.StageInFlight {
			if f.Container == "" {
				continue
			}
			report, _ := rt.StopContainer(f.Container)
			res.note.StoppedContainer = strings.TrimPrefix(res.note.StoppedContainer+"; "+report, "; ")
		}
		if err := journal.startSession(res.host, res.note); err != nil {
			return exitWith(exitError, fmt.Errorf("opening a new session: %w", err))
		}
	} else {
		if id, err = NewRunIdentity(node); err != nil {
			return exitWith(exitError, err)
		}
		if uid := detachedRunUID(); uid != "" {
			// The id the launcher named this run's systemd unit after.
			id.run.UID = uid
		}
		if journalled {
			if journal, err = openFreshJournal(f.resultsDir, resolved, id, node, args, int32(f.maxInterruptions)); err != nil {
				return exitWith(exitError, err)
			}
			defer journal.unlock()
		}
	}
	// Every container carries the run's id, and one still running when the
	// run is interrupted is stopped, with a line saying whether that was
	// confirmed (#584).
	rt.RunID = id.run.UID
	rt.Logf = warn
	// And the path of the lock this session holds while it lives, so a later
	// sweep removes its exited containers only once it is gone.
	if journal != nil {
		rt.SessionLock = lockLabel(journal.dir)
	} else {
		var release func()
		rt.SessionLock, release = lockRunFile(id.run.UID)
		defer release()
	}

	hooks := Hooks(os.Stderr)
	if f.resultsDir != "" {
		// Each attempt's fenced artifacts, filed as the attempt ends so an
		// interrupted run keeps the evidence of every attempt that finished
		// (artifacts.go).
		hooks.OnAttempt = artifactHook(f.resultsDir, hooks.OnAttempt)
		// Each attempt's stdout and stderr, in raw/ (raw_output.go).
		hooks.OnExecution = rawExecutionHook(f.resultsDir)
	}
	hooks.OnCheckpoint = checkpointHook(ctx, os.Stderr, id, resolved, sender, rz)

	opts := localrun.Options{MaxInterruptions: int32(f.maxInterruptions)}
	if journal != nil {
		opts.Journal = journal
		opts.MaxInterruptions = journal.st.MaxInterruptions
		if res != nil {
			opts.Resume = journal.resumeState(res.cause, res.from)
		}
	}
	nt, stopSampler := startNodeTelemetry(ctx, f.nodeTelemetry, f.resultsDir)
	opts.NodeTelemetry = nt
	report, runErr := localrun.RunWithOptions(ctx, resolved, rt, hooks, opts)
	stopSampler()
	if journal != nil {
		end, finished := "completed", runErr == nil && ctx.Err() == nil
		switch {
		case ctx.Err() != nil:
			end = "stopped: " + stopReason()
		case runErr != nil:
			end = "stopped: " + runErr.Error()
		}
		if err := journal.endSession(end, finished); err != nil {
			warn("the journal could not record how this session ended: %v", err)
		}
		if !finished {
			fmt.Fprintf(os.Stderr, "burnin: the run is not over; continue it with: burnin resume %s\n", f.resultsDir)
		}
	}
	if runErr != nil && ctx.Err() == nil {
		return exitWith(exitError, runErr)
	}

	if f.resultsDir != "" {
		fileResultsAs(f.resultsDir, id, report, rz, resolved, signer)
	}

	if sender != nil {
		if !deciding(rz) {
			// A server end has no verdict to deliver, and posting one would put
			// a second document about one link into a consumer's history.
			fmt.Fprintf(os.Stderr, "burnin: not delivering from the server end — the client sends the link's envelope\n")
		} else if env, err := id.Final(report); err != nil {
			warn("no envelope to deliver: %v", err)
		} else {
			deliver(ctx, os.Stderr, sender, env)
		}
	}

	printSummary(report)
	if !deciding(rz) {
		// Said every time, because a server-side exit code is the thing most
		// likely to be mistaken for the link's verdict by whatever script is
		// reading it.
		fmt.Printf("\nThis is the SERVER end. The client's result is the link's verdict;\n" +
			"what is written here is a record of this end, not a second opinion.\n")
	}
	if ctx.Err() != nil {
		return exitWith(exitError, fmt.Errorf("interrupted before every test reached a verdict"))
	}
	return exitWith(codeFor(report, resolved), nil)
}

// codeFor turns a report into a process exit code.
func codeFor(rep localrun.Report, p localrun.Plan) int {
	required := map[string]bool{}
	for _, t := range p.Tests {
		required[t.Name] = t.Required
	}

	var sawFail, sawError bool
	for _, r := range rep.Results {
		if !required[r.Name] {
			// An optional test is recorded and does not decide the run.
			continue
		}
		switch r.Phase {
		case api.RunFailed:
			sawFail = true
		case api.RunError:
			sawError = true
		}
	}
	switch {
	case sawFail:
		return exitFail
	case sawError:
		return exitError
	case localrun.MissingEvidence(p, rep.Results):
		// Fewer required passes than spec.minimumEvidence — every required
		// test skipped, in the default case. The operator's rule, by the
		// same function.
		return exitNothingJudged
	default:
		return exitPass
	}
}

// exitErr carries a code out through main.
type exitErr struct {
	code int
	err  error
}

func (e *exitErr) Error() string {
	if e.err == nil {
		return ""
	}
	return e.err.Error()
}

func exitWith(code int, err error) error {
	if code == exitPass && err == nil {
		return nil
	}
	return &exitErr{code: code, err: err}
}

// Hooks writes progress as it happens.
//
// To stderr, so a document or a summary on stdout stays clean and pipeable.
//
// A test's line is opened when it starts and finished when it settles. The
// members of a mixed-load stage all start before any settles, so a line still
// open when another test starts or settles is closed as "started", and the
// settled test gets a line of its own.
func Hooks(w *os.File) localrun.Hooks {
	open := ""
	closeOpen := func() {
		if open != "" {
			fmt.Fprintf(w, "started\n")
			open = ""
		}
	}
	return localrun.Hooks{
		OnTestStart: func(name string) {
			closeOpen()
			fmt.Fprintf(w, "  %-28s ", name)
			open = name
		},
		OnTestComplete: func(r localrun.TestResult) {
			if open != r.Name {
				closeOpen()
				fmt.Fprintf(w, "  %-28s ", r.Name)
			}
			open = ""
			fmt.Fprintf(w, "%-8s %s\n", r.Phase, firstLineOf(r.Message))
		},
		OnWarning: func(test, message string) {
			closeOpen()
			warn("%s: %s", test, message)
		},
	}
}

// checkpointHook publishes a test's progress while it is still running.
//
// Two things happen, and only one of them may fail loudly. The progress line
// goes to the terminal always, because it is the thing a person watching a
// twelve-hour soak actually wants. The DELIVERY is best-effort: a checkpoint is
// evidence about a run that has not finished, and a sink that rejects one must
// never stop the run or change its verdict. So a failure is warned about and
// the soak continues — the opposite posture to the final envelope, which is the
// verdict and is worth saying loudly about.
//
// Nothing is delivered from a Pair server end, for the same reason its final
// envelope is not: the client decides the link, and a second document about one
// link in a consumer's history is worse than none.
func checkpointHook(
	ctx context.Context,
	w *os.File,
	id *RunIdentity,
	p localrun.Plan,
	sender *sink.Sender,
	rz *localrun.Rendezvous,
) func(localrun.Checkpoint) {
	return func(c localrun.Checkpoint) {
		fmt.Fprintf(w, "\n  %-28s checkpoint %d: %s\n", c.Test, c.Sequence, summariseMetrics(c.Metrics))

		if sender == nil || !deciding(rz) {
			return
		}
		t, ok := testNamed(p, c.Test)
		if !ok {
			return
		}
		env, err := id.Checkpoint(c, string(t.Spec.Kind), t.Spec.Scope, localrun.NodesFor(p, t))
		if err != nil {
			warn("checkpoint %d not delivered: %v", c.Sequence, err)
			return
		}
		if err := sender.Send(ctx, &env); err != nil {
			warn("checkpoint %d not delivered: %v", c.Sequence, err)
		}
	}
}

func testNamed(p localrun.Plan, name string) (localrun.PlannedTest, bool) {
	for _, t := range p.Tests {
		if t.Name == name {
			return t, true
		}
	}
	return localrun.PlannedTest{}, false
}

// summariseMetrics renders a checkpoint for a human watching a long soak.
//
// Sorted, because Go randomises map iteration and a progress line whose fields
// move between samples is one nobody can read down a column.
func summariseMetrics(m map[string]string) string {
	if len(m) == 0 {
		return "(no metrics yet)"
	}
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	parts := make([]string, 0, len(keys))
	for _, k := range keys {
		parts = append(parts, k+"="+m[k])
	}
	line := strings.Join(parts, " ")
	if len(line) > 120 {
		line = line[:117] + "..."
	}
	return line
}

func firstLineOf(s string) string {
	line, _, _ := strings.Cut(strings.TrimSpace(s), "\n")
	if len(line) > 96 {
		line = line[:93] + "..."
	}
	return line
}

// checkScratchWritable is the launch path's scratch-directory check (#1134),
// made for every test before anything runs, so --dry-run shows a directory the
// runner cannot write. A real run makes it again in the launch path, after the
// pull, where the image's USER can always be read.
func checkScratchWritable(ctx context.Context, p localrun.Plan, runtimeName string) error {
	var rt localrun.ContainerRuntime
	if r, err := resolveRuntime(runtimeName); err == nil {
		rt = r
	}
	var refusals []string
	for _, t := range p.Tests {
		spec, err := localrun.Translate(p, t)
		if err != nil {
			continue // refused, with its own message, when it runs
		}
		refusal, warnings := localrun.HostPathWriteCheck(ctx, rt, spec)
		for _, w := range warnings {
			warn("%s: %s", t.Name, w)
		}
		if refusal != "" {
			refusals = append(refusals, t.Name+": "+refusal)
		}
	}
	if len(refusals) > 0 {
		return errors.New(strings.Join(refusals, "\n"))
	}
	return nil
}

// resolveRuntime picks a container runtime.
func resolveRuntime(name string) (*localrun.CLIRuntime, error) {
	if name == "" || name == "auto" {
		rt, err := localrun.DetectRuntime()
		if err != nil {
			return nil, fmt.Errorf("%w — install one, or pass --runtime", err)
		}
		return rt, nil
	}
	return localrun.NewRuntime(name)
}

// lintPlan reports thresholds that can never do what their author intended.
//
// Advisory, exactly as in the operator: it changes nothing about evaluation,
// which still fails closed. The point is to say it at authoring time, while
// someone is standing here, rather than have it surface as a hardware verdict.
func lintPlan(p localrun.Plan) {
	for _, t := range p.Tests {
		for _, problem := range verdict.ValidateThresholdsForKind(t.Spec.Kind, t.Spec.Thresholds) {
			warn("%s threshold %d (%s): %s", t.Name, problem.Index, problem.Metric, problem.Reason)
		}
	}
}

func printPlan(p localrun.Plan) {
	fmt.Printf("node: %s\n", p.Node)
	fmt.Printf("failFast: %v   retryOnError: %d\n", p.FailFast, p.RetryOnErrorLimit)
	if rz := p.Rendezvous; rz != nil {
		// Printed before the tests, because it is the thing most worth checking
		// before walking to the other machine.
		fmt.Printf("role: %s", rz.Role)
		if rz.PeerHost != "" {
			fmt.Printf("   peer: %s", rz.PeerHost)
		}
		if rz.PeerNode != "" {
			fmt.Printf("   peer node: %s", rz.PeerNode)
		}
		if deciding(rz) {
			fmt.Printf("\n(this end decides the link's verdict)")
		} else {
			fmt.Printf("\n(the client end decides; this end writes a record)")
		}
		fmt.Println()
	}
	fmt.Println()
	for i, t := range p.Tests {
		spec, err := localrun.Translate(p, t)
		image := spec.Image
		if err != nil {
			image = "UNRESOLVED: " + err.Error()
		}
		req := "optional"
		if t.Required {
			req = "required"
		}
		fmt.Printf("%d. %-24s %-9s %s\n", i+1, t.Name, req, image)
		// The cell's axes, where this line is one cell of an expanded entry.
		// Printed because the arithmetic is otherwise invisible: one profile
		// entry with four precision variants is four numbered lines here, and
		// without the labels a reader has only the names to tell them apart —
		// which is exactly what TestResult.VariantAxes exists so that a
		// consumer does not have to do.
		if len(t.Axes) > 0 {
			pairs := make([]string, 0, len(t.Axes))
			for _, k := range plan.SortedAxisKeys(t.Axes) {
				pairs = append(pairs, fmt.Sprintf("%s=%s", k, t.Axes[k]))
			}
			fmt.Printf("     variant of %s   %s\n", t.Parent, strings.Join(pairs, " "))
		}
		if len(t.Spec.Thresholds) > 0 {
			for _, th := range t.Spec.Thresholds {
				fmt.Printf("     gate %s %s %s\n", th.Metric, th.Comparison, th.Value)
			}
		}
	}
}

func printSummary(rep localrun.Report) {
	fmt.Printf("\n%s — %d passed, %d failed, %d errored, %d skipped\n",
		rep.Phase, rep.Summary.Passed, rep.Summary.Failed, rep.Summary.Errored, rep.Summary.Skipped)

	for _, r := range rep.Results {
		if s := r.Segments; s != nil {
			// Whether a passing soak was a soak: how much of it burned, and how
			// continuously.
			c := s.Continuity
			fmt.Printf("\n%s: %d/%d segment(s) of %ds; %d interruption(s); longest gap in load %ds; load duty %s%%\n",
				r.Name, s.Completed, s.Required, s.SegmentSeconds, c.Interruptions, c.MaxLoadGapSeconds, orDash(c.LoadDutyPct))
		}
		if r.Phase == api.RunPassed || r.Phase == api.RunSkipped {
			continue
		}
		fmt.Printf("\n%s: %s\n", r.Name, r.Phase)
		if r.Message != "" {
			fmt.Printf("  %s\n", r.Message)
		}
		for _, v := range r.Violations {
			// The cause first: it is the difference between replacing a part
			// and fixing a profile.
			fmt.Printf("  [%s] %s — %s\n", v.Cause, v.Metric, v.Reason)
		}
	}
}

func orDash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}

// writeResults lays out a results directory.
//
// The same shape `burnin report --results-dir` reads, so the two halves of the
// CLI fit together without a format anyone has to remember.
// requiredNames is which tests decide the run's exit code, for a rank record
// that will be merged on another machine where no plan exists.
func requiredNames(p localrun.Plan) map[string]bool {
	out := map[string]bool{}
	for _, t := range p.Tests {
		out[t.Name] = t.Required
	}
	return out
}

// fileResults writes, seals and (with a signer) signs a run's results. Each
// step's failure is a warning, never a changed verdict: the run happened, and
// what is missing — unsealed, unsigned — is visible to 'burnin verify'.
func fileResults(dir string, rep localrun.Report, rz *localrun.Rendezvous, p localrun.Plan, signer attest.Signer) {
	id, err := NewRunIdentity(rep.Node)
	if err != nil {
		warn("results were not written: %v", err)
		return
	}
	fileResultsAs(dir, id, rep, rz, p, signer)
}

// fileResultsAs writes, seals and (with a signer) signs a run's results under
// the identity its checkpoints and delivered verdict carry.
func fileResultsAs(dir string, id *RunIdentity, rep localrun.Report, rz *localrun.Rendezvous, p localrun.Plan, signer attest.Signer) {
	if err := writeResultsAs(dir, id, rep, rz, p); err != nil {
		warn("results were not written: %v", err)
		return
	}
	if err := sealDir(dir); err != nil {
		warn("results were written but not sealed: %v", err)
		return
	}
	if signer == nil {
		return
	}
	// Signed only after the seal, and only a directory verifyDir accepts:
	// the signature is over SHA256SUMS, so it covers every file the run wrote.
	dst, _, err := signTarget(dir, "", signer)
	if err != nil {
		warn("results were sealed but not signed: %v", err)
		return
	}
	fmt.Fprintf(os.Stderr, "burnin: signed %s with key %s\n", dst, signer.KeyID())
}

func thresholdsByName(p localrun.Plan) map[string][]api.Threshold {
	out := map[string][]api.Threshold{}
	for _, t := range p.Tests {
		if len(t.Spec.Thresholds) > 0 {
			out[t.Name] = t.Spec.Thresholds
		}
	}
	return out
}

func writeResults(dir string, rep localrun.Report, rz *localrun.Rendezvous, p localrun.Plan) error {
	id, err := NewRunIdentity(rep.Node)
	if err != nil {
		return err
	}
	return writeResultsAs(dir, id, rep, rz, p)
}

// writeResultsAs files a run's results under the identity its checkpoints and
// its delivered verdict carry, so the filed envelope is about the SAME run —
// across every session of a resumed one, too.
func writeResultsAs(dir string, id *RunIdentity, rep localrun.Report, rz *localrun.Rendezvous, p localrun.Plan) error {
	// raw/ always; the verdict directory only where a verdict is produced. An
	// empty envelopes/ on a server end reads as a run that lost its results.
	if err := privateDir(dir); err != nil {
		return err
	}
	if err := privateSubdir(filepath.Join(dir, "raw")); err != nil {
		return err
	}

	runFile := map[string]any{
		"node":       rep.Node,
		"phase":      string(rep.Phase),
		"startedAt":  rep.StartedAt.UTC().Format(time.RFC3339),
		"finishedAt": rep.FinishedAt.UTC().Format(time.RFC3339),
	}
	if err := writeJSON(filepath.Join(dir, "run.json"), runFile); err != nil {
		return err
	}

	// EVERY RANK of a collective writes a record, and none writes an envelope.
	//
	// Not because a rank has nothing to say, but because no rank can say the
	// thing that matters: "did every rank take part" is invisible from inside
	// one of them. The verdict is rendered by `burnin merge`, which is the only
	// thing that can count to N — see pkg/group.Verdict, which refuses a
	// partial turnout for Pass and for Skip alike.
	if rz != nil && rz.Rank != nil {
		rec := rankRecord{
			Rank:            int(*rz.Rank),
			CollectiveID:    rz.CollectiveID,
			NRanks:          int(rz.NRanks),
			Node:            rep.Node,
			Phase:           string(rep.Phase),
			StartedAt:       rep.StartedAt.UTC(),
			FinishedAt:      rep.FinishedAt.UTC(),
			Results:         rep.Results,
			Required:        requiredNames(p),
			Thresholds:      thresholdsByName(p),
			MinimumEvidence: p.MinimumEvidence,
			Fingerprint:     fingerprint(rep.Node),
			Note: "One rank of a collective. NOT a verdict: a group verdict is about the " +
				"COLLECTIVE, and no single rank knows whether every other rank took part. " +
				"Run `burnin merge` over the directory holding every rank's record.",
		}
		return writeJSON(filepath.Join(dir, "ranks", rankRecordName(rec.Rank)), rec)
	}

	// The SERVER end of a link writes a sidecar, not an envelope.
	//
	// Into its own directory, so `burnin report --results-dir <dir>/envelopes`
	// cannot pick it up: a Pair verdict is about the LINK and there is exactly
	// one of them. Two envelopes for one measurement would render as two
	// results, and an engineer comparing them would be comparing a measurement
	// against its own echo.
	if !deciding(rz) {
		rec := map[string]any{
			"role":     rz.Role,
			"node":     rep.Node,
			"peerNode": rz.PeerNode,
			"phase":    string(rep.Phase),
			"note": "The server end of a link test. Not a verdict: the client's " +
				"envelope is the measurement. Kept because a server that failed " +
				"or never started explains a client result that otherwise looks " +
				"like a fabric fault.",
			"results": rep.Results,
		}
		return writeJSON(filepath.Join(dir, "sidecar", "server-record.json"), rec)
	}

	env, err := id.Final(rep)
	if err != nil {
		return err
	}
	return writeJSON(filepath.Join(dir, "envelopes", "001-RunPhaseChanged.json"), env)
}

func writeJSON(path string, v any) error {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	return writePrivateFile(path, append(b, '\n'))
}

// amdPreflight checks the host for AMD device nodes. A variable so a test that
// simulates an AMD machine (internal/simdevice) can supply its own answer.
var amdPreflight = localrun.AMDPreflight
