# How a run proceeds, and plan pinning

The path from a `BurnInRun` to a settled verdict, and why the plan is pinned.

Part of the [design overview](README.md).

## How a run proceeds

1. **Resolve** the profile, its tests and the target nodes.
2. **Admit.** A run whose targets overlap an active run is refused (`TargetsBusy`)
   unless `spec.force` says otherwise, or waits `Pending` for them when
   `spec.admission` is `Queue`.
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
[`concepts.md`](../concepts.md#how-a-run-proceeds).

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
pinned. See [`concepts.md`](../concepts.md#the-pinned-plan).
