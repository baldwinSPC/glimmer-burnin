# Design overview

This is the design in one read, for a person deciding whether to adopt the
operator or to contribute to it. It summarises and links; the pages it links to
are the detail and, for the rules, the authority. Nothing here is a second source
of truth: when this page and the code disagree, the code is right and this page
has a bug.

## What it is, and the one idea

A vendor-neutral Kubernetes operator that runs **acceptance tests against
accelerator nodes**, judges the results against declared thresholds, and exports
a verdict to whatever consumes it. The expensive mistakes for a system like this
are not crashes. They are confident wrong answers: a healthy node condemned, or a
fleet certified that nobody measured. Almost every rule below is this sentence
applied to one place it was once got wrong:

> A runner may only declare what it positively established, and the operator may
> only report what a runner declared.

Absence is never a declaration. The full list of rules, each with the incident
behind it, is [`docs/dev/invariants.md`](dev/invariants.md).

Three structural decisions follow:

- **The operator is vendor-neutral; runners are not.** There is no vendor name in
  the reconciler. Supporting new hardware means shipping a runner image, not
  changing the controller.
- **It is standalone.** It never imports the control plane that consumes it. The
  only integration seam is the `BurnInSink` delivery envelope, and when something
  more is needed the answer is to widen the envelope for everyone. CI enforces it.
- **Permissive licences only**, enforced by an allow-list rather than described
  (`hack/licenses-allowed.txt`).

## The objects (CRDs)

Six kinds in `burnin.glimmer.ai/v1alpha1`. [`concepts.md`](concepts.md) is the
reference.

| Kind | Role |
|---|---|
| `BurnInTest` | One reusable test: a `kind`, a `scope` (`Node`, `Pair` or `Group`), a duration, thresholds, and optionally a runner image override. |
| `BurnInProfile` | An ordered suite of tests, which are required unless said otherwise, plus failure policy and the sinks to deliver to. |
| `BurnInRun` | One execution of a profile against a target. Its `status` carries every execution's metrics and the overall verdict. |
| `BurnInSchedule` | Starts runs of a profile on a cron schedule, because acceptance on the day the hardware arrived proves nothing about today. |
| `NodeFingerprint` | The captured identity of a node (accelerators, NICs) that a verdict is bound to, and the detector for drift between runs. |
| `BurnInSink` | Where verdicts go: `Webhook`, `ConfigMap` or `Prometheus`. |

The scope decides what a verdict is *about*. A Node verdict is about a node. A
**Pair** verdict (server pod on one node, client on another) is about the *link*,
and a **Group** verdict (one rank per node) is about the *collective*; both
produce one result naming every node involved, because a link cannot be blamed
on one end. A Pair costs two concurrency slots and a Group one per rank.

## How a run proceeds

1. **Resolve** the profile, its tests and the target nodes.
2. **Admit.** A run whose targets overlap an active run is refused (`TargetsBusy`)
   unless `spec.force` says otherwise. Nothing is queued.
3. **Plan and lint.** Variants expand into cells, scope and topology are checked,
   and thresholds are linted. A malformed gate refuses the run before any node
   is touched.
4. **Pin** the plan (next section).
5. **Execute** in waves of at most `maxConcurrentNodes`: cordon the node, run the
   test pod, parse its output, evaluate thresholds, release the node.
6. **Settle.** Derive the run's phase, deliver the envelope to the sinks, release
   every cordon, and keep the evidence until the TTL.

The node footprint tracks `maxConcurrentNodes`, not the target list. The cordon
is recorded on the node and on the run so a controller restart, a deleted run or
a crashed manager cannot strand it. The steps in full:
[`concepts.md`](concepts.md#how-a-run-proceeds).

## Plan pinning

At start the fully resolved plan is written to the run's
`burnin.glimmer.ai/plan` annotation, and everything downstream reads that copy,
never a live re-read of the profile or the cluster. It pins the target list,
every test's full spec, each entry's `required` flag, the sinks and `baseline`.

The reason is that a run must be **hermetic**. Without pinning, editing a test
mid-run changes what an in-flight attempt measures, and a node leaving a label
selector makes its owed result disappear, up to a required failure being
forgotten. Controls an operator needs live (`maxConcurrentNodes`,
`retryOnErrorLimit`, `deadlineSeconds`, `suspend`, `cancel`) are deliberately not
pinned. See [`concepts.md`](concepts.md#the-pinned-plan).

## The verdict model

Four terminal outcomes for a test, and they are never folded together:

| Phase | Means | Retried? |
|---|---|---|
| `Passed` | measured, and within every threshold | n/a |
| `Failed` | **measured, and fell short.** A hardware verdict | never |
| `Error` | the measurement did not happen; the hardware is **unjudged** | yes, up to `retryOnErrorLimit` |
| `Skipped` | the runner declared the test does not apply to this part | never |

A run is `Cancelled` when a human or control plane stopped it; that is not a
verdict either way.

- **`Error` is not `Fail`.** An image that would not pull or a pod that was
  evicted must never read as a bad node. Retrying only `Error` is what gives the
  distinction teeth: re-running a failed measurement until it comes out clean
  launders a fault into an acceptance. The decision is made in exactly one place,
  shared by every scope.
- **The run's phase** takes `Failed` over `Error` over `Passed`, over required
  tests only. `Skipped` counts toward nothing, and `passed`, `failed`, `errored`
  and `skipped` are separate counters so a summary cannot say "0 failed" while
  eight tests never ran.
- **Evaluation fails closed.** A threshold naming a metric the runner did not emit
  is a failure. A non-finite value fails. `pkg/verdict` is pure so this can be
  tested in isolation.
- **Unmeasurable is a third state, and only a runner may declare it.** Some
  hardware cannot produce a number (GB10 exposes no ECC to NVML). A runner that
  looked and found nothing reports `n/a`; a gate marked `RequiredIfMeasurable`
  is then reported *not evaluated*. Omission is still a failure, so a crashed
  probe cannot become an acceptance.
- **Thresholds compare exactly.** `Equal` and `NotEqual` are for dimensionless
  counters (`eccErrors == 0`); a measurement takes a floor, a ceiling or a band
  (`GreaterThanOrEqual` with `LessThanOrEqual`). There is no epsilon. A linter
  catches the common mistakes at authoring time, at plan time and in CI.
- **Measure, then pin.** Gates copied from a datasheet failed healthy hardware.
  The convention is to ship thresholdless, gather baselines (`spec.baseline`),
  then write the gates. A run marked baseline whose profile has a gate is refused.

## The runner contract

A runner is any container image that:

- exits **0 pass, 1 fail, 2 skip**, and **anything else is an `Error`**;
- prints `key=value` metrics on stdout (last occurrence wins, so it may report
  progressively), with lowerCamelCase names whose unit suffix is registered in
  [`pkg/contract`](../pkg/contract/metrics.go);
- declares a skip with an upper-case `*_SKIP` marker line, because an unrecovered
  Go panic also exits 2 and must not read as "not applicable";
- reads its inputs from `BURNIN_*` environment variables (duration, Pair role and
  peer, Group rank and root, and so on).

**Exit 1 is the expensive code.** It condemns a node permanently and is never
retried, so a runner uses it only for a measured shortfall, and reports "no
usable device", "wrong architecture" or any internal fault as an error. This is
the vendor seam: the contract is the whole interface, in any language.
[`runner-contract.md`](runner-contract.md) is the specification.

Runner images ship no vendor redistributables; drivers are injected from the host.
Default images are pinned per kind in
[`pkg/runnerimages/images.go`](../pkg/runnerimages/images.go), each pin a claim
that this exact build ran on hardware, which is why a tag is never re-published
and a pin moves only after verification. Images are signed
([`verifying-images.md`](verifying-images.md)).

## Sinks

A `BurnInSink` is the only way a verdict leaves the operator. A **versioned
delivery envelope** carries the run, every result, each violated threshold
classified by cause, the unmeasurable and not-evaluated gates, and a `baseline`
flag. Delivery is at-least-once with a stable `deliveryId`, so a receiver
deduplicates; fields are added and never repurposed, so an older consumer decodes
a newer envelope. `Webhook`, `ConfigMap` and `Prometheus` are the three sinks.
The detail, including the things consumers get wrong, is in
[`sinks.md`](sinks.md).

## Soaks

A soak holds load for hours or days. Two problems follow: the cost is fleet
capacity (a node is out of scheduling for the duration), and a long pod is likely
to be disrupted.

- `spec.soak.segmentSeconds` runs the test as a sequence of shorter pods, so an
  eviction, drain or reboot costs one segment, not the run. The verdict is still
  rendered once, over the clean segments.
- Each registered metric declares how it **combines** across segments (`Sum`,
  `Min`, `Max` or `Last`) in `pkg/contract`, beside its name, because the
  distinction that bites is lifetime versus windowed: summing a lifetime ECC total
  across three windows would report four remapped rows as twelve.
- The capacity arithmetic is stated up front, and a run says what it expanded to.
  See [`soaks.md`](soaks.md).

## Where each part lives

| Concern | Code |
|---|---|
| Types and CRDs | `api/v1alpha1/` (`make generate manifests`) |
| Reconcilers, cordon, pods, Pair and Group, soak folding | `internal/controller/` |
| Verdict evaluation and the threshold linter | `pkg/verdict/` |
| Metric registry, kinds, exit-code vocabulary | `pkg/contract/` |
| Runner output parsing | `pkg/runner/` |
| Which image runs which kind | `pkg/runnerimages/` |
| Delivery | `internal/sink/` |
| `burnin` CLI and the bare-metal dispatcher | `cmd/burnin/`, `pkg/localrun/` |
| Runners (C++/CUDA/HIP and Go) | `runners/<kind>/` |

There are two dispatchers over one brain: the in-cluster operator and the
`burnin` CLI on a host that is not a cluster member. They share the image table,
the parsers and the verdict code, so a node does not pass under one and fail
under the other ([`bare-metal.md`](bare-metal.md)).

## Reading further

- [`quickstart.md`](quickstart.md): install on `kind` without a GPU, then one GPU node.
- [`dev/invariants.md`](dev/invariants.md): the rules and the failures behind each.
- [`dev/new-testkind-playbook.md`](dev/new-testkind-playbook.md): adding a kind, with the guard for each step.
- [`roadmap.md`](roadmap.md): the test matrix and what is verified on hardware.
- [`CONTRIBUTING.md`](../CONTRIBUTING.md) and the repository's `CLAUDE.md`
  (instructions for AI assistants working in the repo, the same rules stated as
  directions).
