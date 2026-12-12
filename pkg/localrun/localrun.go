// Package localrun runs a burn-in profile on a machine that is not a cluster
// member.
//
// # Why this is a package and not a command
//
// GEP-0178 is a dual-path design: burn-in at enrollment time on a bare host, and
// the comprehensive suite in-cluster. It matters most for exactly the hardware
// that needs it, because a node whose defect prevents it from joining a cluster
// cannot be tested by an operator that requires it to have joined one.
//
// The obvious way to build the bare-metal path is a second implementation. That
// would reproduce, deliberately, the defect this solution already has on record:
// a second dispatcher running a DIFFERENT test under the same TestKind name,
// with no way to reconcile the two verdicts. So the sequencing lives here, in a
// public package, and every dispatcher imports it rather than restating it.
//
// # What was already free
//
// Almost everything below the sequencing. The runners are standard-library Go
// and CUDA with no Kubernetes assumptions: a peer address can be a plain IP, a
// Pair server learns its peer from the connection rather than from DNS, and
// RLIMIT_MEMLOCK is easier to set under `docker run` than under a PodSpec.
// pkg/runner parses, pkg/verdict judges, pkg/contract emits, pkg/runnerimages
// says which image implements a kind. This package is the part that decides what
// runs, in what order, with what retries, and what the verdict is.
//
// # The rule that governs the whole file
//
// The decision table below MUST match internal/controller's completeAttempt and
// attemptOutcome. Not approximately — exactly, because the promise of the design
// is that two dispatchers reach the same verdict from the same evidence, and a
// divergence would show up as a node that passes on one path and fails on the
// other. conformance_test.go encodes the table as data and names the controller
// code each row mirrors. Extracting a shared state machine both consume is the
// right long-term answer and is deliberately deferred; the table is the cheap
// thing that catches the drift now.
package localrun

import (
	"context"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	api "github.com/baldwinSPC/glimmer-burnin/api/v1alpha1"
	"github.com/baldwinSPC/glimmer-burnin/pkg/contract"
	"github.com/baldwinSPC/glimmer-burnin/pkg/plan"
	"github.com/baldwinSPC/glimmer-burnin/pkg/runner"
	"github.com/baldwinSPC/glimmer-burnin/pkg/verdict"
)

// Plan is what to run. It is resolved by the caller from profile and test
// definitions, so this package needs no opinion about where those came from.
type Plan struct {
	// Node is the machine's name, used to attribute results.
	Node string
	// Vendor is this host's accelerator vendor — nvidia, amd, intel,
	// tenstorrent — as pkg/hostinfo derives it from PCI IDs. Empty where nothing
	// established one, which is not a mismatch: absence is not a declaration, and
	// an unknown vendor resolves exactly as it did before the field existed.
	//
	// It is here because IMAGE SELECTION DEPENDS ON IT. The operator reads the
	// same fact from a NodeFingerprint; this path reads it from the PCI bus. Two
	// sources for one question, and the same ladder consuming them, so the two
	// dispatchers cannot resolve different images for the same test on the same
	// hardware.
	Vendor string
	// Vendors holds the PCI inventory when the caller can supply all accelerators.
	Vendors []string
	// HostIP is this machine's primary address, as pkg/hostinfo establishes it
	// from the routing table. Empty where none could be found.
	//
	// It is here for the same reason Vendor is: a BurnInTest may ask for it,
	// and the two dispatchers must answer from equally authoritative sources.
	// In a cluster `valueFrom.fieldRef: status.hostIP` is filled by the kubelet;
	// here it is filled from this field, which the caller probes. Resolved by
	// the CALLER rather than by Translate so that translation stays a pure
	// function of the plan — the same reason Node and Vendor are not probed
	// here either.
	HostIP string
	// PCIAccelerators is how many accelerators of each vendor this machine's
	// PCI bus lists, as pkg/hostinfo reads it. Nil or a missing vendor means
	// nothing is known, and no result is changed because of it.
	//
	// It is what turns a device that fell off the bus into a Fail: the bus
	// still lists a device the runtime can no longer reach, so a runner that
	// saw none (and skipped) or fewer (and measured the rest) is contradicted
	// by the machine itself. See expectedHardwareAbsent.
	PCIAccelerators map[string]int
	// Tests run in order. A profile is an ordered list, and the order is part of
	// what it means: a smoke test that gates a soak has to run first.
	Tests []PlannedTest
	// FailFast stops the run at the first required test that does not pass.
	FailFast bool
	// MinimumEvidence is the profile's spec.minimumEvidence: how many required
	// tests must settle Passed on this machine before the run may be Passed.
	// Zero means verdict.DefaultMinimumEvidence. See MissingEvidence.
	MinimumEvidence int32
	// RetryOnErrorLimit is how many times an Error may be retried, per test.
	// Zero means no retries, which is the operator's default too.
	RetryOnErrorLimit int32
	// Rendezvous is set when this host is ONE END of a multi-host test. Nil for
	// an ordinary single-machine run, and a Pair-scope test then runs with
	// BURNIN_ROLE unset — which the runners already treat as "not applicable"
	// and skip cleanly, rather than half-running a link test against nobody.
	Rendezvous *Rendezvous
}

// Rendezvous is where the other end of a multi-host test is.
//
// In a cluster the operator supplies a Service DNS name because it has one; the
// runners never needed it. Their control channel is their own: a server takes
// conn.RemoteAddr() and never resolves anything, and a client dials whatever
// address it is handed. So a bare-metal pair is the same protocol with a plain
// IP substituted for the DNS name, which is why this is a few fields and not a
// second rendezvous design.
type Rendezvous struct {
	// Role is "server" or "client". The CLIENT IS THE DECIDING SIDE, here as at
	// Pair scope in the operator: it is where perftest and nccl-tests report.
	Role string
	// PeerHost is the address the client dials. Empty for a server, which
	// learns its peer when the peer connects.
	PeerHost string
	// PeerNode is the peer's name FOR MESSAGES ONLY. Never for addressing —
	// a node name is not a route, and treating it as one turns a naming
	// mismatch into what reads as a fabric fault.
	PeerNode string

	// The Group variables. Plumbed through the same path even though multi-host
	// Group orchestration is not wired up yet: the cost is these few lines, and
	// it keeps ONE env contract across both dispatchers instead of two that
	// drift until someone notices.
	Rank     *int32
	NRanks   int32
	RootHost string
	RootNode string
	// CollectiveID names the collective this rank belongs to. It is recorded in
	// the rank's record for `burnin merge` and never reaches a runner.
	CollectiveID string
}

// Roles.
const (
	RoleServer = "server"
	RoleClient = "client"
)

// pairNodes returns the nodes a link result names, in target order.
//
// Target order, not local-first: the operator emits [server, client] and a
// result that reorders them by which host happened to render it would not
// compare with the same link measured in a cluster.
func (r *Rendezvous) pairNodes(local string) []string {
	if r == nil || r.PeerNode == "" {
		return []string{local}
	}
	if r.Role == RoleClient {
		return []string{r.PeerNode, local}
	}
	return []string{local, r.PeerNode}
}

// groupNodes returns the nodes ONE RANK can honestly name.
//
// Just itself — and that is the whole reason `burnin merge` exists.
//
// A Group result names EVERY rank's node, because the verdict is about the
// collective. But no single rank knows the others' node names: the rendezvous
// contract carries BURNIN_ROOT_NODE and DELIBERATELY NOT A RANK LIST, so a rank
// that invented the roster would be inventing hardware it never heard from.
// The operator knows the roster because it planned the run; here the roster is
// only assembled when the per-rank records are merged.
//
// So a rank's own record names one node, truthfully, and the merged result
// names all N. A rank that padded its list with the root's name would produce
// a record claiming to be about two machines when it is about one.
func (r *Rendezvous) groupNodes(local string) []string {
	return []string{local}
}

// PlannedTest is one test, with its spec pinned.
//
// An ALIAS for plan.Test, which is the same type the operator materialises its
// own plan into. It is the same type on purpose: variant expansion produces
// these, and expansion is shared (see pkg/plan) precisely because this
// dispatcher used to drop variants on the floor. A parallel struct here would
// have made "the two dispatchers plan the same executions" a claim rather than
// a fact.
//
// Required tests participate in FailFast and in the run's own verdict; an
// optional test that fails is recorded and does not condemn the run. Axes and
// Parent are the variant labels the cell came from, carried and echoed and
// never interpreted.
type PlannedTest = plan.Test

// Hooks let an embedding agent observe a run as it happens.
//
// OnTestComplete exists because the control plane's dispatch has a hard
// execution-time ceiling and needs to publish results as each test finishes
// rather than accumulating them until the end. Every hook is optional.
type Hooks struct {
	// OnTestStart fires before the first attempt of a test.
	OnTestStart func(test string)
	// OnAttempt fires after each attempt, before the decision is made. Useful
	// for progress; not a decision point.
	OnAttempt func(test string, attempt int32, res runner.Result)
	// OnExecution observes each attempt's streams and process exit as the
	// runtime returned them, before anything parses them. Evidence for raw/;
	// not a decision point.
	OnExecution func(test string, attempt int32, execution Execution)
	// OnTestComplete fires once per test, when it settles.
	OnTestComplete func(TestResult)
	// OnCheckpoint fires while a test is still running, every
	// spec.checkpointIntervalSeconds, with the metrics the runner has emitted
	// so far.
	//
	// A CHECKPOINT IS EVIDENCE, NEVER A VERDICT. Nothing in this package reads
	// what it publishes; thresholds are evaluated once, at the end, against the
	// completed execution. A mid-run sample that dips below a floor is not a
	// failure, because the run is not over — and a consumer that treated one as
	// a verdict would condemn hardware for a moment it was told to expect.
	OnCheckpoint func(Checkpoint)
}

// Checkpoint is a test's progress, published while it is still running.
//
// It exists for the case a long soak is most likely to meet: a multi-hour
// thermal soak that is cancelled, killed at its deadline, or lost to a reboot
// at minute 200 otherwise reports NOTHING AT ALL, because a runner's metrics
// only reach the report when the container exits. The operator has published
// these since checkpointIntervalSeconds was added; this dispatcher buffered
// stdout until exit and so could not, which is the drift the parity ledger
// pins.
type Checkpoint struct {
	// Test is the execution's name — a variant cell's own name, where the entry
	// was expanded.
	Test string
	// Sequence orders checkpoints within one run. Derived from elapsed time
	// rather than counted, exactly as the operator derives it, so it is stable
	// across a retry and a receiver's dedupe still works.
	Sequence int
	// Attempt is which execution of this test is being sampled.
	Attempt int32
	// Metrics is what the runner has emitted so far, parsed by the same
	// pkg/runner both dispatchers use.
	Metrics map[string]string
	At      time.Time
}

func (h Hooks) checkpoint(c Checkpoint) {
	if h.OnCheckpoint != nil {
		h.OnCheckpoint(c)
	}
}

func (h Hooks) testStart(name string) {
	if h.OnTestStart != nil {
		h.OnTestStart(name)
	}
}

func (h Hooks) attempt(name string, n int32, res runner.Result) {
	if h.OnAttempt != nil {
		h.OnAttempt(name, n, res)
	}
}

func (h Hooks) execution(name string, n int32, e Execution) {
	if h.OnExecution != nil {
		h.OnExecution(name, n, e)
	}
}

func (h Hooks) testComplete(r TestResult) {
	if h.OnTestComplete != nil {
		h.OnTestComplete(r)
	}
}

// Report is the run's outcome.
type Report struct {
	Node       string
	Phase      api.RunPhase
	StartedAt  time.Time
	FinishedAt time.Time
	Results    []TestResult
	// Summary counts executions, matching the envelope's units.
	Summary Summary
	// Stages are the folded verdicts of the plan's mixed-load stages on this
	// host, one per stage whose members all have a result; nil for a plan
	// without stages. See stage.go.
	Stages []api.StageResult
}

// Summary counts results by phase.
type Summary struct{ Passed, Failed, Errored, Skipped int32 }

// TestResult is one test's outcome, shaped to match what the operator records so
// a caller can build an identical envelope from either dispatcher.
type TestResult struct {
	Name string
	Kind string
	// Scope travels with the result because a consumer needs it to read the
	// verdict at all: a Pair result is a statement about the LINK between its
	// two nodes, and without it that is indistinguishable from two single-node
	// claims. The operator has always delivered it; this dispatcher EXECUTED
	// Pair scope while delivering Scope:"" — the same-contract-two-assemblers
	// drift the parity guard in cmd/burnin now pins (found while writing it).
	Scope      api.TestScope
	Phase      api.RunPhase
	Nodes      []string
	StartedAt  time.Time
	FinishedAt time.Time
	Metrics    map[string]string
	Message    string

	// VariantAxes are the labels of the variant cell this execution came from,
	// or nil for a test with no variants. Delivered in the envelope so a report
	// can group a sweep's cells without parsing them back out of names — see
	// contract.TestResult.VariantAxes, which is the field this feeds.
	VariantAxes map[string]string

	Violations   []api.Violation
	NotEvaluated []api.NotEvaluated
	Applied      []api.AppliedGate
	Unmeasurable []string

	// RunnerImages are the image references this dispatcher handed to the
	// container runtime, one per distinct image across the attempts, sorted.
	// The operator records the kubelet's imageID for the same field; here the
	// resolved reference is what is known, and it is a digest only where the
	// reference was pinned by one. See contract.TestResult.RunnerImages.
	RunnerImages []string

	RepeatsRequired  int32
	RepeatsCompleted int32
	ErrorRetries     int32
	Attempts         []Attempt

	// Segments is set for a soak this dispatcher segmented, which it does only
	// when journalling (see Options.Journal); nil otherwise.
	Segments *Segments `json:",omitempty"`
}

// scopeOf mirrors the CRD's defaulting: an unset scope means Node.
func scopeOf(spec api.BurnInTestSpec) api.TestScope {
	if spec.Scope == "" {
		return api.ScopeNode
	}
	return spec.Scope
}

// Attempt is one execution.
type Attempt struct {
	Attempt    int32
	Trigger    api.AttemptTrigger
	Phase      api.RunPhase
	ExitCode   int
	StartedAt  time.Time
	FinishedAt time.Time
	Metrics    map[string]string
	Message    string
}

// Clock is injectable so tests are not timing-dependent.
type Clock func() time.Time

// Run executes a plan.
//
// It returns an error only when the run could not proceed at all — a runtime
// that cannot be reached, a context that was cancelled. A test that fails, errors
// or is skipped is a RESULT, not an error: collapsing those into Go errors would
// be the same category mistake as collapsing Error into Fail.
func Run(ctx context.Context, p Plan, rt ContainerRuntime, h Hooks) (Report, error) {
	return runWithClock(ctx, p, rt, h, time.Now)
}

func runWithClock(ctx context.Context, p Plan, rt ContainerRuntime, h Hooks, now Clock) (Report, error) {
	return runPlan(ctx, p, rt, h, now, Options{})
}

func runPlan(ctx context.Context, p Plan, rt ContainerRuntime, h Hooks, now Clock, o Options) (Report, error) {
	rep := Report{Node: p.Node, StartedAt: now()}
	settled := map[string]TestResult{}
	if r := o.Resume; r != nil {
		if !r.StartedAt.IsZero() {
			rep.StartedAt = r.StartedAt
		}
		for _, s := range r.Settled {
			settled[s.Name] = s
		}
	}

	// Refused before anything runs, as the operator refuses at plan time: one
	// brain, two dispatchers.
	tests := make([]PlannedTest, len(p.Tests))
	for i, t := range p.Tests {
		ft, err := soakChecked(t)
		if err != nil {
			return rep, err
		}
		tests[i] = ft
	}

	// Stages are validated and their combined windows pinned before anything
	// runs, through the operator's rules.
	if err := plan.PlanStages(tests); err != nil {
		return rep, err
	}
	if spans := plan.StageSpans(tests); len(spans) > 0 && o.Journal != nil {
		if _, ok := o.Journal.(StageJournal); !ok {
			return rep, fmt.Errorf("stage %q: this run's journal cannot record a stage's members in flight together, "+
				"so a resume could not stop them all; no stage runs under it", spans[0].Name)
		}
	}

	for i := 0; i < len(tests); i++ {
		t := tests[i]
		if err := ctx.Err(); err != nil {
			rep.FinishedAt = now()
			rep.Phase = runPhase(p, rep.Results)
			return rep, err
		}

		if t.Stage != "" {
			last := i
			for last+1 < len(tests) && tests[last+1].Stage == t.Stage {
				last++
			}
			members := tests[i : last+1]
			i = last
			for _, m := range members {
				h.testStart(m.Name)
			}
			results, err := runStage(ctx, p, members, rt, h, now, rep.StartedAt, o, settled)
			if err != nil {
				return rep, err
			}
			stop := false
			for j, res := range results {
				rep.Results = append(rep.Results, res)
				h.testComplete(res)
				if p.FailFast && members[j].Required && res.Phase != api.RunPassed {
					stop = true
				}
			}
			if stop {
				// Every member ran: they started together. What FailFast
				// spares is everything after the stage.
				break
			}
			continue
		}

		h.testStart(t.Name)
		res, done := settled[t.Name]
		if !done {
			var seed *TestResult
			var lost *InFlight
			if r := o.Resume; r != nil {
				if r.InProgress != nil && r.InProgress.Name == t.Name {
					c := copyResult(*r.InProgress)
					seed = &c
				}
				if r.InFlight != nil && r.InFlight.Test == t.Name {
					lost = r.InFlight
				}
			}
			var err error
			res, err = runTest(ctx, p, t, rt, h, now, rep.StartedAt, o, seed, lost)
			if err != nil {
				return rep, err
			}
			if o.Journal != nil {
				if err := o.Journal.TestSettled(copyResult(res)); err != nil {
					return rep, fmt.Errorf("journal: %w", err)
				}
			}
		}
		rep.Results = append(rep.Results, res)
		h.testComplete(res)

		if p.FailFast && t.Required && res.Phase != api.RunPassed {
			// The remaining tests are not run and are not recorded. A test that
			// did not execute has no verdict, and inventing a phase for it —
			// even Skipped — would claim something about hardware nobody looked
			// at.
			break
		}
	}

	rep.FinishedAt = now()
	rep.Summary = tally(rep.Results)
	rep.Phase = runPhase(p, rep.Results)
	rep.Stages = foldStages(tests, rep.Results, p.Node, rep.FinishedAt)
	if rep.Phase != api.RunFailed && requiredStageError(tests, rep.Stages) {
		// Failed outranks Error, as it does for results. A required stage
		// whose members never ran together judged nothing about the combined
		// load, and neither Passed nor "nothing judged" may stand for it.
		rep.Phase = api.RunError
	}
	return rep, nil
}

// soakChecked applies the operator's soak rules to a test that sets spec.soak.
//
// This path never segments — one container runs the whole duration, see
// durationSeconds — but it must still refuse what the operator refuses and
// judge what the operator judges. A kind that does not sustain load is refused,
// and every soak carries the implicit elapsedS floor (95% of the duration, the
// same share the operator holds each segment to), so a runner that exits early
// cannot pass a soak here that it would fail there. The Thresholds slice is
// copied; the caller's plan is not modified.
func soakChecked(t PlannedTest) (PlannedTest, error) {
	if t.Spec.Soak == nil {
		return t, nil
	}
	if !t.Spec.Kind.CanSoak() {
		return t, fmt.Errorf("test %q sets spec.soak but kind %q does not sustain load for a window; "+
			"segmenting it would count a short run as a full segment — pair it with a soak kind instead",
			t.Name, t.Spec.Kind)
	}
	floor := int64(durationSeconds(t.Spec)) * 95 / 100
	th := make([]api.Threshold, 0, len(t.Spec.Thresholds)+1)
	th = append(th, t.Spec.Thresholds...)
	t.Spec.Thresholds = append(th, api.Threshold{
		Metric: "elapsedS", Comparison: api.GTE, Value: strconv.FormatInt(floor, 10),
	})
	return t, nil
}

// runTest executes one test to a verdict, applying the repeat and retry rules.
//
// This is the loop that mirrors completeAttempt. Every branch below names the
// controller behaviour it reproduces.
//
// seed is the test's result as an earlier session recorded it, and lost the
// attempt that session had running when it ended; both nil for a fresh test.
func runTest(
	ctx context.Context,
	p Plan,
	t PlannedTest,
	rt ContainerRuntime,
	h Hooks,
	now Clock,
	runStarted time.Time,
	o Options,
	seed *TestResult,
	lost *InFlight,
) (TestResult, error) {
	segmented := segmentedHere(o, t)
	var res TestResult
	if seed != nil {
		res = *seed
	} else {
		res = TestResult{
			Name: t.Name,
			Kind: string(t.Spec.Kind),
			// Defaulted here because no apiserver ever saw this spec: the CRD
			// defaults an unset scope to Node, and a dispatcher that reads the
			// YAML verbatim must apply the same default or the two disagree
			// about the same document.
			Scope: scopeOf(t.Spec),
			// COPIED, not shared: the result outlives the plan and a consumer
			// must not be able to reach back into it. Echoed and never
			// interpreted — pkg/contract tells a consumer to group a sweep's
			// cells BY these, and a result that carried the name but not the
			// labels would make a four-cell precision sweep four results
			// nothing can group.
			VariantAxes:     plan.CopyAxes(t.Axes),
			Nodes:           NodesFor(p, t),
			StartedAt:       now(),
			RepeatsRequired: repeatCount(t.Spec),
		}
	}
	if segmented {
		if err := plan.ValidateSoak(t.Name, &t.Spec); err != nil {
			// Refused before it burns, as the operator refuses it at run start.
			res.Phase = api.RunError
			res.Message = err.Error()
			res.FinishedAt = now()
			return res, nil
		}
		if res.Segments == nil {
			started := res.StartedAt.UTC()
			res.Segments = &Segments{
				Required:       plan.SegmentsRequired(&t.Spec),
				SegmentSeconds: plan.SegmentSeconds(&t.Spec),
				Continuity:     Continuity{SoakStartedAt: &started},
			}
		}
		if (seed != nil || lost != nil) && o.Resume != nil && o.Resume.From != "" {
			res.Segments.Continuity.ResumedFrom = o.Resume.From
		}
	}

	// record makes an open test's progress durable before the next attempt.
	record := func() error {
		if o.Journal == nil {
			return nil
		}
		if err := o.Journal.AttemptRecorded(copyResult(res)); err != nil {
			return fmt.Errorf("journal: %w", err)
		}
		return nil
	}

	for attempt := int32(len(res.Attempts)) + 1; ; attempt++ {
		var (
			parsed   runner.Result
			phase    api.RunPhase
			message  string
			ev       evidence
			exitCode int
			started  time.Time
			ended    *time.Time
		)

		if lost != nil {
			// The attempt an earlier session had running when it ended. It
			// measured nothing anyone saw, so it is an Error — and the cause
			// leads, so it is charged as the interruption it was.
			phase, message, exitCode, started = api.RunError, HostInterruptedCause+": the session running this attempt ended", -1, lost.StartedAt
			if o.Resume != nil && o.Resume.Cause != "" {
				message = o.Resume.Cause
			}
			lost = nil
		} else {
			if err := ctx.Err(); err != nil {
				res.Phase = api.RunError
				res.Message = "run cancelled before this test reached a verdict"
				res.FinishedAt = now()
				return res, err
			}

			spec, err := Translate(p, t)
			if err != nil {
				// A test that cannot be turned into a container invocation is a
				// configuration Error, not a hardware verdict — the same phase
				// the operator gives an unresolvable image.
				res.Phase = api.RunError
				res.Message = err.Error()
				res.FinishedAt = now()
				return res, nil
			}
			spec.Env["BURNIN_ATTEMPT"] = fmt.Sprint(attempt)
			var segment int32
			if segmented {
				// ONE WINDOW, sized and deadlined as the operator sizes a segment's
				// pod (executionDurationSeconds).
				seg := res.Segments.SegmentSeconds
				spec.Env["BURNIN_DURATION_SECONDS"] = fmt.Sprint(seg)
				spec.Timeout = time.Duration(seg+deadlineGraceSeconds) * time.Second
				segment = res.Segments.Completed + 1
			}

			if pl, ok := rt.(Puller); ok {
				// Fetched before the attempt is in flight, so a resume's
				// create window bounds only create and start (#1011).
				spec = pl.Pull(ctx, spec)
			}
			started = now()
			if o.Journal != nil {
				spec.Name = NewContainerName()
				if err := o.Journal.AttemptStarting(InFlight{
					Test: t.Name, Attempt: attempt, Segment: segment, Container: spec.Name, StartedAt: started,
				}); err != nil {
					return res, fmt.Errorf("journal: %w", err)
				}
			}
			closeWindow := o.NodeTelemetry.window(t.Name, attempt)
			exec, err := runOnce(ctx, rt, spec, t, attempt, started, runStarted, p, h, now)
			nodeAgg := closeWindow()
			if o.Journal != nil && ctx.Err() != nil {
				// STOPPED, not finished: the journal still holds this attempt
				// as in flight, and a resume charges it as the interruption it
				// is rather than this session guessing at a verdict.
				return res, ctx.Err()
			}
			verdictExit := exec.ExitCode
			if err != nil {
				// The runtime itself failed. Recorded as an Error attempt so the
				// retry budget applies, rather than aborting the whole run: a
				// transient docker hiccup is exactly what retries are for. The
				// verdict never reads its exit as a runner's, even when the
				// runtime used the runner contract's 1 for its own failure
				// (#607); the streams and that exit stay as the record.
				verdictExit = -1
				if exec.ExitCode == 0 {
					exec.ExitCode = -1
				}
				if strings.TrimSpace(exec.Stderr) == "" {
					exec.Stderr = err.Error()
				}
			} else {
				// The runtime ran the container, whatever its verdict. A runtime
				// that could not run it at all ran no image, so names none.
				res.RunnerImages = addSorted(res.RunnerImages, spec.Image)
			}

			// Compared with the pinned manifest before anything reads the result,
			// exactly as the operator does in harvestPod. A collision error needs
			// no handling here: the colliding name is withheld, so its gate fails
			// closed and names the metric.
			h.execution(t.Name, attempt, exec)
			parsed, _ = plan.ApplyManifest(t, runner.Parse(string(t.Spec.Kind), exec.Stdout, verdictExit))
			measured := len(parsed.Metrics) > 0
			parsed = mergeNodeTelemetry(parsed, nodeAgg)
			h.attempt(t.Name, attempt, parsed)

			phase, message, ev = outcome(t, parsed, segmented)
			msg, absent := expectedHardwareAbsent(p, spec, phase, parsed, message)
			if absent {
				phase, message = api.RunFailed, msg
			}
			var diagnostic string
			switch {
			case exec.HeartbeatLost:
				// The watchdog's account leads, as the operator's does: it is the
				// cause, and whatever the runner last printed is not.
				phase, message = api.RunError, strings.TrimSpace(firstLine(exec.Stderr)+bracket(parsed.Message))
			case err != nil:
				// The runtime's own account of why nothing ran.
				diagnostic = err.Error()
			case exec.Stderr == "" || absent:
			case phase == api.RunError && !measured:
				diagnostic = stderrExcerpt(exec)
			case phase == api.RunError && parsed.Message == "":
				// Nothing on stdout explained an Error. The runtime's own words
				// are the only account of what happened, and dropping them
				// leaves a verdict nobody can act on.
				diagnostic = stderrLine(exec)
			case phase == api.RunFailed && !measured:
				// A runner that failed without measuring anything explains
				// itself, if anywhere, at the end of its stderr.
				diagnostic = lastStderrLines(exec.Stderr)
			}
			if diagnostic != "" {
				message = strings.TrimSpace(message + " [" + diagnostic + "]")
			}
			exitCode = exec.ExitCode
			e := now()
			ended = &e
		}

		trigger := triggerFor(res, attempt)
		if segmented && trigger == api.AttemptRepeat {
			trigger = api.AttemptSegment
		}
		finished := started
		if ended != nil {
			finished = *ended
		}
		res.Attempts = append(res.Attempts, Attempt{
			Attempt:    attempt,
			Trigger:    trigger,
			Phase:      phase,
			ExitCode:   exitCode,
			StartedAt:  started,
			FinishedAt: finished,
			Metrics:    parsed.Metrics,
			Message:    message,
		})
		if segmented {
			recordContinuity(res.Segments, started, ended)
		}
		if len(parsed.Metrics) > 0 {
			res.Metrics = parsed.Metrics
		}

		settleWith := func(final api.RunPhase, msg string, metrics map[string]string, ev evidence) TestResult {
			res.Phase = final
			res.FinishedAt = now()
			res.Message = msg
			res.Metrics = metrics
			// Assigned unconditionally and from the SAME evidence as Metrics,
			// so a retry that passes cannot keep its predecessor's evidence.
			res.Violations = ev.violations
			res.NotEvaluated = ev.notEvaluated
			res.Applied = ev.applied
			res.Unmeasurable = ev.unmeasurable
			return res
		}
		settle := func(final api.RunPhase) TestResult {
			return settleWith(final, message, parsed.Metrics, ev)
		}

		switch phase {
		case api.RunPassed:
			if segmented {
				// foldSegment, then segmentVerdict: the aggregate is the soak,
				// and the gates are applied to it once, after the last window.
				s := res.Segments
				s.Completed++
				s.Aggregated = contract.FoldMetrics(t.Spec.Kind, s.Aggregated, parsed.Metrics)
				res.Unmeasurable = contract.FoldUnmeasurable(res.Unmeasurable, parsed.Unmeasurable, s.Aggregated)
				if len(s.Aggregated) > 0 {
					res.Metrics = s.Aggregated
				}
				if s.Completed >= s.Required {
					final, msg, aggEv := gateAggregate(t, s.Aggregated, res.Unmeasurable, parsed.Message)
					prefix := fmt.Sprintf("%d segment(s) of %ds completed", s.Completed, s.SegmentSeconds)
					if rest := strings.TrimSpace(msg); rest != "" {
						prefix += "; " + rest
					}
					if final == api.RunPassed {
						// The one repeat a segmented test owes is the soak itself.
						res.RepeatsCompleted = res.RepeatsRequired
					}
					return settleWith(final, prefix, s.Aggregated, aggEv), nil
				}
				res.Message = fmt.Sprintf("segment %d/%d complete", s.Completed, s.Required)
				if err := record(); err != nil {
					return res, err
				}
				continue
			}
			res.RepeatsCompleted++
			if res.RepeatsCompleted >= res.RepeatsRequired {
				return settle(api.RunPassed), nil
			}
			// More repeats owed. Sequential, because two concurrent copies on
			// one machine would contend for the very resource under test.
			res.Message = fmt.Sprintf("attempt %d/%d passed", res.RepeatsCompleted, res.RepeatsRequired)

		case api.RunFailed:
			// Settles immediately with the retry budget UNSPENT. Re-running a
			// measurement until it comes out clean launders a hardware fault
			// into an acceptance. A segment that fails settles the soak, at
			// whatever hour it happened.
			return settle(api.RunFailed), nil

		case api.RunSkipped:
			// The test does not apply to this hardware. Repeating it will not
			// make it start applying, and retrying will not either.
			return settle(api.RunSkipped), nil

		default:
			// completeAttempt's rule: faults the runner counted before the
			// attempt errored break a gate no retry could retract, so the
			// test is Failed with the retry budget unspent.
			if proven := verdict.InterruptedFaults(parsed.Metrics, t.Spec.Thresholds); len(proven) > 0 {
				out := verdict.Outcome{Violations: proven}
				message = fmt.Sprintf("attempt %d errored (%s), but the faults it had already counted break a gate "+
					"no retry could retract: %s", attempt, message, proven[0].Reason)
				if more := out.ViolationSummary(); more != "" {
					message = strings.TrimSpace(message + " [" + more + "]")
				}
				ev = evidence{violations: ViolationsFor(out), unmeasurable: ev.unmeasurable}
				return settle(api.RunFailed), nil
			}
			if segmented && InterruptionCause(message) != "" {
				// chargeInterruption: counted always, paid for from the
				// interruption budget while it lasts, and the soak resumes at
				// the SAME segment index — nothing measured is lost and nothing
				// unmeasured is counted.
				c := &res.Segments.Continuity
				covered := c.Interruptions < o.MaxInterruptions
				c.Interruptions++
				c.LastInterruption = message
				if covered {
					res.Message = fmt.Sprintf("segment %d interrupted (%s); running it again", res.Segments.Completed+1, message)
					if err := record(); err != nil {
						return res, err
					}
					continue
				}
			}
			if res.ErrorRetries < p.RetryOnErrorLimit {
				res.ErrorRetries++
				// An errored attempt measured nothing, so it consumes neither
				// a repeat nor a segment.
				res.Message = fmt.Sprintf("attempt %d errored (%s); retrying", attempt, message)
				if err := record(); err != nil {
					return res, err
				}
				continue
			}
			if segmented && len(res.Segments.Aggregated) > 0 {
				// AN ERROR AT THE END DOES NOT DISCARD THE SOAK: what the clean
				// segments measured stays the result's evidence.
				return settleWith(api.RunError, message, res.Segments.Aggregated,
					evidence{unmeasurable: res.Unmeasurable}), nil
			}
			return settle(api.RunError), nil
		}
		if err := record(); err != nil {
			return res, err
		}
	}
}

// runOnce executes one attempt, publishing checkpoints along the way when the
// test asked for them and the runtime can stream.
//
// The timing decision lives HERE and not in the runtime, because the interval
// is a property of the test — which is in the plan, which the engine owns. A
// runtime that decided when to sample would need to be told the plan, and every
// implementation of the interface would have to reproduce the rule.
//
// A checkpoint publishes nothing back into the attempt: the returned Execution
// is exactly what the runtime produced. That is the "evidence, never a verdict"
// rule expressed as a signature — there is no path from here into the phase.
func runOnce(
	ctx context.Context,
	rt ContainerRuntime,
	spec RunSpec,
	t PlannedTest,
	attempt int32,
	started time.Time,
	runStarted time.Time,
	p Plan,
	h Hooks,
	now Clock,
) (Execution, error) {
	interval := checkpointInterval(t.Spec)
	stream, canStream := rt.(StreamingRuntime)
	if interval <= 0 || !canStream || h.OnCheckpoint == nil {
		// Nothing to publish, nobody to publish to, or a runtime that cannot
		// stream. The last case degrades the EVIDENCE and never the verdict,
		// which is why it is silent rather than an error.
		return rt.Run(ctx, spec)
	}

	// last is read and written only from the runtime's write goroutine, which
	// calls onOutput serially — liveBuffer notifies outside its lock but never
	// concurrently with itself.
	last := started
	return stream.RunStreaming(ctx, spec, func(stdoutSoFar string) {
		at := now()
		if at.Sub(last) < interval {
			return
		}

		// The exit code is deliberately not consulted: the container has not
		// exited, and only the parsed metrics are wanted. Passing 0 selects no
		// behaviour — the phase logic is not on this path at all, which is the
		// same choice the operator's own checkpoint makes.
		parsed := runner.Parse(string(t.Spec.Kind), stdoutSoFar, 0)
		if len(parsed.Metrics) == 0 {
			// Nothing to publish yet. `last` is NOT advanced, so the next write
			// tries again rather than waiting out another whole interval for a
			// runner that is simply slow to emit its first line.
			return
		}
		last = at

		h.checkpoint(Checkpoint{
			Test:     t.Name,
			Sequence: checkpointSequence(p, runStarted, at),
			Attempt:  attempt,
			Metrics:  parsed.Metrics,
			At:       at,
		})
	})
}

// checkpointInterval is how often one test publishes its in-progress metrics.
// Zero or nil disables it, matching the operator's own reading of the field.
func checkpointInterval(spec api.BurnInTestSpec) time.Duration {
	if spec.CheckpointIntervalSeconds == nil || *spec.CheckpointIntervalSeconds <= 0 {
		return 0
	}
	return time.Duration(*spec.CheckpointIntervalSeconds) * time.Second
}

// checkpointSequence numbers a run's checkpoints.
//
// DERIVED from elapsed time rather than counted, which is the operator's own
// choice and for its reason: the sequence feeds the envelope's DeliveryID, and
// a key that moved on every attempt would mint a new identity per retry and
// defeat the receiver's dedupe — turning a flaky endpoint into a flood of
// near-identical records.
//
// The interval used is the RUN's — the shortest positive one any test asked
// for — so two tests with different cadences still produce one monotonic
// sequence for the run, which is what a consumer orders by.
func checkpointSequence(p Plan, started, at time.Time) int {
	interval := runCheckpointInterval(p)
	if interval <= 0 {
		return 0
	}
	elapsed := at.Sub(started)
	if elapsed <= 0 {
		return 0
	}
	return int(elapsed / interval)
}

// runCheckpointInterval is the shortest positive interval any test declares.
func runCheckpointInterval(p Plan) time.Duration {
	var shortest time.Duration
	for i := range p.Tests {
		if d := checkpointInterval(p.Tests[i].Spec); d > 0 && (shortest == 0 || d < shortest) {
			shortest = d
		}
	}
	return shortest
}

// evidence is what an attempt established beyond its phase.
type evidence struct {
	violations   []api.Violation
	notEvaluated []api.NotEvaluated
	applied      []api.AppliedGate
	unmeasurable []string
}

// ReasonExpectedHardwareAbsent prefixes the message of a result settled as a
// Fail because the machine's own PCI bus lists accelerators the runner could
// not reach. The same word the operator uses when a node's fingerprint
// contradicts a runner's skip.
const ReasonExpectedHardwareAbsent = "ExpectedHardwareAbsent"

// expectedHardwareAbsent decides whether an attempt that asked for
// accelerators is contradicted by the PCI bus, and returns the Fail message.
//
// On bare metal every accelerator runner gets --gpus all (or every AMD device
// node), so "all" IS the allocation: a runner that sees fewer devices than the
// bus lists for its vendor is looking at a device that fell off the bus or lost
// its driver. Its Skip ("no accelerator here") is false by the machine's own
// evidence, and its Pass over the devices that remain certifies a partial
// board. Both settle as Fail, which is never retried.
//
// BARE METAL ONLY. In a cluster the pod's allocation is its limits, not the
// board, so a smaller count is not a contradiction there; the operator's
// analogue reads the node's fingerprint instead. An Error stays an Error: the
// runner measured nothing, and that is not a hardware verdict.
func expectedHardwareAbsent(p Plan, spec RunSpec, phase api.RunPhase, parsed runner.Result, message string) (string, bool) {
	if spec.GPUAccess == GPUNone {
		return "", false
	}
	vendor := string(spec.GPUAccess)
	onBus := p.PCIAccelerators[vendor]
	if onBus <= 0 {
		return "", false
	}
	var saw string
	switch phase {
	case api.RunSkipped:
		saw = "the runner found none and declared the test not applicable"
	case api.RunPassed, api.RunFailed:
		n, ok := devicesSeen(parsed.Metrics)
		if !ok || n >= onBus {
			return "", false
		}
		saw = fmt.Sprintf("the runner could reach only %d", n)
	default:
		return "", false
	}
	msg := fmt.Sprintf("%s: the PCI bus lists %d %s accelerator(s) and %s — a device the bus lists and the "+
		"runtime cannot reach has fallen off the bus or lost its driver, which is a hardware fault, not a test "+
		"that does not apply", ReasonExpectedHardwareAbsent, onBus, vendor, saw)
	if m := strings.TrimSpace(message); m != "" {
		msg += " [runner said: " + m + "]"
	}
	return msg, true
}

// devicesSeen is how many devices the runner reported the runtime showed it:
// devicesVisible where the runner reports it, else deviceCount.
func devicesSeen(m map[string]string) (int, bool) {
	for _, k := range []string{"devicesVisible", "deviceCount"} {
		if v, ok := m[k]; ok {
			var n int
			if _, err := fmt.Sscanf(strings.TrimSpace(v), "%d", &n); err == nil {
				return n, true
			}
		}
	}
	return 0, false
}

// outcome decides one attempt's phase, mirroring attemptOutcome.
//
// gatesAtEnd is set for one window of a segmented soak, which passes no gate
// here: they are applied once, to the aggregate, after the last window.
func outcome(t PlannedTest, parsed runner.Result, gatesAtEnd bool) (api.RunPhase, string, evidence) {
	var phase api.RunPhase
	var ev evidence
	message := parsed.Message

	// The runner's own declarations survive whatever the thresholds decide.
	// "This part cannot produce this measurement" is a claim about the HARDWARE,
	// true of a passing run as much as a failing one.
	for name := range parsed.Unmeasurable {
		ev.unmeasurable = append(ev.unmeasurable, name)
	}
	sort.Strings(ev.unmeasurable)

	switch parsed.Verdict {
	case runner.VerdictPass:
		switch {
		case len(t.Spec.Thresholds) > 0 && parsed.ReportedNothing():
			// Exit 0, not one key=value line, and an acceptance bar to clear.
			// The runner did not measure this hardware, so there is nothing for
			// the thresholds to judge, and handing an empty map to fail-closed
			// evaluation manufactures a hardware verdict out of an absence.
			//
			// THIS DOES NOT RELAX FAIL-CLOSED. A runner that reported SOME
			// metrics and omitted a gated one still Fails below: it looked at
			// the hardware, and a measurement it owed and did not produce is
			// exactly the silence that must never satisfy acceptance. Only the
			// TOTAL absence of output qualifies.
			phase = api.RunError
			message = fmt.Sprintf(
				"runner exited 0 but reported nothing, with %d threshold(s) to evaluate — "+
					"the hardware was not measured and is UNJUDGED", len(t.Spec.Thresholds))
			if parsed.Message != "" {
				message = strings.TrimSpace(message + " [runner said: " + parsed.Message + "]")
			}
		case parsed.Silent() && runner.OutputRequired(t.Spec.Kind, t.Spec.RequireOutput):
			// The same absence with no threshold at all, mirroring
			// attemptOutcome: nothing printed and no pass marker is not a pass
			// for a kind that owes output, gate or no gate.
			phase = api.RunError
			message = runner.SilentPassMessage
			if parsed.Message != "" {
				message = strings.TrimSpace(message + " [runner said: " + parsed.Message + "]")
			}
		default:
			gates := t.Spec.Thresholds
			if gatesAtEnd {
				gates = nil
			}
			out := verdict.Evaluate(parsed.Metrics, parsed.Unmeasurable, gates)
			if out.Passed {
				phase = api.RunPassed
			} else {
				phase = api.RunFailed
				// The runner's own message is KEPT, not replaced.
				message = out.Message
				if prior := strings.TrimSpace(parsed.Message); prior != "" {
					message = strings.TrimSpace(message + " [" + prior + "]")
				}
				ev.violations = ViolationsFor(out)
				if more := out.ViolationSummary(); more != "" {
					message = strings.TrimSpace(message + " [" + more + "]")
				}
			}
			for _, n := range out.NotEvaluated {
				ev.notEvaluated = append(ev.notEvaluated, api.NotEvaluated{Metric: n.Metric, Reason: n.Reason})
			}
			if why := out.NotEvaluatedMessage(); why != "" {
				message = strings.TrimSpace(message + " [" + why + "]")
			}
			// Unconditional like NotEvaluated above and unlike violations: a
			// Failed attempt still cleared some OTHER gates (#262).
			ev.applied = AppliedFor(out)
		}

	case runner.VerdictFail:
		// Exit 1 is the runner's OWN assertion that this hardware failed, and it
		// is honoured whether or not any metric came with it. A runner that
		// detects a fault and dies before printing has still detected a fault.
		phase = api.RunFailed

	case runner.VerdictSkip:
		// Zero metrics is the NORMAL shape of a skip, and no threshold is
		// evaluated on this path, so the empty-harvest rule must not apply here.
		phase = api.RunSkipped

	default:
		phase = api.RunError
		if parsed.UndeclaredSkip {
			message = strings.TrimSpace(
				"runner exited 2 (the skip code) without declaring a skip — an unrecovered Go panic " +
					"exits 2, as does every Go runtime fatal error, so the likeliest cause is a crashed " +
					"runner: the hardware is UNJUDGED, not out of scope" + bracket(message))
		}
	}

	if len(parsed.InvalidNames) > 0 {
		shown := parsed.InvalidNames
		suffix := ""
		if len(shown) > maxNamedInvalidMetrics {
			shown = shown[:maxNamedInvalidMetrics]
			suffix = fmt.Sprintf(", and %d more", len(parsed.InvalidNames)-maxNamedInvalidMetrics)
		}
		message = strings.TrimSpace(message + fmt.Sprintf(
			" [runner emitted %d metric name(s) the contract rejects: %s%s]",
			len(parsed.InvalidNames), strings.Join(shown, ", "), suffix))
	}

	return phase, message, ev
}

// maxNamedInvalidMetrics bounds the list in a message. The count stays exact.
const maxNamedInvalidMetrics = 5

func bracket(s string) string {
	if strings.TrimSpace(s) == "" {
		return ""
	}
	return " [runner said: " + strings.TrimSpace(s) + "]"
}

// stderrLine is the line of an Error's stderr that its message carries: the
// first line, unless the container runtime itself failed (exit 125, 126 or
// 127), whose progress lines ("Trying to pull …", "Unable to find image …
// locally") come before its error. A deadline kill keeps its first line, which
// is the sentence saying the container was killed.
func stderrLine(e Execution) string {
	if !e.TimedOut && isRuntimeFailure(e.ExitCode) {
		return errorLine(e.Stderr)
	}
	return firstLine(e.Stderr)
}

// isRuntimeFailure reports whether code is one docker, podman and nerdctl exit
// with when they could not run the container's command at all.
func isRuntimeFailure(code int) bool {
	return code == 125 || code == 126 || code == 127
}

// errorLine is the first line of s that mentions an error, or its first line
// when none does.
func errorLine(s string) string {
	for _, line := range strings.Split(s, "\n") {
		if strings.Contains(strings.ToLower(line), "error") {
			return strings.TrimSpace(line)
		}
	}
	return firstLine(s)
}

// stderrExcerpt is an unmeasured Error's account: the line stderrLine picks,
// then stderr's last lines, without repeating a line already among them.
func stderrExcerpt(e Execution) string {
	first, tail := stderrLine(e), lastStderrLines(e.Stderr)
	if strings.Contains("\n"+tail+"\n", "\n"+first+"\n") {
		return tail
	}
	return strings.TrimSpace(first + "\n" + tail)
}

// stderrTailLines bounds how much of stderr a message carries; the whole of it
// is in raw/ where --results-dir is given.
const stderrTailLines = 3

func lastStderrLines(s string) string {
	lines := strings.Split(strings.TrimSpace(s), "\n")
	if len(lines) > stderrTailLines {
		lines = lines[len(lines)-stderrTailLines:]
	}
	for i := range lines {
		lines[i] = strings.TrimSpace(lines[i])
	}
	return strings.Join(lines, "\n")
}

func firstLine(s string) string {
	line, _, _ := strings.Cut(strings.TrimSpace(s), "\n")
	return strings.TrimSpace(line)
}

// ViolationsFor converts an Outcome's violations to the stored shape. Exported so
// `burnin merge` records a merged collective's gates exactly as a run does.
func ViolationsFor(out verdict.Outcome) []api.Violation {
	if len(out.Violations) == 0 {
		return nil
	}
	vs := make([]api.Violation, 0, len(out.Violations))
	for _, v := range out.Violations {
		vs = append(vs, api.Violation{
			Index:      int32(v.Index),
			Metric:     v.Metric,
			Cause:      string(v.Cause),
			Kind:       string(v.Kind),
			Reason:     v.Reason,
			Provenance: string(v.Provenance),
		})
	}
	return vs
}

// AppliedFor is ViolationsFor's counterpart for the satisfied gates.
func AppliedFor(out verdict.Outcome) []api.AppliedGate {
	if len(out.Applied) == 0 {
		return nil
	}
	ag := make([]api.AppliedGate, 0, len(out.Applied))
	for _, a := range out.Applied {
		ag = append(ag, api.AppliedGate{
			Index:      int32(a.Index),
			Metric:     a.Metric,
			Comparison: string(a.Comparison),
			Value:      a.Value,
			Provenance: string(a.Provenance),
		})
	}
	return ag
}

// triggerFor records why an attempt happened, so the rule is auditable from a
// stored result long after the run.
func triggerFor(res TestResult, attempt int32) api.AttemptTrigger {
	if attempt == 1 {
		return api.AttemptInitial
	}
	if len(res.Attempts) > 0 && res.Attempts[len(res.Attempts)-1].Phase == api.RunError {
		return api.AttemptErrorRetry
	}
	return api.AttemptRepeat
}

func repeatCount(spec api.BurnInTestSpec) int32 {
	if spec.RepeatCount != nil && *spec.RepeatCount > 0 {
		return *spec.RepeatCount
	}
	return 1
}

func tally(results []TestResult) Summary {
	var s Summary
	for _, r := range results {
		switch r.Phase {
		case api.RunPassed:
			s.Passed++
		case api.RunFailed:
			s.Failed++
		case api.RunSkipped:
			s.Skipped++
		default:
			s.Errored++
		}
	}
	return s
}

// finalPhase decides the run's verdict.
//
// Failed outranks Error, which outranks everything else — the same precedence
// the controller's finalize uses. Skips count toward neither: a run whose tests
// all skipped judged nothing, and calling that Passed would certify hardware the
// suite never measured.
func finalPhase(results []TestResult) api.RunPhase {
	var failed, errored, passed bool
	for _, r := range results {
		switch r.Phase {
		case api.RunFailed:
			failed = true
		case api.RunError:
			errored = true
		case api.RunPassed:
			passed = true
		}
	}
	switch {
	case failed:
		return api.RunFailed
	case errored:
		return api.RunError
	case passed:
		return api.RunPassed
	default:
		return api.RunSkipped
	}
}

// runPhase is finalPhase with the evidence rule applied on top: a run that
// would be Passed but has fewer than p.MinimumEvidence required passes on this
// machine judged nothing that the profile requires, and is Skipped — this
// dispatcher's "nothing judged", which `burnin run` exits 2 for. The operator
// settles the same case Error with reason NoEvidence, because a BurnInRun never
// takes Skipped; the rule deciding it is the same function.
func runPhase(p Plan, results []TestResult) api.RunPhase {
	phase := finalPhase(results)
	if phase == api.RunPassed && MissingEvidence(p, results) {
		return api.RunSkipped
	}
	return phase
}

// MissingEvidence reports whether fewer than p.MinimumEvidence REQUIRED tests
// settled Passed on this machine — verdict.NodesWithoutEvidence, the operator's
// rule, applied to the one node this dispatcher runs on. Every result here is
// this host's view, so each is attributed to p.Node whatever its scope.
//
// Exported so cmd/burnin's exit code reads the same rule rather than
// re-deriving it.
func MissingEvidence(p Plan, results []TestResult) bool {
	required := make(map[string]bool, len(p.Tests))
	for _, t := range p.Tests {
		required[t.Name] = t.Required
	}
	ev := make([]verdict.Evidence, 0, len(results))
	for _, r := range results {
		ev = append(ev, verdict.Evidence{
			Required: required[r.Name],
			Passed:   r.Phase == api.RunPassed,
			Nodes:    []string{p.Node},
		})
	}
	return len(verdict.NodesWithoutEvidence([]string{p.Node}, ev, int(p.MinimumEvidence))) > 0
}

// NodesFor attributes a result to the machines it is about.
//
// Exported because a dispatcher building a result outside this package must
// attribute it the same way; there is one rule and it lives here.
//
// A Pair verdict is about the LINK, so its result names BOTH nodes — the same
// single result the operator produces, never one per endpoint. Attributing a
// point-to-point measurement to one machine sends an engineer to replace the
// wrong part.
func NodesFor(p Plan, t PlannedTest) []string {
	if p.Rendezvous == nil {
		return []string{p.Node}
	}
	switch t.Spec.Scope {
	case api.ScopePair:
		return p.Rendezvous.pairNodes(p.Node)
	case api.ScopeGroup:
		return p.Rendezvous.groupNodes(p.Node)
	}
	return []string{p.Node}
}

// addSorted inserts v into the sorted list once, ignoring an empty v.
func addSorted(list []string, v string) []string {
	if v == "" {
		return list
	}
	i := sort.SearchStrings(list, v)
	if i < len(list) && list[i] == v {
		return list
	}
	list = append(list, "")
	copy(list[i+1:], list[i:])
	list[i] = v
	return list
}
