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
behind it, is [`docs/dev/invariants.md`](../dev/invariants.md).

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

Ten kinds in `burnin.glimmer.ai`, served as `v1beta1` and as `v1alpha1` (the
storage version) with identical schemas. [`concepts.md`](../concepts.md) is the
reference.

| Kind | Role |
|---|---|
| `BurnInTest` | One reusable test: a `kind`, a `scope` (`Node`, `Pair`, `Group` or `Rack`), a duration, thresholds, and optionally a runner image override. |
| `BurnInProfile` | An ordered suite of tests, which are required unless said otherwise, plus failure policy and the sinks to deliver to. |
| `BurnInRun` | One execution of a profile against a target. Its `status` carries every execution's metrics and the overall verdict. |
| `BurnInSchedule` | Starts runs of a profile on a cron schedule, because acceptance on the day the hardware arrived proves nothing about today. |
| `NodeFingerprint` | The captured identity of a node (accelerators, NICs) that a verdict is bound to, and the detector for drift between runs. |
| `BurnInSink` | Where verdicts go: `Webhook`, `ConfigMap`, `Prometheus`, `S3` or `OTLP`. |
| `BurnInResult` | The per-node detail of one run, kept outside the run's status so a large run fits; never a reason to pass. |
| `BurnInBaseline` | What one hardware model normally measures, read by a `fromBaseline` threshold when a plan is pinned. |
| `BurnInFacilityCeiling` | A cluster-wide bound on concurrent burn-in load per power domain, across every run. |
| `BurnInPolicy` | The cluster singleton (`default`) saying which namespaces may burn in which nodes, plus facility ceilings. |

The scope decides what a verdict is *about*. A Node verdict is about a node. A
**Pair** verdict (server pod on one node, client on another) is about the *link*,
and a **Group** verdict (one rank per node) is about the *collective*; both
produce one result naming every node involved, because a link cannot be blamed
on one end. A **Rack** test runs each tray (node) as an ordinary Node
execution and adds one verdict per rack (`status.rackVerdicts`), passed only when
every targeted tray passed. A Pair costs two concurrency slots and a Group one per rank.

## The rest of the design

| Page | Covers |
|---|---|
| [run-lifecycle.md](run-lifecycle.md) | how a run proceeds; plan pinning |
| [verdicts.md](verdicts.md) | the verdict model |
| [runners-and-sinks.md](runners-and-sinks.md) | the runner contract; sinks |
| [soaks.md](soaks.md) | segmenting, combining metrics, capacity |

## Where each part lives

| Concern | Code |
|---|---|
| Types and CRDs | `api/v1alpha1/`, `api/v1beta1/` (`make generate manifests`) |
| Reconcilers, cordon, pods, Pair and Group, soak folding | `internal/controller/` |
| Verdict evaluation and the threshold linter | `pkg/verdict/` |
| Attempt outcome, retry loop and the one-attempt Driver, shared by both dispatchers | `pkg/engine/` |
| Metric registry, kinds, exit-code vocabulary | `pkg/contract/` |
| Runner output parsing | `pkg/runner/` |
| Which image runs which kind | `pkg/runnerimages/` |
| Delivery | `internal/sink/` |
| `burnin` CLI and the bare-metal dispatcher | `cmd/burnin/`, `pkg/localrun/` |
| Runners (C++/CUDA/HIP and Go) | `runners/<kind>/` |

There are two dispatchers over one brain: the in-cluster operator and the
`burnin` CLI on a host that is not a cluster member. They share the image table,
the parsers, the attempt loop and the verdict code, so a node does not pass under one and fail
under the other ([`bare-metal.md`](../bare-metal.md)).


## Design proposals

New design changes are proposed here as numbered files,
`NNNN-short-name.md`, starting from [`0000-template.md`](0000-template.md). The
process is in [GOVERNANCE.md](../../GOVERNANCE.md#design-proposals).

## Reading further

- [`quickstart.md`](../quickstart.md): install on `kind` without a GPU, then one GPU node.
- [`dev/invariants.md`](../dev/invariants.md): the rules and the failures behind each.
- [`dev/new-testkind-playbook.md`](../dev/new-testkind-playbook.md): adding a kind, with the guard for each step.
- [`roadmap.md`](../roadmap.md): the test matrix and what is verified on hardware.
- [`CONTRIBUTING.md`](../../CONTRIBUTING.md) and the repository's `CLAUDE.md`
  (instructions for AI assistants working in the repo, the same rules stated as
  directions).
